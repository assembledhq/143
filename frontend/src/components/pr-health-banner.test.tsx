import { describe, expect, it, vi } from "vitest";

import type { PullRequestHealthResponse } from "@/lib/types";
import { renderWithProviders, screen, userEvent } from "@/test/test-utils";

import { compactPRHealthSummary, PRHealthBanner } from "./pr-health-banner";

const baseHealth: PullRequestHealthResponse = {
  pull_request_id: "pr-123",
  pull_request_number: 42,
  repository: "acme/widgets",
  url: "https://github.com/acme/widgets/pull/42",
  status: "open",
  head_sha: "head-sha",
  base_sha: "base-sha",
  health_version: 2,
  sync_status: "synced",
  merge_state: "clean",
  has_conflicts: false,
  failing_test_count: 0,
  needs_agent_action: false,
  github_state_synced_at: "2026-04-24T00:00:00.000Z",
  summary: "PR #42 is healthy.",
  checks: [],
  checks_confirmed: false,
  can_resolve_conflicts: false,
  can_fix_tests: false,
  can_merge: false,
  enrichment_status: "ready",
  enrichment_requested: true,
  enrichment_ready: true,
  conflict_detail_available: false,
  failing_test_detail_available: false,
  obsolete_active_repair_sessions: false,
  active_repairs: [],
  merge_when_ready: { state: "off" },
};

describe("PRHealthBanner", () => {
  it("uses an entity-first header with compact supporting copy", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{ ...baseHealth, checks_confirmed: true, can_merge: true }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const prHealthSection = screen.getByRole("region", { name: "Pull request #42" });
    expect(prHealthSection).toBeInTheDocument();
    expect(prHealthSection).toHaveAttribute("data-slot", "pr-health-section");
    expect(prHealthSection.closest('[data-slot="card"]')).toBeNull();
    // The header shares a tier with the banner's own body copy and badge, so
    // weight and color carry it rather than size.
    expect(screen.getByText("PR #42")).toHaveClass("text-xs", "font-medium", "text-foreground");
    expect(screen.getByText("Ready")).toHaveAttribute("data-variant", "success");
    expect(screen.getByText("acme/widgets")).toHaveClass("text-xs");
    expect(screen.getByText("Healthy.")).toHaveClass("text-xs");
    const body = prHealthSection.querySelector('[data-slot="pr-health-body"]');
    expect(body?.parentElement).toBe(prHealthSection);
    expect(body?.className).not.toContain("pl-");
    // The icon carries the status tone as a bare color and repeats the adjacent
    // badge, so it stays out of the accessibility tree.
    const icon = prHealthSection.querySelector('[data-slot="pr-health-status-icon"]');
    expect(icon).toHaveClass("text-success");
    expect(icon).toHaveAttribute("aria-hidden", "true");
    expect(icon?.className).not.toContain("bg-");
  });

  it.each([
    {
      name: "unconfirmed checks",
      health: { checks_confirmed: false, can_merge: true },
    },
    {
      name: "a pending check",
      health: {
        checks_confirmed: true,
        can_merge: true,
        checks: [{ name: "Unit tests", category: "test", status: "pending" }],
      },
    },
  ])("labels the pull request as checking while $name remain", ({ health }) => {
    renderWithProviders(
      <PRHealthBanner
        health={{ ...baseHealth, ...health } as PullRequestHealthResponse}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    expect(screen.getByText("Checking")).toHaveAttribute("data-variant", "info");
    expect(screen.queryByText("Ready")).not.toBeInTheDocument();
  });

  // The status badge is the card's headline state, so every branch of the
  // derivation needs a guard — the ordering between them is what decides which
  // one wins when a PR is, say, repairing *and* conflicted.
  it.each([
    {
      label: "Repairing",
      variant: "info",
      iconColor: "text-info",
      health: {
        checks_confirmed: true,
        has_conflicts: true,
        active_repairs: [{
          action_type: "resolve_conflicts",
          session_id: "session-456",
          session_status: "running",
          health_version: 2,
        }],
      },
    },
    {
      label: "Conflicts",
      variant: "warning",
      iconColor: "text-warning",
      health: {
        checks_confirmed: true,
        has_conflicts: true,
        checks: [{ name: "unit", category: "test", status: "failed" }],
      },
    },
    {
      label: "Checks failing",
      variant: "destructive",
      iconColor: "text-destructive",
      health: {
        checks_confirmed: true,
        checks: [{ name: "unit", category: "test", status: "failed" }],
      },
    },
    {
      label: "Behind",
      variant: "warning",
      iconColor: "text-warning",
      health: { checks_confirmed: true, merge_state: "behind" },
    },
    {
      label: "Blocked",
      variant: "warning",
      iconColor: "text-warning",
      health: { checks_confirmed: true, merge_state: "blocked" },
    },
    {
      label: "Open",
      variant: "secondary",
      iconColor: "text-muted-foreground",
      health: { checks_confirmed: true, merge_state: "clean" },
    },
  ])("labels the pull request $label", ({ label, variant, iconColor, health }) => {
    renderWithProviders(
      <PRHealthBanner
        health={{ ...baseHealth, ...health } as PullRequestHealthResponse}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    expect(screen.getByText(label, { selector: "[data-slot='badge']" })).toHaveAttribute("data-variant", variant);
    // The status icon carries the same tone as the badge, as a bare text color.
    const icon = screen.getByRole("region", { name: "Pull request #42" })
      .querySelector('[data-slot="pr-health-status-icon"]');
    expect(icon).toHaveClass(iconColor);
    expect(icon).toHaveAttribute("aria-hidden", "true");
    expect(icon?.className).not.toContain("bg-");
  });

  it("keeps the Merge button visible but disabled when can_merge is false", async () => {
    renderWithProviders(
      <PRHealthBanner
        health={{ ...baseHealth, checks_confirmed: true }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const button = screen.getByRole("button", { name: /^Merge$/ });
    expect(button).toBeDisabled();
    expect(button).toHaveAttribute("data-variant", "outline");
    expect(button).toHaveAttribute("title", "GitHub is not allowing this PR to merge yet.");
  });

  it("promotes merge when ready while keeping review secondary", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{ ...baseHealth, checks_confirmed: true }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        mergeWhenReadyPending={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onQueueMergeWhenReady={vi.fn()}
        reviewAction={{ disabled: false, spinning: false, onClick: vi.fn() }}
      />,
    );

    expect(screen.queryByRole("button", { name: "More merge actions" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Merge when ready" })).toHaveAttribute("data-variant", "default");
    expect(screen.getByRole("button", { name: "Merge when ready" }).querySelector("svg")).not.toHaveClass("mr-1.5");
    expect(screen.getByRole("button", { name: "Review" }).querySelector("svg")).not.toHaveClass("mr-1.5");
  });

  it("shows Fix tests for failed checks even when the legacy failing test count is zero", async () => {
    const onFixTests = vi.fn();
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          checks_confirmed: true,
          can_fix_tests: false,
          failing_test_count: 0,
          checks: [{ name: "backend", category: "unknown", status: "failed" }],
          summary: "PR #42 has a failing CI check.",
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={onFixTests}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const button = screen.getByRole("button", { name: "Fix tests" });
    expect(button).not.toBeDisabled();
    await userEvent.setup().click(button);
    expect(onFixTests).toHaveBeenCalledTimes(1);
  });

  it("offers Fix without pushing changes from the Fix tests dropdown", async () => {
    const onFixTestsWithoutPushing = vi.fn();
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          checks_confirmed: true,
          failing_test_count: 1,
          checks: [{ name: "backend", category: "test", status: "failed" }],
          summary: "PR #42 has a failing CI check.",
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onFixTestsWithoutPushing={onFixTestsWithoutPushing}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "More fix tests actions" }));
    await user.click(await screen.findByText("Fix without pushing changes"));

    expect(onFixTestsWithoutPushing).toHaveBeenCalledTimes(1);
  });

  it("offers Resolve without pushing changes from the Resolve conflicts dropdown", async () => {
    const onResolveConflictsWithoutPushing = vi.fn();
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          has_conflicts: true,
          can_resolve_conflicts: true,
          summary: "PR #42 is blocked by merge conflicts.",
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onResolveConflictsWithoutPushing={onResolveConflictsWithoutPushing}
        onMerge={vi.fn()}
      />,
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "More resolve conflicts actions" }));
    await user.click(await screen.findByText("Resolve without pushing changes"));

    expect(onResolveConflictsWithoutPushing).toHaveBeenCalledTimes(1);
  });

  it("shows pending mergeability as a disabled Merge button state", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          merge_state: "mergeability_pending",
          checks_confirmed: true,
          summary: "PR #42 is waiting for GitHub to finish checking mergeability.",
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    expect(screen.queryByText("Checking mergeability")).not.toBeInTheDocument();

    const button = screen.getByRole("button", { name: /Checking mergeability…/ });
    expect(button).toBeDisabled();
    expect(button).toHaveAttribute("title", "Waiting for GitHub to check mergeability.");
  });

  it("shows disconnected repository health as a blocked warning with settings CTA and no PR actions", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          sync_status: "blocked",
          sync_blocker: "repository_disconnected",
          repository_id: "repo-123",
          repository_status: "disconnected",
          merge_state: "unknown",
          checks_confirmed: true,
          failing_test_count: 2,
          checks: [
            { name: "unit", category: "test", status: "failed" },
            { name: "lint", category: "test", status: "failed" },
          ],
          active_repairs: [
            {
              action_type: "fix_tests",
              session_id: "session-456",
              thread_id: "thread-789",
              session_status: "running",
              health_version: 1,
            },
          ],
          summary: "PR #42 cannot be refreshed because acme/widgets is disconnected from GitHub. Reconnect the repository to update merge status, checks, and close/merge state.",
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        reviewAction={{
          disabled: false,
          spinning: false,
          onClick: vi.fn(),
        }}
        pushChanges={{
          label: "Push changes",
          disabled: false,
          spinning: false,
          showError: false,
          onClick: vi.fn(),
        }}
      />,
    );

    expect(screen.getByRole("region", { name: "Pull request #42" })).toBeInTheDocument();
    expect(screen.getByText("Disconnected")).toHaveAttribute("data-variant", "warning");
    expect(screen.getByText(/Cannot be refreshed because acme\/widgets is disconnected from GitHub/)).toBeInTheDocument();
    const link = screen.getByRole("link", { name: /Open GitHub settings|Reconnect repository/ });
    expect(link).toHaveAttribute("href", "/settings/integrations");
    expect(screen.queryByRole("button", { name: /Checking mergeability…/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Merge$/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Review$/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Push changes$/ })).not.toBeInTheDocument();
    expect(screen.queryByText("2/2 failed")).not.toBeInTheDocument();
    expect(screen.queryByText("Fix tests running")).not.toBeInTheDocument();
  });

  it("renders an optional Review action in the PR action row", async () => {
    const onReview = vi.fn();
    renderWithProviders(
      <PRHealthBanner
        health={baseHealth}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onQueueMergeWhenReady={vi.fn()}
        reviewAction={{
          disabled: false,
          spinning: false,
          onClick: onReview,
        }}
      />,
    );

    const button = screen.getByRole("button", { name: /^Review$/ });
    expect(button).not.toBeDisabled();
    await userEvent.setup().click(button);
    expect(onReview).toHaveBeenCalledTimes(1);
  });

  it("orders PR detail actions as Merge, Resolve conflicts, Review, then Push changes", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          can_merge: true,
          checks_confirmed: true,
          can_resolve_conflicts: true,
          checks: [
            { name: "Unit tests", category: "test", status: "passed" },
          ],
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        reviewAction={{
          disabled: false,
          spinning: false,
          onClick: vi.fn(),
        }}
        pushChanges={{
          label: "Push changes",
          disabled: false,
          spinning: false,
          showError: false,
          onClick: vi.fn(),
        }}
      />,
    );

    const labels = screen.getAllByRole("button")
      .map((button) => button.textContent)
      .filter((label) => label !== "");
    expect(labels).toEqual(
      ["Merge", "Resolve conflicts", "Review", "Push changes"],
    );
  });

  it("offers merge when ready directly when GitHub requirements are pending", async () => {
    const onQueue = vi.fn();
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          checks: [{ name: "Unit tests", category: "test", status: "pending" }],
          checks_confirmed: true,
          can_merge: false,
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onQueueMergeWhenReady={onQueue}
      />,
    );

    expect(screen.queryByRole("button", { name: "Merge" })).not.toBeInTheDocument();
    await userEvent.setup().click(screen.getByRole("button", { name: "Merge when ready" }));
    expect(onQueue).toHaveBeenCalledTimes(1);
  });

  it("uses compact shared sizing for the promoted merge action", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          checks: [{ name: "Unit tests", category: "test", status: "pending" }],
          checks_confirmed: true,
          can_merge: false,
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onQueueMergeWhenReady={vi.fn()}
      />,
    );

    const mergeAction = screen.getByRole("button", { name: "Merge when ready" });
    expect(mergeAction).toHaveAttribute("data-size", "xs");
    expect(mergeAction).toHaveClass("h-10", "sm:h-6");
    expect(mergeAction).toHaveAttribute("data-variant", "default");
    expect(screen.queryByRole("button", { name: "More merge actions" })).not.toBeInTheDocument();
  });

  it("shows queued auto-merge state and allows turning it off from the merge menu", async () => {
    const onCancel = vi.fn();
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          merge_when_ready: { state: "queued", requested_head_sha: "head-sha" },
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onCancelMergeWhenReady={onCancel}
      />,
    );

    expect(screen.getByRole("button", { name: "Auto-merge on" })).toBeDisabled();
    expect(screen.getByText("Auto-merge on", { selector: "span" })).toHaveAttribute("data-variant", "info");
    expect(screen.getByText("Waiting for GitHub requirements.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Cancel" })).not.toBeInTheDocument();
    await userEvent.setup().click(screen.getByRole("button", { name: "More merge actions" }));
    await userEvent.setup().click(await screen.findByRole("menuitem", { name: "Turn off auto-merge" }));
    expect(onCancel).toHaveBeenCalledTimes(1);
  });

  it("hides an unavailable secondary Review action", () => {
    renderWithProviders(
      <PRHealthBanner
        health={baseHealth}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        reviewAction={{
          disabled: true,
          spinning: false,
          title: "Review can start after the current turn finishes",
          onClick: vi.fn(),
        }}
      />,
    );

    expect(screen.queryByRole("button", { name: /^Review$/ })).not.toBeInTheDocument();
  });

	it("renders the Merge button when can_merge is true and invokes onMerge", async () => {
		const onMerge = vi.fn();
		renderWithProviders(
			<PRHealthBanner
				health={{
					...baseHealth,
					checks_confirmed: true,
					can_merge: true,
					checks: [
						{ name: "Unit tests", category: "test", status: "passed" },
					],
				}}
				pendingAction={null}
				repairError={null}
				mergeAuthRequired={false}
				onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={onMerge}
      />,
    );

    const button = screen.getByRole("button", { name: /^Merge$/ });
    expect(button).not.toBeDisabled();
    await userEvent.setup().click(button);
    expect(onMerge).toHaveBeenCalledTimes(1);
  });

	it("shows a Merging… label and disables the button while pendingAction is merge", () => {
		renderWithProviders(
			<PRHealthBanner
				health={{
					...baseHealth,
					checks_confirmed: true,
					can_merge: true,
					checks: [
						{ name: "Unit tests", category: "test", status: "passed" },
					],
				}}
				pendingAction="merge"
				repairError={null}
				mergeAuthRequired={false}
				onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const button = screen.getByRole("button", { name: /Merging…/ });
    expect(button).toBeDisabled();
  });

	it("disables the Merge button when another repair action is pending", () => {
		renderWithProviders(
			<PRHealthBanner
				health={{
					...baseHealth,
					checks_confirmed: true,
					can_merge: true,
					can_fix_tests: true,
					checks: [
						{ name: "Unit tests", category: "test", status: "passed" },
					],
				}}
				pendingAction="fix_tests"
				repairError={null}
				mergeAuthRequired={false}
				onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    expect(screen.getByRole("button", { name: /^Merge$/ })).toBeDisabled();
  });

	it("shows a reconnect hint when merge requires GitHub user auth", () => {
		renderWithProviders(
			<PRHealthBanner
				health={{
					...baseHealth,
					checks_confirmed: true,
					can_merge: true,
					checks: [
						{ name: "Unit tests", category: "test", status: "passed" },
					],
				}}
				pendingAction={null}
				repairError={null}
				mergeAuthRequired
				onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

		expect(screen.getByText("Connect your GitHub account to merge this pull request as yourself.")).toBeInTheDocument();
	});

  it("keeps the Merge button visible but disabled until checks are explicitly confirmed as passed", async () => {
    renderWithProviders(
      <PRHealthBanner
        health={{ ...baseHealth, can_merge: true, checks_confirmed: false, checks: [] }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
				onResolveConflicts={vi.fn()}
				onMerge={vi.fn()}
			/>,
		);

    const button = screen.getByRole("button", { name: /^Merge$/ });
    expect(button).toBeDisabled();

    expect(button).toHaveAttribute("title", "Waiting for GitHub to confirm required checks.");
  });

  it("shows the Merge button when GitHub has confirmed that no CI checks are configured", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{ ...baseHealth, can_merge: true, checks_confirmed: true, checks: [] }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    expect(screen.getByRole("button", { name: /^Merge$/ })).toBeInTheDocument();
  });

  it("shows CI job statuses when hovering the failing tests badge", async () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          failing_test_count: 1,
          checks: [
            { name: "Unit tests", category: "test", status: "failed", details_url: "https://ci.example.com/unit-tests" },
            { name: "E2E tests", category: "test", status: "pending", details_url: "https://ci.example.com/e2e-tests" },
            { name: "Lint", category: "lint", status: "passed", details_url: "https://ci.example.com/lint" },
          ],
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const user = userEvent.setup();
    await user.hover(screen.getByText("1/3 failed"));

    expect(await screen.findByText("CI jobs")).toBeInTheDocument();
    expect(screen.getByText("Unit tests")).toBeInTheDocument();
    expect(screen.getByText("E2E tests")).toBeInTheDocument();
    expect(screen.getByText("Lint")).toBeInTheDocument();
    expect(screen.getAllByText("Failed").length).toBeGreaterThan(0);
    expect(screen.getAllByText("Pending").length).toBeGreaterThan(0);
    expect(screen.getAllByText("Passed").length).toBeGreaterThan(0);
  });

  it("shows failed commit-status checks in the PR details card when no test-category counter is present", async () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          failing_test_count: 0,
          checks: [
            {
              name: "ci/circleci: frontend_lint_format_license",
              category: "lint",
              status: "failed",
              provider: "circleci",
              details_url: "https://circleci.com/gh/acme/widgets/123",
              summary: "Your tests failed on CircleCI",
            },
            { name: "github-actions / unit", category: "test", status: "passed", details_url: "https://github.com/acme/widgets/actions/runs/456" },
          ],
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const user = userEvent.setup();
    await user.hover(screen.getByText("1/2 failed"));

    expect(await screen.findByText("CI jobs")).toBeInTheDocument();
    expect(screen.getByText("ci/circleci: frontend_lint_format_license")).toBeInTheDocument();
    expect(screen.getByText("github-actions / unit")).toBeInTheDocument();
    expect(screen.getAllByText("Failed").length).toBeGreaterThan(0);
    expect(screen.getAllByText("Passed").length).toBeGreaterThan(0);
  });

  it("renders each hover-card check as an external link when details URLs are available", async () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          failing_test_count: 2,
          checks: [
            { name: "Unit tests", category: "test", status: "failed", details_url: "https://ci.example.com/unit-tests" },
            { name: "E2E tests", category: "test", status: "failed", details_url: "https://ci.example.com/e2e-tests" },
          ],
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const user = userEvent.setup();
    await user.hover(screen.getByText("2/2 failed"));

    const unitLink = await screen.findByRole("link", { name: /Unit tests/i });
    const e2eLink = screen.getByRole("link", { name: /E2E tests/i });

    expect(unitLink).toHaveAttribute("href", "https://ci.example.com/unit-tests");
    expect(unitLink).toHaveAttribute("target", "_blank");
    expect(unitLink).toHaveAttribute("rel", expect.stringContaining("noopener"));
    expect(e2eLink).toHaveAttribute("href", "https://ci.example.com/e2e-tests");
    expect(e2eLink).toHaveAttribute("target", "_blank");
    expect(e2eLink).toHaveAttribute("rel", expect.stringContaining("noreferrer"));
  });

  it("shows failed-over-total summary and normalizes missing legacy statuses to pending", async () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          failing_test_count: 1,
          checks: [
            { name: "Unit tests", category: "test", status: "failed" },
            { name: "E2E tests", category: "test", status: "pending" },
            { name: "Legacy check", category: "lint" } as unknown as NonNullable<PullRequestHealthResponse["checks"]>[number],
          ],
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    const user = userEvent.setup();
    await user.hover(screen.getByText("1/3 failed"));

    expect(await screen.findByText("CI jobs")).toBeInTheDocument();
    expect(screen.getByText("Legacy check")).toBeInTheDocument();
    expect(screen.getAllByText("Pending").length).toBeGreaterThanOrEqual(2);
  });

  it.each([
    { name: "shows repair actions when the pull request can be repaired", canRepair: true },
    { name: "hides repair actions for a pull request the repair cannot target", canRepair: false },
  ])("$name", ({ canRepair }) => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          has_conflicts: true,
          can_resolve_conflicts: true,
          checks_confirmed: true,
          checks: [{ name: "backend", category: "unknown", status: "failed" }],
          summary: "PR #42 has merge conflicts and a failing CI check.",
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        canRepair={canRepair}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    for (const label of ["Fix tests", "Resolve conflicts"]) {
      if (canRepair) {
        expect(screen.getByRole("button", { name: label })).toBeInTheDocument();
      } else {
        expect(screen.queryByRole("button", { name: label })).not.toBeInTheDocument();
      }
    }
  });

  it("does not render a separate conflicts badge when the summary already covers merge conflicts", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          has_conflicts: true,
          can_resolve_conflicts: true,
          summary: "PR #42 is blocked by merge conflicts.",
        }}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
      />,
    );

    expect(screen.getByText("Blocked by merge conflicts.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Resolve conflicts" })).toBeInTheDocument();
    expect(screen.queryByText(/^conflicts$/)).toBeNull();
  });

  it("renders a Push changes button when pushChanges is provided and triggers onClick", async () => {
    const onClick = vi.fn();
    renderWithProviders(
      <PRHealthBanner
        health={baseHealth}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        pushChanges={{
          label: "Push changes",
          disabled: false,
          spinning: false,
          showError: false,
          onClick,
        }}
      />,
    );

    const button = screen.getByRole("button", { name: "Push changes" });
    expect(button).toBeEnabled();
    await userEvent.click(button);
    expect(onClick).toHaveBeenCalledTimes(1);
  });

  it("disables the Push changes button while another action is pending", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          can_resolve_conflicts: true,
        }}
        pendingAction="resolve_conflicts"
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        pushChanges={{
          label: "Push changes",
          disabled: false,
          spinning: false,
          showError: false,
          onClick: vi.fn(),
        }}
      />,
    );

    expect(screen.getByRole("button", { name: "Push changes" })).toBeDisabled();
  });

  it("renders the Push changes button in spinning/Pushing state and disables it", () => {
    renderWithProviders(
      <PRHealthBanner
        health={baseHealth}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        pushChanges={{
          label: "Pushing…",
          disabled: true,
          spinning: true,
          showError: false,
          onClick: vi.fn(),
          title: "Pushing changes to the PR branch",
        }}
      />,
    );

    const button = screen.getByRole("button", { name: /Pushing/ });
    expect(button).toBeDisabled();
    expect(button).toHaveAttribute("title", "Pushing changes to the PR branch");
  });

  it("replaces Fix tests with a running state and open-session action for an active fix-tests repair on another session", () => {
    const onOpenRepairSession = vi.fn();

    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          can_fix_tests: true,
          can_merge: true,
          active_repairs: [{
            action_type: "fix_tests",
            session_id: "session-repair-123",
            session_status: "running",
            health_version: 2,
          }],
        }}
        currentSessionId="session-current"
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onOpenRepairSession={onOpenRepairSession}
      />,
    );

    expect(screen.getByText("Fix tests running")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Fix tests" })).toBeNull();
    expect(screen.getByRole("button", { name: /^Merge$/ })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Open repair session" })).toBeInTheDocument();
  });

  it("opens an active repair running in another thread of the current session", async () => {
    const onOpenRepairSession = vi.fn();
    const user = userEvent.setup();

    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          can_fix_tests: true,
          can_merge: true,
          active_repairs: [{
            action_type: "fix_tests",
            session_id: "session-current",
            thread_id: "thread-repair",
            session_status: "running",
            health_version: 2,
          }],
        }}
        currentSessionId="session-current"
        currentThreadId="thread-main"
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onOpenRepairSession={onOpenRepairSession}
      />,
    );

    await user.click(screen.getByRole("button", { name: "Open repair session" }));

    expect(onOpenRepairSession).toHaveBeenCalledWith("session-current", "thread-repair");
  });

  it("shows a stop action for an automatic repair and calls it with repair identity", async () => {
    const onStopAutoRepair = vi.fn();
    const user = userEvent.setup();

    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          can_fix_tests: true,
          active_repairs: [{
            action_type: "fix_tests",
            session_id: "session-current",
            thread_id: "thread-repair",
            session_status: "running",
            health_version: 2,
            auto_attempt: true,
          }],
        }}
        currentSessionId="session-current"
        currentThreadId="thread-main"
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onStopAutoRepair={onStopAutoRepair}
      />,
    );

    expect(screen.getByText("Fixing tests automatically...")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Stop auto-repair for this PR" }));

    expect(onStopAutoRepair).toHaveBeenCalledWith("session-current", "thread-repair");
  });

  it("does not show a stop action for a manual repair", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          can_fix_tests: true,
          active_repairs: [{
            action_type: "fix_tests",
            session_id: "session-current",
            thread_id: "thread-repair",
            session_status: "running",
            health_version: 2,
            auto_attempt: false,
          }],
        }}
        currentSessionId="session-current"
        currentThreadId="thread-main"
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onStopAutoRepair={vi.fn()}
      />,
    );

    expect(screen.getByText("Fix tests running")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Stop auto-repair for this PR" })).toBeNull();
  });

  it("does not show Open repair session when currentThreadId is null and repair is in the same session", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          can_fix_tests: true,
          can_merge: true,
          active_repairs: [{
            action_type: "fix_tests",
            session_id: "session-current",
            thread_id: "thread-repair",
            session_status: "running",
            health_version: 2,
          }],
        }}
        currentSessionId="session-current"
        currentThreadId={null}
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onOpenRepairSession={vi.fn()}
      />,
    );

    expect(screen.getByText("Fix tests running")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Open repair session" })).toBeNull();
  });

  it("suppresses both repair CTAs when resolve conflicts is already running for the current PR state", () => {
    renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          can_resolve_conflicts: true,
          can_fix_tests: true,
          active_repairs: [{
            action_type: "resolve_conflicts",
            session_id: "session-current",
            session_status: "running",
            health_version: 2,
          }],
        }}
        currentSessionId="session-current"
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onOpenRepairSession={vi.fn()}
      />,
    );

    expect(screen.getByText("Resolve conflicts running")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Resolve conflicts" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Fix tests" })).toBeNull();
    expect(screen.getByRole("button", { name: /^Merge$/ })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Open repair session" })).toBeNull();
    expect(screen.queryByText("Resolve conflicts first. CI may need to rerun afterward.")).toBeNull();
  });

  it("treats an active repair as non-healthy even when the repair action booleans are suppressed", () => {
    const { container } = renderWithProviders(
      <PRHealthBanner
        health={{
          ...baseHealth,
          needs_agent_action: true,
          summary: "PR #42 has an active repair session.",
          active_repairs: [{
            action_type: "fix_tests",
            session_id: "session-current",
            session_status: "running",
            health_version: 2,
          }],
        }}
        currentSessionId="session-current"
        pendingAction={null}
        repairError={null}
        mergeAuthRequired={false}
        onFixTests={vi.fn()}
        onResolveConflicts={vi.fn()}
        onMerge={vi.fn()}
        onOpenRepairSession={vi.fn()}
      />,
    );

    expect(container.querySelector("svg.lucide-git-pull-request")).toBeInTheDocument();
    expect(container.querySelector("svg.lucide-check-circle-2")).toBeNull();
  });
});

describe("compactPRHealthSummary", () => {
  it.each([
    ["PR #42 is mergeable and all required test checks are passing.", "Mergeable and all required test checks are passing."],
    ["PR #42 has merge conflicts.", "Merge conflicts."],
    ["PR #42 is blocked by conflicts and 2 failing test jobs.", "Blocked by conflicts and 2 failing test jobs."],
    // Only a standalone "is"/"has" is dropped, not a word that starts with one.
    ["PR #42 issues remain.", "Issues remain."],
  ])("drops the redundant entity prefix from %j", (summary, expected) => {
    expect(compactPRHealthSummary(summary, 42)).toBe(expected);
  });

  it.each([
    ["Draft PR #42 is stale.", "a summary that does not lead with the entity"],
    ["PR #7 is healthy.", "a summary about a different pull request"],
    ["", "an empty summary"],
  ])("leaves %j untouched for %s", (summary) => {
    expect(compactPRHealthSummary(summary, 42)).toBe(summary);
  });
});
