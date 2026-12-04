import { policyMerge, type PolicyPatch } from "@/lib/code-review-autosave";
import { beforeEach, describe, it, expect, vi } from "vitest";
import { act, type ReactNode } from "react";
import { CodeReviewDraftsContext, useCodeReviewDraftSession } from "@/contexts/code-review-drafts";
import { notifyManager, QueryClientProvider } from "@tanstack/react-query";
import { useQueryState } from "nuqs";
import { delay, http, HttpResponse } from "msw";
import { createTestQueryClient, fireEvent, renderWithProviders as renderWithBaseProviders, screen, userEvent, waitFor, within } from "@/test/test-utils";
import { server } from "@/test/mocks/server";
import { queryKeys } from "@/lib/query-keys";
import * as pollIntervals from "@/lib/poll-intervals";
import { ORG_MEMBERSHIP_REVOKED_EVENT, setActiveOrgId } from "@/lib/active-org";

beforeEach(() => setActiveOrgId("org-1"));

const toast = vi.hoisted(() => ({
  success: vi.fn(),
  info: vi.fn(),
  error: vi.fn(),
}));
const sse = vi.hoisted(() => ({
  onEvent: undefined as undefined | (() => void),
}));

vi.mock("@/lib/notify", () => ({ notify: toast }));

const summaryRenders = vi.hoisted(() => vi.fn());
vi.mock("@/components/code-review-overview", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/components/code-review-overview")>();
  return {
    ...actual,
    CodeReviewSummaryCards: (props: Parameters<typeof actual.CodeReviewSummaryCards>[0]) => {
      summaryRenders();
      return <actual.CodeReviewSummaryCards {...props} />;
    },
  };
});

import CodeReviewsPage from "./page";

function DashboardDrafts({ children, principal = "user-1", unauthorized = false }: {
  children: ReactNode;
  principal?: string | null;
  unauthorized?: boolean;
}) {
  const drafts = useCodeReviewDraftSession(principal ?? undefined, unauthorized);
  return <CodeReviewDraftsContext.Provider value={drafts}>{children}</CodeReviewDraftsContext.Provider>;
}

function renderWithProviders(
  ui: Parameters<typeof renderWithBaseProviders>[0],
  options?: Parameters<typeof renderWithBaseProviders>[1],
) {
  return renderWithBaseProviders(<DashboardDrafts>{ui}</DashboardDrafts>, { nuqsHasMemory: true, ...options });
}

// jsdom has no EventSource; stub the SSE hook so the live-refresh subscription
// is a no-op in tests (the list refreshes via React Query as usual). Mirrors
// the eval batch page test.
vi.mock("@/lib/use-resource-sse", async () => {
  const actual = await vi.importActual<typeof import("@/lib/use-resource-sse")>("@/lib/use-resource-sse");
  return {
    ...actual,
    useResourceSSE: ({ onEvent }: { onEvent: () => void }) => {
      sse.onEvent = onEvent;
      return { healthy: true };
    },
  };
});
import type {
  CodingCredentialSummary,
  CodeReviewAnalytics,
  CodeReviewAssessmentSummary,
  CodeReviewEvidence,
  CodeReviewDispute,
  CodeReviewGitHubTriggerResponse,
  CodeReviewListItem,
  CodeReviewPolicyConfig,
  CodeReviewPolicyRecord,
  CodeReviewPolicyComparison,
  CodeReviewPolicyVersionSummary,
  CodeReviewResolvedPolicy,
  CodeReviewStats,
  CodeReviewPromptExamplesResponse,
  GitHubRepositoryClaimCandidate,
  ListResponse,
  OpenCodeModelInfo,
  Repository,
  RepositoryPolicyPatch,
  RepositoryReviewPolicy,
  SingleResponse,
  User,
} from "@/lib/types";

const repo: Repository = {
  id: "repo-1",
  org_id: "org-1",
  integration_id: "int-1",
  github_id: 143,
  full_name: "acme/api",
  default_branch: "main",
  private: true,
  clone_url: "https://github.com/acme/api.git",
  installation_id: 123,
  status: "active",
  settings: {},
  created_at: "2026-06-26T12:00:00Z",
  updated_at: "2026-06-26T12:00:00Z",
};

const policy: CodeReviewResolvedPolicy = {
  org_id: "org-1",
  source: "organization",
  config: {
    enabled: true,
    approval_mode: "comment_only",
    review_instructions: "",
    automated_approval_policy: "Automatically approve routine, well-tested changes when safe.",
    description_policy: {
      requirements: [
        {
          key: "description",
          title: "Understandable description",
          prompt: "Explain intent.",
          required: true,
          evidence_kind: "general",
          applies_when: { kind: "all" },
        },
        {
          key: "testing",
          title: "Testing evidence",
          prompt: "Show validation.",
          required: true,
          evidence_kind: "general",
          applicability: "nontrivial",
          applies_when: {
            kind: "nontrivial",
            min_files_changed: 2,
            min_lines_changed: 31,
          },
        },
      ],
    },
    risk_policy: {
      max_files_changed: 5,
      max_additions: 300,
      max_deletions: 300,
      semantic_dedupe_cooldown_seconds: 900,
      stop_after_deterministic_failure: false,
      require_passing_checks: true,
      exclude_sensitive_paths: true,
      sensitive_paths: ["*auth*"],
      allowed_path_patterns: ["internal/**"],
      blocked_path_patterns: ["migrations/**"],
      required_checks: ["lint", "test"],
      eligible_authors: ["anya"],
      eligible_author_teams: ["acme/platform"],
      require_up_to_date: false,
      allow_forks: false,
    },
    agent_roster: {
      reviewers: ["codex", "claude_code"],
      orchestrator: "claude_code",
      reviewer_models: ["gpt-5.4", "claude-sonnet-4-6"],
      reviewer_reasoning_efforts: ["high", "high"],
      orchestrator_model: "claude-sonnet-4-6",
      reasoning_effort: "high",
      disagreement_blocks: true,
      require_reviewer_quorum: 2,
      timeout_seconds: 1800,
    },
    inline_comment_limit: 4,
  },
};

const review: CodeReviewListItem = {
  id: "review-1",
  org_id: "org-1",
  session_id: "session-1",
  repository_id: "repo-1",
  pull_request_id: "pr-1",
  policy_id: "policy-1",
  base_sha: "base-sha",
  head_sha: "abcdef123456",
  from_fork: false,
  trigger_source: "app_reviewer",
  status: "completed",
  retryable_failure: false,
  retry_eligible: false,
  decision: "approved",
  acceptable: true,
  stale: false,
  review_output_key: "pr-1:abcdef:policy-1",
  github_review_id: 143428,
  completed_at: "2026-06-26T12:05:00Z",
  created_at: "2026-06-26T12:00:00Z",
  repository_name: "api",
  github_repo: "acme/api",
  github_pr_number: 428,
  github_pr_url: "https://github.com/acme/api/pull/428",
  github_review_url: "https://github.com/acme/api/pull/428#pullrequestreview-143428",
  pull_request_title: "Fix invoice rounding",
  pull_request_author: "anya",
};

const evidence: CodeReviewEvidence = {
  agent_results: [
    {
      id: "agent-result-1",
      org_id: "org-1",
      session_id: "session-1",
      agent_provider: "codex",
      role: "reviewer",
      status: "completed",
      raw_output: "No blocking issues found.",
      structured_result: { native_review: true, read_only: true },
      created_at: "2026-06-26T12:03:00Z",
    },
  ],
  findings: [
    {
      id: "finding-1",
      org_id: "org-1",
      session_id: "session-1",
      agent_result_id: "agent-result-1",
      dedupe_key: "src/app.ts:12",
      severity: "medium",
      confidence: "high",
      path: "src/app.ts",
      start_line: 12,
      summary: "Clarify branch name",
      body: "The branch name could be more descriptive.",
      selected_for_inline: false,
      created_at: "2026-06-26T12:04:00Z",
    },
  ],
  risk_reason_codes: ["blocking_findings"],
  prompt_records: [
    {
      id: "record-1",
      org_id: "org-1",
      session_id: "session-1",
      record_key: "code-review-prompts/session-1/head/reviewer-01-codex",
      role: "reviewer",
      agent_provider: "codex",
      content: "Review this PR.",
      created_at: "2026-06-26T12:02:00Z",
    },
  ],
  visual_evidence: {
    version: 1,
    repository_id: "repo-1",
    repository: "acme/api",
    pull_request_number: 428,
    head_sha: "abcdef123456",
    captured_at: "2026-06-26T12:01:00Z",
    complete: true,
    overflow: true,
    omitted_source_count: 3,
    evidence: [
      {
        evidence_id: "ve_comment",
        source: {
          source_id: "ves_comment",
          surface: "issue_comment",
          provider_object_id: "991",
          source_url: "https://github.com/acme/api/pull/428#issuecomment-991",
          author_login: "outside-contributor",
          author_type: "User",
          created_at: "2026-06-26T11:59:00Z",
          image_index: 1,
          image_url: "https://github.com/user-attachments/assets/example",
          untrusted: true,
        },
        original_url: "https://github.com/user-attachments/assets/example",
        stored_url: "/api/v1/uploads/files/org-1/code-review-evidence/session-1/hash.png",
        content_sha256: "a".repeat(64),
        content_type: "image/png",
        byte_size: 2048,
        width: 640,
        height: 360,
        status: "available",
      },
      {
        evidence_id: "ve_review_comment",
        source: {
          source_id: "ves_review_comment",
          surface: "review_comment",
          provider_object_id: "992",
          source_url: "javascript:alert('untrusted evidence source')",
          author_login: "reviewer",
          author_type: "User",
          created_at: "2026-06-26T12:00:00Z",
          image_index: 1,
          image_url: "https://example.com/missing.png",
          untrusted: true,
        },
        original_url: "https://example.com/missing.png",
        status: "unavailable",
        failure_reason: "image is unavailable",
      },
    ],
  },
  cited_visual_evidence_ids: ["ve_comment"],
};

const reviewStats: CodeReviewStats = {
  reviews_completed: 128,
  automatically_approved: 92,
  needs_human_review: 21,
  median_turnaround_seconds: 480,
};

const reviewAnalytics: CodeReviewAnalytics = {
  summary: {
    prs_reviewed: 32,
    prs_with_completed_round: 28,
    approved_by_143: 17,
    not_approved: 11,
    approved_first_round: 10,
    median_rounds_to_approval: 2,
    average_rounds_to_approval: 2.5,
    p95_rounds_to_approval: 4,
    needs_human_review: 8,
    comment_only: 2,
    blocked: 0,
    approval_not_posted: 1,
    prs_with_failed_attempt: 2,
    prs_with_stale_attempt: 2,
    prs_with_change_breakdown: 20,
    median_additions: 70,
    median_deletions: 26,
    prs_with_findings: 9,
    prs_with_blocking_findings: 3,
    total_findings: 14,
  },
  approval_rounds: [
    { bucket: "round_1", prs: 10 },
    { bucket: "round_2", prs: 5 },
    { bucket: "round_3", prs: 1 },
    { bucket: "round_4_plus", prs: 1 },
    { bucket: "not_yet_approved", prs: 15 },
  ],
  authors: [
    {
      author: "anya",
      prs_reviewed: 12,
      approved_by_143: 9,
      not_approved: 3,
      approved_first_round: 6,
      median_rounds_to_approval: 2,
      median_additions: 52,
      median_deletions: 20,
    },
    {
      author: "sam",
      prs_reviewed: 8,
      approved_by_143: 3,
      not_approved: 5,
      approved_first_round: 2,
      median_rounds_to_approval: 2,
      median_additions: 130,
      median_deletions: 60,
    },
  ],
  non_approval_reasons: [
    { code: "lines_limit_exceeded", prs: 5 },
    { code: "blocking_findings", prs: 3 },
  ],
  comment_requests_total: 7,
  comment_requests_by_user: [
    { github_login: "anya", requests: 5 },
    { github_login: "sam", requests: 2 },
  ],
};

const githubTriggerReady: CodeReviewGitHubTriggerResponse = {
  status: "ready",
  repository_id: "repo-1",
  repository_full_name: "acme/api",
  repository_status: "active",
  github_org: "acme",
  team_slug: "143-code-reviewer",
  team_name: "143 Code Reviewer",
  team_reviewer: "@acme/143-code-reviewer",
  repo_permission: "pull",
  trigger: {
    id: "trigger-1",
    org_id: "org-1",
    repository_id: "repo-1",
    installation_id: 123,
    active: true,
    version: 1,
    team_slug: "143-code-reviewer",
    team_name: "143 Code Reviewer",
    team_id: 143,
    repo_permission: "pull",
    created_at: "2026-06-26T12:00:00Z",
  },
};

function expectCreatedAfterDaysAgo(value: string | undefined, days: number): void {
  expect(value).toBeTruthy();
  const ageMs = Date.now() - Date.parse(value ?? "");
  expect(Math.abs(ageMs - days * 24 * 60 * 60 * 1000)).toBeLessThan(5 * 60 * 1000);
}

function mockCodeReviewBaseHandlers(
  trigger: CodeReviewGitHubTriggerResponse = githubTriggerReady,
  onPolicyUpdate?: (config: CodeReviewPolicyConfig, source?: string) => void,
  initialConfig: CodeReviewPolicyConfig = policy.config,
) {
  // Autosave issues whole-config PUTs and refetches on settle, so the GET must
  // reflect the last saved config for optimistic values to stick across the
  // invalidation round-trip.
  let currentConfig: CodeReviewPolicyConfig = initialConfig;
  let disputes: CodeReviewDispute[] = [];
  server.use(
    http.get("/api/v1/auth/memberships", () => HttpResponse.json({ data: {
      active_org_id: "org-1", active_role: "admin", memberships: [
        { org_id: "org-1", org_name: "First workspace", role: "admin" },
        { org_id: "org-2", org_name: "Second workspace", role: "admin" },
      ],
    } })),
    http.get("/api/v1/repositories", () =>
      HttpResponse.json({
        data: [repo],
        meta: {},
      } satisfies ListResponse<Repository>),
    ),
    http.get("/api/v1/integrations", () =>
      HttpResponse.json({
        data: [{
          id: "int-1",
          org_id: "org-1",
          provider: "github",
          status: "active",
          github_app_installed: true,
          github_installation_id: 123,
          created_at: "2026-06-26T12:00:00Z",
        }],
        meta: {},
      }),
    ),
    http.get("/api/v1/users/me/github-status", () =>
      HttpResponse.json({
        connected: true,
        has_repo_scope: true,
        pr_authorship_mode: "user_preferred",
        pr_draft_default: false,
        account_requirement: "recommended",
        needs_reconnect: false,
      }),
    ),
    http.get("/api/v1/code-reviews", () =>
      HttpResponse.json({
        data: [review],
        meta: { total_count: 1 },
      } satisfies ListResponse<CodeReviewListItem>),
    ),
    http.get("/api/v1/code-reviews/stats", () =>
      HttpResponse.json({
        data: reviewStats,
      } satisfies SingleResponse<CodeReviewStats>),
    ),
    http.get("/api/v1/code-reviews/analytics", () =>
      HttpResponse.json({
        data: reviewAnalytics,
      } satisfies SingleResponse<CodeReviewAnalytics>),
    ),
    http.get("/api/v1/code-reviews/session-1", () => HttpResponse.json({ data: { ...review, policy_snapshot: { available: false } } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: { ...policy, capabilities: {} } })),
    http.get("/api/v1/code-reviews/session-1/evidence", () =>
      HttpResponse.json({
        data: evidence,
      } satisfies SingleResponse<CodeReviewEvidence>),
    ),
    http.get("/api/v1/code-reviews/session-1/disputes", () =>
      HttpResponse.json({ data: disputes, meta: {} } satisfies ListResponse<CodeReviewDispute>),
    ),
    http.get("/api/v1/code-review-disputes", () =>
      HttpResponse.json({ data: [], meta: {} } satisfies ListResponse<CodeReviewDispute>),
    ),
    http.post("/api/v1/code-reviews/session-1/disputes", async ({ request }) => {
      const body = await request.json() as { body: string; contested_reason_codes?: string[] };
      const dispute: CodeReviewDispute = {
        id: "dispute-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
        repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
        decision: "approved", filed_by_login: "anya", author_association: "MEMBER",
        author_is_pr_author: true, repository_visibility: "private", trusted: true, source: "app_ui",
        body: body.body, contested_reason_codes: body.contested_reason_codes ?? [], intake_status: "pending",
        reassessment_status: "not_requested", queue_signals: {}, queue_priority: 0,
        reply_status: "not_applicable", version: 1, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
      };
      disputes = [dispute];
      return HttpResponse.json({ data: dispute } satisfies SingleResponse<CodeReviewDispute>, { status: 201 });
    }),
    http.get("/api/v1/code-reviews/prompt-examples", () =>
      HttpResponse.json({ data: {
        review_instructions: [{ key: "balanced", title: "Balanced review", description: "Balanced", instructions: "Balanced instructions" }],
        automated_approval_policies: [{ key: "conservative_low_risk", title: "Conservative low-risk approval", description: "Conservative", policy: "Conservative approval policy" }],
      } } satisfies SingleResponse<CodeReviewPromptExamplesResponse>),
    ),
    http.post("/api/v1/code-reviews/policy-events", () => new HttpResponse(null, { status: 204 })),
    http.get("/api/v1/settings/opencode-models", () => HttpResponse.json({ data: [] } satisfies SingleResponse<OpenCodeModelInfo[]>)),
    http.get("/api/v1/code-review-policies", () =>
      HttpResponse.json({
        data: { ...policy, config: currentConfig },
      } satisfies SingleResponse<CodeReviewResolvedPolicy>),
    ),
    http.get("/api/v1/code-review-targets", () => HttpResponse.json({ data: [], meta: {} })),
    http.get("/api/v1/code-review-policies/versions", () =>
      HttpResponse.json({ data: [], meta: {} } satisfies ListResponse<CodeReviewPolicyVersionSummary>),
    ),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
      const body = (await request.json()) as { config: CodeReviewPolicyConfig; source?: string };
      // Match SavePolicy's canonicalization so invalidation returns the exact
      // prompt value the production backend persists.
      const merged = policyMerge(currentConfig as unknown as PolicyPatch, body.config as unknown as PolicyPatch) as unknown as CodeReviewPolicyConfig;
      currentConfig = { ...merged, review_instructions: merged.review_instructions.trim(), automated_approval_policy: merged.automated_approval_policy.trim() };
      onPolicyUpdate?.(currentConfig, body.source);
      return HttpResponse.json({
        data: {
          ...currentConfig,
          id: "policy-1",
          org_id: "org-1",
          active: true,
          version: 2,
          created_at: "2026-06-26T12:00:00Z",
        },
      } satisfies SingleResponse<CodeReviewPolicyRecord>);
    }),
    http.get("/api/v1/code-review-github-trigger", () =>
      HttpResponse.json({
        data: trigger,
      } satisfies SingleResponse<CodeReviewGitHubTriggerResponse>),
    ),
    http.get("/api/v1/code-review-github-triggers", () =>
      HttpResponse.json({ data: [trigger], meta: {} } satisfies ListResponse<CodeReviewGitHubTriggerResponse>),
    ),
  );
  return {
    getCurrentConfig: () => currentConfig,
  };
}

function repositoryPolicyFixture(repositoryID: string, overrides: Partial<RepositoryReviewPolicy> = {}): RepositoryReviewPolicy {
  const config = {
    ...policy.config,
    scheduling_policy: { automatic_re_review: true, quiet_period_seconds: 60, minimum_interval_seconds: 0 },
    continuation_policy: { enabled: true, automatic_evidence_rechecks: false },
  };
  return {
    repository_id: repositoryID,
    config,
    organization_config: config,
    overridden_keys: [],
    revision: { organization_version: 7, repository_version: 0 },
    effective_policy_id: "org-policy",
    effective_policy_version: 7,
    capabilities: { scheduling: true, conditional_recheck: true, repository_policy_writes: true },
    ...overrides,
  };
}

it.each(["debounce", "unmount"])("retains a pending prompt on %s after a legacy policy refetch", async (flush) => {
  mockCodeReviewBaseHandlers();
  const client = createTestQueryClient();
  const reviews = <DashboardDrafts><CodeReviewsPage /></DashboardDrafts>;
  const writes: unknown[] = [];
  let verified = true;
  let version = 1;
  let releaseSave!: () => void;
  const saving = new Promise<void>((resolve) => { releaseSave = resolve; });
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({
      data: { ...policy, org_id: verified ? "org-1" : undefined, policy: { version } },
    })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request, params }) => {
      writes.push({ org: params.orgID, body: await request.json() });
      if (writes.length === 1) await saving;
      return HttpResponse.json({ data: { org_id: "org-1", version: ++version } });
    }),
  );
  const { rerender } = renderWithBaseProviders(reviews, { queryClient: client, searchParams: { tab: "policy" } });
  try {
    const clear = await screen.findByRole("button", { name: "Restore recommended policy" });
    await waitFor(() => expect(clear).toBeEnabled());
    await userEvent.click(clear);
    await waitFor(() => expect(writes).toHaveLength(1));
    const prompt = within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
    act(() => {
      prompt.focus();
      fireEvent.change(prompt, { target: { value: "Pending approval guidance." } });
      verified = false;
      releaseSave();
    });
    await waitFor(() => expect(prompt).toBeDisabled());
    if (flush === "unmount") {
      rerender(<DashboardDrafts><h1>Sessions</h1></DashboardDrafts>);
      rerender(reviews);
    }
    const retry = await screen.findByRole("button", { name: "Retry draft" }, { timeout: 8_000 });
    expect(retry).toBeDisabled();
    expect(writes).toHaveLength(1);
    rerender(<DashboardDrafts><h1>Sessions</h1></DashboardDrafts>);
    verified = true;
    rerender(reviews);
    await act(async () => client.invalidateQueries({ queryKey: queryKeys.codeReviews.policy }));
    const verifiedRetry = await screen.findByRole("button", { name: "Retry draft" });
    await waitFor(() => expect(verifiedRetry).toBeEnabled());
    await userEvent.click(verifiedRetry);
    await waitFor(() => expect(writes.slice(1)).toEqual([{
      org: "org-1", body: { config: { automated_approval_policy: "Pending approval guidance." }, expected_version: 2, source: "manual" },
    }]));
  } finally {
    releaseSave();
  }
});

it.each([
  { access: "viewer", nextRole: "viewer", nextOrg: "org-1" },
  { access: "admin in another workspace", nextRole: "admin", nextOrg: "org-2" },
] as const)("retains a pending prompt when the editor loses access ($access)", async ({ nextRole, nextOrg }) => {
  mockCodeReviewBaseHandlers();
  const client = createTestQueryClient();
  let role: User["role"] = "viewer";
  let roleOrg = "org-1";
  const writes: unknown[] = [];
  server.use(
    http.get("/api/v1/auth/memberships", () => HttpResponse.json({ data: {
      active_org_id: roleOrg, active_role: role, memberships: [{ org_id: "org-1", org_name: "First workspace", role: "viewer" }],
    } })),
    http.get("/api/v1/auth/me", () => HttpResponse.json({ data: {
      id: "user-1", org_id: roleOrg, name: "Policy editor", email: "editor@example.com", role, created_at: "2026-01-01T00:00:00Z",
    } satisfies User })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
      writes.push(await request.json());
      return HttpResponse.json({ data: { org_id: "org-1", version: 1 } });
    }),
  );
  const reviews = <DashboardDrafts><CodeReviewsPage /></DashboardDrafts>;
  const { rerender } = renderWithBaseProviders(reviews, { queryClient: client, searchParams: { tab: "policy" } });
  const refreshRole = async (next: User["role"], org = "org-1") => {
    role = next;
    roleOrg = org;
    await act(async () => client.invalidateQueries({ queryKey: ["auth", "me"] }));
  };
  const prompt = await screen.findByDisplayValue(policy.config.automated_approval_policy);
  expect(prompt).toBeDisabled();
  await userEvent.type(prompt, "View-only change");
  await refreshRole("admin");
  await waitFor(() => expect(prompt).toBeEnabled());
  expect(prompt).toHaveValue(policy.config.automated_approval_policy);
  expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument();
  fireEvent.change(prompt, { target: { value: "Typed before role change." } });
  await refreshRole(nextRole, nextOrg);
  await waitFor(() => expect(prompt).toBeDisabled());
  rerender(<DashboardDrafts><h1>Sessions</h1></DashboardDrafts>);
  rerender(reviews);
  const blockedRetry = screen.queryByRole("button", { name: "Retry draft" });
  if (blockedRetry) expect(blockedRetry).toBeDisabled();
  expect(writes).toEqual([]);
  await refreshRole("admin");
  await userEvent.click(await screen.findByRole("button", { name: "Retry draft" }));
  await waitFor(() => expect(writes).toEqual([{
    config: { automated_approval_policy: "Typed before role change." }, expected_version: 0, source: "manual",
  }]));
});

it("flushes a pending organization prompt when URL scope changes without a focus event", async () => {
  const saved: string[] = [];
  mockCodeReviewBaseHandlers(undefined, (config) => { saved.push(config.automated_approval_policy); });
  const base = repositoryPolicyFixture(repo.id);
  server.use(http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: base })));
  function UrlScopeChange() {
    const [, setScope] = useQueryState("policy_repository_id");
    return <button type="button" onClick={() => void setScope(repo.id)}>Change URL scope</button>;
  }
  renderWithProviders(<><CodeReviewsPage /><UrlScopeChange /></>, { searchParams: { tab: "policy" } });
  const getField = () => within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
  await waitFor(() => expect(getField()).toBeEnabled());
  await act(async () => {
    const field = getField();
    field.focus();
    fireEvent.change(field, { target: { value: "Prompt typed immediately before leaving." } });
    expect(saved).toEqual([]);
    fireEvent.click(screen.getByRole("button", { name: "Change URL scope" }));
  });
  expect(await screen.findByRole("heading", { name: "acme/api" })).toBeInTheDocument();
  await waitFor(() => expect(saved).toEqual(["Prompt typed immediately before leaving."]));
});

it("keeps an unflushed prompt out of a fallback workspace and offers retry only in its original workspace", async () => {
  mockCodeReviewBaseHandlers();
  const writes: unknown[] = [];
  const policyReads: (string | null)[] = [];
  server.use(
    http.get("/api/v1/code-review-policies", ({ request }) => {
      const org = request.headers.get("X-Active-Org-ID");
      policyReads.push(org);
      return HttpResponse.json({
        data: { ...policy, org_id: org, config: { ...policy.config, automated_approval_policy: org === "org-2" ? "Workspace B prompt." : policy.config.automated_approval_policy } },
      });
    }),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ params, request }) => {
      writes.push({ routeOrg: params.orgID, activeOrg: request.headers.get("X-Active-Org-ID"), body: await request.json() });
      return HttpResponse.json({ data: { org_id: "org-1", version: 1 } });
    }),
  );
  const queryClient = createTestQueryClient();
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" }, queryClient });
  const getField = () => within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
  await waitFor(() => expect(getField()).toHaveValue(policy.config.automated_approval_policy));
  act(() => {
    getField().focus();
    fireEvent.change(getField(), { target: { value: "Workspace A unsaved prompt." } });
    setActiveOrgId(null);
    queryClient.removeQueries({ queryKey: queryKeys.codeReviews.policy });
  });
  expect(getField()).toBeDisabled();
  expect(writes).toEqual([]);
  act(() => setActiveOrgId("org-2"));
  await waitFor(() => expect(policyReads).toContain("org-2"));
  await waitFor(() => expect(getField()).toHaveValue("Workspace B prompt."));
  expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument();
  expect(writes).toEqual([]);
  act(() => {
    setActiveOrgId("org-1");
    queryClient.removeQueries({ queryKey: queryKeys.codeReviews.policy });
  });
  const retry = await screen.findByRole("button", { name: "Retry draft" });
  await waitFor(() => expect(retry).toBeEnabled());
  fireEvent.click(retry);
  await waitFor(() => expect(writes).toEqual([{
    routeOrg: "org-1",
    activeOrg: "org-1",
    body: {
      config: { automated_approval_policy: "Workspace A unsaved prompt." },
      expected_version: 0,
      source: "manual",
    },
  }]));
});

it.each([
  { name: "membership revocation", revoked: true },
  { name: "an ordinary permission rejection", revoked: false },
])("offers scoped retry only for $name when PATCH returns forbidden", async ({ revoked }) => {
  mockCodeReviewBaseHandlers();
  toast.error.mockClear();
  const writes: Array<{ routeOrg: string; activeOrg: string | null; prompt: string }> = [];
  server.use(
    http.get("/api/v1/code-review-policies", ({ request }) => {
      const org = request.headers.get("X-Active-Org-ID");
      return HttpResponse.json({ data: { ...policy, org_id: org } });
    }),
    http.patch<{ orgID: string }>("/api/v1/organizations/:orgID/code-review-policy", async ({ params, request }) => {
      const body = (await request.json()) as { config: { automated_approval_policy: string } };
      writes.push({ routeOrg: params.orgID, activeOrg: request.headers.get("X-Active-Org-ID"), prompt: body.config.automated_approval_policy });
      return writes.length === 1
        ? HttpResponse.json({ error: { code: "FORBIDDEN", message: "Insufficient permissions" } }, {
          status: 403,
          headers: revoked ? { "X-Org-Membership-Revoked": "1" } : {},
        })
        : HttpResponse.json({ data: { org_id: "org-1", version: 1 } });
    }),
  );
  const queryClient = createTestQueryClient();
  const resetWorkspace = vi.fn(() => {
    setActiveOrgId(null);
    queryClient.clear();
  });
  window.addEventListener(ORG_MEMBERSHIP_REVOKED_EVENT, resetWorkspace);
  try {
    renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" }, queryClient });
    const getField = () => within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
    await waitFor(() => expect(getField()).toBeEnabled());
    act(() => {
      getField().focus();
      fireEvent.change(getField(), { target: { value: "Workspace A pending edit." } });
      fireEvent.blur(getField());
    });
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Insufficient permissions"));
    const originWrite = { routeOrg: "org-1", activeOrg: "org-1", prompt: "Workspace A pending edit." };
    expect(writes).toEqual([originWrite]);
    if (revoked) {
      expect(resetWorkspace).toHaveBeenCalledTimes(1);
      act(() => setActiveOrgId("org-2"));
      await waitFor(() => expect(getField()).toBeEnabled());
      expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument();
      expect(writes).toEqual([originWrite]);
      act(() => {
        setActiveOrgId("org-1");
        queryClient.clear();
      });
      const retry = await screen.findByRole("button", { name: "Retry draft" });
      await waitFor(() => expect(retry).toBeEnabled());
      fireEvent.click(retry);
      await waitFor(() => expect(writes).toEqual([originWrite, originWrite]));
    } else {
      expect(resetWorkspace).not.toHaveBeenCalled();
      expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument();
    }
  } finally {
    window.removeEventListener(ORG_MEMBERSHIP_REVOKED_EVENT, resetWorkspace);
  }
});

it("retains a scoped draft when the write route is unavailable without falling back to an unscoped write", async () => {
  mockCodeReviewBaseHandlers();
  const scopedWrites: string[] = [];
  const legacyWrites = vi.fn();
  let routeAvailable = false;
  server.use(
    http.patch("/api/v1/code-review-policies", () => {
      legacyWrites();
      return HttpResponse.json({ data: { version: 1 } });
    }),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ params, request }) => {
      const body = (await request.json()) as { config: { automated_approval_policy: string } };
      scopedWrites.push(`${params.orgID}: ${body.config.automated_approval_policy}`);
      return routeAvailable
        ? HttpResponse.json({ data: { org_id: "org-1", version: 1 } })
        : new HttpResponse("404 page not found", { status: 404 });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
  const getField = () => within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
  await waitFor(() => expect(getField()).toBeEnabled());
  act(() => {
    getField().focus();
    fireEvent.change(getField(), { target: { value: "Policy during rollout." } });
    fireEvent.blur(getField());
  });
  const retry = await screen.findByRole("button", { name: "Retry draft" });
  await waitFor(() => expect(retry).toBeEnabled());
  expect(scopedWrites).toEqual(["org-1: Policy during rollout."]);
  expect(legacyWrites).not.toHaveBeenCalled();
  routeAvailable = true;
  fireEvent.click(retry);
  await waitFor(() => expect(scopedWrites).toEqual(["org-1: Policy during rollout.", "org-1: Policy during rollout."]));
  expect(legacyWrites).not.toHaveBeenCalled();
});

it("restores confirmed guidance when the administrator discards a rejected prompt", async () => {
  mockCodeReviewBaseHandlers();
  const guidance = "Last confirmed organization guidance.";
  const writes: unknown[] = [];
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, config: { ...policy.config, automated_approval_policy: guidance } } })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
      writes.push(await request.json());
      return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", message: "Policy changed" } }, { status: 409 });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
  const field = within(await screen.findByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
  await waitFor(() => expect(field).toBeEnabled());
  act(() => { field.focus(); fireEvent.change(field, { target: { value: "Rejected guidance." } }); fireEvent.blur(field); });
  await userEvent.click(await screen.findByRole("button", { name: "Discard draft" }));
  await waitFor(() => expect(field).toHaveValue(guidance));
  expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument();
  expect(writes).toHaveLength(1);
});

it.each([
  { section: "Approval criteria", label: "Files changed", expectedPatch: { risk_policy: { max_files_changed: 17 } } },
  { section: "Review scheduling", label: "Wait after changes value", expectedPatch: { scheduling_policy: { quiet_period_seconds: 1020 } } },
  { section: "Review scheduling", label: "Minimum interval between automatic reviews value", expectedPatch: { scheduling_policy: { minimum_interval_seconds: 1020 } } },
])("retains a pending numeric policy edit when the save refresh fails ($label)", async ({ section, label, expectedPatch }) => {
  mockCodeReviewBaseHandlers();
  const queryClient = createTestQueryClient();
  let readStatus = 200;
  let releaseSave!: () => void;
  const firstSave = new Promise<void>((resolve) => { releaseSave = resolve; });
  const writes: unknown[] = [];
  server.use(
    http.get("/api/v1/code-review-policies", () => readStatus === 200
      ? HttpResponse.json({ data: { ...policy, capabilities: { scheduling: true }, policy: { version: writes.length ? 2 : 1 } } })
      : HttpResponse.json({ error: { code: "UNAVAILABLE", message: "Refresh failed" } }, { status: readStatus })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request, params }) => {
      writes.push({ org: params.orgID, body: await request.json() });
      if (writes.length === 1) await firstSave;
      return HttpResponse.json({ data: { org_id: "org-1", version: 2 } });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { queryClient, searchParams: { tab: "policy" } });
  try {
    await userEvent.click(await screen.findByRole("button", { name: new RegExp(section, "i") }));
    const field = screen.getByRole("spinbutton", { name: label });
    const clear = screen.getByRole("button", { name: "Restore recommended policy" });
    await waitFor(() => expect(clear).toBeEnabled());
    await userEvent.click(clear);
    await waitFor(() => expect(writes).toHaveLength(1));
    act(() => {
      fireEvent.change(field, { target: { value: "17" } });
      readStatus = 503;
      releaseSave();
    });
    const retry = await screen.findByRole("button", { name: "Retry draft" }, { timeout: 5000 });
    expect(retry).toBeDisabled();
    expect(writes).toHaveLength(1);
    readStatus = 200;
    await act(async () => queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.policy }));
    await waitFor(() => expect(retry).toBeEnabled());
    await userEvent.click(retry);
    await waitFor(() => expect(writes.slice(1)).toEqual([{
      org: "org-1", body: { config: expectedPatch, expected_version: 2, source: "manual" },
    }]));
  } finally {
    releaseSave();
  }
});

it.each(["retry", "discard"])("keeps an organization draft through a network failure during retry (%s)", async (outcome) => {
  mockCodeReviewBaseHandlers();
  const prompt = "Retain this guidance while offline.";
  const writes: unknown[] = [];
  let releaseRetry!: () => void;
  const retrying = new Promise<void>((resolve) => { releaseRetry = resolve; });
  server.use(http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
    writes.push(await request.json());
    if (writes.length === 1) return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", message: "Retry this draft" } }, { status: 409 });
    if (writes.length === 2) {
      await retrying;
      return HttpResponse.error();
    }
    return HttpResponse.json({ data: { org_id: "org-1", version: 2 } });
  }));
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
  const retryButton = () => screen.getByRole("button", { name: "Retry draft" });
  const field = within(await screen.findByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
  await waitFor(() => expect(field).toBeEnabled());
  act(() => { field.focus(); fireEvent.change(field, { target: { value: prompt } }); fireEvent.blur(field); });
  try {
    await userEvent.click(await screen.findByRole("button", { name: "Retry draft" }));
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(retryButton()).toBeDisabled();
    expect(screen.getByRole("button", { name: "Discard draft" })).toBeDisabled();
    const errorsBeforeFailure = vi.mocked(toast.error).mock.calls.length;
    releaseRetry();
    if (outcome === "retry") {
      await waitFor(() => expect(retryButton()).toBeEnabled());
      await userEvent.click(retryButton());
      const expected = { config: { automated_approval_policy: prompt }, expected_version: 0, source: "manual" };
      await waitFor(() => expect(writes).toEqual([expected, expected, expected]));
    } else {
      await waitFor(() => expect(vi.mocked(toast.error).mock.calls.slice(errorsBeforeFailure)).toContainEqual([
        "Policy saving is temporarily unavailable. Retry your draft when it is available.",
      ]));
      const discard = screen.getByRole("button", { name: "Discard draft" });
      expect(discard).toBeEnabled();
      await userEvent.click(discard);
      expect(writes).toHaveLength(2);
    }
    await waitFor(() => expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument());
  } finally {
    releaseRetry();
  }
});

it.each([false, true])("refreshes policy when a retried PATCH commits after returning (initial GET still pending: %s)", async (delayReturningRead) => {
  mockCodeReviewBaseHandlers();
  const clients = Array.from({ length: 3 }, createTestQueryClient);
  const workspace = (index: number) => <DashboardDrafts><QueryClientProvider key={index} client={clients[index]}><CodeReviewsPage /></QueryClientProvider></DashboardDrafts>;
  const writes: Array<{ org: string; header: string | null; expected_version: number; config: Partial<CodeReviewPolicyConfig> }> = [];
  let version = 1;
  let saved = { ...policy.config };
  let release!: () => void;
  const pending = new Promise<void>((resolve) => { release = resolve; });
  let holdReturningRead = false;
  let staleReadStarted = false;
  let releaseRead!: () => void;
  const staleRead = new Promise<void>((resolve) => { releaseRead = resolve; });
  server.use(
    http.get("/api/v1/code-review-policies", async ({ request }) => {
      const org = request.headers.get("X-Active-Org-ID");
      const snapshot = { ...policy, org_id: org, config: org === "org-1" ? saved : policy.config, policy: { version } };
      if (holdReturningRead && org === "org-1" && version === 2) {
        staleReadStarted = true;
        await staleRead;
      }
      return HttpResponse.json({ data: snapshot });
    }),
    http.patch<{ orgID: string }>("/api/v1/organizations/:orgID/code-review-policy", async ({ params, request }) => {
      const { expected_version, config } = await request.json() as typeof writes[number];
      writes.push({ org: params.orgID, header: request.headers.get("X-Active-Org-ID"), expected_version, config });
      if (writes.length === 1) {
        version = 2;
        return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", message: "Policy changed" } }, { status: 409 });
      }
      await pending;
      saved = { ...saved, ...config };
      return HttpResponse.json({ data: { ...saved, org_id: params.orgID, version: ++version } });
    }),
  );
  const user = userEvent.setup();
  const { rerender } = renderWithBaseProviders(workspace(0), { searchParams: { tab: "policy" } });
  const approvals = () => screen.getByRole("radio", { name: /Approve acceptable PRs/i });
  const retry = () => screen.getByRole("button", { name: "Retry draft" });
  const discard = () => screen.getByRole("button", { name: "Discard draft" });
  try {
    await waitFor(() => expect(approvals()).toBeEnabled());
    await user.click(approvals());
    await waitFor(() => expect(retry()).toBeEnabled());
    expect(within(screen.getByRole("region", { name: "Retained draft values" })).getByText("Approve acceptable PRs")).toBeVisible();
    await user.click(retry());
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(discard()).toBeDisabled();
    act(() => { setActiveOrgId("org-2"); rerender(workspace(1)); });
    await waitFor(() => expect(approvals()).toBeEnabled());
    expect(screen.queryByRole("button", { name: "Discard draft" })).not.toBeInTheDocument();
    holdReturningRead = delayReturningRead;
    act(() => { setActiveOrgId("org-1"); rerender(workspace(2)); });
    if (delayReturningRead) {
      await waitFor(() => expect(staleReadStarted).toBe(true));
    } else {
      await waitFor(() => expect(approvals()).toBeEnabled());
    }
    expect(retry()).toBeDisabled();
    expect(discard()).toBeDisabled();
    await user.click(discard());
    expect(retry()).toBeDisabled();
    await act(async () => release());
    await waitFor(() => expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument());
    expect(writes).toEqual([1, 2].map((expected_version) => ({
      org: "org-1", header: "org-1", expected_version, config: { approval_mode: "approve_acceptable" },
    })));
    expect(saved.approval_mode).toBe("approve_acceptable");
    await waitFor(() => expect(approvals()).toBeChecked());
    await act(async () => releaseRead());
    expect(clients[2].getQueryData(queryKeys.codeReviews.policy)).toMatchObject({ data: { policy: { version: 3 } } });
  } finally {
    release();
    releaseRead();
  }
});

it.each([false, true])("reconciles a lost PATCH response before retrying the remaining organization draft (partial=%s)", async (partial) => {
  mockCodeReviewBaseHandlers();
  const guidance = "  Already saved guidance.\n";
  const instructions = "Still pending instructions.";
  let saved = { ...policy.config };
  const writes: Array<Partial<CodeReviewPolicyConfig>> = [];
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, config: saved, policy: { version: writes.length ? 2 : 1 } } })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
      const { config } = await request.json() as { config: Partial<CodeReviewPolicyConfig> };
      writes.push(config);
      if (writes.length === 1) {
        saved = { ...saved, ...config, automated_approval_policy: config.automated_approval_policy?.trim() ?? saved.automated_approval_policy };
        return HttpResponse.error();
      }
      if (writes.length === 2) return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_WRITE_UNAVAILABLE", message: "Temporarily unavailable" } }, { status: 503 });
      if (writes.length === 3) return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_INVALID", message: "Invalid review instructions" } }, { status: 400 });
      saved = { ...saved, ...config };
      return HttpResponse.json({ data: { org_id: "org-1", version: 3 } });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
  const edit = async (area: string, value: string) => {
    const field = within(await screen.findByRole("region", { name: area })).getByRole("textbox");
    await waitFor(() => expect(field).toBeEnabled());
    act(() => { field.focus(); fireEvent.change(field, { target: { value } }); fireEvent.blur(field); });
  };
  await edit("Automated approval policy", guidance);
  const retry = () => screen.getByRole("button", { name: "Retry draft" });
  await screen.findByRole("button", { name: "Retry draft" });
  if (partial) {
    await userEvent.click(screen.getByRole("button", { name: "Add instructions" }));
    await edit("Additional review instructions (optional)", instructions);
    await screen.findByText("Temporarily unavailable");
  }
  await waitFor(() => expect(retry()).toBeEnabled());
  await userEvent.click(retry());
  if (partial) {
    await screen.findByText("Invalid review instructions");
    expect(screen.queryByText("Temporarily unavailable")).not.toBeInTheDocument();
    expect(writes[2]).toEqual({ review_instructions: instructions });
    await waitFor(() => expect(retry()).toBeEnabled());
    await userEvent.click(retry());
  }
  await waitFor(() => expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument());
  expect(writes).toEqual(partial
    ? [{ automated_approval_policy: guidance }, ...Array.from({ length: 3 }, () => ({ review_instructions: instructions }))]
    : [{ automated_approval_policy: guidance }]);
});

it.each([
  { workspaceRole: "admin", otherRole: "viewer" }, { workspaceRole: "viewer", otherRole: "admin" },
] as const)("uses the selected workspace $workspaceRole role for organization history", async ({ workspaceRole, otherRole }) => {
  mockCodeReviewBaseHandlers();
  const reads = vi.fn();
  server.use(
    http.get("/api/v1/auth/me", () => HttpResponse.json({ data: {
      id: "user-1", org_id: "org-2", name: "Policy editor", email: "editor@example.com", role: otherRole, created_at: "2026-01-01T00:00:00Z",
    } satisfies User })),
    http.get("/api/v1/auth/memberships", () => HttpResponse.json({ data: { active_org_id: "org-2", active_role: otherRole,
      memberships: [{ org_id: "org-1", org_name: "First workspace", role: workspaceRole }],
    } })),
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, capabilities: { repository_policy_writes: true } } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: repositoryPolicyFixture(repo.id) })),
    http.get("/api/v1/code-review-policies/versions", () => {
      reads();
      return HttpResponse.json({ data: [{ id: "policy-1", version: 1, active: true, summary: "Scoped history", changed_fields: [], created_at: "2026-06-25T09:00:00Z" }], meta: {} });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: workspaceRole === "admin" ? { tab: "policy", policy_repository_id: repo.id } : { tab: "policy" } });
  if (workspaceRole === "admin") {
    await userEvent.click(await screen.findByRole("button", { name: "Organization history" }));
    const history = within(await screen.findByRole("dialog", { name: "Review policy history" }));
    expect(await history.findByText(/Latest change: Scoped history/)).toBeInTheDocument();
  } else {
    await screen.findByText(/You have view-only access/);
    expect(screen.queryByRole("button", { name: /Last activity:/ })).not.toBeInTheDocument();
    expect(reads).not.toHaveBeenCalled();
  }
});

it("keeps organization history readable after an initial policy read failure", async () => {
  mockCodeReviewBaseHandlers();
  const version = { id: "policy-1", version: 1, active: true, summary: "Organization defaults saved",
    changed_fields: [], created_at: "2026-06-25T09:00:00Z" };
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ error: { code: "UNAVAILABLE", message: "Policy unavailable" } }, { status: 503 })),
    http.get("/api/v1/code-review-policies/versions", () => HttpResponse.json({ data: [version], meta: {} })),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
  await screen.findByText("Review policy could not be loaded");
  await userEvent.click(await screen.findByRole("button", { name: /Last activity:/ }));
  const history = within(await screen.findByRole("dialog", { name: "Review policy history" }));
  expect(history.getByText(/Latest change: Organization defaults saved/)).toBeInTheDocument();
  expect(history.queryByRole("button", { name: /restore/i })).not.toBeInTheDocument();
});

it.each(["queue", "policy"])("offers a retry when %s cannot resolve its workspace", async (tab) => {
  mockCodeReviewBaseHandlers();
  const memberships = vi.fn();
  server.use(http.get("/api/v1/auth/memberships", () => {
    memberships();
    return HttpResponse.json({ error: { code: "UNAVAILABLE", message: "Workspaces unavailable" } }, { status: 503 });
  }));
  setActiveOrgId(null);
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab } });
  await screen.findByText("The current workspace could not be loaded");
  const completedReads = memberships.mock.calls.length;
  await userEvent.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(memberships.mock.calls.length).toBeGreaterThan(completedReads));
});

it("keeps the reviews list cached after an organization guidance save", async () => {
  mockCodeReviewBaseHandlers();
  const queryClient = createTestQueryClient();
  const invalidate = vi.spyOn(queryClient, "invalidateQueries");
  renderWithProviders(<CodeReviewsPage />, { queryClient, searchParams: { tab: "policy" } });
  const field = within(await screen.findByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
  await waitFor(() => expect(field).toBeEnabled());
  invalidate.mockClear();
  act(() => { field.focus(); fireEvent.change(field, { target: { value: "Updated guidance." } }); fireEvent.blur(field); });
  await waitFor(() => expect(invalidate).toHaveBeenCalledWith({ queryKey: queryKeys.codeReviews.policyVersions }));
  expect(invalidate).not.toHaveBeenCalledWith({ queryKey: queryKeys.codeReviews.lists() });
});

it("keeps the last workspace policy and history read-only after a transient refresh failure", async () => {
  mockCodeReviewBaseHandlers();
  const queryClient = createTestQueryClient();
  const guidance = "Verified workspace instructions.";
  const version: CodeReviewPolicyVersionSummary = {
    id: "policy-1", version: 1, active: true, summary: "Organization defaults saved", changed_fields: [],
    created_at: "2026-06-25T09:00:00Z",
  };
  let status = 200;
  server.use(
    http.get("/api/v1/code-review-policies", () => status === 200
      ? HttpResponse.json({ data: { ...policy, config: { ...policy.config, review_instructions: guidance }, policy: { version: 1 } } })
      : new HttpResponse(null, { status })),
    http.get("/api/v1/code-review-policies/versions", () => HttpResponse.json({ data: [version], meta: {} })),
  );
  renderWithProviders(<CodeReviewsPage />, { queryClient, searchParams: { tab: "policy" } });
  const refresh = (next: number) => {
    status = next;
    return act(async () => { await queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.policy }); });
  };
  expect(await screen.findByDisplayValue(guidance)).toBeEnabled();
  await screen.findByRole("button", { name: /Last activity:/ });
  await refresh(503);
  await waitFor(() => expect(screen.getByDisplayValue(guidance)).toBeDisabled());
  await userEvent.click(screen.getByRole("button", { name: /Last activity:/ }));
  const history = within(await screen.findByRole("dialog", { name: "Review policy history" }));
  expect(history.getByText(/Latest change: Organization defaults saved/)).toBeInTheDocument();
  await userEvent.keyboard("{Escape}");
  await refresh(403);
  await waitFor(() => expect(screen.queryByDisplayValue(guidance)).not.toBeInTheDocument());
  expect(screen.queryByRole("button", { name: /Last activity:/ })).not.toBeInTheDocument();
  await refresh(503);
  expect(screen.queryByDisplayValue(guidance)).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: /Last activity:/ })).not.toBeInTheDocument();
  await refresh(200);
  await waitFor(() => expect(screen.getByDisplayValue(guidance)).toBeEnabled());
});

it("resolves blank approval guidance with the outcome in a single repository write", async () => {
  const user = userEvent.setup();
  mockCodeReviewBaseHandlers();
  const base = repositoryPolicyFixture(repo.id);
  let current = {
    ...base,
    config: { ...base.config, automated_approval_policy: "" },
    overridden_keys: ["automated_approval_policy"],
    revision: { organization_version: 7, repository_version: 4 },
  };
  const bodies: RepositoryPolicyPatch[] = [];
  server.use(
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: current })),
    http.get("/api/v1/repositories/repo-1/code-review-policy/versions", () => HttpResponse.json({ data: [], meta: {} })),
    http.patch("/api/v1/repositories/repo-1/code-review-policy", async ({ request }) => {
      bodies.push(await request.json() as RepositoryPolicyPatch);
      current = { ...current, config: { ...base.config, approval_mode: "approve_acceptable" }, overridden_keys: ["approval_mode"],
        revision: { ...current.revision, repository_version: 5 } };
      return HttpResponse.json({ data: current });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy", policy_repository_id: repo.id } });
  await user.click(await screen.findByRole("button", { name: "Customize Review outcome" }));
  await user.click(screen.getByRole("combobox", { name: "Review outcome" }));
  await user.click(await screen.findByRole("option", { name: "Approve acceptable changes" }));
  expect(screen.getByRole("button", { name: "Save repository changes" })).toBeDisabled();
  await user.click(screen.getByRole("button", { name: "Edit approval guidance" }));
  const guidance = await screen.findByRole("textbox", { name: "Auto-approval guidance" });
  await waitFor(() => expect(guidance).toHaveFocus());
  await act(async () => { fireEvent.change(guidance, { target: { value: "Ask for focused tests." } }); });
  expect(screen.getByText("Customize Review outcome.")).toBeInTheDocument();
  expect(screen.getByText("Update Auto-approval guidance.")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Save repository changes" })).toBeEnabled();
  await act(async () => { fireEvent.change(guidance, { target: { value: "" } }); });
  await user.click(screen.getByRole("button", { name: "Use organization guidance" }));
  await user.click(screen.getByRole("button", { name: "Save repository changes" }));
  await waitFor(() => expect(bodies).toEqual([{
    expected_revision: { organization_version: 7, repository_version: 4 },
    set: { approval_mode: "approve_acceptable" },
    inherit: ["automated_approval_policy"],
  }]));
});

it("allows releasing existing scheduling pins after scheduling is withdrawn", async () => {
  const user = userEvent.setup();
  mockCodeReviewBaseHandlers();
  const base = repositoryPolicyFixture(repo.id);
  server.use(
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: {
      ...base, capabilities: { ...base.capabilities, scheduling: false },
      overridden_keys: ["scheduling_policy.quiet_period_seconds"], revision: { ...base.revision, repository_version: 1 },
    } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy/versions", () => HttpResponse.json({ data: [], meta: {} })),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy", policy_repository_id: repo.id } });
  expect(await screen.findByRole("button", { name: "Edit Wait after changes (seconds)" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Customize Minimum interval between reviews (seconds)" })).toBeDisabled();
  await user.click(screen.getByRole("button", { name: "Use organization value for Wait after changes (seconds)" }));
  expect(screen.getByRole("button", { name: "Save repository changes" })).toBeEnabled();
});

it("keeps drafts in their policy scope and saves explicit empty, false, zero and equal values together", async () => {
  const user = userEvent.setup();
  mockCodeReviewBaseHandlers();
  const initial = repositoryPolicyFixture(repo.id);
  const config = { ...initial.config, risk_policy: { ...initial.config.risk_policy, blocked_path_patterns: ["  migrations/**  "] } };
  const base = { ...initial, config, organization_config: config };
  const bodies: RepositoryPolicyPatch[] = [];
  let releaseSave!: () => void;
  const pending = new Promise<void>((resolve) => { releaseSave = resolve; });
  let repositoryA = base;
  server.use(
    http.get("/api/v1/repositories", () => HttpResponse.json({
      data: [repo, { ...repo, id: "repo-2", full_name: "acme/mobile" }], meta: {},
    })),
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, capabilities: { repository_policy_writes: true } } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: repositoryA })),
    http.get("/api/v1/repositories/repo-2/code-review-policy", () => HttpResponse.json({ data: repositoryPolicyFixture("repo-2") })),
    http.get("/api/v1/repositories/repo-1/code-review-policy/versions", () => HttpResponse.json({ data: [], meta: {} })),
    http.patch("/api/v1/repositories/repo-1/code-review-policy", async ({ request }) => {
      bodies.push(await request.json() as RepositoryPolicyPatch);
      await pending;
      repositoryA = {
        ...base,
        revision: { organization_version: 7, repository_version: 1 },
        overridden_keys: Object.keys(bodies[0].set),
        config: {
          ...base.config, enabled: false,
          scheduling_policy: { ...base.config.scheduling_policy, quiet_period_seconds: 0 },
          risk_policy: { ...base.config.risk_policy, eligible_authors: [] },
        },
      };
      return HttpResponse.json({ data: repositoryA });
    }),
  );
  const choose = async (name: string) => {
    await user.click(await screen.findByRole("combobox", { name: "Policy scope" }));
    await user.click(await screen.findByRole("option", { name }));
  };
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy", repository: "repo-2" } });
  await choose("acme/api");
  await user.click(await screen.findByRole("button", { name: "Customize Additional review instructions" }));
  await user.click(screen.getByRole("button", { name: "Customize Code reviews enabled" }));
  await user.click(screen.getByRole("switch", { name: "Code reviews enabled" }));
  await user.click(screen.getByRole("button", { name: "Customize Wait after changes (seconds)" }));
  await act(async () => { fireEvent.change(screen.getByRole("spinbutton", { name: "Wait after changes (seconds)" }), { target: { value: "0" } }); });
  await user.click(screen.getByRole("button", { name: "Customize Eligible GitHub authors" }));
  await user.clear(screen.getByRole("textbox", { name: "Eligible GitHub authors" }));
  await user.click(screen.getByRole("button", { name: "Customize Blocked path patterns" }));
  await choose("acme/mobile");
  expect(await screen.findByRole("heading", { name: "acme/mobile" })).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Save repository changes" })).not.toBeInTheDocument();
  await choose("acme/api");
  expect(await screen.findByRole("spinbutton", { name: "Wait after changes (seconds)" })).toHaveValue(0);
  await user.click(screen.getByRole("button", { name: "Save repository changes" }));
  await waitFor(() => expect(bodies).toEqual([{
    expected_revision: base.revision,
    set: {
      review_instructions: "",
      enabled: false,
      "scheduling_policy.quiet_period_seconds": 0,
      "risk_policy.eligible_authors": [],
      "risk_policy.blocked_path_patterns": ["  migrations/**  "],
    },
    inherit: [],
  }]));
  await choose("acme/mobile");
  await act(async () => releaseSave());
  await choose("acme/api");
  expect(await screen.findByText("5 customized")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Save repository changes" })).not.toBeInTheDocument();
});

it("renders legacy organization policy and queue data without authorizing edits", async () => {
  mockCodeReviewBaseHandlers();
  const legacyPolicy = {
    ...policy,
    org_id: undefined,
    config: { ...policy.config, review_instructions: "Legacy organization instructions." },
    capabilities: { scheduling: true },
  };
  const write = vi.fn();
  let serveLegacy = true;
  const queryClient = createTestQueryClient();
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: serveLegacy ? legacyPolicy : { ...legacyPolicy, org_id: "org-1" } })),
    http.get("/api/v1/code-review-targets", () => HttpResponse.json({ data: [{
      title: "Legacy waiting review", github_repo: "acme/api", github_pr_number: 17, github_pr_url: "https://github.com/acme/api/pull/17",
      schedule: { id: "review-17", pull_request_id: "pr-17", automatic_paused: true, state: "paused", wait_reason: "manual_pause" },
    }], meta: {} })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", () => {
      write();
      return HttpResponse.json({ data: {} });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" }, queryClient });
  const instructions = await screen.findByDisplayValue("Legacy organization instructions.");
  expect(instructions).toBeDisabled();
  expect(screen.getByRole("button", { name: "Clear instructions" })).toBeDisabled();
  expect(screen.getByRole("radio", { name: /Approve acceptable PRs/i })).toBeDisabled();
  expect(screen.queryByText("Review policy could not be loaded")).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("tab", { name: "Queue" }));
  const queue = within(await screen.findByRole("table", { name: "Review queue" }));
  expect(queue.getByRole("link", { name: /Legacy waiting review/ })).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Resume automatic reviews" })).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Request Full Re-Review Now" })).not.toBeInTheDocument();
  serveLegacy = false;
  await act(async () => queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.policy }));
  expect(await queue.findByRole("button", { name: "Resume automatic reviews" })).toBeEnabled();
  serveLegacy = true;
  await act(async () => queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.policy }));
  await waitFor(() => expect(queue.queryByRole("button", { name: "Resume automatic reviews" })).not.toBeInTheDocument());
  expect(write).not.toHaveBeenCalled();
});

it("discards an in-flight legacy response after changing workspaces", async () => {
  mockCodeReviewBaseHandlers();
  let releaseOldPolicy: () => void = () => undefined;
  const oldPolicy = new Promise<void>((resolve) => { releaseOldPolicy = resolve; });
  const reads: Array<string | null> = [];
  server.use(http.get("/api/v1/code-review-policies", async ({ request }) => {
    const org = request.headers.get("X-Active-Org-ID");
    reads.push(org);
    if (org === "org-1") await oldPolicy;
    return HttpResponse.json({ data: {
      ...policy, org_id: undefined, config: { ...policy.config, review_instructions: `Instructions for ${org}.` },
    } });
  }));
  const queryClient = createTestQueryClient();
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" }, queryClient });
  await waitFor(() => expect(reads).toContain("org-1"));
  act(() => {
    setActiveOrgId("org-2");
    queryClient.clear();
  });
  expect(await screen.findByDisplayValue("Instructions for org-2.")).toBeDisabled();
  await act(async () => releaseOldPolicy());
  expect(screen.queryByDisplayValue("Instructions for org-1.")).not.toBeInTheDocument();
  expect(screen.getByDisplayValue("Instructions for org-2.")).toBeDisabled();
});

it.each(["committed", "stale cached", "stale in flight"])("refreshes a pending repository save after returning to a %s revision", async (returningRead) => {
  mockCodeReviewBaseHandlers();
  const clients = Array.from({ length: 3 }, createTestQueryClient);
  const base = repositoryPolicyFixture(repo.id);
  let current = base;
  const writes: RepositoryPolicyPatch[] = [];
  let release!: () => void;
  const response = new Promise<void>((resolve) => { release = resolve; });
  let releaseRead!: () => void;
  const slowRead = new Promise<void>((resolve) => { releaseRead = resolve; });
  let returning = false;
  let returningReadStarted = false;
  server.use(
    http.get("/api/v1/code-review-policies", ({ request }) => HttpResponse.json({
      data: { ...policy, org_id: request.headers.get("X-Active-Org-ID"), capabilities: { repository_policy_writes: true } },
    })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", async () => {
      const snapshot = current;
      if (returning && !returningReadStarted) {
        returningReadStarted = true;
        if (returningRead === "stale in flight") await slowRead;
      }
      return HttpResponse.json({ data: snapshot });
    }),
    http.get("/api/v1/repositories/repo-1/code-review-policy/versions", () => HttpResponse.json({ data: [], meta: {} })),
    http.patch("/api/v1/repositories/repo-1/code-review-policy", async ({ request }) => {
      const patch = await request.json() as RepositoryPolicyPatch;
      writes.push(patch);
      if (returningRead !== "committed") await response;
      current = { ...base, overridden_keys: ["review_instructions"], effective_policy_version: 1,
        revision: { ...base.revision, repository_version: 1 }, config: { ...base.config, review_instructions: String(patch.set.review_instructions) } };
      await response;
      return HttpResponse.json({ data: current });
    }),
  );
  const workspace = (i: number) => <DashboardDrafts><QueryClientProvider key={i} client={clients[i]}><CodeReviewsPage /></QueryClientProvider></DashboardDrafts>;
  const { rerender } = renderWithBaseProviders(workspace(0), { searchParams: { tab: "policy", policy_repository_id: repo.id } });
  const field = () => screen.getByRole("textbox", { name: "Additional review instructions" });
  try {
    await userEvent.click(await screen.findByRole("button", { name: "Customize Additional review instructions" }));
    fireEvent.change(field(), { target: { value: "First revision" } });
    await userEvent.click(screen.getByRole("button", { name: "Save repository changes" }));
    await waitFor(() => expect(writes).toHaveLength(1));

    act(() => { setActiveOrgId("org-2"); rerender(<DashboardDrafts><h1>Other workspace</h1></DashboardDrafts>); });
    returning = true;
    act(() => { setActiveOrgId("org-1"); rerender(workspace(2)); });
    await waitFor(() => expect(returningReadStarted).toBe(true));
    if (returningRead !== "stale in flight") {
      expect(await screen.findByText(returningRead === "committed" ? "1 customized" : "0 customized")).toBeVisible();
      expect(screen.getByRole("button", { name: "Discard draft" })).toBeDisabled();
    }
    expect(screen.queryByRole("button", { name: "Keep draft on current revision" })).not.toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: "Additional review instructions" })).not.toBeInTheDocument();

    await act(async () => release());
    const edit = await screen.findByRole("button", { name: "Edit Additional review instructions" });
    await waitFor(() => expect(edit).toBeEnabled());
    await act(async () => releaseRead());
    await userEvent.click(edit);
    expect(field()).toHaveValue("First revision");
    fireEvent.change(field(), { target: { value: "Second, unsaved revision" } });
    expect(screen.getByRole("button", { name: "Save repository changes" })).toBeEnabled();
    expect(field()).toHaveValue("Second, unsaved revision");
    expect(writes).toEqual([{ expected_revision: base.revision, set: { review_instructions: "First revision" }, inherit: [] }]);
  } finally {
    release();
    releaseRead();
    for (const client of clients) client.clear();
  }
});

it("restores a repository draft after workspace navigation and clears it on an account change or sign-out", async () => {
  mockCodeReviewBaseHandlers();
  const base = repositoryPolicyFixture(repo.id);
  const write = vi.fn();
  server.use(
    http.get("/api/v1/repositories/repo-1", ({ request }) => HttpResponse.json({
      data: { ...repo, org_id: request.headers.get("X-Active-Org-ID") },
    })),
    http.get("/api/v1/code-review-policies", ({ request }) => HttpResponse.json({
      data: { ...policy, org_id: request.headers.get("X-Active-Org-ID"), capabilities: { repository_policy_writes: true } },
    })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: base })),
    http.patch("/api/v1/repositories/repo-1/code-review-policy", () => {
      write();
      return HttpResponse.json({ data: base });
    }),
  );
  const user = userEvent.setup();
  const queryClient = createTestQueryClient();
  const reviews = (principal = "user-1") => <DashboardDrafts principal={principal}><CodeReviewsPage /></DashboardDrafts>;
  const { rerender } = renderWithBaseProviders(reviews(), { searchParams: { tab: "policy", policy_repository_id: repo.id }, queryClient });
  const customize = () => screen.findByRole("button", { name: "Customize Additional review instructions" });
  const instructions = () => screen.getByRole("textbox", { name: "Additional review instructions" });
  await user.click(await customize());
  fireEvent.change(instructions(), { target: { value: "Workspace A repository draft." } });

  act(() => {
    setActiveOrgId("org-2");
    queryClient.clear();
    rerender(<DashboardDrafts principal={null}><h1>Sessions</h1></DashboardDrafts>);
  });
  expect(screen.getByRole("heading", { name: "Sessions" })).toBeInTheDocument();
  rerender(reviews());
  expect(await customize()).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Save repository changes" })).not.toBeInTheDocument();

  act(() => {
    setActiveOrgId("org-1");
    queryClient.clear();
    rerender(<DashboardDrafts><h1>Sessions</h1></DashboardDrafts>);
  });
  rerender(reviews());
  expect(await screen.findByRole("textbox", { name: "Additional review instructions" })).toHaveValue("Workspace A repository draft.");
  expect(screen.getByRole("button", { name: "Save repository changes" })).toBeEnabled();

  rerender(reviews("user-2"));
  expect(await customize()).toBeInTheDocument();
  rerender(reviews());
  await user.click(await customize());
  fireEvent.change(instructions(), { target: { value: "Draft before sign-out." } });
  rerender(<DashboardDrafts unauthorized><h1>Signed out</h1></DashboardDrafts>);
  rerender(reviews());
  expect(await customize()).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Save repository changes" })).not.toBeInTheDocument();
  expect(write).not.toHaveBeenCalled();
});

it("shows the retained eligible team before retrying after a newer list is rejected", async () => {
  mockCodeReviewBaseHandlers();
  const user = userEvent.setup();
  const writes: Array<{ config: Partial<CodeReviewPolicyConfig>; expected_version: number }> = [];
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, policy: { version: 2 } } })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
      writes.push(await request.json() as typeof writes[number]);
      if (writes.length === 1) {
        return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", message: "Policy changed" } }, { status: 409 });
      }
      if (writes.length === 2) {
        return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_INVALID", message: "Invalid GitHub team", details: { field: "risk_policy.eligible_author_teams" } } }, { status: 400 });
      }
      return HttpResponse.json({ data: { org_id: "org-1", version: 3 } });
    }),
  );

  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
  await user.click(await screen.findByRole("button", { name: /Paths, authors & checks/i }));
  await user.click(screen.getByRole("combobox", { name: "GitHub author type" }));
  await user.click(screen.getByRole("option", { name: "Team" }));
  const input = screen.getByRole("textbox", { name: "Eligible GitHub author" });
  await user.type(input, "acme/release");
  await user.click(screen.getByRole("button", { name: "Add author" }));

  const retry = await screen.findByRole("button", { name: "Retry draft" });
  await waitFor(() => expect(retry).toBeEnabled());
  await user.type(input, "invalid");
  await user.click(screen.getByRole("button", { name: "Add author" }));
  await waitFor(() => expect(writes).toHaveLength(2));
  await waitFor(() => expect(retry).toBeEnabled());

  const retained = within(screen.getByRole("region", { name: "Retained draft values" }));
  expect(retained.getByText("Eligible GitHub teams")).toBeVisible();
  expect(retained.getByText("acme/release")).toBeVisible();
  expect(retained.queryByText("invalid")).not.toBeInTheDocument();
  await user.click(retry);
  await waitFor(() => expect(writes).toHaveLength(3));
  expect(writes.at(-1)?.expected_version).toBe(2);
  expect(writes.at(-1)?.config).toEqual({ risk_policy: { eligible_author_teams: ["acme/platform", "acme/release"] } });
});

it.each([
  { code: "CODE_REVIEW_POLICY_WRITE_UNAVAILABLE", status: 503, unrelated: false },
  { code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", status: 409, unrelated: true },
])("retries only unsaved organization fields after a newer autosave ($status)", async ({ code, status, unrelated }) => {
  mockCodeReviewBaseHandlers();
  let current = { ...policy.config };
  let version = 1;
  const writes: Array<{ config: Partial<CodeReviewPolicyConfig>; expected_version: number }> = [];
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, config: current, policy: { version } } })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
      const body = await request.json() as typeof writes[number];
      writes.push(body);
      if (writes.length <= (unrelated ? 2 : 1)) return HttpResponse.json({ error: { code, message: "Retry this field" } }, { status });
      current = { ...current, ...body.config };
      return HttpResponse.json({ data: { org_id: "org-1", version: ++version } });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
  const edit = async (region: string, value: string) => {
    const field = within(await screen.findByRole("region", { name: region })).getByRole("textbox");
    await waitFor(() => expect(field).toBeEnabled());
    act(() => {
      field.focus();
      fireEvent.change(field, { target: { value } });
      fireEvent.blur(field);
    });
  };
  await edit("Automated approval policy", "First approval draft");
  await screen.findByRole("button", { name: "Retry draft" });
  expect(within(screen.getByRole("region", { name: "Retained draft values" })).getByText("First approval draft")).toBeVisible();
  if (unrelated) {
    await userEvent.click(screen.getByRole("button", { name: "Add instructions" }));
    await edit("Additional review instructions (optional)", "Keep this separate draft");
    await waitFor(() => expect(writes).toHaveLength(2));
    await waitFor(() => expect(screen.getByRole("button", { name: "Retry draft" })).toBeEnabled());
  }
  await edit("Automated approval policy", "Final approval guidance");
  await waitFor(() => expect(current.automated_approval_policy).toBe("Final approval guidance"));
  if (unrelated) {
    await userEvent.click(await screen.findByRole("button", { name: "Retry draft" }));
    await waitFor(() => expect(writes.at(-1)).toMatchObject({ config: { review_instructions: "Keep this separate draft" }, expected_version: 2 }));
    expect(writes.at(-1)?.config).toEqual({ review_instructions: "Keep this separate draft" });
  }
  await waitFor(() => expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument());
  expect(current.automated_approval_policy).toBe("Final approval guidance");
});

it.each([
  { discard: false, outcome: "retains a newer failed organization edit after an older save succeeds" },
  { discard: true, outcome: "keeps a discarded organization edit closed after an older save fails" },
])("$outcome after a workspace switch", async ({ discard }) => {
  mockCodeReviewBaseHandlers();
  const clients = Array.from({ length: 3 }, createTestQueryClient);
  const invalidate = vi.spyOn(clients[0], "invalidateQueries");
  let finishFirst!: () => void;
  const firstResponse = new Promise<void>((resolve) => { finishFirst = resolve; });
  const writes: string[] = [];
  server.use(
    http.get("/api/v1/code-review-policies", ({ request }) => HttpResponse.json({ data: { ...policy, org_id: request.headers.get("X-Active-Org-ID") } })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
      const { config } = await request.json() as { config: { automated_approval_policy: string } };
      writes.push(config.automated_approval_policy);
      if (writes.length === 1) {
        await firstResponse;
        if (discard) return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", message: "Older draft failed" } }, { status: 409 });
      } else if (writes.length === 2) return HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", message: "Newer draft needs retry" } }, { status: 409 });
      return HttpResponse.json({ data: { org_id: "org-1", version: 2 } });
    }),
  );
  const workspace = (i: number) => <DashboardDrafts><QueryClientProvider key={i} client={clients[i]}><CodeReviewsPage /></QueryClientProvider></DashboardDrafts>;
  const { rerender } = renderWithBaseProviders(workspace(0), { searchParams: { tab: "policy" } });
  const edit = async (value: string) => {
    const field = within(await screen.findByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
    await waitFor(() => expect(field).toBeEnabled());
    act(() => { field.focus(); fireEvent.change(field, { target: { value } }); fireEvent.blur(field); });
  };
  try {
    await edit("First workspace visit");
    await waitFor(() => expect(writes).toEqual(["First workspace visit"]));
    act(() => { setActiveOrgId("org-2"); rerender(workspace(1)); });
    await waitFor(() => expect(within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox")).toBeEnabled());
    expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument();
    act(() => { setActiveOrgId("org-1"); rerender(workspace(2)); });
    await edit("Newer failed edit");
    await screen.findByText("Newer draft needs retry");
    if (discard) await userEvent.click(screen.getByRole("button", { name: "Discard draft" }));
    finishFirst();
    if (discard) {
      await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Older draft failed"));
      expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument();
      expect(writes).toEqual(["First workspace visit", "Newer failed edit"]);
    } else {
      await waitFor(() => expect(invalidate).toHaveBeenCalledWith({ queryKey: ["audit-logs"] }));
      await userEvent.click(screen.getByRole("button", { name: "Retry draft" }));
      await waitFor(() => expect(writes).toEqual(["First workspace visit", "Newer failed edit", "Newer failed edit"]));
    }
  } finally {
    finishFirst();
  }
});

it("retains organization retry metadata when the page unmounts and the workspace changes", async () => {
  mockCodeReviewBaseHandlers();
  const writes: unknown[] = [];
  server.use(
    http.get("/api/v1/code-review-policies", ({ request }) => HttpResponse.json({
      data: {
        ...policy,
        org_id: request.headers.get("X-Active-Org-ID"),
        config: { ...policy.config, review_instructions: "Original instructions." },
      },
    })),
    http.patch<{ orgID: string }>("/api/v1/organizations/:orgID/code-review-policy", async ({ params, request }) => {
      writes.push({ organization: params.orgID, body: await request.json() });
      return writes.length === 1
        ? HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", message: "Policy changed" } }, { status: 409 })
        : HttpResponse.json({ data: { org_id: "org-1", version: 1 } });
    }),
  );
  const queryClient = createTestQueryClient();
  const reviews = <DashboardDrafts><CodeReviewsPage /></DashboardDrafts>;
  const { rerender } = renderWithBaseProviders(reviews, { searchParams: { tab: "policy" }, queryClient });
  await userEvent.click(await screen.findByRole("button", { name: "Clear instructions" }));
  expect(await screen.findByRole("button", { name: "Retry draft" })).toBeEnabled();
  act(() => {
    setActiveOrgId("org-2");
    queryClient.clear();
    rerender(<DashboardDrafts><h1>Sessions</h1></DashboardDrafts>);
  });
  rerender(reviews);
  await waitFor(() => expect(screen.getByRole("button", { name: "Clear instructions" })).toBeEnabled());
  expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument();
  act(() => {
    setActiveOrgId("org-1");
    queryClient.clear();
    rerender(<DashboardDrafts><h1>Sessions</h1></DashboardDrafts>);
  });
  rerender(reviews);
  await waitFor(() => expect(screen.getByRole("button", { name: "Retry draft" })).toBeEnabled());
  await userEvent.click(screen.getByRole("button", { name: "Retry draft" }));
  await waitFor(() => expect(writes).toEqual(Array.from({ length: 2 }, () => ({
    organization: "org-1",
    body: { config: { review_instructions: "" }, expected_version: 0, source: "reset" },
  }))));
});

it("opens a disconnected repository from an inheritance conflict and retries the original organization draft", async () => {
  const user = userEvent.setup();
  mockCodeReviewBaseHandlers();
  const disconnected = { ...repo, id: "repo-retired", full_name: "acme/retired", status: "disconnected" };
  const base = repositoryPolicyFixture(disconnected.id, { revision: { organization_version: 7, repository_version: 2 } });
  let organization = { ...base.config, agent_roster: { ...base.config.agent_roster, reviewer_count: 2, require_reviewer_quorum: 1 } };
  const quorum = "agent_roster.require_reviewer_quorum";
  let repositoryPolicy = { ...base, organization_config: organization, overridden_keys: [quorum],
    config: { ...organization, agent_roster: { ...organization.agent_roster, require_reviewer_quorum: 2 } } };
  const repositoryReads: string[] = [];
  const repositoryWrites: RepositoryPolicyPatch[] = [];
  const organizationWrites: unknown[] = [];
  let version = base.revision.organization_version;
  server.use(
    http.get("/api/v1/repositories", ({ request }) => HttpResponse.json({
      data: new URL(request.url).searchParams.get("include_disconnected") === "true"
        ? [repo, { ...disconnected, org_id: "org-2", full_name: "other/retired" }, disconnected] : [repo], meta: {},
    })),
    http.get("/api/v1/repositories/repo-retired", () => {
      repositoryReads.push(disconnected.id);
      return HttpResponse.json({ data: disconnected });
    }),
    http.get("/api/v1/repositories/repo-retired/code-review-policy", () => HttpResponse.json({ data: repositoryPolicy })),
    http.get("/api/v1/repositories/repo-retired/code-review-policy/versions", () => HttpResponse.json({ data: [], meta: {} })),
    http.patch("/api/v1/repositories/repo-retired/code-review-policy", async ({ request }) => {
      repositoryWrites.push(await request.json() as RepositoryPolicyPatch);
      repositoryPolicy = { ...repositoryPolicy, overridden_keys: [], config: organization,
        revision: { organization_version: version, repository_version: base.revision.repository_version + 1 } };
      return HttpResponse.json({ data: repositoryPolicy });
    }),
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({
      data: { ...policy, policy: { version }, config: organization, capabilities: { repository_policy_writes: true } },
    })),
    http.patch("/api/v1/organizations/org-1/code-review-policy", async ({ request }) => {
      organizationWrites.push(await request.json());
      if (repositoryPolicy.overridden_keys.length) return HttpResponse.json({ error: {
        code: "CODE_REVIEW_POLICY_INHERITANCE_CONFLICT", message: "Repository policy conflicts",
        details: { repositories: [{ repository_id: disconnected.id, field: quorum }] },
      } }, { status: 409 });
      organization = { ...organization, agent_roster: { ...organization.agent_roster, reviewer_count: 1 } };
      return HttpResponse.json({ data: { org_id: "org-1", version: ++version } });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
  await user.click(await screen.findByRole("combobox", { name: "Policy scope" }));
  expect(screen.queryByRole("option", { name: disconnected.full_name })).not.toBeInTheDocument();
  await user.keyboard("{Escape}");
  await user.click(screen.getByRole("button", { name: /Reviewers & agents/i }));
  await user.click(screen.getByRole("combobox", { name: "Number of reviewers" }));
  await user.click(screen.getByRole("option", { name: "1" }));
  const link = await screen.findByRole("link", { name: disconnected.full_name });
  expect(screen.queryByRole("link", { name: "other/retired" })).not.toBeInTheDocument();
  expect(link).toHaveAttribute("href", "/code-reviews?tab=policy&policy_repository_id=repo-retired");
  await user.click(link);
  expect(await screen.findByRole("heading", { name: disconnected.full_name })).toBeInTheDocument();
  expect(screen.getByRole("combobox", { name: "Policy scope" })).toHaveTextContent(disconnected.full_name);
  expect(repositoryReads).toContain(disconnected.id);
  await user.click(await screen.findByRole("button", { name: "Use organization value for Reviewer quorum" }));
  await user.click(screen.getByRole("button", { name: "Save repository changes" }));
  await screen.findByText("0 customized");
  expect(repositoryWrites).toEqual([{ expected_revision: base.revision, inherit: [quorum], set: {} }]);
  await user.click(screen.getByRole("combobox", { name: "Policy scope" }));
  await user.click(screen.getByRole("option", { name: "Organization defaults" }));
  await user.click(await screen.findByRole("button", { name: "Retry draft" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Retry draft" })).not.toBeInTheDocument());
  const expected = { expected_version: base.revision.organization_version, source: "manual", config: { agent_roster: { reviewer_count: 1 } } };
  await waitFor(() => expect(organizationWrites).toEqual([expected, expected]));
});

it("preserves a rejected roster draft and sends the companion quorum change atomically after reconciliation", async () => {
  const user = userEvent.setup();
  mockCodeReviewBaseHandlers();
  const base = repositoryPolicyFixture(repo.id);
  const config = { ...base.config, agent_roster: {
    ...base.config.agent_roster,
    reviewers: ["codex", "claude_code"],
    reviewer_count: 2,
    require_reviewer_quorum: 2,
  } };
  let current: RepositoryReviewPolicy = { ...base, config, organization_config: config };
  const bodies: RepositoryPolicyPatch[] = [];
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, capabilities: { repository_policy_writes: true } } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: current })),
    http.get("/api/v1/repositories/repo-1/code-review-policy/versions", () => HttpResponse.json({ data: [], meta: {} })),
    http.patch("/api/v1/repositories/repo-1/code-review-policy", async ({ request }) => {
      bodies.push(await request.json() as RepositoryPolicyPatch);
      if (bodies.length === 1) {
        current = { ...current, revision: { organization_version: 8, repository_version: 0 } };
        return HttpResponse.json({ error: {
          code: "CODE_REVIEW_POLICY_VERSION_CONFLICT", message: "The policy changed.", details: { current_revision: current.revision },
        } }, { status: 409 });
      }
      current = { ...current, revision: { organization_version: 8, repository_version: 1 },
        overridden_keys: Object.keys(bodies[1].set),
        config: { ...config, agent_roster: { ...config.agent_roster, reviewer_count: 1, require_reviewer_quorum: 1 } },
      };
      return HttpResponse.json({ data: current });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy", policy_repository_id: repo.id } });
  await user.click(await screen.findByRole("button", { name: "Customize Reviewer count" }));
  await act(async () => { fireEvent.change(screen.getByRole("spinbutton", { name: "Reviewer count" }), { target: { value: "0" } }); });
  expect(screen.getByText("Reviewer count must be at least 1.")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Save repository changes" })).toBeDisabled();
  expect(bodies).toEqual([]);
  await act(async () => { fireEvent.change(screen.getByRole("spinbutton", { name: "Reviewer count" }), { target: { value: "1" } }); });
  expect(screen.getByRole("button", { name: "Save repository changes" })).toBeDisabled();
  await user.click(screen.getByRole("button", { name: "Add required reviewer settings to this save" }));
  expect(screen.getByText("Customize Reviewer count, Reviewer quorum.")).toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: "Save repository changes" }));
  await user.click(await screen.findByRole("button", { name: "Keep draft on current revision" }));
  expect(screen.getByRole("spinbutton", { name: "Reviewer count" })).toHaveValue(1);
  expect(screen.getByRole("spinbutton", { name: "Reviewer quorum" })).toHaveValue(1);
  await user.click(screen.getByRole("button", { name: "Save repository changes" }));
  expect(await screen.findByText("2 customized")).toBeInTheDocument();
  expect(bodies).toEqual([7, 8].map((organization_version) => ({
    expected_revision: { organization_version, repository_version: 0 },
    set: { "agent_roster.reviewer_count": 1, "agent_roster.require_reviewer_quorum": 1 },
    inherit: [],
  })));
});

it("keeps existing settings readable when repository writes are turned off", async () => {
  mockCodeReviewBaseHandlers();
  const base = repositoryPolicyFixture(repo.id);
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, capabilities: { repository_policy_history: true, repository_policy_writes: false } } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: {
      ...base, overridden_keys: ["automated_approval_policy"], revision: { organization_version: 7, repository_version: 2 },
      capabilities: { repository_policy_writes: false },
      config: { ...base.config, automated_approval_policy: "Repository guidance survives rollback." },
    } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy/versions", () => HttpResponse.json({ data: [{
      id: "policy-v2", version: 2, active: true, repository_change_kind: "organization_update", base_org_version: 7,
      changed_keys: ["enabled"], created_at: "2026-12-03T00:00:00Z",
    }], meta: {} })),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy", policy_repository_id: repo.id } });
  expect(await screen.findByText("Repository guidance survives rollback.")).toBeInTheDocument();
  expect(await screen.findByText("Version 2 · Organization update")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Edit Auto-approval guidance" })).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Preview restoration of version 2" })).toBeDisabled();
});

it("compares an equal-value pin and restores override choices against today's defaults", async () => {
  const user = userEvent.setup();
  mockCodeReviewBaseHandlers();
  const base = repositoryPolicyFixture(repo.id);
  const currentConfig = { ...base.config, review_instructions: "Pinned repository instructions" };
  let current: RepositoryReviewPolicy = {
    ...base,
    config: currentConfig,
    organization_config: { ...base.organization_config, review_instructions: "Today's organization instructions" },
    overridden_keys: ["review_instructions"],
    revision: { organization_version: 7, repository_version: 3 },
  };
  const row = {
    id: "policy-v3", version: 3, active: true, repository_change_kind: "edit", base_org_version: 7,
    changed_keys: ["review_instructions"], created_at: "2026-12-03T00:00:00Z",
  };
  const previous = { ...row, id: "policy-v2", version: 2, active: false, repository_change_kind: "organization_update" };
  const received: { action: string; body: unknown }[] = [];
  const proposed = { ...current, config: current.organization_config, overridden_keys: [] };
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, capabilities: { repository_policy_writes: true } } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: current })),
    http.get("/api/v1/repositories/repo-1/code-review-policy/versions", () => HttpResponse.json({ data: [row, previous], meta: {} })),
    http.get("/api/v1/repositories/repo-1/code-review-policy/compare", ({ request }) => {
      const params = new URL(request.url).searchParams;
      expect([params.get("newer_id"), params.get("older_id")]).toEqual(["policy-v3", "policy-v2"]);
      return HttpResponse.json({ data: { newer: row, older: previous, changes: [{
        path: "review_instructions", label: "Additional review instructions", kind: "text",
        before: "Pinned repository instructions", after: "Pinned repository instructions",
        before_overridden: false, after_overridden: true,
      }] } });
    }),
    http.post("/api/v1/repositories/repo-1/code-review-policy/versions/policy-v2/restore/preview", async ({ request }) => {
      received.push({ action: "preview", body: await request.json() });
      return HttpResponse.json({ data: proposed });
    }),
    http.post("/api/v1/repositories/repo-1/code-review-policy/versions/policy-v2/restore", async ({ request }) => {
      received.push({ action: "restore", body: await request.json() });
      current = { ...proposed, revision: { ...proposed.revision, repository_version: 4 } };
      return HttpResponse.json({ data: current });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy", policy_repository_id: repo.id } });
  await user.click(await screen.findByRole("combobox", { name: "Newer repository version" }));
  await user.click(await screen.findByRole("option", { name: "Version 3" }));
  await user.click(screen.getByRole("combobox", { name: "Older repository version" }));
  await user.click(await screen.findByRole("option", { name: "Version 2" }));
  expect(await screen.findByText("Before · Inherited")).toBeInTheDocument();
  expect(screen.getByText("After · Customized")).toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: "Preview restoration of version 2" }));
  const dialog = await screen.findByRole("dialog", { name: "Restore override choices" });
  expect(await within(dialog).findByText("Today's organization instructions")).toBeInTheDocument();
  expect(received).toEqual([{ action: "preview", body: { expected_revision: proposed.revision } }]);
  await user.click(within(dialog).getByRole("button", { name: "Restore policy" }));
  expect(await screen.findByText("0 customized")).toBeInTheDocument();
  expect(received.map(({ action }) => action)).toEqual(["preview", "restore"]);
  expect(received[1].body).toEqual(received[0].body);
});

it("previews a reset with the inherited approval mode and withdrawn capability before writing", async () => {
  const user = userEvent.setup();
  mockCodeReviewBaseHandlers();
  const base = repositoryPolicyFixture(repo.id);
  const inherited = { ...base, capabilities: { repository_policy_writes: true }, revision: { organization_version: 7, repository_version: 5 } };
  let current: RepositoryReviewPolicy = {
    ...inherited, config: { ...inherited.config, approval_mode: "approve_acceptable", continuation_policy: { enabled: false, automatic_evidence_rechecks: false } },
    overridden_keys: ["approval_mode", "continuation_policy.enabled"],
  };
  const previews: unknown[] = [];
  const resets: unknown[] = [];
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, capabilities: { repository_policy_writes: true } } })),
    http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: current })),
    http.get("/api/v1/repositories/repo-1/code-review-policy/versions", () => HttpResponse.json({ data: [], meta: {} })),
    http.post("/api/v1/repositories/repo-1/code-review-policy/reset/preview", async ({ request }) => {
      previews.push(await request.json());
      return HttpResponse.json({ data: inherited });
    }),
    http.post("/api/v1/repositories/repo-1/code-review-policy/reset", async ({ request }) => {
      resets.push(await request.json());
      current = { ...inherited, revision: { ...inherited.revision, repository_version: 6 } };
      return HttpResponse.json({ data: current });
    }),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy", policy_repository_id: repo.id } });
  await user.click(await screen.findByRole("button", { name: "Reset repository policy" }));
  const dialog = await screen.findByRole("dialog", { name: "Reset repository policy" });
  expect(await within(dialog).findByText("Comment only")).toBeInTheDocument();
  expect(within(dialog).getByText("Approve acceptable changes")).toBeInTheDocument();
  expect(within(dialog).getByText("Unavailable on this installation.")).toBeInTheDocument();
  expect(within(dialog).getByText(/acme\/api will use/)).toBeInTheDocument();
  expect(resets).toEqual([]);
  await user.click(within(dialog).getByRole("button", { name: "Reset policy" }));
  expect(await screen.findByText("0 customized")).toBeInTheDocument();
  expect(previews).toEqual([{ expected_revision: inherited.revision }]);
  expect(resets).toEqual(previews);
});

it("previews and applies a review example without changing other policy controls", async () => {
  let saved: CodeReviewPolicyConfig | undefined;
  let source: string | undefined;
  mockCodeReviewBaseHandlers(undefined, (config, nextSource) => { saved = config; source = nextSource; });
  renderWithProviders(<CodeReviewsPage />);
  await userEvent.click(await screen.findByRole("tab", { name: "Policy" }));
  await userEvent.click(screen.getByRole("button", { name: "Add instructions" }));

  await userEvent.click(await screen.findByRole("combobox", { name: /Additional review instructions.*prompt example/i }));
  await userEvent.click(await screen.findByRole("option", { name: "Balanced review" }));
  expect(await screen.findByRole("dialog", { name: "Balanced review" })).toHaveTextContent("Only additional review instructions will be replaced");
  await userEvent.click(screen.getByRole("button", { name: "Use example" }));

  await waitFor(() => expect(saved?.review_instructions).toBe("Balanced instructions"));
  expect(saved?.approval_mode).toBe(policy.config.approval_mode);
  expect(saved?.agent_roster).toEqual(policy.config.agent_roster);
  expect(saved?.risk_policy).toEqual(policy.config.risk_policy);
  expect(source).toBe("example");
});

it("applies an approval example without changing safeguards and does not grant approval authority", async () => {
  let saved: CodeReviewPolicyConfig | undefined;
  mockCodeReviewBaseHandlers(undefined, (config) => { saved = config; });
  renderWithProviders(<CodeReviewsPage />);
  await userEvent.click(await screen.findByRole("tab", { name: "Policy" }));
  // The saved policy remains comment-only; invoke the hidden composer's example control directly after temporarily revealing it.
  await userEvent.click(screen.getByRole("radio", { name: /Approve acceptable PRs/i }));
  await waitFor(() => expect(saved?.approval_mode).toBe("approve_acceptable"));
  await userEvent.click(await screen.findByRole("combobox", { name: "Automated approval policy prompt example" }));
  await userEvent.click(await screen.findByRole("option", { name: "Conservative low-risk approval" }));
  await userEvent.click(screen.getByRole("button", { name: "Use example" }));
  await waitFor(() => expect(saved?.automated_approval_policy).toBe("Conservative approval policy"));
  expect(saved?.risk_policy).toEqual(policy.config.risk_policy);
  expect(saved?.agent_roster).toEqual(policy.config.agent_roster);
});

describe("CodeReviewsPage", () => {
  beforeEach(() => {
    toast.success.mockReset();
    toast.error.mockReset();
    sse.onEvent = undefined;
  });

  it("does not show inactive or required-policy messaging before the policy loads", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-policies", async () => {
        await delay("infinite");
        return HttpResponse.json({ data: policy } satisfies SingleResponse<CodeReviewResolvedPolicy>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));

    const approval = screen.getByRole("region", { name: "Automated approval policy" });
    expect(within(approval).getByRole("textbox")).toHaveAttribute("aria-invalid", "false");
    expect(within(approval).queryByText(/saved and ready/i)).not.toBeInTheDocument();
    expect(within(approval).queryByText(/automated approval policy is required/i)).not.toBeInTheDocument();
  });

  it("does not require an automated approval policy while approval is inactive", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-policies", () =>
        HttpResponse.json({
          data: {
            ...policy,
            config: { ...policy.config, automated_approval_policy: "" },
          },
        } satisfies SingleResponse<CodeReviewResolvedPolicy>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));

    const approval = screen.getByRole("region", { name: "Automated approval policy" });
    expect(within(approval).getByRole("textbox")).toHaveAttribute("aria-invalid", "false");
    expect(within(approval).getByText(/only used when “Approve acceptable PRs” is selected/i)).toBeInTheDocument();
    expect(within(approval).queryByText(/automated approval policy is required/i)).not.toBeInTheDocument();
  });

  it("shows one row action and puts re-check controls in the review modal", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/repositories/repo-1/code-review-policy", () => HttpResponse.json({ data: {
      ...policy, capabilities: { conditional_recheck: true }, config: { ...policy.config, continuation_policy: { enabled: true } },
    } })));
    renderWithProviders(<CodeReviewsPage />);
    await screen.findAllByText("#428 Fix invoice rounding");
    const row = within(screen.getByRole("table")).getByRole("row", { name: /#428 Fix invoice rounding/ });
    expect(within(row).getAllByRole("button")).toHaveLength(1);
    expect(within(row).queryByRole("link", { name: "Session" })).not.toBeInTheDocument();
    await user.click(within(row).getByRole("button", { name: "View review" }));
    const dialog = await screen.findByRole("dialog", { name: "Review for #428" });
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Re-check evidence" })).toBeEnabled());
    expect(within(dialog).getByRole("link", { name: "Open session" })).toHaveAttribute("href", "/sessions/session-1");
    await user.click(within(dialog).getByRole("button", { name: "Force fresh review" }));
    expect(screen.getAllByRole("dialog")).toHaveLength(1);
    expect(within(dialog).getByRole("textbox", { name: "Reason for a fresh review" })).toBeInTheDocument();
  });

  it("renders review sessions and policy configuration", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findByRole("heading", { name: "Code reviews" })).toBeInTheDocument();
    const page = screen.getByRole("heading", { level: 1, name: "Code reviews" })
      .closest('[data-slot="list-page"]');
    expect(page?.parentElement).toHaveClass("max-w-7xl");
    const stats = await screen.findByRole("region", { name: "Code review statistics" });
    expect(within(stats).getByText("Reviews completed")).toBeInTheDocument();
    expect(within(stats).getByText("128")).toBeInTheDocument();
    expect(within(stats).getByText("Automatically approved")).toBeInTheDocument();
    expect(within(stats).getByText("92")).toBeInTheDocument();
    expect(within(stats).getByRole("button", { name: "About Automatically approved" })).toBeInTheDocument();
    expect(within(stats).getByText("Review approval rate")).toBeInTheDocument();
    expect(within(stats).getByText("72%")).toBeInTheDocument();
    expect(within(stats).getByRole("button", { name: "About Review approval rate" })).toBeInTheDocument();
    expect(within(stats).getByText("Median turnaround")).toBeInTheDocument();
    expect(within(stats).getByText("8m 0s")).toBeInTheDocument();
    const timeWindow = screen.getByRole("button", { name: "Time window" });
    expect(timeWindow).toHaveTextContent("Last 30 days");
    const filters = timeWindow.closest("#code-review-filters");
    expect(filters).toHaveAttribute("data-slot", "card");
    expect(filters).toContainElement(screen.getByRole("combobox", { name: "Repository" }));
    expect(filters?.lastElementChild).toContainElement(timeWindow);
    expect(screen.getByText("Repository", { selector: "label" })).toHaveAttribute(
      "for",
      screen.getByRole("combobox", { name: "Repository" }).id,
    );
    expect(screen.getByText("PR author", { selector: "label" })).toHaveAttribute(
      "for",
      screen.getByRole("textbox", { name: "PR author" }).id,
    );
    expect(screen.getByText("Search", { selector: "label" })).toHaveAttribute(
      "for",
      screen.getByRole("textbox", { name: "Search code reviews" }).id,
    );
    expect(screen.getByRole("heading", { level: 2, name: "Review activity" })).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Status" })).toHaveTextContent("Current reviews");
    expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    expect(screen.getAllByText("Approved")).toHaveLength(2);
    expect(
      screen.getAllByText("Completed").filter((element) => element.closest('[data-slot="status-label"]')),
    ).toHaveLength(2);
    const finalReviewLinks = screen.getAllByRole("link", { name: "#428 Fix invoice rounding" });
    expect(finalReviewLinks).toHaveLength(2);
    for (const link of finalReviewLinks) {
      expect(link).toHaveAttribute("href", review.github_review_url);
      expect(link).toHaveAttribute("target", "_blank");
      expect(link.querySelector('[data-slot="external-link-icon"]')).toBeInTheDocument();
    }
    expect(screen.queryByRole("link", { name: "Open final review" })).not.toBeInTheDocument();
    const filterToggle = screen.getByRole("button", {
      name: /Filter reviews/i,
    });
    expect(filterToggle).toHaveAttribute("aria-expanded", "false");
    await user.click(filterToggle);
    expect(filterToggle).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByRole("textbox", { name: "Search code reviews" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Open pull request" })).not.toBeInTheDocument();
    expect(screen.getByText("Showing 1 of 1")).toBeInTheDocument();
    const reviewTable = screen.getByRole("table");
    const reviewRow = within(reviewTable).getByRole("row", {
      name: /#428 Fix invoice rounding/i,
    });
    expect(within(reviewTable).getAllByRole("columnheader").map((header) => header.textContent)).toEqual([
      "PR",
      "Outcome",
      "Why not approved",
      "Run status",
      "Duration",
      "Completed",
      "Actions",
    ]);
    const reviewCells = within(reviewRow).getAllByRole("cell");
    expect(within(reviewCells[1]).getByText("Approved").closest('[data-slot="status-label"]')).not.toBeNull();
    expect(within(reviewCells[3]).getByText("Completed").closest('[data-slot="status-label"]')).not.toBeNull();
    expect(within(reviewCells[0]).getByText(/api · anya · abcdef1/)).toBeInTheDocument();
    expect(within(reviewCells[2]).getByText("—")).toBeInTheDocument();
    expect(reviewCells[4]).toHaveTextContent("5m 0s");
    expect(within(screen.getByLabelText("Code review activity")).getByText("Duration: 5m 0s")).toBeInTheDocument();
    expect(within(reviewCells[6]).getByRole("button", { name: "View review" })).toBeInTheDocument();
    expect(within(reviewCells[6]).queryByRole("link", { name: "Session" })).not.toBeInTheDocument();
    await user.click(screen.getAllByRole("button", { name: /View review/i })[0]);
    const evidenceSheet = await screen.findByRole("dialog", {
      name: /Review for #428/i,
    });
    expect(evidenceSheet).toBeInTheDocument();
    for (const title of ["Reviewer findings", "Reviewer outputs", "Prompt records", "Visual evidence", "Assessment details"]) {
      await user.click(await within(evidenceSheet).findByRole("button", { name: new RegExp(`^${title}`) }));
    }
    expect(within(evidenceSheet).getByText("No blocking issues found.")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Clarify branch name")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("P2 · Advisory")).toBeInTheDocument();
    expect(
      within(evidenceSheet).getByText(
        "P0 and P1 findings block approval. P2 and P3 findings are advisory and are not posted as inline GitHub comments.",
      ),
    ).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Review this PR.")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Visual evidence")).toBeInTheDocument();
    expect(within(evidenceSheet).getByRole("button", { name: "Visual evidence 5" })).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("3 additional images were omitted after the 32-image capture limit.")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("ve_comment")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("PR comment", { exact: false })).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("@outside-contributor", { exact: false })).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Cited")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("ve_review_comment")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("image is unavailable")).toBeInTheDocument();
    expect(within(evidenceSheet).getByRole("img", { name: "Captured visual evidence ve_comment" })).toHaveAttribute(
      "src",
      expect.stringContaining("/api/v1/uploads/files/org-1/code-review-evidence/session-1/hash.png"),
    );
    const visualEvidenceSourceLinks = within(evidenceSheet).getAllByRole("link", { name: "View source" });
    expect(visualEvidenceSourceLinks).toHaveLength(1);
    expect(visualEvidenceSourceLinks[0]).toHaveAttribute("href", "https://github.com/acme/api/pull/428#issuecomment-991");
    expect(within(evidenceSheet).getAllByText("Completed").length).toBeGreaterThan(0);
    await user.click(within(evidenceSheet).getByRole("button", { name: "Close" }));

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    // The effective behavior, outcome, and repository trigger are visible without expanding anything.
    expect(screen.getByText("Effective policy:")).toBeInTheDocument();
    expect(screen.getByText(/Reviews use 2 reviewers with a quorum of 2 and leave comments without approving/i)).toBeInTheDocument();
    expect(screen.getByRole("radio", { name: /Comment only/i })).toBeChecked();
    expect(screen.getByRole("region", { name: "Additional review instructions (optional)" })).toBeInTheDocument();
    expect(screen.getByText(/native \/review behavior without extra guidance/i)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Add instructions" })).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByRole("textbox", { name: "Additional review instructions (optional)" })).not.toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Automated approval policy" })).toBeVisible();
    expect(screen.getByText(/only used when “Approve acceptable PRs” is selected/i)).toBeInTheDocument();
    expect(await screen.findByText("@acme/143-code-reviewer")).toBeInTheDocument();
    expect(screen.getByText("Ready")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Repair GitHub reviewer/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Set up GitHub reviewer/i })).not.toBeInTheDocument();

    // Safeguard categories are visible without opening a second disclosure, but
    // their details still start collapsed — that is now the only progressive
    // disclosure left on this card.
    expect(screen.getByRole("heading", { level: 3, name: "Safeguards" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Safeguards" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Approval criteria/i })).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByLabelText("Files changed")).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /Paths, authors & checks/i }));
    expect(await screen.findByText("*auth*")).toBeInTheDocument();
    expect(screen.getByText("internal/**")).toBeInTheDocument();
    expect(screen.getByText("migrations/**")).toBeInTheDocument();
    expect(screen.getByText("lint")).toBeInTheDocument();
    expect(screen.getByText("anya")).toBeInTheDocument();
    expect(screen.getAllByText("1 item").length).toBeGreaterThan(0);

    await user.click(screen.getByRole("button", { name: /Quality gates/i }));
    expect(await screen.findByText("Enforce sensitive paths")).toBeInTheDocument();
    expect(screen.getByText("Block reviewer disagreement")).toBeInTheDocument();
    expect(screen.getByText("Stop after stable policy blockers")).toBeInTheDocument();
    await user.hover(screen.getByRole("button", { name: /About Require passing checks/i }));
    expect((await screen.findAllByText(/Blocks approval until the PR's required GitHub checks are passing/i)).length).toBeGreaterThan(0);

    await user.click(screen.getByRole("button", { name: /Structured PR-description checks/i }));
    expect(await screen.findByText("Understandable description")).toBeInTheDocument();
    expect(screen.getByText("Every PR")).toBeInTheDocument();
    expect(screen.getByText("Nontrivial: 2+ files or 31+ lines")).toBeInTheDocument();

    // Review depth was removed entirely.
    expect(screen.queryByRole("combobox", { name: /Review depth/i })).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /Reviewers & agents/i }));
    expect(await screen.findByRole("combobox", { name: "Reviewer 1 model" })).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Reviewer 2 model" })).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Orchestrator model" })).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Reviewer 1 reasoning level" })).toHaveTextContent("High");
    expect(screen.getByRole("combobox", { name: "Reviewer 2 reasoning level" })).toHaveTextContent("High");
    expect(screen.getByRole("combobox", { name: "Orchestrator reasoning level" })).toHaveTextContent("High");

    await user.click(screen.getByRole("button", { name: /Add requirement/i }));
    expect(await screen.findByDisplayValue("Custom requirement")).toBeInTheDocument();
  }, 30_000);

  it("explains completed non-approvals in the table, mobile row, and evidence sheet", async () => {
    const user = userEvent.setup();
    const needsReview: CodeReviewListItem = {
      ...review,
      decision: "needs_human_review",
      acceptable: false,
      github_review_id: undefined,
      github_review_url: undefined,
      risk_reason_details: [
        { code: "blocking_findings" },
        { code: "files_limit_exceeded", actual: 34, limit: 25 },
      ],
    };
    const commentOnly: CodeReviewListItem = {
      ...review,
      id: "review-2",
      session_id: "session-2",
      pull_request_id: "pr-2",
      github_pr_number: 429,
      pull_request_title: "Document the billing flow",
      decision: "comment_only",
      acceptable: true,
      github_review_id: undefined,
      github_review_url: undefined,
      risk_reason_details: [],
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [needsReview, commentOnly], meta: { total_count: 2 } } satisfies ListResponse<CodeReviewListItem>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);

    const reviewTable = await screen.findByRole("table", { name: "Code reviews" });
    const needsReviewRow = within(reviewTable).getByRole("row", { name: /#428 Fix invoice rounding/i });
    const needsReviewCells = within(needsReviewRow).getAllByRole("cell");
    expect(within(needsReviewCells[2]).getByText("Reviewers found a blocking issue")).toBeInTheDocument();
    expect(within(needsReviewCells[2]).getByText("+1 more")).toBeInTheDocument();
    await user.click(
      within(needsReviewCells[2]).getByRole("button", { name: "Show all 2 reasons this review was not approved" }),
    );
    expect(await screen.findByText(/File-count limit exceeded \(34 of 25\)/)).toBeInTheDocument();

    const commentOnlyRow = within(reviewTable).getByRole("row", { name: /#429 Document the billing flow/i });
    expect(within(commentOnlyRow).getByText("Configured for comment-only reviews")).toBeInTheDocument();

    const mobileList = screen.getByRole("list", { name: "Code review activity" });
    const mobileNeedsReview = within(mobileList).getAllByRole("listitem")[0];
    expect(within(mobileNeedsReview).getByText("Why not approved")).toBeInTheDocument();
    expect(within(mobileNeedsReview).getByText("Reviewers found a blocking issue")).toBeInTheDocument();
    expect(within(mobileNeedsReview).queryByText("Risk")).not.toBeInTheDocument();

    await user.keyboard("{Escape}");
    await user.click(within(needsReviewCells[6]).getByRole("button", { name: "View review" }));
    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #428/i });
    expect(within(evidenceSheet).getByText("Why this verdict")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Reviewers found a blocking issue")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("File-count limit exceeded (34 of 25)")).toBeInTheDocument();
  });

  it("caps the non-approval reason list a path-heavy review produces", async () => {
    const user = userEvent.setup();
    const pathHeavy: CodeReviewListItem = {
      ...review,
      decision: "needs_human_review",
      acceptable: false,
      github_review_id: undefined,
      github_review_url: undefined,
      risk_reason_details: Array.from({ length: 15 }, (_, index) => ({
        code: "path_outside_scope",
        subject: `services/api/file-${index}.go`,
      })),
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [pathHeavy], meta: { total_count: 1 } } satisfies ListResponse<CodeReviewListItem>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);

    const reviewTable = await screen.findByRole("table", { name: "Code reviews" });
    const reviewRow = within(reviewTable).getByRole("row", { name: /#428 Fix invoice rounding/i });
    const cells = within(reviewRow).getAllByRole("cell");
    await user.click(within(cells[2]).getByRole("button", { name: "Show all 15 reasons this review was not approved" }));
    const popover = (await screen.findByText("Why this review was not approved")).parentElement as HTMLElement;
    expect(within(popover).getAllByRole("listitem")).toHaveLength(10);
    expect(within(popover).getByText("and 5 more")).toBeInTheDocument();
  });

  it("keeps the non-approval explanation in the evidence sheet when evidence cannot be loaded", async () => {
    const user = userEvent.setup();
    const needsReview: CodeReviewListItem = {
      ...review,
      decision: "needs_human_review",
      acceptable: false,
      github_review_id: undefined,
      github_review_url: undefined,
      risk_reason_details: [{ code: "checks_failing" }],
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [needsReview], meta: { total_count: 1 } } satisfies ListResponse<CodeReviewListItem>),
      ),
      http.get("/api/v1/code-reviews/session-1/evidence", () => HttpResponse.json({ error: "boom" }, { status: 500 })),
    );

    renderWithProviders(<CodeReviewsPage />);

    await screen.findAllByText("#428 Fix invoice rounding");
    await user.click(screen.getAllByRole("button", { name: /View review/i })[0]);
    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #428/i });
    expect(await within(evidenceSheet).findByText("Evidence could not be loaded")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Why this verdict")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Required checks were not passing")).toBeInTheDocument();
  });

  it("renders the PR-centric Analytics report with headline metrics first", async () => {
    const user = userEvent.setup();
    const analyticsRequests: URLSearchParams[] = [];
    // The retired insights report has no handler in the base mocks, so a
    // regression that reintroduces the query would only log an unhandled
    // request. Record it explicitly instead so the test fails.
    const insightsRequests: string[] = [];
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/analytics", ({ request }) => {
        analyticsRequests.push(new URL(request.url).searchParams);
        return HttpResponse.json({
          data: reviewAnalytics,
        } satisfies SingleResponse<CodeReviewAnalytics>);
      }),
      http.get("/api/v1/code-review-insights", ({ request }) => {
        insightsRequests.push(request.url);
        return new HttpResponse(null, { status: 410 });
      }),
    );

    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });
    await user.click(await screen.findByRole("tab", { name: "Analytics" }));

    expect(await screen.findByText("Usage by PR author")).toBeInTheDocument();
    // The headline cards have to come from the same report as the tables below
    // them. The stats endpoint answers a different question (current activity
    // only, ignoring the status filter) and reports 128/92 for this fixture.
    expect(screen.queryByRole("region", { name: "Code review statistics" })).not.toBeInTheDocument();
    const approvalOutcomes = screen.getByLabelText("Approval outcomes");
    expect(within(approvalOutcomes).getByText("32")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByRole("button", { name: "About PRs reviewed" })).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("17")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("53%")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("2.0")).toBeInTheDocument();
    expect(within(approvalOutcomes).queryByText("128")).not.toBeInTheDocument();
    expect(screen.getByText("Approval by round")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("Automatically approved")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("PR approval rate")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("Average rounds to approval")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("2.5")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("P95 rounds to approval")).toBeInTheDocument();
    expect(within(approvalOutcomes).getByText("4")).toBeInTheDocument();
    expect(screen.queryByText("Decision feedback")).not.toBeInTheDocument();
    expect(screen.getByText("Why PRs were not approved right away")).toBeInTheDocument();
    expect(screen.getByText("PR findings and operational outcomes")).toBeInTheDocument();
    const analyticsFilters = document.getElementById("code-review-analytics-filters");
    expect(analyticsFilters).not.toBeNull();
    const authorUsage = screen.getByText("Usage by PR author");
    const authorTable = screen.getByRole("table", { name: "Code review analytics by PR author" });
    expect(
      approvalOutcomes.compareDocumentPosition(analyticsFilters as Node) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(
      (analyticsFilters as Node).compareDocumentPosition(authorUsage) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(screen.getByText("Line-count limit exceeded")).toBeInTheDocument();
    expect(screen.getByText("Reviewers found a blocking issue")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "View 5 PRs where line-count limit exceeded" })).toHaveAttribute(
      "href",
      "/code-reviews?tab=reviews&outcome=completed_not_approved&reason=lines_limit_exceeded&status=all&range=30d",
    );
    expect(screen.getByRole("link", { name: "View 3 PRs where reviewers found a blocking issue" })).toHaveAttribute(
      "href",
      "/code-reviews?tab=reviews&outcome=completed_not_approved&reason=blocking_findings&status=all&range=30d",
    );
    expect(screen.queryByText("PR size and policy fit")).not.toBeInTheDocument();
    // The list-only filters stay in the URL for the Reviews tab, so Analytics
    // has to say which of them it ignores rather than silently dropping them.
    expect(screen.queryByLabelText("Search code reviews")).not.toBeInTheDocument();
    expect(screen.getByText(/apply to the Reviews tab only/)).toBeInTheDocument();
    expect(screen.getByText(/20 of 32 PRs whose representative assessment captured a change/))
      .toBeInTheDocument();

    expect(within(authorTable).getAllByRole("columnheader").map((header) => header.textContent)).toEqual([
      "PR author",
      "PRs",
      "Approved",
      "Not approved",
      "Approval rate",
      "First-round approval",
      "Median rounds",
      "Median additions",
      "Median deletions",
    ]);
    const anyaRow = within(authorTable).getByRole("row", { name: /anya/i });
    expect(within(anyaRow).getAllByRole("cell").map((cell) => cell.textContent)).toEqual([
      "anya",
      "12",
      "9",
      "3",
      "75%",
      "6",
      "2.0",
      "+52",
      "-20",
    ]);
    expect(within(authorTable).getByText("Overall")).toBeInTheDocument();
    expect(within(authorTable).getByLabelText("32 PRs reviewed overall")).toHaveTextContent("32");
    expect(within(authorTable).getByLabelText("53% overall approval rate")).toHaveTextContent("53%");
    expect(within(authorTable).getByLabelText("2.0 median rounds to approval overall")).toHaveTextContent("2.0");
    expect(within(anyaRow).getByRole("link", { name: "12 reviewed PRs by anya" })).toHaveAttribute(
      "href",
      "/code-reviews?tab=reviews&author=anya&range=30d",
    );
    expect(within(anyaRow).getByRole("link", { name: "9 Automatically approved PRs by anya" })).toHaveAttribute(
      "href",
      "/code-reviews?tab=reviews&author=anya&range=30d&status=completed&outcome=automatically_approved",
    );
    expect(within(anyaRow).getByRole("link", { name: "3 not approved PRs by anya" })).toHaveAttribute(
      "href",
      "/code-reviews?tab=reviews&author=anya&range=30d&status=completed&outcome=completed_not_approved",
    );
    await waitFor(() => expect(analyticsRequests).toHaveLength(1));
    expectCreatedAfterDaysAgo(analyticsRequests[0]?.get("created_after") ?? undefined, 30);
    expect(analyticsRequests[0]?.has("repository_id")).toBe(false);
    expect(analyticsRequests[0]?.get("include_trend")).toBe("true");
    expect(analyticsRequests[0]?.get("trend_span_seconds")).toBe("2592000");
    await user.click(within(authorTable).getByRole("button", { name: "Sort by PR author ascending" }));
    await waitFor(() => expect(analyticsRequests.at(-1)?.get("author_sort_by")).toBe("author"));
    expect(analyticsRequests.at(-1)?.get("author_sort_order")).toBe("asc");
    expect(insightsRequests).toEqual([]);
  });

  it("restores the analytics section from the URL", async () => {
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/analytics", () =>
        HttpResponse.json({ data: reviewAnalytics } satisfies SingleResponse<CodeReviewAnalytics>)),
    );

    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { tab: "analytics" },
    });

    expect(await screen.findByRole("tab", { name: "Analytics" })).toHaveAttribute("data-state", "active");
    expect(await screen.findByText("Usage by PR author")).toBeInTheDocument();
  });

  it.each([
    { value: "p95_rounds_to_approval", label: "P95 rounds to approval" },
    { value: "unknown_metric", label: "Average rounds to approval" },
  ])("restores or validates analytics metric $value", async ({ value, label }) => {
    mockCodeReviewBaseHandlers();
    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { tab: "analytics", analytics_metric: value },
    });
    const cards = await screen.findByLabelText("Approval outcomes");
    expect(within(cards).getByRole("button", { name: new RegExp(`^Show ${label} trend`) }))
      .toHaveAttribute("aria-pressed", "true");
  });

  it("replaces metric URL state without refetching and retains it across tab changes", async () => {
    const user = userEvent.setup();
    const onUrlUpdate = vi.fn();
    const requests: URLSearchParams[] = [];
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews/analytics", ({ request }) => {
      requests.push(new URL(request.url).searchParams);
      return HttpResponse.json({ data: reviewAnalytics } satisfies SingleResponse<CodeReviewAnalytics>);
    }));
    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { tab: "analytics", range: "7d", repository: repo.id },
      nuqsHasMemory: true,
      nuqsOnUrlUpdate: onUrlUpdate,
    });
    const cards = await screen.findByLabelText("Approval outcomes");
    await waitFor(() => expect(requests).toHaveLength(1));
    // Let the mount-time search debounce commit before selecting a metric:
    // the in-memory URL adapter resets pending writes when it re-renders.
    await waitFor(() => expect(onUrlUpdate).toHaveBeenCalled());
    onUrlUpdate.mockClear();
    await user.click(within(cards).getByRole("button", { name: /^Show P95 rounds to approval trend/ }));
    await waitFor(() => {
      const update = onUrlUpdate.mock.calls.at(-1)?.[0];
      expect(update?.searchParams.get("analytics_metric")).toBe("p95_rounds_to_approval");
      expect(update?.searchParams.get("range")).toBe("7d");
      expect(update?.searchParams.get("repository")).toBe(repo.id);
      expect(update?.options.history).toBe("replace");
    });
    expect(requests).toHaveLength(1);
    await user.click(screen.getByRole("tab", { name: "Reviews" }));
    await user.click(screen.getByRole("tab", { name: "Analytics" }));
    expect(within(await screen.findByLabelText("Approval outcomes"))
      .getByRole("button", { name: /^Show P95 rounds to approval trend/ }))
      .toHaveAttribute("aria-pressed", "true");
    expect(requests.every((params) => !params.has("analytics_metric"))).toBe(true);
  });

  it("sends full previous calendar month geometry while preserving today's cohort end", async () => {
    const requests: URLSearchParams[] = [];
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews/analytics", ({ request }) => {
      requests.push(new URL(request.url).searchParams);
      return HttpResponse.json({ data: reviewAnalytics } satisfies SingleResponse<CodeReviewAnalytics>);
    }));
    renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "analytics", range: "this_month" } });
    await screen.findByLabelText("Approval outcomes");
    const anchor = new Date();
    const start = new Date(anchor.getFullYear(), anchor.getMonth(), 1);
    expect(requests[0]?.get("created_after")).toBe(start.toISOString());
    expect(requests[0]?.get("trend_current_start")).toBe(start.toISOString());
    expect(requests[0]?.get("trend_current_end")).toBe(new Date(anchor.getFullYear(), anchor.getMonth() + 1, 1).toISOString());
    expect(requests[0]?.get("trend_previous_start")).toBe(new Date(anchor.getFullYear(), anchor.getMonth() - 1, 1).toISOString());
    expect(requests[0]?.get("trend_previous_end")).toBe(start.toISOString());
    expect(requests[0]?.get("created_before")).toBe(new Date(anchor.getFullYear(), anchor.getMonth(), anchor.getDate(), 23, 59, 59, 999).toISOString());
  });

	it("reveals a policy limit targeted by an Insights deep link", async () => {
		mockCodeReviewBaseHandlers();
		window.location.hash = "#policy-max-lines-changed";

		renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });

		expect(await screen.findByRole("spinbutton", { name: "Additions" })).toBeInTheDocument();
		expect(document.getElementById("policy-max-additions")).not.toBeNull();
	});

  it("writes tab navigation to the URL without dropping filters", async () => {
    const user = userEvent.setup();
    const onUrlUpdate = vi.fn();
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/analytics", () =>
        HttpResponse.json({ data: reviewAnalytics } satisfies SingleResponse<CodeReviewAnalytics>)),
    );

    renderWithProviders(<CodeReviewsPage />, {
      searchParams: {
        repository: repo.id,
        range: "7d",
        outcome: "blocked",
      },
      nuqsHasMemory: true,
      nuqsOnUrlUpdate: onUrlUpdate,
    });

    const updatesBeforeAnalyticsNavigation = onUrlUpdate.mock.calls.length;
    await user.click(await screen.findByRole("tab", { name: "Analytics" }));
    await waitFor(() => {
      // The search debounce can replace the URL after the tab's push write.
      const navigationUpdate = onUrlUpdate.mock.calls
        .slice(updatesBeforeAnalyticsNavigation)
        .find(([candidate]) => candidate.searchParams.get("tab") === "analytics" && candidate.options.history === "push")?.[0];
      expect(navigationUpdate?.options.history).toBe("push");
      const update = onUrlUpdate.mock.calls.at(-1)?.[0];
      expect(update?.searchParams.get("tab")).toBe("analytics");
      expect(update?.searchParams.get("repository")).toBe(repo.id);
      expect(update?.searchParams.get("range")).toBe("7d");
      expect(update?.searchParams.get("outcome")).toBe("blocked");
    });

    const updatesBeforeDrilldown = onUrlUpdate.mock.calls.length;
    const drilldown = await screen.findByRole("link", { name: "12 reviewed PRs by anya" });
    drilldown.addEventListener("click", (event) => event.preventDefault(), { capture: true, once: true });
    await user.click(drilldown);
    await act(async () => {
      await new Promise((resolve) => window.setTimeout(resolve, 25));
    });
    expect(
      onUrlUpdate.mock.calls
        .slice(updatesBeforeDrilldown)
        .every(([update]) => update.searchParams.get("tab") === "analytics"),
    ).toBe(true);

    const updatesBeforePolicyNavigation = onUrlUpdate.mock.calls.length;
    await user.click(screen.getByRole("tab", { name: "Policy" }));
    await waitFor(() => {
      const navigationUpdate = onUrlUpdate.mock.calls
        .slice(updatesBeforePolicyNavigation)
        .find(([candidate]) => candidate.searchParams.get("tab") === "policy" && candidate.options.history === "push")?.[0];
      expect(navigationUpdate?.options.history).toBe("push");
      const update = onUrlUpdate.mock.calls.at(-1)?.[0];
      expect(update?.searchParams.get("tab")).toBe("policy");
      expect(update?.searchParams.get("repository")).toBe(repo.id);
      expect(update?.searchParams.get("range")).toBe("7d");
      expect(update?.searchParams.get("outcome")).toBe("blocked");
    });
  });

  it("shows failed and stale attempts when no review completed", async () => {
    const user = userEvent.setup();
    const failedOnlyAnalytics: CodeReviewAnalytics = {
      summary: {
        prs_reviewed: 5,
        prs_with_completed_round: 0,
        approved_by_143: 0,
        not_approved: 0,
        approved_first_round: 0,
        median_rounds_to_approval: null,
        average_rounds_to_approval: null,
        p95_rounds_to_approval: null,
        needs_human_review: 0,
        comment_only: 0,
        blocked: 0,
        approval_not_posted: 0,
        prs_with_failed_attempt: 4,
        prs_with_stale_attempt: 1,
        prs_with_change_breakdown: 0,
        median_additions: null,
        median_deletions: null,
        prs_with_findings: 0,
        prs_with_blocking_findings: 0,
        total_findings: 0,
      },
      approval_rounds: [
        { bucket: "round_1", prs: 0 },
        { bucket: "round_2", prs: 0 },
        { bucket: "round_3", prs: 0 },
        { bucket: "round_4_plus", prs: 0 },
        { bucket: "not_yet_approved", prs: 5 },
      ],
      authors: [],
      non_approval_reasons: [],
      comment_requests_total: 0,
      comment_requests_by_user: [],
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/analytics", () =>
        HttpResponse.json({
          data: failedOnlyAnalytics,
        } satisfies SingleResponse<CodeReviewAnalytics>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });
    await user.click(await screen.findByRole("tab", { name: "Analytics" }));

    expect(await screen.findByRole("button", { name: "About PRs reviewed" })).toBeInTheDocument();
    expect(screen.getByText(/4 PRs had a failed attempt/)).toBeInTheDocument();
    expect(screen.getByText("Not yet approved")).toBeInTheDocument();
  });

  it("uses the shared empty state when completed reviews have no author attribution", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/analytics", () =>
        HttpResponse.json({
          data: {
            ...reviewAnalytics,
            authors: [],
          },
        } satisfies SingleResponse<CodeReviewAnalytics>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });
    await user.click(await screen.findByRole("tab", { name: "Analytics" }));

    expect(await screen.findByText("No author attribution available")).toBeInTheDocument();
    expect(
      screen.getByText("Completed reviews in this report could not be matched to a pull request author."),
    ).toBeInTheDocument();
    expect(screen.queryByRole("table", { name: "Code review analytics by PR author" })).not.toBeInTheDocument();
  });

  it("applies shared filters to rows and stats while status scopes review activity only", async () => {
    const user = userEvent.setup();
    const listRequests: URLSearchParams[] = [];
    const statsRequests: URLSearchParams[] = [];
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        listRequests.push(new URL(request.url).searchParams);
        return HttpResponse.json({
          data: [review],
          meta: {},
        } satisfies ListResponse<CodeReviewListItem>);
      }),
      http.get("/api/v1/code-reviews/stats", ({ request }) => {
        statsRequests.push(new URL(request.url).searchParams);
        return HttpResponse.json({
          data: reviewStats,
        } satisfies SingleResponse<CodeReviewStats>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });

    expect(await screen.findByRole("button", { name: "Time window" })).toHaveTextContent("Last 30 days");
    await waitFor(() => {
      expect(listRequests.at(-1)?.get("created_after")).toBeTruthy();
      expect(statsRequests.at(-1)?.get("created_after")).toBeTruthy();
      expect(listRequests.at(-1)?.get("activity_status")).toBe("current");
      expect(statsRequests.at(-1)?.get("activity_status")).toBe("current");
    });
    await user.click(screen.getByRole("button", { name: "Sort by PR ascending" }));
    await waitFor(() => expect(listRequests.at(-1)?.get("sort_by")).toBe("pull_request"));
    expect(listRequests.at(-1)?.get("sort_order")).toBe("asc");
    await user.click(screen.getByRole("button", { name: "Sort by PR descending" }));
    await waitFor(() => expect(listRequests.at(-1)?.get("sort_order")).toBe("desc"));
    // A third click has to reach the default newest-first order again;
    // otherwise the two-state cycle strands the user in an explicit sort.
    await user.click(screen.getByRole("button", { name: "Stop sorting by PR" }));
    await waitFor(() => expect(listRequests.at(-1)?.has("sort_by")).toBe(false));
    expect(listRequests.at(-1)?.has("sort_order")).toBe(false);
    const initialListCreatedAfter = listRequests.at(-1)?.get("created_after");
    const initialStatsCreatedAfter = statsRequests.at(-1)?.get("created_after");

    await user.click(screen.getByRole("button", { name: "Time window" }));
    await user.click(await screen.findByRole("button", { name: /Last 7 days/ }));

    expect(await screen.findByRole("button", { name: "Time window" })).toHaveTextContent("Last 7 days");
    await waitFor(() => {
      expect(listRequests.at(-1)?.get("created_after")).not.toBe(initialListCreatedAfter);
      expect(statsRequests.at(-1)?.get("created_after")).not.toBe(initialStatsCreatedAfter);
    });
    expectCreatedAfterDaysAgo(listRequests.at(-1)?.get("created_after") ?? undefined, 7);
    expectCreatedAfterDaysAgo(statsRequests.at(-1)?.get("created_after") ?? undefined, 7);

    await user.click(screen.getByRole("button", { name: /Filter reviews/i }));
    await user.click(screen.getByRole("combobox", { name: "Repository" }));
    await user.click(await screen.findByRole("option", { name: "acme/api" }));
    await user.click(screen.getByRole("combobox", { name: "Outcome" }));
    await user.click(await screen.findByRole("option", { name: "Blocked" }));
    await user.click(screen.getByRole("combobox", { name: "Risk" }));
    await user.click(await screen.findByRole("option", { name: "Needs review" }));
    await user.click(screen.getByRole("combobox", { name: "Reason" }));
    await user.click(await screen.findByRole("option", { name: "Reviewers found a blocking issue" }));
    await user.click(screen.getByRole("combobox", { name: "Status" }));
    await user.click(await screen.findByRole("option", { name: "Completed" }));
    await user.type(screen.getByRole("textbox", { name: "Search code reviews" }), "invoice");

    await waitFor(() => {
      const listParams = listRequests.at(-1);
      const statsParams = statsRequests.at(-1);
      for (const params of [listParams, statsParams]) {
        expect(params?.get("repository_id")).toBe(repo.id);
        expect(params?.get("decision")).toBe("blocked");
        expect(params?.get("risk")).toBe("needs_review");
        expect(params?.get("reason")).toBe("blocking_findings");
        expect(params?.get("search")).toBe("invoice");
        expectCreatedAfterDaysAgo(params?.get("created_after") ?? undefined, 7);
      }
      expect(listParams?.get("activity_status")).toBe("completed");
      expect(statsParams?.get("activity_status")).toBe("current");
      expect(listParams?.get("status")).toBeNull();
      expect(statsParams?.get("status")).toBeNull();
    });
    expect(
      [...new Set(listRequests.flatMap((params) => params.has("search") ? [params.get("search")] : []))],
    ).toEqual(["invoice"]);
    expect(
      [...new Set(statsRequests.flatMap((params) => params.has("search") ? [params.get("search")] : []))],
    ).toEqual(["invoice"]);
  });

  it("restores a custom date range from the URL and sends both boundaries", async () => {
    const listRequests: URLSearchParams[] = [];
    const statsRequests: URLSearchParams[] = [];
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        listRequests.push(new URL(request.url).searchParams);
        return HttpResponse.json({ data: [review], meta: {} } satisfies ListResponse<CodeReviewListItem>);
      }),
      http.get("/api/v1/code-reviews/stats", ({ request }) => {
        statsRequests.push(new URL(request.url).searchParams);
        return HttpResponse.json({ data: reviewStats } satisfies SingleResponse<CodeReviewStats>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { range: "custom:2026-07-01:2026-07-31" },
    });

    expect(await screen.findByRole("button", { name: "Time window" }))
      .toHaveTextContent("Jul 1, 2026 – Jul 31, 2026");
    await waitFor(() => {
      for (const params of [listRequests.at(-1), statsRequests.at(-1)]) {
        expect(params?.get("created_after")).toBe(new Date(2026, 6, 1, 0, 0, 0, 0).toISOString());
        expect(params?.get("created_before")).toBe(new Date(2026, 6, 31, 23, 59, 59, 999).toISOString());
      }
    });
  });

  it("keeps superseded history out of headline metrics and ordinary activity by default", async () => {
    const user = userEvent.setup();
    const listStatuses: string[] = [];
    const statsStatuses: string[] = [];
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        listStatuses.push(new URL(request.url).searchParams.get("activity_status") ?? "");
        return HttpResponse.json({ data: [review], meta: { total_count: 1 } });
      }),
      http.get("/api/v1/code-reviews/stats", ({ request }) => {
        statsStatuses.push(new URL(request.url).searchParams.get("activity_status") ?? "");
        return HttpResponse.json({ data: reviewStats });
      }),
    );

    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });

    await waitFor(() => {
      expect(listStatuses).toContain("current");
      expect(statsStatuses.length).toBeGreaterThan(0);
      expect(new Set(statsStatuses)).toEqual(new Set(["current"]));
    });
    await user.click(screen.getByRole("combobox", { name: "Status" }));
    await user.click(await screen.findByRole("option", { name: "Superseded history" }));
    await waitFor(() => {
      expect(listStatuses).toContain("superseded");
      expect(new Set(statsStatuses)).toEqual(new Set(["current"]));
    });

    await user.click(screen.getByRole("combobox", { name: "Status" }));
    await user.click(await screen.findByRole("option", { name: "All attempts" }));
    await waitFor(() => {
      expect(listStatuses).toContain("all");
      expect(new Set(statsStatuses)).toEqual(new Set(["current"]));
    });
  });

  it("clears the whole-page time window from the filtered empty state", async () => {
    const user = userEvent.setup();
    const listCreatedAfterValues: Array<string | null> = [];
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        const createdAfter = new URL(request.url).searchParams.get("created_after");
        listCreatedAfterValues.push(createdAfter);
        return HttpResponse.json({
          data: createdAfter ? [] : [review],
          meta: {},
        } satisfies ListResponse<CodeReviewListItem>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });

    expect(await screen.findByText("No reviews match these filters")).toBeInTheDocument();
    expect(listCreatedAfterValues.at(-1)).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "Clear filters" }));

    expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    await waitFor(() => expect(listCreatedAfterValues.at(-1)).toBeNull());
    expect(screen.getByRole("button", { name: "Time window" })).toHaveTextContent("All time");
  });

  it("keeps rows and metrics visible while the rolling window refreshes", async () => {
    const originalSetTimeout = globalThis.setTimeout.bind(globalThis);
    let refreshRollingWindow: (() => void) | undefined;
    const timeoutSpy = vi.spyOn(globalThis, "setTimeout").mockImplementation((handler, timeout, ...args) => {
      if (typeof timeout === "number" && timeout >= 59_000 && timeout <= 60_000) {
        refreshRollingWindow = () => {
          if (typeof handler === "function") handler(...args);
        };
        return originalSetTimeout(() => undefined, timeout);
      }
      return originalSetTimeout(handler, timeout, ...args);
    });
    const createdAfterValues: string[] = [];
    let blockListRefresh = false;
    let blockStatsRefresh = false;
    let releaseListRefresh: (() => void) | undefined;
    let releaseStatsRefresh: (() => void) | undefined;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", async ({ request }) => {
        createdAfterValues.push(new URL(request.url).searchParams.get("created_after") ?? "");
        if (blockListRefresh) {
          blockListRefresh = false;
          await new Promise<void>((resolve) => {
            releaseListRefresh = resolve;
          });
        }
        return HttpResponse.json({
          data: [review],
          meta: {},
        } satisfies ListResponse<CodeReviewListItem>);
      }),
      http.get("/api/v1/code-reviews/stats", async () => {
        if (blockStatsRefresh) {
          blockStatsRefresh = false;
          await new Promise<void>((resolve) => {
            releaseStatsRefresh = resolve;
          });
        }
        return HttpResponse.json({
          data: reviewStats,
        } satisfies SingleResponse<CodeReviewStats>);
      }),
    );

    try {
      renderWithProviders(<CodeReviewsPage />);

      expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
      const stats = await screen.findByRole("region", { name: "Code review statistics" });
      expect(await within(stats).findByText("128")).toBeInTheDocument();
      expect(refreshRollingWindow).toBeTypeOf("function");
      const initialCreatedAfter = createdAfterValues.at(-1);

      blockListRefresh = true;
      blockStatsRefresh = true;
      const nowSpy = vi.spyOn(Date, "now").mockReturnValue(Date.now() + 60_000);
      act(() => refreshRollingWindow?.());
      nowSpy.mockRestore();

      await waitFor(() => {
        expect(releaseListRefresh).toBeTypeOf("function");
        expect(releaseStatsRefresh).toBeTypeOf("function");
      });
      expect(screen.getAllByText("#428 Fix invoice rounding")).toHaveLength(2);
      expect(within(stats).getByText("128")).toBeInTheDocument();
      expect(screen.queryByText("No reviews match these filters")).not.toBeInTheDocument();

      act(() => {
        releaseListRefresh?.();
        releaseStatsRefresh?.();
      });
      await waitFor(() => expect(createdAfterValues.at(-1)).not.toBe(initialCreatedAfter));
    } finally {
      releaseListRefresh?.();
      releaseStatsRefresh?.();
      timeoutSpy.mockRestore();
    }
  });

  it("labels cached metrics as stale when a background refresh fails", async () => {
    const user = userEvent.setup();
    const queryClient = createTestQueryClient();
    let statsRequests = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/stats", () => {
        statsRequests += 1;
        if (statsRequests === 2) {
          return HttpResponse.json(
            {
              error: {
                code: "CODE_REVIEW_STATS_LOAD_FAILED",
                message: "failed to load code review stats",
              },
            },
            { status: 503 },
          );
        }
        return HttpResponse.json({
          data: reviewStats,
        } satisfies SingleResponse<CodeReviewStats>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />, { queryClient });

    const stats = await screen.findByRole("region", { name: "Code review statistics" });
    expect(await within(stats).findByText("128")).toBeInTheDocument();

    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.stats() });
    });

    const staleNotice = await within(stats).findByRole("alert");
    expect(staleNotice).toHaveTextContent("Metrics may be out of date");
    expect(staleNotice).toHaveTextContent("Showing the last successful result");
    expect(within(stats).getByText("128")).toBeInTheDocument();

    await user.click(within(staleNotice).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(within(stats).queryByRole("alert")).not.toBeInTheDocument());
    expect(statsRequests).toBeGreaterThanOrEqual(3);
  });

  // The dispute queue and every GitHub dispute reply deep-link to
  // ?evidence=<session id>. The reviews list is windowed to 30 days and paged at
  // 50, so the sheet has to be able to open a review the list never loaded.
  it("opens the evidence sheet for a deep link to a review outside the loaded list", async () => {
    mockCodeReviewBaseHandlers();
    const archived: CodeReviewListItem = {
      ...review,
      id: "review-9",
      session_id: "session-9",
      github_pr_number: 311,
      pull_request_title: "Archived rounding fix",
    };
    let detailRequests = 0;
    server.use(
      // The list only ever returns the recent review, exactly as a 30-day
      // window would.
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [review], meta: { total_count: 1 } } satisfies ListResponse<CodeReviewListItem>),
      ),
      http.get("/api/v1/code-reviews/session-9", () => {
        detailRequests += 1;
        return HttpResponse.json({ data: archived } satisfies SingleResponse<CodeReviewListItem>);
      }),
      http.get("/api/v1/code-reviews/session-9/evidence", () =>
        HttpResponse.json({ data: evidence } satisfies SingleResponse<CodeReviewEvidence>),
      ),
      http.get("/api/v1/code-reviews/session-9/disputes", () =>
        HttpResponse.json({ data: [], meta: {} } satisfies ListResponse<CodeReviewDispute>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { evidence: "session-9" },
      nuqsHasMemory: true,
    });

    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #311/i });
    expect(within(evidenceSheet).getByText("Archived rounding fix")).toBeInTheDocument();
    expect(detailRequests).toBe(1);
  });

  it("explains an unresolvable evidence deep link instead of doing nothing", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/session-9", () =>
        HttpResponse.json({ error: { code: "CODE_REVIEW_NOT_FOUND", message: "code review not found" } }, { status: 404 }),
      ),
      // The evidence query keys off the same URL param, so it fires and 404s too.
      http.get("/api/v1/code-reviews/session-9/evidence", () =>
        HttpResponse.json({ error: { code: "CODE_REVIEW_NOT_FOUND", message: "code review not found" } }, { status: 404 }),
      ),
    );

    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { evidence: "session-9" },
      nuqsHasMemory: true,
    });

    const notice = await screen.findByRole("alert");
    expect(notice).toHaveTextContent("That code review could not be opened");
    // Clearing the link must return the page to its ordinary state.
    await user.click(within(notice).getByRole("button", { name: "Clear the evidence link" }));
    await waitFor(() => expect(screen.queryByRole("alert")).not.toBeInTheDocument());
  });

  it("loads the immutable policy snapshot for a review already in the loaded list", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    let detailRequests = 0;
    server.use(
      http.get("/api/v1/auth/me", () => HttpResponse.json({ data: { id: "viewer-1", org_id: "org-1", email: "viewer@example.com", name: "Viewer", role: "viewer", created_at: "2026-01-01T00:00:00Z" } })),
      http.get("/api/v1/code-reviews/session-1", () => {
        detailRequests += 1;
        return HttpResponse.json({ data: { ...review, policy_snapshot: {
          available: true, policy_id: "recorded-policy", scope: "repository", version: 7,
          config: { ...policy.config, automated_approval_policy: "Historical approval guidance" },
        } } } satisfies SingleResponse<CodeReviewListItem>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });

    await user.click((await screen.findAllByRole("button", { name: /View review/i }))[0]);
    expect(await screen.findByRole("dialog", { name: /Review for #428/i })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Policy used for this decision" }));
    expect(await screen.findByText("Repository policy · Version 7")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Review behavior" }));
    expect(screen.getByText("Historical approval guidance")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "View current repository policy" })).toHaveAttribute("href", "/code-reviews?tab=policy&policy_repository_id=repo-1");
    expect(detailRequests).toBe(1);
  });

  it("uses the standard error notice and retries evidence loading", async () => {
    const user = userEvent.setup();
    let evidenceRequests = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/session-1/evidence", () => {
        evidenceRequests += 1;
        if (evidenceRequests === 1) {
          return HttpResponse.json(
            {
              error: {
                code: "unavailable",
                message: "temporarily unavailable",
              },
            },
            { status: 503 },
          );
        }
        return HttpResponse.json({
          data: evidence,
        } satisfies SingleResponse<CodeReviewEvidence>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    await user.click(screen.getAllByRole("button", { name: /View review/i })[0]);
    const evidenceSheet = await screen.findByRole("dialog", {
      name: /Review for #428/i,
    });
    expect(within(evidenceSheet).getByRole("alert")).toHaveTextContent("Evidence could not be loaded");

    await user.click(within(evidenceSheet).getByRole("button", { name: "Retry" }));

    await user.click(await within(evidenceSheet).findByRole("button", { name: /^Reviewer outputs/ }));
    expect(await within(evidenceSheet).findByText("No blocking issues found.")).toBeInTheDocument();
    expect(evidenceRequests).toBe(2);
  });

  it("records unsafe approval feedback and shows it in the review timeline", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    await user.click(screen.getAllByRole("button", { name: /View review/i })[0]);
    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #428/i });
    await user.click(within(evidenceSheet).getByRole("button", { name: "Decision feedback" }));
    await user.click(await within(evidenceSheet).findByRole("button", { name: "Report an unsafe approval" }));

    const feedbackDialog = await screen.findByRole("dialog", { name: "Report an unsafe approval" });
    await user.type(within(feedbackDialog).getByLabelText("What should be reconsidered?"), "This approval missed an authorization bypass.");
    await user.click(within(feedbackDialog).getByLabelText(/blocking findings/i));
    await user.click(within(feedbackDialog).getByRole("button", { name: "Record feedback" }));

    expect(await within(evidenceSheet).findByText("This approval missed an authorization bypass.")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Pending")).toBeInTheDocument();
  });

  it("labels a classified bare mention as an ordinary review request", async () => {
    const user = userEvent.setup();
    const reviewRequest: CodeReviewDispute = {
      id: "review-request-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "approved", direction: "should_not_have_approved", filed_by_login: "anya",
      author_association: "MEMBER", author_is_pr_author: true, repository_visibility: "private",
      trusted: true, source: "github_comment", body: "@acme/reviewers please review again",
      contested_reason_codes: [], intake_status: "discarded", routing: "review_request",
      reassessment_status: "not_requested", queue_signals: {}, queue_priority: 0,
      reply_status: "not_applicable", version: 2, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/session-1/disputes", () =>
        HttpResponse.json({ data: [reviewRequest], meta: {} } satisfies ListResponse<CodeReviewDispute>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    await user.click(screen.getAllByRole("button", { name: /View review/i })[0]);
    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #428/i });
    await user.click(within(evidenceSheet).getByRole("button", { name: "Decision feedback" }));
    expect(await within(evidenceSheet).findByText("Review requested")).toBeInTheDocument();
    expect(within(evidenceSheet).getByText("Ordinary review request")).toBeInTheDocument();
    expect(within(evidenceSheet).queryByText("Discarded")).not.toBeInTheDocument();
  });

  it("does not request or show decision feedback for viewer roles", async () => {
    const user = userEvent.setup();
    let disputeRequests = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/auth/me", () => HttpResponse.json({
        data: {
          id: "viewer-1",
          org_id: "org-1",
          email: "viewer@example.com",
          name: "Viewer",
          role: "viewer",
          created_at: "2026-01-01T00:00:00Z",
        } satisfies User,
      })),
      http.get("/api/v1/code-reviews/session-1/disputes", () => {
        disputeRequests += 1;
        return HttpResponse.json({ data: [], meta: {} } satisfies ListResponse<CodeReviewDispute>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    await user.click(screen.getAllByRole("button", { name: /View review/i })[0]);
    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #428/i });

    expect(within(evidenceSheet).queryByText("Decision feedback")).not.toBeInTheDocument();
    expect(disputeRequests).toBe(0);
  });

  it("opens the linked evidence timeline from the dispute URL", async () => {
    mockCodeReviewBaseHandlers();

    renderWithProviders(<CodeReviewsPage />, { searchParams: { evidence: "session-1" } });

    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #428/i });
    expect(within(evidenceSheet).getByText("Decision feedback")).toBeInTheDocument();
  });

  it("keeps the dispute list concise and submits a CAS adjudication from the review sheet", async () => {
    const user = userEvent.setup();
    let updateBody: unknown;
    let currentTime = 1_000;
    const performanceNow = vi.spyOn(performance, "now").mockImplementation(() => currentTime);
    const dispute: CodeReviewDispute = {
      id: "dispute-queue-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "blocked", direction: "should_have_approved", filed_by_login: "anya",
      author_association: "MEMBER", author_is_pr_author: true, repository_visibility: "private",
      trusted: true, source: "app_ui", body: "The size exception was already approved.",
      contested_reason_codes: ["lines_limit_exceeded"], intake_status: "triaged", routing: "policy_signal_only",
      reassessment_status: "not_requested", adjudication_status: "pending", queue_signals: {
        pull_request_title: "Fix invoice rounding", github_repository: "acme/api", github_pr_number: 428,
        github_pr_url: "https://github.com/acme/api/pull/428",
        independent_human_contradiction: true, reassessment_unchanged: true,
        filer_is_not_pr_author: true, repeat_reason_disputes_14_days: 3,
        ranking_enabled: true,
      }, queue_priority: 75,
      reply_status: "not_applicable", version: 3, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
    };
    const secondDispute: CodeReviewDispute = {
      ...dispute,
      id: "dispute-queue-2",
      body: "A second objection under review.",
      queue_signals: {},
      queue_priority: 0,
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-disputes", () => HttpResponse.json({ data: [dispute, secondDispute], meta: {} } satisfies ListResponse<CodeReviewDispute>)),
      http.patch("/api/v1/code-review-disputes/dispute-queue-1", async ({ request }) => {
        updateBody = await request.json();
        return HttpResponse.json({ data: { ...dispute, adjudication_status: "upheld", version: 4 } } satisfies SingleResponse<CodeReviewDispute>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: "Disputes" }));
    const disputeTable = await screen.findByRole("table", { name: "Code review disputes" });
    expect(within(disputeTable).getByRole("columnheader", { name: "Objection" })).toBeInTheDocument();
    expect(within(disputeTable).getByRole("columnheader", { name: "Original decision" })).toBeInTheDocument();
    expect(within(disputeTable).getByRole("columnheader", { name: "Reassessment" })).toBeInTheDocument();
    expect(within(disputeTable).queryByRole("columnheader", { name: "Queue signals" })).not.toBeInTheDocument();
    expect(within(disputeTable).queryByRole("columnheader", { name: "Trust" })).not.toBeInTheDocument();
    expect(screen.queryByText("Human reviewer disagreed")).not.toBeInTheDocument();
    const disputeRow = within(disputeTable).getByText("The size exception was already approved.").closest("tr");
    expect(disputeRow).not.toBeNull();
    // Self-describing, so it cannot read as a second verdict beside "Blocked".
    expect(within(disputeRow as HTMLTableRowElement).getByText("Asks to approve")).toBeInTheDocument();
    await user.click(within(disputeRow as HTMLTableRowElement).getByRole("button", { name: "Review dispute on acme/api #428" }));
    const disputeSheet = await screen.findByRole("dialog", { name: "Review dispute" });
    expect(within(disputeSheet).getByText("Human reviewer disagreed")).toBeInTheDocument();
    expect(within(disputeSheet).queryByRole("link", { name: /View reassessment/ })).not.toBeInTheDocument();
    expect(within(disputeSheet).queryByRole("heading", { name: "Status detail" })).not.toBeInTheDocument();
    expect(within(disputeSheet).getByText("Same result after reassessment")).toBeInTheDocument();
    expect(within(disputeSheet).getByText("Filed by another contributor")).toBeInTheDocument();
    expect(within(disputeSheet).getByText("3 similar objections")).toBeInTheDocument();
    expect(within(disputeSheet).getByText("Queue priority 75")).toBeInTheDocument();
    expect(within(disputeSheet).getByRole("link", { name: "acme/api #428" })).toHaveAttribute("href", "https://github.com/acme/api/pull/428");
    currentTime = 2_000;
    await user.type(within(disputeSheet).getByLabelText(/Decision note/), "Confirmed exception in the policy record.");
    await user.click(within(disputeSheet).getByRole("button", { name: "Uphold" }));

    await waitFor(() => expect(updateBody).toEqual({
      expected_version: 3,
      adjudication_status: "upheld",
      adjudication_note: "Confirmed exception in the policy record.",
      policy_owner_active_seconds: 1,
    }));
    performanceNow.mockRestore();
  });

  // policy_owner_active_seconds feeds the adjudication-effort analytics, so the
  // pauses matter as much as the accumulation: time spent on a different
  // dispute, or with the window backgrounded, must not be billed.
  it("bills only time spent actively on the dispute being adjudicated", async () => {
    const user = userEvent.setup();
    let updateBody: unknown;
    let currentTime = 1_000;
    const performanceNow = vi.spyOn(performance, "now").mockImplementation(() => currentTime);
    const first: CodeReviewDispute = {
      id: "dispute-timing-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "blocked", direction: "should_have_approved", filed_by_login: "anya",
      author_association: "MEMBER", author_is_pr_author: true, repository_visibility: "private",
      trusted: true, source: "app_ui", body: "First objection to read.",
      contested_reason_codes: [], intake_status: "triaged", routing: "policy_signal_only",
      reassessment_status: "not_requested", adjudication_status: "pending",
      queue_signals: { github_repository: "acme/api", github_pr_number: 428 }, queue_priority: 0,
      reply_status: "not_applicable", version: 3, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
    };
    const second: CodeReviewDispute = {
      ...first,
      id: "dispute-timing-2",
      body: "Second objection to adjudicate.",
      queue_signals: { github_repository: "acme/api", github_pr_number: 429 },
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-disputes", () => HttpResponse.json({ data: [first, second], meta: {} } satisfies ListResponse<CodeReviewDispute>)),
      http.patch("/api/v1/code-review-disputes/dispute-timing-2", async ({ request }) => {
        updateBody = await request.json();
        return HttpResponse.json({ data: { ...second, adjudication_status: "upheld", version: 4 } } satisfies SingleResponse<CodeReviewDispute>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: "Disputes" }));
    const disputeTable = await screen.findByRole("table", { name: "Code review disputes" });

    // 1s spent on the first dispute, then closed. It must not reach the second.
    await user.click(within(disputeTable).getByRole("button", { name: "Review dispute on acme/api #428" }));
    const firstSheet = await screen.findByRole("dialog", { name: "Review dispute" });
    expect(within(firstSheet).getByText("First objection to read.")).toBeInTheDocument();
    currentTime = 2_000;
    await user.click(within(firstSheet).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Review dispute" })).not.toBeInTheDocument());

    currentTime = 50_000;
    await user.click(within(disputeTable).getByRole("button", { name: "Review dispute on acme/api #429" }));
    const secondSheet = await screen.findByRole("dialog", { name: "Review dispute" });
    expect(within(secondSheet).getByText("Second objection to adjudicate.")).toBeInTheDocument();

    // 1s of real attention, then the window is backgrounded for 39s.
    currentTime = 51_000;
    fireEvent.blur(window);
    currentTime = 90_000;
    fireEvent.focus(window);
    await user.click(within(secondSheet).getByRole("button", { name: "Uphold" }));

    await waitFor(() => expect(updateBody).toEqual({
      expected_version: 3,
      adjudication_status: "upheld",
      policy_owner_active_seconds: 1,
    }));
    performanceNow.mockRestore();
  });

  // The queue polls while the sheet is open. A snapshot taken at click time
  // would show pre-reassessment context and submit a stale CAS version.
  it("refreshes the open dispute sheet when the queue reports a newer version", async () => {
    const user = userEvent.setup();
    const queryClient = createTestQueryClient();
    let updateBody: unknown;
    let reassessmentLanded = false;
    const pending: CodeReviewDispute = {
      id: "dispute-fresh-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "blocked", direction: "should_have_approved", filed_by_login: "anya",
      author_association: "MEMBER", author_is_pr_author: true, repository_visibility: "private",
      trusted: true, source: "app_ui", body: "Reassess this block please.",
      contested_reason_codes: [], intake_status: "triaged", routing: "reassess",
      reassessment_status: "running", adjudication_status: "pending",
      queue_signals: { github_repository: "acme/api", github_pr_number: 428 }, queue_priority: 0,
      reply_status: "not_applicable", version: 3, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
    };
    const reassessed: CodeReviewDispute = {
      ...pending,
      reassessment_status: "completed",
      reassessment_decision: "approved",
      reassessment_flipped: true,
      version: 4,
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-disputes", () =>
        HttpResponse.json({ data: [reassessmentLanded ? reassessed : pending], meta: {} } satisfies ListResponse<CodeReviewDispute>)),
      http.patch("/api/v1/code-review-disputes/dispute-fresh-1", async ({ request }) => {
        updateBody = await request.json();
        return HttpResponse.json({ data: { ...reassessed, adjudication_status: "upheld", version: 5 } } satisfies SingleResponse<CodeReviewDispute>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />, { queryClient });

    await user.click(await screen.findByRole("tab", { name: "Disputes" }));
    const disputeTable = await screen.findByRole("table", { name: "Code review disputes" });
    await user.click(within(disputeTable).getByRole("button", { name: "Review dispute on acme/api #428" }));
    const disputeSheet = await screen.findByRole("dialog", { name: "Review dispute" });
    expect(within(disputeSheet).getByText("Running")).toBeInTheDocument();

    reassessmentLanded = true;
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: ["code-reviews", "dispute-queue"] });
    });

    // The reassessment landed while the sheet was open: the policy owner sees
    // the flip they are adjudicating against, not the stale "Running".
    expect(await within(disputeSheet).findByText("Decision changed")).toBeInTheDocument();
    expect(within(disputeSheet).getByText("Approved")).toBeInTheDocument();
    // The queue row behind the sheet tracks the same refresh.
    expect(within(disputeTable).getByText("Approved")).toBeInTheDocument();
    expect(within(disputeTable).getByText("Decision changed")).toBeInTheDocument();

    await user.click(within(disputeSheet).getByRole("button", { name: "Uphold" }));
    await waitFor(() => expect(updateBody).toEqual({
      expected_version: 4,
      adjudication_status: "upheld",
      policy_owner_active_seconds: expect.any(Number),
    }));
  });

  // "Not run" is a deliberate state; "Failed" means the evidence the policy
  // owner expected is missing. They must not read the same.
  it("flags a failed reassessment rather than showing it as quietly as an unrequested one", async () => {
    const user = userEvent.setup();
    const failed: CodeReviewDispute = {
      id: "dispute-failed-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "blocked", direction: "should_not_have_approved", filed_by_login: "anya",
      author_association: "MEMBER", author_is_pr_author: true, repository_visibility: "private",
      trusted: true, source: "app_ui", body: "The reassessment never produced a result.",
      contested_reason_codes: [], intake_status: "triaged", routing: "reassess",
      reassessment_status: "failed", reassessment_flipped: true, reassessment_decision: "approved", adjudication_status: "pending",
      queue_signals: {}, queue_priority: 0,
      reply_status: "not_applicable", version: 3, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-disputes", () => HttpResponse.json({ data: [failed], meta: {} } satisfies ListResponse<CodeReviewDispute>)),
    );

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: "Disputes" }));
    const disputeTable = await screen.findByRole("table", { name: "Code review disputes" });
    expect(within(disputeTable).getByText("Failed")).toBeInTheDocument();
    expect(within(disputeTable).queryByText("Decision changed")).not.toBeInTheDocument();
    expect(within(disputeTable).queryByText("Approved")).not.toBeInTheDocument();
    expect(within(disputeTable).getByText("Evidence unavailable")).toBeInTheDocument();
    // Falls back to the reviewed commit when the PR context is missing.
    expect(within(disputeTable).getByRole("button", { name: `Review dispute on commit ${review.head_sha.slice(0, 7)}` })).toBeInTheDocument();
    expect(within(disputeTable).getByText("Asks not to approve")).toBeInTheDocument();
  });

  it.each<{ stage: string; state: Partial<CodeReviewDispute>; detail: string }>([
    {
      stage: "intake failure",
      state: { intake_status: "failed" },
      detail: "The objection could not be classified.",
    },
    {
      stage: "reassessment failure",
      state: { reassessment_status: "failed", reassessment_session_id: "session-reassessment" },
      detail: "The reassessment could not load the latest revision.",
    },
    {
      stage: "reply failure",
      state: { reassessment_status: "completed", reassessment_decision: "approved", reassessment_session_id: "session-reassessment", reply_status: "failed" },
      detail: "GitHub reply delivery exhausted its attempts.",
    },
    {
      stage: "superseded reassessment",
      state: { reassessment_status: "superseded", reassessment_session_id: "session-reassessment" },
      detail: "The review target changed before reassessment completed.",
    },
  ])("shows $stage details without confusing the original review and reassessment", async ({ state, detail }) => {
    const user = userEvent.setup();
    const dispute: CodeReviewDispute = {
      id: "dispute-diagnostic-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "blocked", direction: "should_have_approved", filed_by_login: "anya",
      author_association: "MEMBER", author_is_pr_author: true, repository_visibility: "private",
      trusted: true, source: "app_ui", body: "Please reconsider the original decision.",
      contested_reason_codes: [], intake_status: "triaged", routing: "reassess",
      reassessment_status: "not_requested", adjudication_status: "pending",
      queue_signals: {}, queue_priority: 0, reply_status: "not_applicable", status_detail: detail,
      version: 3, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
      ...state,
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-disputes", () => HttpResponse.json({ data: [dispute], meta: {} } satisfies ListResponse<CodeReviewDispute>)),
    );

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: "Disputes" }));
    const disputeTable = await screen.findByRole("table", { name: "Code review disputes" });
    expect(within(disputeTable).queryByText("Evidence unavailable")).not.toBeInTheDocument();
    expect(within(disputeTable).queryByText(detail)).not.toBeInTheDocument();
    if (dispute.reassessment_status === "superseded") {
      expect(within(disputeTable).getByText("Superseded")).toBeInTheDocument();
      expect(within(disputeTable).getByText("Review target changed")).toBeInTheDocument();
      expect(within(disputeTable).queryByText("Failed")).not.toBeInTheDocument();
    }

    await user.click(within(disputeTable).getByRole("button", { name: `Review dispute on commit ${review.head_sha.slice(0, 7)}` }));
    const disputeSheet = await screen.findByRole("dialog", { name: "Review dispute" });
    expect(within(disputeSheet).getByRole("heading", { name: "Status detail" })).toBeInTheDocument();
    expect(within(disputeSheet).getByText(detail)).toBeInTheDocument();
    const evidenceLink = within(disputeSheet).getByRole("link", { name: /View evidence/ });
    expect(evidenceLink).toHaveAttribute("href", "/code-reviews?evidence=session-1");
    expect(evidenceLink).toHaveAttribute("target", "_blank");
    if (dispute.reassessment_session_id) {
      const reassessmentLink = within(disputeSheet).getByRole("link", { name: /View reassessment/ });
      expect(reassessmentLink).toHaveAttribute("href", `/sessions/${dispute.reassessment_session_id}`);
      expect(reassessmentLink).toHaveAttribute("target", "_blank");
    } else {
      expect(within(disputeSheet).queryByRole("link", { name: /View reassessment/ })).not.toBeInTheDocument();
    }
  });

  it("closes the dispute sheet when the dispute leaves the pending queue", async () => {
    const user = userEvent.setup();
    const queryClient = createTestQueryClient();
    let adjudicatedElsewhere = false;
    const pending: CodeReviewDispute = {
      id: "dispute-gone-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "blocked", direction: "should_have_approved", filed_by_login: "anya",
      author_association: "MEMBER", author_is_pr_author: true, repository_visibility: "private",
      trusted: true, source: "app_ui", body: "Another admin is on this one.",
      contested_reason_codes: [], intake_status: "triaged", routing: "policy_signal_only",
      reassessment_status: "not_requested", adjudication_status: "pending",
      queue_signals: { github_repository: "acme/api", github_pr_number: 428 }, queue_priority: 0,
      reply_status: "not_applicable", version: 3, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-disputes", () =>
        HttpResponse.json({ data: adjudicatedElsewhere ? [] : [pending], meta: {} } satisfies ListResponse<CodeReviewDispute>)),
    );

    renderWithProviders(<CodeReviewsPage />, { queryClient });

    await user.click(await screen.findByRole("tab", { name: "Disputes" }));
    const disputeTable = await screen.findByRole("table", { name: "Code review disputes" });
    await user.click(within(disputeTable).getByRole("button", { name: "Review dispute on acme/api #428" }));
    expect(await screen.findByRole("dialog", { name: "Review dispute" })).toBeInTheDocument();

    adjudicatedElsewhere = true;
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: ["code-reviews", "dispute-queue"] });
    });

    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Review dispute" })).not.toBeInTheDocument());
    expect(await screen.findByText("No disputes need adjudication")).toBeInTheDocument();
  });

  it("pages the dispute queue past the first cursor page", async () => {
    const user = userEvent.setup();
    const baseDispute: CodeReviewDispute = {
      id: "dispute-page-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "blocked", direction: "should_have_approved", filed_by_login: "anya",
      author_association: "MEMBER", author_is_pr_author: true, repository_visibility: "private",
      trusted: true, source: "app_ui", body: "First page objection.",
      contested_reason_codes: [], intake_status: "triaged", routing: "policy_signal_only",
      reassessment_status: "not_requested", adjudication_status: "pending", queue_signals: {}, queue_priority: 0,
      reply_status: "not_applicable", version: 3, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
    };
    const requestedCursors: (string | null)[] = [];
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-review-disputes", ({ request }) => {
        const cursor = new URL(request.url).searchParams.get("cursor");
        requestedCursors.push(cursor);
        if (cursor === "dispute-page-1") {
          return HttpResponse.json({
            data: [{ ...baseDispute, id: "dispute-page-2", body: "Second page objection." }],
            meta: {},
          } satisfies ListResponse<CodeReviewDispute>);
        }
        return HttpResponse.json({
          data: [baseDispute],
          meta: { next_cursor: "dispute-page-1" },
        } satisfies ListResponse<CodeReviewDispute>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: "Disputes" }));
    const disputeTable = await screen.findByRole("table", { name: "Code review disputes" });
    expect(within(disputeTable).getByText("First page objection.")).toBeInTheDocument();
    // Without the cursor the badge would cap at the page size and the rest of
    // the queue would be unreachable.
    expect(await within(screen.getByRole("tab", { name: /Disputes/ })).findByText("1+")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Show more" }));

    expect(await within(disputeTable).findByText("Second page objection.")).toBeInTheDocument();
    expect(within(disputeTable).getByText("First page objection.")).toBeInTheDocument();
    // The first-page refetch on tab entry prevents a materialized ranking
    // update from remaining hidden behind the query cache.
    expect(requestedCursors).toEqual([null, null, "dispute-page-1"]);
    expect(screen.queryByRole("button", { name: "Show more" })).not.toBeInTheDocument();
  });

  it("lets an admin promote an untrusted timeline dispute without adjudicating it", async () => {
    const user = userEvent.setup();
    let updateBody: unknown;
    const dispute: CodeReviewDispute = {
      id: "dispute-untrusted-1", org_id: "org-1", session_id: "session-1", pull_request_id: "pr-1",
      repository_id: "repo-1", policy_id: "policy-1", reviewed_head_sha: review.head_sha,
      decision: "approved", direction: "should_not_have_approved", filed_by_login: "external-contributor",
      author_association: "CONTRIBUTOR", author_is_pr_author: true, repository_visibility: "public",
      trusted: false, source: "github_comment", body: "This approval missed an authorization bypass.",
      contested_reason_codes: [], intake_status: "triaged", routing: "policy_signal_only",
      reassessment_status: "not_requested", queue_signals: {}, queue_priority: 0,
      reply_status: "published", version: 2, created_at: "2026-06-26T12:06:00Z", updated_at: "2026-06-26T12:06:00Z",
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews/session-1/disputes", () => HttpResponse.json({ data: [dispute], meta: {} } satisfies ListResponse<CodeReviewDispute>)),
      http.patch("/api/v1/code-review-disputes/dispute-untrusted-1", async ({ request }) => {
        updateBody = await request.json();
        return HttpResponse.json({ data: { ...dispute, trusted: true, trust_override: true, adjudication_status: "pending", version: 3 } } satisfies SingleResponse<CodeReviewDispute>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    await user.click(screen.getAllByRole("button", { name: /View review/i })[0]);
    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #428/i });
    await user.click(within(evidenceSheet).getByRole("button", { name: "Decision feedback" }));
    expect(await within(evidenceSheet).findByRole("link", { name: "Review policy" })).toHaveAttribute("href", "/code-reviews?tab=policy&policy_repository_id=repo-1");
    await user.click(await within(evidenceSheet).findByRole("button", { name: "Promote to policy queue" }));

    await waitFor(() => expect(updateBody).toEqual({ expected_version: 2, trust_override: true }));
  });

  it("loads the next cursor page and updates the visible count", async () => {
    const secondReview = {
      ...review,
      id: "review-2",
      session_id: "session-2",
      github_pr_number: 429,
      pull_request_title: "Fix tax rounding",
    };
    const requestedCursors: Array<string | null> = [];
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        const cursor = new URL(request.url).searchParams.get("cursor");
        requestedCursors.push(cursor);
        return HttpResponse.json(cursor
          ? { data: [secondReview], meta: { total_count: 2 } }
          : { data: [review], meta: { next_cursor: "review-1", total_count: 2 } });
      }),
    );
    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findByText("Showing 1 of 2")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Show 50 more" }));

    expect(await screen.findByText("Showing 2 of 2")).toBeInTheDocument();
    expect(screen.getAllByText("#429 Fix tax rounding")).toHaveLength(2);
    expect(requestedCursors).toContain("review-1");
    expect(screen.queryByRole("button", { name: "Show 50 more" })).not.toBeInTheDocument();
  });

  it("preserves loaded history and offers a refresh when a live review arrives", async () => {
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) =>
        HttpResponse.json(new URL(request.url).searchParams.has("cursor")
          ? { data: [], meta: { total_count: 2 } }
          : { data: [review], meta: { next_cursor: "review-1", total_count: 2 } })),
    );
    renderWithProviders(<CodeReviewsPage />);
    await userEvent.click(await screen.findByRole("button", { name: "Show 50 more" }));

    act(() => sse.onEvent?.());

    expect(await screen.findByText("New reviews are available.")).toBeInTheDocument();
    expect(screen.getAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    await userEvent.click(screen.getByRole("button", { name: "Refresh" }));
    expect(screen.queryByText("New reviews are available.")).not.toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "Show 50 more" })).toBeInTheDocument();
  });

  it("keeps the loaded-history refresh signal when an event arrives on Analytics", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) =>
        HttpResponse.json(new URL(request.url).searchParams.has("cursor")
          ? { data: [], meta: { total_count: 2 } }
          : { data: [review], meta: { next_cursor: "review-1", total_count: 2 } })),
    );
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("button", { name: "Show 50 more" }));
    await user.click(screen.getByRole("tab", { name: "Analytics" }));

    act(() => sse.onEvent?.());

    await user.click(screen.getByRole("tab", { name: "Reviews" }));
    expect(await screen.findByText("New reviews are available.")).toBeInTheDocument();
    expect(screen.getAllByText("#428 Fix invoice rounding")).toHaveLength(2);
  });

  it("does not replace the first page when another feature invalidates review lists", async () => {
    const queryClient = createTestQueryClient();
    let firstPageRequests = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        if (new URL(request.url).searchParams.has("cursor")) {
          return HttpResponse.json({ data: [], meta: { total_count: 2 } });
        }
        firstPageRequests += 1;
        return HttpResponse.json({
          data: [review],
          meta: { next_cursor: "review-1", total_count: 2 },
        });
      }),
    );
    renderWithProviders(<CodeReviewsPage />, { queryClient });
    await userEvent.click(await screen.findByRole("button", { name: "Show 50 more" }));

    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: queryKeys.codeReviews.lists() });
    });

    expect(firstPageRequests).toBe(1);
    expect(screen.getAllByText("#428 Fix invoice rounding")).toHaveLength(2);
  });

  it("does not append an in-flight history page after the filter scope changes", async () => {
    const staleReview = {
      ...review,
      id: "review-stale",
      session_id: "session-stale",
      github_pr_number: 429,
      pull_request_title: "Stale history result",
    };
    let resolveHistory: (() => void) | undefined;
    const historyGate = new Promise<void>((resolve) => {
      resolveHistory = resolve;
    });
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", async ({ request }) => {
        const params = new URL(request.url).searchParams;
        if (params.has("cursor")) {
          await historyGate;
          return HttpResponse.json({ data: [staleReview], meta: { total_count: 2 } });
        }
        return HttpResponse.json({
          data: [review],
          meta: params.get("decision") === "blocked"
            ? { total_count: 1 }
            : { next_cursor: "review-1", total_count: 2 },
        });
      }),
    );
    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });
    await userEvent.click(await screen.findByRole("button", { name: "Show 50 more" }));
    await userEvent.click(screen.getByRole("combobox", { name: "Outcome" }));
    await userEvent.click(await screen.findByRole("option", { name: "Blocked" }));

    act(() => resolveHistory?.());

    await waitFor(() => {
      expect(screen.queryByText("#429 Stale history result")).not.toBeInTheDocument();
      expect(screen.getByText("Showing 1 of 1")).toBeInTheDocument();
    });
  });

  it("preserves loaded reviews and allows retry after a history-page failure", async () => {
    const secondReview = {
      ...review,
      id: "review-2",
      session_id: "session-2",
      github_pr_number: 429,
      pull_request_title: "Recovered history page",
    };
    let historyAttempts = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        if (!new URL(request.url).searchParams.has("cursor")) {
          return HttpResponse.json({
            data: [review],
            meta: { next_cursor: "review-1", total_count: 2 },
          });
        }
        historyAttempts += 1;
        if (historyAttempts === 1) {
          return HttpResponse.json(
            { error: { code: "CODE_REVIEWS_LOAD_FAILED", message: "temporary failure" } },
            { status: 500 },
          );
        }
        return HttpResponse.json({ data: [secondReview], meta: { total_count: 2 } });
      }),
    );
    renderWithProviders(<CodeReviewsPage />);

    await userEvent.click(await screen.findByRole("button", { name: "Show 50 more" }));
    expect(await screen.findByText("Couldn't load more reviews.")).toBeInTheDocument();
    expect(screen.getAllByText("#428 Fix invoice rounding")).toHaveLength(2);

    await userEvent.click(screen.getByRole("button", { name: "Show 50 more" }));
    expect(await screen.findByText("Showing 2 of 2")).toBeInTheDocument();
    expect(screen.getAllByText("#429 Recovered history page")).toHaveLength(2);
  });

  it.each([
    { status: "reserved", label: "Evidence re-check queued", activity: "none" },
    { status: "running", label: "Evidence re-check running", activity: "breathing" },
    { status: "publishing", label: "Evidence re-check publishing", activity: "breathing" },
  ] as const)("shows a $status evidence re-check on desktop and mobile rows", async ({ status, label, activity }) => {
    const active: CodeReviewAssessmentSummary = { id: "recheck-1", session_id: review.session_id, head_sha: review.head_sha, review_scope: "evidence_only", route_reason: "checks_changed", status };
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews", () => HttpResponse.json({ data: [{ ...review, active_assessment: active }], meta: {} })));
    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText(label)).toHaveLength(2);
    const table = screen.getByRole("table");
    const row = within(table).getByRole("row", { name: /#428 Fix invoice rounding/ });
    const mobile = screen.getByLabelText("Code review activity");
    for (const surface of [row, mobile]) {
      const statusLabel = within(surface).getByText(label).closest('[data-slot="status-label"]');
      expect(statusLabel?.querySelector('[data-slot="status-indicator"]')).toHaveAttribute("data-activity", activity);
      expect(within(surface).getByText("Previous result")).toBeInTheDocument();
      expect(within(surface).getByText("Approved")).toBeInTheDocument();
      expect(within(surface).queryByText("Completed")).not.toBeInTheDocument();
    }
  });

  it.each([
    { name: "another session", assessment: { session_id: "other-session" }, stale: false },
    { name: "another head", assessment: { head_sha: "other-head" }, stale: false },
    { name: "a terminal assessment", assessment: { status: "completed" as const }, stale: false },
    { name: "a superseded row", assessment: {}, stale: true },
  ])("does not show an active re-check for $name", async ({ assessment, stale }) => {
    const active: CodeReviewAssessmentSummary = { id: "recheck-1", session_id: review.session_id, head_sha: review.head_sha, review_scope: "evidence_only", route_reason: "checks_changed", status: "running", ...assessment };
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews", () => HttpResponse.json({ data: [{ ...review, stale, active_assessment: active }], meta: {} })));
    renderWithProviders(<CodeReviewsPage />);
    await screen.findAllByText("#428 Fix invoice rounding");
    expect(screen.queryByText("Evidence re-check running")).not.toBeInTheDocument();
    expect(screen.queryByText("Previous result")).not.toBeInTheDocument();
  });

  it("refreshes a running evidence re-check back to the completed result", async () => {
    let active: CodeReviewListItem["active_assessment"] = { id: "recheck-1", session_id: review.session_id, head_sha: review.head_sha, review_scope: "evidence_only", route_reason: "checks_changed", status: "running" };
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews", () => HttpResponse.json({ data: [{ ...review, active_assessment: active }], meta: {} })));
    renderWithProviders(<CodeReviewsPage />);
    expect(await screen.findAllByText("Evidence re-check running")).toHaveLength(2);
    active = null;
    act(() => sse.onEvent?.());
    await waitFor(() => expect(screen.queryByText("Evidence re-check running")).not.toBeInTheDocument());
    expect(screen.queryByText("Previous result")).not.toBeInTheDocument();
    const row = within(screen.getByRole("table")).getByRole("row", { name: /#428 Fix invoice rounding/ });
    expect(within(row).getByText("Completed")).toBeInTheDocument();
  });

  it.each(["queued", "running"] as const)("links %s review titles and updates elapsed duration", async (status) => {
    // Keep background polling outside the two-second duration check. The
    // shared test setup compresses a 30-second poll to 1.5 seconds, which can
    // legitimately rerender the summary while this test checks timer isolation.
    const pollMs = vi.spyOn(pollIntervals, "pollMs").mockImplementation((ms) => ms);
    vi.useFakeTimers({ toFake: ["Date", "setInterval", "clearInterval"] });
    vi.setSystemTime(new Date("2026-06-26T12:06:49Z"));
    const setInterval = vi.spyOn(window, "setInterval");
    const clearInterval = vi.spyOn(window, "clearInterval");
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews", () => HttpResponse.json({
      data: [{ ...review, status, completed_at: undefined, github_review_url: undefined, github_review_id: undefined }],
      meta: {},
    } satisfies ListResponse<CodeReviewListItem>)));
    const queryClient = createTestQueryClient();
    const { unmount } = renderWithProviders(<CodeReviewsPage />, { queryClient });
    try {
      const table = await screen.findByRole("table", { name: "Code reviews" });
      const mobile = screen.getByLabelText("Code review activity");
      for (const container of [table, mobile]) {
        expect(within(container).getByRole("link", { name: "#428 Fix invoice rounding" }))
          .toHaveAttribute("href", review.github_pr_url);
      }
      expect(within(table).getByText("6m 49s")).toBeInTheDocument();
      expect(within(mobile).getByText("Duration: 6m 49s")).toBeInTheDocument();
      act(() => vi.advanceTimersByTime(1_000));
      expect(within(table).getByText("6m 50s")).toBeInTheDocument();
      expect(within(mobile).getByText("Duration: 6m 50s")).toBeInTheDocument();
      const durationTimers = setInterval.mock.calls.flatMap((args, index) =>
        args[1] === 1_000 ? [setInterval.mock.results[index].value] : []);
      expect(durationTimers).toHaveLength(2);
      await waitFor(() => expect(queryClient.isFetching()).toBe(0));
      await act(async () => {
        await new Promise<void>((resolve) => notifyManager.schedule(resolve));
      });
      summaryRenders.mockClear();
      act(() => vi.advanceTimersByTime(1_000));
      expect(within(table).getByText("6m 51s")).toBeInTheDocument();
      expect(summaryRenders).not.toHaveBeenCalled();
    } finally {
      const durationTimers = setInterval.mock.calls.flatMap((args, index) =>
        args[1] === 1_000 ? [setInterval.mock.results[index].value] : []);
      unmount();
      try {
        for (const timer of durationTimers) expect(clearInterval).toHaveBeenCalledWith(timer);
      } finally {
        setInterval.mockRestore();
        clearInterval.mockRestore();
        vi.useRealTimers();
        pollMs.mockRestore();
      }
    }
  });

  it("shows fixed durations for finished reviews and no duration for missing or invalid timestamps", async () => {
    const cases: { status: CodeReviewListItem["status"]; created_at?: string; completed_at?: string; expected: string }[] = [
      { status: "running", created_at: new Date(Date.now() + 60_000).toISOString(), expected: "0s" },
      { status: "completed", completed_at: "2026-06-26T12:06:49Z", expected: "6m 49s" },
      { status: "failed", completed_at: "2026-06-26T12:01:30Z", expected: "1m 30s" },
      { status: "cancelled", completed_at: "2026-06-26T12:00:30Z", expected: "30s" },
      { status: "stale", completed_at: "2026-06-26T12:02:00Z", expected: "2m 0s" },
      { status: "stale", expected: "—" },
      { status: "completed", expected: "—" },
      { status: "completed", created_at: "invalid", completed_at: review.completed_at, expected: "—" },
      { status: "completed", completed_at: "2026-06-26T11:59:00Z", expected: "—" },
    ];
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews", () => HttpResponse.json({
      data: cases.map((testCase, index) => ({ ...review, id: `review-${index}`, session_id: `session-${index}`,
        github_pr_number: 500 + index, status: testCase.status, created_at: testCase.created_at ?? review.created_at, completed_at: testCase.completed_at })),
      meta: {},
    } satisfies ListResponse<CodeReviewListItem>)));
    renderWithProviders(<CodeReviewsPage />);
    const table = await screen.findByRole("table", { name: "Code reviews" });
    for (const [index, testCase] of cases.entries()) {
      const row = within(table).getByRole("row", { name: new RegExp(`#${500 + index} Fix invoice rounding`) });
      expect(within(row).getAllByRole("cell")[4]).toHaveTextContent(testCase.expected);
    }
  });

  it("omits the mobile completion timestamp until a review completes", async () => {
    const queuedReview: CodeReviewListItem = {
      ...review,
      status: "queued",
      decision: undefined,
      acceptable: undefined,
      completed_at: undefined,
      github_review_id: undefined,
      github_review_url: undefined,
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({
          data: [queuedReview],
          meta: {},
        } satisfies ListResponse<CodeReviewListItem>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);

    const mobileActivity = await screen.findByLabelText("Code review activity");
    expect(within(mobileActivity).getByText("Queued")).toBeInTheDocument();
    expect(mobileActivity.querySelector('[data-activity="indeterminate"]')).toBeInTheDocument();
    expect(within(mobileActivity).queryByText("-")).not.toBeInTheDocument();
  });

  it("presents superseded attempts as neutral history rather than failures", async () => {
    const supersededReview: CodeReviewListItem = {
      ...review,
      status: "stale",
      stale: true,
      superseded_by_session_id: "replacement-session",
      decision: "blocked",
      acceptable: false,
      github_review_id: undefined,
      github_review_url: undefined,
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [supersededReview], meta: { total_count: 1 } } satisfies ListResponse<CodeReviewListItem>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { status: "superseded" },
    });

    const supersededLabels = await screen.findAllByText("Superseded");
    expect(supersededLabels).toHaveLength(2);
    expect(screen.getAllByText("No outcome")).toHaveLength(2);
    expect(screen.queryByText("Not applicable")).not.toBeInTheDocument();
    const supersededTable = screen.getByRole("table", { name: "Code reviews" });
    const supersededRow = within(supersededTable).getByRole("row", { name: /#428 Fix invoice rounding/i });
    expect(within(within(supersededRow).getAllByRole("cell")[2]).getByText("—")).toBeInTheDocument();
    for (const label of supersededLabels) {
      expect(label).toHaveClass("text-muted-foreground");
      expect(label).not.toHaveClass("text-destructive");
    }
  });

  it.each(["cancelled", "failed"] as const)("shows no outcome for an unpublished legacy %s attempt on desktop and mobile", async (status) => {
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews", () => HttpResponse.json({
      data: [{ ...review, status, decision: "blocked", acceptable: false, github_review_id: undefined, github_review_url: undefined }], meta: {},
    })));
    renderWithProviders(<CodeReviewsPage />);
    expect(await screen.findAllByText("No outcome")).toHaveLength(2);
    const table = screen.getByRole("table", { name: "Code reviews" });
    const activity = screen.getByLabelText("Code review activity");
    expect(within(table).getByText("No outcome")).toHaveClass("text-muted-foreground");
    expect(within(activity).getByText("No outcome")).toHaveClass("text-muted-foreground");
    expect(screen.queryByText("Blocked")).not.toBeInTheDocument();
  });

  it("preserves a completed historical outcome when the current PR assessment belongs to another session", async () => {
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews", () => HttpResponse.json({
      data: [{ ...review, status: "failed", decision: "blocked", completed_assessment_outcome: true, github_review_id: undefined, github_review_url: undefined,
        current_assessment: { id: "new-assessment", session_id: "new-session", status: "completed", review_scope: "full", route_reason: "initial_full", head_sha: "new-head", publication_state: "confirmed", created_at: review.created_at } }], meta: {},
    })));
    renderWithProviders(<CodeReviewsPage />);
    expect(await screen.findAllByText("Blocked")).toHaveLength(2);
    expect(screen.queryByText("No outcome")).not.toBeInTheDocument();
  });

  it.each(["queued", "running"] as const)("shows preparing workspace for a %s review on desktop and mobile", async (status) => {
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/code-reviews", () => HttpResponse.json({
      data: [{ ...review, status, phase: "preparing_workspace", decision: undefined, acceptable: undefined, completed_at: undefined }], meta: {},
    } satisfies ListResponse<CodeReviewListItem>)));

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("Preparing workspace")).toHaveLength(2);
  });

  it("shows operational phases and the automatic GitHub retry countdown without a manual retry action", async () => {
    const waitingReview: CodeReviewListItem = {
      ...review,
      status: "running",
      phase: "waiting_for_github",
      status_code: "github_rate_limited",
      status_message: "GitHub is rate-limited. The review will resume automatically.",
      retry_at: new Date(Date.now() + 72_000).toISOString(),
      retryable_failure: true,
      decision: undefined,
      acceptable: undefined,
      completed_at: undefined,
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [waitingReview], meta: {} } satisfies ListResponse<CodeReviewListItem>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("Waiting for GitHub")).toHaveLength(2);
    expect(screen.getAllByText("GitHub is rate-limited. The review will resume automatically.")).toHaveLength(2);
    expect(screen.getAllByText(/Retrying in 1m 1[12]s/)).toHaveLength(2);
    expect(screen.queryByRole("button", { name: "Retry review" })).not.toBeInTheDocument();
  });

  it("shows a retryable failure in the evidence sheet and starts a fresh review", async () => {
    const user = userEvent.setup();
    const failedReview: CodeReviewListItem = {
      ...review,
      status: "failed",
      status_code: "reviewer_failed",
      status_message: "Reviewer agents did not produce usable output.",
      retryable_failure: true,
      retry_eligible: true,
      decision: "blocked",
      acceptable: false,
      completed_at: "2026-06-26T12:05:00Z",
      github_review_id: undefined,
      github_review_url: undefined,
    };
    let requestedSessionId: string | null = null;
    let releaseRetry!: () => void;
    const retryGate = new Promise<void>((resolve) => {
      releaseRetry = resolve;
    });
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/auth/me", () =>
        HttpResponse.json({
          data: {
            id: "member-1",
            org_id: "org-1",
            email: "member@example.com",
            name: "Member User",
            role: "member",
            created_at: "2026-01-01T00:00:00Z",
          },
        } satisfies SingleResponse<User>),
      ),
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [failedReview], meta: {} } satisfies ListResponse<CodeReviewListItem>),
      ),
      http.post("/api/v1/code-reviews/:sessionId/retry", async ({ params }) => {
        requestedSessionId = String(params.sessionId);
        await retryGate;
        return HttpResponse.json({
          data: {
            previous_session_id: failedReview.session_id,
            session_id: "session-2",
            metadata_id: "review-2",
            job_id: "job-2",
          },
        });
      }),
    );

    renderWithProviders(<CodeReviewsPage />);

    const reviewTable = await screen.findByRole("table");
    const failedRow = within(reviewTable).getByRole("row", { name: /#428 Fix invoice rounding/i });
    expect(within(failedRow).getByText("Reviewer agents did not produce usable output.")).toBeInTheDocument();

    await user.click(within(failedRow).getByRole("button", { name: "View review" }));
    const evidenceSheet = await screen.findByRole("dialog", { name: /Review for #428/i });
    expect(within(evidenceSheet).getByRole("alert")).toHaveTextContent("Reviewer agents did not produce usable output.");

    await user.click(within(evidenceSheet).getByRole("button", { name: "Retry review" }));
    expect(await within(evidenceSheet).findByRole("button", { name: "Retrying…" })).toBeDisabled();
    expect(requestedSessionId).toBe("session-1");

    releaseRetry();
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Code review retry started"));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: /Review for #428/i })).not.toBeInTheDocument());
  });

  it("refreshes the review list when retry dispatch fails", async () => {
    const user = userEvent.setup();
    const failedReview: CodeReviewListItem = {
      ...review,
      status: "failed",
      status_message: "The review could not recover automatically.",
      retryable_failure: true,
      retry_eligible: true,
      decision: "blocked",
      acceptable: false,
      github_review_id: undefined,
      github_review_url: undefined,
    };
    let listRequests = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/auth/me", () =>
        HttpResponse.json({
          data: {
            id: "member-1",
            org_id: "org-1",
            email: "member@example.com",
            name: "Member User",
            role: "member",
            created_at: "2026-01-01T00:00:00Z",
          },
        } satisfies SingleResponse<User>),
      ),
      http.get("/api/v1/code-reviews", () => {
        listRequests += 1;
        return HttpResponse.json({ data: [failedReview], meta: {} } satisfies ListResponse<CodeReviewListItem>);
      }),
      http.post("/api/v1/code-reviews/:sessionId/retry", () =>
        HttpResponse.json(
          { error: { code: "CODE_REVIEW_RETRY_FAILED", message: "The replacement could not be queued." } },
          { status: 500 },
        ),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);

    const reviewTable = await screen.findByRole("table");
    const failedRow = within(reviewTable).getByRole("row", { name: /#428 Fix invoice rounding/i });
    await user.click(within(failedRow).getByRole("button", { name: "View review" }));
    const retryDialog = await screen.findByRole("dialog", { name: "Review for #428" });
    await user.click(within(retryDialog).getByRole("button", { name: "Retry review" }));

    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("Code review could not be retried", {
        description: "The replacement could not be queued.",
      }),
    );
    await waitFor(() => expect(listRequests).toBeGreaterThanOrEqual(2));
    expect(within(retryDialog).getByRole("button", { name: "Retry review" })).toBeEnabled();
  });

  it("does not offer retry for a historical failure the server marks ineligible", async () => {
    const historicalFailure: CodeReviewListItem = {
      ...review,
      status: "failed",
      status_message: "A newer review attempt already exists.",
      retryable_failure: true,
      retry_eligible: false,
      decision: "blocked",
      acceptable: false,
      github_review_id: undefined,
      github_review_url: undefined,
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/auth/me", () =>
        HttpResponse.json({
          data: {
            id: "member-1",
            org_id: "org-1",
            email: "member@example.com",
            name: "Member User",
            role: "member",
            created_at: "2026-01-01T00:00:00Z",
          },
        } satisfies SingleResponse<User>),
      ),
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [historicalFailure], meta: {} } satisfies ListResponse<CodeReviewListItem>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("A newer review attempt already exists.")).toHaveLength(2);
    expect(screen.queryByRole("button", { name: "Retry review" })).not.toBeInTheDocument();
  });

  it("does not offer manual review retry to builders", async () => {
    const failedReview: CodeReviewListItem = {
      ...review,
      status: "failed",
      status_message: "The code review stopped before it could finish.",
      retryable_failure: true,
      retry_eligible: true,
      decision: "blocked",
      acceptable: false,
      github_review_id: undefined,
      github_review_url: undefined,
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/auth/me", () =>
        HttpResponse.json({
          data: {
            id: "builder-1",
            org_id: "org-1",
            email: "builder@example.com",
            name: "Build User",
            role: "builder",
            created_at: "2026-01-01T00:00:00Z",
          },
        } satisfies SingleResponse<User>),
      ),
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [failedReview], meta: {} } satisfies ListResponse<CodeReviewListItem>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);

    expect(await screen.findAllByText("The code review stopped before it could finish.")).toHaveLength(2);
    expect(screen.queryByRole("button", { name: "Retry review" })).not.toBeInTheDocument();
  });

  it("shows who changed the review policy and the exact changes", async () => {
    const user = userEvent.setup();
    const members: User[] = [
      {
        id: "user-1",
        org_id: "org-1",
        email: "alice@example.com",
        name: "Alice Smith",
        role: "admin",
        created_at: "2026-01-01T00:00:00Z",
      },
      {
        id: "user-2",
        org_id: "org-1",
        email: "bob@example.com",
        name: "Bob Chen",
        role: "admin",
        created_at: "2026-01-02T00:00:00Z",
      },
    ];
    const versions: CodeReviewPolicyVersionSummary[] = [
      {
        id: "policy-2",
        version: 2,
        active: true,
        previous_policy_id: "policy-1",
        previous_policy_version: 1,
        summary: "Review instructions edited",
        changed_fields: [{ path: "review_instructions", label: "Review instructions", kind: "text" }],
        created_at: "2026-06-26T12:05:00Z",
        audit: {
          id: 2,
          actor_type: "user",
          actor_id: "user-1",
          actor_name: "Alice Smith",
          user_id: "user-1",
          source: "manual",
          reason: "Clarify test expectations",
          ip_address: "10.0.0.1/32",
          created_at: "2026-06-26T12:05:00Z",
        },
      },
      {
        id: "policy-1",
        version: 1,
        active: false,
        summary: "Initial organization policy created",
        changed_fields: [],
        created_at: "2026-06-25T09:00:00Z",
        audit: {
          id: 1,
          actor_type: "user",
          actor_id: "user-2",
          actor_name: "Bob Chen",
          user_id: "user-2",
          source: "example",
          created_at: "2026-06-25T09:00:00Z",
        },
      },
    ];
    const comparison: CodeReviewPolicyComparison = {
      newer: versions[0],
      older: versions[1],
      changes: [{
        path: "review_instructions",
        label: "Review instructions",
        kind: "text",
        before: "Review changed code.",
        after: "Review changed code.\nRequire focused tests.",
      }],
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/team/members", () =>
        HttpResponse.json({ data: members, meta: {} } satisfies ListResponse<User>),
      ),
      http.get("/api/v1/code-review-policies/versions", () =>
        HttpResponse.json({ data: versions, meta: {} } satisfies ListResponse<CodeReviewPolicyVersionSummary>),
      ),
      http.get("/api/v1/code-review-policies/compare", () =>
        HttpResponse.json({ data: comparison } satisfies SingleResponse<CodeReviewPolicyComparison>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));

    const historyTrigger = await screen.findByRole("button", { name: /Last activity:.*Alice Smith/i });
    expect(historyTrigger).toBeInTheDocument();
    await user.click(historyTrigger);

    const history = await screen.findByRole("dialog", { name: "Review policy history" });
    expect(within(history).getByText(/Latest change: Review instructions edited/)).toBeInTheDocument();
    expect(within(history).getByText(/Alice Smith.*Clarify test expectations/)).toBeInTheDocument();
    expect(within(history).getByText(/Bob Chen.*Applied an example/)).toBeInTheDocument();
    expect(await within(history).findByText("Require focused tests.")).toBeInTheDocument();
    await user.click(within(history).getByRole("button", { name: "Details" }));
    expect(within(history).getByText("10.0.0.1/32")).toBeInTheDocument();
  });

  it("exposes accessible policy guidance and the compact GitHub management disclosure", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));

    const topLevelGuidance = [
      "Code reviews enabled",
      "Review outcome",
      "Automated approval policy",
      "Additional review instructions (optional)",
      "acme/api GitHub reviewer",
      "Safeguards",
    ];
    for (const label of topLevelGuidance) {
      expect(screen.getByRole("button", { name: `About ${label}` })).toBeInTheDocument();
    }

    const enablement = screen.getByRole("switch", {
      name: "Code reviews enabled",
    });
    const githubHeading = screen.getByText("acme/api");
    const instructionsHeading = screen.getByText("Additional review instructions (optional)");
    const approvalHeading = screen.getByText("Automated approval policy");
    const approvalRegion = screen.getByRole("region", { name: "Automated approval policy" });
    const instructionsRegion = screen.getByRole("region", { name: "Additional review instructions (optional)" });
    const summaryHeading = screen.getByText("Effective policy:");
    const safeguardsHeading = screen.getByRole("heading", { level: 3, name: "Safeguards" });
    const safeguardsCard = safeguardsHeading.closest("section");
    const policyPanel = screen.getByRole("tabpanel");
    // Width and centering belong to the page shell — `ListPage` wraps this page in
    // `PageContainer size="wide"` — so this panel keeps only the canonical tab
    // rhythm and its left edge stays flush with the left-aligned tab bar. It carries
    // no width constraint or centering of its own, so any `mx-auto` or `max-w-*` on
    // this panel — responsive variants and `max-w-none` included — fails here.
    expect(policyPanel).toHaveClass("space-y-6");
    expect(policyPanel.className).not.toMatch(/\bmx-auto\b|\bmax-w-/);
    expect(screen.getByText("Reviewer setup and the rules that gate automatic approval.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Safeguards" })).not.toBeInTheDocument();
    // Behavior, then both prompts together, then safeguards, then GitHub setup.
    expect(enablement.compareDocumentPosition(summaryHeading) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(summaryHeading.compareDocumentPosition(approvalHeading) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(approvalHeading.compareDocumentPosition(instructionsHeading) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(instructionsHeading.compareDocumentPosition(safeguardsHeading) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(safeguardsHeading.compareDocumentPosition(githubHeading) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    // Prominence comes from order and size only — no badge, tint, ring, or shadow.
    expect(within(approvalRegion).queryByText("Primary policy")).not.toBeInTheDocument();
    expect(approvalRegion.className).toBe(instructionsRegion.className);
    expect(within(approvalRegion).getByRole("textbox")).toHaveClass("min-h-72", "w-full");
    expect(within(approvalRegion).getByRole("textbox")).not.toHaveClass("max-w-3xl");
    await user.click(within(instructionsRegion).getByRole("button", { name: "Add instructions" }));
    expect(within(instructionsRegion).getByRole("textbox")).toHaveClass("min-h-32");
    // Every section title is a real heading, nested under the tab's own h2,
    // and all of them share one size.
    expect(screen.getByRole("heading", { level: 2, name: "Organization review policy" })).toBeInTheDocument();
    for (const name of ["Review behavior", "Automated approval policy", "Additional review instructions (optional)", "Safeguards", "GitHub reviewer connections"]) {
      expect(screen.getByRole("heading", { level: 3, name })).toBeInTheDocument();
    }
    for (const heading of [approvalHeading, instructionsHeading, safeguardsHeading]) {
      expect(heading).toHaveClass("font-display", "text-lg", "font-semibold");
    }
    // Safeguards is a plain bordered card like its siblings — no extra tint, ring,
    // or shadow. Asserted by class rather than string-equality with approvalRegion:
    // that card hardcodes its chrome while this one comes from `SectionGroup`, and
    // the shared component is allowed to evolve (the fix then is to move the prompt
    // composers onto it too, not to re-pin this test).
    expect(safeguardsCard).toHaveClass("rounded-xl", "border", "border-border", "bg-card", "p-4", "sm:p-5");

    const outcomeInfo = screen.getByRole("button", {
      name: "About Review outcome",
    });
    const selectedOutcome = screen.getByText("Comment only").closest("label");
    expect(selectedOutcome).toHaveClass("has-[[data-state=checked]]:border-primary", "has-[[data-state=checked]]:bg-primary/5");
    await user.hover(outcomeInfo);
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/Hard safeguards|deterministic safeguard/i);
    await user.unhover(outcomeInfo);
    const enablementInfo = screen.getByRole("button", { name: "About Code reviews enabled" });
    act(() => enablementInfo.focus());
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/built-in default is on/i);
    act(() => enablementInfo.blur());
    const advancedInfo = screen.getByRole("button", { name: "About Safeguards" });
    await user.hover(advancedInfo);
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/Reviewer models, limits.*always enforced.*require human review/i);
    await user.unhover(advancedInfo);
    const instructionsInfo = screen.getByRole("button", { name: "About Additional review instructions (optional)" });
    await user.click(instructionsInfo);
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/native \/review command/i);
    await user.keyboard("{Escape}");
    await user.click(screen.getByRole("radio", { name: /Approve acceptable PRs/i }));
    const approvalInfo = screen.getByRole("button", { name: "About Automated approval policy" });
    act(() => approvalInfo.focus());
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/cannot bypass hard safeguards/i);
    act(() => approvalInfo.blur());

    const manage = await screen.findByRole("button", { name: "Manage" });
    expect(manage).toHaveAttribute("aria-expanded", "false");
    await user.click(manage);
    expect(manage).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText("143-code-reviewer")).toBeInTheDocument();
    expect(screen.getByText("Repository access")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Disable reviewer" })).toBeInTheDocument();

    expect(screen.queryByRole("combobox", { name: /Advanced policy preset/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Apply preset/i })).not.toBeInTheDocument();
    for (const section of ["Approval criteria", "Paths, authors & checks", "Reviewers & agents"]) {
      await user.click(screen.getByRole("button", { name: new RegExp(section, "i") }));
    }
    for (const label of [
      "Files changed",
      "Additions",
      "Deletions",
      "Inline comments",
      "Timeout",
      "Reviewer quorum",
      "Sensitive paths",
      "Allowed path patterns",
      "Blocked path patterns",
      "Required checks",
      "Eligible GitHub authors",
      "Number of reviewers",
      "Ranked reviewer models",
      "Reviewer 1 model",
      "Reviewer 2 model",
      "Reviewer 1 reasoning level",
      "Orchestrator model",
    ]) {
      expect(screen.getByRole("button", { name: `About ${label}` })).toBeInTheDocument();
    }

    await user.click(screen.getByRole("button", { name: /Quality gates/i }));
    for (const label of [
      "Require passing checks",
      "Enforce sensitive paths",
      "Require up-to-date branch",
      "Block reviewer disagreement",
      "Allow fork PRs",
      "Allow size limit overrides",
      "Stop after stable policy blockers",
    ]) {
      expect(screen.getByRole("button", { name: `About ${label}` })).toBeInTheDocument();
    }

    await user.click(screen.getByRole("button", { name: /Structured PR-description checks/i }));
    expect(screen.getByRole("button", { name: "About Add structured PR-description check" })).toBeInTheDocument();
  }, 30_000);

  it("filters automatic approvals and successful non-approvals as distinct outcomes", async () => {
    const user = userEvent.setup();
    const requestedOutcomes: string[] = [];
    const successfulNotApproved: CodeReviewListItem = {
      ...review,
      id: "review-2",
      session_id: "session-2",
      pull_request_id: "pr-2",
      status: "completed",
      decision: "needs_human_review",
      acceptable: false,
      github_review_id: 143429,
      github_pr_number: 429,
      github_pr_url: "https://github.com/acme/api/pull/429",
      pull_request_title: "Keep manual approval",
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        const outcome = new URL(request.url).searchParams.get("outcome") ?? "";
        requestedOutcomes.push(outcome);
        return HttpResponse.json({
          data: outcome === "completed_not_approved" ? [successfulNotApproved] : [review],
          meta: {},
        } satisfies ListResponse<CodeReviewListItem>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />, { nuqsHasMemory: true });

    expect(await screen.findAllByText("Approved")).toHaveLength(2);
    expect(
      screen.getAllByText("Completed").filter((element) => element.closest('[data-slot="status-label"]')),
    ).toHaveLength(2);

    await user.click(screen.getByRole("combobox", { name: "Outcome" }));
    await user.click(
      await screen.findByRole("option", {
        name: "Ran successfully — not approved",
      }),
    );

    expect(await screen.findAllByText("#429 Keep manual approval")).toHaveLength(2);
    expect(screen.getAllByText("Review needed")).toHaveLength(2);
    expect(
      screen.getAllByText("Completed").filter((element) => element.closest('[data-slot="status-label"]')),
    ).toHaveLength(2);
    await waitFor(() => {
      expect(requestedOutcomes).toContain("completed_not_approved");
    });

    await user.click(screen.getByRole("combobox", { name: "Outcome" }));
    await user.click(await screen.findByRole("option", { name: "Automatically approved" }));

    expect(await screen.findAllByText("#428 Fix invoice rounding")).toHaveLength(2);
    await waitFor(() => {
      expect(requestedOutcomes).toContain("automatically_approved");
    });
  });

  it("restores every review filter from the URL and sends the complete filtered request", async () => {
    const requests: URLSearchParams[] = [];
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", ({ request }) => {
        requests.push(new URL(request.url).searchParams);
        return HttpResponse.json({ data: [review], meta: { total_count: 1 } });
      }),
    );

    renderWithProviders(<CodeReviewsPage />, {
      searchParams: {
        repository: repo.id,
        outcome: "blocked",
        risk: "needs_review",
        status: "completed",
        author: "anya",
        search: "invoice",
      },
    });

    expect(await screen.findByRole("textbox", { name: "PR author" })).toHaveValue("anya");
    expect(await screen.findByRole("textbox", { name: "Search code reviews" })).toHaveValue("invoice");
    await waitFor(() => {
      expect(requests.some((params) =>
        params.get("repository_id") === repo.id
        && params.get("decision") === "blocked"
        && params.get("risk") === "needs_review"
        && params.get("activity_status") === "completed"
        && params.get("status") === null
        && params.get("author") === "anya"
        && params.get("search") === "invoice"
        && params.get("limit") === "50",
      )).toBe(true);
    });
  });

  it.each([
    {
      legacyStatus: "queued",
      displayedStatus: "In progress",
      activityStatus: "in_progress",
      sessionStatus: null,
    },
    {
      legacyStatus: "running",
      displayedStatus: "In progress",
      activityStatus: "in_progress",
      sessionStatus: null,
    },
    {
      legacyStatus: "stale",
      displayedStatus: "Superseded history",
      activityStatus: "superseded",
      sessionStatus: null,
    },
    {
      legacyStatus: "cancelled",
      displayedStatus: "Cancelled",
      activityStatus: "current",
      sessionStatus: "cancelled",
    },
  ])(
    "preserves the legacy $legacyStatus status URL",
    async ({ legacyStatus, displayedStatus, activityStatus, sessionStatus }) => {
      const requests: URLSearchParams[] = [];
      mockCodeReviewBaseHandlers();
      server.use(
        http.get("/api/v1/code-reviews", ({ request }) => {
          requests.push(new URL(request.url).searchParams);
          return HttpResponse.json({ data: [review], meta: { total_count: 1 } });
        }),
      );

      renderWithProviders(<CodeReviewsPage />, {
        searchParams: { status: legacyStatus },
      });

      expect(await screen.findByRole("combobox", { name: "Status" })).toHaveTextContent(displayedStatus);
      await waitFor(() => {
        expect(requests.some((params) =>
          params.get("activity_status") === activityStatus
          && params.get("status") === sessionStatus,
        )).toBe(true);
      });
    },
  );

  it("distinguishes a filtered empty result and clears the active filters", async () => {
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/code-reviews", () =>
        HttpResponse.json({ data: [], meta: { total_count: 0 } })),
    );
    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { outcome: "blocked", search: "missing" },
      nuqsHasMemory: true,
    });

    expect(await screen.findByText("No reviews match these filters")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Clear filters" }));

    await waitFor(() => {
      expect(screen.getByRole("textbox", { name: "Search code reviews" })).toHaveValue("");
      expect(screen.getByRole("combobox", { name: "Outcome" })).toHaveTextContent("All outcomes");
    });
  });

  it("edits description requirements in a focused side sheet", async () => {
    const user = userEvent.setup();
    const state = mockCodeReviewBaseHandlers();

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(
      await screen.findByRole("button", {
        name: /Structured PR-description checks/i,
      }),
    );
    await user.click(await screen.findByRole("button", { name: "Edit Testing evidence" }));

    const sheet = await screen.findByRole("dialog", {
      name: "Edit structured PR-description check",
    });
    expect(sheet).toBeInTheDocument();
    expect(screen.getByDisplayValue("Testing evidence")).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Requirement evidence type" })).toHaveTextContent("General evidence");
    expect(screen.getByRole("combobox", { name: "Requirement applicability" })).toHaveTextContent("Nontrivial");
    expect(screen.getByText("Files changed at least")).toBeInTheDocument();
    expect(screen.getByText("Lines changed at least")).toBeInTheDocument();
    expect(screen.queryByText("Categories")).not.toBeInTheDocument();
    for (const label of [
      "Title",
      "Required description check",
      "Evidence type",
      "Applies to",
      "Files changed at least",
      "Lines changed at least",
      "Description check instruction",
      "Delete structured PR-description check",
    ]) {
      expect(within(sheet).getByRole("button", { name: `About ${label}` })).toBeInTheDocument();
    }
    const evidenceTypeInfo = within(sheet).getByRole("button", { name: "About Evidence type" });
    await user.hover(evidenceTypeInfo);
    expect(await screen.findByRole("tooltip")).toHaveTextContent(
      /human discussion, a preview link, or a repository-native visual artifact/i,
    );

    await user.click(screen.getByRole("combobox", { name: "Requirement evidence type" }));
    await user.click(await screen.findByRole("option", { name: "Visual evidence" }));
    await waitFor(() => {
      expect(state.getCurrentConfig().description_policy.requirements[1]?.evidence_kind).toBe("visual");
    });

    await user.click(screen.getByRole("combobox", { name: "Requirement applicability" }));
    await user.click(await screen.findByRole("option", { name: "Paths" }));

    expect(await screen.findByText("Path patterns")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "About Path patterns" })).toBeInTheDocument();
    expect(screen.queryByText("Files changed at least")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Close" }));
    expect(await screen.findByText("Paths: no paths set")).toBeInTheDocument();
  });

  it("saves outcome choices to the existing policy fields", async () => {
    const user = userEvent.setup();
    const state = mockCodeReviewBaseHandlers();

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));

    await user.click(await screen.findByRole("radio", { name: /^Comment only/i }));
    await waitFor(() => {
      expect(state.getCurrentConfig().enabled).toBe(true);
    });
    expect(state.getCurrentConfig().approval_mode).toBe("comment_only");

    await user.click(screen.getByRole("radio", { name: /^Approve acceptable PRs/i }));
    await waitFor(() => expect(state.getCurrentConfig().approval_mode).toBe("approve_acceptable"));

    await user.click(screen.getByRole("switch", { name: "Code reviews enabled" }));
    await waitFor(() => {
      expect(state.getCurrentConfig().enabled).toBe(false);
    });
    expect(state.getCurrentConfig().approval_mode).toBe("approve_acceptable");

    await user.click(screen.getByRole("switch", { name: "Code reviews enabled" }));
    await waitFor(() => {
      expect(state.getCurrentConfig().enabled).toBe(true);
    });
    expect(state.getCurrentConfig().approval_mode).toBe("approve_acceptable");
    expect(screen.getByRole("radio", { name: /^Approve acceptable PRs/i })).toBeChecked();
  });

  it("saves reviewer count independently of ranked models and bounds quorum", async () => {
    const user = userEvent.setup();
    const rankedConfig: CodeReviewPolicyConfig = {
      ...policy.config,
      approval_mode: "approve_acceptable",
      agent_roster: {
        ...policy.config.agent_roster,
        reviewer_count: 2,
        reviewers: ["codex", "claude_code", "codex", "claude_code"],
        reviewer_models: ["gpt-5.4", "claude-sonnet-4-6", "gpt-5.4", "claude-opus-4-6"],
        reviewer_reasoning_efforts: ["high", "max", "low", "high"],
      },
    };
    const state = mockCodeReviewBaseHandlers(githubTriggerReady, undefined, rankedConfig);

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: /Reviewers & agents/i }));

    expect(screen.getByText(/Approval requires 2 of 2 reviewers/)).toBeInTheDocument();
    expect(screen.getByText("3. Fallback model")).toBeInTheDocument();
    await user.click(screen.getByRole("combobox", { name: "Number of reviewers" }));
    expect(screen.getAllByRole("option").map((option) => option.textContent)).toEqual(["1", "2", "3"]);
    await user.click(screen.getByRole("option", { name: "1" }));

    await waitFor(() => {
      expect(state.getCurrentConfig().agent_roster).toEqual({
        ...rankedConfig.agent_roster,
        reviewer_count: 1,
        require_reviewer_quorum: 1,
      });
    });
    expect(screen.getByText(/Approval requires 1 of 1 reviewer/)).toBeInTheDocument();
    expect(screen.getByText("2. Fallback model")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: /Approval criteria/i }));
    const quorum = screen.getByRole("spinbutton", { name: "Reviewer quorum" });
    expect(quorum).toHaveAttribute("max", "1");
    await user.clear(quorum);
    await user.type(quorum, "3");
    await user.tab();
    await waitFor(() => expect(quorum).toHaveValue(1));
    expect(state.getCurrentConfig().agent_roster.require_reviewer_quorum).toBe(1);
  });

  it("reorders ranked models with their provider and reasoning level", async () => {
    const user = userEvent.setup();
    const rankedConfig: CodeReviewPolicyConfig = {
      ...policy.config,
      agent_roster: {
        ...policy.config.agent_roster,
        reviewer_count: 1,
        require_reviewer_quorum: 1,
        reviewer_reasoning_efforts: ["xhigh", "max"],
      },
    };
    const state = mockCodeReviewBaseHandlers(githubTriggerReady, undefined, rankedConfig);

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: /Reviewers & agents/i }));
    expect(screen.getByRole("button", { name: "Move reviewer 1 up" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Move reviewer 2 down" })).toBeDisabled();

    await user.click(screen.getByRole("button", { name: "Move reviewer 2 up" }));
    await waitFor(() => {
      expect(state.getCurrentConfig().agent_roster).toEqual({
        ...rankedConfig.agent_roster,
        reviewers: ["claude_code", "codex"],
        reviewer_models: ["claude-sonnet-4-6", "gpt-5.4"],
        reviewer_reasoning_efforts: ["max", "xhigh"],
      });
    });
    expect(screen.getByRole("combobox", { name: "Reviewer 1 reasoning level" })).toHaveTextContent("Max");
    await user.click(screen.getByRole("button", { name: "Move reviewer 1 down" }));
    await waitFor(() => expect(state.getCurrentConfig().agent_roster).toEqual(rankedConfig.agent_roster));
  });

  it.each([
    { name: "adds fallback models beyond three without increasing a legacy reviewer count", initialFallbacks: 0, additions: 2, atLimit: false },
    { name: "caps fallback models at ten and allows adding again after removal", initialFallbacks: 7, additions: 1, atLimit: true },
  ])("$name", async ({ initialFallbacks, additions, atLimit }) => {
    const user = userEvent.setup();
    // Seed the larger roster directly so the limit test exercises the boundary
    // without eight repeated autosave/refetch cycles under CI contention.
    const initialRoster: CodeReviewPolicyConfig["agent_roster"] = {
      ...policy.config.agent_roster,
      ...(initialFallbacks > 0 ? { reviewer_count: 2 } : {}),
      reviewers: [...policy.config.agent_roster.reviewers, ...Array.from({ length: initialFallbacks }, () => "claude_code")],
      reviewer_models: [...(policy.config.agent_roster.reviewer_models ?? []), ...Array.from({ length: initialFallbacks }, () => "claude-sonnet-4-6")],
      reviewer_reasoning_efforts: [...(policy.config.agent_roster.reviewer_reasoning_efforts ?? []), ...Array.from({ length: initialFallbacks }, () => "high" as const)],
    };
    const state = mockCodeReviewBaseHandlers(githubTriggerReady, undefined, {
      ...policy.config,
      agent_roster: initialRoster,
    });

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: /Reviewers & agents/i }));
    expect(screen.getByRole("combobox", { name: "Number of reviewers" })).toHaveTextContent("2");

    for (let added = 1; added <= additions; added++) {
      await user.click(screen.getByRole("button", { name: "Add model" }));
      await waitFor(() => {
        expect(state.getCurrentConfig().agent_roster.reviewers).toEqual([
          ...initialRoster.reviewers,
          ...Array.from({ length: added }, () => "claude_code"),
        ]);
        expect(state.getCurrentConfig().agent_roster.reviewer_count).toBe(2);
        expect(state.getCurrentConfig().agent_roster.require_reviewer_quorum).toBe(2);
      });
    }
    const finalCount = initialRoster.reviewers.length + additions;
    if (atLimit) {
      expect(screen.getByRole("button", { name: "Add model" })).toBeDisabled();
    } else {
      expect(screen.getByRole("button", { name: "Add model" })).toBeEnabled();
    }
    expect(screen.getByText(`${finalCount}. Fallback model`)).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Remove reviewer 1" }));
    await waitFor(() => expect(state.getCurrentConfig().agent_roster.reviewers).toEqual([
      ...Array.from({ length: finalCount - 1 }, () => "claude_code"),
    ]));
    expect(state.getCurrentConfig().agent_roster.reviewer_count).toBe(2);
    expect(state.getCurrentConfig().agent_roster.require_reviewer_quorum).toBe(2);
    expect(screen.getByRole("button", { name: "Add model" })).toBeEnabled();
  });

  it("saves independent reasoning levels for each reviewer", async () => {
    const user = userEvent.setup();
    const state = mockCodeReviewBaseHandlers();

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: /Reviewers & agents/i }));
    await user.click(await screen.findByRole("combobox", { name: "Reviewer 1 reasoning level" }));
    await user.click(await screen.findByRole("option", { name: "Extra high" }));

    await waitFor(() => {
      expect(state.getCurrentConfig().agent_roster.reviewer_reasoning_efforts).toEqual(["xhigh", "high"]);
      expect(state.getCurrentConfig().agent_roster.reasoning_effort).toBe("high");
    });

    await user.click(screen.getByRole("combobox", { name: "Reviewer 2 reasoning level" }));
    await user.click(await screen.findByRole("option", { name: "Max" }));

    await waitFor(() => {
      expect(state.getCurrentConfig().agent_roster.reviewer_reasoning_efforts).toEqual(["xhigh", "max"]);
    });

    await user.click(screen.getByRole("button", { name: "Remove reviewer 1" }));
    await waitFor(() => {
      expect(state.getCurrentConfig().agent_roster.reviewers).toEqual(["claude_code"]);
      expect(state.getCurrentConfig().agent_roster.reviewer_models).toEqual(["claude-sonnet-4-6"]);
      expect(state.getCurrentConfig().agent_roster.reviewer_reasoning_efforts).toEqual(["max"]);
      expect(state.getCurrentConfig().agent_roster.reviewer_count).toBe(1);
      expect(state.getCurrentConfig().agent_roster.require_reviewer_quorum).toBe(1);
    });
    expect(screen.getByRole("button", { name: "Remove reviewer 1" })).toBeDisabled();
  });

  it("supports max reasoning for Claude-only rosters and normalizes it when Codex is selected", async () => {
    const user = userEvent.setup();
    const claudeOnlyConfig: CodeReviewPolicyConfig = {
      ...policy.config,
      agent_roster: {
        ...policy.config.agent_roster,
        reviewers: ["claude_code"],
        reviewer_models: ["claude-sonnet-4-6"],
        reviewer_reasoning_efforts: ["max"],
        orchestrator: "claude_code",
        orchestrator_model: "claude-sonnet-4-6",
        reasoning_effort: "max",
        require_reviewer_quorum: 1,
      },
    };
    const state = mockCodeReviewBaseHandlers(githubTriggerReady, undefined, claudeOnlyConfig);
    const codexCredential: CodingCredentialSummary = {
      id: "cred-codex",
      org_id: "org-1",
      scope: "org",
      priority: 1,
      agent: "codex",
      auth_type: "api_key",
      provider: "openai",
      label: "OpenAI",
      status: "healthy",
      is_default: true,
      created_at: "2026-06-26T12:00:00Z",
      updated_at: "2026-06-26T12:00:00Z",
    };
    server.use(
      http.get("/api/v1/coding-credentials", ({ request }) => {
        const scope = new URL(request.url).searchParams.get("scope");
        return HttpResponse.json({ data: scope === "personal" ? [] : [codexCredential], meta: { scope } });
      }),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: /Reviewers & agents/i }));

    const reasoningSelect = await screen.findByRole("combobox", { name: "Reviewer 1 reasoning level" });
    expect(reasoningSelect).toHaveTextContent("Max");
    await user.click(reasoningSelect);
    expect(await screen.findByRole("option", { name: "Max" })).toBeInTheDocument();
    await user.keyboard("{Escape}");

    await user.click(screen.getByRole("combobox", { name: "Reviewer 1 model" }));
    await user.click(await screen.findByRole("option", { name: "gpt-5.4" }));

    await waitFor(() => {
      expect(state.getCurrentConfig().agent_roster.reviewers).toEqual(["codex"]);
      expect(state.getCurrentConfig().agent_roster.reviewer_reasoning_efforts).toEqual(["high"]);
      expect(state.getCurrentConfig().agent_roster.reasoning_effort).toBe("max");
    });
  });

  it("debounces both prompt composers and autosaves the latest full config without clobbering", async () => {
    const user = userEvent.setup();
    const updates: CodeReviewPolicyConfig[] = [];
    mockCodeReviewBaseHandlers(githubTriggerReady, (config) => updates.push(config));
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("radio", { name: /Approve acceptable PRs/i }));
    await waitFor(() => expect(updates.at(-1)?.approval_mode).toBe("approve_acceptable"));
    await user.click(screen.getByRole("button", { name: "Add instructions" }));

    const reviewInstructions = within(screen.getByRole("region", { name: "Additional review instructions (optional)" })).getByRole("textbox");
    const approvalPolicy = within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
    await user.clear(reviewInstructions);
    await user.type(reviewInstructions, "Review tenant boundaries and authorization.");
    await user.clear(approvalPolicy);
    await user.type(approvalPolicy, "Approve only routine changes with proportionate tests.");
    fireEvent.blur(approvalPolicy);

    await waitFor(() => {
      const latest = updates.at(-1);
      expect(latest?.review_instructions).toBe("Review tenant boundaries and authorization.");
      expect(latest?.automated_approval_policy).toBe("Approve only routine changes with proportionate tests.");
      expect(latest?.risk_policy).toEqual(policy.config.risk_policy);
      expect(latest?.agent_roster).toEqual(policy.config.agent_roster);
    });
    await user.click(screen.getByRole("radio", { name: /Comment only/i }));
    expect(screen.getByRole("region", { name: "Automated approval policy" })).toBeVisible();
    expect(screen.getByText(/only used when “Approve acceptable PRs” is selected/i)).toBeInTheDocument();
    await user.click(screen.getByRole("radio", { name: /Approve acceptable PRs/i }));
    expect(within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox")).toHaveValue("Approve only routine changes with proportionate tests.");
  });

  it("waits through a short typing pause before versioning textarea edits and flushes on blur", async () => {
    const user = userEvent.setup();
    const updates: CodeReviewPolicyConfig[] = [];
    mockCodeReviewBaseHandlers(githubTriggerReady, (config) => updates.push(config));
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: "Add instructions" }));

    const reviewInstructions = within(
      screen.getByRole("region", { name: "Additional review instructions (optional)" }),
    ).getByRole("textbox");
    fireEvent.change(reviewInstructions, { target: { value: "Review tenant boundaries." } });

    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 450)); });
    expect(updates).toHaveLength(0);

    fireEvent.blur(reviewInstructions);
    await waitFor(() => expect(updates.at(-1)?.review_instructions).toBe("Review tenant boundaries."));
  });

  it("keeps a word-separating space in the approval policy while an autosave is canonicalized", async () => {
    const user = userEvent.setup();
    const state = mockCodeReviewBaseHandlers();
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("radio", { name: /Approve acceptable PRs/i }));
    await waitFor(() => expect(state.getCurrentConfig().approval_mode).toBe("approve_acceptable"));

    const approvalPolicy = within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("textbox");
    await user.clear(approvalPolicy);
    await user.type(approvalPolicy, "Approve routine ");
    fireEvent.blur(approvalPolicy);
    await waitFor(() => expect(state.getCurrentConfig().automated_approval_policy).toBe("Approve routine"));
    expect(approvalPolicy).toHaveValue("Approve routine ");

    await user.type(approvalPolicy, "changes");
    expect(approvalPolicy).toHaveValue("Approve routine changes");
    fireEvent.blur(approvalPolicy);
    await waitFor(() => expect(state.getCurrentConfig().automated_approval_policy).toBe("Approve routine changes"));
  });

  it("keeps invalid rune-count text visible without sending it", async () => {
    const user = userEvent.setup();
    const updates: CodeReviewPolicyConfig[] = [];
    mockCodeReviewBaseHandlers(githubTriggerReady, (config) => updates.push(config));
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: "Add instructions" }));
    const input = within(screen.getByRole("region", { name: "Additional review instructions (optional)" })).getByRole("textbox");
    const overLimit = "界".repeat(8001);
    fireEvent.change(input, { target: { value: overLimit } });
    fireEvent.blur(input);

    expect(input).toHaveValue(overLimit);
    expect(input).toHaveAttribute("aria-invalid", "true");
    expect(screen.getByText("8001 / 8000")).toBeInTheDocument();
    expect(screen.getByText("Prompt is too long.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Hide editor" })).not.toBeInTheDocument();
    expect(input).toBeVisible();
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 450)); });
    expect(updates).toHaveLength(0);
  });

  it("saves at-limit text padded with trailing whitespace by trimming before the length check", async () => {
    const user = userEvent.setup();
    const updates: CodeReviewPolicyConfig[] = [];
    mockCodeReviewBaseHandlers(githubTriggerReady, (config) => updates.push(config));
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: "Add instructions" }));
    const input = within(screen.getByRole("region", { name: "Additional review instructions (optional)" })).getByRole("textbox");
    const atLimit = "界".repeat(8000);
    // Raw length 8002 > 8000, but trimmed length is exactly 8000 — the gate must
    // measure the trimmed value that actually gets persisted.
    fireEvent.change(input, { target: { value: `${atLimit}\n\n` } });
    fireEvent.blur(input);

    expect(input).toHaveAttribute("aria-invalid", "false");
    expect(screen.getByText("8000 / 8000")).toBeInTheDocument();
    expect(screen.queryByText("Prompt is too long.")).not.toBeInTheDocument();
    await waitFor(() => expect(updates.at(-1)?.review_instructions).toBe(atLimit));
  });

  it("retains local prompt text after a failed save", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(http.patch("/api/v1/organizations/:orgID/code-review-policy", () => HttpResponse.json({ error: { code: "SAVE_FAILED", message: "failed" } }, { status: 500 })));
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: "Add instructions" }));
    const input = within(screen.getByRole("region", { name: "Additional review instructions (optional)" })).getByRole("textbox");
    await user.type(input, "Keep this unsaved local guidance");
    fireEvent.blur(input);

    // Both editors keep visual feedback nearby, while the page-level indicator
    // remains the only live status announced to assistive technology.
    expect(await screen.findAllByText("Couldn't save")).toHaveLength(3);
    expect(screen.getAllByRole("status")).toHaveLength(1);
    expect(input).toHaveValue("Keep this unsaved local guidance");
  });

  it("keeps a failed prompt reset available for retry", async () => {
    const user = userEvent.setup();
    const initialInstructions = "Review tenant boundaries and authorization.";
    let attempts = 0;
    mockCodeReviewBaseHandlers(
      githubTriggerReady,
      undefined,
      { ...policy.config, review_instructions: initialInstructions },
    );
    server.use(
      http.patch("/api/v1/organizations/:orgID/code-review-policy", () => {
        attempts += 1;
        return HttpResponse.json({ error: { code: "SAVE_FAILED", message: "failed" } }, { status: 500 });
      }),
    );
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));

    const instructions = screen.getByRole("region", { name: "Additional review instructions (optional)" });
    await user.click(within(instructions).getByRole("button", { name: "Clear instructions" }));

    await waitFor(() => expect(attempts).toBe(1));
    await screen.findAllByText("Couldn't save");
    const retry = await within(instructions).findByRole("button", { name: "Clear instructions" });
    expect(retry).toBeEnabled();

    await user.click(retry);
    await waitFor(() => expect(attempts).toBe(2));
  });

  it("resets organization prompts to built-in values", async () => {
    const user = userEvent.setup();
    const updates: CodeReviewPolicyConfig[] = [];
    const initialInstructions = "Review tenant boundaries and authorization.";
    mockCodeReviewBaseHandlers(
      githubTriggerReady,
      (config) => updates.push(config),
      { ...policy.config, review_instructions: initialInstructions },
    );
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("radio", { name: /Approve acceptable PRs/i }));
    const instructions = screen.getByRole("region", { name: "Additional review instructions (optional)" });
    const instructionsInput = within(instructions).getByRole("textbox");
    fireEvent.change(instructionsInput, { target: { value: "界".repeat(8001) } });
    expect(instructionsInput).toHaveAttribute("aria-invalid", "true");
    await user.click(within(instructions).getByRole("button", { name: "Clear instructions" }));
    await waitFor(() => expect(updates.at(-1)?.review_instructions).toBe(""));
    expect(toast.info).toHaveBeenLastCalledWith("Additional instructions cleared", expect.objectContaining({ action: expect.objectContaining({ label: "Undo" }) }));
    const clearToastOptions = toast.info.mock.calls.at(-1)?.[1] as { action: { onClick: () => void } };
    await act(async () => clearToastOptions.action.onClick());
    await waitFor(() => expect(updates.at(-1)?.review_instructions).toBe(initialInstructions));
    expect(updates.at(-1)?.review_instructions).not.toBe("界".repeat(8001));

    const originalApprovalPolicy = policy.config.automated_approval_policy;
    await user.click(within(screen.getByRole("region", { name: "Automated approval policy" })).getByRole("button", { name: "Restore recommended policy" }));
    await waitFor(() => expect(updates.at(-1)?.automated_approval_policy).toContain("Automatically approve routine changes"));
    expect(toast.info).toHaveBeenLastCalledWith("Recommended approval policy restored", expect.objectContaining({ action: expect.objectContaining({ label: "Undo" }) }));
    const restoreToastOptions = toast.info.mock.calls.at(-1)?.[1] as { action: { onClick: () => void } };
    await act(async () => restoreToastOptions.action.onClick());
    await waitFor(() => expect(updates.at(-1)?.automated_approval_policy).toBe(originalApprovalPolicy));
  });

  it("composes full-width prompt editors with attached example and reset actions", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("radio", { name: /Approve acceptable PRs/i }));
    await user.click(screen.getByRole("button", { name: "Add instructions" }));

    const composers = ["Automated approval policy", "Additional review instructions (optional)"];
    for (const title of composers) {
      const composer = screen.getByRole("region", { name: title });
      const actions = within(composer).getByRole("group", { name: `${title} actions` });
      const examples = within(actions).getByRole("combobox", { name: `${title} prompt example` });
      const reset = within(actions).getByRole("button");
      const editor = within(composer).getByRole("textbox");

      expect(examples).toHaveTextContent("Use an example…");
      expect(examples).toHaveClass("border-0", "bg-transparent");
      // Reset discards the author's text, so it stays the quietest control here.
      expect(reset).toHaveClass("text-xs", "text-muted-foreground", "sm:h-8");
      expect(editor).toHaveClass("w-full");
      expect(actions.parentElement).toHaveClass("w-full", "border-t", "bg-muted/20");
      // The second-best spot on the card belongs to the field, not to reset.
      expect(editor.compareDocumentPosition(actions) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      // The character count is noise until a prompt approaches the limit.
      expect(within(composer).queryByText(/\/ 8000$/)).not.toBeInTheDocument();
    }
  });

  it("preserves prompt composer order at a mobile viewport", async () => {
    const user = userEvent.setup();
    const originalWidth = Object.getOwnPropertyDescriptor(window, "innerWidth");
    Object.defineProperty(window, "innerWidth", { configurable: true, value: 375 });
    mockCodeReviewBaseHandlers();
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("radio", { name: /Approve acceptable PRs/i }));

    const approval = screen.getByRole("region", { name: "Automated approval policy" });
    const instructions = screen.getByRole("region", { name: "Additional review instructions (optional)" });
    expect(screen.queryByText("Hard safeguards")).not.toBeInTheDocument();
    expect(approval.compareDocumentPosition(instructions) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    if (originalWidth) Object.defineProperty(window, "innerWidth", originalWidth);
  });

  it("edits sensitive paths as a compact autosaved list", async () => {
    const user = userEvent.setup();
    const policyUpdates = vi.fn();
    mockCodeReviewBaseHandlers(githubTriggerReady, policyUpdates);

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(await screen.findByRole("button", { name: /Paths, authors & checks/i }));

    const sensitivePathsInput = await screen.findByRole("textbox", {
      name: "Sensitive paths",
    });
    await user.type(sensitivePathsInput, " src/payments/** {enter}");

    await waitFor(() => {
      expect(policyUpdates).toHaveBeenLastCalledWith(
        expect.objectContaining({
          risk_policy: expect.objectContaining({
            sensitive_paths: ["*auth*", "src/payments/**"],
          }),
        }),
        "manual",
      );
    });
    expect(await screen.findByText("src/payments/**")).toBeInTheDocument();

    await user.click(sensitivePathsInput);
    await user.paste("src/admin/**\nsrc/reports/**\nsrc/admin/**");

    await waitFor(() => {
      expect(policyUpdates).toHaveBeenLastCalledWith(
        expect.objectContaining({
          risk_policy: expect.objectContaining({
            sensitive_paths: ["*auth*", "src/payments/**", "src/admin/**", "src/reports/**"],
          }),
        }),
        "manual",
      );
    });
    expect(await screen.findByText("src/admin/**")).toBeInTheDocument();
    expect(screen.getByText("src/reports/**")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Remove *auth*" }));

    await waitFor(() => {
      expect(policyUpdates).toHaveBeenLastCalledWith(
        expect.objectContaining({
          risk_policy: expect.objectContaining({
            sensitive_paths: ["src/payments/**", "src/admin/**", "src/reports/**"],
          }),
        }),
        "manual",
      );
    });
    expect(screen.queryByText("*auth*")).not.toBeInTheDocument();
  });

  it("edits eligible authors and displays required checks as compact lists", async () => {
    const user = userEvent.setup();
    const policyUpdates = vi.fn();
    mockCodeReviewBaseHandlers(githubTriggerReady, policyUpdates);

    renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
    await user.click(await screen.findByRole("button", { name: /Paths, authors & checks/i }));

    const requiredChecksEditor = screen.getByText("Required checks").closest("section");
    expect(requiredChecksEditor).not.toBeNull();
    expect(within(requiredChecksEditor as HTMLElement).getByText("2 items")).toBeInTheDocument();
    expect(within(requiredChecksEditor as HTMLElement).getByText("lint")).toBeInTheDocument();
    expect(within(requiredChecksEditor as HTMLElement).getByText("test")).toBeInTheDocument();

    expect(screen.getByRole("button", { name: "Add required check" })).toBeInTheDocument();

    const eligibleAuthorsEditor = screen.getByText("Eligible GitHub authors").closest("section");
    expect(eligibleAuthorsEditor).not.toBeNull();
    const eligibleUserRow = within(eligibleAuthorsEditor as HTMLElement).getByText("anya").parentElement;
    const eligibleTeamRow = within(eligibleAuthorsEditor as HTMLElement).getByText("acme/platform").parentElement;
    expect(eligibleUserRow).not.toBeNull();
    expect(eligibleTeamRow).not.toBeNull();
    expect(within(eligibleUserRow as HTMLElement).getByText("User")).toBeInTheDocument();
    expect(within(eligibleTeamRow as HTMLElement).getByText("Team")).toBeInTheDocument();

    await user.click(screen.getByRole("combobox", { name: "GitHub author type" }));
    await user.click(await screen.findByRole("option", { name: "Team" }));
    const eligibleAuthorInput = screen.getByRole("textbox", { name: "Eligible GitHub author" });
    expect(eligibleAuthorInput).toHaveAttribute("placeholder", "Organization/team-slug");
    await user.type(eligibleAuthorInput, "acme/security-reviewers{enter}");

    await waitFor(() => {
      expect(policyUpdates).toHaveBeenLastCalledWith(
        expect.objectContaining({
          risk_policy: expect.objectContaining({
            eligible_authors: ["anya"],
            eligible_author_teams: ["acme/platform", "acme/security-reviewers"],
          }),
        }),
        "manual",
      );
    });
    expect(await screen.findByText("acme/security-reviewers")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Remove user anya" }));
    await waitFor(() => {
      expect(policyUpdates).toHaveBeenLastCalledWith(
        expect.objectContaining({
          risk_policy: expect.objectContaining({
            eligible_authors: [],
            eligible_author_teams: ["acme/platform", "acme/security-reviewers"],
          }),
        }),
        "manual",
      );
    });
    expect(screen.queryByText("anya")).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Remove team acme/platform" }));
    await waitFor(() => {
      expect(policyUpdates).toHaveBeenLastCalledWith(
        expect.objectContaining({
          risk_policy: expect.objectContaining({
            eligible_authors: [],
            eligible_author_teams: ["acme/security-reviewers"],
          }),
        }),
        "manual",
      );
    });
    await user.click(screen.getByRole("button", { name: "Remove team acme/security-reviewers" }));
    await waitFor(() => {
      expect(policyUpdates).toHaveBeenLastCalledWith(
        expect.objectContaining({
          risk_policy: expect.objectContaining({
            eligible_authors: [],
            eligible_author_teams: [],
          }),
        }),
        "manual",
      );
    });
    expect(screen.getByText("No author whitelist configured. Any author is eligible.")).toBeInTheDocument();
    expect(within(eligibleAuthorsEditor as HTMLElement).getByText("0 entries")).toBeInTheDocument();
  });

  it("allows a named bot alongside eligible teams without broadening author eligibility", async () => {
    const user = userEvent.setup();
    const policyUpdates = vi.fn();
    const state = mockCodeReviewBaseHandlers(githubTriggerReady, policyUpdates);

    renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
    await user.click(await screen.findByRole("button", { name: /Paths, authors & checks/i }));

    expect(screen.getByRole("combobox", { name: "GitHub author type" })).toHaveTextContent("User or bot");
    expect(screen.getByText(/Add bots by their exact GitHub login/)).toBeInTheDocument();
    const input = screen.getByRole("textbox", { name: "Eligible GitHub author" });
    expect(input).toHaveAttribute("placeholder", "GitHub user or bot login");
    await user.click(input);
    await user.paste("  build-helper[bot]  ");
    await user.click(screen.getByRole("button", { name: "Add author" }));

    await waitFor(() => expect(state.getCurrentConfig().risk_policy).toEqual({
      ...policy.config.risk_policy,
      eligible_authors: ["anya", "build-helper[bot]"],
    }));
    const botRow = (await screen.findByText("build-helper[bot]")).parentElement;
    expect(within(botRow as HTMLElement).getByText("Bot")).toBeInTheDocument();

    const savesAfterAdding = policyUpdates.mock.calls.length;
    await user.click(input);
    await user.paste("BUILD-HELPER[BOT]");
    await user.keyboard("{Enter}");
    expect(input).toHaveValue("");
    expect(policyUpdates).toHaveBeenCalledTimes(savesAfterAdding);
    expect(state.getCurrentConfig().risk_policy).toEqual({
      ...policy.config.risk_policy,
      eligible_authors: ["anya", "build-helper[bot]"],
    });

    await user.click(screen.getByRole("button", { name: "Remove user build-helper[bot]" }));
    await waitFor(() => expect(state.getCurrentConfig().risk_policy).toEqual(policy.config.risk_policy));
    expect(screen.queryByText("build-helper[bot]")).not.toBeInTheDocument();
  });

  it("saves the size limit override setting", async () => {
    const user = userEvent.setup();
    const state = mockCodeReviewBaseHandlers();
    renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
    await user.click(await screen.findByRole("button", { name: /Quality gates/i }));

    await user.click(await screen.findByRole("switch", { name: "Allow size limit overrides" }));
    await waitFor(() => expect(state.getCurrentConfig().risk_policy).toEqual({
      ...policy.config.risk_policy,
      allow_size_limit_override: true,
    }));
  });

  it("saves independent additions and deletions limits", async () => {
    const user = userEvent.setup();
    const state = mockCodeReviewBaseHandlers();
    renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
    await user.click(await screen.findByRole("button", { name: /Approval criteria/i }));

    const additions = screen.getByRole("spinbutton", { name: "Additions" });
    const deletions = screen.getByRole("spinbutton", { name: "Deletions" });
    expect(additions).toHaveValue(300);
    expect(deletions).toHaveValue(300);
    expect(screen.queryByRole("spinbutton", { name: "Lines changed" })).not.toBeInTheDocument();
    await user.clear(additions);
    await user.type(additions, "100");
    await user.tab();
    await waitFor(() => expect(state.getCurrentConfig().risk_policy).toEqual({
      ...policy.config.risk_policy, max_additions: 100,
    }));
    await user.clear(deletions);
    await user.type(deletions, "900");
    await user.tab();
    await waitFor(() => expect(state.getCurrentConfig().risk_policy).toEqual({
      ...policy.config.risk_policy, max_additions: 100, max_deletions: 900,
    }));
  });

  it.each(["additions", "deletions"])("reveals the %s limit from a review link", async (limit) => {
    mockCodeReviewBaseHandlers();
    window.location.hash = `#policy-max-${limit}`;
    renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
    expect(await screen.findByRole("spinbutton", { name: limit === "additions" ? "Additions" : "Deletions" })).toBeInTheDocument();
    expect(document.getElementById(`policy-max-${limit}`)).not.toBeNull();
  });

  it("saves code review timeout in seconds from the selected unit", async () => {
    const user = userEvent.setup();
    const state = mockCodeReviewBaseHandlers();

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(screen.getByRole("button", { name: /Approval criteria/i }));

    expect(await screen.findByLabelText("Timeout value")).toHaveValue(30);
    await user.click(screen.getByRole("combobox", { name: "Timeout unit" }));
    await user.click(await screen.findByRole("option", { name: "Hours" }));

    await waitFor(() => {
      expect(state.getCurrentConfig().agent_roster.timeout_seconds).toBe(30 * 60 * 60);
    });
  });

  it("uses shared model option badges in reviewer model pickers", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    const opencodeCredential: CodingCredentialSummary = {
      id: "cred-openrouter",
      org_id: "org-1",
      scope: "org",
      priority: 1,
      agent: "opencode",
      auth_type: "api_key",
      provider: "openrouter",
      label: "OpenRouter",
      status: "healthy",
      is_default: true,
      created_at: "2026-06-26T12:00:00Z",
      updated_at: "2026-06-26T12:00:00Z",
    };
    const opencodeModels: OpenCodeModelInfo[] = [
      {
        id: "glm-5.2",
        display_name: "GLM 5.2",
        routes: [
          {
            backing: "openrouter",
            transport_label: "OpenRouter",
            physical_model_id: "openrouter/z-ai/glm-5.2",
          },
          {
            backing: "opencode",
            transport_label: "OpenCode native",
            physical_model_id: "opencode/glm-5.2",
          },
        ],
      },
      {
        id: "glm-5.1",
        display_name: "GLM 5.1",
        routes: [
          {
            backing: "opencode",
            transport_label: "OpenCode native",
            physical_model_id: "opencode/glm-5.1",
          },
        ],
      },
    ];
    server.use(
      http.get("/api/v1/coding-credentials", ({ request }) => {
        const scope = new URL(request.url).searchParams.get("scope");
        return HttpResponse.json({
          data: scope === "org" ? [opencodeCredential] : [],
          meta: {},
        } satisfies ListResponse<CodingCredentialSummary>);
      }),
      http.get("/api/v1/settings/opencode-models", () => HttpResponse.json({ data: opencodeModels } satisfies SingleResponse<OpenCodeModelInfo[]>)),
    );

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    await user.click(await screen.findByRole("button", { name: /Reviewers & agents/i }));
    await user.click(await screen.findByRole("combobox", { name: "Reviewer 1 model" }));

    expect(await screen.findByRole("option", { name: /GLM 5\.2.*OpenRouter/ })).toBeInTheDocument();
    // GLM 5.1 has no runnable route given the configured keys, so the shared
    // picker hides it (rather than showing a disabled option).
    expect(screen.queryByRole("option", { name: /GLM 5\.1/ })).not.toBeInTheDocument();
  });

  it("renders GitHub trigger account-required state", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers({
      status: "auth_required",
      repository_id: "repo-1",
      repository_full_name: "acme/api",
      repository_status: "active",
      github_org: "acme",
      team_slug: "143-code-reviewer",
      team_name: "143 Code Reviewer",
      team_reviewer: "@acme/143-code-reviewer",
      repo_permission: "pull",
      message: "Connect your GitHub account before creating the reviewer team.",
    });

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    expect(await screen.findByText("Needs GitHub account")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Connect GitHub/i })).toBeInTheDocument();
  });

  it("shows reviewer setup status for every connected repository", async () => {
    const secondRepo: Repository = {
      ...repo,
      id: "repo-2",
      github_id: 144,
      full_name: "acme/web",
      clone_url: "https://github.com/acme/web.git",
    };
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/repositories", () =>
        HttpResponse.json({ data: [repo, secondRepo], meta: {} } satisfies ListResponse<Repository>),
      ),
      http.get("/api/v1/code-review-github-triggers", () =>
        HttpResponse.json({ data: [githubTriggerReady, {
          ...githubTriggerReady,
          status: "unconfigured",
          repository_id: secondRepo.id,
          repository_full_name: secondRepo.full_name,
          trigger: undefined,
        }], meta: {} } satisfies ListResponse<CodeReviewGitHubTriggerResponse>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);
    await userEvent.click(await screen.findByRole("tab", { name: /Policy/i }));

    const apiRepository = await screen.findByRole("region", { name: "acme/api GitHub reviewer" });
    const webRepository = await screen.findByRole("region", { name: "acme/web GitHub reviewer" });
    expect(within(apiRepository).getByText("Ready")).toBeInTheDocument();
    expect(within(apiRepository).getByText("@acme/143-code-reviewer")).toBeInTheDocument();
    expect(within(webRepository).getByText("Not configured")).toBeInTheDocument();
    expect(within(webRepository).getByRole("button", { name: "Set up GitHub reviewer" })).toBeEnabled();
  });

  it("restores the open repository flow after GitHub App installation", async () => {
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/integrations/github/repositories", () =>
        HttpResponse.json({ data: [], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />, {
      searchParams: { tab: "policy", add_repository: "1", github: "connected" },
      nuqsHasMemory: true,
    });

    expect(await screen.findByRole("dialog", { name: "Add GitHub reviewer" })).toBeInTheDocument();
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith(
      "GitHub App connected",
      expect.objectContaining({ description: expect.stringContaining("Choose a repository") }),
    ));
  });

  it("explains the GitHub App prerequisite before listing repositories", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/integrations", () => HttpResponse.json({ data: [], meta: {} })),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));
    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });

    expect(within(sheet).getByText("Connect the GitHub App first")).toBeInTheDocument();
    expect(within(sheet).getByRole("button", { name: "Connect GitHub App" })).toBeEnabled();
    expect(within(sheet).queryByRole("textbox", { name: "Search GitHub repositories" })).not.toBeInTheDocument();
  });

  it("retries repository discovery without leaving the reviewer sheet", async () => {
    const user = userEvent.setup();
    let repositoryListCalls = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/integrations/github/repositories", () => {
        repositoryListCalls += 1;
        if (repositoryListCalls === 1) {
          return HttpResponse.json({ error: { code: "LIST_REPOS_FAILED", message: "GitHub repositories are temporarily unavailable" } }, { status: 502 });
        }
        return HttpResponse.json({ data: [], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));
    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });
    expect(await within(sheet).findByText("GitHub repositories could not be loaded")).toBeInTheDocument();
    await user.click(within(sheet).getByRole("button", { name: "Retry" }));

    await waitFor(() => expect(repositoryListCalls).toBe(2));
    expect(await within(sheet).findByText("No repositories are available")).toBeInTheDocument();
  });

  it("keeps cached repository rows visible when a background refresh fails", async () => {
    const user = userEvent.setup();
    const newRepo: Repository = {
      ...repo,
      id: "repo-refresh-failure",
      github_id: 149,
      full_name: "acme/offline-refresh",
      clone_url: "https://github.com/acme/offline-refresh.git",
    };
    let candidateCalls = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/repositories", () =>
        HttpResponse.json({ data: [repo, newRepo], meta: {} } satisfies ListResponse<Repository>),
      ),
      http.get("/api/v1/integrations/github/repositories", () => {
        candidateCalls += 1;
        if (candidateCalls > 1) {
          return HttpResponse.json({ error: {
            code: "LIST_REPOS_FAILED",
            message: "GitHub repository refresh failed",
          } }, { status: 502 });
        }
        return HttpResponse.json({ data: [{
          github_id: newRepo.github_id,
          full_name: newRepo.full_name,
          default_branch: newRepo.default_branch,
          private: newRepo.private,
          clone_url: newRepo.clone_url,
          installation_id: newRepo.installation_id,
          status: "unclaimed",
          can_transfer: false,
        }], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>);
      }),
      http.post("/api/v1/integrations/github/repositories/claim", () =>
        HttpResponse.json({ data: { claimed: 1 } }),
      ),
      http.post("/api/v1/code-review-github-trigger/setup", () =>
        HttpResponse.json({ error: {
          code: "GITHUB_TRIGGER_PERMISSION_REQUIRED",
          message: "Reviewer setup still needs approval",
        } }, { status: 403 }),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));
    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });
    await user.click(within(sheet).getByRole("button", { name: "Connect & set up" }));

    expect(await within(sheet).findByText("GitHub repositories could not be refreshed")).toBeInTheDocument();
    expect(within(sheet).getByText("acme/offline-refresh")).toBeInTheDocument();
    expect(await within(sheet).findByText(/Repository connected, but reviewer setup failed/)).toHaveTextContent(
      "Reviewer setup still needs approval",
    );
    expect(within(sheet).getByRole("button", { name: "Retry setup" })).toBeEnabled();
  });

  it("adds a connected repository reviewer without leaving the policy", async () => {
    const user = userEvent.setup();
    const secondRepo: Repository = {
      ...repo,
      id: "repo-2",
      github_id: 144,
      full_name: "acme/web",
      clone_url: "https://github.com/acme/web.git",
    };
    let setupRepositoryID: string | undefined;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/repositories", () =>
        HttpResponse.json({ data: [repo, secondRepo], meta: {} } satisfies ListResponse<Repository>),
      ),
      http.get("/api/v1/integrations/github/repositories", () =>
        HttpResponse.json({ data: [{
          github_id: secondRepo.github_id,
          full_name: secondRepo.full_name,
          default_branch: secondRepo.default_branch,
          private: secondRepo.private,
          clone_url: secondRepo.clone_url,
          installation_id: secondRepo.installation_id,
          status: "owned_by_current_org",
          repository_id: secondRepo.id,
          can_transfer: false,
        }], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>),
      ),
      http.post("/api/v1/code-review-github-trigger/setup", async ({ request }) => {
        setupRepositoryID = ((await request.json()) as { repository_id: string }).repository_id;
        return HttpResponse.json({ data: {
          ...githubTriggerReady,
          repository_id: secondRepo.id,
          repository_full_name: secondRepo.full_name,
        } } satisfies SingleResponse<CodeReviewGitHubTriggerResponse>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));

    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });
    expect(within(sheet).getByText("acme/web")).toBeInTheDocument();
    expect(within(sheet).getByText("Connected")).toBeInTheDocument();
    await user.click(within(sheet).getByRole("button", { name: "Set up reviewer" }));

    await waitFor(() => expect(setupRepositoryID).toBe(secondRepo.id));
    expect(await within(sheet).findByText("Ready")).toBeInTheDocument();
    expect(toast.success).toHaveBeenCalledWith(
      "GitHub reviewer added to acme/web",
      expect.objectContaining({ description: expect.stringContaining("@acme/143-code-reviewer") }),
    );
  });

  it("keeps a connected repository recoverable when reviewer setup fails", async () => {
    const user = userEvent.setup();
    const newRepo: Repository = {
      ...repo,
      id: "repo-3",
      github_id: 145,
      full_name: "acme/mobile",
      clone_url: "https://github.com/acme/mobile.git",
    };
    let claimCalls = 0;
    let setupCalls = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/repositories", () =>
        HttpResponse.json({ data: claimCalls > 0 ? [repo, newRepo] : [repo], meta: {} } satisfies ListResponse<Repository>),
      ),
      http.get("/api/v1/integrations/github/repositories", () =>
        HttpResponse.json({ data: [{
          github_id: newRepo.github_id,
          full_name: newRepo.full_name,
          default_branch: newRepo.default_branch,
          private: newRepo.private,
          clone_url: newRepo.clone_url,
          installation_id: newRepo.installation_id,
          status: claimCalls > 0 ? "owned_by_current_org" : "unclaimed",
          repository_id: claimCalls > 0 ? newRepo.id : undefined,
          can_transfer: false,
        }], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>),
      ),
      http.get("/api/v1/code-review-github-triggers", () =>
        HttpResponse.json({ data: claimCalls > 0 ? [githubTriggerReady, {
          ...githubTriggerReady,
          status: setupCalls > 1 ? "ready" : "unconfigured",
          repository_id: newRepo.id,
          repository_full_name: newRepo.full_name,
          trigger: setupCalls > 1 ? { ...githubTriggerReady.trigger!, repository_id: newRepo.id } : undefined,
        }] : [githubTriggerReady], meta: {} } satisfies ListResponse<CodeReviewGitHubTriggerResponse>),
      ),
      http.post("/api/v1/integrations/github/repositories/claim", () => {
        claimCalls += 1;
        return HttpResponse.json({ data: { claimed: 1 } });
      }),
      http.post("/api/v1/code-review-github-trigger/setup", () => {
        setupCalls += 1;
        if (setupCalls > 1) {
          return HttpResponse.json({ data: {
            ...githubTriggerReady,
            repository_id: newRepo.id,
            repository_full_name: newRepo.full_name,
          } } satisfies SingleResponse<CodeReviewGitHubTriggerResponse>);
        }
        return HttpResponse.json({ error: {
          code: "GITHUB_TRIGGER_PERMISSION_REQUIRED",
          message: "GitHub App permissions need organization-owner approval",
        } }, { status: 403 });
      }),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));
    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });
    await user.click(within(sheet).getByRole("button", { name: "Connect & set up" }));

    expect(await within(sheet).findByText(/Repository connected, but reviewer setup failed/)).toHaveTextContent(
      "GitHub App permissions need organization-owner approval",
    );
    await user.click(within(sheet).getByRole("button", { name: "Done" }));
    const connectedRepository = await screen.findByRole("region", { name: "acme/mobile GitHub reviewer" });
    expect(within(connectedRepository).getByText("Not configured")).toBeInTheDocument();
    await user.click(within(connectedRepository).getByRole("button", { name: "Set up GitHub reviewer" }));

    expect(await within(connectedRepository).findByText("Ready")).toBeInTheDocument();
    expect(claimCalls).toBe(1);
    expect(setupCalls).toBe(2);
  });

  it("reclaims a disconnected repository before setting up its reviewer", async () => {
    const user = userEvent.setup();
    const disconnectedRepo: Repository = {
      ...repo,
      id: "repo-disconnected",
      github_id: 146,
      full_name: "acme/legacy",
      clone_url: "https://github.com/acme/legacy.git",
      status: "disconnected",
    };
    let claimed = false;
    let setupRepositoryID: string | undefined;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/repositories", () =>
        HttpResponse.json({ data: claimed ? [repo, { ...disconnectedRepo, status: "active" }] : [repo], meta: {} } satisfies ListResponse<Repository>),
      ),
      http.get("/api/v1/integrations/github/repositories", () =>
        HttpResponse.json({ data: [{
          github_id: disconnectedRepo.github_id,
          full_name: disconnectedRepo.full_name,
          default_branch: disconnectedRepo.default_branch,
          private: disconnectedRepo.private,
          clone_url: disconnectedRepo.clone_url,
          installation_id: disconnectedRepo.installation_id,
          status: claimed ? "owned_by_current_org" : "disconnected_in_current_org",
          repository_id: disconnectedRepo.id,
          can_transfer: false,
        }], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>),
      ),
      http.post("/api/v1/integrations/github/repositories/claim", () => {
        claimed = true;
        return HttpResponse.json({ data: { claimed: 1 } });
      }),
      http.post("/api/v1/code-review-github-trigger/setup", async ({ request }) => {
        setupRepositoryID = ((await request.json()) as { repository_id: string }).repository_id;
        return HttpResponse.json({ data: {
          ...githubTriggerReady,
          repository_id: disconnectedRepo.id,
          repository_full_name: disconnectedRepo.full_name,
        } } satisfies SingleResponse<CodeReviewGitHubTriggerResponse>);
      }),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));
    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });
    await user.type(within(sheet).getByRole("textbox", { name: "Search GitHub repositories" }), "legacy");
    expect(within(sheet).getByText("acme/legacy")).toBeInTheDocument();
    await user.click(within(sheet).getByRole("button", { name: "Reconnect & set up" }));

    await waitFor(() => expect(claimed).toBe(true));
    await waitFor(() => expect(setupRepositoryID).toBe(disconnectedRepo.id));
    expect(toast.success).toHaveBeenCalledWith(
      "GitHub reviewer added to acme/legacy",
      expect.objectContaining({ description: expect.stringContaining("@acme/143-code-reviewer") }),
    );
  });

  it("returns to a retryable repository row when reviewer setup fails after transfer", async () => {
    const user = userEvent.setup();
    const transferredRepo: Repository = {
      ...repo,
      id: "repo-transferred",
      github_id: 147,
      full_name: "acme/transferred",
      clone_url: "https://github.com/acme/transferred.git",
    };
    let transferred = false;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/repositories", () =>
        HttpResponse.json({ data: transferred ? [repo, transferredRepo] : [repo], meta: {} } satisfies ListResponse<Repository>),
      ),
      http.get("/api/v1/integrations/github/repositories", () =>
        HttpResponse.json({ data: [{
          github_id: transferredRepo.github_id,
          full_name: transferredRepo.full_name,
          default_branch: transferredRepo.default_branch,
          private: transferredRepo.private,
          clone_url: transferredRepo.clone_url,
          installation_id: transferredRepo.installation_id,
          status: transferred ? "owned_by_current_org" : "owned_by_other_org",
          repository_id: transferredRepo.id,
          owner_org_name: "Previous workspace",
          can_transfer: true,
        }], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>),
      ),
      http.post("/api/v1/integrations/github/repositories/claim", () => {
        transferred = true;
        return HttpResponse.json({ data: { claimed: 1 } });
      }),
      http.post("/api/v1/code-review-github-trigger/setup", () =>
        HttpResponse.json({ error: {
          code: "GITHUB_TRIGGER_PERMISSION_REQUIRED",
          message: "Organization-owner approval is required",
        } }, { status: 403 }),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));
    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });
    await user.click(within(sheet).getByRole("button", { name: "Transfer…" }));
    const confirmation = await screen.findByRole("alertdialog", { name: "Transfer acme/transferred?" });
    await user.click(within(confirmation).getByRole("button", { name: "Transfer and set up" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog", { name: "Transfer acme/transferred?" })).not.toBeInTheDocument());
    expect(await within(sheet).findByText(/Repository connected, but reviewer setup failed/)).toHaveTextContent(
      "Organization-owner approval is required",
    );
    expect(within(sheet).getByRole("button", { name: "Retry setup" })).toBeEnabled();
  });

  it("explains the GitHub account prerequisite inside the add repository flow", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers({ ...githubTriggerReady, status: "auth_required", trigger: undefined });
    server.use(
      http.get("/api/v1/users/me/github-status", () => HttpResponse.json({
        connected: false,
        has_repo_scope: false,
        pr_authorship_mode: "user_preferred",
        pr_draft_default: false,
        account_requirement: "recommended",
        needs_reconnect: false,
      })),
      http.get("/api/v1/integrations/github/repositories", () =>
        HttpResponse.json({ data: [{
          github_id: 144,
          full_name: "acme/web",
          default_branch: "main",
          private: true,
          clone_url: "https://github.com/acme/web.git",
          installation_id: 123,
          status: "unclaimed",
          can_transfer: false,
        }], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));
    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });

    expect(within(sheet).getByText("Connect your GitHub account")).toBeInTheDocument();
    expect(within(sheet).getByRole("button", { name: "Connect account" })).toBeEnabled();
    expect(within(sheet).getByRole("button", { name: "Connect & set up" })).toBeDisabled();
  });

  it("offers account reconnection when authorization expires during setup", async () => {
    const user = userEvent.setup();
    const connectedRepo: Repository = {
      ...repo,
      id: "repo-expired-auth",
      github_id: 150,
      full_name: "acme/expired-auth",
      clone_url: "https://github.com/acme/expired-auth.git",
    };
    let accountStatusCalls = 0;
    mockCodeReviewBaseHandlers();
    server.use(
      http.get("/api/v1/users/me/github-status", () => {
        accountStatusCalls += 1;
        return HttpResponse.json({
          connected: accountStatusCalls === 1,
          has_repo_scope: accountStatusCalls === 1,
          pr_authorship_mode: "user_preferred",
          pr_draft_default: false,
          account_requirement: "recommended",
          needs_reconnect: accountStatusCalls > 1,
        });
      }),
      http.get("/api/v1/integrations/github/repositories", () =>
        HttpResponse.json({ data: [{
          github_id: connectedRepo.github_id,
          full_name: connectedRepo.full_name,
          default_branch: connectedRepo.default_branch,
          private: connectedRepo.private,
          clone_url: connectedRepo.clone_url,
          installation_id: connectedRepo.installation_id,
          status: "owned_by_current_org",
          repository_id: connectedRepo.id,
          can_transfer: false,
        }], meta: {} } satisfies ListResponse<GitHubRepositoryClaimCandidate>),
      ),
      http.post("/api/v1/code-review-github-trigger/setup", () =>
        HttpResponse.json({ error: {
          code: "GITHUB_USER_AUTH_REQUIRED",
          message: "Connect your GitHub account before creating the reviewer team",
        } }, { status: 409 }),
      ),
    );

    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(await screen.findByRole("button", { name: "Add repository" }));
    const sheet = await screen.findByRole("dialog", { name: "Add GitHub reviewer" });
    await user.click(within(sheet).getByRole("button", { name: "Set up reviewer" }));

    expect(await within(sheet).findByText("Reconnect your GitHub account")).toBeInTheDocument();
    expect(within(sheet).getByRole("button", { name: "Reconnect account" })).toBeEnabled();
    expect(within(sheet).getByRole("button", { name: "Retry setup" })).toBeDisabled();
    await waitFor(() => expect(accountStatusCalls).toBeGreaterThanOrEqual(2));
  });

  it("explains why GitHub reviewer setup is disabled", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers({
      status: "auth_required",
      repository_id: "repo-1",
      repository_full_name: "acme/api",
      repository_status: "active",
      github_org: "acme",
      team_slug: "143-code-reviewer",
      team_name: "143 Code Reviewer",
      team_reviewer: "@acme/143-code-reviewer",
      repo_permission: "pull",
      message: "Connect your GitHub account before creating the reviewer team.",
    });

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    const setupButton = await screen.findByRole("button", {
      name: /Set up GitHub reviewer/i,
    });
    expect(setupButton).toBeDisabled();

    await user.hover(setupButton);

    expect(
      await screen.findByRole("tooltip", {
        name: "Connect your GitHub account first so 143 can set up the GitHub reviewer menu option.",
      }),
    ).toBeInTheDocument();
  });

  it("surfaces GitHub trigger setup permission errors", async () => {
    const user = userEvent.setup();
    let setupCalls = 0;
    mockCodeReviewBaseHandlers({
      status: "unconfigured",
      repository_id: "repo-1",
      repository_full_name: "acme/api",
      repository_status: "active",
      github_org: "acme",
      team_slug: "143-code-reviewer",
      team_name: "143 Code Reviewer",
      team_reviewer: "@acme/143-code-reviewer",
      repo_permission: "pull",
    });
    server.use(
      http.post("/api/v1/code-review-github-trigger/setup", () => {
        setupCalls += 1;
        return HttpResponse.json(
          {
            error: {
              code: "GITHUB_TRIGGER_PERMISSION_REQUIRED",
              message: "GitHub rejected setup",
            },
          },
          { status: 403 },
        );
      }),
    );

    renderWithProviders(<CodeReviewsPage />);

    await user.click(await screen.findByRole("tab", { name: /Policy/i }));
    const setupButton = await screen.findByRole("button", { name: /Set up GitHub reviewer/i });
    await waitFor(() => expect(setupButton).toBeEnabled());
    await user.click(setupButton);

    await waitFor(() => {
      expect(setupCalls).toBe(1);
    });
    expect(await screen.findByText("GitHub rejected setup")).toBeInTheDocument();
  });

  it("renders policy controls read-only for viewers", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(http.get("/api/v1/auth/me", () => HttpResponse.json({ data: { id: "viewer-1", org_id: "org-1", email: "viewer@example.com", name: "Viewer", role: "viewer", created_at: "2026-01-01T00:00:00Z" } })));
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    const viewOnlyNotice = await screen.findByText(/view-only access/i);
    expect(viewOnlyNotice).toHaveClass("text-muted-foreground");
    expect(viewOnlyNotice.className).not.toMatch(/\bbg-/);
    expect(screen.getByRole("switch", { name: "Code reviews enabled" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Add instructions" })).toBeDisabled();
    expect(screen.queryByRole("textbox", { name: "Additional review instructions (optional)" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Add repository" })).toBeDisabled();

    expect(await screen.findByText("@acme/143-code-reviewer")).toBeInTheDocument();
    const manageButton = screen.getByRole("button", { name: "Manage" });
    expect(manageButton).toBeEnabled();
    await user.click(manageButton);
    expect(screen.getByRole("button", { name: "Disable reviewer" })).toBeDisabled();
  });

  it("surfaces prompt example loading failures with retry", async () => {
    const user=userEvent.setup();let calls=0;mockCodeReviewBaseHandlers();server.use(http.get("/api/v1/code-reviews/prompt-examples",()=>{calls+=1;return HttpResponse.json({error:{code:"EXAMPLES_FAILED",message:"examples unavailable"}},{status:500})}));renderWithProviders(<CodeReviewsPage/>);await user.click(await screen.findByRole("tab",{name:"Policy"}));expect(await screen.findByText("examples unavailable")).toBeInTheDocument();await user.click(screen.getByRole("button",{name:"Retry"}));await waitFor(()=>expect(calls).toBeGreaterThan(1));
  });

  it("re-opens the prompt example dialog when the same example is chosen twice", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(screen.getByRole("button", { name: "Add instructions" }));

    await user.click(await screen.findByRole("combobox", { name: /Additional review instructions.*prompt example/i }));
    await user.click(await screen.findByRole("option", { name: "Balanced review" }));
    expect(await screen.findByRole("dialog", { name: "Balanced review" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Balanced review" })).not.toBeInTheDocument());

    // Selecting the identical example again must re-fire and re-open the dialog.
    await user.click(screen.getByRole("combobox", { name: /Additional review instructions.*prompt example/i }));
    await user.click(await screen.findByRole("option", { name: "Balanced review" }));
    expect(await screen.findByRole("dialog", { name: "Balanced review" })).toBeInTheDocument();
  });

  it("opens and focuses the relevant advanced subsection for structured field errors", async () => {
    const user = userEvent.setup();
    mockCodeReviewBaseHandlers();
    server.use(http.patch("/api/v1/organizations/:orgID/code-review-policy", () => HttpResponse.json({ error: { code: "CODE_REVIEW_POLICY_INVALID", message: "invalid code review policy", details: { field: "agent_roster" } } }, { status: 400 })));
    renderWithProviders(<CodeReviewsPage />);
    await user.click(await screen.findByRole("tab", { name: "Policy" }));
    await user.click(screen.getByRole("switch", { name: "Code reviews enabled" }));
    const subsection = await screen.findByRole("button", { name: /Reviewers & agents/i });
    await waitFor(() => expect(subsection).toHaveFocus());
    expect(subsection).toHaveAttribute("aria-expanded", "true");
    // The save error sits in the Safeguards card above the divided subsection list,
    // not inside it, so no divider hairline lands against the notice's card border.
    const notice = screen.getByRole("alert");
    expect(notice).toHaveTextContent("Could not save this policy setting");
    expect(notice.parentElement).toBe(screen.getByRole("heading", { level: 3, name: "Safeguards" }).closest("section"));
    expect(notice.compareDocumentPosition(subsection) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });
});

it("saves the queued passing-checks safeguard when inline comments return to the in-flight value", async () => {
  mockCodeReviewBaseHandlers();
  let current = structuredClone(policy.config);
  current.risk_policy.require_passing_checks = false;
  let version = 1;
  const writes: PolicyPatch[] = [];
  let release!: () => void;
  const pending = new Promise<void>((resolve) => { release = resolve; });
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: {
      ...policy, org_id: "org-1", config: current, policy: { ...current, id: "policy-1", version },
    } })),
    http.patch(/\/api\/v1\/(?:code-review-policies|organizations\/org-1\/code-review-policy)$/, async ({ request }) => {
      const { config } = await request.json() as { config: PolicyPatch };
      writes.push(config);
      if (writes.length === 1) await pending;
      current = policyMerge(current as unknown as PolicyPatch, config) as unknown as CodeReviewPolicyConfig;
      return HttpResponse.json({ data: { ...current, id: "policy-1", version: ++version } });
    }),
  );
  const user = userEvent.setup();
  try {
    renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "policy" } });
    await user.click(await screen.findByRole("button", { name: /Approval criteria/i }));
    await user.click(screen.getByRole("button", { name: /Quality gates/i }));
    const limit = screen.getByRole("spinbutton", { name: "Inline comments" });
    const editLimit = (n: string) => fireEvent.change(limit, { target: { value: n } });
    editLimit("5");
    fireEvent.blur(limit);
    await waitFor(() => expect(writes).toEqual([{ inline_comment_limit: 5 }]));
    const safeguard = screen.getByRole("switch", { name: "Require passing checks" });
    await user.click(safeguard);
    editLimit("6");
    editLimit("5");
    fireEvent.blur(limit);
    release();
    await waitFor(() => expect(writes).toEqual([{ inline_comment_limit: 5 }, { risk_policy: { require_passing_checks: true } }]));
    expect(current.risk_policy.require_passing_checks).toBe(true);
    await waitFor(() => expect(safeguard).toBeChecked());
  } finally {
    release();
  }
});

it("autosaves scheduling recommendations as a changed-field patch with a version fence", async () => {
  const user = userEvent.setup();
  mockCodeReviewBaseHandlers();
  let current = structuredClone(policy.config);
  let version = 7;
  const writes: { config: PolicyPatch; expected_version: number }[] = [];
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, config: current, policy: { ...current, id: "policy-7", version }, capabilities: { scheduling: true } } })),
    http.patch("/api/v1/organizations/:orgID/code-review-policy", async ({ request }) => {
      const body = await request.json() as { config: PolicyPatch; expected_version: number };
      writes.push(body);
      current = policyMerge(current as unknown as PolicyPatch, body.config) as unknown as CodeReviewPolicyConfig;
      version++;
      return HttpResponse.json({ data: { ...current, id: "policy-7", version } });
    }),
  );
  renderWithProviders(<CodeReviewsPage />);
  await user.click(await screen.findByRole("tab", { name: "Policy" }));
  await user.click(screen.getByRole("button", { name: /Review scheduling/i }));
  expect(screen.getByRole("spinbutton", { name: "Wait after changes value" })).toHaveValue(1);
  expect(screen.getByRole("spinbutton", { name: "Minimum interval between automatic reviews value" })).toHaveValue(0);
  await user.click(screen.getByRole("button", { name: "Use 5-minute wait and 15-minute interval" }));
  await waitFor(() => expect(writes).toHaveLength(1));
  expect(writes[0].config).toEqual({ scheduling_policy: { quiet_period_seconds: 300, minimum_interval_seconds: 900 } });
  expect(writes[0].expected_version).toBe(7);
  await waitFor(() => expect(screen.getByRole("spinbutton", { name: "Wait after changes value" })).toHaveValue(5));
  await user.click(screen.getByRole("switch", { name: "Automatically re-review changed PRs" }));
  await waitFor(() => expect(writes).toHaveLength(2));
  expect(writes[1].config).toEqual({ scheduling_policy: { automatic_re_review: false } });
  expect(writes[1].expected_version).toBe(8);
});


it("keeps the queue out of Reviews and opens it from a bookmarkable tab", async () => {
  mockCodeReviewBaseHandlers();
  let queueLoads = 0;
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, capabilities: { scheduling: true } } })),
    http.get("/api/v1/code-review-targets", () => { queueLoads++; return HttpResponse.json({ data: [], meta: {} }); }),
  );
  const queryClient = createTestQueryClient();
  const onUrlUpdate = vi.fn();
  const user = userEvent.setup();
  renderWithProviders(<CodeReviewsPage />, { queryClient, searchParams: { repository: repo.id }, nuqsOnUrlUpdate: onUrlUpdate });
  await screen.findByRole("heading", { name: "Review activity" });
  await waitFor(() => expect(queryClient.isFetching()).toBe(0));
  expect(queueLoads).toBe(0);
  expect(screen.queryByRole("heading", { name: "Review queue" })).not.toBeInTheDocument();
  expect(screen.queryAllByRole("button", { name: "Request Full Re-Review Now" })).toHaveLength(0);
  // Let the initial debounced search URL write commit before navigating.
  // NuqsTestingAdapter resets pending writes on rerender, so committing that
  // update during the Queue click can cancel its URL write while the UI updates.
  await waitFor(() => {
    expect(onUrlUpdate.mock.calls.at(-1)?.[0].queryString).toBe(`?repository=${repo.id}`);
  });
  await user.click(screen.getByRole("tab", { name: "Queue" }));
  expect(await screen.findByText("No reviews waiting")).toBeInTheDocument();
  expect(screen.queryByRole("heading", { name: "Review activity" })).not.toBeInTheDocument();
  await waitFor(() => {
    const update = onUrlUpdate.mock.calls.at(-1)?.[0];
    expect(update?.searchParams.get("tab")).toBe("queue");
    expect(update?.searchParams.get("repository")).toBe(repo.id);
    expect(update?.options.history).toBe("push");
  });
  await user.click(screen.getByRole("tab", { name: "Reviews" }));
  expect(await screen.findByRole("heading", { name: "Review activity" })).toBeInTheDocument();
  expect(screen.queryByRole("heading", { name: "Review queue" })).not.toBeInTheDocument();
  await waitFor(() => {
    const update = onUrlUpdate.mock.calls.at(-1)?.[0];
    expect(update?.searchParams.get("tab")).toBeNull();
    expect(update?.searchParams.get("repository")).toBe(repo.id);
  });
});

it("restores the Queue tab from the URL", async () => {
  mockCodeReviewBaseHandlers();
  server.use(
    http.get("/api/v1/code-review-policies", () => HttpResponse.json({ data: { ...policy, capabilities: { scheduling: true } } })),
    http.get("/api/v1/code-review-targets", () => HttpResponse.json({ data: [], meta: {} })),
  );
  renderWithProviders(<CodeReviewsPage />, { searchParams: { tab: "queue" } });
  expect(await screen.findByText("No reviews waiting")).toBeInTheDocument();
  expect(screen.getByRole("tab", { name: "Queue" })).toHaveAttribute("data-state", "active");
});
