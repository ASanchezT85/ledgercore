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
| `POST /internal/v1/signatures/verify` | `X-Internal-Token` | Lo llaman los otros servicios para verificar la firma de cada petición (ADR-022). **No** lo publica el gateway. |
| `POST /v1/tenants/{id}/owner-invitations` | Admin | Invita al primer `owner` del tenant `{email}`. |
| `POST /v1/auth/login` | Consola | `{email, password}` → sesión (cookie `lc_session`) + `csrf_token`. |
| `POST /v1/auth/logout` | Sesión + CSRF | Cierra la sesión. |
| `GET /v1/auth/session` | Sesión | Usuario, tenant, scopes y `csrf_token` de la sesión actual. |
| `POST /v1/auth/session/token` | Sesión + CSRF | Emite el JWT de 15 min del usuario (`sub` `user:<id>`, scopes del rol). |
| `POST /v1/auth/invitations/accept` | Consola | `{token, password}`: fija la contraseña y activa al usuario. |
| `POST /v1/auth/password/forgot` · `/reset` | Consola | Pide el email de reset (siempre `202`) · fija la contraseña con el token. |
| `GET /v1/users` · `POST /v1/users/invitations` · `PATCH /v1/users/{id}` | Sesión (+ CSRF) | Lista, invita y cambia rol/estado. Solo `owner` y `admin`. |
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

Es la credencial de las integraciones ([ADR-022](../../docs/adr/ADR-022-signed-requests-with-api-credentials.md)):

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
  `allowed_cidrs` ya existe en el modelo y **no** se aplica todavía (7.7).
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
  comodín y `ledger:frozen_override` no se dan a ningún usuario):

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
  por la interfaz `app.Mailer`; **hasta el 7.9 (SMTP) la única implementación
  escribe el mensaje en el log del servicio** (con el enlace): en dev se lee de
  ahí. "Olvidé mi contraseña" de un usuario que nunca aceptó reenvía la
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
- **Gancho para el 2FA (7.3)**: la sesión tiene `state`. `Login` la crea como
  `password_verified` si la política `app.SecondFactor` pide un segundo factor
  para ese usuario y como `active` si no (hoy nadie lo pide). Solo una sesión
  `active` autoriza algo; 7.3 aporta la política y llama
  `AuthService.CompleteSecondFactor`.
- **Auditoría** (`audit_log`, sin secretos ni emails): `user.invite`,
  `user.accept_invitation`, `user.role_change`, `user.disable`/`user.enable`,
  `login.success`, `login.failed`, `logout`, `password.reset_requested`,
  `password.reset` — ver `docs/audit-log.md`.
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
