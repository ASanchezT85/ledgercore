# Reconciliation Service

Motor de conciliación de LedgerCore contra fuentes externas (bancos, PSPs, proveedores de payout o cargas manuales). Compara los extractos importados con un **espejo local** de los asientos del ledger y registra las discrepancias para su triaje.

| Atributo | Valor |
|---|---|
| Módulo Go | `github.com/ASanchezT85/ledgercore/services/reconciliation` |
| Puerto | **8083** |
| Schema Postgres | **`recon`** (jamás toca schemas ajenos) |
| Eventos que consume | `ledger.transaction.posted` (incluye el asiento compensatorio de una reversión, desde [ADR-011](../../docs/adr/ADR-011-custody-balances-and-settlement-batches.md)) |
| Eventos que emite | `recon.discrepancy.detected` (vía outbox transaccional) |

## Principio de diseño: espejo por eventos

Este servicio **NO consulta el schema del ledger** (cruzar schemas está prohibido en la plataforma). Mantiene la tabla `recon.ledger_entries_mirror` alimentada exclusivamente por eventos NATS JetStream (`ledger.transaction.posted`) — patrón *event-carried state transfer*:

- Consumer **durable** (`recon-mirror`): sobrevive reinicios y retoma desde el último evento confirmado.
- **Idempotente**: el id de cada fila del espejo es un UUIDv5 determinístico derivado de `(transaction_id, índice del posting)`, y el insert es `ON CONFLICT (id) DO NOTHING`. Las redeliveries no duplican nada.
- La columna `reference` del espejo guarda la `idempotency_key` de la transacción; es la llave contra la que se cruza el `external_ref` de los extractos.
- Si `LEDGERCORE_NATS_URL` está vacía, el servicio lo registra en el log y arranca sin consumer ni poller (solo API).

## Arquitectura (hexagonal)

```
cmd/reconciliation/          # main: wiring, señales, shutdown
internal/
├── domain/                  # NÚCLEO PURO (sin I/O): entidades, parser CSV, matcher naive
├── app/                     # casos de uso + puertos (Store/TxStore); tx por caso de uso
├── adapters/
│   ├── httpapi/             # REST con net/http ServeMux (method patterns)
│   ├── postgres/            # implementación del puerto + migraciones goose embebidas + outbox
│   └── natsconsumer/        # consumer JetStream que alimenta el espejo
├── outbox/                  # poller que drena el outbox hacia NATS
└── config/                  # carga de LEDGERCORE_*
```

Toda mutación de un caso de uso (import, run) ocurre dentro de **una sola transacción por tenant** (`pgxutil.WithTenantTx` hace `SET LOCAL app.tenant_id`, con lo que aplican las políticas RLS). Las discrepancias, los contadores del run y los eventos del outbox se confirman o revierten juntos.

## Multi-tenant

Todas las tablas de negocio llevan `tenant_id UUID NOT NULL` con Row-Level Security (`ENABLE` + `FORCE`) y política `tenant_isolation`. Excepción deliberada: `recon.outbox` **no tiene RLS** porque el poller la drena entre tenants dentro de una transacción de sistema (`pgxutil.WithSystemTx`); es infraestructura, no una tabla de negocio.

## API

Auth: JWT EdDSA validado contra el JWKS de identity (`ident.RequireAuth`). En dev, con `LEDGERCORE_AUTH_DISABLED=true` el tenant se toma del header `X-Tenant-Id`.

| Método | Ruta | Descripción |
|---|---|---|
| POST | `/v1/reconciliation/sources` | Registra una fuente `{name, kind}` con `kind ∈ bank\|psp\|provider\|manual` |
| GET | `/v1/reconciliation/sources` | Lista fuentes del tenant |
| POST | `/v1/reconciliation/imports` | `multipart/form-data` con `source_id` y `file` (CSV, máx. 10 MiB) |
| POST | `/v1/reconciliation/sources/{id}/match-rules` | Crea la versión n+1 de la regla de matching de la fuente `{cardinality, group_by, metadata_key, account_id, amount_tolerance}` (ver [Reglas versionadas](#reglas-versionadas)) |
| GET | `/v1/reconciliation/sources/{id}/match-rules` | Lista las versiones de regla de la fuente, la más nueva primero (sin paginación) |
| POST | `/v1/reconciliation/sources/{id}/custody-balances` | Registra el saldo que reporta el custodio `{account_id, asset, as_of, balance}` (`balance` en unidades mínimas, string, puede ser negativo); devuelve el saldo del ledger al mismo corte y la diferencia. Una diferencia abre una discrepancia `balance_mismatch` (ver [Saldos de custodia y lotes de liquidación](#saldos-de-custodia-y-lotes-de-liquidación)) |
| GET | `/v1/reconciliation/sources/{id}/custody-balances` | Lista los saldos registrados de la fuente, el más nuevo primero (paginado) |
| POST | `/v1/reconciliation/sources/{id}/settlement-batches` | Declara un lote de liquidación `{batch_ref, account_id, metadata_key?, asset, gross, fees?}`; se evalúa al crearlo. 409 si la fuente ya tiene ese `batch_ref` |
| GET | `/v1/reconciliation/sources/{id}/settlement-batches?status=` | Lista los lotes de la fuente (paginado); filtro opcional `status` (`open\|settled\|mismatched`) |
| POST | `/v1/reconciliation/sources/{id}/callbacks` | Recibe un evento del proveedor `{event_id, event_type, occurred_at, data}`: 201 si es nuevo, 200 si es una reentrega con el mismo payload canónico (suma `duplicates`), 409 si el mismo `event_id` llega con otro payload (ver [Inbox de callbacks de proveedor](#inbox-de-callbacks-de-proveedor)) |
| POST | `/v1/reconciliation/sources/{id}/callback-secret` | Crea (201) o rota (200) el secreto de firma de callbacks de la fuente y lo devuelve **una sola vez**; tras rotar, el anterior sigue valiendo 24 h (`previous_expires_at`). Ver [Callbacks públicos firmados](#callbacks-públicos-firmados-adr-017) |
| POST | `/v1/reconciliation/public/{tenant_id}/sources/{source_id}/callbacks` | **Sin JWT.** El mismo inbox, autenticado con `LedgerCore-Timestamp` + `LedgerCore-Signature: v1=<hmac>`; cualquier fallo de autenticación es el mismo 401 |
| GET | `/v1/reconciliation/sources/{id}/callbacks?status=` | Lista los callbacks de la fuente, el más nuevo primero (paginado); filtro opcional `status` (`processed\|ignored`) |
| POST | `/v1/reconciliation/runs` | `{source_id, rule_version?}` — ejecuta el matcher síncronamente; `rule_version` 0 u omitido = última versión o la regla incorporada. 409 si un run concurrente ya emparejó una fila o asiento |
| GET | `/v1/reconciliation/runs/{id}` | Detalle de un run (incluye `rule_version`; 0 = regla incorporada) |
| GET | `/v1/reconciliation/reports` | Resumen por fuente: matched/unmatched/disputed + discrepancias abiertas y vencidas (`overdue_discrepancies`) |
| GET | `/v1/reconciliation/discrepancies?status=&severity=&owner=&overdue=` | Lista discrepancias; filtros opcionales: `status` (`open\|investigating\|resolved`), `severity` (`low\|medium\|high\|critical`), `owner` (handle exacto) y `overdue=true` (sin resolver y pasadas de `due_at`) |
| PATCH | `/v1/reconciliation/discrepancies/{id}` | Actualización parcial `{status, severity, owner, resolution_note}`: todos opcionales, al menos uno (si no, 400). La nota se guarda en `details.resolution_note` |
| GET | `/healthz` | Liveness (sin auth) |
| GET | `/readyz` | Readiness: ping a Postgres (sin auth) |

Errores con el contrato de plataforma: `{"error":{"code","message"}}`.


### Formato del CSV

Cabecera obligatoria (orden libre, case-insensitive): `external_ref,amount,asset,occurred_at`.

```csv
external_ref,amount,asset,occurred_at
bank-tx-001,10.50,USD,2026-07-24T12:05:00Z
bank-tx-002,-3.07,USD,2026-07-24T13:00:00Z
```

- `amount` es decimal y se convierte a **enteros en unidades mínimas** con `money.ParseUnits` y **exponente 2 por defecto** (`10.50` → `1050`). Nunca floats. (v2: exponente por asset desde un registro de assets.)
- `occurred_at` en RFC 3339; se normaliza a UTC.
- El primer error de fila aborta el import: se crea el registro con `status=failed` y el detalle (fila y causa) en `error`; no se inserta ninguna transacción externa.

## Matcher y reglas versionadas (1:1, 1:N, N:1)

`POST /v1/reconciliation/runs` ejecuta `domain.Match` con una **regla** sobre las externas `unmatched` de la fuente y los asientos **libres** del espejo (los que aún no pertenecen a un match). Decisión completa en [ADR-010](../../docs/adr/ADR-010-versioned-match-rules.md).

### Regla incorporada (versión 0)

Una fuente sin reglas corre la regla incorporada, que es el comportamiento v1: 1:1 por `idempotency_key`, monto exacto, cualquier cuenta.

| Caso | Resultado |
|---|---|
| `external_ref == reference` del espejo y mismo `amount`, `asset` y (si se declara) dirección | `matched` (cada asiento del espejo se consume una sola vez) |
| Mismo `external_ref` pero difiere `amount`, `asset` o dirección | discrepancia `amount_mismatch`; la externa pasa a `disputed` |
| `external_ref` repetido en el lote | discrepancia `duplicate`; las filas pasan a `disputed` |
| `external_ref` sin pareja en el espejo | discrepancia `missing_internal`; la externa sigue `unmatched` |

### Reglas versionadas

Una regla es una fila **inmutable** por fuente (`recon.match_rules`, `UNIQUE (source_id, version)`; el trigger `match_rules_no_update` rechaza cualquier `UPDATE`). Cambiar la lógica es crear la versión n+1 con `POST .../match-rules`. Cada run guarda la versión que usó (`rule_version` en el run y en `details` de sus discrepancias) y cada match apunta a su regla, así que un resultado siempre se explica con la regla que lo produjo. Un run sin `rule_version` usa la última; con `rule_version` fija una versión concreta (400 si no existe).

Una regla tiene cuatro perillas y nada más:

| Perilla | Valores | Efecto |
|---|---|---|
| `cardinality` | `one_to_one` \| `one_to_many` \| `many_to_one` | 1:1 (v1); una fila externa que liquida varios asientos (lote de un PSP); varias filas externas que pagan un asiento (pagos parciales) |
| `group_by` | `reference` (por defecto) \| `metadata` | Contra qué se compara el `external_ref`: la `idempotency_key` o `metadata[metadata_key]` de la transacción |
| `metadata_key` | 1..64 caracteres | Obligatoria si y solo si `group_by = metadata` |
| `account_id` | UUID | Solo los postings de esa cuenta del ledger son candidatos. **Obligatoria** en `one_to_many` y `many_to_one` |
| `amount_tolerance` | enteros en unidades mínimas, string (por defecto `"0"`) | Diferencia absoluta máxima entre la suma de filas y la suma de asientos |

- **Por qué `account_id` es obligatorio para agregar:** el espejo guarda **todas las patas** de cada transacción; sumar un grupo sin acotar la cuenta suma débito y crédito a la vez, lo cual no significa nada. Con `account_id` solo cuenta la pata de esa cuenta.
- **`group_by: metadata`** lee la metadata de la transacción, que el espejo copia desde la migración recon `0005` (columna `ledger_entries_mirror.metadata`). Los postings espejados antes de esa migración tienen metadata vacía y no son candidatos por metadata.
- **Agregación:** filas y asientos libres se agrupan por la llave; el grupo hace match si el `asset` es el mismo, toda dirección declarada coincide con la de los asientos, se respeta la cardinalidad (`one_to_many`: una sola fila externa, las demás son `duplicate`; `many_to_one`: un solo asiento) y `|Σ filas − Σ asientos| ≤ amount_tolerance`. Si no, una sola discrepancia nombra al grupo entero (`details.group_external_ids`).
- **`matched_count` / `unmatched_count`** cuentan filas del extracto, no matches.

### Matches: ningún asiento se usa dos veces

Cada pareo es una fila de `recon.matches` (run, versión de regla, cardinalidad) a la que apuntan las filas externas y los asientos del espejo por `match_id`. Un asiento con `match_id` ya no es candidato, así que **un asiento no puede respaldar dos matches**, ni dentro de un run ni entre runs (esto cierra el hueco antiguo de doble match entre runs). `InsertMatch` solo actualiza filas aún `unmatched` y asientos con `match_id IS NULL`; si otro run concurrente se adelantó, falla con `ErrConflict` (HTTP 409) y el run entero se revierte. La migración `0005` rellena los pares 1:1 existentes como matches sin run; si dos filas externas habían quedado emparejadas con el mismo asiento, este conserva el primer pareo.

**Un N:1 parcial se vuelve `amount_mismatch`:** si faltan cuotas por importar, la suma de las filas no alcanza el asiento y el grupo se reporta como discrepancia. Corre el run **después de importar el extracto completo**.

**Dejado para después (a propósito):**

- **`missing_external`** (asientos del espejo sin pareja externa): el espejo aún no está acotado por fuente/cuenta en las reglas 1:1, así que marcarlos reportaría como faltante cada posting de otros rieles.
- Ventanas de fecha, referencias difusas (*fuzzy*) y many-to-many: se agregarán como perillas nuevas (y una versión nueva de regla) cuando una fuente lo necesite.

La dirección del posting (DEBIT/CREDIT) se tiene en cuenta desde LC-011, y `duplicate` ya se produce.

Por cada discrepancia se inserta —en la misma transacción— un evento `recon.discrepancy.detected` en `recon.outbox`; el poller (goroutine, cada 1 s, `FOR UPDATE SKIP LOCKED`) lo publica en JetStream y marca `published_at`. El mapeo de kinds hacia el contrato de eventos es `missing_internal → missing_in_ledger`, `missing_external → missing_in_source`, `amount_mismatch → amount_mismatch`.

## Saldos de custodia y lotes de liquidación

El matching (arriba) empareja *líneas* del extracto con asientos. Dos controles que no puede hacer los cubre [ADR-011](../../docs/adr/ADR-011-custody-balances-and-settlement-batches.md), siempre desde el espejo (este servicio no lee el schema del ledger).

**Saldo de custodia.** `POST .../custody-balances` guarda lo que el banco o PSP dice tener en una cuenta del ledger a un corte `as_of`, junto al saldo del espejo: Σ débitos − Σ créditos de los postings espejados de la cuenta, en el asset, con `posted_at ≤ as_of` (se calcula en SQL con `SUM` sobre `NUMERIC`, no desborda). La tabla `recon.custody_balances` es **append-only** (trigger `custody_balances_no_update`): una corrección es un snapshot nuevo. Si `reported ≠ ledger` se abre una discrepancia `balance_mismatch` de severidad `critical` por defecto.

- **Techo de completitud del espejo:** el saldo del ledger es tan completo como el espejo. Postings anteriores a que existiera el consumer, o historia que el stream haya perdido, dejan el lado del ledger corto y producen diferencias falsas. El stream no tiene límite de retención hoy. Las reversiones sí cuentan: su asiento compensatorio llega como `.posted`.

**Lote de liquidación.** `POST .../settlement-batches` declara lo que reporta un PSP: `gross` capturado, `fees` retenidas, y `chargebacks` y `refunds` descontados; `net = gross − fees − chargebacks − refunds` es lo que debe pagar. Los *captures* son las patas de débito etiquetadas con el lote (`metadata[metadata_key] = batch_ref`, `settlement_id` por defecto) en la cuenta de clearing; el asiento de payout del propio ledger (un crédito en la misma cuenta) no es un capture. Los contracargos y reembolsos son los créditos en esa cuenta de *reversas enlazadas* (`POST /v1/transactions/{id}/reverse`, total o parcial, que conserva `reverses` hacia el depósito original) con la misma metadata del lote: se revierte el capture con `metadata[metadata_key] = batch_ref`. El ledger no distingue contracargo de reembolso, así que se verifican juntos contra `chargebacks + refunds`. Las reversas espejadas antes de la migración recon `0013` no traen el enlace y no cuentan. El lote se evalúa al crearlo y en cada run de su fuente:

| Situación | Estado |
|---|---|
| Aún no hay fila del extracto con `external_ref = batch_ref` | `open` |
| El payout existe, es igual a `net` (mismo asset), los captures suman `gross` y las reversas enlazadas suman `chargebacks + refunds` | `settled` |
| Cualquier otra cosa (monto o asset distinto, captures ≠ `gross`, reversas ≠ `chargebacks + refunds`, payout repetido) | `mismatched` + discrepancia `settlement_mismatch` (`high` por defecto) |

`settled` y `mismatched` son finales; el lote solo se evalúa mientras está `open` (`OpenSettlementBatches` los bloquea `FOR UPDATE`). La fila del payout solo se referencia: el matching ADR-010 sigue emparejándola con el asiento de payout del ledger. El matcher por defecto empareja `external_ref` con la llave de idempotencia del asiento: el asiento de payout debe usar el `batch_ref` como llave, o se usa una regla `group_by=metadata`.

**Cierre automático (6.24, invariante I-15).** Una excepción cuya causa se corrigió se cierra sola, en la misma transacción de la escritura que la corrigió: `status = resolved`, `details.auto_resolved = true`, `details.resolved_by` (el run y el match, el snapshot de custodia, el chequeo de respaldo o el evento del movimiento) y una fila de auditoría `discrepancy.update` por el sistema. Es idempotente. Qué la cierra: `missing_internal` / `missing_external`, un run posterior que empareja la fila del extracto o el asiento; `balance_mismatch`, un snapshot posterior de la misma cuenta y asset que cuadra con el ledger; `provider_backing_break`, un `ledger.provider_backing.checked` (consumidor `recon-backing-checked`) que ya no lista el descuadre; `movement_transit_residual` y `movement_stale`, los eventos del movimiento. `amount_mismatch`, `duplicate` y `settlement_mismatch` no se cierran solas (sus filas quedan en disputa o son finales). Un descuadre que vuelve tras cerrarse abre una excepción nueva.

**Respaldo por proveedor.** ledger-core revisa cada `LEDGERCORE_BACKING_CHECK_INTERVAL` los libros con cuentas de proveedor y publica `ledger.provider_backing.broken` por cada descuadre (`ledger_shortfall`: los activos de clientes no alcanzan para los pasivos; `negative_custody`: un proveedor con custodia de clientes negativa; [ADR-020](../../docs/adr/ADR-020-one-wallet-provider-exposure.md)). El consumidor durable `recon-backing` abre una discrepancia `provider_backing_break` (`critical`, sin run) en la fuente de sistema `ledger:provider-backing` del tenant. El evento se repite mientras el descuadre dure; hay **una sola excepción sin resolver por descuadre** (`details.key` = `ledger|kind|provider|asset`, índice único parcial, migración recon `0009`). Resuelta la excepción, si el descuadre sigue, el siguiente evento abre una nueva. Cuando el descuadre desaparece, `ledger.provider_backing.checked` (una por pasada y libro, con la lista de descuadres vigentes, vacía si el libro está respaldado) cierra la excepción como `auto_resolved`.

**Intercompañía.** ledger-core revisa cada `LEDGERCORE_INTERCOMPANY_CHECK_INTERVAL` las transferencias entre libros de cada tenant y publica `ledger.intercompany.checked` (una por pasada y tenant, con la lista de transferencias cuyas cuentas due-to / due-from no eliminan por activo, reversas incluidas; vacía si todo cuadra; [ADR-015](../../docs/adr/ADR-015-transfers-between-ledgers.md), I-16). El consumidor durable `recon-intercompany` abre una discrepancia `intercompany_break` (`critical`, sin run) en la fuente de sistema `ledger:intercompany` del tenant y la cierra como `auto_resolved` cuando una pasada posterior ya no la lista. Hay **una sola excepción sin resolver por transferencia y activo** (`details.key` = `transfer|asset`, índice único parcial, migración recon `0014`); un descuadre que vuelve tras cerrarse abre una excepción nueva.

**Residuo de tránsito de un movimiento.** El consumidor durable `recon-movements` (sobre `ledger.movement.>`) abre una discrepancia `movement_transit_residual` (`high`, sin run) en la fuente de sistema `ledger:movements` del tenant cuando `ledger.movement.closed` trae un `transit_residual` no vacío ([ADR-019](../../docs/adr/ADR-019-staged-movements.md) §4, I-14). `ledger.movement.transit_cleared` la resuelve (auditado como `discrepancy.update`, actor `system`). Hay **una sola excepción por movimiento**, en cualquier estado (`details.key` = id del movimiento, índice único, migración recon `0010`): un cierre repetido no abre otra, y si el `transit_cleared` llega antes que el cierre se registra ya resuelta.

**Movimiento estancado.** El mismo consumidor abre una discrepancia `movement_stale` (`medium`, sin run, misma fuente `ledger:movements`) cuando llega `ledger.movement.stale`: el movimiento sigue abierto más tiempo que el `stale_movement_after` de su libro ([ADR-019](../../docs/adr/ADR-019-staged-movements.md) §8). El `ledger.movement.closed` de ese movimiento la resuelve (trae `stale_at`; auditado como `discrepancy.update`, actor `system`). Una por movimiento en cualquier estado (índice único, migración recon `0012`); si el cierre llega antes que el aviso, se registra ya resuelta y el aviso tardío no abre nada.

**Discrepancias sin run.** Estas excepciones se crean fuera de un run (o en el run que evaluó el lote), así que toda discrepancia ahora lleva `source_id` y `run_id` puede ser `null` (migración recon `0006`, que rellena `source_id` desde el run de cada fila existente). **Los kinds `balance_mismatch` y `settlement_mismatch` aún no se publican como `recon.discrepancy.detected`**: el evento exige `run_id` y no tiene esos kinds. Se ven por la API y por la cola de vencidas (`overdue=true`).

## Inbox de callbacks de proveedor

Los proveedores (PSP, rieles de payout) además de extractos empujan eventos, y los entregan **al menos una vez**: el mismo evento vuelve por timeouts, reintentos y reenvíos manuales. [ADR-012](../../docs/adr/ADR-012-provider-callback-inbox.md) los recibe sin contar nada dos veces (`recon.provider_callbacks`, migración recon `0007`).

- **Una vez por `(fuente, event_id)`:** `UNIQUE (source_id, event_id)`, con el id que da el proveedor.
- **Duplicado = mismo `event_id` y mismo payload canónico.** El hash cubre `event_type`, `occurred_at` (UTC) y `data` re-codificado con llaves ordenadas y números tal cual; reordenar llaves, cambiar espacios o la zona horaria sigue siendo duplicado. Responde `200` con el callback guardado y suma `duplicates` (y `last_duplicate_at`); no se reprocesa nada. El mismo `event_id` con otro payload es `409`.
- **Primeras entregas concurrentes:** la que pierde el insert único reintenta una vez, encuentra la fila ganadora y queda como duplicada, no como error.
- **Solo `transaction` tiene efecto:** `data = {external_ref, amount (unidades mínimas, string), asset, direction?}` se convierte en una fila del extracto de la fuente, bajo su propio import `callback:<event_id>`; el siguiente run la empareja con la regla de la fuente (ADR-010). Cualquier otro `event_type` se guarda como `ignored`, solo como evidencia.
- **Evidencia inmutable:** el trigger `provider_callbacks_guard` solo deja cambiar `duplicates` y `last_duplicate_at`.
- **Quién llama:** la integración del tenant por la ruta con JWT (`reconciliation:write`), o el proveedor directo por la ruta pública firmada con el secreto de la fuente ([ADR-017](../../docs/adr/ADR-017-public-signed-provider-callbacks.md), abajo). Las dos comparten este inbox.

```bash
TENANT=1f0a6a2e-9c1b-7f2e-8a11-3c5d7e9f0b21
SOURCE=<id de la fuente>

# Primera entrega: 201, status "processed", external_id con la fila creada
curl -s -i -X POST localhost:8083/v1/reconciliation/sources/$SOURCE/callbacks \
  -H "X-Tenant-Id: $TENANT" -H 'Content-Type: application/json' \
  -d '{"event_id":"evt_9f3a1c","event_type":"transaction","occurred_at":"2026-10-19T09:30:00Z",
       "data":{"external_ref":"PSP-TX-20261019-0042","amount":"12500","asset":"USD","direction":"CREDIT"}}'

# Reentrega (aunque cambie el orden de las llaves): 200, "duplicates": 1
curl -s -i -X POST localhost:8083/v1/reconciliation/sources/$SOURCE/callbacks \
  -H "X-Tenant-Id: $TENANT" -H 'Content-Type: application/json' \
  -d '{"event_type":"transaction","event_id":"evt_9f3a1c","occurred_at":"2026-10-19T09:30:00Z",
       "data":{"asset":"USD","amount":"12500","external_ref":"PSP-TX-20261019-0042","direction":"CREDIT"}}'

# Lista (solo los procesados)
curl -s "localhost:8083/v1/reconciliation/sources/$SOURCE/callbacks?status=processed" \
  -H "X-Tenant-Id: $TENANT"
```

### Callbacks públicos firmados (ADR-017)

El proveedor puede llamar directo, sin JWT, a `POST /v1/reconciliation/public/{tenant_id}/sources/{source_id}/callbacks`. Lo autentica el secreto de firma de la fuente (`recon.callback_secrets`, migración recon `0008`):

- **Secreto por fuente:** `POST /sources/{id}/callback-secret` (JWT, `reconciliation:write`) genera `lccb_` + base64url de 32 bytes y lo muestra una sola vez. Se guarda solo cifrado (AES-256-GCM con `LEDGERCORE_MASTER_KEY`, AAD `tenant_id:source_id`; un CHECK rechaza todo lo que no sea un blob `enc:v1:`). Rotar deja el anterior válido 24 h. El audit log registra `callback_secret.create` / `callback_secret.rotate` sin el secreto. Sin master key no se pueden crear (503); en `sandbox-public` el servicio no arranca sin ella.
- **Firma:** `LedgerCore-Timestamp: <segundos unix>` y `LedgerCore-Signature: v1=<hex HMAC-SHA256(secreto, timestamp + "." + cuerpo_crudo)>`; se aceptan varios `v1=` separados por comas (útil al rotar). El timestamp debe estar a ±300 s del reloj del servidor.
- **Mismo camino:** con la firma válida, el cuerpo es el callback canónico de arriba y pasa por el mismo `ReceiveCallback` (dedup, 409, fila del extracto).
- **Sin oráculo:** ids mal formados, tenant o fuente desconocidos, fuente sin secreto, headers ausentes, timestamp viejo o firma mala: todos responden el mismo `401 unauthorized`. El secreto se busca bajo el tenant de la URL (RLS), sin `SECURITY DEFINER`.

```bash
SECRET=$(curl -s -X POST localhost:8083/v1/reconciliation/sources/$SOURCE/callback-secret \
  -H "X-Tenant-Id: $TENANT" | python3 -c 'import json,sys; print(json.load(sys.stdin)["secret"])')
BODY='{"event_id":"evt_pub_1","event_type":"transaction","occurred_at":"2026-10-19T09:30:00Z","data":{"external_ref":"PSP-TX-1","amount":"12500","asset":"USD"}}'
TS=$(date +%s)
SIG=$(printf '%s.%s' "$TS" "$BODY" | openssl dgst -sha256 -hmac "$SECRET" -hex | sed 's/^.* //')
curl -s -i -X POST localhost:8083/v1/reconciliation/public/$TENANT/sources/$SOURCE/callbacks \
  -H 'Content-Type: application/json' -H "LedgerCore-Timestamp: $TS" -H "LedgerCore-Signature: v1=$SIG" \
  --data-binary "$BODY"
```

## Excepciones: dueño, severidad, SLA y antigüedad

Cada discrepancia es una *excepción* con estos campos extra (migración `0004`):

- `severity` (`low|medium|high|critical`): se asigna la de por defecto según el `kind` (`balance_mismatch` → `critical`; `amount_mismatch`, `duplicate` y `settlement_mismatch` → `high`; el resto → `medium`); se cambia con `PATCH`.
- `owner`: handle del responsable (id de usuario, slug de equipo, `api_key:<id>`) o `null` si no tiene. Debe cumplir `^[A-Za-z0-9._:-]{1,128}$`; `""` desasigna. **Nunca un email ni un nombre**: el owner se copia al audit log, y así este se mantiene libre de PII.
- `due_at`: fecha límite del SLA = `created_at` + SLA de la severidad. Cambiar la severidad la recalcula desde `created_at`, así que subir la severidad de una excepción vieja puede dejarla vencida de inmediato.
- `resolved_at`: se fija al pasar a `resolved` y se borra al reabrir (`open`/`investigating`); es no nulo si y solo si `status = resolved`.
- `age_seconds` y `sla_breached`: calculados al leer. La antigüedad se detiene en `resolved_at`; `sla_breached` es `true` si está sin resolver y pasada de `due_at`, o si se resolvió después de `due_at`.

| Severidad | SLA |
|---|---|
| `critical` | 4 h |
| `high` | 24 h |
| `medium` | 72 h |
| `low` | 7 d |

La tabla de SLA es **fija para todos los tenants** por ahora (`domain.SLA`); una política por tenant queda para cuando haga falta. `GET /discrepancies?overdue=true` lista la cola de vencidas (sin resolver y pasadas de `due_at`) y el reporte suma `overdue_discrepancies` por fuente y en los totales. El evento `recon.discrepancy.detected` incluye `severity` y `due_at`. La migración `0004` rellena las filas existentes: severidad por `kind`, `due_at` con la tabla de SLA y `resolved_at` desde el último resolve auditado (o `created_at`).

## Configuración

Ver `.env.example`. Variables: `LEDGERCORE_HTTP_ADDR` (por defecto `:8083`), `LEDGERCORE_DATABASE_URL` (obligatoria), `LEDGERCORE_NATS_URL`, `LEDGERCORE_JWKS_URL` (obligatoria salvo auth deshabilitada), `LEDGERCORE_AUTH_DISABLED`, `LEDGERCORE_AUTO_MIGRATE`, `LEDGERCORE_ENV` (`dev` por defecto o `sandbox-public`), `LEDGERCORE_MASTER_KEY` (32 bytes hex; cifra los secretos de firma de callbacks, obligatoria en `sandbox-public`). OpenTelemetry con las variables estándar `OTEL_*` (sin definir = no-op).

Las migraciones goose van **embebidas** (`embed.FS`) y corren al arrancar si `LEDGERCORE_AUTO_MIGRATE=true`; la tabla de versión de goose vive en `recon.goose_db_version`.

## Desarrollo

```bash
cd services/reconciliation

# Verificación completa
go mod tidy && go build ./... && go vet ./... && go test ./...

# Tests de integración (requieren Postgres; se saltan sin esta variable)
LEDGERCORE_TEST_DATABASE_URL='postgres://ledgercore_app:ledgercore_dev@localhost:5432/ledgercore?sslmode=disable' \
  go test ./internal/adapters/postgres/

# Arrancar en local
LEDGERCORE_AUTH_DISABLED=true LEDGERCORE_AUTO_MIGRATE=true \
LEDGERCORE_DATABASE_URL='postgres://ledgercore_app:ledgercore_dev@localhost:5432/ledgercore?sslmode=disable' \
  go run ./cmd/reconciliation
```

Prueba rápida (auth deshabilitada):

```bash
TENANT=1f0a6a2e-9c1b-7f2e-8a11-3c5d7e9f0b21

# 1. Fuente
curl -s -X POST localhost:8083/v1/reconciliation/sources \
  -H "X-Tenant-Id: $TENANT" -H 'Content-Type: application/json' \
  -d '{"name":"chase-operating","kind":"bank"}'

# 2. Import CSV
curl -s -X POST localhost:8083/v1/reconciliation/imports \
  -H "X-Tenant-Id: $TENANT" \
  -F "source_id=<id de la fuente>" -F "file=@statement.csv"

# 3. Run + reporte
curl -s -X POST localhost:8083/v1/reconciliation/runs \
  -H "X-Tenant-Id: $TENANT" -H 'Content-Type: application/json' \
  -d '{"source_id":"<id de la fuente>"}'
curl -s localhost:8083/v1/reconciliation/reports -H "X-Tenant-Id: $TENANT"
```

## Docker

El contexto de build es la **raíz del monorepo** (necesita `libs/go`):

```bash
docker build -f services/reconciliation/Dockerfile -t ledgercore/reconciliation .
```

Multi-stage `golang:1.27-alpine` → `gcr.io/distroless/static-debian12:nonroot`.
