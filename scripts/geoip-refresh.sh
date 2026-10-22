#!/usr/bin/env bash
# Downloads the IPinfo Lite MMDB that identity reads (LEDGERCORE_GEOIP_DB). Run it
# from cron once a week; identity opens the file at start, so restart it after.
# The file is NOT committed (IPinfo licence: attribution, no redistribution of
# the data) and must live outside the web root.
#   IPINFO_TOKEN=... scripts/geoip-refresh.sh /var/lib/ledgercore/ipinfo_lite.mmdb
set -euo pipefail
dest="${1:?usage: geoip-refresh.sh <destination .mmdb>}"
: "${IPINFO_TOKEN:?set IPINFO_TOKEN (the ipinfo integration secret, 7.9)}"
tmp="$(mktemp "${dest}.XXXXXX")"
trap 'rm -f "$tmp"' EXIT
curl -fsSL "https://ipinfo.io/data/ipinfo_lite.mmdb?token=${IPINFO_TOKEN}" -o "$tmp"
[ "$(stat -c %s "$tmp")" -gt 1000000 ] || { echo "download too small, keeping the old file" >&2; exit 1; }
chmod 640 "$tmp"
mv "$tmp" "$dest"
trap - EXIT
echo "updated $dest"
