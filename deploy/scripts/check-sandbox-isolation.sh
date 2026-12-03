#!/usr/bin/env bash
# check-sandbox-isolation.sh — read-only check that sandbox bridge isolation
# is set up and live on this host. Needs no root.
#
# Passes only when, for every sandbox bridge:
#   - sandbox-firewall.sh has completed a verified run (it writes its boot
#     state only after confirming FORWARD reaches the isolation chain);
# and on the host:
#   - the 143-sandbox-isolation-boot unit is enabled (Docker requires it, so
#     isolation is enforced before Docker starts after a reboot);
#   - the 143-sandbox-netpolicy service is active (its start re-applies the
#     firewall for both bridges, so active means that run succeeded);
#   - the allow-list watcher has synced recently.
#
# `make single-node-up` runs this before starting the stack, so an upgraded
# MODE=all process can't consume jobs on a host whose bridges still have the
# old open policy. Fix failures by running `make single-node-prepare`.
#
# Usage: deploy/scripts/check-sandbox-isolation.sh [network...]
#        Default networks: 143-sandbox 143-sandbox-static-egress.

set -euo pipefail

FIREWALL_STATE_DIR="${FIREWALL_STATE_DIR:-/etc/143/sandbox-firewall}"
LAST_SYNC_FILE="${NETPOLICY_STATE_DIR:-/run/143}/sandbox-netpolicy.last-sync"
MAX_SYNC_AGE_MINUTES="${NETPOLICY_MAX_SYNC_AGE_MINUTES:-2}"

networks=("$@")
if [ "${#networks[@]}" -eq 0 ]; then
  networks=(143-sandbox 143-sandbox-static-egress)
fi

failed=0
fail() {
  echo "sandbox isolation check: $*" >&2
  failed=1
}

for network in "${networks[@]}"; do
  tag="${network//[^A-Za-z0-9_.-]/-}"
  if [ ! -r "$FIREWALL_STATE_DIR/$tag.env" ]; then
    fail "no verified sandbox-firewall.sh run for $network ($FIREWALL_STATE_DIR/$tag.env missing)"
  fi
done

if ! systemctl is-enabled --quiet 143-sandbox-isolation-boot.service 2>/dev/null; then
  fail "143-sandbox-isolation-boot.service is not enabled"
fi
if ! systemctl is-active --quiet 143-sandbox-netpolicy.service 2>/dev/null; then
  fail "143-sandbox-netpolicy.service is not active"
fi
if [ ! -r "$LAST_SYNC_FILE" ] || [ -z "$(find "$LAST_SYNC_FILE" -mmin "-$MAX_SYNC_AGE_MINUTES" 2>/dev/null)" ]; then
  fail "the allow-list watcher has not synced in the last $MAX_SYNC_AGE_MINUTES minutes ($LAST_SYNC_FILE)"
fi

if [ "$failed" -ne 0 ]; then
  echo "Sandbox bridge isolation is not active. Run: make single-node-prepare" >&2
  exit 1
fi
echo "Sandbox bridge isolation is active (${networks[*]})."
