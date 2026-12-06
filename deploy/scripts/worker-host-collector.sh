#!/usr/bin/env bash
set -euo pipefail
# Worker host disk collection: stopped worker generations and unreferenced
# 143 server/sandbox images.
#
# Callers must hold the worker rollout lock so collection never races a
# rollout. Every removal is a plain `docker container rm` or
# `docker image rm`; Docker itself refuses to delete a running container or an
# image that any container, running or stopped, still uses. Generic
# `docker image prune -a` is never used because it ignores the protections
# below.
#
# These functions are injected into remote shells with `declare -f`, so they
# must stay self-contained, read nothing from stdin, and write diagnostics to
# stderr only.

worker_collector_positive_int() {
  [[ "${1:-}" =~ ^[1-9][0-9]{0,8}$ ]]
}

# worker_host_collector_definitions prints every collector function for
# injection into a remote shell.
worker_host_collector_definitions() {
  declare -f worker_collector_positive_int worker_collect_stopped_generations worker_collector_retained_refs \
    worker_collector_worker_refs worker_collector_receipt_shas worker_collect_images worker_host_collect \
    worker_disk_capacity_reclaim
}

# worker_collect_stopped_generations keeps the newest N stopped worker
# generations plus any that stopped within the maximum age, and removes the
# rest. A stopped generation is not the rollout record: each completed
# attempt's receipt stays under .worker-rollout-receipts/<attempt>,
# worker_deploy_events records each generation's drain with its build SHA, and
# Vector ships container logs as they are written. Containers whose stop time
# cannot be read are always kept.
worker_collect_stopped_generations() {
  local keep="${WORKER_COLLECTOR_KEEP_GENERATIONS:-3}" max_age_hours="${WORKER_COLLECTOR_GENERATION_MAX_AGE_HOURS:-168}"
  local deadline_seconds="${WORKER_COLLECTOR_DEADLINE_SECONDS:-900}" deadline ids now inspected victims cid removed=0 failed=0
  if ! worker_collector_positive_int "$keep" || ! worker_collector_positive_int "$max_age_hours" ||
     ! worker_collector_positive_int "$deadline_seconds"; then
    echo "WARNING: invalid stopped worker generation retention settings; keeping every stopped generation." >&2
    return 1
  fi
  deadline=$((SECONDS + deadline_seconds))
  if ! ids="$(timeout --foreground 60s docker ps -aq --no-trunc --filter label=com.docker.compose.service=worker --filter status=exited </dev/null)"; then
    echo "WARNING: could not list stopped worker generations; keeping every stopped generation." >&2
    return 1
  fi
  if [ -z "$ids" ]; then
    echo "Stopped worker generations: none to collect." >&2
    return 0
  fi
  if ! now="$(date +%s)" || ! [[ "$now" =~ ^[1-9][0-9]{0,11}$ ]]; then
    echo "WARNING: clock unavailable; keeping every stopped worker generation." >&2
    return 1
  fi
  # Rank generations with a known stop time, newest first. A generation whose
  # stop time cannot be read is never ranked and never removed.
  # shellcheck disable=SC2086 # container IDs are split into separate arguments
  if ! inspected="$(timeout --foreground 60s docker container inspect $ids </dev/null)" ||
     ! victims="$(printf '%s\n' "$inspected" | jq -r --argjson now "$now" --argjson keep "$keep" --argjson max_age "$((max_age_hours * 3600))" '
        def stopped_at: (. // "") | sub("\\.[0-9]+"; "") | (try fromdateiso8601 catch null)
                        | if type == "number" and . > 0 then . else null end;
        [ .[]
          | select(.State.Status == "exited" and .State.Running == false
                   and (.Config.Labels // {})["com.docker.compose.service"] == "worker"
                   and (.Id | test("^[0-9a-f]{64}$")))
          | {id: .Id, stopped: (.State.FinishedAt | stopped_at)}
          | select(.stopped != null) ]
        | sort_by(.stopped) | reverse
        | .[$keep:][]
        | select(($now - .stopped) >= $max_age)
        | .id')"; then
    echo "WARNING: could not inspect stopped worker generations; keeping every stopped generation." >&2
    return 1
  fi
  for cid in $victims; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "WARNING: collector deadline reached; remaining stopped generations were kept." >&2
      break
    fi
    if timeout --foreground 120s docker container rm "$cid" </dev/null >/dev/null; then
      removed=$((removed + 1))
    else
      failed=$((failed + 1))
    fi
  done
  echo "Stopped worker generations: removed $removed older than ${max_age_hours}h beyond the newest $keep; $failed could not be removed." >&2
  [ "$failed" -eq 0 ]
}

# worker_collector_retained_refs prints the worker_image_retention references
# as a JSON array, read through the newest running worker's own deploy-control
# binary. Any failure means "retention unknown".
worker_collector_retained_refs() {
  local cid output
  if ! cid="$(timeout --foreground 30s docker ps -q --no-trunc --filter label=com.docker.compose.service=worker --filter status=running </dev/null)"; then
    echo "WARNING: could not find a running worker to read image retention." >&2
    return 1
  fi
  cid="${cid%%$'\n'*}"
  if ! [[ "$cid" =~ ^[0-9a-f]{64}$ ]]; then
    echo "WARNING: no running worker can read image retention." >&2
    return 1
  fi
  if ! output="$(timeout --foreground 90s docker exec "$cid" /docker-entrypoint.sh /bin/worker-deployctl retained-images --json </dev/null)"; then
    echo "WARNING: the running worker could not read image retention (it may predate retained-images)." >&2
    return 1
  fi
  if ! printf '%s\n' "$output" | jq -s -ce '
      if length == 1 and (.[0] | type == "object" and (.protected_images | type == "array")
                          and all(.protected_images[]; type == "string"))
      then .[0].protected_images else error("unexpected retained-images output") end' 2>/dev/null; then
    echo "WARNING: image retention output was not understood." >&2
    return 1
  fi
}

# worker_collector_worker_refs prints the server image and the configured
# sandbox and executor images of every worker generation on the host, running
# or stopped. A live generation's sandbox image often has no container, so a
# container reference alone would not protect it.
worker_collector_worker_refs() {
  local ids
  if ! ids="$(timeout --foreground 60s docker ps -aq --no-trunc --filter label=com.docker.compose.service=worker </dev/null)"; then
    return 1
  fi
  [ -n "$ids" ] || return 0
  # shellcheck disable=SC2086 # container IDs are split into separate arguments
  timeout --foreground 60s docker container inspect $ids </dev/null | jq -r '
    .[] | .Config.Image,
      ((.Config.Env // [])[] | select(startswith("SANDBOX_IMAGE=") or startswith("SESSION_EXECUTOR_IMAGE=")) | sub("^[A-Z_]+="; ""))'
}

# worker_collector_receipt_shas prints the distinct build SHAs of the newest
# completed worker rollouts. These are the host's rollback targets. Attempt
# names start with a UTC timestamp, so reverse lexical order is newest first.
worker_collector_receipt_shas() {
  local root="$1" keep="${WORKER_COLLECTOR_KEEP_RECEIPT_BUILDS:-3}" receipts="$1/.worker-rollout-receipts" listing dir sha seen=" " count=0
  if ! worker_collector_positive_int "$keep"; then
    echo "WARNING: invalid rollback build retention setting." >&2
    return 1
  fi
  [ -d "$receipts" ] || return 0
  if ! listing="$(find "$receipts" -mindepth 1 -maxdepth 1 -type d -name 'worker-*' | LC_ALL=C sort -r)"; then
    echo "WARNING: could not read rollout receipts under $root." >&2
    return 1
  fi
  while IFS= read -r dir; do
    [ -n "$dir" ] && [ -f "$dir/build-sha" ] || continue
    sha="$(head -c 41 "$dir/build-sha" | tr -d '[:space:]')" || continue
    [[ "$sha" =~ ^[0-9a-f]{40}$ ]] || continue
    case "$seen" in *" $sha "*) continue ;; esac
    seen+="$sha "
    printf '%s\n' "$sha"
    count=$((count + 1))
    [ "$count" -lt "$keep" ] || break
  done <<< "$listing"
}

# worker_collect_images removes ghcr.io/assembledhq/143-server and
# 143-sandbox images that nothing protects, by image ID and without force.
# Protected: the target IMAGE_TAG, BINARY_ROLLBACK_GUARD_TAG, every worker
# generation's configured images, the newest receipt builds, and
# worker_image_retention. An image is a candidate only if all of its tags are
# full build SHAs in those two repositories, or it is digest-only there; any
# other reference (latest, another repository) keeps it. If any protection
# source cannot be read, no image is removed.
worker_collect_images() {
  local root="${1:-/opt/143}" deadline_seconds="${WORKER_COLLECTOR_DEADLINE_SECONDS:-900}"
  local retained worker_refs receipt_shas protected ids inspected candidates id size refs deadline removed=0 kept=0 bytes=0
  if ! worker_collector_positive_int "$deadline_seconds"; then
    echo "WARNING: invalid collector deadline; no images were removed." >&2
    return 1
  fi
  deadline=$((SECONDS + deadline_seconds))
  if ! retained="$(worker_collector_retained_refs)"; then
    echo "WARNING: worker image retention is unknown; no images were removed." >&2
    return 1
  fi
  if ! worker_refs="$(worker_collector_worker_refs)"; then
    echo "WARNING: could not read worker generation images; no images were removed." >&2
    return 1
  fi
  if ! receipt_shas="$(worker_collector_receipt_shas "$root")"; then
    echo "WARNING: could not read rollback builds; no images were removed." >&2
    return 1
  fi
  if ! protected="$(jq -n -c --argjson retained "$retained" --arg workers "$worker_refs" --arg receipts "$receipt_shas" \
      --arg current "${IMAGE_TAG:-}" --arg guard "${BINARY_ROLLBACK_GUARD_TAG:-}" '
      ($retained + ($workers | split("\n")) | map(select(length > 0)) | unique) as $refs
      | {refs: $refs,
         shas: ([$current, $guard] + ($receipts | split("\n"))
                + [$refs[] | capture(":(?<t>[0-9a-f]{40})$").t]
                | map(select(length > 0)) | unique)}')"; then
    echo "WARNING: could not assemble protected images; no images were removed." >&2
    return 1
  fi
  if ! ids="$(timeout --foreground 60s docker image ls -q --no-trunc </dev/null)"; then
    echo "WARNING: could not list images; no images were removed." >&2
    return 1
  fi
  ids="$(printf '%s\n' "$ids" | LC_ALL=C sort -u)"
  if [ -z "$ids" ]; then
    echo "Worker images: none to collect." >&2
    return 0
  fi
  # shellcheck disable=SC2086 # image IDs are split into separate arguments
  if ! inspected="$(timeout --foreground 60s docker image inspect $ids </dev/null)" ||
     ! candidates="$(printf '%s\n' "$inspected" | jq -r --argjson p "$protected" '
        def repos: ["ghcr.io/assembledhq/143-server", "ghcr.io/assembledhq/143-sandbox"];
        def tag_repo: sub(":[^:/]*$"; "");
        def tag_name: (capture(":(?<t>[^:/]*)$").t) // "";
        def digest_repo: sub("@.*$"; "");
        .[]
        | (.RepoTags // []) as $tags | (.RepoDigests // []) as $digests
        | select((.Id | test("^sha256:[0-9a-f]{64}$")) and (($tags + $digests) | length) > 0)
        | select(all($tags[]; (tag_repo | IN(repos[])) and (tag_name | test("^[0-9a-f]{40}$"))))
        | select(all($digests[]; digest_repo | IN(repos[])))
        | select(any(($tags + $digests)[]; IN($p.refs[])) | not)
        | select(any($tags[]; tag_name | IN($p.shas[])) | not)
        | [.Id, (.Size // 0 | tostring), (($tags + $digests) | join(","))] | @tsv')"; then
    echo "WARNING: could not classify images; no images were removed." >&2
    return 1
  fi
  while IFS=$'\t' read -r id size refs; do
    [ -n "$id" ] || continue
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "WARNING: collector deadline reached; remaining images were kept." >&2
      break
    fi
    if timeout --foreground 120s docker image rm "$id" </dev/null >/dev/null 2>&1; then
      removed=$((removed + 1))
      if [[ "$size" =~ ^[0-9]{1,15}$ ]]; then bytes=$((bytes + size)); fi
      echo "Removed unreferenced worker image $refs" >&2
    else
      # Docker refuses images still used by a container. That is the
      # intended backstop, not a collector failure.
      kept=$((kept + 1))
    fi
  done <<< "$candidates"
  echo "Worker images: removed $removed (about $((bytes / 1048576)) MiB before shared layers); Docker kept $kept still in use." >&2
}

# worker_host_collect runs both collectors once. Generations go first so the
# images they pinned become collectible in the same pass.
worker_host_collect() {
  local root="${1:-/opt/143}" status=0
  worker_collect_stopped_generations || status=1
  worker_collect_images "$root" || status=1
  return "$status"
}

# worker_disk_capacity_reclaim PHASE ROOT runs after worker_disk_capacity_observe
# has refused PHASE. Only a shortage of space or inodes is collectible; any
# other refusal, or a second request in the same process, is returned as is.
# The caller must hold the worker rollout lock.
worker_disk_capacity_reclaim() {
  local phase="$1" root="${2:-/opt/143}" before_kib="${WORKER_DISK_AVAILABLE_KIB:-unknown}" before_inodes="${WORKER_DISK_AVAILABLE_INODES:-unknown}"
  case "${WORKER_DISK_REASON:-}" in
    insufficient_disk|insufficient_inodes) ;;
    *) return 1 ;;
  esac
  if [ "${WORKER_HOST_COLLECTION_DONE:-0}" = 1 ]; then
    return 1
  fi
  WORKER_HOST_COLLECTION_DONE=1
  echo "Worker disk $phase check is short ($WORKER_DISK_REASON: $before_kib KiB and $before_inodes inodes free); collecting old worker generations and images once." >&2
  worker_host_collect "$root" || echo "WARNING: worker host collection was incomplete." >&2
  if worker_disk_capacity_observe "$phase"; then
    echo "Worker disk $phase check passed after collection: ${WORKER_DISK_AVAILABLE_KIB} KiB free (was $before_kib KiB)." >&2
    return 0
  fi
  echo "Worker host is still short after collection (${WORKER_DISK_REASON}: ${WORKER_DISK_AVAILABLE_KIB:-unknown} KiB free, ${WORKER_DISK_REQUIRED_KIB:-unknown} KiB required)." >&2
  return 1
}
