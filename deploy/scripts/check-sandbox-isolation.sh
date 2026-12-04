#!/usr/bin/env bash
# check-sandbox-isolation.sh — read-only check that sandbox bridge isolation
# is set up and live on this host. Needs no root.
#
# Passes only when:
#   - bridged traffic goes through iptables/ip6tables right now (the
#     br_netfilter sysctls are readable without root);
#   - the 143-sandbox-isolation-boot unit is enabled (Docker requires it, so
#     isolation is enforced before Docker starts after a reboot);
#   - the 143-sandbox-netpolicy watcher is active and, within the last
#     MAX_SYNC_AGE_MINUTES, verified the live rules for every bridge (it runs
#     `sandbox-firewall.sh --verify` each cycle, repairs drift, and only then
#     writes its heartbeat), and the bridge interface it verified is each
#     network's current bridge;
#   - every bridge has had a verified sandbox-firewall.sh run, so boot mode
#     can rebuild it.
#   - right now, the root-owned `sandbox-firewall.sh --verify` passes for
#     every bridge. Reading iptables needs root, so this step runs through
#     sudo unless the script already runs as root (it may prompt).
#
# `make single-node-up` runs this before starting the stack, so an upgraded
# MODE=all process can't consume jobs on a host whose bridges still have the
# old open policy. Fix failures by running `make single-node-prepare`.
#
# Usage: deploy/scripts/check-sandbox-isolation.sh [network...]
#        SANDBOX_FIREWALL overrides the verifier (default: the root-owned copy
#        reconcile-worker-host.sh installs under /usr/local/libexec/143).
#        Default networks: 143-sandbox 143-sandbox-static-egress.

set -euo pipefail

FIREWALL_STATE_DIR="${FIREWALL_STATE_DIR:-/etc/143/sandbox-firewall}"
LAST_SYNC_FILE="${NETPOLICY_STATE_DIR:-/run/143}/sandbox-netpolicy.last-sync"
BR_NETFILTER_SYSCTL_DIR="${BR_NETFILTER_SYSCTL_DIR:-/proc/sys/net/bridge}"
SANDBOX_FIREWALL="${SANDBOX_FIREWALL:-/usr/local/libexec/143/sandbox-firewall.sh}"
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

for key in bridge-nf-call-iptables bridge-nf-call-ip6tables; do
  if [ "$(cat "$BR_NETFILTER_SYSCTL_DIR/$key" 2>/dev/null || true)" != "1" ]; then
    fail "net.bridge.$key is not 1, so bridged traffic bypasses the isolation rules"
  fi
done

if ! systemctl is-enabled --quiet 143-sandbox-isolation-boot.service 2>/dev/null; then
  fail "143-sandbox-isolation-boot.service is not enabled"
fi
if ! systemctl is-active --quiet 143-sandbox-netpolicy.service 2>/dev/null; then
  fail "143-sandbox-netpolicy.service is not active"
fi
if [ ! -r "$LAST_SYNC_FILE" ] || [ -z "$(find "$LAST_SYNC_FILE" -mmin "-$MAX_SYNC_AGE_MINUTES" 2>/dev/null)" ]; then
  fail "the watcher has not verified the live isolation rules in the last $MAX_SYNC_AGE_MINUTES minutes ($LAST_SYNC_FILE)"
else
  for network in "${networks[@]}"; do
    verified="$(awk -v n="$network" '$1 == n { print $2; exit }' "$LAST_SYNC_FILE")"
    network_id="$(docker network inspect "$network" -f '{{.Id}}' 2>/dev/null || true)"
    current="$(docker network inspect "$network" -f '{{index .Options "com.docker.network.bridge.name"}}' 2>/dev/null || true)"
    if [ -z "$current" ] || [ "$current" = "<no value>" ]; then
      current="${network_id:+br-${network_id:0:12}}"
    fi
    if [ -z "$current" ]; then
      fail "docker network $network not found"
    elif [ "$verified" != "$current" ]; then
      fail "the last verification for $network covered bridge '${verified:-none}', but its current bridge is $current"
    fi
  done
fi

# A current, privileged check of the live rules: the heartbeat above can be up
# to MAX_SYNC_AGE_MINUTES old.
privileged=()
if [ "$(id -u)" -ne 0 ]; then
  privileged=(sudo)
fi
for network in "${networks[@]}"; do
  if ! "${privileged[@]}" "$SANDBOX_FIREWALL" --verify "$network" >/dev/null; then
    fail "live isolation rules for $network did not verify ($SANDBOX_FIREWALL --verify)"
  fi
done

if [ "$failed" -ne 0 ]; then
  echo "Sandbox bridge isolation is not active. Run: make single-node-prepare" >&2
  exit 1
fi
echo "Sandbox bridge isolation is active (${networks[*]})."
