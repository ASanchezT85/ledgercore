#!/usr/bin/env bash
# Copyright 2025-2026 Alexander J. Sánchez T.
# SPDX-License-Identifier: LicenseRef-Proprietary

# Golden scenarios — every claim the README makes, executed against a running
# LedgerCore, asserted, and reported.
#
# This is the script behind docs/oss-transition/VERIFICATION.md. If you want to
# know whether this project does what it says, run it rather than trusting the
# prose.
#
#   docker compose -f infra/compose/docker-compose.yml up -d --build
#   bash examples/golden-scenarios.sh
#
# Point it somewhere else with:
#   API=http://localhost:18081 bash examples/golden-scenarios.sh
#
# Against a real deployment (JWT auth, like the public sandbox), pass an API key
# and it is exchanged for a token at $API/v1/auth/token; every request then
# sends Authorization: Bearer instead of X-Tenant-Id:
#   API=https://ledgercore-api.sanchezavila.com API_KEY=lk_sandbox_... bash examples/golden-scenarios.sh
#
# No key? SIGNUP=1 creates a throwaway sandbox tenant first (POST
# /v1/sandbox/signups, one signup per email ever, so the email carries a
# timestamp) and uses its key:
#   API=https://ledgercore-api.sanchezavila.com SIGNUP=1 bash examples/golden-scenarios.sh
#
# In token mode scenarios that cannot run on a public sandbox print
# "SKIP <name>: <reason>" (F fires 40 parallel requests, over the gateway's
# per-IP rate limit of 20 req/s, burst 40).
#
# Requires: curl, python3 (for JSON field extraction). Without API_KEY or
# SIGNUP it is development mode only: X-Tenant-Id, which real deployments reject.

set -uo pipefail

API="${API:-http://localhost:8081}"
TENANT="${TENANT:-11111111-1111-1111-1111-111111111111}"
H_AUTH="X-Tenant-Id: $TENANT"   # dev mode; token mode replaces it in Setup
TOKEN_MODE=""
H_JSON="Content-Type: application/json"
RUN="$RANDOM$RANDOM"   # keeps idempotency keys unique across repeated runs

pass=0; fail=0

ok()   { printf '  \033[32mPASS\033[0m  %s\n' "$1"; pass=$((pass+1)); }
bad()  { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; printf '        %s\n' "$2"; fail=$((fail+1)); }
head1(){ printf '\n\033[1m%s\033[0m\n' "$1"; }

# jget FILE FIELD  — dotted path into a JSON document
jget() { python3 -c "
import json,sys
d=json.load(open(sys.argv[1]))
for k in sys.argv[2].split('.'):
    d = d[int(k)] if k.isdigit() else d.get(k)
    if d is None: print(''); raise SystemExit
print(d)" "$1" "$2" 2>/dev/null; }

TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT

post() { # post PATH BODY OUTFILE -> echoes status code, newline-terminated
  # The trailing newline matters: these codes get concatenated across parallel
  # runs, and curl's -w output has none of its own.
  curl -s -X POST "$API$1" -H "$H_AUTH" -H "$H_JSON" -d "$2" -o "$3" -w '%{http_code}
'
}

patch() { # patch PATH BODY OUTFILE -> echoes status code, newline-terminated
  curl -s -X PATCH "$API$1" -H "$H_AUTH" -H "$H_JSON" -d "$2" -o "$3" -w '%{http_code}
'
}

expect_code() { # expect_code DESCRIPTION EXPECTED_ERROR_CODE FILE
  local got; got="$(jget "$3" error.code)"
  [ "$got" = "$2" ] && ok "$1" || bad "$1" "expected error.code=$2, got '${got:-<none>}': $(head -c 200 "$3")"
}

# ---------------------------------------------------------------------------
head1 "Setup"

if [ -z "${API_KEY:-}" ] && [ -n "${SIGNUP:-}" ]; then
  # An email gets one sandbox signup forever: tag it with the run (as update-demo.sh does).
  curl -sf -X POST "$API/v1/sandbox/signups" -H "$H_JSON"     -d "{\"email\":\"golden+$(date -u +%Y%m%dT%H%M%SZ)@example.com\",\"company_name\":\"golden scenarios\"}"     -o "$TMP/signup.json" || { echo "  sandbox signup failed at $API/v1/sandbox/signups"; exit 1; }
  API_KEY="$(jget "$TMP/signup.json" api_key)"
  if [ -n "$API_KEY" ]; then ok "sandbox tenant created"; else bad "sandbox signup" "$(head -c 200 "$TMP/signup.json")"; exit 1; fi
fi

if [ -n "${API_KEY:-}" ]; then
  # The gateway has no /healthz (only /v1/* reaches the services): a token is the readiness proof.
  curl -sf -X POST "$API/v1/auth/token" -H "$H_JSON" -d "{\"api_key\":\"$API_KEY\"}" -o "$TMP/tok.json"     || { echo "  could not exchange API_KEY for a token at $API/v1/auth/token"; exit 1; }
  TOKEN="$(jget "$TMP/tok.json" access_token)"
  [ -n "$TOKEN" ] || { echo "  no access_token in the token response"; exit 1; }
  H_AUTH="Authorization: Bearer $TOKEN"; TOKEN_MODE=1
  ok "token exchange succeeded at $API"
else
  curl -sf "$API/healthz" >/dev/null 2>&1 || {
    echo "  ledger-core is not answering at $API/healthz"
    echo "  start it with: docker compose -f infra/compose/docker-compose.yml up -d --build"
    exit 1
  }
  ok "ledger-core is up at $API"
fi

post /v1/ledgers "{\"name\":\"golden-$RUN\"}" "$TMP/l.json" >/dev/null
LEDGER="$(jget "$TMP/l.json" id)"
[ -n "$LEDGER" ] && ok "ledger created" || { bad "ledger created" "$(cat "$TMP/l.json")"; exit 1; }

mkacct() {
  post /v1/accounts \
    "{\"ledger_id\":\"$LEDGER\",\"name\":\"$1\",\"type\":\"$2\",\"normal_balance\":\"$3\"}" \
    "$TMP/a.json" >/dev/null
  jget "$TMP/a.json" id
}
CASH="$(mkacct assets:cash asset DEBIT)"
WALLET="$(mkacct liabilities:customer:wallet liability CREDIT)"
FEES="$(mkacct revenue:fees revenue CREDIT)"
[ -n "$CASH" ] && [ -n "$WALLET" ] && [ -n "$FEES" ] \
  && ok "three accounts created" || { bad "accounts" "$(cat "$TMP/a.json")"; exit 1; }

balance() { curl -s "$API/v1/accounts/$1/balances" -H "$H_AUTH" -o "$TMP/b.json"; jget "$TMP/b.json" "data.0.$2"; }

# ---------------------------------------------------------------------------
head1 "A · Deposit — a balanced transaction with a fee"

DEPOSIT="{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"dep-$RUN\",
  \"description\":\"Customer USD deposit\",\"postings\":[
  {\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"10000\"}},
  {\"account_id\":\"$WALLET\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"9700\"}},
  {\"account_id\":\"$FEES\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"300\"}}]}"

code="$(post /v1/transactions "$DEPOSIT" "$TMP/tx.json" | tr -d "[:space:]")"
TXID="$(jget "$TMP/tx.json" id)"
[ "$code" = "201" ] && ok "posted (201)" || bad "posted" "HTTP $code: $(head -c 200 "$TMP/tx.json")"
[ "$(jget "$TMP/tx.json" status)" = "posted" ] && ok "status is posted" || bad "status" "$(jget "$TMP/tx.json" status)"
[ "$(balance "$WALLET" posted)" = "9700" ] && ok "wallet balance is 9700" || bad "wallet balance" "got $(balance "$WALLET" posted)"
[ "$(balance "$FEES" posted)" = "300" ] && ok "fee revenue is 300" || bad "fee revenue" "got $(balance "$FEES" posted)"

# ---------------------------------------------------------------------------
head1 "B · Invalid transactions are refused"

post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"unbal-$RUN\",\"postings\":[
  {\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"10000\"}},
  {\"account_id\":\"$WALLET\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"5000\"}}]}" \
  "$TMP/e.json" >/dev/null
expect_code "debits != credits -> unbalanced_transaction" unbalanced_transaction "$TMP/e.json"

post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"fx-$RUN\",\"postings\":[
  {\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"10000\"}},
  {\"account_id\":\"$WALLET\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"EUR\",\"amount\":\"10000\"}}]}" \
  "$TMP/e.json" >/dev/null
expect_code "USD against EUR -> unbalanced (no implicit FX)" unbalanced_transaction "$TMP/e.json"

for v in '1.005' '-100' '99999999999999999999999' '9223372036854775808'; do
  post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"amt-$RUN-$v\",\"postings\":[
    {\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$v\"}},
    {\"account_id\":\"$WALLET\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$v\"}}]}" \
    "$TMP/e.json" >/dev/null
  expect_code "amount '$v' -> validation_failed" validation_failed "$TMP/e.json"
done

# ---------------------------------------------------------------------------
head1 "C · Idempotency"

code="$(curl -s -D "$TMP/hdr" -X POST "$API/v1/transactions" -H "$H_AUTH" -H "$H_JSON" \
        -d "$DEPOSIT" -o "$TMP/rep.json" -w '%{http_code}')"
[ "$code" = "200" ] && ok "replay returns 200" || bad "replay code" "got $code"
grep -qi 'X-Idempotent-Replay: true' "$TMP/hdr" && ok "X-Idempotent-Replay: true" || bad "replay header" "absent"
[ "$(jget "$TMP/rep.json" id)" = "$TXID" ] && ok "same transaction id" || bad "replay id" "differs from original"

post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"dep-$RUN\",\"postings\":[
  {\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"111\"}},
  {\"account_id\":\"$WALLET\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"111\"}}]}" \
  "$TMP/e.json" >/dev/null
expect_code "same key + different payload -> idempotency_conflict" idempotency_conflict "$TMP/e.json"

# ---------------------------------------------------------------------------
head1 "D · Holds — reserve, over-reserve, capture"

# A hold is a SHORT authorization (a card auth, a checkout): it expires, and
# once it does the funds are free to spend. A payout already sent to a bank
# must not wait on a hold — that is scenario Q (docs/payouts-en-vuelo.md).

post /v1/holds "{\"ledger_id\":\"$LEDGER\",\"account_id\":\"$WALLET\",\"idempotency_key\":\"hold-$RUN\",
  \"amount\":{\"asset\":\"USD\",\"amount\":\"5000\"}}" "$TMP/h.json" >/dev/null
HOLD="$(jget "$TMP/h.json" id)"
[ -n "$HOLD" ] && ok "hold created" || bad "hold" "$(head -c 200 "$TMP/h.json")"
[ "$(balance "$WALLET" posted)"    = "9700" ] && ok "posted unchanged by the hold"  || bad "posted"    "got $(balance "$WALLET" posted)"
[ "$(balance "$WALLET" held)"      = "5000" ] && ok "held is 5000"                  || bad "held"      "got $(balance "$WALLET" held)"
[ "$(balance "$WALLET" available)" = "4700" ] && ok "available dropped to 4700"     || bad "available" "got $(balance "$WALLET" available)"

post /v1/holds "{\"ledger_id\":\"$LEDGER\",\"account_id\":\"$WALLET\",\"idempotency_key\":\"hold-big-$RUN\",
  \"amount\":{\"asset\":\"USD\",\"amount\":\"999999\"}}" "$TMP/e.json" >/dev/null
expect_code "hold beyond available -> insufficient_funds" insufficient_funds "$TMP/e.json"

# The wallet is a liability, so it was created with allow_negative=false: a
# payment may not spend the funds the hold reserved...
pay() { # pay KEY AMOUNT [HOLD_ID]
  local hold=""; [ -n "${3:-}" ] && hold=",\"hold_id\":\"$3\""
  post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"$1\"$hold,\"postings\":[
    {\"account_id\":\"$WALLET\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$2\"}},
    {\"account_id\":\"$CASH\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$2\"}}]}" \
    "$TMP/m.json" >/dev/null
}
pay "cap-unlinked-$RUN" 5000
expect_code "payment into reserved funds -> insufficient_funds" insufficient_funds "$TMP/m.json"

# ...unless it names the hold it settles: captured in the same commit.
pay "cap-move-$RUN" 5000 "$HOLD"
MOVE="$(jget "$TMP/m.json" id)"
[ -n "$MOVE" ] && ok "payment settling the hold is posted" || bad "settling payment" "$(head -c 200 "$TMP/m.json")"
curl -s "$API/v1/holds/$HOLD" -H "$H_AUTH" -o "$TMP/c.json"
[ "$(jget "$TMP/c.json" status)" = "captured" ] && [ "$(jget "$TMP/c.json" transaction_id)" = "$MOVE" ] \
  && ok "hold captured and linked to the payment" || bad "capture" "$(head -c 200 "$TMP/c.json")"
[ "$(balance "$WALLET" held)" = "0" ] && ok "held released to 0" || bad "held after capture" "got $(balance "$WALLET" held)"
[ "$(balance "$WALLET" posted)" = "4700" ] && ok "wallet posted is 4700" || bad "posted after payment" "got $(balance "$WALLET" posted)"

pay "overdraft-$RUN" 4701
expect_code "spending past zero -> insufficient_funds" insufficient_funds "$TMP/m.json"

post "/v1/holds/$HOLD/capture" "{\"transaction_id\":\"$MOVE\"}" "$TMP/e.json" >/dev/null
expect_code "double capture -> conflict" conflict "$TMP/e.json"
post "/v1/holds/$HOLD/release" '{}' "$TMP/e.json" >/dev/null
expect_code "release after capture -> conflict" conflict "$TMP/e.json"

# ---------------------------------------------------------------------------
head1 "E · Reversal — a correction is a new entry"

# The deposit was partly spent: reversing it would take the wallet negative.
post "/v1/transactions/$TXID/reverse" '{}' "$TMP/e.json" >/dev/null
expect_code "reversing a spent deposit -> insufficient_funds" insufficient_funds "$TMP/e.json"
post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"topup-$RUN\",\"postings\":[
  {\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"5000\"}},
  {\"account_id\":\"$WALLET\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"5000\"}}]}" \
  "$TMP/t.json" >/dev/null
[ "$(balance "$WALLET" posted)" = "9700" ] && ok "top-up restores the wallet to 9700" || bad "top-up" "got $(balance "$WALLET" posted)"

before_d="$(balance "$WALLET" posted_debits)"; before_c="$(balance "$WALLET" posted_credits)"
post "/v1/transactions/$TXID/reverse" '{}' "$TMP/r.json" >/dev/null
REVID="$(jget "$TMP/r.json" id)"
[ -n "$REVID" ] && [ "$REVID" != "$TXID" ] && ok "reversal is a NEW transaction" || bad "reversal" "$(head -c 200 "$TMP/r.json")"
case "$(jget "$TMP/r.json" reference)" in
  reversal-of:*) ok "references the original" ;;
  *) bad "reference" "got '$(jget "$TMP/r.json" reference)'" ;;
esac

after_d="$(balance "$WALLET" posted_debits)"; after_c="$(balance "$WALLET" posted_credits)"
[ "$after_d" -gt "$before_d" ] || [ "$after_c" -gt "$before_c" ] \
  && ok "gross movement grew — nothing was erased ($before_d/$before_c -> $after_d/$after_c)" \
  || bad "append-only" "gross totals did not grow"

# Reversing again WITHOUT a key derives the same key (reversal-of:<id>), so it
# is an idempotent replay of the first reversal — a safe retry, not a second
# reversal.
code="$(curl -s -D "$TMP/hdr2" -X POST "$API/v1/transactions/$TXID/reverse"         -H "$H_AUTH" -H "$H_JSON" -d '{}' -o "$TMP/r2.json" -w '%{http_code}')"
[ "$code" = "200" ] && grep -qi 'X-Idempotent-Replay: true' "$TMP/hdr2"   && ok "retrying the reversal replays it (200 + replay header)"   || bad "reversal retry" "HTTP $code, replay header $(grep -ci 'X-Idempotent-Replay: true' "$TMP/hdr2")"
[ "$(jget "$TMP/r2.json" id)" = "$REVID" ] && ok "replay returns the same reversal"   || bad "reversal replay id" "differs"

# A DISTINCT key means "reverse it again", which must be refused.
curl -s -X POST "$API/v1/transactions/$TXID/reverse" -H "$H_AUTH" -H "$H_JSON"      -H "Idempotency-Key: second-reversal-$RUN" -d '{}' -o "$TMP/e.json" >/dev/null
expect_code "a second, distinct reversal -> conflict" conflict "$TMP/e.json"

# ---------------------------------------------------------------------------
head1 "F · Concurrency"

if [ -n "$TOKEN_MODE" ]; then
  echo "  SKIP F · Concurrency: 40 parallel requests would trip the gateway's per-IP rate limit (20 req/s, burst 40)"
else
# 20 identical requests, one key: exactly one accounting effect.
CKEY="conc-idem-$RUN"
CBODY="{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"$CKEY\",\"postings\":[
  {\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"700\"}},
  {\"account_id\":\"$FEES\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"700\"}}]}"
fees_before="$(balance "$FEES" posted)"
for i in $(seq 1 20); do ( post /v1/transactions "$CBODY" "$TMP/c$i.json" > "$TMP/code.$i" ) & done
wait
cat "$TMP"/code.* > "$TMP/codes"
created="$(grep -c '^201$' "$TMP/codes" || true)"; replayed="$(grep -c '^200$' "$TMP/codes" || true)"
[ "$created" = "1" ] && [ "$replayed" = "19" ] \
  && ok "20 duplicate requests -> 1 created, 19 replayed" \
  || bad "idempotency race" "created=$created replayed=$replayed"
[ "$(balance "$FEES" posted)" = "$((fees_before + 700))" ] \
  && ok "exactly one accounting effect" \
  || bad "idempotency race balance" "expected $((fees_before + 700)), got $(balance "$FEES" posted)"

# 20 holds against funds for 10: nothing over-reserved.
RL="$(post /v1/ledgers "{\"name\":\"race-$RUN\"}" "$TMP/rl.json" >/dev/null; jget "$TMP/rl.json" id)"
LEDGER_SAVED="$LEDGER"; LEDGER="$RL"
RC="$(mkacct assets:cash asset DEBIT)"; RW="$(mkacct liabilities:w liability CREDIT)"
post /v1/transactions "{\"ledger_id\":\"$RL\",\"idempotency_key\":\"race-fund-$RUN\",\"postings\":[
  {\"account_id\":\"$RC\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"10000\"}},
  {\"account_id\":\"$RW\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"10000\"}}]}" \
  "$TMP/rf.json" >/dev/null
for i in $(seq 1 20); do
  ( post /v1/holds "{\"ledger_id\":\"$RL\",\"account_id\":\"$RW\",\"idempotency_key\":\"race-h-$RUN-$i\",
    \"amount\":{\"asset\":\"USD\",\"amount\":\"1000\"}}" "$TMP/rh$i.json" > "$TMP/hcode.$i" ) &
done
wait
cat "$TMP"/hcode.* > "$TMP/hcodes"
acc="$(grep -c '^201$' "$TMP/hcodes" || true)"
[ "$acc" = "10" ] && ok "20 holds against funds for 10 -> exactly 10 accepted" \
                  || bad "hold race" "accepted=$acc (expected 10)"
[ "$(balance "$RW" held)" = "10000" ] && [ "$(balance "$RW" available)" = "0" ] \
  && ok "held=10000, available=0 — nothing over-reserved" \
  || bad "hold race balance" "held=$(balance "$RW" held) available=$(balance "$RW" available)"
LEDGER="$LEDGER_SAVED"
fi

# ---------------------------------------------------------------------------
head1 "G · Trial balance"

curl -s "$API/v1/trial-balance?ledger_id=$LEDGER" -H "$H_AUTH" -o "$TMP/tb.json"
python3 - "$TMP/tb.json" <<'PY' && ok "trial balance: total debits == total credits" || bad "trial balance" "debits != credits"
import json,sys
rows=json.load(open(sys.argv[1]))["rows"]
d=sum(int(r["debits"]) for r in rows); c=sum(int(r["credits"]) for r in rows)
print(f"        debits={d} credits={c}")
raise SystemExit(0 if d==c else 1)
PY

# ---------------------------------------------------------------------------
head1 "H · Account tree — parents aggregate, only leaves post"

# "assets" arrives after assets:cash: it is born a parent.
post /v1/accounts "{\"ledger_id\":\"$LEDGER\",\"name\":\"assets\",\"type\":\"asset\",\"normal_balance\":\"DEBIT\"}" \
  "$TMP/p.json" >/dev/null
PARENT="$(jget "$TMP/p.json" id)"
[ -n "$PARENT" ] && [ "$(jget "$TMP/p.json" postable)" = "False" ] \
  && ok "parent account created, postable=false" || bad "parent account" "$(head -c 200 "$TMP/p.json")"
curl -s "$API/v1/accounts/$PARENT/balances" -H "$H_AUTH" -o "$TMP/pb.json"
[ "$(jget "$TMP/pb.json" aggregate)" = "True" ] && [ "$(jget "$TMP/pb.json" data.0.posted)" = "$(balance "$CASH" posted)" ] \
  && ok "parent balance is the sum of its children ($(jget "$TMP/pb.json" data.0.posted))" \
  || bad "aggregate balance" "$(head -c 200 "$TMP/pb.json")"

post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"to-parent-$RUN\",\"postings\":[
  {\"account_id\":\"$PARENT\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"100\"}},
  {\"account_id\":\"$FEES\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"100\"}}]}" \
  "$TMP/e.json" >/dev/null
expect_code "posting to a parent -> account_not_postable" account_not_postable "$TMP/e.json"

post /v1/accounts "{\"ledger_id\":\"$LEDGER\",\"name\":\"assets:cash:usd\",\"type\":\"asset\",\"normal_balance\":\"DEBIT\"}" \
  "$TMP/e.json" >/dev/null
expect_code "child under an account with postings -> parent_account_has_activity" parent_account_has_activity "$TMP/e.json"

# ---------------------------------------------------------------------------
head1 "I · Account controls — freeze, close"

deposit() { # deposit KEY AMOUNT ACCOUNT -> cash to ACCOUNT
  post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"$1\",\"postings\":[
    {\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$2\"}},
    {\"account_id\":\"$3\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$2\"}}]}" \
    "$TMP/d.json"
}

code="$(patch "/v1/accounts/$WALLET" '{"status":"frozen"}' "$TMP/acc.json" | tr -d "[:space:]")"
[ "$code" = "200" ] && [ "$(jget "$TMP/acc.json" status)" = "frozen" ] \
  && ok "wallet frozen (200)" || bad "freeze" "HTTP $code: $(head -c 200 "$TMP/acc.json")"
deposit "frozen-dep-$RUN" 100 "$WALLET" >/dev/null
expect_code "transaction on a frozen account -> account_inactive" account_inactive "$TMP/d.json"
post /v1/holds "{\"ledger_id\":\"$LEDGER\",\"account_id\":\"$WALLET\",\"idempotency_key\":\"frozen-hold-$RUN\",
  \"amount\":{\"asset\":\"USD\",\"amount\":\"1\"}}" "$TMP/e.json" >/dev/null
expect_code "hold on a frozen account -> account_inactive" account_inactive "$TMP/e.json"

patch "/v1/accounts/$WALLET" '{"status":"active"}' "$TMP/acc.json" >/dev/null
code="$(deposit "thawed-dep-$RUN" 100 "$WALLET" | tr -d "[:space:]")"
[ "$code" = "201" ] && ok "unfrozen, a deposit posts again (201)" || bad "deposit after unfreeze" "HTTP $code: $(head -c 200 "$TMP/d.json")"

patch "/v1/accounts/$WALLET" '{"status":"closed"}' "$TMP/e.json" >/dev/null
expect_code "closing an account with a balance -> conflict" conflict "$TMP/e.json"

EMPTY="$(mkacct "liabilities:closing:$RUN" liability CREDIT)"
code="$(patch "/v1/accounts/$EMPTY" '{"status":"closed"}' "$TMP/acc.json" | tr -d "[:space:]")"
[ "$code" = "200" ] && [ "$(jget "$TMP/acc.json" status)" = "closed" ] \
  && ok "an empty account closes (200)" || bad "close" "HTTP $code: $(head -c 200 "$TMP/acc.json")"
patch "/v1/accounts/$EMPTY" '{"status":"active"}' "$TMP/e.json" >/dev/null
expect_code "reopening a closed account -> conflict" conflict "$TMP/e.json"
deposit "closed-dep-$RUN" 100 "$EMPTY" >/dev/null
expect_code "transaction on a closed account -> account_inactive" account_inactive "$TMP/d.json"

# A parent receives no movements: freezing it would govern nothing.
patch "/v1/accounts/$PARENT" '{"status":"frozen"}' "$TMP/e.json" >/dev/null
expect_code "freezing a parent account -> account_not_postable" account_not_postable "$TMP/e.json"

# ---------------------------------------------------------------------------
head1 "J · Discarding a draft — staging has an exit"

DA="$(mkacct "assets:discard:$RUN" asset DEBIT)"
DB="$(mkacct "liabilities:discard:$RUN" liability CREDIT)"
post /v1/transactions "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"draft-$RUN\",\"status\":\"draft\",\"postings\":[
  {\"account_id\":\"$DA\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"100\"}},
  {\"account_id\":\"$DB\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"100\"}}]}" \
  "$TMP/dr.json" >/dev/null
DRAFT="$(jget "$TMP/dr.json" id)"
[ "$(jget "$TMP/dr.json" status)" = "draft" ] && [ "$(balance "$DA" pending)" = "100" ] \
  && ok "a draft holds 100 pending" || bad "draft" "$(head -c 200 "$TMP/dr.json")"

code="$(post "/v1/transactions/$DRAFT/discard" '' "$TMP/dr.json" | tr -d "[:space:]")"
[ "$code" = "200" ] && [ "$(jget "$TMP/dr.json" status)" = "discarded" ] && [ -z "$(jget "$TMP/dr.json" posted_at)" ] \
  && ok "discard -> status discarded, no posted_at (200)" || bad "discard" "HTTP $code: $(head -c 200 "$TMP/dr.json")"
[ "$(balance "$DA" pending)" = "0" ] && [ "$(balance "$DA" posted)" = "0" ] \
  && ok "pending is back to 0, posted untouched" || bad "pending after discard" "pending=$(balance "$DA" pending) posted=$(balance "$DA" posted)"

code="$(post "/v1/transactions/$DRAFT/discard" '' "$TMP/dr.json" | tr -d "[:space:]")"
[ "$code" = "200" ] && [ "$(jget "$TMP/dr.json" status)" = "discarded" ] \
  && ok "discarding again is idempotent (200)" || bad "second discard" "HTTP $code: $(head -c 200 "$TMP/dr.json")"

post "/v1/transactions/$DRAFT/post" '' "$TMP/e.json" >/dev/null
expect_code "posting a discarded transaction -> conflict" conflict "$TMP/e.json"
post "/v1/transactions/$TXID/discard" '' "$TMP/e.json" >/dev/null
expect_code "discarding a posted transaction -> conflict" conflict "$TMP/e.json"

# ---------------------------------------------------------------------------
head1 "K · FX conversion — a posting group priced by an immutable quote"

KW="$(mkacct "liabilities:fx-usd:$RUN" liability CREDIT)"
KE="$(mkacct "liabilities:fx-eur:$RUN" liability CREDIT)"
KFX="$(mkacct "assets:fx:$RUN" asset DEBIT)"
deposit "fx-dep-$RUN" 10000 "$KW" >/dev/null
EXPIRES="$(python3 -c 'import datetime as d; print((d.datetime.now(d.timezone.utc)+d.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ"))')"
code="$(post /v1/fx-quotes "{\"base_asset\":\"USD\",\"quote_asset\":\"EUR\",\"rate\":\"0.9213\",
  \"source\":\"golden\",\"expires_at\":\"$EXPIRES\"}" "$TMP/q.json" | tr -d "[:space:]")"
QUOTE="$(jget "$TMP/q.json" id)"
[ "$code" = "201" ] && [ "$(jget "$TMP/q.json" rate)" = "0.9213" ] \
  && ok "quote 1 USD = 0.9213 EUR stored (201)" || bad "fx quote" "HTTP $code: $(head -c 200 "$TMP/q.json")"

fxgroup() { # fxgroup KEY USD EUR [EXTRA_POSTINGS_FOR_THE_USD_LEG]
  post /v1/posting-groups "{\"ledger_id\":\"$LEDGER\",\"idempotency_key\":\"$1\",
    \"fx\":{\"quote_id\":\"$QUOTE\",\"account_id\":\"$KFX\"},\"transactions\":[
    {\"description\":\"USD leg\",\"postings\":[
      {\"account_id\":\"$KW\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$2\"}},
      {\"account_id\":\"$KFX\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$2\"}}${4:-}]},
    {\"description\":\"EUR leg\",\"postings\":[
      {\"account_id\":\"$KFX\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"EUR\",\"amount\":\"$3\"}},
      {\"account_id\":\"$KE\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"EUR\",\"amount\":\"$3\"}}]}]}" \
    "$TMP/g.json"
}

code="$(fxgroup "fx-$RUN" 10000 9213 | tr -d "[:space:]")"
GROUP="$(jget "$TMP/g.json" id)"
[ "$code" = "201" ] && [ "$(jget "$TMP/g.json" transactions.1.posting_group_id)" = "$GROUP" ] \
  && [ "$(jget "$TMP/g.json" transactions.0.idempotency_key)" = "fx-$RUN/1" ] \
  && ok "100.00 USD -> 92.13 EUR posted as two single-asset entries (201)" \
  || bad "posting group" "HTTP $code: $(head -c 300 "$TMP/g.json")"
[ "$(balance "$KW" posted)" = "0" ] && [ "$(balance "$KE" posted)" = "9213" ] \
  && ok "USD wallet 0, EUR wallet 9213" || bad "fx balances" "usd=$(balance "$KW" posted) eur=$(balance "$KE" posted)"

code="$(fxgroup "fx-$RUN" 10000 9213 | tr -d "[:space:]")"
[ "$code" = "200" ] && [ "$(jget "$TMP/g.json" id)" = "$GROUP" ] \
  && ok "same key + payload replays the group (200)" || bad "group replay" "HTTP $code: $(head -c 200 "$TMP/g.json")"

deposit "fx-dep2-$RUN" 10000 "$KW" >/dev/null
fxgroup "fx-off-$RUN" 10000 9300 >/dev/null
expect_code "legs off the quoted rate -> fx_rate_mismatch" fx_rate_mismatch "$TMP/g.json"
fxgroup "fx-mixed-$RUN" 10000 9213 ",
      {\"account_id\":\"$KW\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"EUR\",\"amount\":\"1\"}},
      {\"account_id\":\"$KFX\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"EUR\",\"amount\":\"1\"}}" >/dev/null
expect_code "a member mixing USD and EUR -> validation_failed" validation_failed "$TMP/g.json"
[ "$(balance "$KW" posted)" = "10000" ] && ok "rejected groups moved nothing" || bad "after rejects" "usd=$(balance "$KW" posted)"

# ---------------------------------------------------------------------------
head1 "L · Posting rules — a canonical event booked by a versioned rule"

LW="$(mkacct "liabilities:rules:$RUN" liability CREDIT)"
ET="deposit.settled.$RUN"
rule() { # rule LINES_JSON
  post /v1/posting-rules "{\"ledger_id\":\"$LEDGER\",\"event_type\":\"$ET\",\"lines\":$1}" "$TMP/r.json"
}
code="$(rule "[{\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":\"gross\"},
  {\"account\":\"wallet\",\"direction\":\"CREDIT\",\"amount\":\"net\"},
  {\"account_id\":\"$FEES\",\"direction\":\"CREDIT\",\"amount\":\"fee\"}]" | tr -d "[:space:]")"
RULE1="$(jget "$TMP/r.json" id)"
[ "$code" = "201" ] && [ "$(jget "$TMP/r.json" version)" = "1" ] \
  && ok "rule v1 published (201)" || bad "rule v1" "HTTP $code: $(head -c 200 "$TMP/r.json")"

event() { # event KEY GROSS NET FEE [RULE_VERSION]
  post /v1/posting-events "{\"ledger_id\":\"$LEDGER\",\"event_type\":\"$ET\",\"idempotency_key\":\"$1\",
    \"rule_version\":${5:-0},\"asset\":\"USD\",\"amounts\":{\"gross\":\"$2\",\"net\":\"$3\",\"fee\":\"$4\"},
    \"accounts\":{\"wallet\":\"$LW\"}}" "$TMP/ev.json"
}
code="$(event "ev-$RUN" 10000 9700 300 | tr -d "[:space:]")"
[ "$code" = "201" ] && [ "$(jget "$TMP/ev.json" transaction.posting_rule_id)" = "$RULE1" ] \
  && [ "$(balance "$LW" posted)" = "9700" ] \
  && ok "event booked by rule v1: wallet 9700, entry names the rule (201)" || bad "posting event" "HTTP $code: $(head -c 300 "$TMP/ev.json")"
code="$(event "ev-$RUN" 10000 9700 300 | tr -d "[:space:]")"
[ "$code" = "200" ] && [ "$(balance "$LW" posted)" = "9700" ] \
  && ok "same event replays (200), nothing booked twice" || bad "event replay" "HTTP $code: $(head -c 200 "$TMP/ev.json")"

rule "[{\"account_id\":\"$CASH\",\"direction\":\"DEBIT\",\"amount\":\"gross\"},
  {\"account\":\"wallet\",\"direction\":\"CREDIT\",\"amount\":\"gross\"}]" >/dev/null
[ "$(jget "$TMP/r.json" version)" = "2" ] && ok "rule v2 published; v1 is kept" || bad "rule v2" "$(head -c 200 "$TMP/r.json")"
event "ev-v1-$RUN" 1000 900 100 1 >/dev/null
[ "$(jget "$TMP/ev.json" rule_version)" = "1" ] && [ "$(balance "$LW" posted)" = "10600" ] \
  && ok "an event can still ask for v1" || bad "event v1" "$(head -c 200 "$TMP/ev.json")"
event "ev-bad-$RUN" 1000 900 50 1 >/dev/null
expect_code "event amounts that do not balance -> unbalanced_transaction" unbalanced_transaction "$TMP/ev.json"

# ---------------------------------------------------------------------------
head1 "M · Transfer between ledgers — one entry per ledger, due-to / due-from"

post /v1/ledgers "{\"name\":\"golden-sub-$RUN\"}" "$TMP/l2.json" >/dev/null
SUB="$(jget "$TMP/l2.json" id)"
subacct() {
  post /v1/accounts "{\"ledger_id\":\"$SUB\",\"name\":\"$1\",\"type\":\"$2\",\"normal_balance\":\"$3\"}" "$TMP/a.json" >/dev/null
  jget "$TMP/a.json" id
}
SCASH="$(subacct assets:cash asset DEBIT)"
SDUE="$(subacct liabilities:due-to:main liability CREDIT)"
MDUE="$(mkacct "assets:due-from:sub:$RUN" asset DEBIT)"
[ -n "$SUB" ] && [ -n "$SCASH" ] && [ -n "$SDUE" ] && [ -n "$MDUE" ] \
  && ok "second ledger with its due-to account, due-from in the first" || bad "transfer setup" "$(head -c 200 "$TMP/a.json")"

xfer() { # xfer KEY OUT IN [TARGET_LEDGER]
  post /v1/ledger-transfers "{\"idempotency_key\":\"$1\",\"reference\":\"intercompany\",
    \"source\":{\"ledger_id\":\"$LEDGER\",\"due_account_id\":\"$MDUE\",\"postings\":[
      {\"account_id\":\"$MDUE\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$2\"}},
      {\"account_id\":\"$CASH\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$2\"}}]},
    \"target\":{\"ledger_id\":\"${4:-$SUB}\",\"due_account_id\":\"$SDUE\",\"postings\":[
      {\"account_id\":\"$SCASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$3\"}},
      {\"account_id\":\"$SDUE\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$3\"}}]}}" "$TMP/x.json"
}
code="$(xfer "ic-$RUN" 10000 10000 | tr -d "[:space:]")"
XFER="$(jget "$TMP/x.json" id)"
[ "$code" = "201" ] && [ "$(jget "$TMP/x.json" source.transaction.transfer_id)" = "$XFER" ] \
  && [ "$(jget "$TMP/x.json" target.transaction.ledger_id)" = "$SUB" ] \
  && ok "transfer posted as two entries, one per ledger, same transfer_id (201)" || bad "ledger transfer" "HTTP $code: $(head -c 300 "$TMP/x.json")"
[ "$(balance "$MDUE" posted)" = "10000" ] && [ "$(balance "$SDUE" posted)" = "10000" ] && [ "$(balance "$SCASH" posted)" = "10000" ] \
  && ok "due-from 10000 in the first ledger eliminates due-to 10000 in the second" \
  || bad "transfer balances" "due_from=$(balance "$MDUE" posted) due_to=$(balance "$SDUE" posted) cash=$(balance "$SCASH" posted)"
code="$(xfer "ic-$RUN" 10000 10000 | tr -d "[:space:]")"
[ "$code" = "200" ] && [ "$(jget "$TMP/x.json" id)" = "$XFER" ] \
  && ok "same key + payload replays the transfer (200)" || bad "transfer replay" "HTTP $code: $(head -c 200 "$TMP/x.json")"
xfer "ic-off-$RUN" 10000 9999 >/dev/null
expect_code "sides that do not eliminate -> transfer_unbalanced" transfer_unbalanced "$TMP/x.json"
xfer "ic-same-$RUN" 100 100 "$LEDGER" >/dev/null
expect_code "a transfer inside one ledger -> validation_failed" validation_failed "$TMP/x.json"

# ---------------------------------------------------------------------------
head1 "N · Hold expiry — an expired hold stops reserving funds"

EXPW="$(mkacct "liabilities:customer:expiry:$RUN" liability CREDIT)"
code="$(deposit "exp-dep-$RUN" 1000 "$EXPW" | tr -d "[:space:]")"
[ "$code" = "201" ] && ok "fresh wallet funded with 1000" || bad "expiry setup" "HTTP $code: $(head -c 200 "$TMP/d.json")"
# 3 s ahead; the sleep below leaves 2 s of slack for client/server clock skew.
EXP_AT="$(python3 -c 'import datetime as d; print((d.datetime.now(d.timezone.utc)+d.timedelta(seconds=3)).strftime("%Y-%m-%dT%H:%M:%SZ"))')"
post /v1/holds "{\"ledger_id\":\"$LEDGER\",\"account_id\":\"$EXPW\",\"idempotency_key\":\"hold-exp-$RUN\",
  \"amount\":{\"asset\":\"USD\",\"amount\":\"400\"},\"expires_at\":\"$EXP_AT\"}" "$TMP/h.json" >/dev/null
EXPHOLD="$(jget "$TMP/h.json" id)"
[ -n "$EXPHOLD" ] && [ "$(balance "$EXPW" available)" = "600" ] \
  && ok "hold of 400 expiring in 3 s reserves funds (available 600)" || bad "expiring hold" "$(head -c 200 "$TMP/h.json")"
sleep 5
# Whether or not the sweeper got there first, a capture past expires_at is
# refused and leaves the hold expired with its funds free.
post "/v1/holds/$EXPHOLD/capture" '{}' "$TMP/e.json" >/dev/null
expect_code "capture past expires_at -> hold_expired" hold_expired "$TMP/e.json"
curl -s "$API/v1/holds/$EXPHOLD" -H "$H_AUTH" -o "$TMP/c.json"
[ "$(jget "$TMP/c.json" status)" = "expired" ] && ok "hold status is expired" || bad "expired status" "$(head -c 200 "$TMP/c.json")"
[ "$(balance "$EXPW" held)" = "0" ] && [ "$(balance "$EXPW" available)" = "1000" ] \
  && ok "expiry freed the funds (held 0, available 1000)" || bad "funds after expiry" "held=$(balance "$EXPW" held) available=$(balance "$EXPW" available)"
post "/v1/holds/$EXPHOLD/release" '{}' "$TMP/e.json" >/dev/null
expect_code "release of an expired hold -> hold_expired" hold_expired "$TMP/e.json"

# ---------------------------------------------------------------------------
head1 "O · Adjustments are never drafts — maker-checker writes posted entries"

post /v1/ledgers "{\"name\":\"golden-adj-$RUN\"}" "$TMP/l3.json" >/dev/null
ADJL="$(jget "$TMP/l3.json" id)"
adjacct() {
  post /v1/accounts "{\"ledger_id\":\"$ADJL\",\"name\":\"$1\",\"type\":\"$2\",\"normal_balance\":\"$3\"}" "$TMP/a.json" >/dev/null
  jget "$TMP/a.json" id
}
ACASH="$(adjacct assets:cash asset DEBIT)"
AEQ="$(adjacct equity:retained equity CREDIT)"
ts() { python3 -c 'import datetime as d,sys; print((d.datetime.now(d.timezone.utc)+d.timedelta(minutes=int(sys.argv[1]))).strftime("%Y-%m-%dT%H:%M:%SZ"))' "$1"; }
post /v1/periods "{\"ledger_id\":\"$ADJL\",\"name\":\"last-hour\",\"starts_at\":\"$(ts -120)\",\"ends_at\":\"$(ts -60)\"}" "$TMP/p.json" >/dev/null
PERIOD="$(jget "$TMP/p.json" id)"
code="$(patch "/v1/periods/$PERIOD" '{"status":"soft_closed"}' "$TMP/p.json" | tr -d "[:space:]")"
[ -n "$ACASH" ] && [ -n "$AEQ" ] && [ "$code" = "200" ] \
  && ok "ledger with a soft-closed period" || bad "adjustment setup" "HTTP $code: $(head -c 200 "$TMP/p.json")"
adjust() { # adjust KEY STATUS
  post /v1/transactions "{\"ledger_id\":\"$ADJL\",\"idempotency_key\":\"$1\",\"status\":\"$2\",
    \"effective_at\":\"$(ts -90)\",\"adjusts_period_id\":\"$PERIOD\",\"postings\":[
    {\"account_id\":\"$ACASH\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"100\"}},
    {\"account_id\":\"$AEQ\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"100\"}}]}" "$TMP/adj.json" >/dev/null
}
adjust "adj-draft-$RUN" draft
expect_code "a draft adjustment -> validation_failed (never a draft, ADR-009)" validation_failed "$TMP/adj.json"
adjust "adj-direct-$RUN" posted
expect_code "a posted adjustment without a request -> approval_required" approval_required "$TMP/adj.json"

# ---------------------------------------------------------------------------
head1 "P · Public provider callbacks — signed with a per-source secret (ADR-017)"

# Token mode goes through the gateway ($API); dev mode talks to recon directly.
if [ -n "$TOKEN_MODE" ]; then RECON="$API"; else RECON="${RECON_API:-http://localhost:8083}"; fi
if [ -z "$TOKEN_MODE" ] && ! curl -sf "$RECON/healthz" >/dev/null 2>&1; then
  printf '  SKIP  P: reconciliation is not answering at %s/healthz (set RECON_API)\n' "$RECON"
else
  if [ -n "$TOKEN_MODE" ]; then # the tenant is the token's tenant_id claim
    CB_TENANT="$(python3 -c 'import base64,json,sys; p=sys.argv[1].split(".")[1]; print(json.loads(base64.urlsafe_b64decode(p+"="*(-len(p)%4)))["tenant_id"])' "$TOKEN")"
  else
    CB_TENANT="$TENANT"
  fi
  rpost() { curl -s -X POST "$RECON$1" -H "$H_AUTH" -H "$H_JSON" -d "$2" -o "$3" -w '%{http_code}'; }
  pubcb() { # pubcb SECRET BODY -> status; no Authorization header, only the signature
    local t sig; t="$(date +%s)"
    sig="$(python3 -c 'import hmac,hashlib,sys; print(hmac.new(sys.argv[1].encode(),(sys.argv[2]+"."+sys.argv[3]).encode(),hashlib.sha256).hexdigest())' "$1" "$t" "$2")"
    curl -s -X POST "$RECON/v1/reconciliation/public/$CB_TENANT/sources/$CBSRC/callbacks" -H "$H_JSON" \
      -H "LedgerCore-Timestamp: $t" -H "LedgerCore-Signature: v1=$sig" --data-binary "$2" -o "$TMP/pcb.json" -w '%{http_code}'
  }
  rpost /v1/reconciliation/sources "{\"name\":\"golden-cb-$RUN\",\"kind\":\"psp\"}" "$TMP/src.json" >/dev/null
  CBSRC="$(jget "$TMP/src.json" id)"
  code="$(rpost "/v1/reconciliation/sources/$CBSRC/callback-secret" '' "$TMP/sec.json")"
  SEC1="$(jget "$TMP/sec.json" secret)"
  [ "$code" = "201" ] && [ -n "$SEC1" ] && ok "callback secret created, shown once" || bad "callback secret" "HTTP $code: $(head -c 200 "$TMP/sec.json")"
  CB='{"event_id":"evt-'$RUN'","event_type":"transaction","occurred_at":"2026-10-19T12:00:00Z","data":{"external_ref":"po-'$RUN'","amount":"1050","asset":"USD"}}'
  code="$(pubcb "$SEC1" "$CB")"
  [ "$code" = "201" ] && [ "$(jget "$TMP/pcb.json" status)" = "processed" ] \
    && ok "signed public callback stored without a JWT" || bad "signed public callback" "HTTP $code: $(head -c 200 "$TMP/pcb.json")"
  code="$(pubcb "$SEC1" "$CB")"
  [ "$code" = "200" ] && [ "$(jget "$TMP/pcb.json" duplicates)" = "1" ] \
    && ok "redelivery -> 200, counted as a duplicate" || bad "redelivery" "HTTP $code: $(head -c 200 "$TMP/pcb.json")"
  code="$(pubcb "lccb_not-the-secret" "$CB")"
  [ "$code" = "401" ] && expect_code "wrong signature -> 401 unauthorized" unauthorized "$TMP/pcb.json" \
    || bad "wrong signature" "HTTP $code: $(head -c 200 "$TMP/pcb.json")"
  code="$(rpost "/v1/reconciliation/sources/$CBSRC/callback-secret" '' "$TMP/sec.json")"
  CB2="${CB/evt-$RUN/evt2-$RUN}"
  [ "$code" = "200" ] && [ "$(pubcb "$SEC1" "$CB2")" = "201" ] \
    && ok "rotation -> 200; the previous secret still verifies within the grace window" \
    || bad "rotation" "HTTP $code: $(head -c 200 "$TMP/pcb.json")"
fi

# ---------------------------------------------------------------------------
head1 "Q · Payout in flight — funds leave the wallet when the payout is sent, not when the bank confirms"

# No hold: a hold expires and frees the funds, so a late bank confirmation could
# find them spent. Sending moves them to liabilities:payouts_in_flight (still
# owed to the customer, still covered); confirming moves them to the provider's
# custody; a bank rejection reverses the send. docs/payouts-en-vuelo.md.
post /v1/ledgers "{\"name\":\"golden-payout-$RUN\"}" "$TMP/l4.json" >/dev/null
PL="$(jget "$TMP/l4.json" id)"
pacct() { # pacct NAME TYPE NORMAL [FUND_CLASS]
  local fc=""; [ -n "${4:-}" ] && fc=",\"fund_class\":\"$4\""
  post /v1/accounts "{\"ledger_id\":\"$PL\",\"name\":\"$1\",\"type\":\"$2\",\"normal_balance\":\"$3\"$fc}" "$TMP/a.json" >/dev/null
  jget "$TMP/a.json" id
}
PCUST="$(pacct assets:custody:bank-x asset DEBIT customer)"
PW="$(pacct liabilities:customer:wallet liability CREDIT)"
PIF="$(pacct liabilities:payouts_in_flight:bank-x liability CREDIT)"
PFEE="$(pacct revenue:fees revenue CREDIT)"
mv3() { # mv3 KEY DR_ACCT DR_AMT CR1_ACCT CR1_AMT [CR2_ACCT CR2_AMT]
  local extra=""
  [ -n "${6:-}" ] && extra=",{\"account_id\":\"$6\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$7\"}}"
  post /v1/transactions "{\"ledger_id\":\"$PL\",\"idempotency_key\":\"$1\",\"postings\":[
    {\"account_id\":\"$2\",\"direction\":\"DEBIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$3\"}},
    {\"account_id\":\"$4\",\"direction\":\"CREDIT\",\"amount\":{\"asset\":\"USD\",\"amount\":\"$5\"}}$extra]}" "$TMP/pm.json" >/dev/null
}
pbal() { curl -s "$API/v1/accounts/$1/balances" -H "$H_AUTH" -o "$TMP/b.json"; jget "$TMP/b.json" "data.0.$2"; }
pcov() { curl -s "$API/v1/ledgers/$PL/coverage" -H "$H_AUTH" -o "$TMP/cov.json"; jget "$TMP/cov.json" "data.0.$1"; }

mv3 "po-fund-$RUN" "$PCUST" 1000 "$PW" 1000
[ "$(pbal "$PW" posted)" = "1000" ] && [ "$(pcov covered)" = "True" ]   && ok "wallet funded with 1000, coverage ok" || bad "payout setup" "$(head -c 200 "$TMP/pm.json")"

# Send 600 + fee 10: wallet -> in flight (+ fee to revenue). Money has not left custody.
mv3 "po-send-$RUN" "$PW" 610 "$PIF" 600 "$PFEE" 10
SEND="$(jget "$TMP/pm.json" id)"
[ -n "$SEND" ] && [ "$(pbal "$PW" available)" = "390" ] && [ "$(pbal "$PIF" posted)" = "600" ] && [ "$(pbal "$PFEE" posted)" = "10" ]   && ok "sent: wallet 390, in flight 600, fee 10" || bad "payout send" "$(head -c 200 "$TMP/pm.json")"
[ "$(pcov customer_liabilities)" = "990" ] && [ "$(pcov covered)" = "True" ]   && ok "coverage still ok: the in-flight 600 is still owed and still backed" || bad "coverage in flight" "$(head -c 200 "$TMP/cov.json")"
mv3 "po-spend-$RUN" "$PW" 391 "$PCUST" 391
expect_code "the customer cannot spend what is in flight -> insufficient_funds" insufficient_funds "$TMP/pm.json"

# Confirmation does not touch the wallet, so it posts even with the wallet frozen.
patch "/v1/accounts/$PW" '{"status":"frozen"}' "$TMP/acc.json" >/dev/null
mv3 "po-send-frozen-$RUN" "$PW" 10 "$PIF" 10
expect_code "a frozen wallet cannot send a payout -> account_inactive" account_inactive "$TMP/pm.json"
mv3 "po-confirm-$RUN" "$PIF" 600 "$PCUST" 600
[ -n "$(jget "$TMP/pm.json" id)" ] && [ "$(pbal "$PIF" posted)" = "0" ] && [ "$(pbal "$PCUST" posted)" = "400" ]   && ok "bank confirmed with the wallet frozen: in flight 0, custody 400" || bad "payout confirm" "$(head -c 200 "$TMP/pm.json")"
[ "$(pcov customer_assets)" = "400" ] && [ "$(pcov customer_liabilities)" = "390" ] && [ "$(pcov covered)" = "True" ]   && ok "coverage after confirmation: 400 backs 390" || bad "coverage after confirm" "$(head -c 200 "$TMP/cov.json")"
patch "/v1/accounts/$PW" '{"status":"active"}' "$TMP/acc.json" >/dev/null

# The other branch: the bank rejects, the send is reversed (fee included).
mv3 "po-send2-$RUN" "$PW" 205 "$PIF" 200 "$PFEE" 5
SEND2="$(jget "$TMP/pm.json" id)"
[ -n "$SEND2" ] && [ "$(pbal "$PW" available)" = "185" ] && [ "$(pbal "$PIF" posted)" = "200" ]   && ok "second payout sent: wallet 185, in flight 200" || bad "second send" "$(head -c 200 "$TMP/pm.json")"
post "/v1/transactions/$SEND2/reverse" '{}' "$TMP/r.json" >/dev/null
[ -n "$(jget "$TMP/r.json" id)" ] && [ "$(pbal "$PW" available)" = "390" ] && [ "$(pbal "$PIF" posted)" = "0" ] && [ "$(pbal "$PFEE" posted)" = "10" ]   && ok "bank rejected: the reversal returns wallet 390 (fee refunded), in flight 0" || bad "payout reject" "$(head -c 200 "$TMP/r.json")"

# ---------------------------------------------------------------------------
printf '\n\033[1m%s\033[0m\n' "Result"
printf '  passed: %d\n  failed: %d\n' "$pass" "$fail"
[ "$fail" -eq 0 ] || exit 1
