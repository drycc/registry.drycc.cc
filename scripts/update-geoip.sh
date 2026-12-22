#!/usr/bin/env bash
# Refresh the MaxMind GeoLite2 databases used by the geoip and asn rule
# matchers. Credentials come from the environment only; nothing is written to
# the repository.
set -euo pipefail

: "${MAXMIND_ACCOUNT_ID:?set MAXMIND_ACCOUNT_ID}"
: "${MAXMIND_LICENSE_KEY:?set MAXMIND_LICENSE_KEY}"
dest="${GEOIP_DEST:-/var/lib/GeoIP}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

cat >"$work/GeoIP.conf" <<CONF
AccountID $MAXMIND_ACCOUNT_ID
LicenseKey $MAXMIND_LICENSE_KEY
EditionIDs GeoLite2-Country GeoLite2-ASN
DatabaseDirectory $work
CONF

geoipupdate -f "$work/GeoIP.conf"

install -d -m 0755 "$dest"
install -m 0644 "$work/GeoLite2-Country.mmdb" "$dest/GeoLite2-Country.mmdb"
install -m 0644 "$work/GeoLite2-ASN.mmdb" "$dest/GeoLite2-ASN.mmdb"
echo "updated GeoLite2 databases in $dest"
