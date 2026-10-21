# Aviso del proveedor a ledger: qué llave usar

Un proveedor (PSP, banco, riel de pagos) avisa que entró un depósito o que cambió un
pago, y ese aviso llega por callback. La bandeja de callbacks **no registra nada en el
ledger**: solo crea una fila de extracto para conciliar ([ADR-012](adr/ADR-012-provider-callback-inbox.md),
endpoint público en [ADR-017](adr/ADR-017-public-signed-provider-callbacks.md)). Quien
acredita al titular es la integración del cliente, y la llave con la que lo hace decide
si el mismo depósito puede acreditarse dos veces.

## El flujo

| Paso | Quién | Qué pasa |
|---|---|---|
| 1. **Aviso** | Proveedor | Envía el evento con su `event_id` al callback del source, firmado con el secreto del source (ADR-017) o relayado por la integración con JWT. |
| 2. **Bandeja** | LedgerCore (reconciliación) | Deduplica por `(source, event_id)`. Un `transaction` se guarda como fila de extracto con `external_ref`, `amount` y `asset`. Cualquier otro tipo queda `ignored`. |
| 3. **Integración** | Cliente | Lee el mismo aviso, verifica al proveedor y acredita al titular con `POST /v1/transactions` (o `POST /v1/posting-events` si el depósito sigue una regla de posteo). La llave de idempotencia es la referencia del banco. |
| 4. **Conciliación** | LedgerCore (reconciliación) | El siguiente run casa la fila del extracto con el asiento del ledger por `external_ref`. |

Los pasos 2 y 3 son independientes. La bandeja puede recibir un aviso que la integración
nunca acredite (un evento que no corresponde a ningún cliente), y la integración puede
acreditar algo que la bandeja no vea todavía. La conciliación es la que los compara.

## La regla: la llave es la referencia del banco

```
POST /v1/transactions
{ "ledger_id": "...", "idempotency_key": "BX-DEP-60", "postings": [ ... ] }
```

La llave de idempotencia es el `external_ref` (la referencia que el banco asigna al
movimiento), **nunca** el `event_id` del aviso. El proveedor genera un `event_id` por
entrega, así que un reenvío del mismo depósito trae otro id. El banco, en cambio, asigna
una sola referencia a cada movimiento.

| Llave | Primer aviso (`evt-1`) | Reenvío del mismo depósito (`evt-2`) | Resultado |
|---|---|---|---|
| `event_id` | `201`, Ana +60 | `201`, Ana +60 otra vez | **Cobra dos veces** |
| `external_ref` | `201`, Ana +60 | `200` + `X-Idempotent-Replay: true` | Un solo crédito |

En la simulación del 21/10 (`sim_custody.py`, Banco X), el depósito BX-DEP-60 llegó dos
veces con event ids distintos. Con la referencia del banco como llave, el ledger
acreditó una vez. La única razón por la que no se cobró dos veces fue esa elección de
llave, no la bandeja.

Consecuencias de la regla:

- Un reenvío con el mismo `event_id` y el mismo contenido es un duplicado de la bandeja
  (`duplicates` sube, `200`). Nada se procesa dos veces.
- Un reenvío con otro `event_id` **sí** entra a la bandeja como fila nueva. Por eso la
  llave del ledger tiene que ser la referencia del banco, no el id del aviso.
- La misma `external_ref` con otro monto o cuenta responde `409 idempotency_conflict`. No
  se reutiliza una llave para otro movimiento.

## Qué hacer con un `duplicate` en la conciliación

La conciliación marca `duplicate` cuando dos filas del mismo extracto comparten
`external_ref`: la primera casa normalmente y las siguientes quedan como hallazgo, sin
casarse. Es el caso de un reenvío que entró con otro `event_id`.

No confundir con el contador `duplicates` de la bandeja: ese cuenta reenvíos con el
mismo `event_id`. El `duplicate` de conciliación es una discrepancia sobre filas del
extracto.

Procedimiento:

1. **No crear un asiento nuevo** por esa fila.
2. **Confirmar en el ledger** que hay una sola transacción con esa llave (la
   `external_ref` del banco).
3. **Confirmar con el banco** que la segunda fila es el mismo movimiento reenviado.
4. **Cerrar la discrepancia** con `PATCH /v1/reconciliation/discrepancies/{id}` y
   `status: "resolved"`, con una `resolution_note` que diga que fue un reenvío.

Si el banco pagó de verdad dos veces, es un depósito nuevo con su propia referencia.
Acredítalo con esa referencia como llave, nunca con la anterior. Si el saldo de custodia
no cuadra después, la conciliación lo reporta como `balance_mismatch`.

## Limitación: `payout.status` no confirma nada

El callback público procesa solo `event_type = transaction`
([ADR-017](adr/ADR-017-public-signed-provider-callbacks.md)). Un evento `payout.status`
queda guardado como `ignored`, sin efecto. No sirve para confirmar un pago en camino.

Para confirmar un retiro enviado, la integración registra el paso de confirmación o de
reversa, como describe [`payouts-en-vuelo.md`](payouts-en-vuelo.md#qué-sigue-siendo-trabajo-del-llamador).
Usa la referencia del banco como llave en ese paso también.

## Enlaces

- [`payouts-en-vuelo.md`](payouts-en-vuelo.md): la receta del retiro enviado, que usa la misma llave.
- [ADR-012](adr/ADR-012-provider-callback-inbox.md) y [ADR-017](adr/ADR-017-public-signed-provider-callbacks.md): la bandeja y el endpoint público.
- [invariants.md, I-11d](invariants.md#i-11d--a-provider-event-reaches-the-statement-at-most-once): un evento del proveedor llega al extracto como máximo una vez.
