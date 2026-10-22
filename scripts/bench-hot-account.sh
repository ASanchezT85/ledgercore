#!/usr/bin/env bash
# Hot-account benchmark (roadmap 6.28): concurrent deposits that all credit ONE
# provider account, against a throwaway ledger-core + PostgreSQL started here on a
# private docker network, with the same load spread over N sub-accounts for
# comparison. Nothing outside the containers is touched, so it is safe on the
# demo server too. Results: Markdown table on stdout; docs/benchmark.md explains it.
#   scripts/bench-hot-account.sh                # c=1,8,32,64, 20 s each, 8 shards
#   LEVELS=8,32 DURATION=10s SHARDS=4 scripts/bench-hot-account.sh
set -euo pipefail
cd "$(dirname "$0")/.."
export MSYS_NO_PATHCONV=1
LEVELS="${LEVELS:-1,8,32,64}" DURATION="${DURATION:-20s}" SHARDS="${SHARDS:-8}"
SCENARIOS="${SCENARIOS:-independent,provider-hot,provider-sharded}"
id="lcbench$$"
cleanup() { docker rm -f "$id-pg" "$id-api" >/dev/null 2>&1 || true; docker network rm "$id" >/dev/null 2>&1 || true; }
trap cleanup EXIT

docker network create "$id" >/dev/null
docker build -q -f services/ledger-core/Dockerfile -t "$id-api" . >/dev/null
docker run -d --name "$id-pg" --network "$id" -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=ledgercore postgres:17-alpine >/dev/null
until docker exec "$id-pg" pg_isready -q -U postgres -d ledgercore; do sleep 1; done
sleep 2
docker exec "$id-pg" psql -q -U postgres -d ledgercore -c "CREATE SCHEMA ledger"
docker run -d --name "$id-api" --network "$id" \
  -e LEDGERCORE_HTTP_ADDR=:8081 -e LEDGERCORE_AUTH_DISABLED=true -e LEDGERCORE_AUTO_MIGRATE=true \
  -e "LEDGERCORE_DATABASE_URL=postgres://postgres:postgres@$id-pg:5432/ledgercore?sslmode=disable&search_path=ledger" \
  "$id-api" >/dev/null
sleep 5
docker run --rm --network "$id" -v "$PWD:/src" -w /src/services/ledger-core golang:1.27 \
  go run ./cmd/bench -api "http://$id-api:8081" -c "$LEVELS" -d "$DURATION" -shards "$SHARDS" -scenarios "$SCENARIOS"
