# Catálogo de errores de la API

Todos los servicios de LedgerCore (identity, ledger-core, reconciliation,
webhooks) devuelven los errores 4xx/5xx con un único formato:

```json
{
  "error": {
    "code": "validation_failed",
    "message": "explicación legible; nunca la parsees",
    "request_id": "9f1b2c3d4e5f60718293a4b5c6d7e8f9"
  }
}
```

- `code`: código estable en snake_case. Es la ÚNICA parte del error sobre la
  que un cliente debe ramificar.
- `message`: texto para humanos. Puede cambiar sin aviso.
- `request_id`: id de correlación de la petición. Siempre presente; es el
  mismo valor de la cabecera `X-Request-Id` (propagada si el cliente la
  envía, generada si no). Inclúyelo en cualquier reporte de soporte.

Ningún error expone detalles internos (SQL, stack traces, rutas de archivo).
Los errores inesperados se registran con detalle en los logs del servicio y
al cliente sólo le llega `internal`.

## Códigos

| Código | HTTP | Significado |
|---|---|---|
| `validation_failed` | 400 | Entrada malformada o semánticamente inválida (JSON inválido, campo desconocido, **parámetro de consulta desconocido** —el mensaje lo nombra—, UUID mal formado, límite no numérico, `from` posterior a `as_of`…). |
| `invalid_cursor` | 400 | El `?cursor=` de paginación no es un cursor emitido por la API. Usa siempre el `next_cursor` literal de la página anterior. |
| `unauthorized` | 401 | Credenciales ausentes o inválidas (token faltante/expirado, API key desconocida o revocada, tenant sin contexto, token de admin incorrecto). |
| `forbidden` | 403 | Autenticado pero sin permiso para la operación (reservado; hoy los scopes se validan de forma binaria en el gateway). |
| `signature_missing` | 401 | Una petición firmada (ADR-023) no trae las cuatro cabeceras `X-Api-Key`, `X-Timestamp`, `X-Nonce` y `X-Signature`. |
| `signature_invalid` | 401 | La firma no corresponde: método, host, ruta, query, `Idempotency-Key` o cuerpo distintos de los firmados, llave desconocida, secreto equivocado, nonce con formato inválido o escape `%` malformado. El mensaje no dice cuál de ellos, a propósito. |
| `timestamp_skew` | 401 | `X-Timestamp` está a más de 300 s del reloj del servidor (en cualquier sentido). Sincroniza el reloj del cliente (NTP) y vuelve a firmar. |
| `nonce_reused` | 401 | Ese `X-Nonce` ya se usó con esa credencial en los últimos 600 s: es un replay, o el cliente reintenta con el mismo nonce. Cada intento lleva un nonce nuevo (y, si es una operación de dinero, la misma `Idempotency-Key`). |
| `credential_expired` | 401 | La credencial pasó su `expires_at`. Se revela solo a quien firma bien (conoce el secreto). Rota o crea otra. |
| `credential_revoked` | 401 | La credencial fue revocada. Se revela solo a quien firma bien. |
| `environment_mismatch` | 403 | La credencial es de otro ambiente que el despliegue (`sandbox` contra producción o al revés). Las credenciales están selladas por ambiente. |
| `ip_not_allowed` | 403 | La credencial tiene una lista de IPs permitidas en modo `enforce` y la petición llegó desde una IP fuera de ella. Se revela solo a quien firma bien. Agrega la IP de salida del cliente a la lista (consola → Developers) o pásala a `observe` mientras la ajustas. |
| `legacy_credential_retired` | 401 | Las API keys antiguas `lk_…` (intercambio por token) llegaron a su fecha de retiro (2027-02-01) o el operador las apagó con `LEDGERCORE_LEGACY_API_KEYS=deny`. Crea una credencial llave + secreto y firma cada petición. |
| `not_found` | 404 | El recurso no existe dentro del tenant. |
| `conflict` | 409 | Conflicto de unicidad (slug/nombre duplicado) o de estado del ciclo de vida (postear una transacción revertida, reintentar una entrega no reintentable, cambiar una cuenta cerrada, cerrar una cuenta con saldo, holds o drafts pendientes). |
| `idempotency_conflict` | 409 | Reservado: misma idempotency key con un payload distinto. Hoy la reutilización de una key devuelve la respuesta original con la cabecera `X-Idempotent-Replay: true`. |
| `unbalanced_transaction` | 422 | Los apuntes no cuadran por activo (débitos ≠ créditos) o hay overflow monetario. |
| `insufficient_funds` | 422 | El saldo disponible no cubre la operación: un hold, o un asiento (al postearse, incluida una reversa) que dejaría en negativo una cuenta con `allow_negative: false`. |
| `account_inactive` | 422 | La transacción o el hold toca una cuenta `closed`, o una `frozen` cuyo modo de congelamiento (`all`, `debits`, `credits`) rechaza el sentido de ese posting. Una transacción o reversa con `frozen_override` (scope `ledger:frozen_override`) pasa por las `frozen`, nunca por las `closed`. |
| `account_not_postable` | 422 | La transacción o el hold toca una cuenta padre (hay cuentas bajo su nombre, separadas por `:`). Postea a una hoja; el saldo del padre es el agregado de su subárbol. |
| `parent_account_has_activity` | 422 | `POST /v1/accounts`: el nombre pone la cuenta bajo otra que ya tiene apuntes (incluidos drafts) o holds activos. |
| `period_closed` | 422 | La `effective_at` de la transacción (al crearla o al postear un draft) cae en un periodo contable cerrado: `hard_closed` no acepta nada; `soft_closed` solo ajustes de ese mismo periodo (`adjusts_period_id`). Corrige con un ajuste fechado en un periodo abierto. |
| `period_pending_adjustments` | 409 | Un hard close (`PATCH /v1/periods/{id}` con `hard_closed`) dejaría varadas solicitudes de ajuste `pending` o `approved` fechadas en el periodo: después nunca se podrían ejecutar. Ejecútalas, recházalas o cancélalas, o repite con `force: true` y un `reason`, que queda en la auditoría (ADR-029). |
| `fx_quote_expired` | 422 | `POST /v1/posting-groups`: la cotización FX (`fx.quote_id`) ya venció (`expires_at`). Crea una cotización nueva con `POST /v1/fx-quotes` y reintenta ([ADR-013](adr/ADR-013-posting-groups-and-fx-quotes.md)). |
| `fx_rate_mismatch` | 422 | `POST /v1/posting-groups` o `POST /v1/ledger-transfers` con `fx`: los movimientos de la cuenta de conversión (`fx.account_id`) no cuadran con la tasa de la cotización, ni siquiera redondeando a una unidad menor; o no tienen signo opuesto en los dos activos. |
| `fx_quote_required` | 422 | El libro tiene `require_fx_quote` activo (`PUT /v1/ledgers/{id}/fx-policy`) y la transacción —o la transferencia entre ledgers, si cualquiera de sus dos libros lo tiene— mueve más de un activo sin cotización. Convierte con un posting group o con `fx` en `POST /v1/ledger-transfers` ([ADR-018](adr/ADR-018-fx-quote-required.md)). |
| `transfer_unbalanced` | 422 | `POST /v1/ledger-transfers`: las cuentas *due* de las dos partes no se eliminan; por activo, el neto de la cuenta due origen más el de la destino debe ser 0, y la origen debe moverse ([ADR-015](adr/ADR-015-transfers-between-ledgers.md)). |
| `approval_required` | 422 | Un ajuste (`adjusts_period_id`) enviado a `POST /v1/transactions`: los ajustes solo se escriben ejecutando una solicitud aprobada (`POST /v1/adjustment-requests`, [maker-checker.md](maker-checker.md)). |
| `self_approval` | 403 | Quien creó la solicitud de ajuste intentó aprobarla. |
| `request_hash_mismatch` | 409 | La aprobación nombra un `request_hash` distinto al de la solicitud. |
| `movement_stage_invalid` | 409 | Una escritura nombra una etapa que su movimiento escalonado ya pasó (`authorize` → `capture` → `dispatch` solo avanzan; `complete` y `fail` se aceptan siempre que no haya terminado). No es transitorio: la etapa ya ocurrió; escribe en la actual o en una posterior ([ADR-019](adr/ADR-019-staged-movements.md)). |
| `movement_closed` | 409 | La escritura nombra un movimiento que ya terminó. Un reintento de una escritura aceptada antes sigue devolviendo su respuesta guardada. |
| `movement_required` | 422 | Un posting sobre una cuenta de tránsito (`transit: true`) exige una transacción que nombre un movimiento; también la reversa de una de ellas (no hereda el movimiento del original). |
| `movement_transit_overdrawn` | 422 | La escritura dejaría el tránsito del movimiento por debajo de cero en algún activo: paga o reconoce ingreso por más de lo capturado. No se escribe nada. |
| `hold_expired` | 409 | Capturar o liberar un hold (o citarlo con `hold_id` en `POST /v1/transactions`) que ya llegó a su `expires_at`. El sweeper lo pasa a `expired` y libera los fondos ([ADR-016](adr/ADR-016-hold-expiry.md)). No es transitorio: crea un hold nuevo. |
| `loss_allocation_not_configured` | 409 | `GET /v1/ledgers/{id}/exposure-matrix` en un libro que nunca fijó `loss_allocation` (`PUT /v1/ledgers/{id}/custody-policy`). No hay valor por defecto: elegir cómo se reparte la pérdida de un proveedor es una decisión legal del tenant ([ADR-020](adr/ADR-020-one-wallet-provider-exposure.md)). La vista por proveedor (`provider-exposure`) funciona sin ella. |
| `metadata_not_scalar` | 422 | Un valor de `metadata` es un objeto, un array o `null`; solo se aceptan strings, números y booleanos. |
| `metadata_too_large` | 422 | Más de 50 claves de `metadata`, una clave vacía o de más de 64 bytes, o un valor de más de 500 bytes. |
| `metadata_pii_detected` | 422 | Una clave o un valor de `metadata` parece un email, una tarjeta, un teléfono o un IBAN. El mensaje nunca repite el valor ([metadata-y-cobertura.md](metadata-y-cobertura.md)). |
| `metadata_key_not_allowed` | 422 | La clave no está en la lista blanca del libro (`PUT /v1/ledgers/{id}/metadata-policy`). |
| `rate_limited` | 429 | Se superó un límite de uso: cupo diario de signups sandbox, ritmo por IP o por credencial, o demasiados fallos de autenticación desde una IP. Trae `Retry-After` (segundos). |
| `internal` | 500 | Error inesperado; el detalle sólo está en los logs, correlacionable por `request_id`. |
| `service_unavailable` | 503 | Dependencia caída (base de datos) o funcionalidad no configurada (admin token ausente). En una petición firmada también: identity no responde o no está configurado el `LEDGERCORE_INTERNAL_TOKEN` (la verificación falla cerrada; nunca se acepta sin verificar). Reintenta con backoff. |

Los códigos son un contrato: no se renombran ni se eliminan. Añadir un código
nuevo requiere actualizar este documento y los contratos OpenAPI.

## Paginación (contrato uniforme)

Todas las colecciones (`GET` de listado) aceptan:

- `?limit=` — tamaño de página. Default **50**, máximo **200** (valores
  mayores se recortan a 200; valores no numéricos o < 1 → `validation_failed`).
- `?cursor=` — cursor keyset opaco (base64url de `(created_at, id)`), tomado
  del `next_cursor` de la página anterior. Malformado → `invalid_cursor`.

Y responden:

```json
{ "data": [ ... ], "next_cursor": "b3BhY28..." }
```

`next_cursor` es `null` cuando NO hay más resultados: el servidor pide
`limit+1` filas internamente, así que la última página nunca obliga a pedir
una página extra vacía. El orden es estable: más recientes primero
(`created_at DESC, id DESC`; el statement de cuenta pagina por
`effective_at ASC, posting_id ASC`).

Implementación compartida: `libs/go/httpx` (`ParsePage`, `Window`,
`ListResponse`, constantes `Code*`).
