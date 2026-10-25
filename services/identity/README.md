# identity — Registro de tenants, usuarios de consola, API keys y emisión de tokens

Servicio de identidad de LedgerCore. Administra el registro de tenants (nivel
sistema), los **usuarios de consola** (email + contraseña, roles, sesiones), el
ciclo de vida de las API keys y la emisión de JWT EdDSA de corta vida,
publicando sus claves públicas vía JWKS para que el resto de los servicios
validen tokens con `libs/go/ident.RequireAuth`. Decisión: [ADR-021](../../docs/adr/ADR-021-console-users-and-sessions.md).

- **Módulo:** `github.com/ASanchezT85/ledgercore/services/identity`
- **Puerto:** `8082`
- **Schema Postgres:** `identity` (el pool fija `search_path=identity`)
- **Arquitectura:** hexagonal — `cmd/server`, `internal/domain`, `internal/app`,
  `internal/adapters/{http,postgres}`

## Endpoints

| Método y ruta | Auth | Descripción |
| --- | --- | --- |
| `POST /v1/tenants` | Admin | Crea un tenant `{name, slug}`. |
| `GET /v1/tenants` | Admin | Lista todos los tenants. |
| `GET /v1/tenants/{id}` | Admin | Obtiene un tenant. |
| `POST /v1/api-keys` | Admin | Crea una API key `{tenant_id, environment, name}`. El secreto se devuelve **una sola vez**. |
| `DELETE /v1/api-keys/{id}` | Admin | Revoca una API key (idempotente). |
| `POST /v1/auth/token` | Pública | **Deprecado (retiro 2027-02-01).** Intercambia una API key `lk_…` por un JWT EdDSA de 15 minutos. Responde `Deprecation` y `Sunset`. |
| `GET/POST /v1/api-credentials` · `POST …/{id}/rotate` · `DELETE …/{id}` | Sesión (+ CSRF) | Credenciales llave + secreto: lista, crea (el `api_secret` sale una sola vez), rota con ventana de solapamiento y revoca. Solo `owner` y `admin`. |
| `POST /v1/tenants/{id}/api-credentials` · `DELETE …/{credential_id}` | Admin | Crea / revoca credenciales sin pasar por la consola (bootstrap, incidentes). |
| `POST /internal/v1/signatures/verify` | `X-Internal-Token` | Lo llaman los otros servicios para verificar la firma de cada petición (ADR-023). **No** lo publica el gateway. |
| `POST /v1/tenants/{id}/owner-invitations` | Admin | Invita al primer `owner` del tenant `{email}`. |
| `POST /v1/auth/login` | Consola | `{email, password}` → sesión (cookie `lc_session`) + `csrf_token`. |
| `POST /v1/auth/logout` | Sesión + CSRF | Cierra la sesión. |
| `GET /v1/auth/session` | Sesión | Usuario, tenant, scopes y `csrf_token` de la sesión actual. |
| `POST /v1/auth/session/token` | Sesión + CSRF | Emite el JWT de 15 min del usuario (`sub` `user:<id>`, scopes del rol). |
| `POST /v1/auth/invitations/accept` | Consola | `{token, password}`: fija la contraseña y activa al usuario. |
| `POST /v1/auth/password/forgot` · `/reset` | Consola | Pide el email de reset (siempre `202`) · fija la contraseña con el token. |
| `GET /v1/users` · `POST /v1/users/invitations` · `PATCH /v1/users/{id}` | Sesión (+ CSRF) | Lista, invita y cambia rol/estado. Solo `owner` y `admin`. |
| `GET /v1/security-alerts` | Sesión | Últimas alertas de seguridad del tenant (owner y admin). |
| `GET /.well-known/jwks.json` | Pública | JWKS con las claves públicas activas (OKP/Ed25519). |
| `GET /healthz` | Pública | Liveness. |
| `GET /readyz` | Pública | Readiness (ping a Postgres). |

**Auth admin (solo bootstrap de dev):** header `X-Admin-Token` comparado en
tiempo constante contra `LEDGERCORE_ADMIN_TOKEN`. Si la variable no está
definida, los endpoints admin responden `503 admin_disabled` (fail closed).

Los errores siguen el contrato de la plataforma:
`{"error":{"code":"...","message":"..."}}`.

## API keys

- Formato del secreto: `lk_<env>_<32 caracteres base62 de crypto/rand>`
  (ej. `lk_sandbox_Ab12...`). La generación usa *rejection sampling* para que
  no haya sesgo de módulo.
- Se persiste **solo** el hash SHA-256 (`secret_hash BYTEA`) y los primeros 12
  caracteres (`key_prefix`) para el lookup. El plaintext se muestra únicamente
  en la respuesta de creación.
- La verificación compara hashes con `crypto/subtle.ConstantTimeCompare`; si
  el prefix no matchea ninguna key se hace una comparación dummy para igualar
  el timing.
- SHA-256 (y no un KDF lento) es correcto aquí porque el secreto tiene ~190
  bits de entropía aleatoria; no es una contraseña humana.

## Credenciales de API (llave + secreto)

Es la credencial de las integraciones ([ADR-023](../../docs/adr/ADR-023-signed-requests-with-api-credentials.md)):

- `api_key` pública (`ak_<env>_<20>`) y `api_secret` (`as_<env>_<48>`, ~286 bits).
  El secreto se devuelve **una sola vez** (`Cache-Control: no-store`) y se guarda
  **cifrado** con `LEDGERCORE_MASTER_KEY` (AES-256-GCM, dato adicional = id de la
  credencial), no con hash, porque el servidor debe recalcular el HMAC. Sin
  master key no se pueden crear credenciales y toda firma falla cerrada.
- Cada petición lleva `X-Api-Key`, `X-Timestamp`, `X-Nonce` y `X-Signature`.
  El servicio que la recibe manda a `POST /internal/v1/signatures/verify` solo el
  material de la firma y el hash del cuerpo (nunca el cuerpo ni el secreto);
  identity busca la credencial **en la base en cada petición** (revocación y
  vencimiento inmediatos), recalcula el HMAC en tiempo constante y consume el
  nonce con un `INSERT` atómico (`signature_nonces`, PK `(credential_id, nonce)`,
  retención 600 s) que vale para cualquier réplica.
- Orden de las comprobaciones: formato → llave → HMAC → (solo entonces)
  revocada, vencida, ambiente, ventana de ±300 s, tenant activo → nonce. Quien
  no conoce el secreto nunca averigua el estado de una llave ni gasta nonces.
- Sellada por ambiente: el despliegue declara `LEDGERCORE_API_ENVIRONMENT` en
  cada servicio y una credencial `sandbox` contra producción es
  `environment_mismatch` (403); además el ambiente va dentro de la llave y el
  host dentro de lo firmado.
- Alcances (`scopes`) obligatorios y cerrados; vencimiento 180 días por defecto
  (365 máx.); rotación con solapamiento (24 h por defecto, 7 días máx.).
- **Lista de IPs permitidas (7.7).** Cada credencial lleva `allowed_cidrs` (IPv4 e
  IPv6, hasta 50 entradas; una IP suelta es /32 o /128, `/0` se rechaza) y un
  `ip_mode`: `observe` deja pasar y cuenta las IPs fuera de la lista;
  `enforce` responde `403 ip_not_allowed`. Una lista vacía significa "cualquier
  IP". Una credencial `live` que nace con lista nace en `enforce`; el resto en
  `observe`. El chequeo ocurre en identity, después del HMAC (quien no conoce el
  secreto no aprende nada de la lista) y antes de consumir el nonce. Cada IP
  distinta queda en `api_credential_ip_events` con un contador (`observed` |
  `rejected`); cada rechazo escribe además `api_credential.ip_rejected` en
  auditoría y cada cambio de la lista `api_credential.ip_allowlist.update`.
  `PUT /v1/api-credentials/{id}/ip-allowlist` edita lista y modo;
  `GET /v1/api-credentials/{id}/ip-events` lista las últimas IPs.
- **De dónde sale la IP.** El middleware compartido (`libs/go/ident`) la resuelve
  y se la manda a identity en `client_ip`. Es la IP del par TCP, salvo que ese
  par esté en `LEDGERCORE_TRUSTED_PROXIES` (IPs/CIDRs separados por coma): solo
  entonces se lee `X-Forwarded-For`, de derecha a izquierda, hasta el primer
  salto que no sea un proxy confiable. Lo que el cliente escribió a la izquierda
  nunca se lee. Sin la variable no se confía en la cabecera. Los JWT de usuarios
  de consola no pasan por esta lista.
- **Auditoría y alertas (7.10).** Cada petición firmada rechazada deja una fila
  en `audit_log` (`signature.rejected`, con el código y la IP; bajo el tenant de
  la credencial si la llave existe, y si no bajo el tenant nulo y sin guardar la
  llave reclamada). Las peticiones aceptadas no son una fila cada una: solo la
  primera desde una IP nueva (`api_credential.first_use` / `.new_ip`, en una
  tabla `credential_ips`, con una caché en memoria para no escribir por
  petición). De ahí salen filas `security_alerts` (append-only, por tenant):
  `credential_first_use`, `credential_new_ip` y `rejection_burst` (20 rechazos
  de una IP o de una credencial en 5 min, avisado una vez, con contadores por
  ventana que se purgan al día). Cada alerta es además una línea de log
  `security alert`. `GET /v1/security-alerts` las lista (owner y admin). Las
  alertas sin tenant (ráfaga de llaves desconocidas) solo las ve el operador en
  la base. El canal externo (email, Slack) llega con 7.9.
- Los vectores normativos del canonical están en
  `contracts/test-vectors/request-signatures.json`; el código en `libs/go/reqsig`.

## Usuarios de consola

La consola ya no se entra pegando una API key: la gente entra con email y
contraseña y la API key queda **solo para integraciones**. Estos endpoints los
llama el **servidor** de la consola (proxy de Next.js, mismo origen que la
cookie), nunca un navegador cross-origin: una petición con cabecera `Origin`
se rechaza con `403`.

- **Usuarios** (`users`): email único en toda la plataforma (en minúsculas),
  estado `invited` · `active` · `disabled`, y un solo tenant por usuario.
- **Contraseñas**: Argon2id, 19 MiB · t=2 · p=1 · sal de 16 bytes (el mínimo de
  OWASP; el hash guarda sus parámetros, así que se pueden subir sin romper los
  existentes). Política: 12–128 caracteres, fuera de la lista de contraseñas
  comunes (`internal/domain/common_passwords.txt`), no un solo carácter
  repetido, no el email.
- **Roles → scopes** (el JWT lleva los scopes que los servicios ya exigen; el
  comodín, `ledger:frozen_override` y `ledger:reconciliation_source` no se dan
  a ningún usuario):

  | Rol | Scopes | Gestiona usuarios |
  | --- | --- | --- |
  | `owner` | `ledger:read/write`, `reconciliation:read/write`, `webhooks:read/write` | a todos |
  | `admin` | los mismos que `owner` | `operator`, `viewer`, `auditor` |
  | `operator` | `ledger:read/write`, `reconciliation:read/write`, `webhooks:read` | no |
  | `viewer` | `ledger:read`, `reconciliation:read` | no |
  | `auditor` | `ledger:read`, `reconciliation:read`, `webhooks:read` | no |

  Un tenant conserva siempre al menos un `owner` activo; nadie se deshabilita a
  sí mismo.
- **Invitaciones y reset**: tokens de un solo uso (256 bits, se guarda solo el
  SHA-256, se consumen con un `UPDATE` atómico), 7 días y 1 hora. El email sale
  por `app.SMTPMailer`, con la integración `smtp` (host, port, from y, opcional,
  username/password) que se carga en la pestaña Integraciones del back office o
  en `LEDGERCORE_SMTP_*`. Gmail: `smtp.gmail.com`, `587`, el correo como
  username y una contraseña de aplicación. **Sin host configurado el mensaje se
  escribe en el log del servicio** (con el enlace): en dev se lee de ahí. "Olvidé mi contraseña" de un usuario que nunca aceptó reenvía la
  invitación.
- **Sesión**: cookie `lc_session` (`HttpOnly; Secure; SameSite=Lax`, solo se
  guarda su hash), `X-CSRF-Token` obligatorio en todo lo que no sea GET, vence a
  los 30 min sin uso (se renueva al usarla) y a las 12 h absolutas. Deshabilitar
  al usuario o resetear su contraseña cierra sus sesiones. `Secure` también en
  `localhost` (los navegadores lo aceptan sobre http en localhost).
- **Bloqueo progresivo**, **antes** de verificar la contraseña: contador por
  cuenta (5 intentos gratis) y por IP (20), clave = hash del email / de la IP,
  de modo que una cuenta inexistente se comporta igual que una real. Cada fallo
  tras los gratis duplica la espera: 30 s, 1, 2, 4… hasta 15 min (`429
  rate_limited` + `Retry-After`; durante la espera ni la contraseña correcta
  entra). Un éxito borra el contador de la cuenta; sin fallos durante 1 h el
  contador se olvida. La IP sale de `X-Forwarded-For` solo con
  `LEDGERCORE_TRUST_FORWARDED_FOR=true` (identity alcanzable únicamente a través
  del gateway y la consola); si no, de la conexión.
- **2FA obligatorio con TOTP (7.3, [ADR-022](../../docs/adr/ADR-022-mandatory-totp-second-factor.md))**:
  `app.AlwaysSecondFactor` (instalado por `AuthService.WithTwoFactor`) hace que
  `Login` cree **siempre** la sesión como `password_verified`; solo una sesión
  `active` autoriza algo. La respuesta de `POST /v1/auth/login` trae
  `second_factor`: `verify` (ya tiene autenticador) o `enroll` (aún no: lo
  único que puede hacer es darlo de alta). Endpoints (aceptan la sesión
  pendiente; CSRF como siempre):

  | Endpoint | Qué hace |
  | --- | --- |
  | `GET /v1/auth/2fa` | estado: `state`, `enabled`, códigos de recuperación restantes (para elegir pantalla tras un reload) |
  | `POST /v1/auth/2fa/enrollment` | secreto base32 + URI `otpauth://` (para el QR). **Idempotente**: mientras el alta esté pendiente devuelve siempre el mismo secreto. `409` si ya tiene autenticador |
  | `POST /v1/auth/2fa/enrollment/confirm` | `{code}`: activa el autenticador, abre la sesión y devuelve **una sola vez** los 10 códigos de recuperación |
  | `POST /v1/auth/2fa/verify` | `{code}` (TOTP) o `{recovery_code}`: la sesión pasa a `active` |
  | `POST /v1/auth/2fa/recovery-codes` | sesión `active` + un código TOTP nuevo: reemplaza los 10 códigos |
  | `DELETE /v1/users/{id}/2fa` | un owner (a cualquiera) o admin (operator/viewer/auditor) resetea el 2FA de otro; nunca el propio. Borra autenticador, códigos y sesiones del usuario |

  TOTP según RFC 6238 (HMAC-SHA1, 6 dígitos, 30 s); se acepta el paso actual
  ±1 y **un paso ya aceptado nunca se acepta otra vez** (`last_counter`, con un
  `UPDATE` condicional, vale también ante dos peticiones simultáneas). El secreto
  se guarda **cifrado con `LEDGERCORE_MASTER_KEY`** (`keycrypt`, AES-256-GCM, el
  id del usuario como AAD): es la llave estable entre deploys que ya cifra las
  llaves de firma; **no debe rotar con cada deploy** o nadie volvería a entrar.
  Sin llave (solo dev) queda con prefijo `plain:v1:` y el aviso de arranque lo
  dice. Los códigos de recuperación (`XXXXX-XXXXX`) se guardan solo como SHA-256
  y valen una vez. Un código malo cuenta en el **bloqueo progresivo** de
  siempre (cuenta + IP), y la contraseña correcta ya no borra el contador de la
  cuenta: lo borra el segundo factor, para que quien sepa la contraseña no se
  reinicie el contador entrando de nuevo. La migración `0006` borra las
  sesiones existentes. Si el único owner de un tenant pierde el teléfono *y* los
  códigos, no puede resetearse: un operador borra su fila de `user_totp` en la
  base (por eso conviene tener un segundo owner).
- **Onboarding con verificación (7.4, [ADR-024](../../docs/adr/ADR-024-onboarding-state-machine.md))**:
  `tenant_accounts` guarda el estado de cada tenant y los datos del alta
  (empresa o persona, país, región, ciudad, dirección, código postal normalizado,
  teléfono E.164). Estados: `registered → email_verified → mfa_enrolled → sandbox →
  under_review → approved | rejected`, y `approved ⇄ suspended`; las aristas
  viven en `domain.CanTransition`. Los primeros cuatro avanzan por **hechos** (código
  de correo, autenticador confirmado, código de teléfono) en cualquier orden:
  `AdvanceAccount` los lee y mueve el estado, con una fila de auditoría por paso.

  | Endpoint | Qué hace |
  | --- | --- |
  | `POST /v1/onboarding/accounts` | público, solo con `LEDGERCORE_ONBOARDING=true`: valida el formulario en el servidor, crea tenant + owner activo + cuenta y manda el código al correo |
  | `POST /v1/onboarding/email/verify` · `…/email/resend` | públicos; respuestas idénticas exista o no la cuenta; el reenvío siempre es `202` |
  | `GET /v1/onboarding` | sesión: estado, qué pasos están hechos, datos del alta, motivo si hubo rechazo |
  | `POST /v1/onboarding/phone/send` · `…/phone/verify` | owner con sesión activa (CSRF): SMS con el código |
  | `POST /v1/onboarding/review` | owner: `sandbox` (o `rejected`) → `under_review` |

  Códigos: 6 dígitos, solo su SHA-256 salado, 10 min, un uso, mueren a los 5
  intentos fallidos (el contador se confirma aunque la respuesta sea "no"), uno
  por 60 s y 5 por hora por canal. **Decisión D1**: sandbox desde `sandbox`, live
  solo con `approved`; la regla (`requireAccountFor`) se aplica al crear o rotar
  una credencial o llave `lk_`, al verificar cada firma y al canjear una llave. Un
  tenant sin fila en `tenant_accounts` no obtiene nada (la migración `0008`
  rellena los existentes). Suspender también pone `tenants.status = suspended`.
  Los códigos se mandan por `Mailer`/`SMSSender`: el correo por SMTP si está
  configurado, el SMS al log (`LogSMS`) hasta que haya un proveedor de SMS.
- **Back office (7.5, [ADR-025](../../docs/adr/ADR-025-back-office-platform-operators.md))**:
  los operadores de LedgerCore son usuarios del *tenant de plataforma*
  (`domain.PlatformTenantID`, migración `0010`) con el rol `platform_operator`:
  entran con correo, contraseña y TOTP obligatorio, **no tienen ningún scope**
  sobre datos de tenants y un tenant no puede asignar el rol (un CHECK en `users`
  lo mantiene dentro de ese tenant y solo a ese rol). Se invitan con el token de
  admin: `POST /v1/platform/operators {email}`.

  | Endpoint | Qué hace |
  | --- | --- |
  | `GET /v1/backoffice/accounts?status=&limit=` | la cola: por defecto `under_review`, la más antigua primero; `all` lista todo (nunca el tenant de plataforma) |
  | `GET /v1/backoffice/accounts/{id}` | datos del alta, correo del owner e historial auditado |
  | `POST /v1/backoffice/accounts/{id}/decision` | `{decision: approve\|reject\|suspend\|reinstate, reason}`; **el motivo es obligatorio** (≤ 1000); cada decisión parte de un estado (`approve`/`reject` ← `under_review`, `suspend` ← `approved`, `reinstate` ← `suspended`), si no `409` |

  Cada decisión queda en `audit_log` (`account.status_changed`, actor
  `user:<operador>`, motivo en `after`); suspender también suspende el tenant.
  `requireOperator` (rol **y** tenant de plataforma) está en el servicio, no solo
  en la ruta. Sin maker-checker todavía: decide un operador.
- **Auditoría** (`audit_log`, sin secretos ni emails): `user.invite`,
  `user.accept_invitation`, `user.role_change`, `user.disable`/`user.enable`,
  `login.success`, `login.failed`, `logout`, `password.reset_requested`,
  `password.reset`, y del 2FA `2fa.enrollment_started`, `2fa.enrolled`,
  `2fa.verified`, `2fa.failed`, `2fa.recovery_used`,
  `2fa.recovery_regenerated`, `2fa.reset` — ver `docs/audit-log.md`.
- **Signup del sandbox**: crea además al primer `owner` (invitado, con el email
  del signup) en la misma transacción y le manda la invitación. La respuesta
  sigue trayendo la API key (para integraciones y el quickstart).
- **Purga del sandbox**: borra también los usuarios del tenant (sus sesiones y
  tokens van en cascada).

## Emisión de tokens

`POST /v1/auth/token` busca por `key_prefix`, verifica el hash en tiempo
constante, exige key no revocada y tenant `active`, y emite un JWT EdDSA de
15 minutos con `kid` en el header. Respuesta:

```json
{ "access_token": "...", "token_type": "Bearer", "expires_in": 900 }
```

### Claims (contrato con libs/go/ident)

El middleware `libs/go/ident.RequireAuth` — que usan **todos** los servicios —
parsea los claims con los nombres `tenant_id`, `env` y `scopes`. Por eso el
emisor usa exactamente esos nombres (y no `tid`/`scope`): el contrato vigente
es el del validador compartido y está cubierto por un test de round-trip
(`TestIssueTokenRoundTripAgainstOwnJWKS`) que valida un token emitido por este
servicio contra su propio JWKS usando ese middleware.

```json
{
  "sub": "api_key:<uuid de la key>",
  "tenant_id": "<uuid del tenant>",
  "env": "sandbox | live",
  "scopes": ["ledger:read", "ledger:write"],  // ledger:frozen_override solo si la key se creó con él
  "iss": "ledgercore-identity",
  "iat": 1753372800,
  "exp": 1753373700
}
```

## Clave de firma

Al arrancar, si no existe una `signing_key` activa se genera un par Ed25519,
se guarda en PEM (PKCS#8 / PKIX) y se loggea el `kid`. El JWKS publica todas
las claves activas, lo que permite rotación sin invalidar tokens en vuelo.

> **TODO(kms):** en producción la clave privada debe vivir en un KMS/HSM y el
> servicio debe firmar vía la API del KMS. Guardar el PEM en la base es solo
> un atajo de bootstrap para desarrollo.

## RLS: dónde aplica y dónde no (y por qué)

- **`tenants` — sin RLS.** Es la raíz del modelo multi-tenant: se lee para
  *establecer* el contexto de tenant, por lo que scoping por
  `app.tenant_id` sería circular. Es un registro de nivel sistema operado por
  la plataforma (la excepción prevista por la convención del monorepo).
- **`api_keys` — con RLS (dos políticas OR):** `tenant_isolation` (la política
  estándar por `app.tenant_id`) más `system_access`, que permite el acceso
  cuando NO hay contexto de tenant. Los flujos de sistema (bootstrap admin y
  el lookup por prefix del token — que ocurre *antes* de saber el tenant)
  corren sin contexto; cualquier conexión futura con contexto de tenant queda
  automáticamente aislada a sus propias keys. Se usa `NULLIF(..., '')` porque
  tras un `SET LOCAL` Postgres puede dejar el GUC como cadena vacía y el cast
  `''::uuid` reventaría la política estándar.
- **`users`, `user_tokens`, `sessions` — con RLS** (mismas dos políticas y
  `FORCE` que `api_keys`): el login busca al usuario por email y la sesión por el
  hash de su cookie *antes* de conocer el tenant, así que esas rutas corren sin
  contexto; todo lo demás usa `WithTenantTx`. Las columnas secretas se llaman
  `password_hash`, `secret_hash` y `csrf_secret` para que el rol de solo lectura
  (`reader-grants.sql`) no las vea.
- **`login_throttle` — sin RLS.** Sistema; sus claves son hashes de email o IP.
- **`signing_keys` — sin RLS.** Infraestructura de la plataforma; no pertenece
  a ningún tenant (la mitad pública se sirve al mundo por JWKS).

## Migraciones

Goose SQL embebidas (`embed.FS`) en
`internal/adapters/postgres/migrations/`. Corren al arrancar si
`LEDGERCORE_AUTO_MIGRATE=true`. La tabla de versiones vive en
`identity.goose_db_version`.

## Eventos

Este servicio **no publica eventos**: los topics de la plataforma
(`ledger.*`, `recon.*`) pertenecen a ledger-core y reconciliation, por lo que
no hay outbox ni conexión NATS aquí.

## Variables de entorno

Ver [.env.example](.env.example). Resumen: `LEDGERCORE_HTTP_ADDR` (default
`:8082`), `LEDGERCORE_DATABASE_URL` (requerida), `LEDGERCORE_ADMIN_TOKEN`,
`LEDGERCORE_MASTER_KEY` (cifra las claves de firma JWT y los secretos de las credenciales),
`LEDGERCORE_INTERNAL_TOKEN` (cómo se autentican los otros servicios en `/internal`; sin él la
verificación responde 503), `LEDGERCORE_LEGACY_API_KEYS` (`deny` apaga el intercambio de `lk_…` antes del 2027-02-01),
`LEDGERCORE_ONBOARDING` (`true` abre el alta pública de cuentas; apagado por defecto),
`LEDGERCORE_AUTO_MIGRATE`, `LEDGERCORE_CONSOLE_URL` (base de los enlaces de los
emails; default `http://localhost:3000`), `LEDGERCORE_TRUST_FORWARDED_FOR`
(`true` solo si identity queda detrás del gateway/consola) y
`OTEL_EXPORTER_OTLP_ENDPOINT` (opcional, no-op si falta).

## Desarrollo

```bash
cd services/identity
go mod tidy && go build ./... && go vet ./... && go test ./...
```

Los tests unitarios no necesitan base de datos. El test de integración
(`internal/adapters/postgres`) se salta salvo que definas:

```bash
LEDGERCORE_TEST_DATABASE_URL='postgres://ledgercore_app:ledgercore_dev@localhost:5432/ledgercore?sslmode=disable' go test ./internal/adapters/postgres/
```

### Docker

El contexto de build es la **raíz del repo** (copia `libs/go` y el servicio):

```bash
docker build -f services/identity/Dockerfile -t ledgercore/identity .
```

### Flujo de bootstrap en dev

```bash
# 1. Crear tenant
curl -s -X POST localhost:8082/v1/tenants \
  -H 'X-Admin-Token: dev-admin-token' \
  -d '{"name":"Acme Payments","slug":"acme-payments"}'

# 2. Crear API key (guardar el campo "secret": no vuelve a mostrarse)
curl -s -X POST localhost:8082/v1/api-keys \
  -H 'X-Admin-Token: dev-admin-token' \
  -d '{"tenant_id":"<uuid>","environment":"sandbox","name":"ci"}'

# 3. Canjear por un JWT
curl -s -X POST localhost:8082/v1/auth/token \
  -d '{"api_key":"lk_sandbox_..."}'
```
