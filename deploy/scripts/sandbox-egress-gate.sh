#!/usr/bin/env bash
# sandbox-egress-gate.sh — run before a worker starts (VIR-259): by every
# worker deploy (maintenance deploys after replacing the proxy), fresh
# provisioning (provision.sh), cloud-init and make single-node-up.
#
# Waits (bounded) until sandbox-egress-proxy listens on both sandbox bridges.
# With the egress redirect active, sandboxes have no web egress without it,
# so a worker must not start on a host where it failed to come up (for
# example on a malformed operator allowlist). With sandbox egress off there
# is nothing to wait for.

set -euo pipefail

TIMEOUT_SECONDS="${SANDBOX_EGRESS_GATE_TIMEOUT_SECONDS:-60}"
# Keep in sync with sandbox-firewall.sh / cmd/sandbox-egress-proxy.
LISTENERS="${SANDBOX_EGRESS_LISTENERS:-172.30.0.1:3130 172.30.0.1:3129 172.31.0.1:3130 172.31.0.1:3129}"
EGRESS_MODE_FILE="${EGRESS_MODE_FILE:-/etc/143/sandbox-egress/mode}"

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

# The proxy binds each gateway address itself, never a wildcard, so an
# unrelated service on 0.0.0.0:3130 doesn't count; where ss can see a
# socket's process (as root), it must be the proxy.
proxy_listening() {
  local listening want
  listening="$(ss -Hltnp 2>/dev/null | awk '$6 == "" || $6 ~ /"sandbox-egress/ { print $4 }')"
  for want in $LISTENERS; do
    if ! printf '%s\n' "$listening" | grep -qxF "$want"; then
      return 1
    fi
  done
}

if [ "$(egress_mode)" = off ]; then
  exit 0
fi

deadline=$((SECONDS + TIMEOUT_SECONDS))
until proxy_listening; do
  if [ "$SECONDS" -ge "$deadline" ]; then
    echo "ERROR: sandbox-egress-proxy isn't listening on both sandbox bridges after ${TIMEOUT_SECONDS}s; not starting the worker." >&2
    echo "  Inspect: docker logs 143-sandbox-egress-proxy-1" >&2
    exit 1
  fi
  sleep 1
done
echo "sandbox-egress-proxy is listening on both sandbox bridges."
