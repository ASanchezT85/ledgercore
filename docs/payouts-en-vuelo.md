# Payout en vuelo: cómo registrar un retiro enviado al banco

Un retiro que ya salió hacia el banco y espera confirmación **no se modela con un
hold**. Se modela con una cuenta de pasivo `liabilities:payouts_in_flight:<proveedor>`.
El escenario `Q` de [`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh)
ejecuta las tres ramas contra un LedgerCore real.

## La receta

| Momento | Transacción |
|---|---|
| **Al enviar** | débito `wallet` (monto + comisión) / crédito `payouts_in_flight:<prov>` (monto) / crédito `revenue:fees` (comisión) |
| **Al confirmar el banco** | débito `payouts_in_flight:<prov>` / crédito custodia del proveedor (`assets:custody:<prov>`) |
| **Si el banco rechaza** | `POST /v1/transactions/{id}/reverse` sobre la transacción de envío (devuelve también la comisión) |

Ejemplo, retiro de 600 con comisión de 10 desde una wallet de 1000:

```
envío       Dr wallet 610      Cr payouts_in_flight 600   Cr revenue:fees 10
confirmar   Dr payouts_in_flight 600                      Cr custody 600
```

Usar una llave de idempotencia derivada de la referencia del banco (no del id de un
evento) en cada paso, para que un reintento del callback no duplique el movimiento.

## Por qué no un hold

Un hold es una autorización corta ([ADR-016](adr/ADR-016-hold-expiry.md)): tiene `expires_at`, y al vencer el
sweeper libera los fondos. Con un retiro ya enviado eso rompe tres cosas:

- **Doble gasto.** Si el banco tarda más que el hold, los fondos quedan libres, el
  cliente los gasta (por ejemplo por P2P) y la confirmación ya no se puede
  registrar: `hold_expired` con `hold_id`, `insufficient_funds` sin él.
- **Retiro contra su propio hold.** Una transacción sobre la misma wallet que
  nombra el hold lo captura; una que no lo nombra choca con él.
- **Nada que mirar.** Un hold no mueve dinero: ni `/coverage` ni los saldos
  contables reflejan que el retiro ya salió.

Con `payouts_in_flight`:

- **No vence.** El saldo en vuelo sigue ahí hasta que alguien lo confirma o lo revierte.
- **No hay doble gasto.** Los fondos ya no están en la wallet: `available` baja en el
  momento del envío y un pago posterior es `insufficient_funds`.
- **`/coverage` queda bien.** La cuenta es un pasivo `liability` (por defecto
  `fund_class: customer`), así que el monto en vuelo sigue contando como deuda con
  clientes, y la custodia del proveedor sigue respaldándola hasta la confirmación.
  Al confirmar, bajan los dos lados.
- **La confirmación no toca la wallet.** Se registra aunque la wallet esté
  congelada (`frozen`). Enviar un retiro desde una wallet congelada sí se rechaza
  (`account_inactive`), que es lo correcto. Si el banco ya pagó un retiro de una
  wallet que se congeló después, se registra con `frozen_override` (scope
  `ledger:frozen_override`, motivo obligatorio, con fila de auditoría); ver
  [invariants.md](invariants.md#i-10b--only-active-accounts-move).

## Qué sigue siendo trabajo del llamador

- **El rechazo debe llegar antes que la confirmación.** Una vez confirmado, revertir el
  envío fallaría (`payouts_in_flight` quedó en 0 y no admite saldo negativo); un
  retiro devuelto después por el banco es un movimiento nuevo.
- **Solo `transaction` se procesa en el callback público de conciliación**
  ([ADR-017](adr/ADR-017-public-signed-provider-callbacks.md)): un evento `payout.status` queda `ignored` y no confirma nada
  por sí solo. Quien recibe el callback registra el paso de confirmación o de reversa.
  La llave de esos avisos está en [aviso del proveedor a ledger](aviso-proveedor-a-ledger.md).
- **Una cuenta `payouts_in_flight` por proveedor** (y por activo, si el proveedor
  opera más de uno), para que cada saldo en vuelo se concilie contra un banco.

## Cuándo sí usar un hold

Autorizaciones que se capturan o se liberan en minutos u horas: una tarjeta, un
checkout, una reserva. Ahí el vencimiento es una función, no un riesgo
(escenarios `D` y `N`).
