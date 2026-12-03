#!/usr/bin/env bash
# sandbox-firewall.sh — apply host-level isolation and egress rules for a
# sandbox bridge network.
#
# Two policies, both keyed on the bridge's subnet:
#
# 1. Egress: block sandbox traffic to cloud metadata (169.254/16), Tailscale
#    CGNAT (100.64/10), and RFC1918 (10/8, 172.16/12, 192.168/16). A
#    prompt-injected agent could otherwise pivot to internal infra (DB,
#    monitoring, metadata API) that happens to be reachable from the worker.
#
# 2. Intra-bridge isolation: default-deny between containers on the bridge.
#    Every sandbox, every session's preview infrastructure, sandbox-dns and
#    the worker share one bridge, so without this any sandbox could open
#    connections to another session's sandbox or preview database. Allowed:
#      - any container -> sandbox-dns on UDP/TCP 53, and its replies;
#      - the per-session pairs and trusted control-plane sources that
#        sandbox-netpolicy.sh keeps in the network's ALLOW chain (worker ->
#        sandboxes, sandbox -> its own session's preview infrastructure),
#        and replies on connections those sources opened.
#    Everything else on the bridge is dropped.
#
#    There is deliberately no blanket "accept ESTABLISHED" rule. Every packet,
#    including replies, must match a current allow entry, so a connection
#    stops working as soon as its entry is removed (an address recycled to
#    another session, a sandbox destroyed), and a cross-session connection
#    that was open before this policy took effect is cut off rather than
#    picked up mid-stream by conntrack as ESTABLISHED.
#
# Why rules here instead of Docker's enable_icc=false: Docker cannot change
# options on an existing network, so ICC would need every bridge recreated
# (every running sandbox detached) to roll out. These rules ACCEPT allowed
# flows before Docker's own FORWARD rules run, so they behave the same with
# ICC on or off. The earlier ICC=false design broke DNS because its carve-out
# used RETURN, which fell through to Docker's ICC DROP.
#
# Intra-bridge frames only reach iptables when br_netfilter is loaded and
# net.bridge.bridge-nf-call-iptables=1. Docker no longer guarantees that for
# ICC-enabled bridges, so this script loads, sets and persists it, and exits
# non-zero if it can't. It also drops IPv6 between ports of the bridge: the
# sandbox networks are IPv4-only, and link-local IPv6 would otherwise bypass
# the IPv4 rules.
#
# Ordering matters on a live worker. The ALLOW chain is populated (via
# sandbox-netpolicy.sh sync) before the isolation chain is swapped in, and
# the isolation chain plus the DOCKER-USER rewrite are committed in one
# iptables-restore transaction, so running sandboxes never see a window where
# DNS or their preview database is dropped.
#
# Verification on a worker (read-only, see the VIR-260 PR for the full plan):
#
#   iptables -S DOCKER-USER | grep 143-sandbox-egress
#   cat /proc/sys/net/bridge/bridge-nf-call-iptables     # must be 1
#   docker exec <sandbox> sh -c 'nc -zvw2 <bridge>.2 53'  # allowed
#   docker exec <sandbox> sh -c 'nc -zvw2 <other-sandbox-ip> <port>'  # times out
#
# Idempotent: rebuilds its own chains and replaces any prior DOCKER-USER
# rules tagged with this network's comment. Safe to call on every deploy.
#
# Requires: docker, iptables, iptables-restore, ip6tables, modprobe, sysctl,
# sandbox-netpolicy.sh next to this script, netfilter-persistent (optional,
# for reboot survival).
#
# Usage: sudo deploy/scripts/sandbox-firewall.sh [network-name]
#        Default network: 143-sandbox.
#        SANDBOX_DNS_IP overrides the resolver address (default: .2 of a /24).

set -euo pipefail

NETWORK="${1:-143-sandbox}"
NETWORK_TAG="${NETWORK//[^A-Za-z0-9_.-]/-}"
COMMENT_TAG="143-sandbox-egress-${NETWORK_TAG}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NETPOLICY_SCRIPT="${NETPOLICY_SCRIPT:-$SCRIPT_DIR/sandbox-netpolicy.sh}"
BR_NETFILTER_SYSCTL_DIR="${BR_NETFILTER_SYSCTL_DIR:-/proc/sys/net/bridge}"
MODULES_LOAD_FILE="${MODULES_LOAD_FILE:-/etc/modules-load.d/143-br-netfilter.conf}"
SYSCTL_FILE="${SYSCTL_FILE:-/etc/sysctl.d/90-143-bridge-netfilter.conf}"
BLOCKED_DESTS=(
  "169.254.0.0/16"   # cloud metadata (all major providers)
  "100.64.0.0/10"    # Tailscale/CGNAT
  "10.0.0.0/8"       # RFC1918
  "172.16.0.0/12"    # RFC1918 (includes Docker default pools)
  "192.168.0.0/16"   # RFC1918
)

# Chain names are capped at 28 characters, so derive them from a checksum of
# the network name. sandbox-netpolicy.sh uses the same derivation;
# TestSandboxIsolationChainNamesAgree keeps the two in sync.
sandbox_chain_base() {
  printf '143SBX-%s' "$(printf '%s' "$1" | cksum | awk '{print $1}')"
}
ISOLATION_CHAIN="$(sandbox_chain_base "$NETWORK")"
ALLOW_CHAIN="${ISOLATION_CHAIN}-A"

for bin in docker iptables iptables-restore ip6tables modprobe sysctl; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "ERROR: $bin not installed" >&2
    exit 1
  fi
done

if [ ! -x "$NETPOLICY_SCRIPT" ]; then
  echo "ERROR: $NETPOLICY_SCRIPT is missing or not executable; it must populate the bridge allow-list before isolation is enabled." >&2
  exit 1
fi

# Read the actual subnet Docker assigned to the sandbox network. If the
# network doesn't exist yet, bail — the caller (deploy/provision) must
# create it first.
SUBNET=$(docker network inspect "$NETWORK" \
  -f '{{range .IPAM.Config}}{{.Subnet}}{{end}}' 2>/dev/null || true)

if [ -z "$SUBNET" ]; then
  echo "ERROR: docker network '$NETWORK' not found or has no subnet. Create it first." >&2
  exit 1
fi

# sandbox-dns sits at the first host address after the gateway on every
# sandbox bridge (docker-compose.worker.yml pins it there).
if [ -n "${SANDBOX_DNS_IP:-}" ]; then
  DNS_IP="$SANDBOX_DNS_IP"
elif [[ "$SUBNET" =~ ^([0-9]+\.[0-9]+\.[0-9]+)\.0/24$ ]]; then
  DNS_IP="${BASH_REMATCH[1]}.2"
else
  echo "ERROR: cannot derive the sandbox-dns address for $NETWORK ($SUBNET); set SANDBOX_DNS_IP." >&2
  exit 1
fi

NETWORK_ID=$(docker network inspect "$NETWORK" -f '{{.Id}}')
BRIDGE_IF=$(docker network inspect "$NETWORK" \
  -f '{{index .Options "com.docker.network.bridge.name"}}' 2>/dev/null || true)
if [ -z "$BRIDGE_IF" ] || [ "$BRIDGE_IF" = "<no value>" ]; then
  BRIDGE_IF="br-${NETWORK_ID:0:12}"
fi

# Print the rules in CHAIN (from `iptables -S` style output on stdin) whose
# --comment is exactly TAG. Exact matching matters: one network's tag can be
# a prefix of another's (143-sandbox vs 143-sandbox-static-egress), and a
# substring match would delete the other bridge's rules.
rules_with_tag() {
  awk -v tag="$1" '{
    for (i = 1; i < NF; i++) {
      if ($i == "--comment" && ($(i + 1) == tag || $(i + 1) == "\"" tag "\"")) { print; next }
    }
  }'
}

# DOCKER-USER is appended to FORWARD by Docker on install; create it if
# the host is pre-Docker-17.06 or had it flushed.
iptables -N DOCKER-USER 2>/dev/null || true

# The ALLOW chain belongs to sandbox-netpolicy.sh. Create it if missing but
# never flush it here: it holds the live per-session pairs.
iptables -N "$ALLOW_CHAIN" 2>/dev/null || true

# Populate the allow-list for the containers already on the bridge before the
# isolation chain can drop anything.
"$NETPOLICY_SCRIPT" sync "$NETWORK"

# Drop IPv6 between ports of this bridge first, so an ip6tables failure
# aborts before any IPv4 rule changes. Replace any previous copy of the rule
# so reruns stay idempotent.
# The comment tag never contains spaces, so splitting the -S output on
# whitespace reproduces the rule's arguments exactly.
OLD_IP6_RULES="$(ip6tables -S FORWARD | rules_with_tag "$COMMENT_TAG")"
while IFS= read -r rule; do
  [ -n "$rule" ] || continue
  read -r -a rule_args <<< "${rule/#-A /-D }"
  ip6tables "${rule_args[@]}"
done <<< "$OLD_IP6_RULES"
ip6tables -I FORWARD 1 -i "$BRIDGE_IF" -o "$BRIDGE_IF" \
  -m comment --comment "$COMMENT_TAG" -j DROP

# Snapshot this network's existing DOCKER-USER rules before starting the
# transaction (iptables-restore may hold the xtables lock while it reads).
OLD_DOCKER_USER_RULES="$(iptables -S DOCKER-USER | rules_with_tag "$COMMENT_TAG")"

# One transaction: rebuild the isolation chain, remove this network's old
# DOCKER-USER rules (including the pre-VIR-260 blanket same-subnet RETURN),
# and insert the new ones at the top so Docker's own rules can't shadow them.
#
# The same-subnet jump comes first so intra-bridge traffic is decided by the
# isolation chain (ACCEPT or DROP) and never reaches the RFC1918 drops below,
# which would otherwise drop it because the bridge subnet is itself private.
{
  echo "*filter"
  echo ":$ISOLATION_CHAIN - [0:0]"
  echo "-A $ISOLATION_CHAIN -d $DNS_IP/32 -p udp -m udp --dport 53 -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-A $ISOLATION_CHAIN -d $DNS_IP/32 -p tcp -m tcp --dport 53 -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-A $ISOLATION_CHAIN -s $DNS_IP/32 -p udp -m udp --sport 53 -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-A $ISOLATION_CHAIN -s $DNS_IP/32 -p tcp -m tcp --sport 53 -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-A $ISOLATION_CHAIN -m comment --comment $COMMENT_TAG -j $ALLOW_CHAIN"
  echo "-A $ISOLATION_CHAIN -m comment --comment $COMMENT_TAG -j DROP"
  if [ -n "$OLD_DOCKER_USER_RULES" ]; then
    printf '%s\n' "$OLD_DOCKER_USER_RULES" | sed 's/^-A /-D /'
  fi
  echo "-I DOCKER-USER 1 -s $SUBNET -d $SUBNET -m comment --comment $COMMENT_TAG -j $ISOLATION_CHAIN"
  position=2
  for dest in "${BLOCKED_DESTS[@]}"; do
    echo "-I DOCKER-USER $position -s $SUBNET -d $dest -m comment --comment $COMMENT_TAG -j DROP"
    position=$((position + 1))
  done
  echo "COMMIT"
} | iptables-restore --noflush

# Make bridged traffic traverse iptables/ip6tables. Done after the rules are
# in place so enabling it can't expose a window with no isolation chain.
modprobe br_netfilter
sysctl -q -w net.bridge.bridge-nf-call-iptables=1
sysctl -q -w net.bridge.bridge-nf-call-ip6tables=1
for key in bridge-nf-call-iptables bridge-nf-call-ip6tables; do
  if [ "$(cat "$BR_NETFILTER_SYSCTL_DIR/$key" 2>/dev/null || true)" != "1" ]; then
    echo "ERROR: net.bridge.$key is not 1; intra-bridge isolation would not be enforced." >&2
    exit 1
  fi
done
mkdir -p "$(dirname "$MODULES_LOAD_FILE")" "$(dirname "$SYSCTL_FILE")"
printf 'br_netfilter\n' > "$MODULES_LOAD_FILE"
cat > "$SYSCTL_FILE" <<'SYSCTL'
# Managed by 143 sandbox-firewall.sh: sandbox bridge isolation rules only
# apply to bridged traffic when these are enabled.
net.bridge.bridge-nf-call-iptables = 1
net.bridge.bridge-nf-call-ip6tables = 1
SYSCTL

# Persist across reboots if iptables-persistent is installed.
if command -v netfilter-persistent >/dev/null 2>&1; then
  netfilter-persistent save >/dev/null
fi

echo "Applied sandbox isolation and egress rules ($NETWORK, $SUBNET, dns $DNS_IP):"
iptables -S DOCKER-USER | rules_with_tag "$COMMENT_TAG" || true
iptables -S "$ISOLATION_CHAIN" || true
