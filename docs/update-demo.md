# Updating the hosted demo

From your machine:

```sh
ssh root@<server> <checkout>/scripts/update-demo.sh
```

[`scripts/update-demo.sh`](../scripts/update-demo.sh) runs on the server, in the checkout
that holds `infra/compose/.env`, and stops at the first failure:

1. `git pull --ff-only origin main` (prints old → new SHA).
2. `docker compose -f docker-compose.yml -f docker-compose.sandbox.yml --profile web up -d --build`,
   then `restart gateway`.
3. `/readyz` of ledger-core, identity, reconciliation and webhooks, called from the console
   container (the Go images are distroless); up to 60 s each.
4. Smoke test through `https://$LEDGERCORE_DOMAIN`: sandbox signup → token → ledger → two
   accounts → one balanced USD transaction → trial balance `balanced: true`. The tenant is
   swept after 14 days and uses one of the day's sandbox signups.

## When it fails

- **pull refuses** (local changes or a diverged branch on the server): look with
  `git status` / `git log origin/main..` before touching anything; the stack keeps running
  the old build.
- **readyz times out**: `docker compose ... ps` is printed; check `docker compose ... logs <service>`
  (usually a migration). Roll back with `git checkout <old SHA>` and run step 2 by hand.
- **smoke fails**: the response body is printed. A 429 on the signup means the daily
  signup quota or the rate limit was hit; the deploy itself already succeeded.
