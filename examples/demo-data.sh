#!/usr/bin/env bash
# Copyright 2025-2026 Alexander J. Sánchez T.
# SPDX-License-Identifier: LicenseRef-Proprietary

# Demo data — loads a small, realistic wallet scenario through the public API so
# the console has something to show:
#
#   ledger "demo-wallets" with three customer wallets, a bank account and a
#   fee revenue account; three deposits and two withdrawals (each with a fee),
#   one mistaken deposit reversed, one card authorisation (hold) captured by
#   the purchase, and one draft withdrawal discarded.
#
# Idempotent: ledger and accounts are looked up by name before being created,
# and every transaction and hold uses a fixed idempotency key, so running it
# again changes nothing.
#
# Local compose (development mode, X-Tenant-Id):
#   docker compose -f infra/compose/docker-compose.yml up -d --build
#   bash examples/demo-data.sh
#
# A real deployment (the sandbox, or local compose through the gateway): pass an
# API key and it is exchanged for a token at $API/v1/auth/token:
#   API=https://ledgercore-api.sanchezavila.com API_KEY=lk_sandbox_... bash examples/demo-data.sh
#
# Requires: curl, python3.

set -euo pipefail

API="${API:-http://localhost:8081}"
TENANT="${TENANT:-11111111-1111-1111-1111-111111111111}"
LEDGER_NAME="${LEDGER_NAME:-demo-wallets}"
H_JSON="Content-Type: application/json"

TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT

# jget FILE FIELD  — dotted path into a JSON document
jget() { python3 -c "
import json,sys
d=json.load(open(sys.argv[1]))
for k in sys.argv[2].split('.'):
    d = d[int(k)] if k.isdigit() else d.get(k)
    if d is None: print(''); raise SystemExit
print(d)" "$1" "$2" 2>/dev/null; }

# jfind FILE NAME — id of the element of .data whose name is NAME
jfind() { python3 -c "
import json,sys
print(next((x['id'] for x in json.load(open(sys.argv[1]))['data'] if x['name']==sys.argv[2]), ''))" "$1" "$2"; }

if [ -n "${API_KEY:-}" ]; then
  curl -sf -X POST "$API/v1/auth/token" -H "$H_JSON" -d "{\"api_key\":\"$API_KEY\"}" -o "$TMP/tok.json" \
    || { echo "could not exchange API_KEY for a token at $API/v1/auth/token"; exit 1; }
  AUTH="Authorization: Bearer $(jget "$TMP/tok.json" access_token)"
else
  AUTH="X-Tenant-Id: $TENANT"
fi

call() { # call METHOD PATH [BODY] -> response in $TMP/r.json; fails on non-2xx
  local code
  code="$(curl -s -X "$1" "$API$2" -H "$AUTH" -H "$H_JSON" ${3:+-d "$3"} -o "$TMP/r.json" -w '%{http_code}')"
  case "$code" in 2*) ;; *) echo "$1 $2 -> HTTP $code: $(head -c 300 "$TMP/r.json")" >&2; exit 1 ;; esac
}

# ponytail: lookups read one page of 200; page through next_cursor if a tenant ever has more.
call GET "/v1/ledgers?limit=200"
LEDGER="$(jfind "$TMP/r.json" "$LEDGER_NAME")"
if [ -z "$LEDGER" ]; then
  call POST /v1/ledgers "{\"name\":\"$LEDGER_NAME\",\"description\":\"Demo wallet scenario\"}"
  LEDGER="$(jget "$TMP/r.json" id)"
fi
echo "ledger   $LEDGER_NAME  $LEDGER"

call GET "/v1/accounts?ledger_id=$LEDGER&limit=200"
cp "$TMP/r.json" "$TMP/accounts.json"
acct() { # acct NAME TYPE NORMAL_BALANCE -> id
  local id; id="$(jfind "$TMP/accounts.json" "$1")"
  if [ -z "$id" ]; then
    call POST /v1/accounts "{\"ledger_id\":\"$LEDGER\",\"name\":\"$1\",\"type\":\"$2\",\"normal_balance\":\"$3\"}"
    id="$(jget "$TMP/r.json" id)"
  fi
  echo "$id"
}
BANK="$(acct assets:bank:operating asset DEBIT)"
FEES="$(acct revenue:fees revenue CREDIT)"
ALICE="$(acct liabilities:wallets:alice liability CREDIT)"
BOB="$(acct liabilities:wallets:bob liability CREDIT)"
CAROL="$(acct liabilities:wallets:carol liability CREDIT)"
echo "accounts bank, fees and three wallets"

p() { echo "{\"account_id\":\"$1\",\"direction\":\"$2\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$3\"}}"; }

tx() { # tx KEY DESCRIPTION POSTINGS [EXTRA_FIELDS] -> id
  call POST /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"$LEDGER_NAME:$1\",
    \"description\":\"$2\"${4:+,$4},\"postings\":[$3]}"
  jget "$TMP/r.json" id
}

deposit() { # deposit KEY WALLET GROSS FEE  — the bank receives GROSS, the wallet GROSS-FEE
  tx "$1" "Deposit" "$(p "$BANK" DEBIT "$3"),$(p "$2" CREDIT $(($3 - $4))),$(p "$FEES" CREDIT "$4")" >/dev/null
}

withdraw() { # withdraw KEY WALLET AMOUNT FEE  — the wallet pays AMOUNT+FEE, the bank sends AMOUNT
  tx "$1" "Withdrawal" "$(p "$2" DEBIT $(($3 + $4))),$(p "$BANK" CREDIT "$3"),$(p "$FEES" CREDIT "$4")" >/dev/null
}

deposit dep-alice-1 "$ALICE" 50000 250
deposit dep-bob-1   "$BOB"   30000 150
deposit dep-carol-1 "$CAROL" 20000 100
withdraw wd-alice-1 "$ALICE" 10000 100
withdraw wd-bob-1   "$BOB"    5000 100
echo "posted   3 deposits and 2 withdrawals, each with a fee"

# A deposit booked twice, corrected by a reversal. With no
# key the reversal derives reversal-of:<id>, so a rerun replays it.
MISTAKE="$(tx dep-bob-dup "Deposit (duplicate, reversed)" \
  "$(p "$BANK" DEBIT 12000),$(p "$BOB" CREDIT 11900),$(p "$FEES" CREDIT 100)")"
call POST "/v1/transactions/$MISTAKE/reverse" '{"reason":"duplicate deposit"}'
echo "reversed $MISTAKE"

# A card authorisation reserves funds; the purchase settles it in the same commit.
call POST /v1/holds "{\"ledger_id\":\"$LEDGER\",\"account_id\":\"$ALICE\",
  \"idempotency_key\":\"$LEDGER_NAME:hold-alice-card\",\"amount\":{\"asset\":\"USD\",\"amount\":\"8000\"}}"
HOLD="$(jget "$TMP/r.json" id)"
tx purchase-alice-card "Card purchase" \
  "$(p "$ALICE" DEBIT 8000),$(p "$BANK" CREDIT 7800),$(p "$FEES" CREDIT 200)" "\"hold_id\":\"$HOLD\"" >/dev/null
call GET "/v1/holds/$HOLD"
echo "hold     $HOLD $(jget "$TMP/r.json" status)"

# A withdrawal staged as a draft and abandoned. A replay returns the draft as it
# was first stored, so ask for its current status before discarding.
DRAFT="$(tx wd-carol-draft "Withdrawal (abandoned)" \
  "$(p "$CAROL" DEBIT 3100),$(p "$BANK" CREDIT 3000),$(p "$FEES" CREDIT 100)" '"status":"draft"')"
call GET "/v1/transactions/$DRAFT"
[ "$(jget "$TMP/r.json" status)" = "draft" ] && call POST "/v1/transactions/$DRAFT/discard"
echo "draft    $DRAFT discarded"

for w in alice:$ALICE bob:$BOB carol:$CAROL fees:$FEES; do
  call GET "/v1/accounts/${w#*:}/balances"
  printf '         %-6s posted=%s\n' "${w%%:*}" "$(jget "$TMP/r.json" data.0.posted)"
done
