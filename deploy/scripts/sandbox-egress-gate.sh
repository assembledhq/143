#!/usr/bin/env bash
# sandbox-egress-gate.sh — run after sandbox-egress-proxy (re)starts and
# before a worker starts (VIR-259). Used by maintenance deploys (deploy.sh),
# fresh provisioning (provision.sh) and cloud-init.
#
#  1. Wait (bounded) until the proxy listens on both sandbox bridges. With the
#     egress redirect active, sandboxes have no web egress without it, so a
#     worker must not start on a host where it failed to come up (for example
#     on a malformed operator allowlist).
#  2. On a static-egress worker, re-run host reconciliation so the
#     static-egress probe goes through this proxy: host reconciliation ran
#     before the proxy (re)started, so it probed through the old one or
#     deferred the probe. Fail unless the probe ran and the capability file
#     is published, so the worker can admit static-egress work.
#
# Runs as root, or as the deploy user with sudo for reconciliation.
# DEPLOY_MODE (routine|maintenance) is handed to reconciliation like
# deploy.sh does; unset means reconciliation's own default.

set -euo pipefail

TIMEOUT_SECONDS="${SANDBOX_EGRESS_GATE_TIMEOUT_SECONDS:-60}"
PROBE_DEFERRED_MARKER="${STATIC_EGRESS_PROBE_DEFERRED_MARKER:-/run/143/static-egress-probe-deferred}"
CAPABILITY_FILE="${STATIC_EGRESS_CAPABILITY_FILE:-/etc/143/static-egress-capable}"
RECONCILE="${RECONCILE_WORKER_HOST:-/opt/143/deploy/scripts/reconcile-worker-host.sh}"
DEPLOY_MODE_FILE="${DEPLOY_MODE_FILE:-/opt/143/.deploy-mode}"
# Keep in sync with sandbox-firewall.sh / cmd/sandbox-egress-proxy.
LISTENERS="${SANDBOX_EGRESS_LISTENERS:-172.30.0.1:3130 172.30.0.1:3129 172.31.0.1:3130 172.31.0.1:3129}"

proxy_listening() {
  local listening want
  listening="$(ss -Hltn 2>/dev/null | awk '{print $4}')"
  for want in $LISTENERS; do
    if ! printf '%s\n' "$listening" | grep -qxE "(${want%:*}|0\.0\.0\.0|\*):${want##*:}"; then
      return 1
    fi
  done
}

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

# The deploy's request to defer the proxy-dependent probe has done its job:
# the probe runs now (below), through this proxy.
rm -f "${STATIC_EGRESS_PROBE_DEFER_REQUEST:-/opt/143/.static-egress-probe-defer}"

if [ ! -e "$PROBE_DEFERRED_MARKER" ] && [ ! -e "$CAPABILITY_FILE" ]; then
  exit 0 # not a static-egress worker
fi

echo "Re-running worker host reconciliation to probe static egress through sandbox-egress-proxy..."
if [ -n "${DEPLOY_MODE:-}" ]; then
  # sudo drops the environment; reconciliation reads the mode from here.
  printf '%s %s\n' "$DEPLOY_MODE" "$(date +%s)" > "$DEPLOY_MODE_FILE"
fi
cleanup() { [ -n "${DEPLOY_MODE:-}" ] && rm -f "$DEPLOY_MODE_FILE"; }
trap cleanup EXIT
sudo_cmd=()
if [ "$(id -u)" -ne 0 ]; then
  sudo_cmd=(sudo -n)
fi
if ! "${sudo_cmd[@]}" "$RECONCILE" 143-sandbox; then
  echo "ERROR: the static-egress probe through sandbox-egress-proxy failed; not starting the worker." >&2
  exit 1
fi
if [ -e "$PROBE_DEFERRED_MARKER" ] || [ ! -e "$CAPABILITY_FILE" ]; then
  echo "ERROR: the static-egress probe didn't run through sandbox-egress-proxy; the capability isn't published. Not starting the worker." >&2
  exit 1
fi
echo "Static egress verified through sandbox-egress-proxy."
