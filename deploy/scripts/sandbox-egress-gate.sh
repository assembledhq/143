#!/usr/bin/env bash
# sandbox-egress-gate.sh — run before a worker starts (VIR-259): by every
# worker deploy (routine and maintenance, after any support-service
# recreation), fresh provisioning (provision.sh) and cloud-init.
#
#  1. Wait (bounded) until the proxy listens on both sandbox bridges. With the
#     egress redirect active, sandboxes have no web egress without it, so a
#     worker must not start on a host where it failed to come up (for example
#     on a malformed operator allowlist).
#  2. If host reconciliation deferred the static-egress probe (the proxy
#     wasn't listening, or a maintenance deploy was about to replace it),
#     re-run reconciliation so the probe goes through the running proxy, and
#     fail unless it ran and the capability file is published, so the worker
#     can admit static-egress work.
#
# With sandbox egress off (no proxy in the path) and nothing deferred, there
# is nothing to check.
#
# Runs as root, or as the deploy user with sudo for reconciliation.
# DEPLOY_MODE (routine|maintenance) is handed to reconciliation like
# deploy.sh does; unset means reconciliation's own default.
#
# RECONCILE_WORKER_HOST names the reconciliation command (fleet workers:
# reconcile-worker-host.sh; make single-node-up: the checkout's
# prepare-single-node.sh, which knows its own paths and networks), and
# SANDBOX_EGRESS_GATE_RECONCILE_ENV lists variables to hand it through sudo,
# which drops the environment (file locations only, never secret values).
# SANDBOX_EGRESS_GATE_SUDO is the sudo command (default: sudo -n).

set -euo pipefail

TIMEOUT_SECONDS="${SANDBOX_EGRESS_GATE_TIMEOUT_SECONDS:-60}"
PROBE_DEFERRED_MARKER="${STATIC_EGRESS_PROBE_DEFERRED_MARKER:-/run/143/static-egress-probe-deferred}"
CAPABILITY_FILE="${STATIC_EGRESS_CAPABILITY_FILE:-/etc/143/static-egress-capable}"
RECONCILE="${RECONCILE_WORKER_HOST:-/opt/143/deploy/scripts/reconcile-worker-host.sh}"
DEPLOY_MODE_FILE="${DEPLOY_MODE_FILE:-/opt/143/.deploy-mode}"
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

# --mode: print the host's egress mode (off, log or enforce) and exit, so
# deploy.sh reads it the same way without its own copy of the parsing.
if [ "${1:-}" = --mode ]; then
  egress_mode
  exit 0
fi

# --check-ports: fail if another listener would keep the proxy from binding
# its gateway addresses (a wildcard socket on a proxy port does on Linux),
# so a deploy can find out before it drains the worker. Sockets on the exact
# gateway addresses are the running proxy's own, unless the caller says the
# proxy isn't running (SANDBOX_EGRESS_PROXY_RUNNING=0).
if [ "${1:-}" = --check-ports ]; then
  ports="$(for want in $LISTENERS; do echo "${want##*:}"; done | sort -u | paste -sd'|' -)"
  pattern="^(0\.0\.0\.0|\*|\[::\]|\[::ffff:0\.0\.0\.0\]):(${ports})$"
  if [ "${SANDBOX_EGRESS_PROXY_RUNNING:-1}" = 0 ]; then
    pattern="$pattern|^($(printf '%s\n' $LISTENERS | sed 's/\./\\./g' | paste -sd'|' -))$"
  fi
  conflicts="$(ss -Hltn 2>/dev/null | awk '{print $4}' | grep -E "$pattern" || true)"
  if [ -n "$conflicts" ]; then
    echo "ERROR: other listeners hold sandbox-egress-proxy's ports on every address, so it couldn't bind its sandbox bridge gateways:" >&2
    printf '  %s\n' $conflicts >&2
    exit 1
  fi
  exit 0
fi

# The deploy's request to defer the proxy-dependent probe has done its job:
# any deferred probe runs below, through the running proxy.
rm -f "${STATIC_EGRESS_PROBE_DEFER_REQUEST:-/opt/143/.static-egress-probe-defer}"

mode="$(egress_mode)"
if [ "$mode" = off ] && [ ! -e "$PROBE_DEFERRED_MARKER" ]; then
  exit 0
fi

# With egress off nothing goes through the proxy (it may not even run), and
# a pending static-egress probe takes the direct route.
if [ "$mode" != off ]; then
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
fi

if [ ! -e "$PROBE_DEFERRED_MARKER" ]; then
  exit 0 # no deferred static-egress probe
fi

echo "Re-running worker host reconciliation to probe static egress through sandbox-egress-proxy..."
if [ -n "${DEPLOY_MODE:-}" ]; then
  # sudo drops the environment; reconciliation reads the mode from here.
  printf '%s %s\n' "$DEPLOY_MODE" "$(date +%s)" > "$DEPLOY_MODE_FILE"
fi
cleanup() {
  if [ -n "${DEPLOY_MODE:-}" ]; then
    rm -f "$DEPLOY_MODE_FILE"
  fi
}
trap cleanup EXIT
sudo_cmd=()
if [ "$(id -u)" -ne 0 ]; then
  # Non-interactive for deploys; make single-node-up lets sudo prompt.
  read -r -a sudo_cmd <<< "${SANDBOX_EGRESS_GATE_SUDO:-sudo -n}"
fi
reconcile_env=()
for var in ${SANDBOX_EGRESS_GATE_RECONCILE_ENV:-}; do
  if [[ "$var" =~ ^[A-Z_][A-Z0-9_]*$ ]] && [ -n "${!var:-}" ]; then
    reconcile_env+=("$var=${!var}")
  fi
done
# Fleet workers' sudoers grant covers the reconciler command itself, so wrap
# it in env only when there is something to hand over (single-node).
reconcile_cmd=("$RECONCILE" 143-sandbox)
if [ "${#reconcile_env[@]}" -gt 0 ]; then
  reconcile_cmd=(env "${reconcile_env[@]}" "${reconcile_cmd[@]}")
fi
if ! "${sudo_cmd[@]}" "${reconcile_cmd[@]}"; then
  echo "ERROR: the static-egress probe through sandbox-egress-proxy failed; not starting the worker." >&2
  exit 1
fi
if [ -e "$PROBE_DEFERRED_MARKER" ] || [ ! -e "$CAPABILITY_FILE" ]; then
  echo "ERROR: the static-egress probe didn't run through sandbox-egress-proxy; the capability isn't published. Not starting the worker." >&2
  exit 1
fi
echo "Static egress verified through sandbox-egress-proxy."
