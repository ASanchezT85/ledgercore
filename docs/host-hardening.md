# Host hardening (hosted demo)

Ubuntu 24.04 on Hetzner Cloud, behind the Hetzner firewall (inbound TCP 22/80/443 + ICMP only).
Files in [`infra/host/`](../infra/host/) are installed as-is:

| Repository | Server | Does |
|---|---|---|
| `sshd-00-hardening.conf` | `/etc/ssh/sshd_config.d/00-hardening.conf` | SSH keys only, no passwords |
| `fail2ban-sshd.local` | `/etc/fail2ban/jail.d/sshd.local` | 5 failures in 10 min → 1 h ban, doubling for repeat offenders |
| `apt-52ledgercore-reboot` | `/etc/apt/apt.conf.d/52ledgercore-reboot` | reboot at 04:30 UTC when a security update needs it |
| `ledgercore-diskcheck` | `/usr/local/sbin/ledgercore-diskcheck` (700) | hourly healthchecks.io ping, `/fail` above 85 % disk |
| `ledgercore-diskcheck.cron` | `/etc/cron.d/ledgercore-diskcheck` (644) | runs the disk check at minute 7 |
| `ledgercore-golden` | `/usr/local/sbin/ledgercore-golden` (700) | `examples/golden-scenarios.sh` against the public URL in a throwaway sandbox tenant; one line per run in `/var/log/ledgercore-golden.log`, full output on failure |
| `ledgercore-golden.cron` | `/etc/cron.d/ledgercore-golden` (644) | runs it daily at 05:40 UTC (after the backup and the reboot window) |
| `ledgercore-anchor` | `/usr/local/sbin/ledgercore-anchor` (700) | daily journal anchor of the tenants in `/etc/ledgercore-anchor.env`, kept in `/var/backups/ledgercore/anchors/` and copied to B2 `anchors/` ([ledger-hash-chain.md](ledger-hash-chain.md)) |
| `ledgercore-anchor.cron` | `/etc/cron.d/ledgercore-anchor` (644) | runs it daily at 03:45 UTC, after the backup |

`unattended-upgrades` ships enabled on Ubuntu. The automatic reboot is safe because every
long-running service in `docker-compose.sandbox.yml` has `restart: unless-stopped`; the
2026-10-18 reboot brought all eight containers back in under a minute.

`/etc/ledgercore-alerts.env` (600) holds `HC_DISK=<https://hc-ping.com/...>`. The backup
alert is described in [backups.md](backups.md).

## Install

```sh
apt-get install -y fail2ban
install -m 644 infra/host/sshd-00-hardening.conf /etc/ssh/sshd_config.d/00-hardening.conf
sshd -t && systemctl reload ssh      # keep the current session open; test a new login first
install -m 644 infra/host/fail2ban-sshd.local /etc/fail2ban/jail.d/sshd.local && systemctl restart fail2ban
install -m 644 infra/host/apt-52ledgercore-reboot /etc/apt/apt.conf.d/52ledgercore-reboot
install -m 700 infra/host/ledgercore-diskcheck /usr/local/sbin/
install -m 644 infra/host/ledgercore-diskcheck.cron /etc/cron.d/ledgercore-diskcheck
install -m 700 infra/host/ledgercore-golden /usr/local/sbin/
install -m 644 infra/host/ledgercore-golden.cron /etc/cron.d/ledgercore-golden
ledgercore-golden   # first run by hand; prints "<time> ok <sha> passed: N failed: 0 ..."
printf 'ANCHOR_TENANTS=<uuid>[,<uuid>...]\n' > /etc/ledgercore-anchor.env && chmod 600 /etc/ledgercore-anchor.env
install -m 700 infra/host/ledgercore-anchor /usr/local/sbin/
install -m 644 infra/host/ledgercore-anchor.cron /etc/cron.d/ledgercore-anchor
ledgercore-anchor   # first run by hand; prints "<time> ok anchor-<date>.jsonl N ledgers"
```
