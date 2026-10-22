# Metadata en lista blanca y cobertura de fondos de clientes

Dos controles de la Fase 2 sobre ledger-core: qué puede viajar en `metadata`
(nada de PII, nada anidado, solo las claves que el libro acepta) y si el dinero
que respalda los fondos de clientes alcanza para cubrir lo que se les debe.
Migración `0017_metadata_allowlist_fund_class`.

## Metadata

### Reglas para todos los libros

Se aplican a la metadata de libros, cuentas, transacciones y holds, tenga o no
el libro una lista blanca:

| Regla | Rechazo (422) |
|---|---|
| Objeto plano: cada valor es string, número o booleano. Objetos, arrays y `null` no. | `metadata_not_scalar` |
| Hasta 50 claves; cada clave de 1 a 64 bytes; cada valor hasta 500 bytes. | `metadata_too_large` |
| Ni las claves ni los valores pueden parecer PII (detectores abajo). | `metadata_pii_detected` |

Los números y booleanos se guardan como su texto JSON: `10.50` queda `"10.50"`,
`true` queda `"true"`. Desde la API hacia adentro la metadata es siempre un mapa
de strings, también en la forma canónica que cubre la cadena de hashes
([ledger-hash-chain.md](ledger-hash-chain.md)), y las respuestas devuelven
strings. Los límites de 50 claves y 500 bytes son los que el contrato OpenAPI
ya publicaba; ahora se hacen cumplir.

**Sin eco.** Ningún error ni log repite el valor rechazado. El mensaje nombra la
clave (`the value of key "note" looks like a card number`) salvo que la propia
clave parezca PII o no sea una clave válida; entonces dice solo `a key`. Un valor
no escalar tampoco nombra la clave.

### Detectores de PII

Deliberadamente simples: atrapan el descuido obvio (un email, una tarjeta, un
teléfono o un IBAN pegados en la metadata), no cualquier codificación de uno.
Viven en `services/ledger-core/internal/domain/metadata.go` (`DetectPII`).

| Tipo | Regla | Falsos positivos conocidos |
|---|---|---|
| Email | `algo@dominio.tld` (TLD de 2+ letras), sin importar mayúsculas. | Cualquier identificador con forma de email. |
| Tarjeta | Una corrida de 13 a 19 dígitos, con espacios o guiones simples entre dígitos, que empieza por 2-6 (rangos de Visa, Mastercard, Amex, Discover, JCB, UnionPay) y pasa Luhn. Letras pegadas no la esconden (`ref4111…`); una corrida más larga no es tarjeta. | ~1 de cada 10 números de 13-19 dígitos que empiezan por 2-6. Los timestamps en milisegundos (13 dígitos que empiezan por 1) no entran. |
| Teléfono | `+` seguido de dígitos y separadores (` ` `.` `(` `)` `-`), con 8 a 15 dígitos en total (rango E.164). | Un monto o código escrito con `+` delante. Un teléfono sin `+` no se detecta. |
| IBAN | Sin espacios y en mayúsculas: código de país del registro IBAN, dos dígitos de control y exactamente la longitud de ese país, que pasa mod 97 (ISO 13616). | ~1 de cada 97 cadenas alfanuméricas con esa forma. |

Antes de cualquier detector se blanquean los UUID (`8-4-4-4-12` hexadecimales): son
identificadores opacos, y unir sus grupos de dígitos por los guiones podía formar una
"tarjeta" que pasa Luhn (`…ef47-4898-8818-8331…` se leía como `47489888188331`). Una tarjeta escrita junto a un UUID se
sigue detectando.

Para no tropezar con ellos: usa identificadores opacos con prefijo
(`ord_8f3a…`, `cus_42`) o UUID en vez de números largos desnudos.

### Lista blanca por libro

`PUT /v1/ledgers/{id}/metadata-policy` (scope `ledger:write`) reemplaza las dos
listas del libro:

```json
{ "transaction_keys": ["order_id", "channel"], "account_keys": ["customer_id"] }
```

- `transaction_keys` gobierna las transacciones, los holds **y los movimientos** nuevos;
  `account_keys`, las cuentas nuevas.
- Una lista `null` u omitida = **sin lista blanca**: se acepta cualquier clave.
  Es el valor de todos los libros, incluidos los que existían antes de la 0017,
  así que la demo y los clientes actuales siguen igual.
- Una lista vacía `[]` no acepta ninguna clave.
- Una clave fuera de la lista: 422 `metadata_key_not_allowed`, nombrando la
  clave. Las listas se devuelven ordenadas y sin duplicados en
  `metadata_policy` del libro.
- La metadata del propio libro no tiene lista blanca (solo las reglas comunes).

La política gobierna lo que se escribe a partir de su cambio; lo ya guardado no
se vuelve a juzgar. Un replay idempotente devuelve la respuesta original aunque
la política haya cambiado después.

**Concurrencia.** El cambio toma el libro `FOR UPDATE`; cada movimiento y cada
alta de cuenta lo toman `FOR KEY SHARE` y leen la política bajo ese lock. El
cambio espera a las escrituras en vuelo y toda escritura que confirme después
se juzgó con la política nueva.

**Cadena de hashes.** La lista blanca se verifica antes de insertar la fila, y
`entry_canonical()` hashea lo insertado: lo que cubre la cadena es exactamente
la metadata que pasó todas las reglas.

**Auditoría.** Cada cambio deja una fila `ledger.metadata_policy.update` en
`audit_log`, en la misma transacción, con la política anterior y la nueva
([audit-log.md](audit-log.md)). Repetir la política vigente no deja fila.

## Clase de fondos y cobertura

### `fund_class`

Cada cuenta dice de quién es el dinero que lleva:

- `customer`: fondos de clientes (lo que se les debe, o lo que los respalda).
- `own`: dinero propio del operador.

Se elige al crear (`fund_class` en `POST /v1/accounts`), se cambia con
`PATCH /v1/accounts/{id}` y viaja en todas las respuestas de cuenta y en el
evento `ledger.account.updated` (`fund_class`, `previous_fund_class`). Cada
cambio deja una fila `account.update` en `audit_log` con el valor anterior y el
nuevo. Igual que `status` y `allow_negative`, solo cambia en una cuenta hoja que
no esté cerrada.

**Por defecto** (cuentas nuevas sin `fund_class` y todas las que existían antes
de la 0017): `liability` → `customer`, cualquier otro tipo → `own`. Es el lado
conservador: toda obligación cuenta como deuda con clientes y ningún activo la
respalda hasta que un operador marque la cuenta de banco o de salvaguarda como
`customer`. La cobertura solo puede quedar subestimada, nunca inflada.

### `liquidity`

Una cuenta `asset` marcada como `customer` puede ser dinero que se paga hoy o
un reclamo que puede tardar años en cobrarse (un crédito contra un proveedor
en quiebra, por ejemplo). Eso dice `liquidity`:

- `liquid` (por defecto): efectivo que respalda lo que se debe a los clientes
  ahora.
- `claim`: reclamo. La cobertura lo reporta aparte (`customer_claims`) y **no
  cuenta como respaldo**.

Se elige al crear (`liquidity` en `POST /v1/accounts`), se cambia con
`PATCH /v1/accounts/{id}` (solo cuentas hoja que no estén cerradas, igual que
`fund_class`) y viaja en las respuestas de cuenta y en `ledger.account.updated`
(`liquidity`, `previous_liquidity`). Cada cambio deja una fila `account.update`
en `audit_log` con la liquidez anterior y la nueva. Las cuentas que existían
antes de la 0028 son `liquid`: nada que respaldaba clientes deja de hacerlo
hasta que un operador marque una cuenta como `claim`.

Solo `asset` puede ser `claim`: marcar un pasivo, un ingreso o un gasto da 400
(`validation_failed`). El `as_of` del reporte usa la liquidez en vigor en esa
fecha, igual que `fund_class`.

Caso real: en la simulación de la quiebra de un proveedor, un reclamo al
síndico marcado solo `customer` bajaba el faltante de 430 a 172, porque un
crédito que puede tardar años contaba como dinero en el banco. Marcado `claim`,
el faltante vuelve a 430: ese es el faltante real hasta que el reclamo se cobre.

### `GET /v1/ledgers/{id}/coverage`

Por libro y activo (scope `ledger:read`):

```json
{
  "ledger_id": "…",
  "covered": false,
  "data": [
    { "asset": "USD", "exponent": 2, "customer_assets": "5000",
      "customer_claims": "4000", "customer_liabilities": "9700",
      "customer_receivables": "500", "negative_accounts": 1,
      "covered": false, "shortfall": "4700" }
  ]
}
```

**Qué cuenta como respaldo:**

- `customer_assets`: saldo posteado (débitos − créditos) de las cuentas
  `asset` con `fund_class: customer` y `liquidity: liquid`.
- `customer_claims`: saldo posteado de las cuentas `asset` con
  `fund_class: customer` y `liquidity: claim`. Se reporta aparte y nunca
  respalda: un reclamo no es dinero en el banco.
- `customer_liabilities`: saldo posteado (créditos − débitos) de las cuentas
  `liability` con `fund_class: customer`, **sumando solo las que tienen saldo
  positivo**.
- `customer_receivables` y `negative_accounts`: lo que queda fuera de lo
  anterior. Una wallet con `allow_negative` que quedó en rojo (por ejemplo tras
  un contracargo) es una deuda de ese cliente con la plataforma, no dinero que
  respalde lo que se les debe a los demás. Se informa aparte: `customer_receivables`
  es la suma de esos saldos negativos (en positivo) y `negative_accounts`
  cuántas cuentas son. Nunca restan de `customer_liabilities` ni cuentan como
  respaldo.
- No cuentan las cuentas `own`, ni las de patrimonio, ingresos o gastos (aunque
  estén marcadas `customer`), ni los drafts, ni los holds.

El signo sale del tipo de cuenta, no de `normal_balance`, para que una cuenta
con saldo contrario no cambie de lado. Cada cuenta suma solo sus propias filas
de `account_balances`, así que un padre no cuenta dos veces a sus hijas.
`covered` = `customer_assets ≥ customer_liabilities`; `shortfall` es lo que
falta (`"0"` si cubre); el `covered` de arriba es verdadero solo si todos los
activos cubren. Un libro inexistente es 404.

Ejemplo: wallet A en +100, wallet B en −40 y 60 de activo `customer`. Se les
deben 100 a los clientes con saldo y hay 60 de respaldo: `shortfall` = 40,
`customer_receivables` = 40, `negative_accounts` = 1. Neteando las wallets daría
60 contra 60 y "cubierto", escondiendo el hueco. Los activos `customer` sí se
firman: uno en rojo (un proveedor al que se le debe) resta respaldo.

Recién desplegada la 0017, la demo muestra cada activo **descubierto** por el
total de sus wallets: es lo correcto hasta marcar `customer` las cuentas de
activo que respaldan esos fondos.

### `GET /v1/ledgers/{id}/coverage?as_of=<RFC 3339>`

Sin `as_of` el reporte sale de los saldos corrientes (`account_balances`) y del
`fund_class` de hoy. Con `as_of` se reconstruye a esa fecha, igual que
`trial-balance?as_of=`: suma los postings de transacciones `posted` o luego
`reversed` con `effective_at <= as_of`, con la misma regla de arriba (solo los
pasivos `customer` positivos suman; los negativos van aparte). La respuesta
añade `as_of`. Cualquier otro parámetro es 400.

**El `fund_class` es el vigente a `as_of`, no el de hoy.** Reclasificar una cuenta
(`PATCH /v1/accounts/{id}`) no reescribe los reportes de fechas anteriores: en la
simulación del regulador, el mismo reporte de fin de mes pasaba de faltante 0 a
430 después de reclasificar a un proveedor.

*De dónde sale la historia.* No hay tabla de vigencias: cada cambio de
`fund_class` ya deja una fila `account.update` en `audit_log` con el valor
anterior y el nuevo ([audit-log.md](audit-log.md)), en la misma transacción que
el cambio. La clase de una cuenta en el instante T es el `before.fund_class` del
**primer** cambio posterior a T, o la clase actual si no hubo ninguno (así
tampoco hace falta registrar la clase inicial). Una fila de antes de la 0017, sin
`fund_class`, se salta. Es la opción más simple que es correcta porque `audit_log`
es de solo agregar y se escribe junto al cambio; la migración 0026 solo añade un
índice `(tenant_id, resource_type, resource_id, occurred_at)` para la búsqueda.

Límites a conocer:

- Un cambio hecho directo en la base (sin pasar por la API) no deja fila y no se ve.
- El instante de un cambio es el `occurred_at` de su fila (reloj de la base), no
  un `effective_at` de negocio: un `as_of` anterior al cambio ve la clase vieja.
- Un posting con `effective_at` retroactivo, entrado después de pedir el reporte,
  sí lo cambia. Para fijar una fecha usa una foto.

### Fotos de cobertura (`coverage-snapshots`)

Un regulador pide el reporte de fin de mes y que ese reporte no cambie. Una foto
lo guarda:

- `POST /v1/ledgers/{id}/coverage-snapshots` (scope `ledger:write`), cuerpo
  `{ "as_of": "2026-09-30T23:59:59Z" }`. `as_of` es obligatorio y no puede estar
  en el futuro (400). Calcula el reporte como arriba y lo guarda.
- `GET /v1/ledgers/{id}/coverage-snapshots` (paginado, la más reciente primero) y
  `GET /v1/coverage-snapshots/{id}` (scope `ledger:read`).

Respuesta: `id`, `ledger_id`, `as_of`, `taken_at`, `taken_by`, `snapshot_hash`,
`covered` y `data` (las mismas filas que `/coverage`).

**Inmutable.** La tabla `coverage_snapshots` rechaza `UPDATE` y `DELETE` con un
trigger (`immutable_row_guard()`, el de `fx_quotes`; solo la purga de un tenant
sandbox borra filas). Tomar la misma fecha otra vez agrega otra foto, con el
mismo hash si la historia no cambió.

**Hash.** `snapshot_hash` es el SHA-256 (hex) del reporte canónico, que se guarda
tal cual en `report`: JSON `ledgercore.coverage.v2` (desde 6.27; los `v1` guardados
conservan sus bytes y su hash) con
`{format, ledger_id, as_of (UTC, RFC 3339 con nanosegundos), data}`; `data` va
ordenado por activo y cada fila trae `asset`, `customer_assets`,
`customer_liabilities`, `customer_receivables` (strings) y `negative_accounts`.
No entran el `exponent` ni `covered`/`shortfall` (se derivan), ni quién ni cuándo
se tomó. Para verificarlo: `sha256(report)` debe dar `snapshot_hash`.

**Ancla diaria.** `anchor-heads` también publica, por cada libro con fotos, una
línea `ledgercore.anchor.coverage.v1` con el `snapshot_id` y el `snapshot_hash`
de la última foto tomada, y `verify-chain -anchor` comprueba que la foto siga
existiendo con ese hash ([ledger-hash-chain.md](ledger-hash-chain.md)). Así una
foto reescrita (o borrada) se detecta contra un ancla publicada fuera de la base.
