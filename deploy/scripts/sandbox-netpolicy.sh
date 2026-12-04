#!/usr/bin/env bash
# sandbox-netpolicy.sh — keep each sandbox bridge's ALLOW chain in step with
# the containers on it.
#
# sandbox-firewall.sh default-denies traffic between containers on a sandbox
# bridge and jumps to this script's ALLOW chain for the exceptions that depend
# on which containers are running:
#
#   - trusted control plane: the process that runs the preview provider may
#     open connections to anything on the bridge, e.g. to proxy previews to a
#     sandbox's dev server. That is compose service "worker" on worker hosts
#     (including overlapping blue/green generations and `docker compose run`
#     helpers) and "api" (MODE=all) on single-node hosts;
#   - preview infrastructure: a sandbox may open connections to the preview
#     infrastructure containers (postgres, redis, ...) that belong to it. A
#     container belongs to a sandbox when its com.143.preview.sandbox-id
#     label names that sandbox. Infrastructure created before that label
#     existed belongs to a sandbox of the same organization that carries the
#     same session id, or, for branch previews (whose infrastructure has no
#     session), whose session label is the infrastructure's preview id.
#
# Nothing else is allowed, so one session's sandbox cannot reach another
# session's sandbox or preview infrastructure.
#
# Each allowed flow becomes two rules: a forward rule for the initiator and a
# reply-only reverse rule (conntrack ESTABLISHED/RELATED in the REPLY
# direction, so the responder can't use it to send on a connection it
# opened itself). sandbox-firewall.sh
# has no blanket ESTABLISHED accept, so removing an entry cuts off its open
# connections too. Every rule matches the sending container's MAC address as
# well as its IP: Docker gives each endpoint a fresh MAC, so an address that
# is recycled to another container before the next sync does not inherit the
# old container's access. Sandboxes run with CapDrop=ALL and preview
# infrastructure without NET_RAW, so neither can forge a MAC.
#
# Each sync reads the network membership and labels from Docker, renders the
# full chain and replaces it in one iptables-restore transaction. If Docker
# can't be read the chain is left as it is.
#
# Usage:
#   sandbox-netpolicy.sh sync  [network...]   one-shot allow-list reconcile
#   sandbox-netpolicy.sh check [network...]   sync, then verify the live
#                                              isolation rules (repairing drift
#                                              by re-running sandbox-firewall.sh)
#                                              and record the heartbeat
#   sandbox-netpolicy.sh watch [network...]   `check` on every network
#                                              connect/disconnect event and at
#                                              least every RESYNC_SECONDS
#   sandbox-netpolicy.sh render <network>      print the chain (debugging)
# Default networks: 143-sandbox 143-sandbox-static-egress.
#
# Installed as the 143-sandbox-netpolicy systemd service by
# reconcile-worker-host.sh; sandbox-firewall.sh also runs `sync` before it
# enables isolation.

set -euo pipefail

RESYNC_SECONDS="${RESYNC_SECONDS:-30}"
STATE_DIR="${NETPOLICY_STATE_DIR:-/run/143}"
FIREWALL_SCRIPT="${FIREWALL_SCRIPT:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/sandbox-firewall.sh}"
DEFAULT_NETWORKS=(143-sandbox 143-sandbox-static-egress)

# Label keys. Keep in sync with internal/services/agent/providers/docker.go
# (sandbox labels) and internal/services/preview/providers/
# docker_preview_cleanup.go (preview infrastructure labels);
# TestSandboxNetpolicyLabelKeysMatchGo enforces it.
LABEL_COMPOSE_SERVICE="com.docker.compose.service"
LABEL_SANDBOX_MANAGED="com.assembledhq.143.managed"
LABEL_SANDBOX_TYPE="com.assembledhq.143.type"
LABEL_SANDBOX_LEGACY="143.sandbox"
LABEL_SANDBOX_SESSION="com.assembledhq.143.session_id"
LABEL_SANDBOX_SESSION_LEGACY="143.session_id"
LABEL_INFRA_MANAGED="com.143.preview.infrastructure"
LABEL_INFRA_SESSION="com.143.preview.session-id"
LABEL_INFRA_SANDBOX="com.143.preview.sandbox-id"
LABEL_SANDBOX_ORG="com.assembledhq.143.org_id"
LABEL_SANDBOX_ORG_LEGACY="143.org_id"
LABEL_SANDBOX_PURPOSE="com.assembledhq.143.purpose"
LABEL_SANDBOX_PURPOSE_LEGACY="143.purpose"
LABEL_INFRA_ORG="com.143.preview.org-id"
LABEL_INFRA_PREVIEW="com.143.preview.preview-id"
# Extra egress hosts for one container (VIR-259), set by the worker from the
# org's sandbox network settings and its configured provider base URLs.
LABEL_EGRESS_HOSTS="com.assembledhq.143.egress_hosts"
EGRESS_CLIENTS_FILE="${EGRESS_CLIENTS_FILE:-$STATE_DIR/sandbox-egress/clients.tsv}"
TRUSTED_COMPOSE_SERVICES="worker api"

# Must match sandbox_chain_base in sandbox-firewall.sh.
sandbox_chain_base() {
  printf '143SBX-%s' "$(printf '%s' "$1" | cksum | awk '{print $1}')"
}

log() {
  printf '%s sandbox-netpolicy: %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$*" >&2
}

inspect_format() {
  local fmt='{{.Id}}|{{.Name}}'
  local key
  for key in "$LABEL_COMPOSE_SERVICE" "$LABEL_SANDBOX_MANAGED" "$LABEL_SANDBOX_TYPE" \
    "$LABEL_SANDBOX_LEGACY" "$LABEL_SANDBOX_SESSION" "$LABEL_SANDBOX_SESSION_LEGACY" \
    "$LABEL_INFRA_MANAGED" "$LABEL_INFRA_SESSION" "$LABEL_INFRA_SANDBOX" \
    "$LABEL_SANDBOX_ORG" "$LABEL_SANDBOX_ORG_LEGACY" "$LABEL_SANDBOX_PURPOSE" \
    "$LABEL_SANDBOX_PURPOSE_LEGACY" "$LABEL_INFRA_ORG" "$LABEL_INFRA_PREVIEW"; do
    fmt+="|{{index .Config.Labels \"$key\"}}"
  done
  printf '%s' "$fmt"
}

# render_chain NETWORK: print the iptables-restore payload for NETWORK's
# ALLOW chain. Returns 2 when the network does not exist and 1 when Docker
# could not be read, so callers never install a chain built from partial
# state.
render_chain() {
  local network="$1"
  local allow_chain resolver_chain members ids attrs
  allow_chain="$(sandbox_chain_base "$network")-A"
  resolver_chain="$(sandbox_chain_base "$network")-R"

  if ! members="$(docker network inspect "$network" \
      -f '{{range $id, $c := .Containers}}{{$id}} {{$c.IPv4Address}} {{$c.MacAddress}}{{"\n"}}{{end}}' 2>/dev/null)"; then
    if ! docker network inspect "$network" >/dev/null 2>&1; then
      return 2
    fi
    return 1
  fi
  # An endpoint without a MAC can't be bound to an identity; leaving it out
  # fails closed for that container.
  members="$(printf '%s\n' "$members" | awk 'NF == 3')"

  attrs=""
  if [ -n "$members" ]; then
    ids="$(printf '%s\n' "$members" | awk '{print $1}')"
    # Containers can exit between the two calls; inspect still prints the
    # ones that exist. An empty result for a non-empty member list means
    # Docker itself failed.
    # shellcheck disable=SC2086 # ids are hex container IDs
    attrs="$(docker inspect -f "$(inspect_format)" $ids 2>/dev/null || true)"
    if [ -z "$attrs" ]; then
      return 1
    fi
  fi

  echo "*filter"
  echo ":$allow_chain - [0:0]"
  # The resolver chain: sandbox-dns may send DNS upstream in enforce mode,
  # matched by its current address and MAC so an address Docker hands to
  # another container while sandbox-dns is being recreated gets nothing.
  # Empty while sandbox-dns isn't on the bridge.
  echo ":$resolver_chain - [0:0]"
  {
    printf '%s\n' "$members" | sed 's/^/M /'
    printf '%s\n' "$attrs" | sed 's/^/A|/'
  } | awk -v chain="$allow_chain" -v resolver_chain="$resolver_chain" -v trusted_services=" $TRUSTED_COMPOSE_SERVICES " '
    function valid_ip(ip) {
      return ip ~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/
    }
    function valid_mac(mac,    h) {
      h = "[0-9a-fA-F][0-9a-fA-F]"
      return mac ~ ("^" h ":" h ":" h ":" h ":" h ":" h "$")
    }
    $1 == "M" {
      ip = $3
      sub(/\/.*/, "", ip)
      if (valid_ip(ip) && valid_mac($4)) {
        member_ip[$2] = ip
        member_mac[$2] = $4
      }
      next
    }
    /^A\|/ {
      n = split($0, f, "|")
      # Docker renders a missing label as "<no value>". Treat it as unset, or
      # every unlabelled container would share one "session".
      for (k = 2; k <= n; k++) if (f[k] == "<no value>") f[k] = ""
      id = f[2]
      if (!(id in member_ip)) next
      name[id] = f[3]
      service = f[4]; managed = f[5]; type = f[6]; legacy = f[7]
      session = f[8] != "" ? f[8] : f[9]
      if (service != "" && index(trusted_services, " " service " ")) trusted[id] = 1
      if (service == "sandbox-dns") resolver[id] = 1
      if ((managed == "true" && type == "sandbox") || legacy == "true") {
        sandbox[id] = 1
        sandbox_session[id] = session
        sandbox_org[id] = f[13] != "" ? f[13] : f[14]
        sandbox_purpose[id] = f[15] != "" ? f[15] : f[16]
      } else if (f[10] != "") {
        infra[id] = 1
        infra_session[id] = f[11]
        infra_sandbox[id] = f[12]
        infra_org[id] = f[17]
        infra_preview[id] = f[18]
      }
      next
    }
    # A usable owner id: set, and not the nil UUID that branch-preview
    # infrastructure carries as its session.
    function real_id(v) {
      return v != "" && v != "00000000-0000-0000-0000-000000000000"
    }
    function owns(i, s,    ref) {
      # Never pair across organizations when both sides say which they are in.
      if (infra_org[i] != "" && sandbox_org[s] != "" && infra_org[i] != sandbox_org[s]) return 0
      ref = infra_sandbox[i]
      if (ref != "") {
        # The label is authoritative: it names exactly one sandbox.
        return ref == s || (length(ref) >= 12 && index(s, ref) == 1) || name[s] == "/" ref || name[s] == ref
      }
      # Infrastructure created before the sandbox-id label: same org required.
      if (infra_org[i] == "" || sandbox_org[s] == "") return 0
      if (real_id(infra_session[i]) && infra_session[i] == sandbox_session[s]) return 1
      if (sandbox_purpose[s] == "branch_preview" && real_id(infra_preview[i]) && infra_preview[i] == sandbox_session[s]) return 1
      return 0
    }
    function allow(src, dst, tag,    dst_match) {
      dst_match = dst == "" ? "" : sprintf(" -d %s/32", member_ip[dst])
      # Initiator: any state, from the exact endpoint.
      printf "-A %s -s %s/32%s -m mac --mac-source %s -m comment --comment %s -j ACCEPT\n", chain, member_ip[src], dst_match, member_mac[src], tag
      # Replies only, back to that endpoint.
      if (dst == "") {
        printf "-A %s -d %s/32 -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment %s -j ACCEPT\n", chain, member_ip[src], tag
      } else {
        printf "-A %s -s %s/32 -d %s/32 -m mac --mac-source %s -m conntrack --ctstate RELATED,ESTABLISHED --ctdir REPLY -m comment --comment %s -j ACCEPT\n", chain, member_ip[dst], member_ip[src], member_mac[dst], tag
      }
    }
    END {
      for (id in resolver) {
        for (p = 1; p <= 2; p++) {
          proto = p == 1 ? "udp" : "tcp"
          printf "-A %s -s %s/32 -m mac --mac-source %s -p %s -m %s --dport 53 -m comment --comment 143-netpolicy-resolver -j ACCEPT\n", resolver_chain, member_ip[id], member_mac[id], proto, proto
        }
      }
      for (id in trusted) allow(id, "", "143-netpolicy-trusted")
      for (i in infra) {
        for (s in sandbox) {
          if (owns(i, s)) allow(s, i, "143-netpolicy-preview")
        }
      }
    }
  ' | sort -u
  echo "COMMIT"
}

sync_network() {
  local rc=0
  # Serialize read-render-commit so an overlapping sync (the watcher and a
  # deploy's firewall run) can't commit an older view of Docker last. Every
  # return path below closes fd 8, which releases the lock before the caller
  # does anything else (the watcher's repair runs a sync in a child process).
  if command -v flock >/dev/null 2>&1; then
    exec 8>"${NETPOLICY_LOCK_FILE:-/run/143-sandbox-netpolicy.lock}"
    if ! flock -w 60 8; then
      exec 8>&-
      log "timed out waiting for another allow-list sync of $1"
      return 1
    fi
  fi
  sync_network_locked "$1" || rc=$?
  exec 8>&-
  return "$rc"
}

sync_network_locked() {
  local network="$1"
  local payload rc=0
  payload="$(render_chain "$network")" || rc=$?
  case "$rc" in
    0) ;;
    2)
      log "network $network does not exist; skipping"
      return 0
      ;;
    *)
      log "could not read $network from Docker; leaving its allow-list unchanged"
      return 1
      ;;
  esac
  printf '%s\n' "$payload" | iptables-restore --noflush
}

# render_clients NETWORK...: print the egress proxy's client table: one line
# per container on the bridges with ip, mac, org id, short container id and
# its extra egress hosts (tab separated). The proxy honours a line only while
# the address's current MAC (from the host ARP table) matches, so a recycled
# address never inherits another container's hosts. Fails if Docker can't be
# read, leaving the previous table in place.
render_clients() {
  local network members ids attrs
  for network in "$@"; do
    if ! members="$(docker network inspect "$network" \
        -f '{{range $id, $c := .Containers}}{{$id}} {{$c.IPv4Address}} {{$c.MacAddress}}{{"\n"}}{{end}}' 2>/dev/null)"; then
      docker network inspect "$network" >/dev/null 2>&1 && return 1
      continue
    fi
    members="$(printf '%s\n' "$members" | awk 'NF == 3')"
    [ -n "$members" ] || continue
    ids="$(printf '%s\n' "$members" | awk '{print $1}')"
    # shellcheck disable=SC2086 # ids are hex container IDs
    attrs="$(docker inspect -f "{{.Id}}|{{index .Config.Labels \"$LABEL_SANDBOX_ORG\"}}|{{index .Config.Labels \"$LABEL_SANDBOX_ORG_LEGACY\"}}|{{index .Config.Labels \"$LABEL_EGRESS_HOSTS\"}}" $ids 2>/dev/null || true)"
    [ -n "$attrs" ] || return 1
    {
      printf '%s\n' "$members" | sed 's/^/M /'
      printf '%s\n' "$attrs" | sed 's/^/A|/'
    } | awk '
      $1 == "M" { ip = $3; sub(/\/.*/, "", ip); member_ip[$2] = ip; member_mac[$2] = tolower($4); next }
      /^A\|/ {
        n = split($0, f, "|")
        for (k = 2; k <= n; k++) if (f[k] == "<no value>") f[k] = ""
        id = f[2]
        if (!(id in member_ip)) next
        org = f[3] != "" ? f[3] : f[4]
        hosts = f[5]
        # Only hostname characters; the proxy validates each entry again.
        gsub(/[^A-Za-z0-9.*_,-]/, "", hosts)
        gsub(/[^A-Za-z0-9-]/, "", org)
        printf "%s\t%s\t%s\t%s\t%s\n", member_ip[id], member_mac[id], org, substr(id, 1, 12), hosts
      }
    '
  done
}

write_clients() {
  local table major
  # The proxy trusts an entry only while the address's MAC matches. Docker
  # Engine before 28 derives endpoint MACs from IPs, so a recycled address
  # would look like the same container and could inherit another org's
  # grants. Publish no identities there: every sandbox gets the platform
  # allowlist only.
  major="$(docker version -f '{{.Server.Version}}' 2>/dev/null | cut -d. -f1 || true)"
  if ! [[ "$major" =~ ^[0-9]+$ ]] || [ "$major" -lt 28 ]; then
    log "Docker Engine ${major:-unknown} can't tell recycled sandbox addresses apart; publishing no per-org egress grants (upgrade to Engine 28+)"
    table=""
  elif ! table="$(render_clients "$@")"; then
    log "could not read sandbox containers from Docker; leaving the egress client table unchanged"
    return 1
  fi
  mkdir -p "$(dirname "$EGRESS_CLIENTS_FILE")"
  printf '%s' "${table:+$table$'\n'}" > "$EGRESS_CLIENTS_FILE.tmp"
  mv -f "$EGRESS_CLIENTS_FILE.tmp" "$EGRESS_CLIENTS_FILE"
}

sync_all() {
  local network failed=0
  for network in "$@"; do
    sync_network "$network" || failed=1
  done
  return "$failed"
}

# verify_network NETWORK: print the verified bridge interface, or fail.
verify_network() {
  local out
  out="$("$FIREWALL_SCRIPT" --verify "$1" 2>&1)" || {
    printf '%s\n' "$out" >&2
    return 1
  }
  printf '%s\n' "$out" | sed -n 's/^Verified sandbox isolation ([^,]*, \([^)]*\))\.$/\1/p' | tail -1
}

# check_all NETWORK...: sync the allow-lists, then confirm the live isolation
# rules for every network. Drift (for example a stale firewall snapshot
# restored over the rules) is repaired by re-running sandbox-firewall.sh. The
# heartbeat, which check-sandbox-isolation.sh trusts, is written only when
# every network verifies, and records each network's verified bridge.
check_all() {
  local network bridge failed=0 heartbeat=""
  sync_all "$@" || failed=1
  # The egress proxy's per-container hosts. Not part of isolation, so a
  # failure here is logged but doesn't fail the check.
  write_clients "$@" || true
  for network in "$@"; do
    if ! docker network inspect "$network" >/dev/null 2>&1; then
      log "network $network does not exist; isolation not verified"
      failed=1
      continue
    fi
    if ! bridge="$(verify_network "$network")" || [ -z "$bridge" ]; then
      log "isolation for $network did not verify; re-applying sandbox-firewall.sh"
      if ! "$FIREWALL_SCRIPT" "$network" >/dev/null || ! bridge="$(verify_network "$network")" || [ -z "$bridge" ]; then
        log "isolation for $network is not enforced and could not be repaired"
        failed=1
        continue
      fi
    fi
    heartbeat+="$network $bridge"$'\n'
  done
  if [ "$failed" -eq 0 ]; then
    mkdir -p "$STATE_DIR"
    printf '%s' "$heartbeat" > "$STATE_DIR/sandbox-netpolicy.last-sync.tmp"
    mv -f "$STATE_DIR/sandbox-netpolicy.last-sync.tmp" "$STATE_DIR/sandbox-netpolicy.last-sync"
  else
    # Never leave an earlier success standing once isolation fails to verify.
    rm -f "$STATE_DIR/sandbox-netpolicy.last-sync"
  fi
  return "$failed"
}

watch_networks() {
  local filters=(--filter type=network --filter event=connect --filter event=disconnect)
  local network rc drained
  for network in "$@"; do
    filters+=(--filter "network=$network")
  done

  # Subscribe before the first sync so no event between the two is missed.
  exec 3< <(docker events "${filters[@]}" --format '{{.Action}}')
  check_all "$@" || log "initial check failed; retrying"
  while :; do
    if read -r -t "$RESYNC_SECONDS" -u 3 _; then
      # Coalesce a burst of events (a container start connects several
      # endpoints) into one sync, but never hold a new grant back for more
      # than about a second: a preview launches its app right after its
      # infrastructure starts.
      drained=0
      while [ "$drained" -lt 5 ] && read -r -t 0.2 -u 3 _; do
        drained=$((drained + 1))
      done
    else
      rc=$?
      if [ "$rc" -le 128 ]; then
        log "docker events stream ended; exiting so systemd restarts the watcher"
        exit 1
      fi
    fi
    check_all "$@" || log "check failed; retrying"
  done
}

main() {
  local cmd="${1:-}"
  [ "$#" -gt 0 ] && shift
  local networks=("$@")
  if [ "${#networks[@]}" -eq 0 ]; then
    networks=("${DEFAULT_NETWORKS[@]}")
  fi
  case "$cmd" in
    sync)
      sync_all "${networks[@]}"
      ;;
    clients)
      render_clients "${networks[@]}"
      ;;
    check)
      check_all "${networks[@]}"
      ;;
    watch)
      watch_networks "${networks[@]}"
      ;;
    render)
      render_chain "${networks[0]}"
      ;;
    *)
      echo "Usage: $0 {sync|check|watch|render|clients} [network...]" >&2
      exit 64
      ;;
  esac
}

main "$@"
