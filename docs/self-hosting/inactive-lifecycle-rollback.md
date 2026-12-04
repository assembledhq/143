# Binary-only rollback of the inactive lifecycle release

This procedure is limited to the unactivated lifecycle 0a release at schema 392
or schema 393, which adds the package-registry credentials table.
It restores a separately reviewed older application revision while retaining the
installed schema. It is not an activation procedure or a general schema downgrade.

Before rollout, retain the immutable server, frontend and sandbox image revisions
and validate the intended rollback revision against the upgraded database schema.
Keep the deployment scripts from the newer release: the older release's scripts
and migrator do not understand the installed migration version.

## Preconditions

- Obtain authorization for the exact rollback target. Prevent competing manual
  or automatic deployments for the entire operation; coordinate with any queued
  main-branch deployment. Keep activation and caller participation disabled.
- Use the newer release's deployment checkout and a matching, locally available
  server image that implements `migrate verify-inactive-rollback`.
- Record the current clean migration version and verify that the target image's
  configuration and runtime contracts remain compatible. Pin the exact current
  schema, either 392 or 393; the inspector refuses a mismatch or any other version.
  Use the default `public.schema_migrations` ledger. Custom ledger tables are not
  supported by this inspector.
- For schema 393, use a guard image that explicitly supports 393. Earlier guard
  images accept only 392. Preserve the package-registry table, its encrypted rows,
  and the encryption key. The old application may not support registry credential
  management or authenticated package setup; validate the intended workloads and
  accept that temporary feature loss before choosing that target.
- Preserve the usual worker blue/green port, capacity and retirement settings.
  Do not use force, maintenance or detached deployment modes.

## Execution

Use full immutable Git SHAs for both values below. The guard image is the newer
release containing the read-only inspector; the positional target is the older
application revision already validated for compatibility. The example retains
schema 393; use 392 only when the installed ledger is exactly 392.

```bash
BINARY_ROLLBACK_GUARD_TAG='<newer-release-full-sha>' \
BINARY_ROLLBACK_SCHEMA_VERSION=393 \
  ./deploy/scripts/deploy-fleet.sh '<ssh-key-path>' '<rollback-target-full-sha>' app,worker
```

The inspector runs from the newer image before application replacement and before
each worker replacement. It requires an exact clean ledger, disabled caller
participation, readiness, and absence of lifecycle/caller history that older code
cannot interpret. Its database connection and transaction are read-only, and it
neither creates a ledger nor runs migrations, repair commands or down migrations.
Missing images, unsupported state and inspection errors stop the operation.

Successful inspection permits the existing API/frontend health-check rollout and
serial worker canary/retirement procedure. The old application's migrator is never
invoked. The inspector is a bounded snapshot, not a fleet-wide maintenance lock:
activation and other deployments must remain excluded until rollback completes.

## Verification and failure handling

Verify the expected image on every serving generation, API/frontend health,
ordinary sends, live delivery, review completion and retirement of old workers.
Read back the exact pinned schema with a clean ledger and confirm activation
remains disabled. At schema 393, compare credential rows before and after recovery
and verify they can still be decrypted with the preserved key when a compatible
release resumes. Never run migration 393 down: it drops the credentials table.
Retain diagnostics in private operations storage.

Before using a new target/schema pair, rehearse with an isolated database: apply
the candidate schema, seed synthetic business data and encrypted credentials,
run the guard with both app and worker connection settings, replace the candidate
with the exact fallback revision without invoking its migrator, and verify sends,
review completion, schema, and retained data. Test dirty ledgers, enabled
participation, retained protocol history, and wrong schema pins as refusal cases.
Record whether replacement and retirement were exercised in actual containers or
only simulated; component tests do not establish fleet rollout timing or capacity.

If any guard, health check or retirement fails, stop and inspect the preserved
state. Do not bypass the inspector, retry a dirty ledger blindly, enable lifecycle
participation, or delete retained history to force a pass. A schema downgrade is
a separate authorized maintenance procedure with its own compatibility gates.

Ordinary deployments without either rollback variable still run both the existing
known-dirty repair check and `migrate up` before replacing the API. There is no
unconditional skip-migrations option.

## Source revert with retained migrations

A source revert of the lifecycle runtime is different from deploying an older
binary. Keep migrations through 392 unchanged, along with any unrelated later
migrations. The reverted runtime includes schema 393 for package-registry
credentials, schema 394 for the workspace-preparation phase, schema 395 for
applied size-limit overrides, schema 396 for automation comment updates,
schema 397 for review-history receipt roles, and schema 398 for automation
inline reviews, and schema 399 for repository code review policies. It retains
the normal migration runner.

For this source revert, `migrate up` checks clean schemas 392 through 399 for disabled
participation and absence of incompatible lifecycle/caller history before making
changes. It verifies the same inactive-state conditions at clean schema 399 after
migration, including on fresh installations and no-change runs. Unsupported later
schemas fail closed. These checks do not disable activation or delete retained
history. A refusal requires investigation; do not bypass it or run down migrations.

Keep activation excluded throughout deployment. Review and validate this source
revision with the retained schema before separately authorizing deployment. The
binary-only rollback command above requires an explicit pin to 392 or 393 and a
guard image that supports that version. It does not infer compatibility with
future schemas or enable lifecycle participation.

### Rolling back a release with inline automation reviews

Application releases that predate schema 398 support neither the inline review
action nor an enabled **Resumable automation actions** grant that includes it.
One unsupported action invalidates the whole grant, including otherwise
supported actions such as Slack notifications.

1. Keep the schema-398-compatible API, frontend and workers running while you
   pause each automation that has **Post an advisory GitHub PR review with
   inline comments** enabled. Let in-flight actions settle and retain their
   receipts, including any uncertain sends.
2. As an organization admin, open **Configure actions** for each affected
   automation, clear the inline review action, and save the other selections.
   If inline review was the only selection, disable **Resumable automation
   actions** for that automation. Reopen each affected automation and verify
   its enabled grant contains only actions supported by the rollback target.
3. Use a separately reviewed application rollback procedure that retains schema
   398 and its action receipts. An older migrator refuses schema 398, and the
   binary-only rollback procedure above supports only schemas 392 and 393.
   Migration 398 down refuses to remove inline review support while an enabled
   inline review grant or an inline review receipt exists. Removing a grant does
   not remove its receipts.

If an older release is already running with an incompatible grant, restore a
schema-398-compatible release, clean up the grants, and verify the remaining
actions on a fresh run before attempting the rollback again. Keep existing
receipts throughout recovery so pending and uncertain sends can be reconciled.


### Rolling back a release with repository code review policies

Migration 399 tries to lock the repository, review metadata, and policy tables
as one set. It releases any partial set before retrying, for up to 30 seconds.
After acquiring the locks it holds them through commit. Allow for the time
to validate constraints and build policy indexes. The downgrade history scan
has a separate 30-second statement timeout while it holds exclusive locks.

The schema-only app release checks for retained repository revisions and verified
historical approvals in its migration preflight. The normal fleet deploy runs
that app check before rolling the workers. A worker-only deploy skips the app
migrator, and its schema check does not establish runtime compatibility. Choose
a worker image that understands the retained history before rolling back workers
on their own. Record a compatible worker rollback target before activating
repository writes or verified historical approval recovery.

The scheduling runtime can process retained approval evidence at clean schema
399. Repository revisions also require the repository-aware management API.

Deploy schema 399 and the repository-policy-aware API and workers before enabling
`CODE_REVIEW_REPOSITORY_POLICY_WRITES_ENABLED`. All serving API writers and workers
must use the same policy locks so a new GitHub approval observes a committed edit.
Workers must also recover the original verdict saved before a GitHub send.
Record that compatible release as the minimum rollback target. If an older
worker published before saving its verdict, recovery verifies the GitHub App
and review identity, links the existing review, and leaves the local verdict
unknown. A verified GitHub approval for the assessed commit counts as a prior
approval when scheduling reviews. If an older worker updated a rolling approval
summary, recovery also verifies the separate formal approval on that commit.
If the receipt cannot be verified, inspect the pending attempt before requesting
a replacement.

To pause repository editing, set `CODE_REVIEW_REPOSITORY_POLICY_WRITES_ENABLED=false`
on the serving API. Keep schema 399 and a compatible API and workers so new
reviews still honor repository overrides and historical decisions remain readable.

The binary-only procedure above requires schema 392 or 393. Older source releases
refuse schema 399. Migration 399 down refuses to alter the schema once a repository
revision exists (including a reset) or a worker has recovered a verified historical
approval. Select a rollback release that can resolve repository policy, apply
organization changes to customized repositories, authorize historical reads by
scope and honor recovered approvals.

#### Cut over legacy rolling review publishers

This step applies to installations where the outgoing worker can publish legacy
approvals by editing a previous GitHub review and then sending a separate formal
approval. Deployments with no such traffic can use the normal worker rollout.
The repository settings write flag only governs policy edits. A normal rolling
deploy starts candidate workers before it retires old generations, and the
retirement check cannot account for publication retries queued without an owner.

Pause affected legacy review intake, including automatic review requests and
manual retries. Let outgoing workers finish the publications they already own
and assess due retries through normal recovery. Leave unrelated queues serving
through workers outside this cutover.

Before the final receipt check, fence new claims by every outgoing worker
generation that can consume the affected jobs. Use `worker-deployctl mark-draining`
on those exact generations and verify the
[drain intent and claim state](code-review-recovery.md#contain-old-worker-generations-before-retrying-reviews).
Wait for any in-flight affected publications to finish their attempt. If an
outgoing binary cannot prove it honors the claim fence, stop that generation
gracefully before the final check. If those workers share a general queue, plan
the hold for that worker pool. Unaffected installations do not need this hold.
Do not start candidate workers until the post-fence inventory and provider
checks are complete.

Run this read-only query for each affected organization after the outgoing claim
fence is in place. Set `org_id` and `inspect_since` as psql variables, with
the latter covering the incident or rollout preparation window.

```sql
SELECT j.id AS job_id, j.status AS job_status, j.run_at, j.lease_expires_at,
       m.repository_id, m.pull_request_id, m.session_id, m.head_sha,
       m.review_output_key, m.status AS review_status, m.github_review_id,
       j.payload->>'existing_github_review_id' AS rolling_review_id
FROM jobs AS j
JOIN code_review_session_metadata AS m
  ON m.org_id = j.org_id AND m.session_id::text = j.payload->>'session_id'
WHERE j.org_id = :'org_id'::uuid
  AND j.job_type = 'run_code_review'
  AND j.payload->>'existing_github_review_id' IS NOT NULL
  AND NOT (j.payload ? 'legacy_publication')
  AND NOT EXISTS (
    SELECT 1 FROM code_review_revision_assessments AS a
    WHERE a.org_id = m.org_id AND a.session_id = m.session_id
      AND a.review_scope = 'full'
  )
  AND m.status <> 'completed'
  AND (j.status IN ('pending', 'running') OR j.updated_at >= :'inspect_since'::timestamptz)
ORDER BY j.updated_at DESC, j.id;
```

A queued job can already have written a summary, and the lack of a lease or
stored GitHub review ID does not prove it never wrote. For each candidate,
verify the current PR head, the GitHub App and rolling review ID, the original
output marker, and any separately tagged formal approval on that same head.
Let supported recovery settle a confirmed receipt. If the approving summary
is present and the formal receipt is missing, keep the affected cutover
blocked while resolving the original attempt. Restore a verified previous
summary only with affirmative evidence the formal POST never started. Keep
ambiguous attempts read-only for operator investigation. A fresh approval
requires current eligibility.

After any additional outgoing-worker recovery, reapply the claim fence, wait
for in-flight publications, and repeat the final inventory and provider check.
Start candidate workers only after all affected candidate attempts have settled
or been shown never to have modified GitHub, and no outgoing worker can still
claim or publish them. Resume affected intake once the upgraded workers are
healthy. Preserve the original jobs, markers, and receipts through cutover.

#### Migration 399 lock contention

Migration 399 retries its table locks together for up to 30 seconds in either
direction. Between attempts it releases every partial lock so existing reviews
and repository deletions can finish.

#### Recovering a dirty ledger after a migration 399 refusal

Use this procedure when migration 399 exhausts its lock attempts
(`lock_not_available`, SQLSTATE `55P03`), when a shorter connection-level
`statement_timeout` cancels the lock retry block during up or down
(`query_canceled`, SQLSTATE `57014`), or when the down history guard times out or
refuses to drop durable history.

For `57014`, use PostgreSQL's error context to confirm where the statement timed
out. A lock retry can report `pg_sleep(0.05)` in the
`acquire_review_policy_locks` block. A downgrade history timeout identifies a
query checking for retained repository revisions or verified approvals. Use the
matching recovery case below after you verify the physical schema and dirty
ledger. Investigate a cancellation whose source is unclear before changing the
ledger.

The migration rolls back its physical changes, and the migration runner leaves
its attempted target marked dirty. Address lock contention before retrying an
upgrade. Retain the compatible runtime after a timed-out downgrade guard until
you can inspect the history.

1. Pause migration and deployment jobs and wait for the failed migrator to exit.
   Confirm the failed command and initial clean schema version in the migration
   logs. Inspect the ledger and both table definitions in a read-only `psql` session.

   ```sql
   SELECT version, dirty FROM public.schema_migrations;
   \d+ public.code_review_policies
   \d+ public.code_review_session_metadata
   ```

2. Expect exactly one dirty ledger row and confirm which schema remains
   physically installed. Compare the definitions with
   [migration 399](../../migrations/000399_repository_code_review_policy.up.sql)
   and its [down migration](../../migrations/000399_repository_code_review_policy.down.sql).

   - **Up exhausted its lock attempts or timed out during lock acquisition.** Expect dirty version 399 and physical
     schema 398. The prior `chk_code_review_policies_active_org_scope` constraint
     must be present. Every column, index and constraint introduced by 399 must
     be absent on both tables.
   - **Down exhausted its lock attempts, timed out during lock acquisition or its history check, or refused to drop durable history.**
     Expect dirty version 398 and unchanged physical schema 399. Verify the three added
     policy columns, four validated policy constraints, and two valid indexes.
     Confirm `chk_code_review_policies_active_org_scope` is absent. On the
     metadata table, confirm `provider_approval_verified`, its false default,
     and the `chk_code_review_metadata_verified_provider_approval` check.
     Migration 399 adds this check as `NOT VALID` because all existing rows
     already satisfy it. PostgreSQL enforces it on new writes.

     For a durable-history refusal, also confirm that the matching check below
     returns true. Retain the compatible runtime and the expanded schema.

     ```sql
     SELECT EXISTS (SELECT 1 FROM public.code_review_policies
                    WHERE repository_overrides IS NOT NULL) AS has_modern_history;
     SELECT EXISTS (SELECT 1 FROM public.code_review_session_metadata
                    WHERE provider_approval_verified) AS has_recovered_approval;
     ```

   Investigate any other error, ledger state, or table definition before
   changing the ledger.

3. Once these checks match, use a migration maintenance connection to restore
   the ledger to the schema actually present. Begin a transaction and lock the
   ledger table.

   ```sql
   BEGIN;
   LOCK TABLE public.schema_migrations IN EXCLUSIVE MODE;
   ```

   For confirmed physical schema 398 after a failed upgrade, run:

   ```sql
   UPDATE public.schema_migrations SET version = 398, dirty = false
   WHERE version = 399 AND dirty RETURNING version, dirty;
   ```

   For confirmed physical schema 399 after a failed downgrade, run:

   ```sql
   UPDATE public.schema_migrations SET version = 399, dirty = false
   WHERE version = 398 AND dirty RETURNING version, dirty;
   ```

   Commit only if the update returns exactly one row with the verified physical
   version and `dirty = false`. Otherwise run `ROLLBACK` and investigate.
   Read back the clean ledger before resuming migration jobs. For a failed
   upgrade, retry `migrate up` when contention clears. For a failed downgrade,
   keep a release compatible with schema 399 running and confirm that any
   retained history or approval evidence is still present.
