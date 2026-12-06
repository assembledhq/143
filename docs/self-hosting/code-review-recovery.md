# Recovering code reviews after database or deployment failures

Last verified: 2026-10-14. This is an operator runbook; inspect current state before applying it. A deploy failure, a stopped review agent, and a completed review awaiting publication require different recovery actions.

## Establish what failed

1. Inspect the exact deploy run, target SHA, and per-host logs. Routine fleet deployment checks every selected worker for unresolved rollout intent and disk/inode capacity before deploying the app. This observation does not reserve capacity; fresh checks still run at each worker's pull/start boundaries. The app deployment is a barrier before workers start rolling. Routine fleet deployment waits for a completed worker canary. With `WORKER_DEPLOY_JOBS=2`, the remaining worker hosts roll in two slots. Each slot can advance when its previous host completes retirement. Automatic deployment uses two slots, and manual fleet deploys default to one. Maintenance, binary rollback, and forced deploys use one slot. In a parallel rollout, a host failure or an interrupt sent to the fleet command stops new launches. The command waits for the hosts it already started before exiting. Success requires retirement of all previous generations. Inspect the exact host attempt and logs after an incomplete deployment.
2. Check each worker's running image, heartbeat, and drain state. A healthy container alone does not establish a healthy database connection or successful rollover.
3. On an affected host, inspect `df -h`, `df -i`, and `docker system df`. On the database host, also inspect `/proc/meminfo`, `vm.overcommit_memory`, `vm.overcommit_ratio`, and swap. Under strict overcommit accounting, `Committed_AS` can approach `CommitLimit` while `MemAvailable` remains positive.
4. An incomplete worker attempt leaves a durable host latch and preserves its candidate. Do not rerun the same SHA or delete the latch to bypass an unknown outcome. First reconcile the exact attempt, candidate, retirement seal, and live owners. A full fleet retry can create extra generations and database pressure.

Use the repository's documented read-only tools for production diagnosis:

```sh
make deploy-worker-status
make db-query Q='SELECT now(), current_user'
make logs-query Q='service:api AND level:error AND _time:[now-15m,now]' LIMIT=100
```

See [secrets management](../secrets/README.md) for the configured secrets checkout. Do not print decrypted bundles or copy credentials into incident notes. If Docker cannot start the `db-query` helper under memory pressure, use existing logs while arranging an approved database connection. The `readonly` role may be permitted only over the container's local socket; do not change authentication rules to make a diagnostic tunnel work.

## Distinguish resource pressure from lock contention

Read the blocking graph, rather than terminating every old or idle connection:

```sql
SELECT a.pid, a.backend_start, a.xact_start, a.state_change,
       a.state, a.wait_event_type, a.wait_event,
       pg_blocking_pids(a.pid) AS blocking_pids
FROM pg_stat_activity a
WHERE a.datname = current_database()
  AND (cardinality(pg_blocking_pids(a.pid)) > 0
       OR a.state = 'idle in transaction')
ORDER BY a.xact_start;

SELECT pid, classid, objid, objsubid, mode, granted
FROM pg_locks
WHERE locktype = 'advisory'
ORDER BY pid;
```

Some activity fields require additional monitoring privileges. Missing visibility is not evidence that a connection is safe to terminate. PostgreSQL lock-wait logs can identify the holder and wait queue when a fresh diagnostic connection cannot start.

Code-review publication serializes work using this transaction-scoped advisory-lock key:

```sql
SELECT hashtextextended(
  'code_review_status_comment:' || '<org-uuid>' || ':' || '<pull-request-uuid>',
  0
);
```

For this bigint advisory lock, `pg_locks.classid` and `objid` contain the upper and lower 32 bits; `objsubid = 1`. Map the lock to a PR, then inspect that tenant's `code_review_session_metadata`, `session_threads`, `session_executors`, `thread_runtimes`, and controller jobs. Filter tenant-owned queries by `org_id`. Confirm GitHub publication directly when a review ID exists.

## Release only a confirmed stale holder

Before proposing termination, record the backend PID and start time, database/user, client address and port, exact lock identity, transaction age, affected PR, and current agent/runtime states. A merged PR or old connection alone is insufficient evidence.

Obtain authorization for the specific connection. Immediately recheck its identity and lock ownership, then guard `pg_terminate_backend(pid, timeout)` with those same conditions. If they no longer match, stop and investigate again. PostgreSQL's backend PID can differ from the host PID; do not substitute one for the other or use a broad process kill.

Termination rolls back that connection's open transaction and disconnects its caller. It does not delete previously committed review results, but the caller may need recovery or a retry. A full PostgreSQL restart affects all clients. Reviews use renewable leases, including 60-second thread-runtime leases, so a restart is not guaranteed to preserve running agent turns.

Verify recovery through several signals:

- The identified holder is gone and its blocking chain has cleared or shortened.
- Database memory headroom and bounded queries improve.
- Worker heartbeats and job leases recover.
- Reviews progress and expected GitHub reviews are actually delivered.

Do not terminate the remaining waiters automatically. They may finish once the root holder releases its lock. Rebuild the graph before selecting another target.

## Worker rollout completion and retained candidates

Fleet worker deployment always waits for completion, including when its caller
has an inherited detach flag. Direct worker deployment rejects detached launch
mode; `WORKER_DEPLOY_DETACH=0` is synchronous. Maintenance-only host groups can
still use bounded parallelism. The first worker is a canary: failure or unknown
completion holds all remaining worker hosts.

A candidate can own work before all startup checks finish. Failed health,
heartbeat, or preview-auth checks therefore retain it and attempt admission
draining; they do not stop or remove it. The host's exclusive attempt latch
survives failure, interruption, and unknown outcomes. Resolve that exact attempt
before another rollout. Only the current guardian's initial capacity refusal,
before readiness or configuration staging, can become a nonblocking rejection:
it archives its exact failure and capacity receipts while holding both host
locks. If persistence or archival fails, the latch remains blocking. This does
not reconcile historical markers, even when their phase says
`host_disk_capacity_failed`. Intake remains enabled while owned work completes.

Routine retirement uses `worker-deployctl seal-retirement` for the exact old
node generation. The database serializes new job and preview ownership against
this durable seal, verifies all retirement counters and nonterminal preview
ownership, and seals only an empty draining generation. Existing owners keep
running until those checks pass. The seal is permanent for that generation,
including after node cleanup or restart; use a new generation ID for a
replacement. Ordinary resume cannot reopen a sealed generation.

Only a positively sealed generation may receive a graceful stop without a
forced-kill deadline. Unknown admission, stop, or readback outcomes fail the
rollout and retain its latch. A timeout does not expire review budgets or grant
permission to stop active work. The candidate must pass final health, fresh
heartbeat, and preview-auth checks before completion is reported.

Retired worker containers retain their images and logs. Routine deployment does
not delete this evidence automatically. Before image pulls, deployment checks
free space and inodes on Docker's actual filesystem, reserving review/log
headroom plus a declared pull/unpack allowance. It checks the reserve again
before starting a candidate. Unknown measurements or insufficient capacity halt
the attempt while existing workers keep serving. An archived initial refusal
can be retried after its cause is resolved; all retained latches require exact
attempt reconciliation. Capacity receipts distinguish probe errors, invalid
observations, and byte/inode shortfalls without treating a later measurement as
proof of the earlier host state.

| Setting | Default | Meaning |
| --- | --- | --- |
| `WORKER_BLUE_GREEN_MIN_FREE_DISK_MB` | `10240` | Free MiB reserved for active work and logs |
| `WORKER_BLUE_GREEN_PULL_DISK_BUDGET_MB` | `8192` | Additional pre-pull allowance for new image layers and unpacking |
| `WORKER_BLUE_GREEN_MIN_FREE_INODES` | `100000` | Inodes reserved for active work and logs |
| `WORKER_BLUE_GREEN_PULL_INODE_BUDGET` | `100000` | Additional pre-pull allowance for unpacking and workload growth |

The allowance is an operator-supplied capacity budget, not an estimate derived
from arbitrary image contents. Before canary or automatic-deploy restoration,
the release owner must verify that the byte and inode allowances cover the next
verified images' additional pull/unpack footprint and expected workload growth. Keep that budget current
when image size or workload changes. A capacity refusal is a maintenance alert,
not permission to remove an active or ambiguous owner.

The deployment operator owns retained-generation cleanup before the gate is
reached. Coordinate a maintenance hold with no active host rollout or legacy
monitor, and resolve any outstanding attempt first. Preserve running containers,
current candidates, uncertain attempts and at least the two newest successfully
retired generations. Consider older generations only after at least 24 hours
since confirmed retirement, using exact completed receipts, matching immutable
node/deploy/build seals and fresh stopped-container readback. The seal's build
identifies the retiring deployment, not necessarily the old image. Archive the
receipts, allowlisted identities and needed logs privately and verify their
hashes. Recheck the exact stopped CID before removal without force or volume
removal; preserve the receipt and seal. Missing proof means retain it. This is
an operator procedure; routine deployment performs no such deletion.

Terminal session executors have a separate worker-local retention collector.
It requires a persistent Compose worker generation on the same Docker daemon,
rechecked before each removal. Executor-only or unrecognized daemons retain
their containers; removing the last executor must not erase the only signal
that protects worker images from app cleanup. The collector selects only
executor-labeled containers, matches their immutable container
and tenant/executor/session/job/host/build identity to the database, and requires
both terminal completion and a stopped Docker finish time older than the
retention window. Live ownership, missing records, inconsistent identity, recent
completion, and inspection errors preserve the container. Removal rechecks the
exact container and uses neither force nor volume removal. The collector runs
independently of deployment and does not delete worker generations, sandbox or
preview resources, images, or unidentified volumes.

| Setting | Default | Meaning |
| --- | --- | --- |
| `SESSION_EXECUTOR_GC_INTERVAL` | `5m` | Interval between host-local collection passes; `0` disables collection |
| `SESSION_EXECUTOR_RETENTION` | `24h` | Minimum age of both terminal database completion and Docker finish time |
| `SESSION_EXECUTOR_GC_BATCH_SIZE` | `100` | Maximum candidates inspected per pass, from a rotating local inventory cursor |
| `SESSION_EXECUTOR_GC_TIMEOUT` | `30s` | Deadline for inspecting, verifying, and removing candidates in a pass |
| `SESSION_EXECUTOR_GC_LIST_TIMEOUT` | `2m` | Separate deadline for listing the host's stopped executor containers, so a large backlog cannot stop collection |

Each pass logs one summary, `executor container retention pass completed` or
`executor container retention pass failed; later passes will retry`, with the
worker node ID and its `exited_executors`, `examined`, `candidates` and
`removed` counts. `WorkerExecutorGCStalled` fires when most passes on a worker
host fail for 30 minutes. Workers also log `platform health: worker disk
headroom sample` every minute with the free bytes on Docker's data root.
`WorkerDockerDiskHeadroomLow` and `WorkerDockerDiskHeadroomCritical` fire 10 GiB
and 4 GiB above the deploy disk reserve plus pull allowance. Their thresholds
in `deploy/vmalert/rules/production-alerts.yml` follow the CI deploy settings;
update them when those settings change.

Preserve required incident evidence before its retention window expires, or
disable this collector through the ordinary worker configuration process. A
missing or inconsistent database record is retained for operator review rather
than treated as permission to remove a container.

Worker deployment skips generic image pruning because removing a terminal
executor can release the last Docker reference to a retained image. Database
image-retention records alone do not protect against Docker's generic prune.
App deployment also preserves worker containers and images when its Docker
daemon has worker or executor ownership; an ownership lookup failure skips
cleanup. Dedicated app hosts retain their existing cache cleanup. Image and
volume reclamation require a separately verified ownership/retention policy;
Docker's reported reclaimable bytes are not sufficient proof.

Public Actions output contains compact completion/failure messages. Raw
production diagnostics stay outside public logs and artifacts; reconcile host
attempt state and collect needed evidence in the private operations repository.

## Contain old worker generations before retrying reviews

Inspect both `nodes.status` and `nodes.drain_intent`. An old generation with `status = 'active'` and `drain_intent = 'planned_rollout'` needs attention, particularly if it is still claiming jobs. Reapply admission draining through the deployment control path after confirming the affected generation; preserve owned agents and previews until retirement checks pass. Do not force-stop workers solely because a replacement is healthy.

Drain intent is durable for a node generation. Heartbeats and re-registration preserve it, including after a stale node was marked dead. The drain watcher, queue admission, and placement queries also honor it when status is still active. Start a replacement with a new generation-specific `NODE_ID`; restarting the old ID does not undo an operator drain. Ordinary graceful process shutdown records transient draining without creating durable intent, so a normal same-ID restart can still resume admission. Existing old binaries still need operator containment until they retire. The September incident observed active old generations retaining drain intent and claiming new work; the complete production transition history was not captured.

Publication timeouts and nonblocking job recovery added in [PR #2195](https://github.com/assembledhq/143/pull/2195) protect the new code paths. They do not retroactively bound an old open transaction or update old worker processes that continue running.

### Resume a deliberately drained generation

Prefer deploying a new generation. If a replacement failed and an existing fixed node ID must be reused, use `worker-deployctl resume --node-id <exact-id> --reason '<rollback reason>' --requested-by '<operator>'` from a configured deploy-control environment. It atomically clears the durable intent and records a `node_drain_cleared` audit event for an unsealed generation. A permanently sealed retirement generation cannot be reopened; deploy a new generation ID instead. It **does not resume a live process**: status remains draining/dead until that generation next registers. The drain watcher latches both local worker queues and heartbeat state, so a heartbeat outage after clearing intent cannot advertise capacity while the queues remain stopped.

For legacy detached deployments, pause further deployments, stop the drain monitor for this exact container, and verify it exited. It owns `/var/log/143/drain-worker-<first-12-container-id>.lock` and writes the matching `.log`; inspect the lock owner and process command line before stopping that specific monitor. Never kill all deploy processes or delete a held lock file. An old monitor can reapply drain or stop the resumed container even after intent is cleared.

`worker-deployctl status --node-id <exact-id> --json` and `retire-ready --node-id <exact-id>` are observations, not atomic permission to stop a generation. Routine rollout requires a retirement seal and a new generation ID. Reusing an unsealed fixed ID requires a separately verified maintenance handover. After that handover has stopped the generation, `resume` clears its unsealed drain intent before starting the verified image and configuration. This also supports intentionally drained single-node/local fixed IDs. Verify fresh heartbeats, `status=active`, `drain_intent=none`, and successful job admission afterward. The command never stops agents, restarts containers, or clears executor/runtime ownership itself.

## Choose which reviews to recover

For each affected PR, check the latest review attempt, current head SHA, saved reviewer/synthesis results, active executors/runtimes, controller state, and GitHub review receipt.

- Already published: verify delivery and finish state reconciliation; do not start another review solely because an earlier local status was stale.
- Completed agents awaiting publication: use the supported publication/recovery path where possible, preserving existing results.
- Failed review with no newer attempt: retry after the infrastructure is stable. Check whether partial results are reusable through the supported workflow.
- Changed head: request a fresh review of the current revision.
- Merged, closed, or superseded review: reconcile obsolete work instead of launching another review of the old revision.

Do not manually reset job or assessment rows to bypass publication fencing or deduplication.

### Retry failed reviews in bulk

After an outage that failed many reviews (for example, a network or capacity outage that made reviewers time out), an org admin can retry them from one place: `POST /api/v1/code-reviews/bulk-retry`. Run it once the infrastructure is stable. It takes the latest failed attempt per pull request in a time window. A row is retried only when it is a retryable failure with no newer attempt or approval, on an open pull request whose head has not changed. Each retry goes through the same service checks and audit event (`code_review.retried`, with `"bulk": true`) as the per-review Retry action.

| Field | Meaning |
| --- | --- |
| `org_id` | Required. The organization being recovered; it must match the request's active organization on every page, or the call is refused with `ORG_MISMATCH` before anything is selected. |
| `created_after`, `created_before` | Required RFC 3339 bounds on the failed attempt's creation time; at most 31 days, and the end cannot be in the future. End the window when the outage ended, so reviews that fail again after a retry are not picked up. |
| `status_codes` | Optional failure codes, such as `reviewer_failed` or `worker_failed`. |
| `reason_contains` | Optional case-insensitive substring of the failure reason or status message. |
| `trigger_source` | Optional, such as `auto_policy` or `team_reviewer`. |
| `limit` | Page size, 1–50 (default 25). |
| `execute` | `false` (default) is a dry run that writes nothing. |
| `cursor` | The previous response's `next_cursor`. |

Each item reports the PR, session, failure code and reason, and an `outcome`. A dry run reports `eligible` or `skipped`, with a `skip_reason` such as `newer_attempt`, `head_changed`, or `pull_request_closed`. `head_changed` and `pull_request_closed` are predicted from 143's pull request mirror, so an execute page still attempts those rows and lets the retry refresh from GitHub and decide. An execute page reports `started`, `conflict` (with `conflict_code`), `error`, or `not_attempted`.

Each call handles one page. Retries run one at a time. The page stops starting new ones after about 8 seconds and cancels unfinished work at 12 seconds, so the response comes back within the API's write timeout. A cancelled row stays on the next page. A page also stops on `capacity_unavailable` or a GitHub rate limit, then reports `stop_reason` (and `Retry-After` when GitHub sent one). Repeat with `next_cursor` until `done` is `true`. Re-running from the start is safe, because retried attempts are reported as `superseded`.

From the browser console on the 143 app, signed in as an org admin of the affected org. The request goes through the app's same-origin `/api` proxy, so no CORS setup is needed. Set `ORG` once and keep it for the dry run, the execute run, and any resume:

```js
const ORG = '00000000-0000-0000-0000-000000000000'; // the organization to recover
const body = { org_id: ORG, created_after: '2026-01-01T00:00:00Z', created_before: '2026-01-01T12:00:00Z', execute: false };
let cursor = null; // set to a saved next_cursor to resume
const csrf = decodeURIComponent((document.cookie.split('; ').find((c) => c.startsWith('csrf_token=')) ?? '').slice(11));
for (;;) {
  const res = await fetch('/api/v1/code-reviews/bulk-retry', {
    method: 'POST', credentials: 'include', body: JSON.stringify({ ...body, cursor }),
    headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf, 'X-Active-Org-ID': ORG },
  });
  if (!res.ok) { console.error(res.status, await res.text(), 'resume cursor:', cursor); break; }
  const { data } = await res.json();
  console.table(data.items.map(({ github_repo, github_pr_number, session_id, outcome, skip_reason, conflict_code, status_code }) =>
    ({ github_repo, github_pr_number, session_id, outcome, skip_reason, conflict_code, status_code })));
  if (data.done) break;
  if (data.stop_reason && data.stop_reason !== 'time_budget') {
    console.warn('stopped:', data.stop_reason, 'Retry-After:', res.headers.get('Retry-After'), 'resume cursor:', data.next_cursor);
    break;
  }
  if (data.stop_reason && data.next_cursor === cursor) { console.warn('no progress; resume cursor:', cursor); break; }
  cursor = data.next_cursor;
}
```

Review the dry run, then set `execute: true` and run it again. The loop continues through `time_budget` pages on its own. After any other `stop_reason`, wait for capacity or the rate limit to clear, set `cursor` to the printed resume cursor, and run it again.

An `error` item with `retry.session_id` set created a replacement attempt that then failed to dispatch. That replacement usually falls outside the window, so retry it individually from its review.

### Automatic recovery of ended full-review sessions

A terminal session does not by itself mean its code review finished. The review
controller must also settle the review metadata, assessment, and scheduler
reservation. The repair sweep can restore a missing controller using its
original payload when a full review has an ended parent, unfinished review
state, and no remaining execution or sandbox owner. It does not reopen the
session or launch another reviewer turn merely to repair bookkeeping.

If a completed parent has validated reviewer and synthesis results, recovery
can finish from those saved results. Current PR inputs, policy checks, and
publication fences still apply. An ended review without usable completed work
is recorded as a failure, preserving its saved results and failure diagnostics.
Request a new review through the product when a fresh attempt is needed.

A saved GitHub review ID is a candidate receipt, not proof that an assessment
was published successfully. Recovery of an expired uncertain publication checks
the original publication marker, commit, and approval evidence read-only before
settling local state. It never resends an uncertain publication just because an
ID exists. If the receipt cannot be verified, the publication fence remains and
bounded automatic recovery stops for operator investigation.

Older reviews may own the scheduler through a session pointer without an
assessment pointer. Recovery releases only the matching full-review reservation
and preserves newer assessments, pending requests, and evidence rechecks.

### A recovery request remains blocked by an active review

The scheduler's `HasActiveCodeReview` check includes active thread records, even when their review metadata is already failed. A session page can therefore say "Running" or "Reconnecting after maintenance" after its controller, executor, and runtime have stopped. Check those records independently; the page alone does not establish a live agent.

Inspect the exact thread's status and activity timestamps, terminal controller metadata, executor states, runtime closure and lease, and pending/running jobs. The stuck-thread reaper normally waits at least about 2½ hours. A cancellation request can also leave an orphan unchanged when no live orchestrator owns it.

The scheduler now also reconciles failed controllers whose threads never received cancellation: it requires a terminal executor (including lost) joined to a terminal job and no active executor, runtime, queued execution, or recheck. A lost executor with a pending recovery job remains a blocker. This repair preserves saved outputs and publication receipts; it does not retry a review by itself. Request a review through the product and verify one replacement starts.

If immediate recovery still requires reconciling orphaned records, keep it within the specifically authorized incident scope. Recheck and lock the exact tenant/session/thread identities in a bounded transaction; require failed controller metadata, terminal executors, closed runtimes, no pending/running jobs, and unchanged activity timestamps. Fail only the verified orphan records with an explanatory failure category, preserving saved results. Abort if any guard or expected row count changes. Then let the supported review request and scheduler allocate the replacement; do not reopen the failed controller or alter publication receipts. Verify that each request resolves to one replacement session and that its executors start on healthy workers.

## September 25, 2026 incident evidence

The initial deploy failed because one worker's root filesystem was full. Writing the environment file failed and left it empty. Clearing unused image cache allowed the normal deploy process to restore the file and start the replacement. Docker volumes dominated disk usage and were preserved because they could contain workspace or preview state.

The retry then failed a worker verification query with PostgreSQL allocation errors. Those errors were present more than two hours before deployment and increased during the fleet retry. Strict memory commitment limits, blocked transactions, and overlapping workers were observed; their individual memory contributions were not measured.

After authorization, one precisely identified stale publication connection was terminated. Observed blocked connections fell from 53 to 13 and then 8, committed memory decreased by roughly 900 MB, and two delayed reviews published approvals. Other old lock holders cleared without intervention. These are incident observations, not a controlled performance measurement.

After further authorization, admission draining was restored on the affected old workers. A second precisely revalidated stale publication connection was terminated. No full database restart occurred, and no active agents or previews were force-stopped.

Three current-revision reviews were requested through the product. One replacement started directly; two were blocked by orphaned thread records despite failed controllers and terminal executors. A guarded transaction reconciled exactly those two threads to failed, preserving their saved output and leaving jobs and assessments untouched. All three requests then resolved to replacement sessions. At 21:57 UTC they were still running, including one in synthesis; final GitHub delivery was not yet verified for those replacements. The database had no blocked connections or idle transactions older than one minute; all six active workers ran the replacement build with fresh heartbeats, and the sampled organization's running jobs had no expired leases. A bounded API/worker log query found no allocation or review-publication errors since 21:50 UTC.

The drain-intent and terminal-thread protections above address the first two recovery gaps. Remaining operational follow-ups include preventing environment-file truncation on failed writes, investigating retained volume growth, and sizing database headroom for overlapping generations. Memory commitment remained close to its limit under resumed work, so cleared locks do not establish that capacity is sufficient.
