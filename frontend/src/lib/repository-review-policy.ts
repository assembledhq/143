import type { CodeReviewPolicyConfig, CodeReviewPolicyEditSource, RepositoryPolicyPatch, RepositoryReviewPolicy } from "./types";

export function repositoryReviewPolicyHref(repositoryID: string) {
  return `/code-reviews?tab=policy&policy_repository_id=${encodeURIComponent(repositoryID)}`;
}

type FieldEditSource = Exclude<CodeReviewPolicyEditSource, "mixed">;

export interface RepositoryPolicyDraft extends Omit<RepositoryPolicyPatch, "source"> {
  fieldSources: Record<string, FieldEditSource>;
}

export interface RepositoryPolicyDraftState {
  patch?: RepositoryPolicyDraft;
  error?: Error;
  pending?: boolean;
}

type FieldKind = "boolean" | "number" | "outcome" | "prompt" | "list" | "requirements" | "reviewers" | "orchestrator";

interface PolicyField {
  key: string;
  label: string;
  kind: FieldKind;
}

function field(key: string, label: string, kind: FieldKind): PolicyField {
  return { key, label, kind };
}

export const policyFieldGroups = [
  {
    title: "Review behavior",
    fields: [
      field("enabled", "Code reviews enabled", "boolean"),
      field("approval_mode", "Review outcome", "outcome"),
      field("automated_approval_policy", "Auto-approval guidance", "prompt"),
      field("review_instructions", "Additional review instructions", "prompt"),
      field("inline_comment_limit", "Inline comment limit", "number"),
    ],
  },
  {
    title: "Safeguards",
    fields: [
      field("risk_policy.max_files_changed", "Maximum files changed", "number"),
      field("risk_policy.max_additions", "Maximum added lines", "number"),
      field("risk_policy.max_deletions", "Maximum deleted lines", "number"),
      field("risk_policy.semantic_dedupe_cooldown_seconds", "Dispute cooldown (seconds)", "number"),
      field("risk_policy.stop_after_deterministic_failure", "Stop after a deterministic failure", "boolean"),
      field("risk_policy.require_passing_checks", "Require passing checks", "boolean"),
      field("risk_policy.required_checks", "Required checks", "list"),
      field("risk_policy.require_up_to_date", "Require an up-to-date branch", "boolean"),
      field("risk_policy.exclude_sensitive_paths", "Exclude sensitive paths", "boolean"),
      field("risk_policy.sensitive_paths", "Sensitive paths", "list"),
      field("risk_policy.allowed_path_patterns", "Allowed path patterns", "list"),
      field("risk_policy.blocked_path_patterns", "Blocked path patterns", "list"),
      field("risk_policy.allow_forks", "Allow pull requests from forks", "boolean"),
      field("risk_policy.allow_size_limit_override", "Allow explicit size-limit overrides", "boolean"),
      field("risk_policy.eligible_authors", "Eligible GitHub authors", "list"),
      field("risk_policy.eligible_author_teams", "Eligible GitHub teams", "list"),
    ],
  },
  {
    title: "PR description checks",
    fields: [field("description_policy.requirements", "Description requirements", "requirements")],
  },
  {
    title: "Reviewers and orchestrator",
    fields: [
      field("agent_roster.reviewer_candidates", "Ranked reviewer candidates", "reviewers"),
      field("agent_roster.reviewer_count", "Reviewer count", "number"),
      field("agent_roster.require_reviewer_quorum", "Reviewer quorum", "number"),
      field("agent_roster.disagreement_blocks", "Require agreement for approval", "boolean"),
      field("agent_roster.timeout_seconds", "Reviewer timeout (seconds)", "number"),
      field("agent_roster.orchestrator_choice", "Orchestrator", "orchestrator"),
    ],
  },
  {
    title: "Scheduling and continuation",
    fields: [
      field("scheduling_policy.automatic_re_review", "Automatically re-review changed PRs", "boolean"),
      field("scheduling_policy.quiet_period_seconds", "Wait after changes (seconds)", "number"),
      field("scheduling_policy.minimum_interval_seconds", "Minimum interval between reviews (seconds)", "number"),
      field("continuation_policy.enabled", "Allow evidence re-checks", "boolean"),
      field("continuation_policy.automatic_evidence_rechecks", "Automatically re-check new evidence", "boolean"),
    ],
  },
];

export const policyFields = policyFieldGroups.flatMap(({ fields }) => fields);
export function policyFieldLabel(key: string): string {
  return policyFields.find((candidate) => candidate.key === key)?.label ?? key;
}

export interface PolicyAgentChoice {
  agent_type: string;
  model: string | null;
  reasoning_effort: string;
}

export function policyValue(config: CodeReviewPolicyConfig, field: PolicyField): unknown {
  const roster = config.agent_roster;
  if (field.kind === "orchestrator") {
    return { agent_type: roster.orchestrator, model: roster.orchestrator_model ?? null, reasoning_effort: roster.reasoning_effort ?? "high" };
  }
  if (field.kind === "reviewers") {
    return roster.reviewers.map((agent_type, index): PolicyAgentChoice => ({
      agent_type,
      model: roster.reviewer_models?.[index] ?? null,
      reasoning_effort: roster.reviewer_reasoning_efforts?.[index] ?? roster.reasoning_effort ?? "high",
    }));
  }
  if (field.key === "agent_roster.reviewer_count") return roster.reviewer_count || roster.reviewers.length;

  const [group, name] = field.key.split(".");
  const object = config as unknown as Record<string, unknown>;
  const value = name ? (object[group] as Record<string, unknown> | undefined)?.[name] : object[group];
  if (field.kind === "boolean") return value ?? (group === "scheduling_policy");
  if (field.kind === "list") return value ?? [];
  if (field.key === "scheduling_policy.quiet_period_seconds") return value ?? 60;
  if (field.key === "scheduling_policy.minimum_interval_seconds") return value ?? 0;
  return value;
}

export function effectivePolicyValue(policy: RepositoryReviewPolicy, draft: RepositoryPolicyPatch | undefined, field: PolicyField): unknown {
  if (draft && Object.hasOwn(draft.set, field.key)) return draft.set[field.key];
  return policyValue(draft?.inherit.includes(field.key) ? policy.organization_config : policy.config, field);
}

export function isPolicyFieldCustomized(policy: RepositoryReviewPolicy, draft: RepositoryPolicyPatch | undefined, key: string): boolean {
  if (draft?.inherit.includes(key)) return false;
  return Boolean(draft && Object.hasOwn(draft.set, key)) || (policy.overridden_keys ?? []).includes(key);
}

export function updatePolicyDraft(
  policy: Pick<RepositoryReviewPolicy, "revision" | "overridden_keys">,
  draft: RepositoryPolicyDraft | undefined,
  key: string,
  operation: { type: "set"; value: unknown; source?: FieldEditSource } | { type: "inherit" },
): RepositoryPolicyDraft {
  const set = { ...draft?.set };
  const fieldSources = { ...draft?.fieldSources };
  const inherit = (draft?.inherit ?? []).filter((item) => item !== key);
  if (operation.type === "set") {
    set[key] = operation.value;
    fieldSources[key] = operation.source ?? "manual";
  } else {
    delete set[key];
    delete fieldSources[key];
    if ((policy.overridden_keys ?? []).includes(key)) {
      inherit.push(key);
      fieldSources[key] = "manual";
    }
  }
  return { expected_revision: draft?.expected_revision ?? policy.revision, set, inherit, fieldSources };
}

export function repositoryPolicyPatch({ expected_revision, set, inherit, fieldSources }: RepositoryPolicyDraft): RepositoryPolicyPatch {
  const sources = new Set(Object.values(fieldSources));
  const source = sources.size > 1 ? "mixed" : sources.values().next().value;
  return { expected_revision, set, inherit, source: source === "manual" ? undefined : source };
}

export function policyDependencies(policy: RepositoryReviewPolicy, draft: RepositoryPolicyPatch | undefined) {
  const value = (key: string) => effectivePolicyValue(policy, draft, policyFields.find((field) => field.key === key)!);
  const candidates = value("agent_roster.reviewer_candidates") as PolicyAgentChoice[];
  const configuredCount = value("agent_roster.reviewer_count") as number;
  const pinnedCount = isPolicyFieldCustomized(policy, draft, "agent_roster.reviewer_count");
  const count = pinnedCount || policy.organization_config.agent_roster.reviewer_count ? configuredCount : candidates.length;
  const quorum = value("agent_roster.require_reviewer_quorum") as number;
  return {
    count: Math.min(count, candidates.length),
    reduceCount: count > candidates.length,
    reduceQuorum: quorum > Math.min(count, candidates.length),
    missingGuidance: value("approval_mode") === "approve_acceptable" && !String(value("automated_approval_policy") ?? "").trim(),
  };
}


export function policyInheritanceConflictDetails(details: unknown, repositoryName: (id: string) => string | undefined) {
  if (!details || typeof details !== "object" || !("repositories" in details) || !Array.isArray(details.repositories)) return "";
  const affected = new Map<string, Set<string>>();
  for (const item of details.repositories as unknown[]) {
    if (!item || typeof item !== "object" || !("repository_id" in item) || typeof item.repository_id !== "string") continue;
    const fields = affected.get(item.repository_id) ?? new Set<string>();
    if ("field" in item && typeof item.field === "string") fields.add(policyFieldLabel(item.field));
    affected.set(item.repository_id, fields);
  }
  return [...affected].map(([id, fields]) => {
    const name = repositoryName(id) ?? "Repository name unavailable";
    return fields.size ? `${name} (${[...fields].join(", ")})` : name;
  }).join(", ");
}
