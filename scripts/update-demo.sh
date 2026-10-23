#!/usr/bin/env bash
# Copyright 2025-2026 Alexander J. Sánchez T.
# SPDX-License-Identifier: LicenseRef-Proprietary

# Update the hosted demo in one line: pull main, rebuild, restart, smoke test.
# Runs ON the server, from anywhere (it cds to the checkout it lives in):
#
#   ssh root@<server> <checkout>/scripts/update-demo.sh
#
# Steps: git pull --ff-only of main; compose up -d --build with the sandbox
# overlay (recreates only what changed, drops removed services); restart the
# gateway (the file watcher is not trusted, see docker-compose.sandbox.yml);
# /readyz of the four Go services from inside the docker network; then one
# balanced transaction through the public URL in a throwaway sandbox tenant
# (signup -> token -> ledger -> 2 accounts -> transaction -> trial balance).
# The tenant uses one of the day's sandbox signups and is swept after 14 days.
#
# Requires on the server: git, docker compose v2, curl, python3.

set -euo pipefail
cd "$(dirname "$0")/.."

[ -f infra/compose/.env ] || { echo "infra/compose/.env not found: is this the server checkout?"; exit 1; }
DOMAIN="$(sed -n 's/^LEDGERCORE_DOMAIN=//p' infra/compose/.env | tr -d '"'"'")"
[ -n "$DOMAIN" ] || { echo "LEDGERCORE_DOMAIN is not set in infra/compose/.env"; exit 1; }
OBS="$(sed -n 's/^LEDGERCORE_OBS=//p' infra/compose/.env | tr -d '"'"'")"
API="https://$DOMAIN"
PROFILES=()
# LEDGERCORE_OBS=1 in .env also starts the obs profile (Grafana, see docs/update-demo.md).
[ "$OBS" = 1 ] && PROFILES+=(--profile obs)
dc() { docker compose -f infra/compose/docker-compose.yml -f infra/compose/docker-compose.sandbox.yml "${PROFILES[@]}" "$@"; }

step() { printf '\n\033[1m== %s\033[0m\n' "$1"; }

step "pull"
before="$(git rev-parse --short HEAD)"
git pull --ff-only origin main
echo "$before -> $(git rev-parse --short HEAD)"

step "build and restart"
dc up -d --build --remove-orphans
dc restart gateway

step "readyz"
# The Go images are distroless (no shell, no wget); the gateway (Traefik) has busybox wget.
for s in ledger-core:8081 identity:8082 reconciliation:8083 webhooks:8084; do
  for i in $(seq 1 30); do
    dc exec -T gateway wget -q -O /dev/null "http://$s/readyz" 2>/dev/null && break
    [ "$i" = 30 ] && { echo "FAIL $s/readyz did not answer in 60 s"; dc ps; exit 1; }
    sleep 2
  done
  echo "ok   $s"
done

step "smoke: one balanced transaction at $API"
TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT
# The gateway was just restarted: wait until it serves the public routes again.
for i in $(seq 1 30); do
  curl -sf -m 5 -o /dev/null "$API/.well-known/jwks.json" && break
  [ "$i" = 30 ] && { echo "FAIL $API/.well-known/jwks.json did not answer in 60 s"; exit 1; }
  sleep 2
done
jget() { python3 -c "
import json,sys
d=json.load(open(sys.argv[1]))
for k in sys.argv[2].split('.'):
    d = d[int(k)] if k.isdigit() else d.get(k)
    if d is None: print(''); raise SystemExit
print(d)" "$1" "$2" 2>/dev/null; }
AUTH=""
call() { # call METHOD PATH [BODY] -> response in $TMP/r.json; fails on non-2xx
  local code
  code="$(curl -s -m 20 -X "$1" "$API$2" ${AUTH:+-H "$AUTH"} -H 'Content-Type: application/json' \
    ${3:+-d "$3"} -o "$TMP/r.json" -w '%{http_code}')" || true  # 000 on a network error: report it, don't let set -e exit silently
  case "$code" in 2*) ;; *) echo "FAIL $1 $2 -> HTTP $code: $(head -c 300 "$TMP/r.json" 2>/dev/null)"; exit 1 ;; esac
}
RUN="$(date -u +%Y%m%dT%H%M%SZ)"

# An email gets one sandbox signup forever: tag it with the run so every update gets its own.
call POST /v1/sandbox/signups "{\"email\":\"smoke+$RUN@example.com\",\"company_name\":\"update-demo smoke\"}"
KEY="$(jget "$TMP/r.json" api_key)"
call POST /v1/auth/token "{\"api_key\":\"$KEY\"}"
AUTH="Authorization: Bearer $(jget "$TMP/r.json" access_token)"
call POST /v1/ledgers "{\"name\":\"smoke-$RUN\"}"
LEDGER="$(jget "$TMP/r.json" id)"
call POST /v1/accounts "{\"ledger_id\":\"$LEDGER\",\"name\":\"assets:cash\",\"type\":\"asset\",\"normal_balance\":\"DEBIT\"}"
CASH="$(jget "$TMP/r.json" id)"
call POST /v1/accounts "{\"ledger_id\":\"$LEDGER\",\"name\":\"liabilities:wallet\",\"type\":\"liability\",\"normal_balance\":\"CREDIT\"}"
WALLET="$(jget "$TMP/r.json" id)"
call POST /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"smoke-$RUN\",\"description\":\"update-demo smoke\",
  \"postings\":[{\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"100\"}},
                {\"account_id\":\"$WALLET\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"100\"}}]}"
echo "ok   transaction $(jget "$TMP/r.json" id)"
call GET "/v1/trial-balance?ledger_id=$LEDGER"
grep -q '"balanced": *true' "$TMP/r.json" || { echo "FAIL trial balance: $(head -c 300 "$TMP/r.json")"; exit 1; }
echo "ok   trial balance balanced"

printf '\n\033[32mdemo updated to %s\033[0m\n' "$(git rev-parse --short HEAD)"
