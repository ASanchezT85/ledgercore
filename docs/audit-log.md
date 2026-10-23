# Auditoría de acciones privilegiadas

Cada servicio guarda en su propio esquema una tabla `audit_log` append-only con
**quién** (actor), **qué** (acción sobre un recurso, con el estado mínimo antes
y después), **cuándo**, para **qué tenant** y en **qué request**. La escribe
`libs/go/audit.Record` dentro de la **misma transacción** que la acción: o se
confirman las dos o ninguna.

## Censo de acciones privilegiadas

"Privilegiada" = cambia credenciales o controles, o actúa fuera del flujo normal
de asientos (operador, sistema, borrado). Las transacciones y asientos no entran:
ya son append-only y su historia es el propio libro. Las únicas excepciones son
las que salen del flujo normal (ver `transaction.discard` y
`transaction.frozen_override`); crear, postear y revertir una transacción
siguen sin auditarse.

| Servicio | Acción (`action`) | Disparo | Actor | Antes → después |
|---|---|---|---|---|
| identity | `tenant.create` | `POST /v1/tenants` (admin API) | `admin` | — → name, slug, status |
| identity | `api_key.create` | `POST /v1/api-keys` (admin API) | `admin` | — → environment, name, scopes (sin prefijo ni hash) |
| identity | `api_key.revoke` | `DELETE /v1/api-keys/{id}` (admin API) | `admin` | `revoked_at: null` → fecha; revocar dos veces no deja segunda fila |
| identity | `tenant.expire` | barrido de sandbox: anuncia el vencimiento | `system` | — → `purging` |
| identity | `tenant.purge` | barrido de sandbox: borra las API keys y los usuarios de consola | `system` | `purging` → `purged`, keys borradas |
| identity | `user.invite` | invitación de un usuario (`POST /v1/users/invitations`, `…/owner-invitations`, signup del sandbox); reenviar deja otra fila | `user:<id>` · `admin` · `system` | — → role, status `invited` (sin email ni token) |
| identity | `user.accept_invitation` | `POST /v1/auth/invitations/accept` | `user:<id>` | — → status `active`, role |
| identity | `user.role_change` | `PATCH /v1/users/{id}` con `role` | `user:<id>` | role → role |
| identity | `user.disable` · `user.enable` | `PATCH /v1/users/{id}` con `status`; deshabilitar cierra sus sesiones | `user:<id>` | status → status |
| identity | `login.success` | `POST /v1/auth/login` correcto | `user:<id>` | — → state de la sesión (`active` o `password_verified`) |
| identity | `login.failed` | `POST /v1/auth/login` con contraseña mala (también cuenta inexistente, invitada o deshabilitada); los intentos bloqueados por la espera no dejan fila | `user:<id>` o `anonymous` | — → reason. El recurso de una cuenta inexistente es un prefijo de hash, y el tenant es el nulo |
| identity | `2fa.enrollment_started` | primer `POST /v1/auth/2fa/enrollment` del usuario (las repeticiones, que devuelven el mismo secreto, no dejan fila) | `user:<id>` | — |
| identity | `2fa.enrolled` | `POST /v1/auth/2fa/enrollment/confirm` correcto | `user:<id>` | — → número de códigos de recuperación (nunca el secreto ni los códigos) |
| identity | `2fa.verified` | `POST /v1/auth/2fa/verify` con un código TOTP correcto | `user:<id>` | — |
| identity | `2fa.failed` | código TOTP o de recuperación malo en `verify`, `enrollment/confirm` o `recovery-codes` (también cuenta en el bloqueo progresivo; los intentos bloqueados por la espera no dejan fila) | `user:<id>` | — → reason (`bad_totp`, `bad_recovery_code`) |
| identity | `2fa.recovery_used` | `POST /v1/auth/2fa/verify` con un código de recuperación correcto | `user:<id>` | — → códigos restantes |
| identity | `2fa.recovery_regenerated` | `POST /v1/auth/2fa/recovery-codes` | `user:<id>` | — → número de códigos |
| identity | `account.register` | alta de una cuenta (`POST /v1/onboarding/accounts`) | `user:<id>` del owner | — → status `registered`, tipo y país (sin email, teléfono ni dirección) |
| identity | `account.status_changed` | cada paso de la máquina de estados de la cuenta (7.4): verificaciones, solicitud de revisión, decisiones del back office | `user:<id>` · `system` · `operator` | status anterior → status nuevo (+ `reason` cuando lo hay). Recurso: la cuenta (= tenant) |
| identity | `verification.code_sent` / `verification.verified` / `verification.exhausted` | un código de correo o teléfono enviado, aceptado, o muerto tras 5 intentos | `user:<id>` · `system` | canal (`email`/`phone`); nunca el código ni el destino |
| identity | `2fa.reset` | `DELETE /v1/users/{id}/2fa`; borra autenticador, códigos y sesiones del usuario | `user:<id>` de quien resetea | — → si tenía autenticador, sesiones cerradas. El recurso es el usuario reseteado |
| identity | `logout` | `POST /v1/auth/logout` | `user:<id>` | — |
| identity | `password.reset_requested` | `POST /v1/auth/password/forgot` de una cuenta activa | `user:<id>` | — |
| identity | `password.reset` | `POST /v1/auth/password/reset` | `user:<id>` | — → sesiones cerradas |
| ledger-core | `adjustment_request.create` | `POST /v1/adjustment-requests` | `api_key:<id>` (maker) | — → status, approvals, request_hash; un replay idempotente no deja fila |
| ledger-core | `adjustment_request.approve` | `POST …/{id}/approve` | `api_key:<id>` (checker) | approvals n → n+1; la segunda pasa `pending` → `approved` |
| ledger-core | `adjustment_request.auto_approve` | `POST /v1/adjustment-requests` cubierta por la regla de conciliación (6.20) | `api_key:<id>` (maker; el aprobador de registro es `system:reconciliation_rule`) | `pending` → `approved` con una aprobación, más `rule`, `origin_source_id`, `origin_external_ref`; le sigue `adjustment_request.execute` |
| ledger-core | `adjustment_request.reject` · `.cancel` | `POST …/{id}/reject` · `/cancel` | `api_key:<id>` | status → `rejected` / `cancelled`; repetirlo no deja fila |
| ledger-core | `adjustment_request.execute` | `POST …/{id}/execute` | `api_key:<id>` | `approved` → `executed`, transaction_id; re-ejecutar no deja fila |
| ledger-core | `period.transition` | `PATCH /v1/periods/{id}` | `api_key:<id>` | status (`open` → `soft_closed` → `hard_closed`); repetir el estado actual no deja fila. Un hard close forzado con solicitudes de ajuste pendientes del periodo agrega `forced: true`, `reason` y `stranded_adjustment_requests` (6.19, ADR-029) |
| ledger-core | `account.update` | `PATCH /v1/accounts/{id}` (freeze, close, sobregiro, clase de fondos) | `api_key:<id>` | status, allow_negative, fund_class, liquidity, suspense; un PATCH que no cambia nada no deja fila. Su historial de `fund_class` alimenta `GET …/coverage?as_of=` ([metadata-y-cobertura.md](metadata-y-cobertura.md)) |
| ledger-core | `account.freeze` · `account.unfreeze` | `POST /v1/accounts/{id}/freeze` · `/unfreeze` (el subárbol entero en una transacción) | `api_key:<id>` | `status` (y `freeze_mode`) antes → después, más `reason`, `case_ref` y `root_account_id` (la cuenta sobre la que se llamó). Una fila **por cuenta que cambió**: el padre y cada hoja; repetir el mismo congelamiento no deja filas. Las cuentas cerradas se saltan. Un `PATCH` de `status` sigue dejando `account.update` |
| ledger-core | `account.freeze` · `account.unfreeze` | `POST /v1/ledgers/{id}/providers/{provider}/freeze` · `/unfreeze` (6.26: todas las cuentas del proveedor en una transacción) | `api_key:<id>` | Las mismas filas que el congelamiento de un subárbol (una por cuenta que cambió), con `provider` y `ledger_id` en lugar de `root_account_id`. Las cuentas de gasto del proveedor y los wallets de los titulares no se tocan |
| ledger-core | `holder.sweep` | `POST /v1/accounts/{id}/close-holder` (cerrar un titular con saldo: el saldo pasa a su hoja `dormant`, ADR-020 §7) | `api_key:<id>` | `reason`, `case_ref`, `transaction_id`, `moved` por activo, `closed_accounts`; además una fila `account.update` por hoja cerrada, `account.freeze` de la hoja dormant y, si ésta ya estaba congelada, `transaction.frozen_override`. Repetir la llamada no deja fila |
| ledger-core | `ledger.metadata_policy.update` | `PUT /v1/ledgers/{id}/metadata-policy` | `api_key:<id>` | transaction_keys, account_keys; repetir la política vigente no deja fila |
| ledger-core | `ledger.adjustment_policy.update` | `PUT /v1/ledgers/{id}/adjustment-policy` | `api_key:<id>` | auto_approve_reconciliation; repetir el valor vigente no deja fila |
| ledger-core | `ledger.fx_policy.update` | `PUT /v1/ledgers/{id}/fx-policy` | `api_key:<id>` | require_fx_quote ([ADR-018](adr/ADR-018-fx-quote-required.md)); repetir el valor vigente no deja fila |
| ledger-core | `ledger.custody_policy.update` | `PUT /v1/ledgers/{id}/custody-policy` | `api_key:<id>` | loss_allocation (`pro_rata_pool` o `by_provider`; `null` la primera vez, no hay valor por defecto; [ADR-020](adr/ADR-020-one-wallet-provider-exposure.md)); repetir la regla vigente no deja fila |
| ledger-core | `transaction.discard` | `POST /v1/transactions/{id}/discard` | `api_key:<id>` | `draft` → `discarded`; descartar una ya descartada no deja fila |
| ledger-core | `transaction.frozen_override` | `POST /v1/transactions` o `POST …/{id}/reverse` con `frozen_override` (scope `ledger:frozen_override`, motivo obligatorio) | `api_key:<id>` | — → `frozen_accounts` (las congeladas que tocó), `reason`, y `reverses` si fue una reversa; el recurso es la transacción registrada. Solo deja fila si relajó al menos una cuenta congelada; un replay idempotente no deja fila |
| ledger-core | `hold.create` | `POST /v1/holds` | `api_key:<id>` | — → status, cuenta, monto, vencimiento; un replay idempotente no deja fila |
| ledger-core | `hold.capture` | `POST /v1/holds/{id}/capture`, o un pago que lo liquida con `hold_id` en `POST /v1/transactions` (misma transacción de base) | `api_key:<id>` | `active` → `captured`, monto capturado, transacción; el replay idempotente del pago no deja fila |
| ledger-core | `hold.release` | `POST /v1/holds/{id}/release` | `api_key:<id>` | `active` → `released` |
| ledger-core | `hold.expire` | barrido de holds vencidos, o una captura/liberación que llega después de `expires_at` ([ADR-016](adr/ADR-016-hold-expiry.md)) | `system` | `active` (con `expires_at`) → `expired`; un hold ya vencido no deja segunda fila |
| ledger-core | `balances.rebuild` | `ledger-core rebuild-balances … -apply` | `operator` | — → cuenta (si se acotó), filas con deriva, `chain_breaks`, `forced` y `reason` (con `-force`); el dry run no deja fila, y un apply rechazado por cadena rota tampoco |
| ledger-core | `tenant.purge` | consumidor de `identity.tenant.expired` | `system` | — → filas borradas; una re-entrega que no borra nada no deja fila |
| webhooks | `subscription.create` | `POST /v1/webhook-subscriptions` | `api_key:<id>` | — → url, event_types, active (nunca el secreto) |
| webhooks | `subscription.update` | `PATCH /v1/webhook-subscriptions/{id}` | `api_key:<id>` | url, event_types, active |
| webhooks | `subscription.rotate_secret` | `POST …/{id}/rotate-secret` | `api_key:<id>` | — → hasta cuándo vale el secreto anterior (ningún secreto) |
| webhooks | `tenant.purge` | consumidor de `identity.tenant.expired` | `system` | — → filas borradas |
| reconciliation | `discrepancy.update` | `PATCH /v1/reconciliation/discrepancies/{id}` | `api_key:<id>` | status; de la nota solo si se puso (es texto libre) |
| reconciliation | `callback_secret.create` | `POST /v1/reconciliation/sources/{id}/callback-secret` (primera vez) | `api_key:<id>` | — (ningún secreto) |
| reconciliation | `callback_secret.rotate` | `POST /v1/reconciliation/sources/{id}/callback-secret` (rotación) | `api_key:<id>` | — → hasta cuándo vale el secreto anterior (ningún secreto) |
| reconciliation | `tenant.purge` | consumidor de `identity.tenant.expired` | `system` | — → filas borradas |

Fuera del censo, a propósito:

- `POST /v1/sandbox/signups` (identity): es público y anónimo, con límites de
  abuso propios; su registro es `identity.sandbox_signups`.
- La recifra de llaves de firma y de secretos de webhook al arrancar, y la
  limpieza de secretos anteriores vencidos: son tareas de mantenimiento sin
  decisión humana ni cambio de contenido.
- Reintentar una entrega de webhook: no cambia credenciales ni controles.

El actor `api_key:<id>` es el `sub` del JWT, así que se cruza directo con
`identity.api_keys`. El token de admin es compartido: `admin` es todo lo preciso
que se puede ser hasta que haya identidades de operador. El maker-checker de
ajustes ([maker-checker.md](maker-checker.md)) usa este mismo actor como
identidad del autor y de cada aprobador.
`request_id` es el `X-Request-Id` de la petición (nulo en subcomandos y
consumidores).

## Inmutable a nivel base

Un trigger rechaza `UPDATE`, `DELETE` y `TRUNCATE` sobre `audit_log` para
cualquier rol, el dueño, `ledgercore_maint` y un superusuario incluidos: no hay
escotilla de mantenimiento. La purga de un tenant sandbox deja su rastro de
auditoría (no tiene PII). La función del trigger fija su `search_path`, como
todas las guardas desde la migración 0009 de ledger-core. RLS por tenant igual
que el resto de tablas de negocio (identity además permite el contexto de
sistema, como `api_keys`).

Las pruebas `TestAuditLogIsAppendOnly` de cada servicio lo comprueban con el
rol de runtime y con un superusuario.

## Cadena de hashes

Desde la 6.35 cada tenant tiene en cada servicio una **cadena** sobre su
`audit_log`, como la del journal ([ledger-hash-chain.md](ledger-hash-chain.md)):
`chain_seq` (posición sin huecos: 1, 2, 3…), `prev_hash` (el `entry_hash` de la
fila anterior; 32 bytes en cero en la primera) y `entry_hash` (SHA-256 de la
forma canónica). Borrar, editar, insertar o reordenar una fila rompe la cadena
en ese eslabón, aunque quien lo hizo pueda apagar el trigger de solo-agregar:
eso es justo lo que el trigger no puede impedir a un superusuario.

El eslabón lo pone un trigger `BEFORE INSERT` (`audit_log_chain`) bajo un lock
advisory por tenant que dura hasta el COMMIT: dos acciones auditadas del mismo
tenant se serializan (la fila de auditoría se escribe al final de la
transacción de la acción, así que la espera es corta); otros tenants no
esperan. `UNIQUE (tenant_id, chain_seq)` respalda la numeración.

### Forma canónica, versión 1

Texto UTF-8, una línea por campo, **cada línea termina en `\n`**:

```text
ledgercore.audit.v1
tenant=<uuid>
chain_seq=<decimal, sin relleno>
prev_hash=<64 hex>
id=<id de la fila, decimal>
occurred_at=<UTC, YYYY-MM-DDTHH:MM:SS.ffffffZ, siempre 6 decimales>
actor=<hex de los bytes UTF-8>
action=<hex>
resource_type=<hex>
resource_id=<hex>
before=<hex del texto jsonb, o vacío si es NULL>
after=<hex del texto jsonb, o vacío si es NULL>
request_id=<hex, o vacío si es NULL>
```

`entry_hash = SHA-256(forma canónica)`. El JSON entra como el texto que
PostgreSQL da para el `jsonb` (`before::text`: claves ordenadas, un espacio
tras `:` y `,`), así que no hay reglas de escape que acordar; un cambio de
formato es una versión nueva (`ledgercore.audit.v2`), nunca una edición de la
v1. `audit_entry_canonical(fila, chain_seq, prev_hash)` lo produce en la base y
`TestAuditChainLinksRowsInOrder` lo reconstruye en Go desde esta página.

### Migración sobre filas existentes

La migración `audit_log_hash_chain` de cada servicio (ledger-core `0034`,
identity `0012`, webhooks `0006`, reconciliation `0010`) agrega las tres
columnas, encadena las filas que ya hay por tenant en orden `(occurred_at, id)`
dentro de la misma transacción (levanta solo ahí el trigger de solo-agregar y
FORCE RLS, como la 0014 con el journal) y recién entonces las vuelve
`NOT NULL`. No hace falta ningún paso posterior: corre `audit-verify` como
prueba de humo y toma el primer ancla. Las filas viejas se encadenan en el
orden `(occurred_at, id)`, no en el de su commit exacto (no se guardó); desde la
migración el orden es el del lock.

### Verificar y anclar

```bash
docker compose exec ledger-core /ledger-core audit-verify -tenant <uuid>
docker compose exec -T ledger-core /ledger-core audit-heads -tenant <uuid>[,<uuid>...] > audit-anchor.jsonl
docker compose exec -T ledger-core /ledger-core audit-verify -tenant <uuid> -anchor - < audit-anchor.jsonl
```

`audit-verify` recalcula la cadena (`verify_audit_chain`), imprime una línea
JSON por problema y un resumen con `head`, `breaks` y `first_break`; sale con
`1` si hay rupturas o, con `-anchor`, si el hash publicado ya no está en esa
posición. Problemas: `seq_gap` (falta una fila o se reescribieron los
números), `prev_hash` (no enlaza con la anterior) y `entry_hash` (el contenido
ya no da el hash guardado). Existen en los cuatro servicios (`ledger-core`,
`identity`, `webhooks`, `reconciliation`), cada uno con su rol y su esquema.

`audit-heads` imprime la cabeza de cada tenant (formato
`ledgercore.anchor.audit.v1`: `service`, `tenant_id`, `chain_seq`,
`entry_hash`, `head_occurred_at`, `anchored_at`; los campos no cambian bajo ese
nombre). En ledger-core, `anchor-heads` ya la incluye entre las líneas del
journal, así que el ancla diaria de la demo (`infra/host/ledgercore-anchor`) la
publica sin cambios; `verify-chain -anchor` ignora esas líneas y
`audit-verify -anchor` ignora las del journal. Para identity, webhooks y
reconciliation hay que correr `audit-heads` en su contenedor y publicar la
salida igual (pendiente de sumarlo al script de la demo). Un ancla prueba todo
lo anterior a su `chain_seq`; verifica contra la más vieja que aún confíes.

El límite es el de la cadena del journal: quien pueda saltarse las guardas
puede reescribir una fila y re-hashear todo lo que sigue; solo un ancla
publicada fuera de la base lo delata. Una cola borrada también: sin ancla, la
cadena que queda es consistente.

## Consultar

Subcomando operativo, en el contenedor del servicio, con su propio rol:

```bash
docker compose exec ledger-core /ledger-core audit-log -tenant <uuid> -from 2026-10-01T00:00:00Z -to 2026-10-20T00:00:00Z
```

Lo mismo con `identity`, `webhooks` y `reconciliation` (cada uno lee su
esquema). `-from` por defecto es 30 días atrás y `-to` ahora; el intervalo es
`[from, to)`. Imprime una fila JSON por línea, en orden de cadena, cada una con
su `chain_seq`, `prev_hash` y `entry_hash`.

### Endpoint (ledger-core)

Solo lectura, scope `ledger:read`, siempre del tenant del token:

- `GET /v1/audit-log` con filtros `from`, `to` (RFC 3339, `[from, to)`),
  `action`, `resource_type` y `resource_id` (exactos), `limit` (1–200, 50 por
  defecto) y `cursor`. Orden de cadena; el cursor es la posición del último
  elemento, no el `(created_at, id)` de las demás listas. Es la auditoría **de
  ledger-core**: las de identity, webhooks y reconciliation se leen con el
  subcomando o con el rol lector (sus rutas HTTP quedan para cuando las pida la
  consola, 7.11).
- `GET /v1/audit-log/verify` recalcula la cadena entera del tenant y responde
  `{ok, head, breaks}`. Cuesta lo que el rastro del tenant (lee todas sus
  filas) y, como el subcomando, solo ve el estado de la base: compara `head`
  con el ancla publicada.

Para cruzar servicios o hacer reportes, el rol lector
(`docs/postgres-reader-role.md`) puede leer los cuatro `audit_log`.
