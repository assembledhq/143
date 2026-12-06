#!/usr/bin/env bash
set -euo pipefail

# Deploy to all nodes in the fleet.
# Usage: ./deploy-fleet.sh <ssh-key-path> [image-tag] [roles]
#
# Routine fleet deploys intentionally default to app+worker only. The app role
# is a hard barrier: its migrations and health checks must complete before any
# worker starts the new image. Deploying db/redis/logging recreates stateful or
# operator-facing services and should be an explicit maintenance action:
#   ./deploy/scripts/deploy-fleet.sh <ssh-key> [tag] all
#   ./deploy/scripts/deploy-fleet.sh <ssh-key> [tag] app,worker,redis
#   DEPLOY_JOBS=1 ./deploy/scripts/deploy-fleet.sh <ssh-key> [tag] app,worker
#   WORKER_DEPLOY_JOBS=2 ./deploy/scripts/deploy-fleet.sh <ssh-key> [tag] app,worker
#
# Fleet hosts are read from (in priority order):
#   1. FLEET_HOSTS env var             — comma-separated "role:IP" pairs
#   2. .env.production.enc (FLEET_HOSTS) — encrypted, decrypted via SOPS
#
# FLEET_HOSTS format:  app:10.0.0.2,worker:10.0.0.4,db:10.0.0.3,logging:10.0.0.6,redis:10.0.0.5,egress:10.0.0.7

SSH_KEY="$1"
TAG="${2:-latest}"
REQUESTED_ROLES="${3:-app,worker}"
DEPLOY_JOBS="${DEPLOY_JOBS:-4}"
WORKER_DEPLOY_JOBS="${WORKER_DEPLOY_JOBS:-1}"
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)"

valid_role() {
  case "$1" in
    app|worker|db|logging|redis|all) return 0 ;;
    *) return 1 ;;
  esac
}

validate_requested_roles() {
  if [ "$REQUESTED_ROLES" = "all" ]; then
    return 0
  fi
  local selected
  IFS=',' read -ra selected <<< "$REQUESTED_ROLES"
  for r in "${selected[@]}"; do
    if [ "$r" = "all" ]; then
      echo "ERROR: role 'all' cannot be combined with other roles. Use ROLES=all or list concrete roles." >&2
      exit 1
    fi
    if ! valid_role "$r"; then
      echo "ERROR: unknown deploy role '$r' in roles '$REQUESTED_ROLES'." >&2
      echo "Expected one of: app, worker, db, logging, redis, all." >&2
      exit 1
    fi
  done
}

should_deploy_role() {
  local role="$1"
  if [ "$REQUESTED_ROLES" = "all" ]; then
    return 0
  fi
  local selected
  IFS=',' read -ra selected <<< "$REQUESTED_ROLES"
  for r in "${selected[@]}"; do
    if [ "$r" = "$role" ]; then
      return 0
    fi
  done
  return 1
}

validate_requested_roles
if [ -n "${BINARY_ROLLBACK_GUARD_TAG:-}${BINARY_ROLLBACK_SCHEMA_VERSION:-}" ] && [ "$REQUESTED_ROLES" != app,worker ]; then
  echo "ERROR: binary rollback requires the app,worker fleet barrier; stateful roles are excluded." >&2
  exit 1
fi
if ! [[ "$DEPLOY_JOBS" =~ ^[1-9][0-9]*$ ]]; then
  echo "ERROR: DEPLOY_JOBS must be a positive integer, got '$DEPLOY_JOBS'." >&2
  exit 1
fi
case "$WORKER_DEPLOY_JOBS" in
  1|2) ;;
  *) echo "ERROR: WORKER_DEPLOY_JOBS must be 1 or 2." >&2; exit 1 ;;
esac
# Only the routine app/worker path may overlap blue/green worker rollouts.
if [ "$REQUESTED_ROLES" != app,worker ] || [ "${DEPLOY_MODE:-routine}" != routine ] ||
   [ -n "${BINARY_ROLLBACK_GUARD_TAG:-}${BINARY_ROLLBACK_SCHEMA_VERSION:-}" ] ||
   [ -n "${FORCE_DEPLOY_WITH_ACTIVE_SESSIONS:-}${FORCE_INTERRUPT_ACTIVE_RUNTIMES:-}" ]; then
  if [ "$WORKER_DEPLOY_JOBS" -eq 2 ]; then
    echo "Using one worker slot: parallel rollout requires routine app,worker deployment without rollback or force flags."
  fi
  WORKER_DEPLOY_JOBS=1
fi

# Resolve advisory admission from the same bundle as deploy.sh, before any
# host work. Only the inventory and four capacity settings are imported;
# nonempty caller values retain the same precedence as worker deployment.
fleet_config_required=0
if [ -z "${FLEET_HOSTS:-}" ]; then fleet_config_required=1; fi
if should_deploy_role worker && [ "${DEPLOY_MODE:-routine}" = routine ]; then
  for setting in WORKER_BLUE_GREEN_MIN_FREE_DISK_MB WORKER_BLUE_GREEN_MIN_FREE_INODES WORKER_BLUE_GREEN_PULL_DISK_BUDGET_MB WORKER_BLUE_GREEN_PULL_INODE_BUDGET; do
    if [ -z "${!setting:-}" ]; then fleet_config_required=1; fi
  done
fi
if [ "$fleet_config_required" = 1 ]; then
  SECRETS_DIR="$("$SCRIPT_DIR/resolve-secrets-dir.sh" "$PROJECT_DIR")"
  ENC_FILE="$SECRETS_DIR/.env.production.enc"
  if [ -f "$ENC_FILE" ]; then
    if ! fleet_config="$(sops --decrypt --input-type dotenv --output-type dotenv "$ENC_FILE" 2>/dev/null)"; then
      echo "ERROR: fleet configuration unavailable; no fleet deployment was started." >&2
      exit 1
    fi
    while IFS= read -r line; do
      case "$line" in
        FLEET_HOSTS=*|WORKER_BLUE_GREEN_MIN_FREE_DISK_MB=*|WORKER_BLUE_GREEN_MIN_FREE_INODES=*|WORKER_BLUE_GREEN_PULL_DISK_BUDGET_MB=*|WORKER_BLUE_GREEN_PULL_INODE_BUDGET=*)
          key="${line%%=*}"
          if [ -z "${!key:-}" ]; then export "$key=${line#*=}"; fi
          ;;
      esac
    done <<< "$fleet_config"
    unset fleet_config line key
  fi
fi

if [ -z "${FLEET_HOSTS:-}" ]; then
  echo "ERROR: FLEET_HOSTS is not set."
  echo "Set FLEET_HOSTS env var or add it to .env.production.enc"
  exit 1
fi

echo "Reading fleet from FLEET_HOSTS..."
echo "Deploying roles: $REQUESTED_ROLES"
echo "Workers deploy as one completed canary followed by up to $WORKER_DEPLOY_JOBS concurrent hosts; maintenance fan-out is bounded by $DEPLOY_JOBS."
# DEPLOY_FLEET_LOG_DIR pins private diagnostics for operator inspection.
# Public CI must not print or upload raw production logs or host inventories.
# A pinned dir can outlive a run (local use, non-ephemeral machines), so
# clear generated state from prior runs: stale .failed markers would dump a
# previous run's failures, and stale host-*.targets files are appended to,
# which would double up deploy targets.
if [ -n "${DEPLOY_FLEET_LOG_DIR:-}" ]; then
  LOG_DIR="$DEPLOY_FLEET_LOG_DIR"
  mkdir -p "$LOG_DIR"
  rm -f "$LOG_DIR"/*.log "$LOG_DIR"/*.log.failed "$LOG_DIR"/host-*.targets
else
  LOG_DIR="$(mktemp -d /tmp/deploy-fleet.XXXXXX)"
fi
APP_TARGETS=()
REGISTRY_TARGETS=()
POST_APP_HOSTS=()
POST_APP_GROUP_FILES=()
TARGET_COUNT=0
IFS=',' read -ra ENTRIES <<< "$FLEET_HOSTS"
for entry in "${ENTRIES[@]}"; do
  ROLE="${entry%%:*}"
  IP="${entry#*:}"
  if [ "$ROLE" = "egress" ]; then
    echo "Skipping egress@$IP (static egress gateways are managed by make provision-egress)."
    continue
  fi
  if ! should_deploy_role "$ROLE"; then
    echo "Skipping $ROLE@$IP (not in requested roles: $REQUESTED_ROLES)."
    continue
  fi
  case "$ROLE" in
    app|worker) REGISTRY_TARGETS+=("$ROLE:$IP") ;;
  esac
  if [ "$ROLE" = "app" ]; then
    APP_TARGETS+=("$ROLE:$IP")
    TARGET_COUNT=$((TARGET_COUNT + 1))
    continue
  fi
  group_file=""
  for i in "${!POST_APP_HOSTS[@]}"; do
    if [ "${POST_APP_HOSTS[$i]}" = "$IP" ]; then
      group_file="${POST_APP_GROUP_FILES[$i]}"
      break
    fi
  done
  if [ -z "$group_file" ]; then
    safe_host="${IP//[^A-Za-z0-9_.-]/_}"
    group_file="$LOG_DIR/host-$safe_host.post-app.targets"
    POST_APP_HOSTS+=("$IP")
    POST_APP_GROUP_FILES+=("$group_file")
  fi
  printf '%s:%s\n' "$ROLE" "$IP" >> "$group_file"
  TARGET_COUNT=$((TARGET_COUNT + 1))
done

if [ "$TARGET_COUNT" -eq 0 ]; then
  echo "ERROR: No fleet hosts matched requested roles: $REQUESTED_ROLES." >&2
  exit 1
fi
if should_deploy_role app && [ "${#APP_TARGETS[@]}" -eq 0 ]; then
  echo "ERROR: The app role was requested, but no app host exists in FLEET_HOSTS; refusing to deploy post-app nodes without the migration barrier." >&2
  exit 1
fi

deploy_one() {
  local target="$1"
  local role="${target%%:*}"
  local ip="${target#*:}"
  local safe_name="${role}-${ip//[^A-Za-z0-9_.-]/_}"
  local log="$LOG_DIR/$safe_name.log"

  echo "--- Deploying $role to $ip (log: $log) ---"
  # A fleet success is a completed worker rollover, never a detached launch.
  # Clear even an inherited detach=1 (or detach=0, historically nonempty).
  local detach="${WORKER_DEPLOY_DETACH:-}"
  if [ "$role" = "worker" ]; then
    detach=""
  fi
  if WORKER_DEPLOY_DETACH="$detach" "$SCRIPT_DIR/deploy.sh" "$role" "$ip" "$SSH_KEY" "$TAG" >"$log" 2>&1; then
    echo "--- OK: $role@$ip ---"
  else
    echo "--- FAILED: $role@$ip (log tail printed after all deploys finish) ---" >&2
    touch "$log.failed"
    return 1
  fi
}

# Print the tail of every failed host's log after the parallel fan-out
# finishes. Dumping from the parent (not deploy_one) keeps concurrent
# failures from interleaving their logs. On GitHub Actions each log is
# wrapped in a collapsible ::group:: and also appended to the job summary.
DEPLOY_FAIL_LOG_LINES="${DEPLOY_FAIL_LOG_LINES:-200}"
dump_failed_logs() {
  local marker failed_log name resume_token
  for marker in "$LOG_DIR"/*.log.failed; do
    [ -e "$marker" ] || continue
    failed_log="${marker%.failed}"
    name="$(basename "$failed_log" .log)"
    echo ""
    if [ -n "${GITHUB_ACTIONS:-}" ]; then
      echo "::group::FAILED $name — last $DEPLOY_FAIL_LOG_LINES log lines"
      # Dumped content is remote host output; stop the runner from
      # interpreting any ::-prefixed log lines as workflow commands.
      resume_token="deploy-log-$$-$RANDOM"
      echo "::stop-commands::$resume_token"
    else
      echo "===== FAILED $name — last $DEPLOY_FAIL_LOG_LINES log lines (full log: $failed_log) ====="
    fi
    tail -n "$DEPLOY_FAIL_LOG_LINES" "$failed_log"
    if [ -n "${GITHUB_ACTIONS:-}" ]; then
      echo "::$resume_token::"
      echo "::endgroup::"
    fi
  done
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    {
      echo "## Deploy failures"
      for marker in "$LOG_DIR"/*.log.failed; do
        [ -e "$marker" ] || continue
        failed_log="${marker%.failed}"
        name="$(basename "$failed_log" .log)"
        echo "<details><summary><code>$name</code> — last $DEPLOY_FAIL_LOG_LINES log lines</summary>"
        echo ""
        echo '```'
        tail -n "$DEPLOY_FAIL_LOG_LINES" "$failed_log"
        echo '```'
        echo "</details>"
      done
    } >> "$GITHUB_STEP_SUMMARY"
  fi
}

deploy_group() {
  local group_file="$1"
  local target
  while IFS= read -r target; do
    [ -n "$target" ] || continue
    deploy_one "$target" || return 1
  done < "$group_file"
}

export -f deploy_one
export -f deploy_group
export SCRIPT_DIR SSH_KEY TAG LOG_DIR

# The reserved exit codes are consumed by the public Actions workflow. The
# probe runs over SSH without logging in to Docker or writing to the host.
if [ "${DEPLOY_GHCR_REQUIRED:-}" = 1 ] || [ -n "${DEPLOY_GHCR_TOKEN:-}" ]; then
  if ! [[ "$TAG" =~ ^[0-9a-f]{40}$ ]] || [ -z "${DEPLOY_GHCR_USERNAME:-}" ] || [ -z "${DEPLOY_GHCR_TOKEN:-}" ]; then
    echo "ERROR: release preflight requires a full SHA and a registry credential." >&2
    exit 40
  fi
  for target in "${REGISTRY_TARGETS[@]}"; do
    role="${target%%:*}"
    host="${target#*:}"
    registry_log="$LOG_DIR/registry-$role-${host//[^A-Za-z0-9_.-]/_}.log"
    registry_check=(bash "$SCRIPT_DIR/deploy-ghcr-check.sh" "$role" "$host" "$SSH_KEY" "$TAG")
    registry_status=0
    "${registry_check[@]}" >"$registry_log" 2>&1 || registry_status=$?
    if [ "$registry_status" -eq 43 ]; then
      sleep 1
      registry_status=0
      "${registry_check[@]}" >>"$registry_log" 2>&1 || registry_status=$?
    fi
    if [ "$registry_status" -eq 0 ]; then continue; fi
    echo "ERROR: release manifest check failed; see private log $registry_log." >&2
    case "$registry_status" in
      40|41|42|43) exit "$registry_status" ;;
      *) exit 43 ;;
    esac
  done
fi

# Reject predictable worker blockers before the app migration/deployment barrier.
# This is advisory admission, not a capacity reservation; locked per-host gates
# remain authoritative immediately before host mutation and image pulls. A host
# that is only short of disk collects old worker generations and unreferenced
# images once under its rollout lock before it can block the fleet; what was
# reclaimed is written to the private admission log.
if [ "${DEPLOY_MODE:-routine}" = routine ]; then
  for group_file in "${POST_APP_GROUP_FILES[@]}"; do
    while IFS= read -r target; do
      [ "${target%%:*}" = worker ] || continue
      worker_host="${target#*:}"
      admission_log="$LOG_DIR/worker-${worker_host//[^A-Za-z0-9_.-]/_}-admission.log"
      if ! WORKER_ADMISSION_RECLAIM=1 bash "$SCRIPT_DIR/deploy-worker-admission.sh" "$worker_host" "$SSH_KEY" "$TAG" >"$admission_log" 2>&1; then
        echo "ERROR: worker admission failed; no fleet deployment was started. Inspect private admission logs." >&2
        if [ "${DEPLOY_GHCR_REQUIRED:-}" = 1 ]; then exit 44; fi
        exit 1
      fi
    done < "$group_file"
  done
fi

if [ "${#APP_TARGETS[@]}" -gt 0 ]; then
  echo "Deploying ${#APP_TARGETS[@]} app node(s) serially before the worker fleet (logs: $LOG_DIR)."
  for target in "${APP_TARGETS[@]}"; do
    if ! deploy_one "$target"; then
      dump_failed_logs
      echo "FAILED: app deployment or database migrations failed; worker deployment was not started." >&2
      exit 1
    fi
  done
  echo "App deployment barrier passed; database migrations and app health checks succeeded."
fi

WORKER_GROUP_FILES=()
MAINTENANCE_GROUP_FILES=()
for group_file in "${POST_APP_GROUP_FILES[@]}"; do
  if grep -q '^worker:' "$group_file"; then
    WORKER_GROUP_FILES+=("$group_file")
  else
    MAINTENANCE_GROUP_FILES+=("$group_file")
  fi
done

# Preserve each host group and join every started rollout. Refill whichever
# slot frees first. Poll child liveness for Bash versions without wait -n.
deploy_remaining_workers() {
  local next=1 active=0 failed=0 interrupted=0 slot pid live_pids
  local -a pids=()
  # Keep the original foreground signal behavior for manual serial deploys.
  if [ "$WORKER_DEPLOY_JOBS" -eq 1 ]; then
    for ((next = 1; next < ${#WORKER_GROUP_FILES[@]}; next++)); do
      deploy_group "${WORKER_GROUP_FILES[$next]}" || return 1
    done
    return 0
  fi

  # An interrupt closes admission, but already-started rollouts must finish
  # under the fleet lock. Killing a host mid-retirement can leave it latched.
  trap 'if [ "$interrupted" -eq 0 ]; then interrupted=130; fi' INT
  trap 'if [ "$interrupted" -eq 0 ]; then interrupted=143; fi' TERM
  while [ "$active" -gt 0 ] || { [ "$interrupted" -eq 0 ] && [ "$failed" -eq 0 ] && [ "$next" -lt "${#WORKER_GROUP_FILES[@]}" ]; }; do
    # Check Bash's job table so a reused PID cannot keep a completed slot busy.
    live_pids="$(jobs -pr; jobs -ps)"
    for slot in "${!pids[@]}"; do
      pid="${pids[$slot]}"
      case $'\n'"$live_pids"$'\n' in
        *$'\n'"$pid"$'\n'*) continue ;;
      esac
      if ! wait "$pid"; then
        failed=1
      fi
      unset 'pids[slot]'
      active=$((active - 1))
    done
    for ((slot = 0; slot < WORKER_DEPLOY_JOBS; slot++)); do
      [ "$interrupted" -eq 0 ] && [ "$failed" -eq 0 ] && [ "$next" -lt "${#WORKER_GROUP_FILES[@]}" ] || break
      [ -z "${pids[$slot]:-}" ] || continue
      # A host can fail between reaping and admission. Its failure marker
      # becomes visible before the child exits.
      if compgen -G "$LOG_DIR/*.log.failed" >/dev/null; then
        failed=1
        break
      fi
      [ "$interrupted" -eq 0 ] || break
      deploy_group "${WORKER_GROUP_FILES[$next]}" &
      pids[$slot]=$!
      active=$((active + 1))
      next=$((next + 1))
    done
    if [ "$active" -gt 0 ]; then
      sleep 1
    fi
  done
  trap - INT TERM
  if [ "$interrupted" -ne 0 ]; then
    return "$interrupted"
  fi
  return "$failed"
}

if [ -n "${WORKER_GROUP_FILES[0]:-}" ]; then
  echo "Deploying worker canary; remaining worker hosts are held."
  if ! deploy_group "${WORKER_GROUP_FILES[0]}"; then
    dump_failed_logs
    echo "FAILED: worker rollout incomplete; remaining worker hosts were not started. See logs in $LOG_DIR." >&2
    exit 1
  fi
  echo "Worker canary completed; advancing up to $WORKER_DEPLOY_JOBS worker hosts at a time."
  if deploy_remaining_workers; then
    :
  else
    rollout_status=$?
    dump_failed_logs
    if [ "$rollout_status" -ge 128 ]; then
      echo "Interrupted worker rollout; joined all started hosts. See logs in $LOG_DIR." >&2
    else
      echo "FAILED: worker rollout incomplete; joined all started hosts. See logs in $LOG_DIR." >&2
    fi
    exit "$rollout_status"
  fi
fi

if [ "${#MAINTENANCE_GROUP_FILES[@]}" -gt 0 ]; then
  echo "Deploying ${#MAINTENANCE_GROUP_FILES[@]} post-app node(s), $DEPLOY_JOBS at a time (logs: $LOG_DIR)."
  if ! printf '%s\n' "${MAINTENANCE_GROUP_FILES[@]}" | xargs -n1 -P "$DEPLOY_JOBS" bash -c 'deploy_group "$1"' deploy-group; then
    dump_failed_logs
    echo "FAILED: one or more deploys failed; see logs in $LOG_DIR." >&2
    exit 1
  fi
fi

echo "Fleet deployment complete."
