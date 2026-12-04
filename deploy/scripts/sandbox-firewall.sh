#!/usr/bin/env bash
# sandbox-firewall.sh — apply host-level isolation and egress rules for a
# sandbox bridge network.
#
# Two policies per sandbox bridge:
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
# 3. Internet egress (VIR-259), by the host-wide mode in
#    /etc/143/sandbox-egress/mode (off, log or enforce; missing means log):
#      - nat PREROUTING redirects the bridge's TCP 443 and 80 to
#        sandbox-egress-proxy on the bridge gateway, which allows only
#        allowlisted hostnames (TLS SNI / HTTP Host). Private destinations are
#        not redirected, so the drops in 1 still decide them. In log mode the
#        redirect is installed only while the proxy is listening, so a deploy
#        that applies these rules before the proxy starts can't break egress;
#        in enforce mode it is always installed, so a stopped proxy fails
#        closed.
#      - Other traffic leaving the bridge (except sandbox-dns's upstream DNS)
#        is logged (rate-limited, prefix "143-sandbox-egress: ") and, in
#        enforce mode, dropped.
#      - The bridge may reach only the proxy ports on the host (INPUT), plus
#        ICMP; anything else is logged and, in enforce mode, dropped.
#    Off mode installs empty chains: egress is as before this policy.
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
# Requires: docker, iptables, iptables-restore, ip6tables, ip6tables-restore,
# modprobe, sysctl, ss (to see whether the egress proxy is listening),
# flock (to serialize concurrent applies),
# sandbox-netpolicy.sh next to this script, netfilter-persistent (optional,
# for reboot survival).
#
# Usage: sudo deploy/scripts/sandbox-firewall.sh [--boot] [network-name]
#        Default network: 143-sandbox.
#        SANDBOX_DNS_IP overrides the resolver address (default: .2 of a /24).
#
# --boot: re-apply the static rules (egress drops, isolation chain, IPv6 drop,
# br_netfilter) without Docker, from the subnet, resolver and bridge name that
# the last successful normal run saved, and empty the ALLOW chain. The
# 143-sandbox-isolation-boot unit runs this before docker.service starts (and
# Docker requires it), so after a reboot default-deny is enforced before the
# worker or any sandbox can start, whether or not netfilter-persistent
# restored anything. The allow-list stays empty until sandbox-netpolicy.sh
# rebuilds it from live containers.
#
# --verify: read-only. Exit 0 only if the live rules for the network's current
# bridge are exactly what this script installs and nothing but DROPs and other
# sandbox bridges' rules runs ahead of them: FORWARD reaches DOCKER-USER, this network's
# DOCKER-USER rules and isolation chain match, the IPv6 drop is in place, and
# bridged traffic goes through iptables/ip6tables. sandbox-netpolicy.sh runs
# it every cycle, repairs drift by re-running this script, and only then
# records the heartbeat that check-sandbox-isolation.sh trusts.

set -euo pipefail

BOOT=0
VERIFY=0
case "${1:-}" in
  --boot) BOOT=1; shift ;;
  --verify) VERIFY=1; shift ;;
esac
NETWORK="${1:-143-sandbox}"
NETWORK_TAG="${NETWORK//[^A-Za-z0-9_.-]/-}"
COMMENT_TAG="143-sandbox-egress-${NETWORK_TAG}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NETPOLICY_SCRIPT="${NETPOLICY_SCRIPT:-$SCRIPT_DIR/sandbox-netpolicy.sh}"
BR_NETFILTER_SYSCTL_DIR="${BR_NETFILTER_SYSCTL_DIR:-/proc/sys/net/bridge}"
MODULES_LOAD_FILE="${MODULES_LOAD_FILE:-/etc/modules-load.d/143-br-netfilter.conf}"
SYSCTL_FILE="${SYSCTL_FILE:-/etc/sysctl.d/90-143-bridge-netfilter.conf}"
FIREWALL_STATE_DIR="${FIREWALL_STATE_DIR:-/etc/143/sandbox-firewall}"
STATE_FILE="$FIREWALL_STATE_DIR/${NETWORK_TAG}.env"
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
# sandbox-netpolicy.sh keeps sandbox-dns's upstream-DNS exception here,
# bound to its current address and MAC.
RESOLVER_CHAIN="${ISOLATION_CHAIN}-R"
# Internet egress policy (VIR-259): EGRESS_CHAIN (filter, from DOCKER-USER)
# decides traffic leaving the bridge, INPUT_CHAIN what the bridge may reach on
# the host, REDIRECT_CHAIN (nat PREROUTING) sends TCP 443/80 to the egress
# proxy. Their contents depend on the host-wide mode in EGRESS_MODE_FILE.
EGRESS_CHAIN="${ISOLATION_CHAIN}-E"
INPUT_CHAIN="${ISOLATION_CHAIN}-I"
REDIRECT_CHAIN="${ISOLATION_CHAIN}-N"
EGRESS_MODE_FILE="${EGRESS_MODE_FILE:-/etc/143/sandbox-egress/mode}"
# Keep in sync with cmd/sandbox-egress-proxy (TestSandboxEgressProxyPortsAgree).
EGRESS_PROXY_TLS_PORT=3130
EGRESS_PROXY_HTTP_PORT=3129
EGRESS_LOG_PREFIX="143-sandbox-egress: "

if [ "$VERIFY" -eq 1 ]; then
  REQUIRED_BINS=(iptables ip6tables docker ss)
else
  REQUIRED_BINS=(iptables iptables-restore ip6tables ip6tables-restore modprobe sysctl ss)
fi
if [ "$BOOT" -eq 0 ]; then
  REQUIRED_BINS+=(docker)
fi
for bin in "${REQUIRED_BINS[@]}"; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "ERROR: $bin not installed" >&2
    exit 1
  fi
done

# egress_mode: the host-wide egress mode (off, log or enforce), read the same
# way by the proxy, the static-egress installer and sandbox-egress-gate.sh.
egress_mode() {
  local mode
  # A missing file means "log" (nothing blocked until an operator turns
  # enforcement on). A file that exists but can't be read, or holds an
  # unknown value, fails closed to "enforce": the proxy reads it the same way.
  # A symlink whose target doesn't resolve is an entry that can't be read,
  # not a missing file.
  [ -e "$EGRESS_MODE_FILE" ] || [ -L "$EGRESS_MODE_FILE" ] || { echo log; return 0; }
  if ! mode="$(awk '!/^[[:space:]]*(#|$)/ { sub(/^[[:space:]]+/, ""); sub(/[[:space:]]+$/, ""); print; exit }' "$EGRESS_MODE_FILE" 2>/dev/null)"; then
    echo enforce
    return 0
  fi
  case "$mode" in
    off|log|enforce) echo "$mode" ;;
    "") echo log ;;
    *) echo enforce ;;
  esac
}
EGRESS_MODE="$(egress_mode)"

# state_value KEY: read KEY=VALUE from the saved state without sourcing it.
state_value() {
  awk -F= -v key="$1" '$1 == key { sub(/^[^=]*=/, ""); print; exit }' "$STATE_FILE"
}

if [ "$BOOT" -eq 1 ]; then
  if [ ! -r "$STATE_FILE" ]; then
    echo "ERROR: $STATE_FILE is missing; run sandbox-firewall.sh $NETWORK with Docker up first." >&2
    exit 1
  fi
  SUBNET="$(state_value SUBNET)"
  DNS_IP="$(state_value DNS_IP)"
  BRIDGE_IF="$(state_value BRIDGE_IF)"
  if ! [[ "$SUBNET" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/[0-9]+$ ]] \
    || ! [[ "$DNS_IP" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] \
    || ! [[ "$BRIDGE_IF" =~ ^[A-Za-z0-9_.-]{1,15}$ ]]; then
    echo "ERROR: $STATE_FILE is malformed; run sandbox-firewall.sh $NETWORK with Docker up to rewrite it." >&2
    exit 1
  fi
else
  if [ "$VERIFY" -eq 0 ] && [ ! -x "$NETPOLICY_SCRIPT" ]; then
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

  # These rules live in the iptables filter table and rely on Docker's
  # iptables firewall backend. Docker's nftables backend keeps its own
  # tables, so refuse it rather than report isolation that isn't verified.
  FIREWALL_BACKEND=$(docker info -f '{{.FirewallBackend.Driver}}' 2>/dev/null || true)
  case "$FIREWALL_BACKEND" in
    ""|"<no value>"|iptables*) ;;
    *)
      echo "ERROR: Docker firewall backend '$FIREWALL_BACKEND' is not supported; sandbox bridge isolation requires Docker's iptables backend." >&2
      exit 1
      ;;
  esac

  # sandbox-netpolicy.sh binds allow entries to endpoint MACs, which only
  # protects against recycled addresses when Docker randomizes endpoint MACs
  # (Engine 28 and later).
  DOCKER_MAJOR=$(docker version -f '{{.Server.Version}}' 2>/dev/null | cut -d. -f1 || true)
  if [[ "$DOCKER_MAJOR" =~ ^[0-9]+$ ]] && [ "$DOCKER_MAJOR" -lt 28 ]; then
    echo "WARNING: Docker Engine $DOCKER_MAJOR derives endpoint MACs from IPs; upgrade to 28+ so a recycled sandbox address can't reuse a stale allow entry." >&2
  fi
fi

# The egress proxy listens on the bridge gateway, the first host address
# (Docker's default for a /24).
if [ -n "${SANDBOX_GATEWAY_IP:-}" ]; then
  GATEWAY_IP="$SANDBOX_GATEWAY_IP"
elif [[ "$SUBNET" =~ ^([0-9]+\.[0-9]+\.[0-9]+)\.0/24$ ]]; then
  GATEWAY_IP="${BASH_REMATCH[1]}.1"
else
  echo "ERROR: cannot derive the bridge gateway for $NETWORK ($SUBNET); set SANDBOX_GATEWAY_IP." >&2
  exit 1
fi
# REDIRECT sends connections to the bridge's own address, so a bridge with a
# different gateway would redirect web traffic to an address the proxy isn't
# on. Refuse before changing any rules (empty means Docker's default).
if [ "$BOOT" -eq 0 ]; then
  DOCKER_GATEWAY=$(docker network inspect "$NETWORK" \
    -f '{{range .IPAM.Config}}{{.Gateway}}{{end}}' 2>/dev/null || true)
  if [ -n "$DOCKER_GATEWAY" ] && [ "$DOCKER_GATEWAY" != "$GATEWAY_IP" ]; then
    echo "ERROR: docker network '$NETWORK' has gateway $DOCKER_GATEWAY, but sandbox-egress-proxy listens on $GATEWAY_IP. Recreate the network with gateway $GATEWAY_IP." >&2
    exit 1
  fi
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

# The rules this script owns, as `iptables -S` prints them (without the
# leading "-A CHAIN "). Apply mode installs exactly these; verify mode
# compares the live chains against them.
isolation_rules() {
  echo "-d $DNS_IP/32 -p udp -m udp --dport 53 -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-d $DNS_IP/32 -p tcp -m tcp --dport 53 -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-s $DNS_IP/32 -p udp -m udp --sport 53 -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-s $DNS_IP/32 -p tcp -m tcp --sport 53 -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-m comment --comment $COMMENT_TAG -j $ALLOW_CHAIN"
  echo "-m comment --comment $COMMENT_TAG -j DROP"
}
# In order: the same-bridge jump first, then the private-range drops, then
# the internet egress chain.
docker_user_rules() {
  local dest
  echo "-i $BRIDGE_IF -o $BRIDGE_IF -m comment --comment $COMMENT_TAG -j $ISOLATION_CHAIN"
  for dest in "${BLOCKED_DESTS[@]}"; do
    echo "-s $SUBNET -d $dest -m comment --comment $COMMENT_TAG -j DROP"
  done
  echo "-s $SUBNET ! -o $BRIDGE_IF -m comment --comment $COMMENT_TAG -j $EGRESS_CHAIN"
}

# Traffic from the bridge to the internet that the proxy doesn't carry. TCP
# 443/80 never gets here: nat PREROUTING redirects it to the proxy on the
# host. sandbox-dns forwards queries upstream from its own address, so it may
# send DNS. Everything else is logged (rate-limited) and, in enforce mode,
# dropped. Empty in off mode.
egress_rules() {
  [ "$EGRESS_MODE" = off ] && return 0
  echo "-m comment --comment $COMMENT_TAG -j $RESOLVER_CHAIN"
  echo "-m limit --limit 6/min --limit-burst 20 -m comment --comment $COMMENT_TAG -j LOG --log-prefix \"$EGRESS_LOG_PREFIX\""
  if [ "$EGRESS_MODE" = enforce ]; then
    echo "-m comment --comment $COMMENT_TAG -j DROP"
  fi
}

# What the bridge may reach on the host itself (INPUT). Redirected traffic
# arrives here addressed to the proxy ports on the gateway. Nothing else on
# the host is a sandbox dependency. Empty in off mode.
input_rules() {
  [ "$EGRESS_MODE" = off ] && return 0
  echo "-d $GATEWAY_IP/32 -p tcp -m tcp --dport $EGRESS_PROXY_TLS_PORT -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-d $GATEWAY_IP/32 -p tcp -m tcp --dport $EGRESS_PROXY_HTTP_PORT -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-p icmp -m comment --comment $COMMENT_TAG -j ACCEPT"
  # Replies to connections the host opened only: a connection a sandbox
  # opened to some other host port while in log mode must not survive the
  # switch to enforce.
  echo "-m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment $COMMENT_TAG -j ACCEPT"
  echo "-m limit --limit 6/min --limit-burst 20 -m comment --comment $COMMENT_TAG -j LOG --log-prefix \"$EGRESS_LOG_PREFIX\""
  if [ "$EGRESS_MODE" = enforce ]; then
    echo "-m comment --comment $COMMENT_TAG -j DROP"
  fi
}

# proxy_listening: the egress proxy accepts connections on this bridge's
# gateway for both redirect ports. The proxy binds the gateway address
# itself, never a wildcard: an unrelated service on 0.0.0.0:3130 must not
# count. Where ss can see a socket's process (as root), it must be the proxy.
# Keep in sync with sandbox-egress-gate.sh and install-static-egress-worker.sh.
proxy_listening() {
  local listening port
  listening="$(ss -Hltnp 2>/dev/null | awk '$6 == "" || $6 ~ /"sandbox-egress/ { print $4 }')" || return 1
  for port in "$EGRESS_PROXY_TLS_PORT" "$EGRESS_PROXY_HTTP_PORT"; do
    printf '%s\n' "$listening" | grep -qxF "$GATEWAY_IP:$port" || return 1
  done
}

# redirect_active: whether TCP 443/80 should be redirected to the proxy. In
# enforce mode always, so a stopped proxy fails closed rather than letting
# sandboxes connect directly. In log mode only while the proxy is listening:
# log mode must never break egress, and the first deploy applies these rules
# before the proxy container starts (sandbox-netpolicy.sh's next check
# installs the redirect once it's up).
redirect_active() {
  case "$EGRESS_MODE" in
    enforce) return 0 ;;
    log) proxy_listening ;;
    *) return 1 ;;
  esac
}

# nat PREROUTING for the bridge. Private destinations are left alone so the
# DOCKER-USER drops still decide them (the proxy runs on the host, where they
# would otherwise be reachable).
redirect_rules() {
  local dest
  redirect_active || return 0
  echo "-s $DNS_IP/32 -m comment --comment $COMMENT_TAG -j RETURN"
  for dest in "${BLOCKED_DESTS[@]}"; do
    echo "-d $dest -m comment --comment $COMMENT_TAG -j RETURN"
  done
  echo "-p tcp -m tcp --dport 443 -m comment --comment $COMMENT_TAG -j REDIRECT --to-ports $EGRESS_PROXY_TLS_PORT"
  echo "-p tcp -m tcp --dport 80 -m comment --comment $COMMENT_TAG -j REDIRECT --to-ports $EGRESS_PROXY_HTTP_PORT"
}
input_hook_rule() {
  echo "-i $BRIDGE_IF -m comment --comment $COMMENT_TAG -j $INPUT_CHAIN"
}
redirect_hook_rule() {
  echo "-i $BRIDGE_IF -m comment --comment $COMMENT_TAG -j $REDIRECT_CHAIN"
}
ipv6_rule() {
  echo "-i $BRIDGE_IF -o $BRIDGE_IF -m comment --comment $COMMENT_TAG -j DROP"
}

# rule_bodies CHAIN: the chain's rules from `iptables -S` style input on stdin,
# without the "-A CHAIN " prefix.
rule_bodies() {
  awk -v prefix="-A $1 " 'index($0, prefix) == 1 { print substr($0, length(prefix) + 1) }'
}

# first_rule_before CHAIN TARGET_LINE: print the first rule in CHAIN (stdin,
# `-S` output) that comes before TARGET_LINE and isn't a DROP or a jump to a
# sandbox bridge's isolation chain. Anything else ahead of the sandbox rules
# (ACCEPT, RETURN, Docker's chains, or any other chain, which may accept
# traffic between ports of a sandbox bridge) could let that traffic through
# before default-deny runs. Prints nothing if there is no such rule or
# TARGET_LINE is absent.
first_rule_before() {
  awk -v prefix="-A $1 " -v target="$2" '
    index($0, prefix) != 1 { next }
    { body = substr($0, length(prefix) + 1) }
    body == target { exit }
    {
      n = split(body, w, " "); jump = ""
      for (i = 1; i < n; i++) if (w[i] == "-j" || w[i] == "-g") jump = w[i + 1]
      if (jump == "DROP" || jump ~ /^143SBX-[0-9]+(-E)?$/) next
      print body
      exit
    }
  '
}

verify_isolation() {
  local ok=0 key live expected first last_rule
  for key in bridge-nf-call-iptables bridge-nf-call-ip6tables; do
    if [ "$(cat "$BR_NETFILTER_SYSCTL_DIR/$key" 2>/dev/null || true)" != "1" ]; then
      echo "VERIFY: net.bridge.$key is not 1" >&2
      ok=1
    fi
  done
  live="$(iptables -S FORWARD 2>/dev/null || true)"
  if ! printf '%s\n' "$live" | rule_bodies FORWARD | grep -Fxq -- "-j DOCKER-USER"; then
    echo "VERIFY: FORWARD does not jump to DOCKER-USER" >&2
    ok=1
  else
    first="$(printf '%s\n' "$live" | first_rule_before FORWARD "-j DOCKER-USER")"
    if [ -n "$first" ]; then
      echo "VERIFY: FORWARD runs a rule before DOCKER-USER that could accept sandbox traffic: $first" >&2
      ok=1
    fi
  fi
  live="$(iptables -S DOCKER-USER 2>/dev/null || true)"
  expected="$(docker_user_rules)"
  if [ "$(printf '%s\n' "$live" | rules_with_tag "$COMMENT_TAG" | rule_bodies DOCKER-USER)" != "$expected" ]; then
    echo "VERIFY: DOCKER-USER rules for $NETWORK differ from what sandbox-firewall.sh installs" >&2
    ok=1
  else
    last_rule="$(printf '%s\n' "$expected" | tail -1)"
    first="$(printf '%s\n' "$live" | first_rule_before DOCKER-USER "$last_rule")"
    if [ -n "$first" ]; then
      echo "VERIFY: DOCKER-USER runs a rule before the $NETWORK isolation rules that could accept its traffic: $first" >&2
      ok=1
    fi
  fi
  if [ "$(iptables -S "$ISOLATION_CHAIN" 2>/dev/null | rule_bodies "$ISOLATION_CHAIN")" != "$(isolation_rules)" ]; then
    echo "VERIFY: isolation chain $ISOLATION_CHAIN for $NETWORK differs from what sandbox-firewall.sh installs" >&2
    ok=1
  fi
  live="$(ip6tables -S FORWARD 2>/dev/null || true)"
  if [ "$(printf '%s\n' "$live" | rules_with_tag "$COMMENT_TAG" | rule_bodies FORWARD)" != "$(ipv6_rule)" ]; then
    echo "VERIFY: IPv6 drop for $BRIDGE_IF is missing or duplicated" >&2
    ok=1
  else
    first="$(printf '%s\n' "$live" | first_rule_before FORWARD "$(ipv6_rule)")"
    if [ -n "$first" ]; then
      echo "VERIFY: IPv6 FORWARD runs a rule before the $BRIDGE_IF drop that could accept its traffic: $first" >&2
      ok=1
    fi
  fi
  if [ "$(iptables -S "$EGRESS_CHAIN" 2>/dev/null | rule_bodies "$EGRESS_CHAIN")" != "$(egress_rules)" ]; then
    echo "VERIFY: egress chain $EGRESS_CHAIN for $NETWORK differs from what sandbox-firewall.sh installs (mode $EGRESS_MODE)" >&2
    ok=1
  fi
  if [ "$(iptables -S INPUT 2>/dev/null | rules_with_tag "$COMMENT_TAG" | rule_bodies INPUT)" != "$(input_hook_rule)" ]; then
    echo "VERIFY: INPUT does not jump to $INPUT_CHAIN exactly once for $BRIDGE_IF" >&2
    ok=1
  fi
  if [ "$(iptables -S "$INPUT_CHAIN" 2>/dev/null | rule_bodies "$INPUT_CHAIN")" != "$(input_rules)" ]; then
    echo "VERIFY: host input chain $INPUT_CHAIN for $NETWORK differs from what sandbox-firewall.sh installs (mode $EGRESS_MODE)" >&2
    ok=1
  fi
  if [ "$(iptables -t nat -S PREROUTING 2>/dev/null | rules_with_tag "$COMMENT_TAG" | rule_bodies PREROUTING)" != "$(redirect_hook_rule)" ]; then
    echo "VERIFY: nat PREROUTING does not jump to $REDIRECT_CHAIN exactly once for $BRIDGE_IF" >&2
    ok=1
  fi
  if [ "$(iptables -t nat -S "$REDIRECT_CHAIN" 2>/dev/null | rule_bodies "$REDIRECT_CHAIN")" != "$(redirect_rules)" ]; then
    echo "VERIFY: proxy redirect chain $REDIRECT_CHAIN for $NETWORK differs from what sandbox-firewall.sh installs (mode $EGRESS_MODE)" >&2
    ok=1
  fi
  # A stopped proxy in enforce mode is an outage, not an isolation failure:
  # web traffic fails closed. Warn, but don't fail verification: the deploy
  # that would fix the proxy waits on this check, and at boot the firewall
  # runs before Docker (which runs the proxy) can start.
  if [ "$VERIFY" -eq 1 ] && [ "$EGRESS_MODE" = enforce ] && ! proxy_listening; then
    echo "WARNING: the sandbox egress proxy is not listening on $GATEWAY_IP; sandbox web traffic fails closed until it starts (enforce mode)" >&2
  fi
  return "$ok"
}

if [ "$VERIFY" -eq 1 ]; then
  if verify_isolation; then
    echo "Verified sandbox isolation ($NETWORK, $BRIDGE_IF)."
    exit 0
  fi
  exit 1
fi

# strip_saved_allow_lists: remove sandbox allow-list entries from the saved
# IPv4 rules (keeping the empty chains). install-static-egress-worker.sh does
# the same after its own save.
strip_saved_allow_lists() {
  local saved="${SAVED_RULES_V4:-/etc/iptables/rules.v4}"
  if [ -f "$saved" ]; then
    sed -E '/^-A 143SBX-[0-9]+-[AR] /d' "$saved" > "$saved.tmp"
    chmod --reference="$saved" "$saved.tmp" 2>/dev/null || true
    mv -f "$saved.tmp" "$saved"
  fi
}

# Serialize applies host-wide: deploy reconciliation and the watcher's repair
# can run this at the same time, and the IPv6 delete-then-insert and the
# DOCKER-USER rewrite must not interleave.
FIREWALL_LOCK_FILE="${FIREWALL_LOCK_FILE:-/run/143-sandbox-firewall.lock}"
if command -v flock >/dev/null 2>&1; then
  exec 9>"$FIREWALL_LOCK_FILE"
  if ! flock -w 120 9; then
    echo "ERROR: timed out waiting for another sandbox-firewall.sh run ($FIREWALL_LOCK_FILE)." >&2
    exit 1
  fi
fi

# DOCKER-USER is hooked into FORWARD by Docker when it starts. Create the
# chain and the hook ourselves too: at boot Docker hasn't started yet, and a
# chain nothing jumps to would let this script report isolation that no packet
# ever sees. If the hook is missing, or any rule other than a DROP sits ahead
# of it (a restored snapshot putting DOCKER-FORWARD first, or another tool's
# chain that might accept bridge traffic), move it to the top. Docker keeps an
# existing jump and also moves it to the top. Traffic that DOCKER-USER doesn't
# decide falls through to those chains unchanged.
# The move happens inside the iptables-restore transaction below, so there is
# never a moment without the hook, and a failed update keeps the old one.
iptables -N DOCKER-USER 2>/dev/null || true
HOOK_JUMPS_TO_REMOVE=-1
if ! iptables -C FORWARD -j DOCKER-USER 2>/dev/null \
  || [ -n "$(iptables -S FORWARD | first_rule_before FORWARD "-j DOCKER-USER")" ]; then
  HOOK_JUMPS_TO_REMOVE="$(iptables -S FORWARD | grep -cxF -- "-A FORWARD -j DOCKER-USER" || true)"
fi

# The ALLOW chain belongs to sandbox-netpolicy.sh. Create it if missing.
# Outside boot mode never flush it here: it holds the live per-session pairs,
# and is populated for the containers already on the bridge before the
# isolation chain can drop anything. At boot it is emptied instead (below):
# entries saved for the previous boot's addresses must not apply to whatever
# gets those addresses now.
iptables -N "$ALLOW_CHAIN" 2>/dev/null || true
iptables -N "$RESOLVER_CHAIN" 2>/dev/null || true
if [ "$BOOT" -eq 0 ]; then
  "$NETPOLICY_SCRIPT" sync "$NETWORK"
fi

# Drop IPv6 between ports of this bridge first, so an ip6tables failure
# aborts before any IPv4 rule changes. Replace any previous copy of the rule
# (so reruns stay idempotent) and put the new one first in a single
# ip6tables-restore transaction: there is never a moment without the drop,
# and a failed update keeps the old one.
OLD_IP6_RULES="$(ip6tables -S FORWARD | rules_with_tag "$COMMENT_TAG")"
{
  echo "*filter"
  if [ -n "$OLD_IP6_RULES" ]; then
    printf '%s\n' "$OLD_IP6_RULES" | sed 's/^-A /-D /'
  fi
  echo "-I FORWARD 1 $(ipv6_rule)"
  echo "COMMIT"
} | ip6tables-restore --noflush

# Snapshot this network's existing DOCKER-USER, INPUT and nat PREROUTING
# rules before starting the transactions (iptables-restore may hold the
# xtables lock while it reads).
OLD_DOCKER_USER_RULES="$(iptables -S DOCKER-USER | rules_with_tag "$COMMENT_TAG")"
OLD_INPUT_RULES="$(iptables -S INPUT | rules_with_tag "$COMMENT_TAG")"
OLD_PREROUTING_RULES="$(iptables -t nat -S PREROUTING | rules_with_tag "$COMMENT_TAG")"

# One transaction: rebuild the isolation chain, remove this network's old
# DOCKER-USER rules (including the pre-VIR-260 blanket same-subnet RETURN),
# and insert the new ones at the top so Docker's own rules can't shadow them.
#
# The same-bridge jump comes first so intra-bridge traffic is decided by the
# isolation chain (ACCEPT or DROP) and never reaches the RFC1918 drops below,
# which would otherwise drop it because the bridge subnet is itself private.
# It matches by bridge interface (in and out on the same bridge), not by
# subnet, so broadcast and multicast between containers are covered too.
{
  echo "*filter"
  if [ "$HOOK_JUMPS_TO_REMOVE" -ge 0 ]; then
    for ((i = 0; i < HOOK_JUMPS_TO_REMOVE; i++)); do
      echo "-D FORWARD -j DOCKER-USER"
    done
    echo "-I FORWARD 1 -j DOCKER-USER"
  fi
  if [ "$BOOT" -eq 1 ]; then
    echo ":$ALLOW_CHAIN - [0:0]"
    echo ":$RESOLVER_CHAIN - [0:0]"
  fi
  echo ":$ISOLATION_CHAIN - [0:0]"
  isolation_rules | sed "s/^/-A $ISOLATION_CHAIN /"
  echo ":$EGRESS_CHAIN - [0:0]"
  egress_rules | sed "s/^/-A $EGRESS_CHAIN /"
  echo ":$INPUT_CHAIN - [0:0]"
  input_rules | sed "s/^/-A $INPUT_CHAIN /"
  if [ -n "$OLD_INPUT_RULES" ]; then
    printf '%s\n' "$OLD_INPUT_RULES" | sed 's/^-A /-D /'
  fi
  echo "-I INPUT 1 $(input_hook_rule)"
  if [ -n "$OLD_DOCKER_USER_RULES" ]; then
    printf '%s\n' "$OLD_DOCKER_USER_RULES" | sed 's/^-A /-D /'
  fi
  position=1
  while IFS= read -r rule; do
    echo "-I DOCKER-USER $position $rule"
    position=$((position + 1))
  done < <(docker_user_rules)
  echo "COMMIT"
} | iptables-restore --noflush

# The proxy redirect, in its own table's transaction. Rebuilt on every run
# because whether it is active depends on the mode and, in log mode, on the
# proxy listening right now.
{
  echo "*nat"
  echo ":$REDIRECT_CHAIN - [0:0]"
  redirect_rules | sed "s/^/-A $REDIRECT_CHAIN /"
  if [ -n "$OLD_PREROUTING_RULES" ]; then
    printf '%s\n' "$OLD_PREROUTING_RULES" | sed 's/^-A /-D /'
  fi
  echo "-I PREROUTING 1 $(redirect_hook_rule)"
  echo "COMMIT"
} | iptables-restore --noflush

# Fail fast if FORWARD can't reach the isolation chain at all.
if ! iptables -C FORWARD -j DOCKER-USER 2>/dev/null \
  || ! iptables -S DOCKER-USER | rules_with_tag "$COMMENT_TAG" | grep -q -- "-j $ISOLATION_CHAIN\$"; then
  echo "ERROR: FORWARD does not reach the $NETWORK isolation chain; isolation is not enforced." >&2
  exit 1
fi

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
# Full read-only check of the result before recording it as good.
if ! verify_isolation; then
  echo "ERROR: $NETWORK isolation did not verify after applying it." >&2
  exit 1
fi
mkdir -p "$(dirname "$MODULES_LOAD_FILE")" "$(dirname "$SYSCTL_FILE")"
printf 'br_netfilter\n' > "$MODULES_LOAD_FILE"
cat > "$SYSCTL_FILE" <<'SYSCTL'
# Managed by 143 sandbox-firewall.sh: sandbox bridge isolation rules only
# apply to bridged traffic when these are enabled.
net.bridge.bridge-nf-call-iptables = 1
net.bridge.bridge-nf-call-ip6tables = 1
SYSCTL

if [ "$BOOT" -eq 0 ]; then
  # Record what boot mode needs to rebuild these rules before Docker starts.
  mkdir -p "$FIREWALL_STATE_DIR"
  printf 'SUBNET=%s\nDNS_IP=%s\nBRIDGE_IF=%s\n' "$SUBNET" "$DNS_IP" "$BRIDGE_IF" > "$STATE_FILE.tmp"
  mv -f "$STATE_FILE.tmp" "$STATE_FILE"

  # Persist across reboots if iptables-persistent is installed. Drop the
  # allow-list entries from the saved copy: they name live containers, and a
  # later restore of this file must not revive grants for addresses Docker has
  # since reassigned. The watcher rebuilds them from live state.
  if command -v netfilter-persistent >/dev/null 2>&1; then
    netfilter-persistent save >/dev/null
    strip_saved_allow_lists
  fi
fi

echo "Applied sandbox isolation and egress rules ($NETWORK, $SUBNET, dns $DNS_IP, egress mode $EGRESS_MODE$(redirect_active && echo ", proxy redirect on" || echo ", proxy redirect off")):"
iptables -S DOCKER-USER | rules_with_tag "$COMMENT_TAG" || true
iptables -S "$ISOLATION_CHAIN" || true
