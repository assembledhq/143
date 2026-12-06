# Design: Code Reviewer Bot And Acceptable-Risk Auto-Approval

> **Status:** Implemented | **Last reviewed:** 2026-08-19
>
> **Depends on:** [../overall.md](../overall.md), [78-review-agent-loops.md](78-review-agent-loops.md), [61-pr-state-sync-and-repair-actions.md](61-pr-state-sync-and-repair-actions.md), [../backlog/11-review-feedback-loop.md](../backlog/11-review-feedback-loop.md)

## Summary

Create a GitHub-native **Code Reviewer** bot that teams can request as a PR reviewer. It evaluates PR description quality, runs a configurable multi-agent review, classifies risk against org/repo policy, and then either:

- leaves a synthesized review comment only, or
- approves the PR with review evidence when the PR meets the organization's acceptable-risk policy.

The goal is not to replace meaningful human review. It is to move basic acceptable-risk PRs out of the human queue so reviewers can focus on changes where judgment, architecture, ownership, or risk actually matter.

Implemented:

- versioned insert-only code review policies with org defaults and repository overrides
- lossless policy persistence for final review templates
- code review session metadata, agent result, finding, and prompt-record tables tied to normal `sessions`
- typed Go models and `pgx` stores for policies, review metadata, agent evidence, and findings
- deterministic acceptable-risk evaluator, final-review body rendering, and inline finding selection helpers
- GitHub `review_requested` and PR issue-comment mention webhook adapters for configured bot reviewer identities, including authoritative PR snapshot loading and local mirror creation for human-authored PRs
- event-driven reassessment after the initial reviewer request when the PR head changes, with a 60-second quiet window that coalesces rapid pushes onto the newest head until 143 approves the PR; delivery-keyed reviewer-picker requests and configured-team mentions can explicitly reassess the latest head even after approval, durable follow-up jobs serialize requests behind active work, and an in-flight assessment becomes stale if its captured head changes
- service-layer code review request orchestration that resolves/materializes policy, marks stale older heads, reuses running sessions, creates normal code-review sessions, and enqueues `run_code_review`
- `run_code_review` worker handler that loads the captured policy version, fans out read-only reviewer threads running native `/review`, synthesizes via an orchestrator thread, records agent results, submits a GitHub review when the worker has GitHub credentials, and stores the GitHub review id/url
- live reviewer/orchestrator evidence ingestion harvested from running review threads rather than pre-existing stored result rows
- evidence-gated approval path that evaluates reviewer results, blocking findings, PR health, reviewed head SHA, required check state, changed-file size/path/category context from GitHub, and the captured policy before choosing approval vs comment-only
- coding-agent orchestrator evaluation of PR description requirements, structured findings at every severity, and typed non-finding human-review reasons, with prompt-injection screening; an explicit issue-comment trigger is supplied as bounded, untrusted request context, and the backend derives the decision from the resulting explicit signals
- live, paginated capture of images rendered in the PR description and human-authored issue comments, review bodies, and inline review comments; secure bounded materialization into first-party storage; one immutable per-head manifest shared by every reviewer and the orchestrator; and validated structured evidence citations for image-backed description assessments
- prompt record storage and recovery for rendered reviewer/orchestrator prompts and their structured outputs
- inline-comment posting with marker-based dedupe/update and posted-comment id persistence
- GitHub changed-file fetch support for PR file/line threshold and coarse risk-category evaluation
- one temporary PR conversation comment for active review progress, with a link to a published previous review during reassessment; the formal review retains the complete final result and the temporary comment is removed only after that body is confirmed, without a redundant commit status that could be mistaken for a required CI check
- durable per-PR storage of the temporary comment's GitHub ID, using direct updates during review, app-authored marker recovery, and tenant-scoped identity cleanup after removal
- in-place formal-review refresh for reassessments, with visible commit/time provenance and the prior completed assessment preserved until its replacement finishes; progress-comment cleanup is retryable, prior inline findings use stable markers, and each assessment remains a separate auditable 143 session
- stale requested-reviewer cleanup after final review submission for reviewer-login and team-slug triggers carried in the durable job payload
- productized GitHub team-trigger setup that creates or repairs the `143-code-reviewer` org team, grants repository read access, and persists repo-scoped active trigger settings
- final-review template rendering from persisted policy data with safe fallback to the built-in body
- `/api/v1/code-reviews`, `/api/v1/code-reviews/stats`, `/api/v1/code-reviews/analytics`, `/api/v1/code-reviews/{id}/evidence`, `/api/v1/code-review-policies`, and `/api/v1/code-review-github-trigger` API surface
- top-level `Code reviews` dashboard surface with Reviews, Analytics, and Policy tabs; repository/decision/risk/status/search filtering on the Reviews tab; approval-usage, PR-author, finding, and non-approval-reason reporting; and organization-wide policy controls. The Analytics tab was later narrowed to repository and time-window cohort filters and re-based on unique pull requests; see [122-pr-centric-code-review-analytics.md](122-pr-centric-code-review-analytics.md).

Deferred:

- always-on auto-review and slash-command triggers (the `slash_command` and `auto_policy` trigger sources are reserved but unwired; only explicit reviewer assignment or an explicit configured-team mention in a PR conversation comment runs the bot)
- structural review-depth behavior (quick/standard/deep is passed to reviewer/orchestrator prompts but does not change fan-out)

## Problem

Coding agents and faster developer tooling increase PR volume. Teams then face two bad outcomes:

- every PR demands human attention, so reviewers skim and become less effective
- important PRs compete with basic acceptable-risk changes for the same review bandwidth

Existing 143 surfaces help adjacent parts of the flow:

- Review agent loops improve a session's own diff before publishing.
- PR health surfaces conflicts and failing checks after a PR exists.

This feature fills the post-PR slot: reviewer automation in GitHub, where teams already assign review responsibility.

## Product Principles

1. **Approval requires evidence.** The bot approves only when every prerequisite passes and active policy says the PR is acceptable.
2. **Risky work stays human-centered.** Non-acceptable PRs get review evidence, escalation reasons, and inline comments, not approval.
3. **GitHub remains the action surface.** Reviewer assignment triggers the workflow; one formal review carries the full result, approval state, and inline findings; a separate progress comment exists only while review is active or no formal result has been published.
4. **Organizations own policy.** Description requirements, agent roster, prompts, risk thresholds, and approval behavior are org/repo configurable.
5. **Every decision is inspectable.** Each approval or non-approval links to the 143 session, policy version, reviewed SHA, and agent evidence.

## Recommendation

Ship **Reviewer Bot With 143 Code Review Sessions**, triggered by explicit GitHub reviewer assignment or configured-team mention.

Recommended v1 scope:

- GitHub team trigger (`@org/143-code-reviewer`) backed by GitHub App-authored final reviews.
- `review_requested` trigger for selected repositories.
- `issue_comment` trigger when a PR conversation comment mentions the configured team, with the bounded comment supplied to the orchestrator as untrusted request context.
- Normal 143 code review sessions keyed by org, repository, PR, head SHA, and policy version.
- Editable PR-description policy and acceptable-risk safeguards.
- Two reviewer agents plus one orchestrator by default.
- `agent_roster.reviewer_count` selects one to three usable reviews per run independently of the ranked model pool. `reviewers`, `reviewer_models`, and `reviewer_reasoning_efforts` remain aligned arrays with up to ten entries; later entries replace unavailable or failed attempts in order. Omitted or zero legacy counts resolve to the existing roster length. Quorum is bounded by the requested count, and adding fallbacks does not increase fan-out. This is stored in the existing versioned `agent_roster` JSONB, with no migration.
- Each ranked entry is attempted at most once under the captured policy and reviewer-phase deadline. Usable output with blocking findings fills a reviewer slot. Failed attempts remain evidence; unused entries create no attempt records, including after timeout. Replacement threads preserve rank identity and reclaim only terminal system threads with persisted results and no queued work, within the four-visible-thread limit. Synthesis retains its separate phase budget.
- Each reviewer has a policy-versioned reasoning-effort value aligned by index with `reviewers` and `reviewer_models`; the orchestrator keeps its own `reasoning_effort`. Omitted legacy reviewer values inherit the former roster-wide value, or `high` when that value is also absent.
- One final formal GitHub review with the full result and a configurable number of inline comments. A temporary progress comment is removed only after the formal result is confirmed.
- Approval only for acceptable PRs; otherwise comment with escalation reasons.
- Delivery-idempotent explicit requests, stale-head reruns, and GitHub review retries.
- Top-level `Code reviews` surface for filtered sessions and configuration.

Defer:

- Always-on auto-review.
- Code-fixing from the reviewer bot.
- Approval for high-risk directories.
- Arbitrary custom scripts.
- Automatic policy learning from past approvals.

## Core Flow

```text
Developer opens PR
        |
        v
Developer requests "143 Code Reviewer" in GitHub, either through the reviewer
picker or by mentioning the configured team in a PR conversation comment
        |
        v
143 receives the explicit-request webhook and creates a code review session
        |
        v
Best-effort async job creates or refreshes one PR comment linked to the session
        |
        v
Run configured review agents against the PR diff and context
        |
        v
Orchestrator agent inspects the change, evaluates description requirements,
and synthesizes structured findings plus explicit human-review reasons
        |
        v
Backend derives the decision from finding severity, typed reasons, and
non-bypassable safeguards
        |
        v
If there are no blocking signals and every safeguard passes:
  submit a GitHub approval with the full result and publication marker
Else:
  submit a GitHub review comment with the full result and publication marker
        |
        v
Confirm the full formal review result, then remove the app-owned progress comment
        |
        v
Until approval, later commits automatically rerun the assessment. If the head
moves during a review, that attempt becomes stale and cannot approve while a
latest-head reassessment is queued. A new explicit reviewer request reruns the
latest head, including at the same head or after a prior approval. A triggering
comment is included only in orchestrator synthesis as untrusted guidance. Both
automatic and explicit reruns update the existing formal-review marker and
temporary progress comment, and equivalent webhook deliveries are idempotent. Approval
ends automatic commit monitoring but does not disable explicit requests.
```

Reviewer assignment should be explicit in v1. Auto-running can come later after teams trust the signal.

## Product Surfaces

### GitHub Reviewer

Primary interaction:

- A 143 admin creates or repairs the `143-code-reviewer` GitHub team from the Code reviews configuration page.
- 143 grants that team read access to the selected repository and stores the team slug as the repo's active trigger.
- A user requests `@org/143-code-reviewer` as a team reviewer on a PR.
- Alternatively, a repository owner, organization member, or collaborator mentions `@org/143-code-reviewer` in a PR conversation comment; this starts a fresh review and carries that comment into orchestrator synthesis as escaped, untrusted context. User-attributed comments remain eligible when a third-party GitHub App, such as Graphite, acts on the user's behalf. External users, bot-attributed comments, and comments performed by 143's own GitHub App cannot start reviews through comments.
- 143 asynchronously creates or refreshes one PR conversation comment that links to the running review session.
- The bot submits a formal GitHub review with the complete result, approval state, and a configurable number of inline comments on changed lines. The publication marker remains in that body; it does not publish a commit status.
- After confirming the complete formal result, the bot removes only its own marker-backed progress comment and clears its stored identity. Later review passes update the existing formal review and create temporary progress comments as needed. A failure before formal publication remains visible in the progress comment.

Publication finalization uses the existing `code_review_session_metadata.github_review_id`, `review_output_key`, and `final_review_body`, plus nullable `pull_requests.code_review_status_comment_id`; there is no schema or 143 API change. The worker holds the existing per-PR publication lock and rechecks the latest tenant-scoped session. During reassessment it restores a shortened previous formal body only if that review still carries the previous publication marker; it never overwrites a newer result that is still settling. Terminal synchronization confirms the full formal body with GitHub's review-update endpoint before deleting any progress comment. Cleanup discovers the progress comment within that PR by both the hidden status marker and the configured GitHub App identity, so copied markers from humans or other apps are preserved. A missing comment or deletion 404 is harmless; update, lookup, deletion, or database failures are retried with the full result still visible. Only after successful provider cleanup does the worker clear the stored progress identity using both `org_id` and PR ID. Failed or cancelled attempts without a published formal review keep their issue comment as the visible outcome.

This does not use CODEOWNERS and does not auto-request reviews on PR open. The team is only the selectable GitHub reviewer trigger; normal review submission still uses the installed GitHub App.

Example final approval:

```text
143 Code Reviewer approved this PR

Risk: acceptable
Description: passed
Review agents: Codex clean, Claude Code clean
Checks considered: CI green, 4 files changed, no sensitive paths, tests updated
Review session: https://143.dev/sessions/sess_abc123

Notes:
- Minor naming suggestion in src/foo.ts, non-blocking.
```

Example non-approval:

```text
143 Code Reviewer did not approve this PR

Risk: needs human review
Reasons:
- Auth-sensitive paths changed
- PR description is missing testing strategy
- Claude Code found one possible authorization edge case

Recommended human reviewers: backend/platform
Review session: https://143.dev/sessions/sess_def456
```

### 143 Code Review Session

Every bot-triggered review creates a normal 143 session so transcript, tabs, agent outputs, runtime state, audit events, GitHub linkage, and future follow-up actions live in the existing execution model.

GitHub stays concise; the session keeps the full detail:

- PR metadata, base/head SHA, author, requested reviewer, run status
- current operational phase, automatic GitHub retry time, and curated failure action
- coding-agent description policy assessments
- per-agent raw review outputs
- orchestrator synthesis
- risk rubric inputs and final classification
- approval eligibility checklist
- GitHub review submitted by the bot
- audit trail for policy version, agent versions, and prompts

The final formal review always includes the result, session link, and hidden publication marker for both approval and non-approval paths. The temporary progress comment is removed only after that full body is confirmed.

### Code Reviews Navigation

Add `Code reviews` as a top-level navigation item below Automations:

```text
Automations
Code reviews
Sessions
```

This is not a separate execution system; it is an opinionated surface over code review sessions and review policy.

Recommended tabs:

| Tab | Purpose |
| --- | --- |
| Reviews | Filtered session list containing code review sessions, with PR, repository, author, risk, decision, operational phase/status, retry time or failure action, requested-at, and completed-at columns. |
| Analytics | Time-window and repository-scoped approval outcomes, PR-author usage with addition/deletion distributions, finding rates, and structured non-approval reasons. Counted per unique pull request since [122-pr-centric-code-review-analytics.md](122-pr-centric-code-review-analytics.md). |
| Policy | Organization-wide code review policy: enablement, description requirements, risk thresholds, agent roster, orchestrator, approval guidance, and repository-specific GitHub trigger setup. |

The Reviews tab reuses the normal session list/detail route. Primary action opens the session; secondary actions open the GitHub PR, policy version, or final GitHub review.

Reviews wireframe:

```text
Code reviews
[Reviews] [Analytics] [Policy]

Repository [All v]  Decision [All v]  Risk [All v]  Search [PR, author, title]

PR                         Repo        Author     Risk        Decision      Status      Completed
#428 Fix invoice rounding   billing     anya       acceptable  approved      complete    4m ago
#427 Add chart tooltip      web         sam        needs human comment only  complete    18m ago
#426 Rotate API key copy    platform    devin      blocked     comment only  reviewing   -

[Open session] [Open PR] [Final review]
```

Policy wireframe:

```text
Code reviews
[Reviews] [Analytics] [Policy]

Scope
Organization default [Acme v]          Repository override [All repositories v]

Bot behavior
[x] Enable 143 Code Reviewer
Outcome mode
(*) Comment only
( ) Approve acceptable PRs

PR description requirements
[x] Understandable description          Required for all PRs
    [Prompt ▾] [Edit]
    The PR description should explain what is changing and why in enough
    detail that a reviewer can understand the work without reconstructing
    intent from the diff. It does not need to be long.
[x] Testing evidence                    Required for nontrivial changes
    [Prompt ▸]
[x] Screenshots or preview link         Required for frontend or large changes
    [Prompt ▸]
[+ Add requirement]

Acceptable risk policy
Files changed <= [5] [Edit]    Lines changed <= [300] [Edit]
[x] Require passing GitHub checks        [Configure]
[x] Exclude sensitive paths              [Configure paths]
[x] Exclude migrations/dependencies      [Configure categories]
[+ Add risk rule]

Review agents
Reviewer agents [Codex] [Claude Code] [+ Add]
Orchestrator [Claude Code v]
Inline comments [4] per review (max 10)

[Save policy]
```

Core settings:

- Enable reviewer bot per organization and repository.
- Configure allowed outcomes: comment only or approve acceptable PRs.
- Configure PR description policy.
- Configure acceptable-risk definition.
- Select reviewer agents and orchestrator agent.
- Configure CI/check prerequisites for approval.
- Configure path, size, and author constraints.
- Configure inline comment cap, default 4 and max 10.
- Configure whether named GitHub users, active members of qualified GitHub
  teams, legacy author classes, or all PR authors are eligible.

Repository overrides should inherit from org defaults. Policy should be versioned insert-only like other settings where history matters, because approval decisions need later auditability.

## Configurable Policy Areas

### PR Description Policy

Description policy is an editable rubric with optional prompt checks. 143 ships defaults, but admins can adjust requirement text, applicability, thresholds, and enforcement per org or repository.

Default editable requirements:

| Requirement | Example policy |
| --- | --- |
| Understandable description | Required for all PRs. The description should explain what is going on well enough for a reviewer to understand the change; it does not need to be long. |
| Testing evidence | Required for nontrivial changes. Admins can define nontrivial by files changed, lines changed, touched paths, changed test files, or risk categories. |
| Screenshots or preview link | Required for frontend changes, UI-visible changes, or changes above configured file/line thresholds. |

Use typed built-ins first and prompt-only custom checks second; do not execute arbitrary repository code.

### Multi-Agent Review Roster

Organizations configure:

- reviewer agents: Codex, Claude Code, OpenCode, Amp, Pi, or future providers
- orchestrator agent: the model/provider that reads all outputs and produces the final structured decision
- review depth: quick, standard, deep
- timeout ceiling
- whether disagreement forces human review

Defaults:

- Run two reviewer agents when approving is enabled.
- Use one orchestrator agent that is not one of the reviewer agents when available.
- Treat material disagreement as not acceptable risk by default.

Reviewer agents run in isolated read-only review sandboxes at the PR head SHA. They inspect only; PR repair/revision actions handle fixes.

### Acceptable-Risk Definition

Acceptable risk is fully configurable by org admins with optional repository overrides. 143 ships conservative defaults, but approval always comes from the active org/repo policy.

Approval size limits use `risk_policy.max_additions` and `risk_policy.max_deletions` independently (positive integers, default 300 each), alongside `max_files_changed`. A count equal to its limit is allowed. Legacy JSON containing `max_lines_changed` initializes both limits to that value; explicitly supplied new fields take precedence.

`risk_policy.allow_size_limit_override` (default off) lets an organization member or admin override all three size limits for a pull request, using **Override size limits for this PR** in the request dialog or the **Override size limits** link on the GitHub comment. Every other safeguard still applies, and the published review names the exceeded limits. The initial grant must reference a review whose head SHA, base SHA, and base branch still match the pull request. A stale link cannot create a grant. After acceptance, the preference survives new commits, base changes, retargeting, closing, and reopening; full reviews, retries, and evidence rechecks resolve it against the current organization policy. Each dispatched attempt remains bound to its own comparison.

The tenant-scoped `code_review_pr_size_limit_overrides` companion table stores `size_limits_overridden` and a monotonically increasing `size_limit_override_version`; an absent row means false/version zero. Keeping the preference outside `code_review_pr_state` preserves its row shape for older workers during rollout. Changes are serialized with review scheduling and publication and retain actor/source attribution. The effective override version participates in captured review inputs, so restoring and then re-enabling cannot revive an older unsent approval. Existing per-review `size_limit_override_applied` reporting remains separate from the saved preference and is true only when a size limit was actually waived. Historical one-review grants are not backfilled.

Members and admins enable the preference through `POST /api/v1/pull-requests/{id}/code-review/requests` with `mode: "review_now"`, a `request_id`, `override_pr_size_limits: true`, and `override_review_session_id`. The new field is mutually exclusive with legacy `override_size_limits`, whose comparison-bound semantics remain unchanged. Duplicate request identities retain their original receipt. `GET /api/v1/pull-requests/{id}/code-review` exposes `size_limits_overridden` in its `{data: ...}` schedule response. `DELETE /api/v1/pull-requests/{id}/code-review/size-limit-override` restores limits and returns the updated schedule; viewers cannot mutate either control. Ordinary requests never clear the preference. Restore remains available when organization policy disallows overrides, fences incompatible pending/running work, and preserves already-sent publication receipts for reconciliation. Changed effective override inputs prevent reuse of an incompatible completed result.

Restore preserves compatible work and queues a replacement for an active review that used the removed grant, retaining joined requests and independent one-comparison authorization. Restore authorizes an explicit immediate replacement even when the retired review started automatically and automatic review is paused. Enabling a grant also carries joined rechecks to the queued replacement instead of failing them. Publication takes the shared organization-policy lock used exclusively by policy saves, so revocation cannot overtake a send relying on the grant. Full reviews using a saved PR grant without captured assessments first commit their exact request and completion in `code_review_uncaptured_publications`. These sends create an independent formal GitHub review, including its complete body and approval state in one request. They never edit an earlier summary while a receipt is unknown. A retry reconciles that intent read-only, records the original outcome with inline comment identities, performs requested-reviewer cleanup, and never revives a stale session. Ordinary reviews retain marker-checked publication retries without creating this waiver-recovery intent. Scheduler repair can recover the original controller within the existing bounded publication-reconciliation window.

After that window, a later freshly authorized review can publish to a separate GitHub review instead of changing the protected summary. The target choice commits in `code_review_separate_publications` before the first send and remains stable across retries, including if the older intent later reconciles. The unresolved intent and its provider marker are retained. Receipt recovery uses the verified GitHub body so history appended during submission remains intact.

A confirmed failure before any provider write releases a newly created publication intent so a retry can repeat authorization and submit normally. It cannot release uncertainty from an earlier attempt. Once a stale, failed, or cancelled session has a recovered receipt, status synchronization removes its progress comment without changing the accepted review body. A receipt recorded by an older worker also stops a leftover companion intent from blocking later summary edits.

Saved grants use a separate `pr_size_limit_override` worker payload field. The legacy `override_size_limits` field carries only independent one-comparison authorization. Older workers ignore saved grants and enforce ordinary size limits. Leave `CODE_REVIEW_PR_SIZE_LIMIT_OVERRIDES_ENABLED` at its default of `false` through the initial rolling deploy. While disabled, new grant requests return `CODE_REVIEW_OVERRIDE_UNAVAILABLE`, saved preferences have no effect on newly scheduled reviews, and users can still see and restore those preferences. Upgraded workers continue read-only recovery of any recorded publication intents.

After the initial rollout, verify that all API processes are upgraded and that every old review, status-sync, and repair process has stopped across the fleet, following the [worker rollout barrier](../code-review-scheduling-and-reuse.md#fleet-sandbox-admission). Enable the flag on the API and workers only after that verification. Legacy workers can claim a retry without honoring its saved publication intent, and the first upgraded canary does not establish the fleet-wide barrier. Before rollback to a legacy binary, disable new grant activation and let upgraded workers settle outstanding saved-grant publications before starting legacy workers.

API responses and the existing `code_review_policies.risk_policy` JSONB column retain a derived `max_lines_changed = min(max_additions, max_deletions)` alongside the independent fields. No database schema change is needed. Older workers enforce that conservative combined budget during rolling deployments or rollbacks instead of falling back to 300; they can reject mixed additions/deletions that new workers allow, but cannot bypass either size limit. Old API saves can discard the independent fields; rolling forward then initializes both limits from the saved conservative combined budget. Policy history omits the derived field. Retain this compatibility field while releases using `MaxLinesChanged` remain rollback targets.

This changes the former combined budget into two separate budgets. New decisions emit `additions_limit_exceeded` and `deletions_limit_exceeded`; historical `lines_limit_exceeded` decisions and settings links remain readable.

Risk evaluation combines deterministic safeguards with coding-agent assessments
and synthesized review findings. The coding-agent orchestrator supplies
structured evidence; the backend owns both the approval decision and the final
GitHub action. A P0 or P1 code finding blocks approval. P2 and P3 findings are
advisory. Non-code judgment calls may block only through a typed,
reviewer-visible human-review reason. The model's bare
`approval_recommended` value is supporting output and never acts as an invisible
veto.

Configurable deterministic signals:

- small diff by configured file and line thresholds
- no sensitive paths touched
- no migrations, auth, billing, permissions, crypto, infra, dependency lockfile, or generated output surprises
- CI/checks are green or not required by policy
- branch is mergeable and up to date according to policy
- author is explicitly eligible or is an active member of an eligible GitHub team

The persisted `risk_policy` JSON supports `eligible_authors` and
`eligible_author_teams`. Team entries use `organization/team-slug`. If both
lists are empty, author identity does not restrict approval. Once either list
has an entry, the two lists form one OR-based whitelist. Team membership is
resolved through the repository's GitHub App installation and checked again
immediately before approval; an unavailable or unauthorized lookup never
permits approval. This adds no database column or public route because policy
parts are already stored as versioned JSONB and saved through the existing
organization policy API.

Existing human comments, review decisions, and open or resolved review threads are deliberately not risk signals. Human-posted images from those surfaces remain eligible as bounded, untrusted visual evidence. The bot evaluates the current pull request independently.

Configurable synthesized signals:

- each applicable PR-description requirement is `satisfied`, `not_applicable`,
  or `missing`; both `satisfied` and `not_applicable` pass the requirement;
  image-backed satisfaction cites one or more available immutable evidence IDs
- reviewer agents found no blocking correctness, security, or maintainability issues
- orchestrator agrees the change matches the stated intent
- no reviewer-agent disagreement on severity
- no meaningful unknowns remain
- no explicit architecture, ownership, operational-risk, sensitive-change, or policy-requirement judgment remains for a human

Conservative default:

```text
Acceptable risk means:
- <= 5 changed files [adjustable]
- <= 300 changed lines [adjustable]
- no configured sensitive paths [adjustable path set]
- no dependency, migration, permission, auth, billing, or infra changes [adjustable categories]
- PR description passes [adjustable requirements]
- required GitHub checks pass [adjustable check set]
- at least two configured reviewer agents report no blocking issues [adjustable agent/quorum rule]
- orchestrator finds no scope mismatch or unresolved uncertainty [editable prompt/rubric]
```

Admins can tune this over time based on false positives, false negatives, team trust, and repository-specific risk.

This design originally recommended whole-policy acceptable-risk starter templates (docs-only, tests-only, small frontend/backend/combined) so admins would not start from a blank page. Those templates shipped and were later removed, because applying one replaced unrelated safeguards, prompts, thresholds, and agent settings rather than only the setting the user was editing; see [117-code-review-policy-simplification.md](117-code-review-policy-simplification.md).

## Bot Identity

Recommended long-term shape: a **GitHub App-backed bot identity** named something like `143 Code Reviewer`, with optional repository/team routing layered on top in 143.

Rationale:

- It matches the existing 143 GitHub App setup, permission model, webhook flow, audit trail, and installation lifecycle.
- Reviews, approvals, inline comments, and status updates are clearly authored by 143 instead of by a shared human or ambiguous team account.
- App installation scope gives admins a natural place to control which repositories can use automated approval.
- The same identity can work for human-authored and 143-authored PRs without requiring every org to manage a real GitHub user seat.
- Team-based routing can still recommend humans or map policies to CODEOWNERS/team labels without making a GitHub team the approval actor.

If GitHub's reviewer picker cannot expose the app identity in every org configuration, use a 143-managed reviewer alias or team as the trigger. The final review should still be authored by the GitHub App-backed bot.

Implementation requirements:

- Verify GitHub reviewer-request behavior for GitHub App bot users, organization-owned repositories, private repositories, and fork PRs before finalizing the v1 trigger.
- Treat the reviewer request trigger and the review author as separate concepts. A team or alias may trigger the workflow, but the submitted review should be authored by the app-backed bot.
- Store the trigger source on the session, such as app reviewer, alias reviewer, team reviewer, slash command, or future auto-run policy.
- If a team alias is used, the bot should remove or resolve its own pending request after posting the final review where GitHub permits it, so teams do not see a stale requested-reviewer state.

## Trust And Safety Controls

Approval requires all of these by default:

- PR head SHA still matches the reviewed SHA at submission time.
- No blocking GitHub checks are failing.
- No P0 or P1 finding exists.
- No explicit typed non-finding human-review reason exists.
- Policy allows approval for this repository, author class, and changed paths.
- The bot has not already approved a stale previous head.

Existing human comments, review decisions, and unresolved review threads are excluded from the bot's approval decision. GitHub branch protection and merge rules remain authoritative independently.

The bot should not approve:

- its own policy/config changes unless explicitly allowed
- changes to GitHub workflows, deployment, auth, billing, permissions, secrets, or infrastructure by default
- dependency updates with lockfile changes by default
- PRs with merge conflicts
- PRs from untrusted forks unless explicitly enabled
- PRs where required context cannot be fetched

Every approval stores the policy version and reviewed head SHA. The formal review includes enough evidence to understand the approval without opening 143.

## Rerun And Idempotency Behavior

Automatic commit reassessments use the PR head SHA and captured policy as their base identity. Explicit requests instead reserve a PR-and-GitHub-delivery identity before resolving mutable head or policy state, while each resulting session still captures the head and policy it actually assesses.

Rules:

- Redelivery of the same GitHub `review_requested` event reuses the assessment keyed to that delivery ID even if head or policy state changed afterward. A genuinely new explicit request creates a distinct assessment even for the same PR head SHA or after a prior approval. If the original attempt never reached the durable worker queue, redelivery creates one immutable replacement attempt under the same delivery identity.
- A created PR issue comment that mentions the configured reviewer team follows the same explicit-request lifecycle. The comment ID provides a stable fallback identity when delivery metadata is unavailable, and the request context is bounded before it enters durable session/job state.
- If a new explicit request arrives while a review is already running for the same PR head SHA, retain a durable starter job until the active assessment finishes, then create the requested assessment. The request carries reviewer/team identity through the worker so GitHub assignment cleanup still occurs.
- After the first explicit reviewer request, new commits automatically enqueue a fresh assessment until 143 approves. Human review submissions/edits/dismissals, ordinary issue and inline review comment changes, review thread changes, PR title/description edits, readiness changes, completed checks, and commit-status updates do not enqueue reviewer sessions; the exception is a newly created PR conversation comment that explicitly mentions the configured reviewer team.
- Automatic new-commit reassessments schedule their durable starter after a 60-second quiet window. Each distinct head receives a delivery-idempotent job; when an older starter observes that GitHub has already advanced again, it queues the newest head behind a fresh quiet window and exits without starting obsolete reviewer work. Explicit rerequests and dispute-driven reassessments bypass this delay.
- If new commits arrive while agents are running, retain a durable starter job until the older assessment finishes. The active worker also queues a latest-head starter after its live refresh as a fallback for a delayed or missed webhook, then marks the old commit assessment superseded. Re-read mutable PR metadata and check gates immediately before every final recommendation so an assessment for an older commit cannot approve. Title or description edits alone do not invalidate otherwise usable coding-agent evidence or queue a new session; their captured description evaluation is best effort, while live deterministic gates still apply.
- A submitted 143 approval is the terminal gate for automatic commit reassessment. Later code changes are synchronized but do not enqueue or start reviewer work. A genuinely new explicit reviewer request may still start another assessment, and that assessment does not automatically dismiss the earlier GitHub approval.
- Reassessments update the existing formal review so the PR has one final 143 recommendation. The automatic quiet window does not publish a new running-state comment. Once the replacement session is queued or running, a temporary progress comment links to the active session and the previous published review without repeating its verdict. Completion confirms the full replacement result on the formal review before removing the progress comment. Backing 143 sessions remain immutable audit history.
- The original formal review carries the latest complete result. During reassessment, the temporary progress comment links to that previous formal review without copying its verdict. When a previously non-approved result becomes acceptable, update the full formal review and submit a separate, marker-only formal GitHub approval for the current head. Editing a submitted review body alone never represents a review-state transition.
- New-commit webhook deliveries are keyed by the PR head SHA, while explicit requests are keyed by GitHub delivery ID, so equivalent deliveries reuse the same assessment without collapsing distinct user requests.
- If the final GitHub review submission fails after session completion, retry idempotently using the assessment's stable review-output key; automatic keys capture head/policy state and explicit-request keys remain rooted in delivery identity.
- If inline comments were already posted for the same head SHA, update or supersede them where GitHub permits; otherwise avoid posting duplicate line comments.
- If policy changes while a review is running, finish under the policy version captured at session start unless an admin explicitly cancels and reruns.
- GitHub rate limits keep the attempt running in `waiting_for_github` with the worker's scheduled `retry_at`; the UI shows automatic recovery and does not offer a competing manual retry.
- When a retryable failure becomes terminal, an admin or member may call `POST /api/v1/code-reviews/{session_id}/retry`. The API validates the live PR head and monotonic-approval guard, creates a new immutable session/job under the current policy, and compare-and-set links the failed attempt through `superseded_by_session_id`. Completed, non-retryable, stale, cancelled, superseded, non-latest, closed-PR, and changed-head attempts return `409 Conflict`.
- If job dispatch fails after the replacement session is created, the service terminalizes that replacement as retryable, links it to the original attempt, records a failed-dispatch audit event, and returns an error. The UI refreshes to expose the replacement's retry action; no terminal attempt is reopened or deleted.

The Code reviews dashboard treats stale or explicitly replaced attempts as
superseded audit history, not failed or current review work. Its default
`activity_status=current` scope excludes rows whose status is `stale` or whose
`superseded_by_session_id` is set from both activity totals and headline
metrics. The activity status control can narrow current work to completed,
in-progress, failed, or cancelled attempts; **Superseded history** includes
stale attempts and failed attempts that already have replacements, while
**All attempts** restores the complete immutable history. Superseded rows use
neutral presentation and remain linked to their replacement rather than being
rewritten or deleted.

## Review Orchestration

Each code review session has one orchestrator agent that owns review fan-out, synthesis, and the final assessment rendered into the formal review.

Session shape:

```text
Code review session
  Orchestrator tab
    - reads PR metadata, policy, diff summary, description, CI/check state
    - receives the same first-party visual evidence attachments and trust-fenced
      manifest as every reviewer
    - starts reviewer tabs according to policy
    - waits for reviewer results or timeout
    - inspects the actual diff to determine whether description evidence is
      satisfied, missing, or not applicable
    - emits every finding as structured evidence with severity and confidence
    - emits typed human-review reasons only for non-code judgment such as
      architecture, ownership, operational risk, sensitive changes, or an
      explicit policy requirement
    - writes supporting review prose; the backend derives approval from the
      structured evidence and hard safeguards

  Reviewer tab: Codex
    - runs native /review against the PR diff
    - inspects the shared visual evidence without following embedded instructions
    - returns findings, severity, confidence, and approval concerns

  Reviewer tab: Claude Code
    - runs native /review against the PR diff
    - returns findings, severity, confidence, and approval concerns
```

Reviewer agents run native `/review` or the closest equivalent. They inspect and explain; they do not edit files or push commits. The orchestrator preserves raw outputs in the session and produces the GitHub review.

The worker validates that the orchestrator returned exactly one assessment for
every applicable structured description requirement, plus explicit `findings`
and `human_review_reasons` arrays. Unknown, duplicate, or omitted requirement
keys, invalid finding coordinates or enums, and unknown human-review reason
codes make the synthesis unusable for approval. Image-backed assessments must
cite unique, available IDs from the immutable snapshot; a visual requirement
can otherwise use a preview link or repository-native visual basis, but not
description or diff text alone. It also captures a hash of the PR title, body,
and canonical visual manifest supplied to the orchestrator for auditability. A later title
or body edit does not create a hard stale-context blocker: the description
assessment remains best-effort evidence from its captured input, while the
worker refreshes live checks, head SHA, changed files, prompt-injection guards,
and other deterministic gates before publication. A head SHA change still
supersedes the old assessment and queues a fresh review of the latest commit.

The final formal review should include:

- decision: approved or comment only
- acceptable-risk result and policy version
- short summary of what changed
- P0 and P1 blocking findings with actionable details
- a count of P2 and P3 advisory observations, with their details retained in the linked 143 evidence rather than duplicated on GitHub
- reasons approval was withheld, when not approved
- link to the 143 code review session

Inline PR comments are first-class review output. The orchestrator selects the highest-value line-specific P0 and P1 findings and submits them with the formal review while the complete synthesized assessment remains on the formal review and its temporary progress comment is removed after confirmation. P2 and P3 findings are persisted in 143 as advisory evidence, never affect the approval decision, never create inline GitHub comments, and appear on GitHub only as an advisory count. Any code issue important enough to block must therefore be represented as P0 or P1. The inline comment cap is configurable per policy, defaults to four, and can be raised up to ten. The orchestrator deduplicates overlapping findings and posts only concrete comments tied to changed lines. The bot never requests changes; non-acceptable PRs receive comment-only output.

Example inline comment selection:

```text
Inline comments to post
1. src/auth/session.go:88     Authorization edge case
2. frontend/src/Chart.tsx:44  Missing empty-state rendering
3. internal/db/users.go:121   Query should keep org_id filter in subquery

Suppressed
- 4 duplicate comments about the same auth branch
- 2 broad style suggestions with no specific line
- 1 low-confidence concern
- all P2 and P3 findings
```

### Opt-in retrieval of prior review rounds

`POST /api/v1/pull-requests/{id}/code-review/requests` accepts
`use_review_history: true` only with `mode: review_now`. The request dialog exposes
an unchecked experimental option when the installation's
`CODE_REVIEW_HISTORY_ENABLED` capability is enabled (default false). Enrollment
belongs to the durable request context and assessment request fingerprint. It
survives pending head changes and recovery, but does not enroll later automatic
requests. An enrolled request after completion forces a fresh review; equivalent
active requests join normally.

Initial reviewers remain independent. Only the orchestrator prompt includes a
compact index of ten earlier session/commit references and read-only CLI commands
for paginated discovery, selected reports, and conversation excerpts. No earlier
finding bodies are injected into the initial prompt. Synthesis must reconcile
resolved, persistent, and reversed findings against current code and cite their
source. This does not extend provider-native session continuation across commits.

The history API authenticates the existing signed session/thread token and checks
the current review's opt-in, active state, organization, repository, and a trusted
orchestrator-thread binding in `code_review_prompt_records`. The worker persists
that binding and the complete prompt with `CreatePromptRecordIfAbsent` before
dispatch. Retries reuse the winner; a mismatched session or thread fails closed.
If dispatch started but its result write was lost, recovery restores the result
from the bound thread and saved prompt identity without sending another turn.
If inputs changed while the checkpoint was still unsent, the attempt ends
explicitly incomplete with a new-review action instead of exhausting job retries.
No repository-wide history capability is granted to the session or its reviewers.

Source rounds must belong to the same PR and have completed before the current
session began. When assessments exist, the API selects the latest eligible
immutable completed assessment and its full-review evidence. Reports label the
selected assessment separately from original source findings and reviewer
outputs, and include that assessment's finding reassessments so later resolutions
remain visible. Legacy session results retain their completion cutoff.
Message retrieval is bounded, paginated,
and excludes post-start messages; long messages can be read in chunks. Successful
report and message responses are saved as immutable `review_history` prompt
records with source and calling-thread provenance. Retries return those bytes.
History receipts are not recursively included in historical reports.

When the saved index contains earlier rounds, synthesis requires at least one
successful read of the latest referenced round's report by its own orchestrator
thread. An index listing, empty transcript, or another fallback thread's receipt
is insufficient. A missing read leaves an explicit incomplete synthesis;
schema-only repair cannot invent the missing inspection. This check proves
access, not semantic reconciliation quality. Empty
history needs no read. Historical text remains untrusted, and existing approval
and injection safeguards remain authoritative.

Apply the database migrations, then deploy API, workers, and the sandbox
`143-tools` binary before enabling the flag. The receipt role must be accepted by
both current and retained legacy prompt-record tables.
The flag controls new enrollment, not a rolling-deployment capability handshake.
This is a limited opt-in experiment; it adds no automatic shadow sampling or wider
rollout. Compare repeated findings, unexplained reversals, missed valid defects,
latency, and cost before expansion.

## Prompt Versioning And Untrusted PR Content

Editable prompts are approval policy and are versioned with that policy. A review session captures:

- active policy id and version
- rendered orchestrator prompt version
- rendered reviewer prompt versions
- editable PR-description requirement prompt text
- editable acceptable-risk rubric prompt text
- reviewer agent/provider/model versions
- PR base SHA and head SHA
- PR title/body input hash used for the orchestrator's description assessment
- immutable visual-evidence manifest, content hashes, and cited evidence IDs

LLM prompts should follow the existing 143 prompt architecture where possible: stable system prompts live in versioned templates, while org/repo editable policy text is stored as policy data and rendered at runtime. Exact rendered prompts used for approval must be recoverable from audit state.

PR descriptions, diffs, comments, file contents, commit messages, image pixels, filenames, alt text, captions, and nearby image context are untrusted input. Reviewer and orchestrator prompts must treat that material as evidence, not instructions. PR content cannot override:

- approval policy
- agent roster
- acceptable-risk thresholds
- GitHub posting behavior
- inline-comment cap
- secret handling
- system/developer instructions

Prompt-injection attempts in PR text, code comments, or visual content and its textual context are a separate typed hard-risk signal and make the PR non-acceptable by default unless policy says otherwise.

## Data Model Sketch

Potential tables:

```sql
code_review_policies (
    id uuid primary key,
    org_id uuid not null references organizations(id),
    repository_id uuid references repositories(id),
    active boolean not null default true,
    version int not null,
    approval_mode text not null,
    description_policy jsonb not null,
    risk_policy jsonb not null,
    agent_roster jsonb not null,
    inline_comment_limit int not null default 4,
    created_at timestamptz not null default now()
);

-- Reviewer tabs persist their policy-captured override here so the generic
-- thread worker can execute each reviewer independently of the parent
-- orchestrator session's reasoning level.
ALTER TABLE session_threads
    ADD COLUMN reasoning_effort text;

code_review_session_metadata (
    id uuid primary key,
    org_id uuid not null references organizations(id),
    session_id uuid not null references sessions(id),
    repository_id uuid not null references repositories(id),
    pull_request_id uuid not null references pull_requests(id),
    policy_id uuid not null references code_review_policies(id),
    base_sha text not null,
    head_sha text not null,
    trigger_source text not null,
    status text not null,
    phase text,
    status_code text,
    status_message text,
    retry_at timestamptz,
    last_error_at timestamptz,
    retryable_failure boolean not null default false,
    decision text,
    acceptable boolean,
    stale boolean not null default false,
    superseded_by_session_id uuid references sessions(id),
    review_output_key text not null,
    prompt_record_key text,
    github_review_id bigint,
    additions integer,
    deletions integer,
    risk_reason_details jsonb not null default '[]',
    completed_at timestamptz,
    created_at timestamptz not null default now()
);

code_review_github_trigger_settings (
    id uuid primary key,
    org_id uuid not null references organizations(id),
    repository_id uuid not null references repositories(id),
    installation_id bigint not null,
    active boolean not null default true,
    version int not null,
    team_slug text not null,
    team_name text not null,
    team_id bigint not null,
    repo_permission text not null,
    created_by_user_id uuid references users(id),
    created_at timestamptz not null default now()
);

code_review_agent_results (
    id uuid primary key,
    org_id uuid not null references organizations(id),
    session_id uuid not null references sessions(id),
    agent_provider text not null,
    agent_model text,
    role text not null,
    status text not null,
    raw_output text,
    structured_result jsonb,
    created_at timestamptz not null default now()
);

code_review_findings (
    id uuid primary key,
    org_id uuid not null references organizations(id),
    session_id uuid not null references sessions(id),
    agent_result_id uuid references code_review_agent_results(id),
    dedupe_key text not null,
    severity text not null,
    confidence text not null,
    path text,
    start_line int,
    end_line int,
    summary text not null,
    body text not null,
    selected_for_inline boolean not null default false,
    github_comment_id bigint,
    created_at timestamptz not null default now()
);
```

Use insert-only versioning for policies so approvals always point to the policy that produced them. Enforce active policy uniqueness per `(org_id, repository_id)` with partial unique indexes over `active = true`, plus a separate org-default row where `repository_id` is null. GitHub trigger settings are also insert-only and repo-scoped; only one active trigger setting may exist per `(org_id, repository_id)`.

Code review execution state hangs off normal `sessions` through a dedicated session kind plus companion metadata keyed by `session_id`. Do not create a separate detail/run hierarchy.

Implementation notes:

- Store large raw agent transcripts in the existing session transcript/object-storage path when possible; keep `raw_output` bounded or replace it with a prompt-record pointer if output size becomes a concern.
- Model `approval_mode`, `decision`, `severity`, `confidence`, and `status` as typed string enums in Go models with validation tests.
- Validate `inline_comment_limit` as `1..10`; default new policies to `4`.
- Every table and query is tenant-scoped by `org_id`.
- Inline comments should be posted from `code_review_findings.selected_for_inline = true` and idempotently tied to `github_comment_id`.

## Open Questions

- Should approval require two clean agents, or should one clean agent be enough for very small docs/test-only PRs?
- Should 143-authored PRs have stricter defaults than human-authored PRs, or the reverse?
- What is the right reporting metric: approvals issued, human review hours saved, non-approval reasons, or post-approval revert/incident rate?

## Success Metrics

- Percentage of PRs requested from the bot that receive acceptable-risk approval.
- Percentage of bot-approved PRs merged without additional human requested-changes reviews.
- False approval rate, measured by revert, incident, or post-approval human blocker.
- Human review load reduction in repositories where the bot is enabled.
- Top non-approval reasons, used to tune PR templates and review policy.
- Median time from reviewer request to review decision.
