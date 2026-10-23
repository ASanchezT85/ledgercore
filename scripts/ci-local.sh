#!/usr/bin/env bash
# Copyright 2025-2026 Alexander J. Sánchez T.
# SPDX-License-Identifier: FSL-1.1-ALv2

# ci-local.sh — reproducible CI on a CLEAN CLONE, no GitHub Actions required.
#
# Runs EVERY gate of .github/workflows/ci.yml against a fresh `git archive`
# checkout of a commit, so the result is evidence that the tree is green from a
# clean state (Anexo B, punto 7). Entry points: `make verify` and the pre-push
# hook (.githooks/pre-push, installed with `make hooks`).
#
# Usage:
#   scripts/ci-local.sh [REF]           # default REF=HEAD (uncommitted edits are NOT tested)
#   LEDGERCORE_CI_PG_ADMIN_URL=postgres://postgres:postgres@localhost:5432/ledgercore \
#     scripts/ci-local.sh               # use your own empty Postgres 17 instead of Docker
#
# Requires: go 1.26, node + npx + pnpm, git, Docker (daemon running). gitleaks
# is used if installed, otherwise its Docker image. NO psql and NO goose CLI:
# each service's Go TestMain provisions the real role model itself via pgx
# (roles + schema + goose migrate as migrator + grants), then runs its
# integration + RLS + purge tests as the NOBYPASSRLS runtime role — the exact
# mechanism of the CI `pg-integration` matrix. The `role-separation` gate runs
# psql INSIDE its own throwaway postgres:17 container.
#
# Works on Linux/macOS and on Windows (Git Bash + Docker Desktop).
set -uo pipefail
export MSYS_NO_PATHCONV=1 # Git Bash: do not rewrite /paths passed to docker

ROOT="$(git -C "$(dirname "$0")/.." rev-parse --show-toplevel)"
REF="${1:-HEAD}"
WORK="$(mktemp -d)"
LOG="${CI_LOCAL_LOG:-$ROOT/ci-local-evidence.txt}"
PG_CT="lc-verify-pg-$$"
RS_CT="lc-verify-rs-$$"
PG_PORT="${LEDGERCORE_CI_PG_PORT:-55432}"
START=$SECONDS
fail=0

cleanup() { docker rm -f "$PG_CT" "$RS_CT" >/dev/null 2>&1; rm -rf "$WORK"; }
trap cleanup EXIT

say() { printf '\n=== %s [+%ss] ===\n' "$*" "$((SECONDS - START))" | tee -a "$LOG"; }
run() { echo "\$ $*" | tee -a "$LOG"; "$@" 2>&1 | tee -a "$LOG"; return "${PIPESTATUS[0]}"; }

# Role passwords read by 01-init.sql via psql \getenv (R-003). Dev defaults, the
# same ones ci.yml uses — throwaway databases only.
DEV_ROLE_ENV=(
  -e LEDGERCORE_MIGRATOR_PASSWORD=ledgercore_migrator_dev
  -e LEDGERCORE_LEDGER_RT_PASSWORD=ledgercore_ledger_rt_dev
  -e LEDGERCORE_IDENTITY_RT_PASSWORD=ledgercore_identity_rt_dev
  -e LEDGERCORE_RECON_RT_PASSWORD=ledgercore_recon_rt_dev
  -e LEDGERCORE_WEBHOOKS_RT_PASSWORD=ledgercore_webhooks_rt_dev
)

start_pg() { # name [extra docker args...]
  local name="$1"; shift
  docker run -d --rm --name "$name" -e POSTGRES_DB=ledgercore -e POSTGRES_USER=postgres \
    -e POSTGRES_PASSWORD=postgres "$@" postgres:17 >/dev/null
}
wait_pg() { # name — TCP readiness only succeeds after initdb's final restart
  for _ in $(seq 60); do
    docker exec "$1" pg_isready -q -h 127.0.0.1 -U postgres -d ledgercore && return 0
    sleep 1
  done
  echo "::error::postgres container $1 not ready after 60s" | tee -a "$LOG"; return 1
}

: > "$LOG"
say "CLEAN CLONE of $REF -> $WORK"
git -C "$ROOT" archive "$REF" | tar -x -C "$WORK"
echo "commit: $(git -C "$ROOT" rev-parse "$REF")" | tee -a "$LOG"
cd "$WORK"

# Two branches that each add migration NNNN merge cleanly but make goose panic
# (#112 + #113 both added recon 0010). Check REF together with origin/main so
# the second branch fails before it merges, rebased or not.
say "migration versions unique (REF + origin/main)"
dup=$( { git -C "$ROOT" ls-tree -r --name-only "$REF"
         git -C "$ROOT" ls-tree -r --name-only origin/main 2>/dev/null; } |
  grep -E '/migrations/[0-9]+_[^/]*\.sql$' | sort -u |
  sed -E 's#^(.*/migrations/)([0-9]+)_.*#\1\2#' | sort | uniq -d)
if [ -n "$dup" ]; then
  echo "::error::duplicate migration versions (renumber yours above origin/main): $dup" | tee -a "$LOG"; fail=1
fi

# Start the throwaway databases now; they finish initdb while the Go gates run.
PG_ADMIN="${LEDGERCORE_CI_PG_ADMIN_URL:-}"
if ! docker info >/dev/null 2>&1; then
  echo "::error::Docker is not running — start Docker Desktop" | tee -a "$LOG"; exit 1
fi
# A make from a different msys2 runtime (e.g. devkitPro's) hands its children a
# stripped environment (no USERPROFILE/LOCALAPPDATA/TEMP): Go and docker compose
# then fail with misleading errors. Say so instead.
# Windows Smart App Control blocks freshly built Go test .exe files at random,
# which turns the gate red for no code reason: on Windows the Go gates run in a
# Linux container instead (LEDGERCORE_CI_GO=host forces the local toolchain).
GO_MODE="${LEDGERCORE_CI_GO:-auto}"
if [ "$GO_MODE" = auto ]; then
  case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) GO_MODE=docker ;; *) GO_MODE=host ;; esac
fi
WORK_HOST="$WORK"; command -v cygpath >/dev/null 2>&1 && WORK_HOST="$(cygpath -m "$WORK")"
gosh() { # gosh DIR 'shell commands' [VAR=value...] — Go on the host or in golang:1.27-alpine
  local dir="$1" cmd="$2"; shift 2
  if [ "$GO_MODE" = docker ]; then
    local envs=() kv
    for kv in "$@"; do envs+=(-e "$kv"); done
    local net=(--add-host=host.docker.internal:host-gateway)
    [ -n "${GOSH_NET:-}" ] && net=(--network "$GOSH_NET")
    docker run --rm "${net[@]}" -v "$WORK_HOST:/src" \
      -v lc-verify-gomod:/go/pkg/mod -v lc-verify-gocache:/root/.cache/go-build \
      "${envs[@]}" -w "/src/$dir" golang:1.27-alpine sh -c "$cmd"
  else
    ( cd "$dir" && env "$@" sh -c "$cmd" )
  fi
}
echo "go gates: $GO_MODE" | tee -a "$LOG"
if [ "$GO_MODE" = host ] && { [ -z "$(go env GOMODCACHE 2>/dev/null)" ] || [ "$(go env GOCACHE 2>/dev/null)" = off ] || [ -z "$(go env GOCACHE 2>/dev/null)" ]; }; then
  echo "::error::stripped environment (Go has no module/build cache). Run 'bash scripts/ci-local.sh'" | tee -a "$LOG"
  echo "from Git Bash, or use a make built for Git Bash (e.g. winget install ezwinports.make)." | tee -a "$LOG"
  exit 1
fi
[ -n "$PG_ADMIN" ] || start_pg "$PG_CT" -p "127.0.0.1:$PG_PORT:5432" || fail=1
start_pg "$RS_CT" || fail=1

# Mirrors the CI `go` matrix job: build + vet + test + govulncheck per module
# WITHOUT a Postgres. Integration tests self-skip when
# LEDGERCORE_TEST_DATABASE_URL is unset (the DB-backed gates run below).
for mod in libs/go services/ledger-core services/identity services/reconciliation services/webhooks; do
  say "go build/vet/test/govulncheck — $mod"
  gosh "$mod" 'unset LEDGERCORE_TEST_DATABASE_URL; go build ./... && go vet ./... &&
    go test ./... -count=1 && go run golang.org/x/vuln/cmd/govulncheck@latest ./...' 2>&1 | tee -a "$LOG"
  [ "${PIPESTATUS[0]}" -eq 0 ] || fail=1
done

say "OpenAPI lint (redocly)"
for f in contracts/openapi/*.yaml; do
  run npx --yes @redocly/cli@1 lint "$f" --format=stylish || fail=1
done

# Before the web build: the console prebuild rewrites these copies.
say "OpenAPI anti-drift (contracts vs console copies)"
for src in contracts/openapi/*.yaml; do
  copy="apps/console/public/openapi/$(basename "$src")"
  if [ ! -f "$copy" ]; then echo "::MISSING $copy" | tee -a "$LOG"; fail=1
  elif ! diff -q "$src" "$copy" >/dev/null; then echo "::DRIFT $copy" | tee -a "$LOG"; fail=1
  else echo "ok: $copy in sync" | tee -a "$LOG"; fi
done
for copy in apps/console/public/openapi/*.yaml; do
  [ -f "contracts/openapi/$(basename "$copy")" ] || { echo "::ORPHAN $copy" | tee -a "$LOG"; fail=1; }
done

say "API portal leak guard (contracts, guides, downloads)"
run node scripts/leak-guard.mjs --self-test || fail=1
run node scripts/leak-guard.mjs || fail=1

# A change to the public contracts is a change to the product: the CHANGELOG
# says so. Compared with origin/main, like the migration check above.
say "contract changes carry a CHANGELOG entry"
if git -C "$ROOT" rev-parse -q --verify origin/main >/dev/null; then
  contract_changes=$(git -C "$ROOT" diff --name-only "origin/main...$REF" -- contracts/openapi contracts/events contracts/test-vectors)
  if [ -n "$contract_changes" ] &&
     ! git -C "$ROOT" diff --name-only "origin/main...$REF" | grep -qx CHANGELOG.md; then
    echo "::error::contracts changed without a CHANGELOG.md entry: $contract_changes" | tee -a "$LOG"; fail=1
  else
    echo "ok" | tee -a "$LOG"
  fi
fi

say "docker compose config (base + sandbox overlay)"
# Dummy values so the hardened overlay (${VAR:?}) renders — same as ci.yml.
(
  export LEDGERCORE_DOMAIN=sandbox.example.test LEDGERCORE_ACME_EMAIL=ops@example.test \
    LEDGERCORE_ADMIN_TOKEN=ci-dummy-admin-token LEDGERCORE_MASTER_KEY=ci-dummy-master-key \
    LEDGERCORE_INTERNAL_TOKEN=ci-dummy-internal-token \
    POSTGRES_PASSWORD=ci-dummy-postgres LEDGERCORE_MIGRATOR_PASSWORD=ci-dummy-migrator \
    LEDGERCORE_LEDGER_RT_PASSWORD=ci-dummy-ledger LEDGERCORE_IDENTITY_RT_PASSWORD=ci-dummy-identity \
    LEDGERCORE_RECON_RT_PASSWORD=ci-dummy-recon LEDGERCORE_WEBHOOKS_RT_PASSWORD=ci-dummy-webhooks
  run docker compose -f infra/compose/docker-compose.yml config -q &&
  run docker compose -f infra/compose/docker-compose.yml -f infra/compose/docker-compose.sandbox.yml config -q
) || fail=1

# Full history of the real repo (not the archive), like ci.yml's fetch-depth: 0.
say "secret scan (gitleaks, full history)"
if command -v gitleaks >/dev/null 2>&1; then
  run gitleaks git "$ROOT" --config "$ROOT/.gitleaks.toml" --redact --no-banner || fail=1
else
  ROOT_HOST="$ROOT"; command -v cygpath >/dev/null 2>&1 && ROOT_HOST="$(cygpath -m "$ROOT")"
  run docker run --rm -v "$ROOT_HOST:/repo" zricethezav/gitleaks:v8.28.0 \
    git /repo --config /repo/.gitleaks.toml --redact --no-banner || fail=1
fi

say "Postgres integration gates (4 services)"
# Unified harness convention (R-009): given a SUPERUSER DSN in
# LEDGERCORE_TEST_ADMIN_URL, every service's TestMain provisions its own roles +
# schema, migrates as the migrator, applies grants.sql and runs the suite as its
# NOBYPASSRLS runtime role. Each service manages only its own schema + runtime
# role, so all four share one database.
if [ -z "$PG_ADMIN" ]; then
  PG_ADMIN="postgres://postgres:postgres@127.0.0.1:$PG_PORT/ledgercore"
  wait_pg "$PG_CT" || fail=1
fi
for svc in ledger-core identity reconciliation webhooks; do
  say "provision + migrate + grants + integration/RLS/purge — $svc"
  # In a container, share the throwaway Postgres' network (127.0.0.1:5432 is
  # then the database); an external LEDGERCORE_CI_PG_ADMIN_URL goes via the host.
  admin="$PG_ADMIN" pg_net=""
  if [ "$GO_MODE" = docker ]; then
    if [ -z "${LEDGERCORE_CI_PG_ADMIN_URL:-}" ]; then
      admin="postgres://postgres:postgres@127.0.0.1:5432/ledgercore" pg_net="container:$PG_CT"
    else
      admin="${admin//127.0.0.1/host.docker.internal}"; admin="${admin//localhost/host.docker.internal}"
    fi
  fi
  GOSH_NET="$pg_net" gosh "services/$svc" 'go test ./internal/adapters/postgres/... -count=1' \
    "LEDGERCORE_TEST_ADMIN_URL=$admin" 2>&1 | tee -a "$LOG"
  [ "${PIPESTATUS[0]}" -eq 0 ] || fail=1
done

say "Postgres role separation (init SQL)"
# Same assertions as ci.yml's role-separation job, in its own container (the
# init SQL CREATEs cluster-wide roles that would clash with the harness above).
rs() { docker exec "${DEV_ROLE_ENV[@]}" "$RS_CT" psql -v ON_ERROR_STOP=1 "$@"; }
M="postgres://ledgercore_migrator:ledgercore_migrator_dev@127.0.0.1:5432/ledgercore"
RT="postgres://ledgercore_ledger_rt:ledgercore_ledger_rt_dev@127.0.0.1:5432/ledgercore"
role_separation() {
  docker exec -i "${DEV_ROLE_ENV[@]}" "$RS_CT" psql -v ON_ERROR_STOP=1 -U postgres -d ledgercore -q -f - < infra/postgres/init/01-init.sql || return 1
  for _ in 1 2; do # twice: the runbook re-runs it on live databases
    docker exec -i "$RS_CT" psql -v ON_ERROR_STOP=1 -U postgres -d ledgercore -q -f - < infra/postgres/init/02-reader-role.sql || return 1
  done
  [ "$(rs -U postgres -d ledgercore -tAc "SELECT NOT rolcanlogin AND NOT rolsuper AND NOT rolbypassrls FROM pg_roles WHERE rolname = 'ledgercore_reader'")" = t ] \
    || { echo "::error::ledgercore_reader must start NOLOGIN, NOSUPERUSER, NOBYPASSRLS"; return 1; }
  [ "$(rs -U postgres -d ledgercore -tAc "SELECT bool_and(NOT rolsuper AND NOT rolbypassrls) FROM pg_roles WHERE rolname LIKE 'ledgercore_%_rt'")" = t ] \
    || { echo "::error::a runtime role is SUPERUSER or BYPASSRLS"; return 1; }
  rs "$M" -c "SET search_path=ledger; CREATE TABLE t(id int, tenant_id uuid);" || return 1
  if rs "$RT" -c "SET search_path=ledger; CREATE TABLE hax(id int);" 2>/dev/null; then
    echo "::error::runtime role was able to CREATE a table — DDL not revoked"; return 1; fi
  rs "$RT" -c "SET search_path=ledger; INSERT INTO t VALUES (1, gen_random_uuid()); SELECT count(*) FROM t;" || return 1
  rs "$M" -c "SET search_path=identity; CREATE TABLE secrets(id int);" || return 1
  if rs "$RT" -c "SELECT * FROM identity.secrets;" 2>/dev/null; then
    echo "::error::runtime role read a sibling schema — cross-schema not revoked"; return 1; fi
  if rs "$RT" -c "SET ROLE ledgercore_maint;" 2>/dev/null; then
    echo "::error::runtime role escalated to ledgercore_maint"; return 1; fi
  echo "ok: DDL revoked, sibling schema unreadable, no escalation to maint, reader role idempotent and locked"
}
{ wait_pg "$RS_CT" && role_separation; } 2>&1 | tee -a "$LOG"
[ "${PIPESTATUS[0]}" -eq 0 ] || fail=1

# The console reaches money only through the API (audit 2026-10-22): a database
# driver in its dependencies is a red gate, not a review comment.
say "console has no database driver"
if grep -nE '"(pg|postgres|mysql2?|@prisma/client|prisma|drizzle-orm|knex|kysely)"[[:space:]]*:' apps/console/package.json | tee -a "$LOG"; then
  echo "::DB-DRIVER apps/console must talk to the API, never to the database" | tee -a "$LOG"; fail=1
else echo "ok: no database driver" | tee -a "$LOG"; fi

say "web build (apps/console)"
# The downloads (Postman collection and environment, signing vectors) are
# committed; --check fails when the contracts moved and they did not, and
# replays the shared signing vectors against the Postman signer.
( cd apps/console && run pnpm install --frozen-lockfile=false &&
  run node scripts/build-downloads.mjs --check && run pnpm build ) || fail=1

say "RESULT ($((SECONDS - START))s)"
if [ "$fail" -eq 0 ]; then echo "GREEN — all gates passed. Evidence: $LOG" | tee -a "$LOG"
else echo "RED — see failures above. Evidence: $LOG" | tee -a "$LOG"; fi
exit "$fail"
