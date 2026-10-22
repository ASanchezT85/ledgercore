# ledger-core

Motor transaccional de doble entrada de LedgerCore. Es la fuente de verdad
contable: libros (ledgers), cuentas, transacciones balanceadas, holds
(autorizaciones en dos fases), balances por activo y balanza de comprobación.

- **Módulo:** `github.com/ASanchezT85/ledgercore/services/ledger-core`
- **Puerto:** `8081`
- **Schema Postgres:** `ledger` (jamás toca otros schemas)
- **Contrato API:** `contracts/openapi/ledger.v1.yaml`
- **Eventos:** `contracts/events/*.schema.json`

## Arquitectura (hexagonal)

```
cmd/server/               arranque, configuración, wiring
internal/domain/          entidades y reglas puras (sin infraestructura)
internal/app/             casos de uso + puerto de persistencia (Store)
internal/adapters/http/   handlers, vistas del contrato y router (net/http + ServeMux)
internal/adapters/postgres/  repositorios pgx, migraciones goose embebidas
internal/adapters/outbox/    poller que publica el outbox a NATS JetStream
```

Reglas centrales del dominio:

- `ValidateBalanced(postings)`: por **cada** activo, la suma de débitos es
  igual a la suma de créditos; mínimo 2 postings; montos > 0; sin overflow
  de int64. El dinero siempre es entero en unidades mínimas (`libs/go/money`),
  nunca float.
- `Reverse(tx)`: genera la transacción espejo (direcciones invertidas,
  referencia `reversal-of:<id>`) y enlaza ambas.

## Garantías

- **Atomicidad:** `CreateTransaction` escribe transacción + postings +
  `account_balances` + evento en el outbox + registro de idempotencia en la
  **misma** transacción de base de datos. Todo o nada.
- **Idempotencia:** `idempotency_key` único por tenant. Reintentos devuelven
  la respuesta original con `X-Idempotent-Replay: true` y status 200.
- **Inmutabilidad:** triggers en Postgres impiden UPDATE/DELETE de `postings`
  y solo permiten las transiciones válidas de `transactions`
  (`draft→posted`, `posted→reversed`). Escotilla de mantenimiento documentada
  en la migración: `SET ledger.allow_maintenance = '1'` (solo reparaciones
  manuales controladas).
- **Multi-tenant:** todas las tablas de negocio llevan `tenant_id` con RLS
  (`tenant_isolation`); cada operación corre dentro de
  `pgxutil.WithTenantTx`, que hace `SET LOCAL app.tenant_id`.
- **Eventos:** patrón outbox. El poller (cada 500 ms, lotes de 100 con
  `FOR UPDATE SKIP LOCKED`) publica a NATS JetStream con `MsgId` = id del
  evento, así el broker deduplica reentregas. Sin `LEDGERCORE_NATS_URL`, el
  servicio funciona y los eventos quedan acumulados en la tabla.
- **Vencimiento de holds:** un barrido (cada `LEDGERCORE_HOLD_SWEEP_INTERVAL`)
  pasa a `expired` cada hold activo con `expires_at` vencido, libera su
  reserva y emite `ledger.hold.expired`, uno por transacción de su tenant
  ([ADR-016](../../docs/adr/ADR-016-hold-expiry.md)). Capturar o liberar un
  hold vencido es 409 `hold_expired`.

## Endpoints

Bajo `/v1` (autenticado con JWT EdDSA contra el JWKS de identity, o con el
header `X-Tenant-Id` si `LEDGERCORE_AUTH_DISABLED=true`):

| Método y ruta | Descripción |
|---|---|
| `POST /v1/ledgers` · `GET /v1/ledgers` · `GET /v1/ledgers/{id}` | Libros |
| `PUT /v1/ledgers/{id}/fx-policy` | `require_fx_quote`: con él activo, una transacción en más de un activo (y una transferencia entre ledgers que convierte) exige cotización — `fx_quote_required` ([ADR-018](../../docs/adr/ADR-018-fx-quote-required.md)) |
| `PUT /v1/ledgers/{id}/metadata-policy` | Lista blanca de claves de metadata del libro ([docs](../../docs/metadata-y-cobertura.md)) |
| `PUT /v1/ledgers/{id}/movement-policy` | `stale_movement_after` (duración como `"720h"`, o `null` = apagado, el default): un movimiento abierto más tiempo que eso se reporta una vez con `ledger.movement.stale` y queda con `stale_at` ([ADR-019](../../docs/adr/ADR-019-staged-movements.md) §8) |
| `PUT /v1/ledgers/{id}/custody-policy` | `loss_allocation` (`pro_rata_pool` o `by_provider`), sin valor por defecto: cómo se reparte la pérdida de un proveedor es una decisión legal del tenant ([ADR-020](../../docs/adr/ADR-020-one-wallet-provider-exposure.md)) |
| `GET /v1/ledgers/{id}/provider-exposure` | Por proveedor y activo: `custody` (dinero de clientes), `claims`, `own` (dinero de la plataforma) y `payable`, más los `breaks` de respaldo (`ledger_shortfall`, `negative_custody` y, con `by_provider`, `provider_shortfall`); `?as_of=` como `/coverage`. Funciona sin `loss_allocation` |
| `GET /v1/ledgers/{id}/exposure-matrix` | Matriz proveedor × titular calculada al leer según `loss_allocation`: `pro_rata_pool` reparte el saldo de cada titular por custodia; sin regla `409 loss_allocation_not_configured`; `by_provider` es un recorrido de los movimientos en orden de commit (ADR-020 §2) |
| `GET /v1/ledgers/{id}/coverage` | Cobertura de fondos de clientes por activo: activos `customer` ≥ pasivos `customer`; con `?as_of=` se reconstruye a esa fecha con el `fund_class` vigente entonces |
| `POST /v1/ledgers/{id}/coverage-snapshots` · `GET /v1/ledgers/{id}/coverage-snapshots` · `GET /v1/coverage-snapshots/{id}` | Foto inmutable del reporte de cobertura a un `as_of`, con `snapshot_hash`; el ancla diaria publica la última de cada libro |
| `POST /v1/accounts` · `GET /v1/accounts` · `GET /v1/accounts/{id}` | Cuentas; `transit: true` al crearla marca una cuenta de tránsito (no cambia después; [ADR-019](../../docs/adr/ADR-019-staged-movements.md)) |
| `PATCH /v1/accounts/{id}` | Congelar, descongelar o cerrar una cuenta, o cambiar `allow_negative` o `fund_class` |
| `GET /v1/accounts/{id}/balances` | Balances por activo (posted/pending/available/held) |
| `GET /v1/accounts/{id}/entries` | Postings de la cuenta (paginación keyset) |
| `POST /v1/transactions` | Crear (posted por defecto, o draft) — idempotente |
| `GET /v1/transactions` · `GET /v1/transactions/{id}` | Consulta |
| `POST /v1/transactions/{id}/post` | draft → posted (idempotente si ya está posted) |
| `POST /v1/transactions/{id}/discard` | draft → discarded: libera el pending, no entra a la cadena de hash (auditado, idempotente) |
| `POST /v1/transactions/{id}/reverse` | Crea y postea la transacción espejo |
| `POST /v1/periods` · `GET /v1/periods?ledger_id=...` | Periodos contables del libro (contiguos, nacen `open`) |
| `PATCH /v1/periods/{id}` | `open` → `soft_closed` → `hard_closed`, solo hacia adelante (auditado) |
| `POST /v1/adjustment-requests` · `GET /v1/adjustment-requests?ledger_id=...` · `GET /v1/adjustment-requests/{id}` | Maker-checker: solicitud de ajuste inmutable con `request_hash` ([docs/maker-checker.md](../../docs/maker-checker.md)) |
| `POST /v1/adjustment-requests/{id}/approve` · `/reject` · `/cancel` · `/execute` | Dos aprobadores distintos del autor, una sola ejecución (todo auditado) |
| `POST /v1/holds` · `GET /v1/holds/{id}` | Reservar fondos (verifica available) |
| `POST /v1/holds/{id}/capture` · `POST /v1/holds/{id}/release` | Ciclo de vida del hold |
| `POST /v1/fx-quotes` · `GET /v1/fx-quotes/{id}` | Cotizaciones FX inmutables: 1 unidad del activo base = `rate` unidades del activo cotizado ([ADR-013](../../docs/adr/ADR-013-posting-groups-and-fx-quotes.md)) |
| `POST /v1/posting-groups` · `GET /v1/posting-groups/{id}` | Grupo de ≥ 2 transacciones de un solo activo escritas atómicamente, opcionalmente con la cotización y la cuenta de conversión (`fx`) — idempotente por grupo |
| `POST /v1/posting-rules` · `GET /v1/posting-rules?ledger_id=...[&event_type=...]` · `GET /v1/posting-rules/{id}` | Reglas de posteo versionadas e inmutables: mapean un `event_type` canónico a las líneas de una transacción ([ADR-014](../../docs/adr/ADR-014-versioned-posting-rules.md)) |
| `POST /v1/posting-events` · `GET /v1/posting-events/{id}` | Registra un evento canónico a través de su regla en una transacción posteada (`posting_rule_id`) — idempotente por `idempotency_key` |
| `POST /v1/ledger-transfers` · `GET /v1/ledger-transfers/{id}` | Transferencia entre dos ledgers del tenant: una transacción posteada por ledger, atómicas, cuyas cuentas *due* se eliminan (`transfer_id`, `transfer_unbalanced`) — idempotente por `idempotency_key`; acepta `fx: {quote_id, account_id}` como un posting group ([ADR-015](../../docs/adr/ADR-015-transfers-between-ledgers.md), [ADR-018](../../docs/adr/ADR-018-fx-quote-required.md)) |
| `POST /v1/movements` · `GET /v1/movements?ledger_id=...[&status=...][&type=...][&reference=...][&opened_before=...][&opened_after=...]` · `GET /v1/movements/{id}` · `POST /v1/movements/{id}/close` | Movimiento escalonado: una operación del tenant en un ledger, que nace `open` — idempotente por `idempotency_key`; `status=open` lista todo lo que no ha terminado. Las escrituras la etiquetan con `movement: {id, stage}` (transacciones, holds y su capture/release, reversas, eventos y grupos). El cierre (`outcome`, o `movement.close` en la última escritura) libera sus holds y registra el tránsito sobrante en `transit_residual`, que solo la etapa `correct` lleva a cero (I-14; [ADR-019](../../docs/adr/ADR-019-staged-movements.md), pasos 1-5 de 6) |
| `GET /v1/trial-balance?ledger_id=...` | Balanza de comprobación con totales por activo |
| `GET /v1/statements` · `GET /v1/provider-positions` | **501** — hitos futuros |

Fuera de auth: `GET /healthz` (liveness) y `GET /readyz` (ping a Postgres).

Los montos viajan como string de int64 en unidades mínimas
(`{"asset":"USD","amount":"10000"}` = USD 100.00), según el contrato.

## Configuración

| Variable | Descripción |
|---|---|
| `LEDGERCORE_HTTP_ADDR` | Dirección de escucha (default `:8081`) |
| `LEDGERCORE_DATABASE_URL` | **Obligatoria.** Postgres 17; el pool fija `search_path=ledger` |
| `LEDGERCORE_NATS_URL` | NATS JetStream; vacía = poller del outbox apagado |
| `LEDGERCORE_JWKS_URL` | JWKS de identity para validar tokens |
| `LEDGERCORE_AUTH_DISABLED` | `true` solo en dev: tenant por header `X-Tenant-Id` |
| `LEDGERCORE_AUTO_MIGRATE` | `true` = aplica migraciones goose al arrancar |
| `LEDGERCORE_STALE_SWEEP_INTERVAL` | Cada cuánto se buscan movimientos abiertos más tiempo que el `stale_movement_after` de su libro y se publica `ledger.movement.stale` una vez por movimiento (default `5m`, [ADR-019](../../docs/adr/ADR-019-staged-movements.md) §8) |
| `LEDGERCORE_BACKING_CHECK_INTERVAL` | Cada cuánto se revisa el respaldo de los fondos de clientes en cada libro con cuentas de proveedor y se publica `ledger.provider_backing.broken` por cada descuadre (default `5m`, [ADR-020](../../docs/adr/ADR-020-one-wallet-provider-exposure.md)) |
| `LEDGERCORE_INTERCOMPANY_CHECK_INTERVAL` | Cada cuánto se revisa, por tenant con transferencias entre libros, que las cuentas due-to / due-from de cada transferencia eliminen por activo (reversas incluidas) y se publica `ledger.intercompany.checked` con las que no (default `10m`, [ADR-015](../../docs/adr/ADR-015-transfers-between-ledgers.md)) |
| `LEDGERCORE_HOLD_SWEEP_INTERVAL` | Cada cuánto el barrido pasa a `expired` los holds vencidos (default `1m`, [ADR-016](../../docs/adr/ADR-016-hold-expiry.md)) |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OpenTelemetry estándar; sin definir = no-op |

Ver `.env.example` (credenciales solo de desarrollo).

## Reconstruir las proyecciones de saldo

`account_balances` se deriva de los postings y de los holds activos. Si se
desvía (un `UPDATE` manual, un bug), el subcomando `rebuild-balances` lo
recalcula, con el mismo rol de base que el servicio y sin abrir ningún puerto:

```bash
# dry run: solo reporta el drift (una línea JSON por fila + resumen)
docker compose exec ledger-core /ledger-core rebuild-balances -tenant <uuid> -ledger <uuid>
# corrige; -account <uuid> limita a una cuenta del libro
docker compose exec ledger-core /ledger-core rebuild-balances -tenant <uuid> -ledger <uuid> -apply
```

Con `-apply` primero se verifica la cadena de hashes del libro (la misma
comprobación que `verify-chain`), dentro de la transacción que reescribe las
filas. Si la cadena tiene rupturas, el comando se niega: no escribe nada,
imprime un resumen `refused` con la primera ruptura y sale con código 1. Un
drift con la cadena rota puede ser la huella de una edición hecha por fuera de
los guardas, y reconstruir la borraría. El dry run no se niega: su resumen trae
`chain_breaks` y `first_break`.

Para aplicar igual hace falta `-force` con un motivo obligatorio:

```bash
docker compose exec ledger-core /ledger-core rebuild-balances -tenant <uuid> -ledger <uuid> -apply -force -reason "<motivo>"
```

La fila `balances.rebuild` registra `forced`, `reason` y `chain_breaks`.

Toma los locks del posteo en su orden (libro, cuentas por id, filas de saldo)
y reescribe todo en una transacción; correrlo dos veces no cambia nada. Con
`-apply` bloquea los movimientos de las cuentas afectadas mientras dura. Cada
corrida con `-apply` queda en la auditoría.

## Auditoría

Las acciones privilegiadas (PATCH de cuentas, holds, `rebuild-balances -apply`,
purga de tenant) dejan una fila en `audit_log`, en la misma transacción. Para
leerla (ver [`docs/audit-log.md`](../../docs/audit-log.md)):

```bash
docker compose exec ledger-core /ledger-core audit-log -tenant <uuid> [-from 2026-10-01T00:00:00Z] [-to …]
```

## Cadena de hashes del diario y anclaje

Cada asiento posteado lleva `journal_number` (secuencia sin huecos por libro),
`prev_hash` y `entry_hash` (SHA-256 de su forma canónica, que incluye el hash
anterior). Se asignan al COMMIT, con lock por libro (migración `0014`). Para
verificar un libro y anclar los heads fuera de la base:

```bash
# recalcula la cadena; una línea JSON por eslabón roto + resumen; exit 1 si está rota
docker compose exec ledger-core /ledger-core verify-chain -tenant <uuid> -ledger <uuid>
# head de cada libro de los tenants dados (JSON lines, formato ledgercore.anchor.v1)
docker compose exec -T ledger-core /ledger-core anchor-heads -tenant <uuid>[,<uuid>...] > anchor.jsonl
# verifica además contra un ancla publicada antes
docker compose exec -T ledger-core /ledger-core verify-chain -tenant <uuid> -ledger <uuid> -anchor - < anchor.jsonl
```

Formato canónico, problemas que reporta y runbook del anclaje diario:
[`docs/ledger-hash-chain.md`](../../docs/ledger-hash-chain.md).

## Desarrollo

```bash
cd services/ledger-core
go mod tidy && go build ./... && go vet ./... && go test ./...
```

- Los tests de dominio no necesitan base de datos.
- Los tests de integración se saltan si `LEDGERCORE_TEST_DATABASE_URL` no
  está definida; con ella, migran el schema `ledger` y se aíslan por tenant
  (UUID nuevo por test), sin truncar tablas compartidas.

La imagen Docker es multi-stage (`golang:1.27-alpine` →
`gcr.io/distroless/static-debian12`) y se construye desde la **raíz** del
repo:

```bash
docker build -f services/ledger-core/Dockerfile -t ledgercore/ledger-core .
```

## Pendientes conocidos

- `GET /v1/statements` y `GET /v1/provider-positions` devuelven 501.
- El parámetro `as_of` de la balanza de comprobación se ignora: siempre se
  calcula sobre los balances actuales.
