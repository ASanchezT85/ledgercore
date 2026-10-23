# Updating the hosted demo

From your machine:

```sh
ssh root@<server> <checkout>/scripts/update-demo.sh
```

[`scripts/update-demo.sh`](../scripts/update-demo.sh) runs on the server, in the checkout
that holds `infra/compose/.env`, and stops at the first failure:

1. `git pull --ff-only origin main` (prints old → new SHA).
2. `docker compose -f docker-compose.yml -f docker-compose.sandbox.yml up -d --build --remove-orphans`,
   then `restart gateway`. The console is not here: it deploys from its own repository
   (`ledgercore-console`, on Vercel), and the domain redirects browsers to `LEDGERCORE_CONSOLE_URL`.
3. `/readyz` of ledger-core, identity, reconciliation and webhooks, called from the gateway
   container (the Go images are distroless); up to 60 s each.
4. Smoke test through `https://$LEDGERCORE_DOMAIN`: sandbox signup → token → ledger → two
   accounts → one balanced USD transaction → trial balance `balanced: true`. The tenant is
   swept after 14 days and uses one of the day's sandbox signups.

## Observability

The demo can show live traces and HTTP metrics in Grafana (`grafana/otel-lgtm`, profile `obs`).
Off by default; the memory cap is 1 GB and nothing is exposed publicly.

- **Enable**: in `infra/compose/.env` set `LEDGERCORE_OBS=1` and
  `LEDGERCORE_OTEL_ENDPOINT=http://otel-lgtm:4318`, then run the update script. It adds
  `--profile obs` and the Go services start exporting OTLP/HTTP (health checks are not traced).
- **View**: Grafana listens on `127.0.0.1:3100` of the server only. Open a tunnel and browse
  to <http://localhost:3100>:

  ```sh
  ssh -i ~/.ssh/hetzner_ledgercore -L 3100:127.0.0.1:3100 root@46.225.130.182
  ```

- **Disable**: remove both variables (or set them empty) and run the update script again; the
  services go back to no-op telemetry. Stop the container with
  `docker compose ... --profile obs stop otel-lgtm` (or `rm -sf otel-lgtm`) if you want the memory back.

## When it fails

- **pull refuses** (local changes or a diverged branch on the server): look with
  `git status` / `git log origin/main..` before touching anything; the stack keeps running
  the old build.
- **readyz times out**: `docker compose ... ps` is printed; check `docker compose ... logs <service>`
  (usually a migration). Roll back with `git checkout <old SHA>` and run step 2 by hand.
- **smoke fails**: the response body is printed. A 429 on the signup means the daily
  signup quota or the rate limit was hit; the deploy itself already succeeded.
