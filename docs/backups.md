# Backups (hosted demo)

The hosted demo takes one encrypted logical backup of the whole Postgres cluster per day.

- **What:** `pg_dumpall` (all databases and roles) → `gzip` → `age` encryption.
- **When:** 03:15 UTC daily (`/etc/cron.d/ledgercore-backup`), log in `/var/log/ledgercore-backup.log`.
- **Where:** `/var/backups/ledgercore` on the server (7 days) and a private Backblaze B2
  bucket in EU Central (30 days, enforced by the bucket lifecycle rule: hide after 30 days,
  delete 1 day later).
- **Alerts:** every run pings a healthchecks.io check (period 1 day, grace 1 hour); a failed
  run pings `/fail`, a missing run times out. Either one emails the owner.
- **Keys:** the server only holds the age *public* key, and its B2 key is bucket-scoped and
  write-only. Someone with root on the server can neither read nor delete the off-site copies.
  The age private key lives off the server, with the owner.

Files in [`infra/backup/`](../infra/backup/) are installed as-is:

| Repository | Server |
|---|---|
| `ledgercore-backup` | `/usr/local/sbin/ledgercore-backup` (700) |
| `ledgercore-backup-setkey` | `/usr/local/sbin/ledgercore-backup-setkey` (700) |
| `ledgercore-backup.cron` | `/etc/cron.d/ledgercore-backup` (644) |

## Install

```sh
apt-get install -y age rclone
install -m 700 infra/backup/ledgercore-backup infra/backup/ledgercore-backup-setkey /usr/local/sbin/
install -m 644 infra/backup/ledgercore-backup.cron /etc/cron.d/ledgercore-backup
printf 'B2_BUCKET=<bucket>\nAGE_RECIPIENT=<age1...>\n' > /etc/ledgercore-backup.env && chmod 600 /etc/ledgercore-backup.env
ledgercore-backup-setkey   # prompts for the B2 keyID and applicationKey
ledgercore-backup          # first run; prints "ok <file> <bytes>"
```

## Restore

Decrypt where the private key is, and stream the SQL into a Postgres 17 instance:

```sh
age -d -i ledgercore-backup.agekey ledgercore-<timestamp>.sql.gz.age | gzip -d | psql -U postgres
```

`role "postgres" already exists` is expected when restoring into a fresh cluster.
Off-site files are downloaded from the B2 web console (the server key cannot read them).

Restore drill 2026-10-18: the first backup restored into a throwaway `postgres:17-alpine`
container matched the live database row for row on all 26 tables.
