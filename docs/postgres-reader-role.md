# Rol lector de PostgreSQL (`ledgercore_reader`)

Un rol de **solo lectura** para reportes, BI y soporte: permite consultar los
cuatro esquemas (`ledger`, `identity`, `recon`, `webhooks`) sin poder escribir
nada y **sin ver secretos**. Complementa el modelo de roles de
[`postgres-role-model.md`](postgres-role-model.md).

## Qué puede y qué no

| | `ledgercore_reader` |
|---|---|
| `LOGIN` | **no** hasta que un operador le da contraseña (runbook abajo) |
| `SUPERUSER` / `BYPASSRLS` / `CREATEDB` / `CREATEROLE` | no |
| `USAGE` en los 4 esquemas | sí |
| `SELECT` | por **columna**, en toda tabla, salvo columnas de secretos |
| `INSERT` / `UPDATE` / `DELETE` / DDL | no |
| Funciones `SECURITY DEFINER` de mantenimiento | no (se revoca `EXECUTE` a `PUBLIC`) |
| `default_transaction_read_only` | `on` (segunda barrera; la real son los grants) |

**Secretos excluidos.** Toda columna cuyo nombre contenga `secret`,
`private_key` o `password` queda sin `SELECT`: hoy
`identity.api_keys.secret_hash`, `identity.signing_keys.private_key_pem`,
`webhooks.subscriptions.secret`, `previous_secret` y
`previous_secret_expires_at` (esta última no es secreta, pero cae en el patrón;
es preferible excluir de más). Una columna secreta futura que siga la
convención queda excluida sola. Por eso un `SELECT *` sobre esas tablas falla:
hay que listar las columnas.

`identity.sandbox_signups.email` **sí** es legible: es el dato con el que
soporte encuentra el tenant de un registro. Es PII; quien tenga la contraseña
del lector la ve.

**RLS.** El lector es `NOBYPASSRLS`, así que las políticas de tenant le aplican
igual que a los servicios. En las tablas de negocio solo ve filas después de
fijar el tenant en la sesión:

```sql
SELECT set_config('app.tenant_id', '<tenant-uuid>', false);
SELECT id, name, status FROM ledger.accounts;
```

Sin tenant fijado ve las tablas de sistema de identity (`tenants`,
`api_keys` sin el hash, `audit_log` de identity) y nada de los esquemas de
negocio. Un reporte que cruza tenants itera sobre `identity.tenants` y fija
`app.tenant_id` por cada uno; no hay atajo que salte el aislamiento.

`audit_log` (de cada esquema) es legible: no guarda secretos ni PII.

## De dónde salen el rol y sus permisos

- `infra/postgres/init/02-reader-role.sql` crea el rol (`NOLOGIN`, idempotente).
  En una base nueva corre solo, después de `01-init.sql`. En una base que ya
  existe se corre a mano (runbook).
- `infra/postgres/migrate/reader-grants.sql` le da los permisos. Lo corre el
  one-shot `migrate` como `ledgercore_migrator` después de `grants.sql`, en
  **cada** despliegue: cada corrida resetea los permisos del lector, así que las
  tablas y columnas que agreguen migraciones futuras quedan cubiertas. Si el rol
  no existe, se salta (con un `NOTICE`).

Las pruebas `TestReaderRole*` de identity y webhooks corren esos dos archivos
reales y comprueban que el lector no puede escribir ni leer las columnas de
secretos, ni ejecutar las funciones de mantenimiento.

## Runbook: habilitar el lector en el servidor

Los pasos se corren en el host, en el directorio del despliegue, con el compose
y el overlay que use ese despliegue (abajo, `$COMPOSE`).

1. Crear el rol (idempotente; no hace nada si ya existe):

   ```bash
   $COMPOSE exec -T postgres psql -U postgres -d ledgercore -v ON_ERROR_STOP=1 -f - < infra/postgres/init/02-reader-role.sql
   ```

2. Darle permisos. Si el despliegue ya corrió `migrate` con esta versión, basta
   con volver a correrlo:

   ```bash
   $COMPOSE run --rm migrate
   ```

3. Darle contraseña y `LOGIN`. Generar la contraseña en el host y no dejarla en
   el historial ni en el repo:

   ```bash
   READER_PW="$(openssl rand -hex 24)"
   $COMPOSE exec -T postgres psql -U postgres -d ledgercore -v ON_ERROR_STOP=1 \
     -v pw="$READER_PW" <<'SQL'
   ALTER ROLE ledgercore_reader LOGIN PASSWORD :'pw';
   SQL
   ```

   Guardar `READER_PW` en el gestor de secretos y entregarla por un canal
   privado. El overlay público (`docker-compose.sandbox.yml`) **no publica** el
   puerto de Postgres: se consulta desde el host (`$COMPOSE exec postgres psql ...`)
   o con un túnel SSH a la IP del contenedor
   (`docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' <contenedor>`).
   No abrir el puerto para esto.

4. Comprobar:

   ```bash
   $COMPOSE exec -T postgres psql "postgres://ledgercore_reader:$READER_PW@127.0.0.1:5432/ledgercore" \
     -c "SELECT count(*) FROM identity.tenants" \
     -c "SELECT secret_hash FROM identity.api_keys LIMIT 1"
   ```

   La primera consulta responde; la segunda debe fallar con
   `permission denied`.

**Revocar el acceso** (rotación o baja): `ALTER ROLE ledgercore_reader NOLOGIN PASSWORD NULL;`
como superusuario. Los permisos quedan; nadie puede conectarse.
