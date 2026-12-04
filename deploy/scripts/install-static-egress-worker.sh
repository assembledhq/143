#!/usr/bin/env bash
set -euo pipefail

# Installs the worker-side WireGuard tunnel and policy routing for the
# opt-in static egress sandbox bridge. This script intentionally handles only
# packets sourced from STATIC_EGRESS_SUBNET; ordinary host and sandbox traffic
# keeps the existing route.

WG_INTERFACE="${STATIC_EGRESS_WG_INTERFACE:-wg-egress}"
LEGACY_WG_INTERFACES="wg-static-egress wgstegress"
WG_PRIVATE_KEY="${STATIC_EGRESS_WORKER_PRIVATE_KEY:?STATIC_EGRESS_WORKER_PRIVATE_KEY is required}"
WG_ADDRESS="${STATIC_EGRESS_WORKER_WG_ADDRESS:?STATIC_EGRESS_WORKER_WG_ADDRESS is required, e.g. 10.143.0.2/32}"
WG_PEER_PUBLIC_KEY="${STATIC_EGRESS_GATEWAY_PUBLIC_KEY:?STATIC_EGRESS_GATEWAY_PUBLIC_KEY is required}"
WG_ENDPOINT="${STATIC_EGRESS_GATEWAY_PUBLIC_IP:?STATIC_EGRESS_GATEWAY_PUBLIC_IP is required}:${STATIC_EGRESS_GATEWAY_WG_PORT:-51820}"
PUBLIC_IP="${STATIC_EGRESS_PUBLIC_IP:?STATIC_EGRESS_PUBLIC_IP is required}"
STATIC_EGRESS_NETWORK="${STATIC_EGRESS_NETWORK:-143-sandbox-static-egress}"
STATIC_EGRESS_SUBNET="${STATIC_EGRESS_SUBNET:-172.31.0.0/24}"
STATIC_EGRESS_DNS_IP="${STATIC_EGRESS_DNS_IP:-172.31.0.2}"
TABLE_ID="${STATIC_EGRESS_ROUTE_TABLE:-143}"
FWMARK="${STATIC_EGRESS_FWMARK:-0x143}"
CAPABILITY_FILE="/etc/143/static-egress-capable"
PROBE_URL="${STATIC_EGRESS_PROBE_URL:-https://api.ipify.org}"
PROBE_IMAGE="${STATIC_EGRESS_PROBE_IMAGE:-ghcr.io/assembledhq/143-sandbox:latest}"
PROBE_TIMEOUT="${STATIC_EGRESS_PROBE_TIMEOUT_SECONDS:-10}"

if [ "${#WG_INTERFACE}" -gt 15 ]; then
  echo "ERROR: STATIC_EGRESS_WG_INTERFACE '$WG_INTERFACE' is too long; Linux interface names must be 15 characters or fewer." >&2
  exit 1
fi
case "$WG_INTERFACE" in
  ""|.|..|*/*)
    echo "ERROR: STATIC_EGRESS_WG_INTERFACE '$WG_INTERFACE' is not a valid WireGuard interface name." >&2
    exit 1
    ;;
esac

apt-get update >/dev/null
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends wireguard iproute2 iptables iptables-persistent >/dev/null

rm -f "$CAPABILITY_FILE"

install -d -m 700 /etc/wireguard
umask 077
cat > "/etc/wireguard/${WG_INTERFACE}.conf" <<WGCONF
[Interface]
PrivateKey = ${WG_PRIVATE_KEY}
Address = ${WG_ADDRESS}
Table = off
PostUp = ip rule del fwmark ${FWMARK} table ${TABLE_ID} 2>/dev/null || true; ip rule add fwmark ${FWMARK} table ${TABLE_ID}; ip route replace default dev %i table ${TABLE_ID}
PostDown = ip rule del fwmark ${FWMARK} table ${TABLE_ID} 2>/dev/null || true; ip route flush table ${TABLE_ID} 2>/dev/null || true

[Peer]
PublicKey = ${WG_PEER_PUBLIC_KEY}
AllowedIPs = 0.0.0.0/0
Endpoint = ${WG_ENDPOINT}
PersistentKeepalive = 25
WGCONF

for legacy_interface in $LEGACY_WG_INTERFACES; do
  if [ "$WG_INTERFACE" != "$legacy_interface" ]; then
    systemctl disable --now "wg-quick@${legacy_interface}" >/dev/null 2>&1 || true
    rm -f "/etc/wireguard/${legacy_interface}.conf"
  fi
done

systemctl stop "wg-quick@${WG_INTERFACE}" >/dev/null 2>&1 || true
ip rule del fwmark "$FWMARK" table "$TABLE_ID" 2>/dev/null || true
ip route flush table "$TABLE_ID" 2>/dev/null || true
if ip link show "$WG_INTERFACE" >/dev/null 2>&1; then
  ip link delete dev "$WG_INTERFACE"
fi
systemctl enable "wg-quick@${WG_INTERFACE}" >/dev/null
systemctl start "wg-quick@${WG_INTERFACE}"

iptables -t mangle -N STATIC_EGRESS_MARK 2>/dev/null || true
iptables -t mangle -F STATIC_EGRESS_MARK
iptables -t mangle -C PREROUTING -s "$STATIC_EGRESS_SUBNET" -j STATIC_EGRESS_MARK 2>/dev/null ||
  iptables -t mangle -A PREROUTING -s "$STATIC_EGRESS_SUBNET" -j STATIC_EGRESS_MARK
iptables -t mangle -A STATIC_EGRESS_MARK -j MARK --set-mark "$FWMARK"

# Hide bridge subnet reuse from the gateway. Gateway ACLs can still restrict
# which worker WireGuard peers are accepted.
iptables -t nat -C POSTROUTING -s "$STATIC_EGRESS_SUBNET" -o "$WG_INTERFACE" -j MASQUERADE 2>/dev/null ||
  iptables -t nat -A POSTROUTING -s "$STATIC_EGRESS_SUBNET" -o "$WG_INTERFACE" -j MASQUERADE

if ! command -v netfilter-persistent >/dev/null 2>&1; then
  echo "ERROR: netfilter-persistent is required to persist static egress firewall rules." >&2
  exit 1
fi
netfilter-persistent save >/dev/null
# Saved sandbox allow-list entries name live containers; a later restore must
# not revive them for reassigned addresses (see sandbox-firewall.sh).
if [ -f /etc/iptables/rules.v4 ]; then
  sed -i -E '/^-A 143SBX-[0-9]+-[AR] /d' /etc/iptables/rules.v4
fi

ip link show "$WG_INTERFACE" >/dev/null
ip rule show | grep -F "fwmark $FWMARK" | grep -F "lookup $TABLE_ID" >/dev/null
ip route show table "$TABLE_ID" | grep -F "dev $WG_INTERFACE" >/dev/null

# sandbox-egress-proxy (VIR-259) dials static-egress upstreams with this
# interface and mark; tell it the values this install used.
install -d -m 755 /etc/143/sandbox-egress
cat > /etc/143/sandbox-egress/static-egress.env.tmp <<STATIC
STATIC_EGRESS_WG_INTERFACE=${WG_INTERFACE}
STATIC_EGRESS_FWMARK=${FWMARK}
STATIC
chmod 644 /etc/143/sandbox-egress/static-egress.env.tmp
mv -f /etc/143/sandbox-egress/static-egress.env.tmp /etc/143/sandbox-egress/static-egress.env

# With sandbox egress in log or enforce mode, sandbox HTTPS goes through
# sandbox-egress-proxy, which sends static-egress traffic out through the
# tunnel. The probe then connects to the proxy explicitly, so it proves the
# path sandboxes actually use whether or not the redirect is installed yet.
# If the proxy isn't running yet, the probe can't succeed: skip it rather
# than fail host reconciliation, which would stop the deploy that starts the
# proxy. A maintenance deploy replaces the proxy after its drain; it probes
# through the current proxy first, and defers only if that fails, so a
# deploy the session guard refuses leaves a working path's capability in
# place. The marker below makes the egress gate (sandbox-egress-gate.sh)
# re-run host reconciliation once the new proxy is up and before the new
# worker starts, so the probe still gates the deploy. While a deferred probe
# is pending, the missing capability keeps static-egress sandboxes off this
# worker.
PROBE_DEFERRED_MARKER="${STATIC_EGRESS_PROBE_DEFERRED_MARKER:-/run/143/static-egress-probe-deferred}"
EGRESS_MODE_FILE="${EGRESS_MODE_FILE:-/etc/143/sandbox-egress/mode}"
EGRESS_GATEWAY="${STATIC_EGRESS_SUBNET%.*/*}.1"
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
# The proxy binds the gateway address itself, never a wildcard; as root, ss
# also shows the socket's process, which must be the proxy.
egress_proxy_listening() {
  ss -Hltnp 2>/dev/null | awk '$6 == "" || $6 ~ /"sandbox-egress/ { print $4 }' | grep -qxF "${EGRESS_GATEWAY}:3130"
}
# A maintenance deploy asks for the proxy-dependent probe to be deferred
# (it recreates the proxy afterwards and probes through the replacement in
# sandbox-egress-gate.sh, which clears this request first).
PROBE_DEFER_REQUEST="${STATIC_EGRESS_PROBE_DEFER_REQUEST:-/opt/143/.static-egress-probe-defer}"
defer_requested() {
  local ts
  ts="$(cat "$PROBE_DEFER_REQUEST" 2>/dev/null || true)"
  [[ "$ts" =~ ^[0-9]+$ ]] || return 1
  [ $(( $(date +%s) - ts )) -le 7200 ] # ignore a request left by a deploy that died
}
EGRESS_MODE="$(egress_mode)"
PROBE_VIA_PROXY=false
[ "$EGRESS_MODE" != off ] && PROBE_VIA_PROXY=true
PROBE_DEFERRED=false
# PROBE_MAY_DEFER: the proxied route will be verified later by the egress
# gate (a maintenance deploy replaces the proxy after its drain, or in log
# mode the proxy isn't up yet). Probe the route sandboxes use now, so a
# deploy the session guard later refuses leaves the capability published
# while that route works; if the probe fails, defer instead of failing.
PROBE_MAY_DEFER=false
defer_probe() {
  echo "WARNING: $1; deferring the static egress probe until the new sandbox-egress-proxy is up." >&2
  PROBE_DEFERRED=true
  mkdir -p "$(dirname "$PROBE_DEFERRED_MARKER")"
  touch "$PROBE_DEFERRED_MARKER"
}
if [ "${STATIC_EGRESS_SKIP_PROBES:-false}" != "true" ] && [ "$PROBE_VIA_PROXY" = true ]; then
  if ! egress_proxy_listening; then
    if [ "$EGRESS_MODE" = enforce ]; then
      # The firewall redirects web traffic even with the proxy down, so
      # sandboxes have no route out until it is up.
      defer_probe "sandbox egress goes through sandbox-egress-proxy, which isn't listening yet"
    else
      # In log mode the firewall redirects only while the proxy listens:
      # sandboxes use the direct tunnel route now, so verify that, and keep
      # the marker so the proxied route is verified once the proxy is up.
      PROBE_VIA_PROXY=false
      PROBE_MAY_DEFER=true
    fi
  elif defer_requested; then
    PROBE_MAY_DEFER=true
  fi
fi

if [ "${STATIC_EGRESS_SKIP_PROBES:-false}" != "true" ] && [ "$PROBE_DEFERRED" != true ]; then
  if ! docker image inspect "$PROBE_IMAGE" >/dev/null 2>&1; then
    # This script runs as root, which has no ghcr.io registry credentials, so
    # this pull only works for public images. Private probe images must be
    # pre-pulled by deploy.sh as the deploy user.
    if ! pull_output="$(docker pull "$PROBE_IMAGE" 2>&1)"; then
      echo "ERROR: static egress probe image '$PROBE_IMAGE' is not present locally and the pull failed:" >&2
      echo "       ${pull_output}" >&2
      echo "       Pull it as the deploy user (which is logged in to ghcr.io) and re-run:" >&2
      echo "         docker pull $PROBE_IMAGE" >&2
      echo "       deploy.sh pre-pulls STATIC_EGRESS_PROBE_IMAGE before reconciliation; if this keeps" >&2
      echo "       failing, check that /opt/143/.env pins the same tag the deploy pre-pulled." >&2
      exit 1
    fi
  fi
  # Through the proxy when sandbox egress uses it (connect straight to its
  # TLS listener on this bridge's gateway), otherwise the direct route. The
  # sandbox-side lookup must succeed on its own: with --connect-to, curl
  # doesn't resolve the host, so it can't prove sandbox DNS works.
  probe_connect_to=""
  if [ "$PROBE_VIA_PROXY" = true ]; then
    probe_connect_to="${EGRESS_GATEWAY}:3130"
  fi
  if ! observed_ip="$(docker run --rm --network "$STATIC_EGRESS_NETWORK" \
    --name "143-static-egress-probe-$$" \
    --dns "$STATIC_EGRESS_DNS_IP" \
    --pull never \
    --cap-drop ALL \
    --security-opt no-new-privileges \
    -e PROBE_CONNECT_TO="$probe_connect_to" \
    "$PROBE_IMAGE" \
    /bin/sh -c 'url="$2"; host="${url#*://}"; host="${host%%/*}"; host="${host%%:*}"; getent hosts "$host" >/dev/null || { echo "static egress probe: sandbox DNS lookup of $host failed" >&2; exit 1; }; curl -fsS --max-time "$1" ${PROBE_CONNECT_TO:+--connect-to "$host:443:$PROBE_CONNECT_TO"} "$2" | tr -d "[:space:]"' \
    sh "$PROBE_TIMEOUT" "$PROBE_URL")"; then
    if [ "$PROBE_MAY_DEFER" = true ]; then
      defer_probe "the static egress probe through the current route failed"
    else
      echo "ERROR: static egress probe container failed on network '$STATIC_EGRESS_NETWORK' using image '$PROBE_IMAGE'." >&2
      echo "       Ensure the probe image is present locally or set STATIC_EGRESS_PROBE_IMAGE." >&2
      exit 1
    fi
  elif [ "$observed_ip" != "$PUBLIC_IP" ]; then
    if [ "$PROBE_MAY_DEFER" = true ]; then
      defer_probe "the static egress probe through the current route returned '$observed_ip', expected '$PUBLIC_IP'"
    else
      echo "ERROR: static egress probe returned '$observed_ip', expected '$PUBLIC_IP'." >&2
      exit 1
    fi
  fi
fi

if [ "$PROBE_DEFERRED" = true ]; then
  echo "Installed static egress worker routing for ${STATIC_EGRESS_SUBNET} via ${WG_INTERFACE} (probe deferred)."
  exit 0
fi

if [ "$PROBE_MAY_DEFER" = true ]; then
  # Verified through the current route; keep the marker so the egress gate
  # probes again through the (replacement) proxy before the new worker
  # starts.
  mkdir -p "$(dirname "$PROBE_DEFERRED_MARKER")"
  touch "$PROBE_DEFERRED_MARKER"
else
  rm -f "$PROBE_DEFERRED_MARKER"
fi
install -d -m 755 "$(dirname "$CAPABILITY_FILE")"
tmp_capability="${CAPABILITY_FILE}.tmp"
cat > "$tmp_capability" <<CAPABILITY
public_ip=${PUBLIC_IP}
network=143-sandbox-static-egress
CAPABILITY
chmod 644 "$tmp_capability"
mv -f "$tmp_capability" "$CAPABILITY_FILE"

echo "Installed static egress worker routing for ${STATIC_EGRESS_SUBNET} via ${WG_INTERFACE}."
