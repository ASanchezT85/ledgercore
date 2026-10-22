# Maker-checker para ajustes

Un **ajuste** es una transacción con `adjusts_period_id`: corrige un periodo
contable cerrado ([invariants.md](invariants.md), I-10d). Desde la migración
ledger-core `0018` ningún ajuste se escribe directo: sale de ejecutar una
**solicitud de ajuste** que crea una identidad (el *maker*) y aprueban otras
dos distintas (los *checkers*).

> Los lotes grandes (posting groups de hasta 5,000 miembros) usan el mismo
> mecanismo con `POST /v1/posting-group-requests`: ver [batches.md](batches.md).

## Qué es un ajuste y qué no

- **Exigen maker-checker:** todos los asientos con `adjusts_period_id`. Eso
  incluye el mínimo pedido —todo asiento fechado en un periodo `soft_closed`,
  porque ahí solo entran ajustes de ese periodo— y también las correcciones de
  un periodo `hard_closed` fechadas en un periodo abierto. Corregir un periodo
  cerrado es igual de sensible sea cual sea el cierre.
- **No cambian:** las transacciones normales (sin `adjusts_period_id`), los
  drafts, los holds y las reversas. Una reversa es un asiento nuevo fechado hoy
  y nunca lleva `adjusts_period_id`, así que deshacer un ajuste ya ejecutado no
  pide aprobación (igual que antes de `0018`). La demo no usa ajustes.
- **Opcional:** una solicitud sin `adjusts_period_id` es válida y se ejecuta
  como asiento normal que pasó por cuatro ojos. No hay *flag* por libro para
  exigirlo siempre: obligaría a decidir qué pasa con reversas, holds y drafts.
  Se agrega cuando un cliente lo pida.

Un ajuste enviado a `POST /v1/transactions` responde 422 `approval_required`
(si además viola las reglas de periodo, gana el error de periodo). Un ajuste
nunca es un draft: con `status: draft` responde 400 `validation_failed` antes
que cualquier otra regla, porque ni siquiera una solicitud aprobada lo
escribiría así.

## Flujo

```
maker:    POST /v1/adjustment-requests                 -> pending, request_hash
checker1: POST /v1/adjustment-requests/{id}/approve    {request_hash}
checker2: POST /v1/adjustment-requests/{id}/approve    {request_hash} -> approved
cualquiera: POST /v1/adjustment-requests/{id}/execute  -> 201 transacción (posted)
```

- **Crear:** la solicitud lleva la transacción propuesta completa: `ledger_id`,
  `postings`, `metadata`, `effective_at` (obligatoria: la fecha es parte de lo
  que se aprueba), `adjusts_period_id`, `reference`, `description` e
  `idempotency_key`. Se valida como una transacción (cuadre, cuentas activas y
  hoja, lista blanca de metadata, reglas de periodo) y queda `pending`. Misma
  key y mismo contenido = replay (200); misma key con otro contenido = 409
  `idempotency_conflict`.
- **Aprobar:** cada checker manda el `request_hash` que revisó. El maker no
  puede aprobar (403 `self_approval`), cada identidad aprueba una sola vez
  (409 `conflict`) y el hash debe ser el de la solicitud (409
  `request_hash_mismatch`). La segunda aprobación la pasa a `approved`.
- **Ejecutar:** escribe la transacción **`posted`, en un paso**, nunca un
  draft (ADR-009), por el camino normal (periodos, lista
  blanca, sobregiro, cadena de hashes) con idempotency key
  `adjustment-request:<id>`, y enlaza solicitud ↔ transacción
  (`transaction_id` en la solicitud, `adjusts_period_id` en la transacción).
  Exactamente una vez: una segunda ejecución, también concurrente, devuelve la
  misma transacción con `X-Idempotent-Replay: true`. Si la transacción se
  rechaza (p. ej. el periodo pasó a `hard_closed` después de aprobar) la
  solicitud sigue `approved` y se puede cancelar.
- **Partidas de conciliación en soft close (6.20):** si el libro activó
  `auto_approve_reconciliation` (`PUT /v1/ledgers/{id}/adjustment-policy`), una
  solicitud con `origin: {source_id, external_ref}` (solo una key con el scope
  `ledger:reconciliation_source`) fechada en el periodo `soft_closed` que
  ajusta la aprueba la regla (`system:reconciliation_rule`, auditado como
  `adjustment_request.auto_approve`) y se ejecuta en la misma llamada. El resto
  sigue con dos checkers; un `hard_closed` no acepta nada. Una línea del
  extracto se reserva una sola vez por libro.
  ([ADR-029](adr/ADR-029-period-close-checklist.md), addendum).
- **Cierre del periodo:** un hard close no deja varada una solicitud
  `pending` o `approved` fechada en el periodo: responde 409
  `period_pending_adjustments`, salvo `force: true` con `reason` auditado
  (6.19, [ADR-029](adr/ADR-029-period-close-checklist.md)). El checklist de
  cierre (`GET /v1/periods/{id}/close-checklist`) las lista antes.
- **Rechazar / cancelar:** `pending` → `rejected`; `pending` o `approved` →
  `cancelled`. Ambos finales. Detener una solicitud no mueve dinero, por eso
  no pide un segundo actor.

Estados, solo hacia adelante:

```
pending ──2 aprobaciones──> approved ──execute──> executed
   │                           │
   ├──reject──> rejected       └──cancel──> cancelled
   └──cancel──> cancelled
```

Cada paso que cambia algo deja una fila en `audit_log` en la misma transacción
(`adjustment_request.create`, `.approve`, `.reject`, `.cancel`, `.execute`,
[audit-log.md](audit-log.md)); los replays no dejan fila. La fila guarda
estado, número de aprobaciones y `request_hash`, nunca el contenido (la
metadata puede ser sensible).

## Actores

El actor es la identidad del token: el `sub` del JWT, `api_key:<id>`, el mismo
que registra la auditoría (`audit.ActorFromContext`). Maker y checkers deben
ser **API keys distintas**. Con auth deshabilitada (solo dev) todos son
`system` y nadie puede aprobar: es lo esperado.

## `request_hash`

SHA-256 de la forma canónica de la solicitud, calculado por la base al
insertarla (`adjustment_request_canonical`, migración `0018`); lo que mande el
cliente se ignora. Una línea por campo, terminada en `\n`, texto libre en hex
UTF-8 como en la cadena de hashes ([ledger-hash-chain.md](ledger-hash-chain.md)):

```
ledgercore.adjustment_request.v1
idempotency_key=<hex>
ledger=<uuid>
effective_at=<UTC con microsegundos, 2026-09-30T23:00:00.000000Z>
adjusts_period=<uuid o vacío>
reference=<hex>
description=<hex>
posting=<account_id>|<asset>|<DEBIT|CREDIT>|<monto en unidades menores>   (ordenadas, collation C)
meta=<hex clave>|<hex valor>                                              (ordenadas, collation C)
```

Cualquiera puede recalcularlo desde `GET /v1/adjustment-requests/{id}` o en SQL:

```sql
SELECT encode(sha256(convert_to(adjustment_request_canonical(idempotency_key, ledger_id,
         effective_at, adjusts_period_id, reference, description, postings, metadata), 'UTF8')), 'hex')
FROM ledger.adjustment_requests WHERE id = '<uuid>';
```

Incluye la idempotency key (así un replay da el mismo hash y una key reusada
con otro contenido, otro) y no incluye el id ni el maker.

## Qué hace cumplir la base

La aplicación responde primero con errores tipados; la base sostiene lo mismo
para cualquier escritor, SQL directo incluido:

- `adjustment_requests_hash`: toda solicitud nace `pending`, sin
  `transaction_id`, con el hash de su contenido.
- `adjustment_requests_guard`: el contenido (postings, metadata, fechas,
  hash, maker…) es inmutable; el estado solo avanza; `approved` exige dos
  aprobaciones; `executed` exige el enlace a la transacción (CHECK); no se
  borra salvo por la purga de tenant.
- `adjustment_approvals`: `PRIMARY KEY (request_id, approver)` (dos
  aprobaciones = dos actores), `CHECK (approver <> maker)` y foreign key a
  `(id, request_hash, maker)` de la solicitud (se aprueba el hash que la
  solicitud tiene y su maker real). Solo se aprueba una solicitud `pending`.
  Append-only.
- `transactions_require_approval`: un `INSERT` en `transactions` con
  `adjusts_period_id` exige una solicitud `executed` enlazada a esa
  transacción, del mismo libro, periodo y fecha.
- `transactions_adjustment_not_draft` (migración `0024`): un ajuste nunca es
  `draft`, aunque quien escribe marque la solicitud `executed` a mano. Es
  `NOT VALID`: no revisa las filas anteriores a `0018`, que igual se pueden
  postear o descartar.

La base no puede saber quién está detrás de una conexión: hace cumplir la
estructura (actores distintos, hash, orden); las identidades las pone la API.

## Operación

- Migración ledger-core `0018`, sin backfill ni comando post-deploy. Los
  ajustes existentes (anteriores a `0018`) no se tocan.
- Rollback: el `Down` se niega si existe alguna solicitud (son la evidencia de
  cada ajuste).
- La purga de tenants sandbox borra aprobaciones y solicitudes antes que las
  transacciones.
