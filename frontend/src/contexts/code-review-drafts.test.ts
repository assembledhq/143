import { renderHook } from "@testing-library/react";
import { assert, expect, it } from "vitest";
import { ApiError } from "@/lib/api";
import { policyPatchFor, trackPolicyDraft } from "@/lib/code-review-autosave";
import type { CodeReviewPolicyConfig } from "@/lib/types";
import { useCodeReviewDraftSession } from "./code-review-drafts";

const policy: CodeReviewPolicyConfig = {
  enabled: true, approval_mode: "comment_only", review_instructions: "", automated_approval_policy: "",
  description_policy: { requirements: [] },
  risk_policy: {
    max_files_changed: 10, max_additions: 500, max_deletions: 500, semantic_dedupe_cooldown_seconds: 60,
    stop_after_deterministic_failure: false, require_passing_checks: true, exclude_sensitive_paths: true,
    require_up_to_date: true, allow_forks: false,
  },
  agent_roster: {
    reviewers: ["codex"], orchestrator: "codex", disagreement_blocks: true, require_reviewer_quorum: 1,
    timeout_seconds: 300,
  },
  inline_comment_limit: 5,
};

it.each(["older first", "newer first"])("keeps only unresolved retry fields when saves settle %s", (order) => {
  const { result } = renderHook(() => useCodeReviewDraftSession("user-a", false));
  const drafts = result.current;
  const earlier = trackPolicyDraft(policy, { ...policy, review_instructions: "Earlier instructions", inline_comment_limit: 8 });
  const later = trackPolicyDraft(policy, { ...policy, review_instructions: "Newer instructions" });
  const error = new ApiError("CODE_REVIEW_POLICY_WRITE_UNAVAILABLE", "Try again");
  const failEarlier = () => drafts.settleOrganization("org-a", earlier, error);
  const saveLater = () => drafts.settleOrganization("org-a", later);
  for (const settle of order === "older first" ? [failEarlier, saveLater] : [saveLater, failEarlier]) settle();

  const pending = drafts.organization.read("org-a");
  assert.isDefined(pending);
  expect(pending.error).toBe(error);
  expect(policyPatchFor(pending.draft)).toEqual({ inline_comment_limit: 8 });
  expect(drafts.organizationByConfig.get(pending.draft)).toBe("org-a");
  expect(drafts.organization.read("org-b")).toBeUndefined();
});
