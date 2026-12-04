export interface Organization {
  id: string;
  name: string;
  settings: Record<string, unknown>;
  created_at: string;
  updated_at: string;
}

export interface MembershipSummary {
  org_id: string;
  org_name: string;
  role: string;
}

export interface MembershipsResponse {
  active_org_id: string;
  active_role: string;
  memberships: MembershipSummary[];
}

export interface ClaimInvitationResponse {
  org_id: string;
  role: string;
}

export interface OrganizationCreated {
  id: string;
  name: string;
  role: string;
  created_at: string;
}

export interface User {
  id: string;
  org_id: string;
  email: string;
  name: string;
  role: string;
  github_id?: number;
  github_login?: string;
  captured_github_org_login?: string;
  avatar_url?: string;
  google_id?: string;
  // Whether the account's current email is attested (OAuth provider claim,
  // verification link, or emailed-invite claim). Gates the "verify your
  // email" prompt and email-domain auto-join.
  email_verified?: boolean;
  settings?: UserSettings;
  created_at: string;
}

export type ExternalIdentityProvider = "slack" | "linear";
export type ExternalUserLinkSource = "self_linked" | "admin_linked" | "email_match" | "directory";

export interface ExternalUserLink {
  id: string;
  org_id: string;
  provider: ExternalIdentityProvider;
  provider_workspace_id: string;
  provider_user_id: string;
  user_id: string;
  source: ExternalUserLinkSource;
  status: "active" | "revoked";
  confidence: number;
  external_email?: string;
  external_handle?: string;
  external_display_name?: string;
  linked_by_user_id?: string;
  created_at: string;
  revoked_at?: string;
}

export interface ExternalUserLinkSuggestion {
  id: string;
  org_id: string;
  provider: ExternalIdentityProvider;
  provider_workspace_id: string;
  provider_user_id: string;
  suggested_user_id: string;
  reason: string;
  confidence: number;
  external_email?: string;
  external_handle?: string;
  external_display_name?: string;
  last_seen_at: string;
}

export interface ExternalUserObservation {
  id: string; org_id: string; provider: ExternalIdentityProvider;
  provider_workspace_id: string; provider_user_id: string;
  external_email?: string; external_handle?: string; external_display_name?: string;
  last_seen_at: string;
}

export interface UserSettings {
  coding_agent_model_default?: string;
  coding_agent_reasoning_defaults?: Partial<
    Record<"codex" | "claude_code", "" | "low" | "medium" | "high" | "xhigh" | "max">
  >;
  diff_viewer_full_screen?: boolean;
  manual_session_planes_hidden?: boolean;
  automatic_pr_follow_through?: AutomaticPRFollowThroughUserSettings;
  session_activity_detail?: SessionActivityDetail;
}

export type SessionActivityDetail = "compact" | "detailed";

export interface ApplicationConfig {
  session_activity_capsules_enabled: boolean;
  revision: string;
  updated_at: string;
}

export type AutomaticFollowThroughPreference = "inherit" | "on" | "off";

export interface AutomaticPRFollowThroughUserSettings {
  create_pr_when_agent_ready?: AutomaticFollowThroughPreference;
  review_before_pr?: AutomaticFollowThroughPreference;
  resolve_conflicts_when_idle?: AutomaticFollowThroughPreference;
  fix_tests_when_idle?: AutomaticFollowThroughPreference;
  respond_to_pr_feedback?: AutomaticFollowThroughPreference;
}

// PATCH /api/v1/auth/me/settings is an RFC 7386 JSON merge patch: omitted
// fields keep their stored value, null clears a field, and nested objects
// merge per key. Send only the fields being changed — never a full settings
// document rebuilt from the query cache, which would clobber concurrent
// edits from other tabs.
export interface UserSettingsUpdateRequest {
  coding_agent_model_default?: string | null;
  coding_agent_reasoning_defaults?: Partial<
    Record<
      "codex" | "claude_code",
      "low" | "medium" | "high" | "xhigh" | "max" | null
    >
  > | null;
  diff_viewer_full_screen?: boolean | null;
  manual_session_planes_hidden?: boolean | null;
  automatic_pr_follow_through?: Partial<Record<keyof AutomaticPRFollowThroughUserSettings, AutomaticFollowThroughPreference | null>> | null;
  session_activity_detail?: SessionActivityDetail | null;
}

export type CodeReviewApprovalMode = "comment_only" | "approve_acceptable";
export type CodeReviewPolicyEditSource = "manual" | "example" | "reset" | "mixed";
export interface CodeReviewPolicyAnalyticsEvent {
  event: "code_review_policy_viewed" | "code_review_prompt_edited" | "code_review_prompt_example_previewed" | "code_review_prompt_example_applied" | "code_review_advanced_opened" | "code_review_policy_enabled" | "code_review_approval_mode_changed" | "code_review_github_setup_completed" | "code_review_github_setup_failed";
  scope?: "organization" | "repository";
  source?: CodeReviewPolicyEditSource;
  example_key?: string;
  character_bucket?: string;
  subsection?: string;
  configured?: boolean;
}
export type CodeReviewSessionStatus = "queued" | "running" | "completed" | "failed" | "stale" | "cancelled";
export type CodeReviewActivityStatus = "current" | "completed" | "in_progress" | "failed" | "superseded" | "all";
export type CodeReviewDecision = "approved" | "comment_only" | "needs_human_review" | "blocked";
export type CodeReviewListOutcome = "automatically_approved" | "completed_not_approved";
export type CodeReviewDescriptionApplicabilityKind =
  | "all"
  | "nontrivial"
  | "paths";
export type CodeReviewDescriptionEvidenceKind = "general" | "visual";

export interface CodeReviewDescriptionApplicability {
  kind?: CodeReviewDescriptionApplicabilityKind;
  min_files_changed?: number;
  min_lines_changed?: number;
  path_patterns?: string[];
}

export interface CodeReviewDescriptionRequirement {
  key: string;
  title: string;
  prompt: string;
  required: boolean;
  evidence_kind?: CodeReviewDescriptionEvidenceKind;
  applicability?: string;
  applies_when?: CodeReviewDescriptionApplicability;
}

export interface CodeReviewPolicyConfig {
  scheduling_policy?: { automatic_re_review?: boolean; quiet_period_seconds?: number; minimum_interval_seconds?: number };
  continuation_policy?: { enabled: boolean; automatic_evidence_rechecks: boolean };
  enabled: boolean;
  approval_mode: CodeReviewApprovalMode;
  review_instructions: string;
  automated_approval_policy: string;
  description_policy: {
    requirements: CodeReviewDescriptionRequirement[];
  };
  risk_policy: {
    max_files_changed: number;
    max_additions: number;
    max_deletions: number;
    semantic_dedupe_cooldown_seconds: number;
    stop_after_deterministic_failure: boolean;
    require_passing_checks: boolean;
    exclude_sensitive_paths: boolean;
    sensitive_paths?: string[];
    allowed_path_patterns?: string[];
    blocked_path_patterns?: string[];
    require_up_to_date: boolean;
    allow_forks: boolean;
    allow_size_limit_override?: boolean;
    eligible_authors?: string[];
    eligible_author_teams?: string[];
    required_checks?: string[];
  };
  agent_roster: {
    reviewers: string[];
    reviewer_count?: number;
    orchestrator: string;
    reviewer_models?: string[];
    reviewer_reasoning_efforts?: ("low" | "medium" | "high" | "xhigh" | "max")[];
    orchestrator_model?: string;
    reasoning_effort?: "low" | "medium" | "high" | "xhigh" | "max";
    disagreement_blocks: boolean;
    require_reviewer_quorum: number;
    timeout_seconds: number;
  };
  inline_comment_limit: number;
}

export interface CodeReviewPolicyRecord extends CodeReviewPolicyConfig {
  id: string;
  org_id: string;
  repository_id?: string;
  active: boolean;
  version: number;
  created_by_user_id?: string;
  created_at: string;
}

export interface CodeReviewResolvedPolicy {
  org_id?: string;
  capabilities?: CodeReviewPolicyCapabilities;
  config: CodeReviewPolicyConfig;
  source: "default" | "organization" | "repository" | string;
  policy?: CodeReviewPolicyRecord;
}

export interface CodeReviewPolicyCapabilities {
  scheduling?: boolean;
  conditional_recheck?: boolean;
  automatic_evidence_recheck?: boolean;
  review_history?: boolean;
  repository_policy_writes?: boolean;
  repository_policy_history?: boolean;
}

export interface RepositoryPolicyRevision {
  organization_version: number;
  repository_version: number;
}

export interface RepositoryReviewPolicy {
  repository_id: string;
  config: CodeReviewPolicyConfig;
  organization_config: CodeReviewPolicyConfig;
  overridden_keys: string[];
  revision: RepositoryPolicyRevision;
  effective_policy_id: string | null;
  effective_policy_version: number | null;
  capabilities: CodeReviewPolicyCapabilities;
}

export interface RepositoryPolicyPatch {
  expected_revision: RepositoryPolicyRevision;
  set: Record<string, unknown>;
  inherit: string[];
  source?: CodeReviewPolicyEditSource;
}

export interface RepositoryPolicyVersion extends CodeReviewPolicyRecord {
  repository_change_kind: "edit" | "restore" | "reset" | "organization_update";
  base_org_policy_id: string;
  base_org_version: number;
  changed_keys: string[];
}

export interface RepositoryPolicyComparison {
  newer: RepositoryPolicyVersion;
  older: RepositoryPolicyVersion;
  changes: CodeReviewPolicyFieldChange[];
}

export interface ReviewPolicySnapshot {
  available: boolean;
  policy_id?: string;
  scope?: "repository" | "organization";
  version?: number;
  config?: CodeReviewPolicyConfig;
}

export type CodeReviewPolicyChangeKind = "value" | "text" | "list";

export interface CodeReviewPolicyChangedField {
  path: string;
  label: string;
  kind: CodeReviewPolicyChangeKind;
}

export interface CodeReviewPolicyFieldChange extends CodeReviewPolicyChangedField {
  before: unknown;
  after: unknown;
  before_overridden?: boolean;
  after_overridden?: boolean;
}

export interface CodeReviewPolicyVersionAudit {
  id: number;
  actor_type: AuditActorType;
  actor_id: string;
  actor_name?: string;
  user_id?: string;
  source?: string;
  reason?: string;
  tool_name?: string;
  request_id?: string;
  ip_address?: string;
  user_agent?: string;
  session_id?: string;
  created_at: string;
}

export interface CodeReviewPolicyVersionSummary {
  id: string;
  version: number;
  active: boolean;
  created_by_user_id?: string;
  created_at: string;
  previous_policy_id?: string;
  previous_policy_version?: number;
  summary: string;
  changed_fields: CodeReviewPolicyChangedField[];
  audit?: CodeReviewPolicyVersionAudit;
}

export interface CodeReviewPolicyComparison {
  newer: CodeReviewPolicyVersionSummary;
  older: CodeReviewPolicyVersionSummary;
  changes: CodeReviewPolicyFieldChange[];
}

export interface CodeReviewPolicyRestoreResult {
  policy: CodeReviewPolicyRecord;
  restored_from: CodeReviewPolicyRecord;
}

export type CodeReviewGitHubTriggerStatus =
  | "unconfigured"
  | "ready"
  | "auth_required"
  | "permission_required"
  | "disconnected"
  | "error";

export interface CodeReviewGitHubTriggerSetting {
  id: string;
  org_id: string;
  repository_id: string;
  installation_id: number;
  active: boolean;
  version: number;
  team_slug: string;
  team_name: string;
  team_id: number;
  repo_permission: "pull";
  created_by_user_id?: string;
  created_at: string;
}

export interface CodeReviewGitHubTriggerResponse {
  status: CodeReviewGitHubTriggerStatus;
  repository_id: string;
  repository_full_name?: string;
  repository_status: "active" | "paused" | "disconnected";
  github_org?: string;
  team_slug: string;
  team_name: string;
  team_reviewer?: string;
  repo_permission: "pull";
  trigger?: CodeReviewGitHubTriggerSetting;
  message?: string;
}

export interface CodeReviewPromptExampleOption {
  key: "balanced" | "security_focused" | "minimal";
  title: string;
  description: string;
  instructions: string;
}

export interface CodeReviewAutomatedApprovalExampleOption {
  key: "conservative_low_risk" | "documentation_only" | "small_routine_changes";
  title: string;
  description: string;
  policy: string;
}

export interface CodeReviewPromptExamplesResponse {
  review_instructions: CodeReviewPromptExampleOption[];
  automated_approval_policies: CodeReviewAutomatedApprovalExampleOption[];
}

export interface CodeReviewListItem {
  policy_snapshot?: ReviewPolicySnapshot;
  completed_assessment_outcome?: boolean;
  id: string;
  org_id: string;
  session_id: string;
  repository_id: string;
  pull_request_id: string;
  policy_id: string;
  base_sha: string;
  head_sha: string;
  from_fork: boolean;
  trigger_source: string;
  status: CodeReviewSessionStatus;
  phase?: CodeReviewPhase;
  status_code?: CodeReviewStatusCode;
  status_message?: string;
  retry_at?: string;
  last_error_at?: string;
  retryable_failure: boolean;
  retry_eligible: boolean;
  decision?: CodeReviewDecision;
  acceptable?: boolean;
  stale: boolean;
  superseded_by_session_id?: string;
  review_output_key: string;
  prompt_record_key?: string;
  /** @deprecated Compatibility with API instances still draining during rollout. */
  prompt_artifact_key?: string;
  github_review_id?: number;
  github_review_url?: string;
  final_review_body?: string;
  failure_reason?: string;
  risk_reason_details?: CodeReviewRiskReason[];
  completed_at?: string;
  created_at: string;
  session_title?: string;
  repository_name?: string;
  github_repo: string;
  github_pr_number: number;
  github_pr_url: string;
  pull_request_title: string;
  pull_request_author: string;
  current_assessment?: CodeReviewAssessmentSummary | null;
  active_assessment?: CodeReviewAssessmentSummary | null;
  latest_failed_assessment?: CodeReviewAssessmentSummary | null;
}

export type CodeReviewAssessmentScope = "full" | "evidence_only";
export type CodeReviewAssessmentStatus = "reserved" | "running" | "publishing" | "completed" | "superseded" | "failed" | "cancelled";
export interface CodeReviewAssessmentSummary {
  id: string;
  status: CodeReviewAssessmentStatus;
  review_scope: CodeReviewAssessmentScope;
  route_reason: string;
  source_assessment_id?: string | null;
  previous_assessment_id?: string | null;
  conversation_id?: string | null;
  session_id?: string | null;
  decision?: CodeReviewDecision | null;
  risk_reason_details?: CodeReviewRiskReason[];
  head_sha: string;
  publication_state?: string;
  result_origin?: "executed" | "reused" | "evidence_only";
}
export interface CodeReviewAssessmentDetail extends CodeReviewAssessmentSummary {
  repository_id?: string;
  policy_id?: string;
  policy_snapshot?: ReviewPolicySnapshot;
  pull_request_id: string;
  github_repo?: string;
  github_pr_number?: number;
  pull_request_title?: string;
  input_digest?: string;
  created_at?: string;
  completed_at?: string | null;
  failure_detail?: string | null;
  github_review_url?: string | null;
}
export interface CodeReviewEvidenceCitation {
  evidence_id: string;
  quote?: string;
}
export type CodeReviewFindingReassessmentStatus = "retained" | "resolved";
export interface CodeReviewFindingReassessment {
  finding_id: string;
  status: CodeReviewFindingReassessmentStatus;
  reason: string;
  evidence_citations: CodeReviewEvidenceCitation[];
}
export interface CodeReviewRequirementReassessment {
  key: string;
  status: "satisfied" | "missing";
  reason: string;
  evidence_citations: CodeReviewEvidenceCitation[];
}
export interface CodeReviewTextEvidence {
  evidence_id: string;
  surface: string;
  section: string;
  provider_object_id: string;
  source_url: string;
  author_login: string;
  content: string;
  content_digest: string;
}
export interface CodeReviewTextEvidenceSnapshot {
  items: CodeReviewTextEvidence[];
  unclassified_digest: string;
  complete: boolean;
  source_provenance_complete: boolean;
  parse_ambiguous: boolean;
}
export interface CodeReviewAssessmentEvidence {
  assessment: CodeReviewAssessmentDetail;
  source_assessment_id?: string | null;
  agent_results: CodeReviewAgentResult[];
  findings: CodeReviewFinding[];
  source_findings?: CodeReviewFinding[] | null;
  finding_reassessments?: CodeReviewFindingReassessment[] | null;
  requirement_reassessments?: CodeReviewRequirementReassessment[] | null;
  text_evidence?: CodeReviewTextEvidenceSnapshot | null;
  prompt_records: CodeReviewPromptRecord[];
  execution?: { status: string; failure_detail?: string | null; native_context?: boolean | null } | null;
  visual_evidence?: CodeReviewVisualEvidenceSnapshot | null;
  cited_visual_evidence_ids?: string[];
}
export interface CodeReviewRequestResponse {
  request_id: string;
  session_id?: string | null;
  disposition: "queued" | "joined" | "reused" | "cancelled";
  schedule?: CodeReviewSchedule | null;
  assessment_id?: string | null;
  source_assessment_id?: string | null;
}

export interface CodeReviewRiskReason {
  code: string;
  actual?: number;
  limit?: number;
  subject?: string;
}

export interface CodeReviewStats {
  reviews_completed: number;
  automatically_approved: number;
  needs_human_review: number;
  median_turnaround_seconds: number | null;
}

export interface CodeReviewAnalyticsSummary {
  prs_reviewed: number;
  prs_with_completed_round: number;
  approved_by_143: number;
  not_approved: number;
  approved_first_round: number;
  median_rounds_to_approval: number | null;
  average_rounds_to_approval: number | null;
  p95_rounds_to_approval: number | null;
  needs_human_review: number;
  comment_only: number;
  blocked: number;
  approval_not_posted: number;
  prs_with_failed_attempt: number;
  prs_with_stale_attempt: number;
  prs_with_change_breakdown: number;
  median_additions: number | null;
  median_deletions: number | null;
  prs_with_findings: number;
  prs_with_blocking_findings: number;
  total_findings: number;
}

export interface CodeReviewAuthorAnalytics {
  author: string;
  prs_reviewed: number;
  approved_by_143: number;
  not_approved: number;
  approved_first_round: number;
  median_rounds_to_approval: number | null;
  median_additions: number | null;
  median_deletions: number | null;
}

export interface CodeReviewNonApprovalReasonAnalytics {
  code: string;
  prs: number;
}

export interface CodeReviewAnalyticsTrendBucket {
  start: string;
  end: string;
  prs_reviewed: number;
  approved_by_143: number;
  median_rounds_to_approval: number | null;
  average_rounds_to_approval: number | null;
  p95_rounds_to_approval: number | null;
  partial: boolean;
  overflow_prs: number;
}

export interface CodeReviewAnalyticsTrendPoint {
  index: number;
  current: CodeReviewAnalyticsTrendBucket;
  previous: CodeReviewAnalyticsTrendBucket | null;
  unequal_exposure: boolean;
}

export type CodeReviewAnalyticsTrend = {
  status: "available";
  mode: "finite" | "all_time";
  generated_at: string;
  bucket_width_seconds: number;
  current_window: { start: string; end: string; observed_end: string } | null;
  previous_window: { start: string; end: string; compared_end: string } | null;
  observed_end_advanced_by_data: boolean;
  overflow_prs: number;
  latest_included_first_requested_at: string | null;
  points: CodeReviewAnalyticsTrendPoint[];
} | {
  status: "unavailable";
  generated_at: string;
  unavailable_reason: "range_too_large" | "unrepresentable_range" | "inconsistent_geometry";
};

export interface CodeReviewAnalytics {
  summary: CodeReviewAnalyticsSummary;
  trend?: CodeReviewAnalyticsTrend;
  approval_rounds: Array<{
    bucket: "round_1" | "round_2" | "round_3" | "round_4_plus" | "not_yet_approved";
    prs: number;
  }>;
  authors: CodeReviewAuthorAnalytics[];
  non_approval_reasons: CodeReviewNonApprovalReasonAnalytics[];
  comment_requests_total: number;
  comment_requests_by_user: Array<{
    github_login: string;
    requests: number;
  }>;
}

export type CodeReviewPhase =
  | "preparing_workspace"
  | "syncing_github"
  | "waiting_for_github"
  | "reviewing"
  | "synthesizing"
  | "publishing";

export type CodeReviewStatusCode =
  | "github_rate_limited"
  | "github_unavailable"
  | "reviewer_failed"
  | "worker_failed"
  | "review_loop_detected";

export interface CodeReviewRetryResult {
  previous_session_id: string;
  session_id: string;
  metadata_id: string;
  job_id: string;
}

export interface CodeReviewAgentResult {
  id: string;
  org_id: string;
  session_id: string;
  agent_provider: string;
  agent_model?: string;
  role: "reviewer" | "orchestrator";
  status: "queued" | "running" | "completed" | "failed" | "timed_out";
  raw_output?: string;
  structured_result?: unknown;
  created_at: string;
}

export interface CodeReviewFinding {
  id: string;
  org_id: string;
  session_id: string;
  agent_result_id?: string;
  dedupe_key: string;
  severity: "info" | "low" | "medium" | "high" | "critical";
  confidence: "low" | "medium" | "high";
  path?: string;
  start_line?: number;
  end_line?: number;
  summary: string;
  body: string;
  selected_for_inline: boolean;
  github_comment_id?: number;
  created_at: string;
}

export interface CodeReviewPromptRecord {
  id: string;
  org_id: string;
  session_id: string;
  record_key?: string;
  /** @deprecated Compatibility with API instances still draining during rollout. */
  artifact_key?: string;
  role: "reviewer" | "orchestrator" | "description_policy" | string;
  agent_provider?: string;
  content: string;
  metadata?: unknown;
  created_at: string;
}

export type CodeReviewVisualEvidenceSurface = "description" | "issue_comment" | "review_body" | "review_comment";
export type CodeReviewVisualEvidenceStatus = "available" | "unavailable" | "unsupported" | "over_limit";

export interface CodeReviewVisualEvidenceSource {
  source_id: string;
  surface: CodeReviewVisualEvidenceSurface;
  provider_object_id: string;
  source_url: string;
  author_login?: string;
  author_type: "User" | "Mannequin" | "Bot" | "App" | "Organization" | "Unknown";
  author_association?: string;
  created_at?: string;
  updated_at?: string;
  image_index: number;
  image_url: string;
  alt_text?: string;
  context_text?: string;
  untrusted: true;
}

export interface CodeReviewVisualEvidenceItem {
  evidence_id: string;
  source: CodeReviewVisualEvidenceSource;
  original_url: string;
  storage_key?: string;
  stored_url?: string;
  content_sha256?: string;
  content_type?: string;
  byte_size?: number;
  width?: number;
  height?: number;
  status: CodeReviewVisualEvidenceStatus;
  duplicate_of_evidence_id?: string;
  failure_reason?: string;
}

export interface CodeReviewVisualEvidenceSnapshot {
  version: number;
  repository_id: string;
  repository: string;
  pull_request_number: number;
  head_sha: string;
  captured_at: string;
  complete: boolean;
  overflow: boolean;
  omitted_source_count?: number;
  evidence: CodeReviewVisualEvidenceItem[];
}

export interface CodeReviewEvidence {
  agent_results: CodeReviewAgentResult[];
  /** Findings still active in the completed assessment. */
  findings: CodeReviewFinding[];
  /** Immutable original rows retained for audit. */
  source_findings?: CodeReviewFinding[];
  finding_reassessments?: CodeReviewFindingReassessment[];
  current_assessment_id?: string;
  prompt_records?: CodeReviewPromptRecord[];
  /** @deprecated Compatibility with API instances still draining during rollout. */
  prompt_artifacts?: CodeReviewPromptRecord[];
  risk_reason_codes?: string[];
  visual_evidence?: CodeReviewVisualEvidenceSnapshot;
  cited_visual_evidence_ids?: string[];
}

export type CodeReviewDisputeDirection = "should_have_approved" | "should_not_have_approved";
export type CodeReviewDisputeRouting = "reassess" | "policy_signal_only" | "answer_only" | "not_a_dispute" | "review_request";
export type CodeReviewDisputeIntakeStatus = "pending" | "triaged" | "discarded" | "failed";
export type CodeReviewDisputeReassessmentStatus = "not_requested" | "queued" | "running" | "completed" | "deduped" | "failed" | "superseded";
export type CodeReviewDisputeAdjudicationStatus = "pending" | "upheld" | "rejected" | "expired" | "needs_context";

export interface CodeReviewDispute {
  id: string;
  org_id: string;
  session_id: string;
  pull_request_id: string;
  repository_id: string;
  policy_id: string;
  reviewed_head_sha: string;
  decision: CodeReviewDecision;
  direction?: CodeReviewDisputeDirection;
  filed_by_login: string;
  author_association: string;
  author_is_pr_author: boolean;
  repository_visibility: "public" | "private" | "unknown";
  trust_override?: boolean;
  trusted: boolean;
  current_authorization_reason?: string;
  source: "github_comment" | "app_ui" | "api" | "spot_check";
  body: string;
  contested_reason_codes: string[];
  dispute_kind?: string;
  asserts_new_information?: boolean;
  routing?: CodeReviewDisputeRouting;
  intake_status: CodeReviewDisputeIntakeStatus;
  intake_confidence?: number;
  reassessment_session_id?: string;
  reassessment_decision?: CodeReviewDecision;
  reassessment_flipped?: boolean;
  reassessment_status: CodeReviewDisputeReassessmentStatus;
  adjudication_status?: CodeReviewDisputeAdjudicationStatus;
  adjudication_note?: string;
  policy_owner_active_seconds?: number;
  escalated_at?: string;
  queue_signals: Record<string, unknown>;
  queue_priority: number;
  reply_status: "pending" | "not_applicable" | "published" | "failed";
  superseded_by_dispute_id?: string;
  status_detail?: string;
  version: number;
  created_at: string;
  updated_at: string;
}

export type AgentCapabilityID =
  | 'repo_context'
  | 'pr_history'
  | 'session_history'
  | 'review_feedback'
  | 'ci_history'
  | 'issue_sources'
  | 'team_docs'
  | 'production_diagnostics'
  | 'external_comments'
  | 'slack_notifications'
  | 'automation_management'
  | 'automation_actions'
  | 'code_review_policy_management'
  | 'eval_authoring'
  | 'publishing';

export type AgentCapabilityAccessLevel = 'read' | 'write' | 'publish';
export type AgentCapabilityRisk = 'low' | 'medium' | 'high';
export type AgentCapabilityScope = 'repository' | 'org' | 'integration';

export interface AgentCapabilityAvailability {
  available: boolean;
  reason?: string;
}

export interface AgentCapabilityDefinition {
  id: AgentCapabilityID;
  display_name: string;
  description: string;
  category: string;
  max_access_level: AgentCapabilityAccessLevel;
  risk: AgentCapabilityRisk;
  scope: AgentCapabilityScope;
  requirements?: string[];
  default_config?: Record<string, unknown>;
  availability?: AgentCapabilityAvailability;
}

export interface AgentCapabilityGrant {
  id?: string;
  capability_id: AgentCapabilityID;
  access_level: AgentCapabilityAccessLevel;
  enabled: boolean;
  config?: Record<string, unknown>;
}

export interface AgentCapabilitySnapshotItem {
  id: AgentCapabilityID;
  display_name: string;
  access_level: AgentCapabilityAccessLevel;
  risk: AgentCapabilityRisk;
  scope: AgentCapabilityScope;
  config?: Record<string, unknown>;
  source: 'session_default' | 'automation' | 'launch_default' | 'user_approved';
  granted_at: string;
  human_input_request_id?: string;
}

export interface AgentCapabilityPolicyResponse {
  policy?: {
    id: string;
    org_id: string;
    policy_type: 'session_default' | 'automation';
    automation_id?: string;
    created_at: string;
  };
  capabilities: AgentCapabilityGrant[];
}

export interface AuthProviders {
  github: boolean;
  google: boolean;
  email: boolean;
  demo?: boolean;
  demo_email?: string;
  demo_password?: string;
}

export type RepositoryStatus = "active" | "paused" | "disconnected";

export interface Repository {
  id: string;
  org_id: string;
  integration_id: string;
  github_id: number;
  full_name: string;
  default_branch: string;
  private: boolean;
  language?: string;
  description?: string;
  clone_url: string;
  installation_id: number;
  status: RepositoryStatus;
  last_synced_at?: string;
  context_quality?: number;
  settings: Record<string, unknown>;
  created_at: string;
  updated_at: string;
}

export interface PreviewSecretBundleSource {
  type: "managed";
  values: Record<string, string>;
}

export interface PreviewSecretBundleOutput {
  type: "env" | "file";
  values?: Record<string, string>;
  path?: string;
  format?: "env" | "json" | "raw";
  mode?: string;
  content?: unknown;
  value?: string;
}

export interface PreviewSecretOutputSummary {
  type: string;
  env?: string[];
  path?: string;
  format?: string;
}

export interface PreviewSecretBundleSummary {
  id: string;
  repository_id: string;
  name: string;
  source_type: string;
  exposure_policy: string;
  outputs: PreviewSecretOutputSummary[];
  created_by_user_id: string;
  created_at: string;
}

export interface PreviewSecretBundleUpsertRequest {
  name: string;
  source: PreviewSecretBundleSource;
  outputs: PreviewSecretBundleOutput[];
  exposure_policy?: "preview_runtime";
}

export interface PreviewSecretBundlePatchRequest {
  name?: string;
  source?: PreviewSecretBundleSource;
  outputs?: PreviewSecretBundleOutput[];
  exposure_policy?: "preview_runtime";
}

export interface PreviewSecretBundleTestResult {
  status: "ready" | "failed";
  bundle: PreviewSecretBundleSummary;
  error?: string;
}

export interface PreviewSecretBundleRevealResult {
  bundle: PreviewSecretBundleSummary;
  source: PreviewSecretBundleSource;
  outputs: PreviewSecretBundleOutput[];
}

export interface BranchPreviewCreateRequest {
  repository_id: string;
  branch: string;
  commit_sha?: string;
  preview_config_name?: string | null;
  source?: {
    type: "api" | "manual" | "session" | "pull_request" | "automation";
    external_id?: string;
    url?: string;
  };
  ttl_seconds?: number;
}

export interface BranchPreviewResponse {
  target_id: string;
  preview_id?: string;
  repository_id?: string;
  repository_full_name?: string;
  branch?: string;
  commit_sha?: string;
  preview_config_name?: string;
  source_type?: "api" | "manual" | "session" | "pull_request" | "automation";
  source_url?: string;
  status: string;
  error?: string;
  current_phase?: string;
  phase_steps?: { name: string; status: string }[];
  created_by_user_id?: string;
  created_at?: string;
  source_id?: string;
  request_id?: string;
  new_commits_available?: boolean;
  latest_commit_sha?: string;
  github_branch_url?: string;
  pull_request_url?: string;
  stable_url: string;
  preview_url?: string;
  expires_at?: string;
  stopped_at?: string;
  stopped_reason?:
    | ""
    | "user"
    | "expired"
    | "warm_policy"
    | "pr_closed"
    | "drain"
    | "error";
  unavailable_reason?:
    | "owner_lost"
    | "deploy_drain_timeout"
    | "host_maintenance"
    | "emergency_force"
    | "lease_expired"
    | "endpoint_unreachable";
  resumable?: boolean;
  resume_estimate_seconds?: number;
  services?: import("./preview-types").PreviewService[];
  infrastructure?: import("./preview-types").PreviewInfrastructure[];
  logs?: import("./preview-types").PreviewLog[];
  launch?: PreviewLaunchDecision;
}

export type PreviewLaunchAction =
  | "open"
  | "wait"
  | "resume"
  | "start"
  | "start_latest"
  | "restart"
  | "retry"
  | "cancel"
  | "blocked"
  | "closed"
  | "none";

export type PreviewLaunchReason =
  | "ready"
  | "starting"
  | "resumable"
  | "no_runtime"
  | "stale"
  | "failed"
  | "role_forbidden"
  | "token_forbidden"
  | "capacity"
  | "config_required"
  | "config_invalid"
  | "repository_missing"
  | "github_unavailable"
  | "pull_request_closed"
  | "preview_unavailable";

export interface PreviewLaunchDecision {
  action: PreviewLaunchAction;
  reason: PreviewLaunchReason;
  auto_open: boolean;
  represents_latest: boolean;
  requires_user_gesture?: boolean;
  message?: string;
  primary_label?: string;
  secondary_label?: string;
  stale_preview_url?: string;
}

export interface PreviewListMeta {
  next_cursor?: string;
  counts?: { running: number; resumable: number; attention?: number; recent: number };
  pool?: {
    auto_active: number;
    auto_max: number;
    user_active: number;
    user_max: number;
  };
}

export type PreviewGroupKind = "pull_request" | "branch" | "source" | "session" | "pinned";
export type PreviewCurrentFreshness = "current" | "outdated" | "unknown" | "pinned";

export interface PreviewLaunchRecommendation {
  action: PreviewLaunchAction;
  primary_label: string;
  secondary_label?: string;
  message?: string;
}

export interface PreviewCurrentResponse {
  preview_group_id: string;
  id?: string;
  repository_id: string;
  repository_full_name?: string;
  group_kind: PreviewGroupKind;
  branch?: string;
  pull_request_number?: number;
  preview_config_name?: string;
  source_type?: "api" | "manual" | "session" | "pull_request" | "automation";
  source_id?: string;
  source_url?: string;
  status: string;
  freshness: PreviewCurrentFreshness;
  latest_commit_sha?: string;
  running_commit_sha?: string;
  current_target_id?: string;
  current_preview_id?: string;
  preview_url?: string;
  stable_url: string;
  pinned: boolean;
  created_at: string;
  last_activity_at: string;
  expires_at?: string;
  stopped_at?: string;
  stopped_reason?: "" | "user" | "expired" | "warm_policy" | "pr_closed" | "drain" | "error";
  error?: string;
  current_phase?: string;
  attempt_count: number;
  target_count: number;
  resumable: boolean;
  resume_estimate_seconds?: number;
  launch: PreviewLaunchRecommendation;
}

export interface PreviewPolicySummary {
  repository_id: string;
  repository_full_name: string;
  auto_mode: "off" | "warm" | "on";
  session_prewarm_mode: "off" | "cache" | "smart";
  session_prewarm_untrusted_fork: boolean;
  pr_preview_surfaces_enabled: boolean;
  github_pr_comment_enabled: boolean;
  github_commit_status_enabled: boolean;
  preview_config_name?: string;
  preview_configured: boolean;
  preview_success_recorded: boolean;
  preview_config_names?: string[];
  preview_config_default_name?: string;
  preview_config_requires_selection?: boolean;
  preview_ready: boolean;
  preview_readiness_missing_reason?: string;
  preview_readiness_missing_details?: string[];
  github_pr_comment_permission_ok: boolean;
  github_commit_status_permission_ok: boolean;
  last_surface_sync_sha?: string;
  last_surface_sync_at?: string;
  last_surface_sync_error?: string;
  open_pr_count: number;
  updated_at?: string;
}

export interface BranchPreviewConfigOptions {
  repository_id: string;
  repository_full_name: string;
  ref: string;
  preview_config_name?: string;
  names: string[];
  default_name?: string;
  selected_name?: string;
  requires_selection: boolean;
  readiness: string;
  validation_errors?: string[];
}

export interface Integration {
  id: string;
  org_id: string;
  provider: string;
  github_app_installed?: boolean;
  github_installation_id?: number;
  github_account_login?: string;
  github_repo_selection_required?: boolean;
  github_active_repo_count?: number;
  notion_workspace_id?: string;
  notion_workspace_name?: string;
  circleci_project_slug?: string;
  mezmo_dataset?: string;
  mezmo_base_url?: string;
  /**
   * Surfaced by the backend when a provider rejects our access token (e.g.
   * Linear returns 401). Populated by deriveIntegrationStatus on the server
   * — when present, the integrations settings card renders an amber banner
   * with a Reconnect CTA. The reason field is a controlled string from the
   * backend; never render arbitrary provider responses through this surface.
   */
  auth_error?: {
    reason: string;
    at: string;
  };
  status: string;
  last_synced_at?: string;
  created_at: string;
}

export type PagerDutyOAuthMode = "scoped" | "classic_user";
export type PagerDutyIntegrationStatus = "active" | "degraded" | "inactive";

export interface PagerDutyIntegration {
  id: string;
  org_id: string;
  integration_id: string;
  credential_ref?: string;
  account_subdomain?: string;
  service_region?: string;
  oauth_mode?: PagerDutyOAuthMode;
  scopes?: string[];
  status: PagerDutyIntegrationStatus;
  default_repository_id?: string;
  writeback_enabled: boolean;
  auto_create_webhook?: boolean;
  connected_at?: string;
  last_webhook_at?: string;
  last_ingested_at?: string;
  last_error?: string;
  created_at: string;
  updated_at: string;
}

export interface PagerDutyConnectRequest {
  access_token: string;
  refresh_token?: string;
  webhook_secret?: string;
  account_subdomain?: string;
  service_region?: string;
  oauth_mode?: PagerDutyOAuthMode;
  scopes?: string[];
  default_repository_id?: string;
  writeback_enabled?: boolean;
  auto_create_webhook?: boolean;
}

export interface PagerDutyServiceRepoMapping {
  id: string;
  org_id: string;
  pagerduty_integration_id: string;
  pagerduty_service_id: string;
  pagerduty_service_name: string;
  pagerduty_team_id?: string;
  repository_id: string;
  base_branch?: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface PagerDutyServiceRepoMappingUpsert {
  pagerduty_integration_id: string;
  pagerduty_service_id: string;
  pagerduty_service_name: string;
  pagerduty_team_id?: string;
  repository_id: string;
  base_branch?: string;
  enabled?: boolean;
}

export interface PagerDutyServiceSummary {
  id: string;
  summary: string;
  html_url?: string;
  escalation_policy?: string;
  team_ids?: string[];
}

export interface PagerDutyHealth {
  integration: PagerDutyIntegration;
  credential_configured: boolean;
  auth_ok: boolean;
  webhook_secret_configured: boolean;
  recent_webhook_failures: number;
  latest_webhook_error?: string;
  latest_webhook_failure_at?: string;
  last_health_check_at?: string;
  last_synced_at?: string;
  last_error?: string;
  writeback_enabled: boolean;
  auto_create_webhook: boolean;
  symptoms: string[];
}

export interface PagerDutyWebhookSetup {
  pagerduty_integration_id: string;
  integration_id: string;
  webhook_url: string;
  webhook_secret_configured: boolean;
  webhook_subscription_id?: string;
  service_id?: string;
  team_id?: string;
  events?: PagerDutyEventType[];
}

export interface PagerDutyWebhookSetupRequest {
  service_id?: string;
  team_id?: string;
  description?: string;
  events?: PagerDutyEventType[];
}

export interface PagerDutyIncident {
  id: string;
  org_id: string;
  pagerduty_integration_id: string;
  issue_id?: string;
  incident_id: string;
  incident_number?: number;
  html_url?: string;
  title: string;
  status: string;
  urgency?: string;
  priority_id?: string;
  priority_name?: string;
  service_id?: string;
  service_name?: string;
  escalation_policy_id?: string;
  escalation_policy_name?: string;
  incident_type?: string;
  assigned_user_ids: string[];
  team_ids: string[];
  latest_note?: string;
  raw_data?: Record<string, unknown>;
  triggered_at?: string;
  acknowledged_at?: string;
  resolved_at?: string;
  last_event_at?: string;
  created_at: string;
  updated_at: string;
}

export interface PagerDutyIncidentListParams {
  integration_id?: string;
  status?: string;
  service_id?: string;
  limit?: number;
}

export interface PagerDutyIncidentSessionStartRequest {
  pagerduty_integration_id?: string;
  repository_id?: string;
  base_branch?: string;
  message?: string;
}

export type SlackRoutingMode = "auto" | "answer_only" | "start_work";
export type SlackResponseVisibility = "thread" | "dm";
export type SlackNotificationPreset =
  | "quiet"
  | "balanced"
  | "verbose"
  | "custom";
export type SlackChannelAction =
  | "session"
  | "preview"
  | "pr_request"
  | "human_input";

export interface SlackBotSettings {
  id?: string;
  org_id: string;
  slack_installation_id: string;
  default_repository_id?: string;
  default_branch?: string;
  routing_mode: SlackRoutingMode;
  response_visibility: SlackResponseVisibility;
  allowed_actions: SlackChannelAction[];
  notification_preset: SlackNotificationPreset;
  notification_subscriptions?: Record<string, unknown>;
  active: boolean;
  created_at?: string;
  updated_at?: string;
}

export type SlackBotSettingsUpdate = Partial<{
  default_repository_id: string | null;
  default_branch: string | null;
  routing_mode: SlackRoutingMode;
  response_visibility: SlackResponseVisibility;
  allowed_actions: SlackChannelAction[];
  notification_preset: SlackNotificationPreset;
  notification_subscriptions: Record<string, unknown>;
}>;

export interface SlackUserLink {
  id: string;
  org_id: string;
  slack_installation_id: string;
  slack_team_id: string;
  slack_user_id: string;
  slack_email?: string;
  slack_display_name?: string;
  user_id?: string;
  source: string;
  active: boolean;
  created_at: string;
  updated_at: string;
}

export interface SlackUserLinkUpsert {
  user_id: string;
  slack_user_id: string;
  slack_email?: string;
  slack_display_name?: string;
}

export type SlackChannelSettingsUpdate = Partial<{
  slack_channel_name: string;
  channel_type: string;
  default_repository_id: string | null;
  default_branch: string | null;
  routing_mode: SlackRoutingMode | "";
  response_visibility: SlackResponseVisibility | "";
  allowed_actions: SlackChannelAction[];
  notification_preset: SlackNotificationPreset | "";
  notification_subscriptions: Record<string, unknown>;
}>;

export interface EffectiveSlackChannelSettings {
  slack_channel_id: string;
  default_repository_id?: string;
  default_branch?: string;
  routing_mode: SlackRoutingMode;
  response_visibility: SlackResponseVisibility;
  allowed_actions: SlackChannelAction[];
  notification_preset: SlackNotificationPreset;
  has_channel_override: boolean;
}

export interface SlackChannel {
  id: string;
  name: string;
  type?: string;
  selected: boolean;
  monitoring_enabled?: boolean;
  bot_configured?: boolean;
  settings?: Partial<EffectiveSlackChannelSettings>;
  effective_settings?: EffectiveSlackChannelSettings;
}

export interface SlackInstallation {
  id: string;
  org_id: string;
  team_id: string;
  team_name: string;
  bot_user_id: string;
  scope: string[];
  status: string;
  last_event_at?: string;
  updated_at: string;
}

export interface SlackInstallationHealth {
  installation: SlackInstallation;
  required_scopes: string[];
  missing_scopes: string[];
  last_event_at?: string;
  last_auth_check_at?: string;
  auth_ok: boolean;
  auth_error?: {
    reason: string;
    at: string;
  };
  symptoms?: string[];
}

export type GitHubRepositoryClaimStatus =
  | "unclaimed"
  | "owned_by_current_org"
  | "owned_by_other_org"
  | "disconnected_in_current_org";

export interface GitHubRepositoryClaimCandidate {
  github_id: number;
  full_name: string;
  default_branch: string;
  private: boolean;
  clone_url: string;
  installation_id: number;
  status: GitHubRepositoryClaimStatus;
  repository_id?: string;
  owner_org_id?: string;
  owner_org_name?: string;
  can_transfer: boolean;
}

export interface LinearAgentStatus {
  enabled: boolean;
  agent_scopes_granted: boolean;
  app_user_name?: string;
  has_linear_integration: boolean;
  default_repo_id?: string;
  available_teams?: LinearTeamKey[];
}

export interface LinearTeamKey {
  org_id: string;
  integration_id: string;
  workspace_id: string;
  team_id: string;
  team_key: string;
  team_name: string;
  refreshed_at: string;
}

export interface LinearTeamRepoMapping {
  id: string;
  org_id: string;
  linear_team_id: string;
  linear_project_id?: string;
  repository_id: string;
  default_branch?: string;
  priority: number;
  created_at: string;
  updated_at: string;
}

export interface Issue {
  id: string;
  org_id: string;
  external_id: string;
  source: string;
  source_integration_id?: string;
  repository_id?: string;
  title: string;
  description?: string;
  status: string;
  first_seen_at: string;
  last_seen_at: string;
  occurrence_count: number;
  affected_customer_count: number;
  severity: string;
  tags?: string[];
  fingerprint: string;
  priority_score?: number;
  priority_eligible?: boolean;
  complexity_tier?: number;
  complexity_label?: string;
  created_at: string;
  updated_at: string;
}

export type PullRequestStatus = "open" | "closed" | "merged";
export type PullRequestReviewStatus =
  | "pending"
  | "approved"
  | "changes_requested";
export type PullRequestCIStatus = "" | "success" | "failure" | "pending";

export interface Session {
  id: string;
  primary_issue_id?: string | null;
  org_id: string;
  origin?: string;
  interaction_mode?: string;
  agent_type: string;
  status: SessionStatus;
  autonomy_level: string;
  token_mode: string;
  complexity_tier?: number;
  started_at?: string;
  completed_at?: string;
  token_usage?: Record<string, unknown>;
  failure_explanation?: string;
  failure_category?: string;
  failure_next_steps?: string[];
  failure_retry_advised?: boolean;
  parent_session_id?: string;
  title?: string;
  execution_brief?: string;
  planning_reasoning?: string;
  project_task_id?: string;
  model_override?: string;
  reasoning_effort?: "low" | "medium" | "high" | "xhigh" | "max";
  triggered_by_user_id?: string;
  agent_session_id?: string;
  current_turn: number;
  last_activity_at: string;
  sandbox_state: string;
  snapshot_key?: string;
  recovery_state?: "" | "queued" | "recovering" | "unavailable";
  recovery_queued_at?: string;
  recovery_started_at?: string;
  recovery_attempt_count?: number;
  pr_creation_state?: PRCreationState;
  pr_creation_error?: string;
  pr_push_state?: PRPushState;
  pr_push_error?: string;
  pr_push_error_code?: PRPushErrorCode;
  branch_creation_state?: BranchCreationState;
  branch_creation_error?: string;
  branch_url?: string;
  has_unpushed_changes?: boolean;
  target_branch?: string;
  working_branch?: string;
  repository_id?: string;
  repository_full_name?: string;
  linked_issues?: Array<{
    id: string;
    session_id: string;
    issue_id: string;
    role: string;
    position: number;
    issue_title?: string;
    issue_source?: string;
    external_id?: string;
    issue_status?: string;
    // Linear workspace slug (e.g. "acs"). Used to build deep links to
    // linear.app/<slug>/issue/<KEY>. Empty/undefined for non-Linear links.
    issue_workspace_slug?: string;
    // Latest backend-recorded reason a Linear state sync was skipped for
    // this link (if any). Used by the session detail debug chip.
    linear_last_skipped_reason?: string;
    pagerduty_incident_id?: string;
    pagerduty_incident_number?: string;
    pagerduty_incident_url?: string;
    pagerduty_service_id?: string;
    pagerduty_service_name?: string;
  }>;
  // Linear-specific session policy flags. Frozen at session create.
  linear_private?: boolean;
  linear_state_sync_disabled?: boolean;
  linear_identifier_hint?: string;
  // linear_prepare_state is the server-side gate that blocks turn 1 until
  // the primary Linear issue snapshot is captured. The backend emits it on
  // every session payload. The 'failed' state surfaces in
  // linked-issue-chips.tsx as a warning chip so dogfooders see the
  // missing-context signal; 'pending'/'ready' are not yet rendered (the
  // "Preparing Linear context..." indicator is one diff away when we want
  // it).
  linear_prepare_state?: "none" | "pending" | "ready" | "failed";
  error?: string;
  result_summary?: string;
  runtime_stop_reason?: string;
  runtime_graceful_stop_at?: string;
  diff?: string;
  diff_stats?: { added: number; removed: number; files_changed: number };
  diff_history?: Array<{
    pass: number;
    diff: string;
    diff_stats: { added: number; removed: number; files_changed: number };
    created_at: string;
  }>;
  diff_collected_at?: string;
  latest_diff_snapshot_id?: string;
  workspace_revision?: number;
  workspace_revision_updated_at?: string;
  threads?: SessionThread[];
  archived_at?: string;
  archived_by_user_id?: string;
  automation_run_id?: string;
  capability_snapshot?: AgentCapabilitySnapshotItem[];
  created_at: string;
}

export type SessionRetryMode = "checkpoint" | "start_over";

export interface RetrySessionRequest {
  mode?: SessionRetryMode;
}

export interface PRSummary {
  status: PullRequestStatus;
  ci_status: PullRequestCIStatus;
  number: number;
  url: string;
}

export interface SessionListItem extends Session {
  last_viewed_at?: string;
  pr_summary?: PRSummary;
}

export type ThreadStatus =
  | "pending"
  | "running"
  | "idle"
  | "awaiting_input"
  | "completed"
  | "failed"
  | "cancelled";

export type ThreadInboxSummaryState =
  | "idle"
  | "pending"
  | "delivering"
  | "delivered"
  | "unknown_delivery"
  | "acked"
  | "dead_letter";

export interface ThreadInboxDeliverySummary {
  thread_id: string;
  state: ThreadInboxSummaryState;
  pending_count: number;
  delivering_count: number;
  delivered_count: number;
  unknown_delivery_count: number;
  acked_count: number;
  dead_letter_count: number;
  last_sequence_no: number;
  last_accepted_at?: string;
  last_delivered_at?: string;
  last_acked_at?: string;
  last_error?: string;
}

export type ThreadInboxEntryType =
  | "user_message"
  | "human_input_answer"
  | "control";
// '' is emitted by the API when no inbox entry was created (deployment with the
// inbox unwired), keeping the SendThreadMessageResponse delivery_state field
// total without lying about confirmed delivery.
export type ThreadInboxDeliveryState =
  | ""
  | "pending"
  | "delivering"
  | "delivered"
  | "unknown_delivery"
  | "acked"
  | "dead_letter";

export interface ThreadInboxEntry {
  id: string;
  org_id: string;
  session_id: string;
  thread_id: string;
  sequence_no: number;
  message_id?: number;
  client_message_id?: string;
  entry_type: ThreadInboxEntryType;
  payload: unknown;
  delivery_state: ThreadInboxDeliveryState;
  delivery_attempts: number;
  last_error?: string;
  owner_node_id?: string;
  runtime_id?: string;
  accepted_at: string;
  delivered_at?: string;
  acked_at?: string;
  created_at: string;
  updated_at?: string;
}

export interface SendThreadMessageResponse {
  message: SessionMessage;
  inbox_entry?: ThreadInboxEntry;
  thread_status: ThreadStatus;
  delivery_state: ThreadInboxDeliveryState;
}

export interface SessionThread {
  id: string;
  session_id: string;
  org_id: string;
  agent_type: string;
  model_override?: string;
  reasoning_effort?: "low" | "medium" | "high" | "xhigh" | "max";
  label: string;
  instructions?: string;
  file_scope?: string[];
  status: ThreadStatus;
  agent_session_id?: string;
  current_turn: number;
  last_activity_at?: string;
  result_summary?: string;
  diff?: string;
  failure_explanation?: string;
  failure_category?: string;
  started_at?: string;
  completed_at?: string;
  created_at: string;
  created_by_source?: "user" | "agent_tool" | "system";
  created_by_thread_id?: string;
  archived_at?: string;
  base_snapshot_key?: string;
  cost_cents: number;
  pending_message_count: number;
  cancel_requested_at?: string;
  execution_mode?: "work" | "review";
  filesystem_mode?: "read_write" | "read_only";
  inbox_delivery?: ThreadInboxDeliverySummary;
}

export interface ThreadInboxEvent {
  session_id: string;
  thread_id: string;
  org_id: string;
  pending_message_count: number;
}

export interface ThreadRuntimeEvent {
  session_id: string;
  thread_id: string;
  org_id: string;
  status: ThreadStatus;
  agent_session_id?: string;
  current_turn: number;
  pending_message_count: number;
  last_activity_at?: string;
  started_at?: string;
  completed_at?: string;
  failure_explanation?: string | null;
  failure_category?: string | null;
}

export interface SessionWorkspaceGenerationChangedEvent {
  session_id: string;
  org_id: string;
  workspace_revision: number;
  workspace_revision_updated_at: string;
  reason?: string;
}

export interface SessionThreadFileEvent {
  id: number;
  org_id: string;
  session_id: string;
  thread_id?: string;
  turn: number;
  path: string;
  event_type: "created" | "modified" | "deleted";
  before_hash?: string;
  after_hash?: string;
  observed_at: string;
}

export type ReviewLoopStatus =
  | "running"
  | "clean"
  | "needs_human_decision"
  | "failed"
  | "cancelled";
export type ReviewLoopSource = "manual" | "automation" | "publication";
export type ReviewLoopFixMode = "minimal" | "exhaustive";
export type ReviewLoopPassStatus =
  | "reviewing"
  | "deciding"
  | "fixing"
  | "clean"
  | "needs_fix"
  | "failed";
export type ReviewLoopDecision = "REVIEW_CLEAN" | "NEEDS_FIX_PASS";

export interface SessionReviewLoop {
  id: string;
  org_id: string;
  session_id: string;
  automation_run_id?: string;
  thread_id?: string;
  status: ReviewLoopStatus;
  source: ReviewLoopSource;
  agent_type: string;
  max_passes: number;
  fix_mode: ReviewLoopFixMode;
  completed_passes: number;
  review_required: boolean;
  bypassed_by_user_id?: string;
  bypass_reason?: string;
  loop_start_checkpoint_key?: string;
  latest_checkpoint_key?: string;
  latest_summary?: string;
  started_by_user_id?: string;
  started_at: string;
  completed_at?: string;
  passes?: SessionReviewLoopPass[];
}

export interface SessionReviewLoopPass {
  id: string;
  org_id: string;
  loop_id: string;
  session_id: string;
  pass_index: number;
  review_message_id?: number;
  decision_message_id?: number;
  fix_message_id?: number;
  status: ReviewLoopPassStatus;
  agent_decision?: ReviewLoopDecision;
  review_output?: string;
  fix_summary?: string;
  review_started_at?: string;
  review_completed_at?: string;
  fix_started_at?: string;
  fix_completed_at?: string;
  summary?: string;
}

export interface ForkResult {
  job_id: string;
}

export interface SessionDetail extends Session {
  /** First agent sandbox start of a code review session's current attempt. */
  first_sandbox_started_at?: string;
  threads: SessionThread[];
  changesets: ChangesetSummary[];
  publications?: SessionPublication[];
  changeset_stack_state?: ChangesetStackState;
  publication_policy?: SessionPublicationPolicy;
}

export type PublicationPolicySource =
  | "product_default"
  | "organization"
  | "personal"
  | "automation"
  | "explicit_action"
  | "explicit_bypass";

export type PRHandoffMode = "pre_publish" | "draft_first";

export interface SessionPublicationPolicy {
  create_pr_when_agent_ready: boolean;
  create_pr_source: PublicationPolicySource;
  review_before_pr: boolean;
  review_execution_enabled?: boolean;
  agent_publication_execution_enabled?: boolean;
  review_source: PublicationPolicySource;
  review_max_passes: number;
  pr_handoff_mode: PRHandoffMode;
}

export type SessionPublicationState =
  | "requested"
  | "review_pending"
  | "ready_to_publish"
  | "branch_published"
  | "pr_resolved"
  | "recorded"
  | "completed"
  | "completed_noop"
  | "retryable_failed"
  | "terminal_failed";

export type SessionPublicationReviewGateState =
  | "not_required"
  | "pending"
  | "passed"
  | "needs_human"
  | "failed";

export interface SessionPublication {
  id: string;
  session_id: string;
  changeset_id: string;
  repository_id: string;
  state: SessionPublicationState;
  source: "user" | "automation" | "agent_tool" | "backend" | "webhook" | "reconciler" | "backfill";
  execution_source?: "user" | "automation" | "agent_tool" | "backend" | "webhook" | "reconciler" | "backfill";
  trigger_kind?: "agent_ready" | "explicit_action" | "policy";
  handoff_mode?: PRHandoffMode;
  initiated_by_user_id?: string;
  automatic_pr_policy_source?: PublicationPolicySource;
  review_policy_source?: PublicationPolicySource;
  review_max_passes?: number;
  review_loop_id?: string;
  review_workspace_revision?: number;
  review_desired_head_sha?: string;
  review_gate_state: SessionPublicationReviewGateState;
  base_branch: string;
  head_branch: string;
  desired_head_sha?: string;
  published_head_sha?: string;
  github_pr_number?: number;
  github_pr_url?: string;
  attempt_count: number;
  last_error_code?: string;
  last_error_message?: string;
  requested_at: string;
  last_attempt_at?: string;
  branch_published_at?: string;
  pr_resolved_at?: string;
  completed_at?: string;
  updated_at: string;
}

export type ChangesetStackState = "one-pr" | "draft-stack" | "published" | "coherent" | "needs-restack" | "restacking" | "blocked" | "external-update-detected" | "partially-merged" | "merged";

export type ChangesetStatus =
  | "planned"
  | "materializing"
  | "published_branch"
  | "pr_open"
  | "needs_restack"
  | "restacking"
  | "restack_conflict"
  | "external_update_detected"
  | "ready"
  | "merged"
  | "abandoned";

export interface ChangesetSummary {
  id: string;
  is_primary: boolean;
  order_index: number;
  title: string;
  summary: string;
  status: ChangesetStatus;
  target_branch: string;
  base_branch: string;
  working_branch?: string;
  stacked_on_changeset_id?: string;
  head_sha?: string;
  worktree_path?: string;
  materialization_error?: string;
  has_unpushed_changes?: boolean;
  restack_delta_kind?: "clean_replay" | "mechanical_fallout" | "semantic_change";
  restack_delta_summary?: string;
  restack_confirmation_required?: boolean;
  active_lease_holder_type?: "agent_turn" | "materialize" | "publish" | "restack" | "preview";
  active_lease_holder_label?: string;
  pull_request?: PullRequest;
  created_at: string;
  updated_at: string;
}

export interface SessionDiff {
  session_id: string;
  diff?: string;
  diff_stats?: { added: number; removed: number; files_changed: number };
  diff_history?: Array<{
    pass: number;
    diff: string;
    diff_stats: { added: number; removed: number; files_changed: number };
    created_at: string;
  }>;
  diff_truncated: boolean;
  diff_history_truncated: boolean;
  diff_chars?: number;
  diff_history_bytes?: number;
  diff_max_chars?: number;
  diff_history_max_bytes?: number;
}

export interface SessionLog {
  id: number;
  session_id: string;
  thread_id?: string;
  level: string;
  message: string;
  metadata: Record<string, unknown> | null;
  turn_number: number;
  created_at: string;
  message_bytes: number;
  message_chars: number;
  message_truncated: boolean;
  activity_phase_id?: string;
}

export interface SessionLogDetail extends Omit<
  SessionLog,
  "message_truncated"
> {
  message: string;
  message_bytes: number;
  message_chars: number;
}

export interface SessionTimelineEntry {
  kind:
    | "message"
    | "assistant_output"
    | "tool_group"
    | "error"
    | "log"
    | "plan_output"
    | "plan_message"
    | "human_input";
  created_at: string;
  message?: SessionMessage;
  log?: SessionLog;
  tool_use?: SessionLog;
  tool_result?: SessionLog;
  human_input_request?: HumanInputRequest;
  turn_number?: number;
}

export interface SessionMessage {
  id: number;
  session_id: string;
  org_id: string;
  thread_id?: string;
  user_id?: string;
  turn_number: number;
  role: "user" | "assistant";
  content: string;
  attachments?: string[];
  references?: SessionInputReference[];
  commands?: SessionInputCommand[];
  token_usage?: Record<string, unknown>;
  source?: "agent_tool" | "system_auto_repair";
  created_at: string;
  activity_phase_id?: string;
  inbox_sequence?: number;
  delivery_state?: ThreadInboxDeliveryState;
  accepted_at?: string;
  acknowledged_at?: string;
  applied_at?: string;
}

export type SessionInputReferenceKind = "file" | "directory" | "app" | "plugin";

export interface SessionInputReference {
  kind: SessionInputReferenceKind;
  token?: string;
  path?: string;
  id?: string;
  display: string;
}

export type SessionComposerAgentType =
  | "claude_code"
  | "codex"
  | "amp"
  | "pi"
  | "opencode";

export type SessionInputCommandSource = "builtin" | "project";

export interface SessionInputCommand {
  kind: "command";
  agent_type: SessionComposerAgentType;
  name: string;
  token: string;
  display: string;
  description?: string;
  arguments?: string;
  source?: SessionInputCommandSource;
}

export interface SlashCommandGroup {
  source: SessionInputCommandSource;
  label: string;
  items: SessionInputCommand[];
}

export interface SlashCommandListResponse {
  groups: SlashCommandGroup[];
}

export interface SlashCommandDetailResponse {
  command: SessionInputCommand;
}

export interface SessionQuestion {
  id: string;
  session_id: string;
  org_id: string;
  question_text: string;
  options: string[] | null;
  context: string | null;
  blocks_phase: string | null;
  status: string;
  answer_text: string | null;
  answered_at: string | null;
  answered_by: string | null;
  created_at: string;
}

export type HumanInputRequestKind =
  | "free_text"
  | "single_choice"
  | "multi_choice"
  | "tool_approval"
  | "action_choice";
export type HumanInputRequestStatus =
  | "pending"
  | "answered"
  | "cancelled"
  | "expired"
  | "superseded";

export interface HumanInputChoice {
  id: string;
  label: string;
  description?: string;
  preview?: string;
  kind?: string;
  destructive?: boolean;
}

export interface HumanInputRequest {
  id: string;
  org_id: string;
  session_id: string;
  thread_id?: string | null;
  turn_number: number;
  agent_type: string;
  provider_request_id?: string | null;
  request_kind: HumanInputRequestKind;
  status: HumanInputRequestStatus;
  title: string;
  body: string;
  context?: string | null;
  blocks_phase?: string | null;
  choices: HumanInputChoice[];
  response_schema?: unknown;
  provider_payload?: unknown;
  answer_text?: string | null;
  answer_payload?: unknown;
  answered_by?: string | null;
  answered_at?: string | null;
  expires_at?: string | null;
  created_at: string;
  activity_phase_id?: string;
}

export interface HumanInputAnswerBody {
  answer_text?: string;
  selected_choice_ids?: string[];
  answer_payload?: unknown;
}

export type SessionTranscriptEntryKind =
  | "message"
  | "tool_use"
  | "tool_result"
  | "log"
  | "human_input"
  | "milestone"
  | "checkpoint";

export interface SessionTranscriptEntry {
  id: string;
  kind: SessionTranscriptEntryKind;
  created_at: string;
  message_id?: number;
  log_id?: number;
  request_id?: string;
  activity_phase_id?: string;
  inbox_sequence?: number;
  delivery_state?: ThreadInboxDeliveryState;
  accepted_at?: string;
  acknowledged_at?: string;
  applied_at?: string;
  role?: "user" | "assistant";
  level?: string;
  content?: string;
  content_truncated?: boolean;
  content_bytes?: number;
  content_chars?: number;
  summary?: string;
  tool_name?: string;
  collapsed?: boolean;
  message?: SessionMessage;
  log?: SessionLog;
  human_input?: HumanInputRequest;
}

export type SessionActivityPhaseStatus = "running" | "completed" | "failed" | "cancelled" | "interrupted";

export interface SessionTranscriptPhase {
  id: string;
  anchor_id: string;
  phase_number: number;
  status: SessionActivityPhaseStatus;
  boundary_reason?: string;
  trigger_kind: "initial" | "inbox_batch" | "recovery";
  started_at: string;
  completed_at?: string;
  tool_call_count: number;
}

export interface SessionTranscriptTurn {
  turn_number: number;
  started_at: string;
  ended_at?: string;
  phases?: SessionTranscriptPhase[];
  entries: SessionTranscriptEntry[];
}

export interface SessionTranscriptWindowMeta {
  position: "latest" | "older" | "newer" | "around";
  has_older: boolean;
  next_older_cursor?: string;
  has_newer: boolean;
  next_newer_cursor?: string;
  anchor_entry_id?: string;
  anchor_found?: boolean;
  latest_assistant_entry_id?: string;
  latest_assistant_message_id?: number;
  live_edge_entry_id?: string;
  live_edge_message_id?: number;
  thread_status: ThreadStatus;
}

export interface SessionTranscriptWindowResponse {
  data: SessionTranscriptTurn[];
  meta: SessionTranscriptWindowMeta;
}

export interface PullRequest {
  id: string;
  session_id: string;
  changeset_id?: string;
  org_id: string;
  github_pr_number: number;
  github_pr_url: string;
  github_repo: string;
  title: string;
  body: string;
  status: PullRequestStatus;
  branch_name: string;
  head_ref?: string;
  head_sha?: string;
  review_status: PullRequestReviewStatus | null;
  ci_status: PullRequestCIStatus;
  merged_at: string | null;
  closed_at: string | null;
  created_at: string;
  updated_at: string;
}

export interface PullRequestCheckSummary {
  name: string;
  category: "test" | "lint" | "build" | "deploy" | "unknown";
  status: "passed" | "failed" | "pending";
  provider?: string;
  details_url?: string;
  summary?: string;
}

export interface PullRequestActiveRepair {
  action_type: "fix_tests" | "resolve_conflicts";
  session_id: string;
  thread_id?: string;
  session_status: SessionStatus;
  health_version: number;
  auto_attempt?: boolean;
}

export interface PullRequestRepairRequest {
  thread_id?: string;
  push_changes?: boolean;
}

export type PullRequestMergeWhenReadyState =
  | "off"
  | "queued"
  | "merging"
  | "succeeded"
  | "failed"
  | "cancelled";

export interface PullRequestMergeWhenReadyStatus {
  state: PullRequestMergeWhenReadyState;
  requested_by_user_id?: string;
  requested_at?: string;
  requested_head_sha?: string;
  requested_health_version?: number;
  last_error?: string;
}

export interface PullRequestHealthResponse {
  pull_request_id: string;
  pull_request_number: number;
  repository: string;
  url: string;
  status: PullRequestStatus;
  head_sha: string;
  base_sha: string;
  health_version: number;
  sync_status: "synced" | "pending" | "blocked";
  sync_blocker?: "repository_disconnected";
  repository_id?: string;
  repository_status?: RepositoryStatus;
  merge_state:
    | "unknown"
    | "mergeability_pending"
    | "clean"
    | "conflicted"
    | "behind"
    | "blocked";
  has_conflicts: boolean;
  failing_test_count: number;
  needs_agent_action: boolean;
  github_state_synced_at?: string;
  summary: string;
  checks?: PullRequestCheckSummary[];
  checks_confirmed: boolean;
  can_resolve_conflicts: boolean;
  can_fix_tests: boolean;
  can_merge: boolean;
  active_repairs?: PullRequestActiveRepair[];
  enrichment_status: "not_requested" | "pending" | "ready" | "failed" | "stale";
  enrichment_requested: boolean;
  enrichment_ready: boolean;
  conflict_detail_available: boolean;
  failing_test_detail_available: boolean;
  obsolete_active_repair_sessions?: boolean;
  merge_when_ready: PullRequestMergeWhenReadyStatus;
  auto_repair_exhausted_actions?: Array<"fix_tests" | "resolve_conflicts">;
}

export interface PullRequestRepairResponse {
  session_id: string;
  thread_id?: string;
  mode: "existing" | "resumed" | "reconstructed";
  reused_in_flight: boolean;
  head_sha: string;
  base_sha: string;
  health_version: number;
  repair_action_type: "fix_tests" | "resolve_conflicts";
}

export interface PullRequestMergeResponse {
  merged: boolean;
  sha: string;
  message: string;
  merge_method: "merge" | "squash" | "rebase";
}

export interface PullRequestUpdatedEvent {
  pull_request_id: string;
  version: number;
  head_sha: string;
  base_sha: string;
  synced_at: string;
}

export interface CodeReviewUpdatedEvent {
  org_id: string;
  session_id?: string;
  status?: CodeReviewSessionStatus;
  decision?: CodeReviewDecision;
  updated_at: string;
}

export interface SessionReviewComment {
  id: string;
  session_id: string;
  org_id: string;
  user_id: string;
  file_path: string;
  line_number: number;
  diff_side: "old" | "new";
  body: string;
  resolved: boolean;
  resolved_at?: string;
  resolved_by_pass?: number;
  pass_number: number;
  created_at: string;
  updated_at: string;
}

export interface ReviewComment {
  id: string;
  pull_request_id: string;
  org_id: string;
  github_comment_id: number;
  reviewer: string;
  body: string;
  diff_path?: string;
  diff_position?: number;
  filter_status: string;
  category?: string;
  actionable: boolean;
  generalizable: boolean;
  generalized_rule?: string;
  summary?: string;
  applied: boolean;
  created_at: string;
}

export interface Memory {
  id: string;
  org_id: string;
  repo: string;
  rule: string;
  category: string;
  source_comment_ids: string[];
  occurrence_count: number;
  status: string;
  manually_curated: boolean;
  active: boolean;
  scope: string;
  source: string;
  last_used_at?: string;
  times_reinforced: number;
  file_patterns?: string[];
  created_at: string;
}

export interface OrgSettings {
  max_concurrent_runs?: number;
  max_session_duration_seconds?: number;
  preview_max_previews_per_user?: number;
  preview_auto_pool_max_active?: number;
  preview_session_prewarm_max_active?: number;
  priority_weights?: {
    customer_impact?: number;
    severity?: number;
    recency?: number;
    revenue_risk?: number;
  };
  product_context?: ProductContext;
  llm_model?: string;
  llm_reasoning_effort?: "low" | "medium" | "high" | "xhigh" | "max" | "";
  agent_config?: Record<string, Record<string, string>>;
  default_agent_type?: "codex" | "claude_code" | "amp" | "pi" | "opencode";
  // An explicitly stored empty string means "no org default" — distinct from an
  // absent key, which falls back to the platform default. See
  // getOrgDefaultCodingAgentModel in @/lib/org-coding-agent-defaults.
  coding_agent_model_defaults?: Partial<Record<"codex" | "claude_code" | "amp" | "pi" | "opencode", string>>;
  coding_agent_reasoning_defaults?: Partial<
    Record<"codex" | "claude_code", "" | "low" | "medium" | "high" | "xhigh" | "max">
  >;
  default_work_repository_id?: string | null;
  pr_authorship?: "user_preferred" | "app_only" | "user_required";
  pr_draft_default?: boolean;
  auto_archive_on_pr_close?: boolean;
  session_automation?: SessionAutomationSettings;
  coding_agent_tab_tools_enabled?: boolean;
  opencode_routing?: {
    require_openrouter?: boolean;
  };
  sandbox_network?: {
    static_egress_enabled?: boolean;
  };
  sandbox_lifecycle?: {
    completed_session_retention_minutes?: number;
    idle_preview_ttl_minutes?: number;
    preview_holds_sandbox?: boolean;
  };
  sandbox_resources?: {
    agent_default_tier?: SandboxResourceTier;
    preview_default_tier?: SandboxResourceTier;
    allow_repo_resource_requests?: boolean;
    preview_max_tier?: SandboxResourceTier;
    preview_max_cpu_millis?: number;
    preview_max_memory_mib?: number;
    preview_max_ephemeral_disk_mib?: number;
  };
}

export interface SessionAutomationSettings {
  automatic_follow_through?: AutomaticFollowThroughOrgSettings;
}

export interface AutomaticFollowThroughOrgSettings {
  create_pr_when_agent_ready?: boolean;
  review_before_pr?: boolean;
  resolve_conflicts_when_idle?: boolean;
  fix_tests_when_idle?: boolean;
  pr_feedback_mode?: "all_trusted_humans" | "mentions" | "off";
  pr_feedback_bot_mode?: "all" | "allowlist" | "none";
  pr_feedback_bot_cycle_limit?: number | null;
  pr_feedback_bot_allowlist?: string[];
}

export type PRFeedbackMonitoring = "inherit" | "enabled" | "disabled";
export type PRFeedbackItemStatus = "pending" | "ignored" | "claimed" | "running" | "responded" | "needs_attention" | "cancelled";
export type PRFeedbackBatchStatus = "collecting" | "queued" | "running" | "pushing" | "responding" | "completed" | "needs_attention" | "cancelled";

export interface PullRequestFeedbackItem {
  id: string;
  pull_request_id: string;
  batch_id?: string;
  surface: "issue_comment" | "review_body" | "review_comment";
  author_login: string;
  author_type: "User" | "Bot" | "Mannequin" | "Organization" | "Unknown";
  body: string;
  intent: "unknown" | "change_request" | "question" | "mixed" | "acknowledgement" | "unsafe_or_unsupported";
  status: PRFeedbackItemStatus;
  ignore_reason?: string;
  received_at: string;
  response_body?: string;
  response_commit_sha?: string;
}

export interface PullRequestFeedbackBatch {
  id: string;
  pull_request_id: string;
  session_id: string;
  thread_id?: string;
  status: PRFeedbackBatchStatus;
  source_kind: "human_or_mixed" | "bot_only";
  expected_head_sha: string;
  result_head_sha?: string;
  result_summary?: string;
  error_code?: string;
  created_at: string;
  updated_at: string;
}

export interface PullRequestFeedbackState {
  pull_request_id: string;
  effective_mode: "all_trusted_humans" | "mentions" | "off";
  effective_bot_mode: "all" | "allowlist" | "none";
  effective_bot_cycle_limit: number | null;
  bot_scope: "all_private_repository_bots" | "installed_or_first_party_public_bots" | "selected_bots" | "none";
  monitoring: PRFeedbackMonitoring;
  paused_reason?: string;
  pending_count: number;
  needs_attention_count: number;
  active_batch?: PullRequestFeedbackBatch;
  recent_items: PullRequestFeedbackItem[];
}

export type SandboxResourceTier = "small" | "standard" | "large";

export interface NetworkSettingsStatus {
  static_egress_available: boolean;
  static_egress_enabled: boolean;
  static_egress_public_ip?: string;
  static_egress_unavailable_reason?: string;
}

// OpenCode logical-model registry served by GET /api/v1/settings/opencode-models.
// The backend (internal/models/opencode_models.go) is the source of truth for
// per-model routes, so route data is not hand-synced into the frontend.
export interface OpenCodeRouteInfo {
  backing: string;
  transport_label: string;
  physical_model_id: string;
}

export interface OpenCodeModelInfo {
  id: string;
  display_name: string;
  routes: OpenCodeRouteInfo[];
}

export interface RuntimeSettingsStatus {
  static_egress: {
    available: boolean;
    enabled: boolean;
    public_ip?: string;
  };
  capacity: {
    state: "normal" | "limited";
    active_agent_runs: number;
    max_concurrent_agent_runs: number;
    active_previews: number;
    max_previews_per_user: number;
    /**
     * Advisory worker-fleet sandbox capacity (host-deduplicated). When
     * `telemetry_available` is false no fresh worker reported capacity, so
     * the counts are meaningless and must not be shown as zero.
     */
    fleet?: {
      telemetry_available: boolean;
      workers: number;
      max_sandboxes: number;
    };
  };
}

export interface ProductContext {
  philosophy: string;
  direction: string;
  focus_areas?: string[];
  avoid_areas?: string[];
}

export type SessionStatus =
  | "pending"
  | "running"
  | "idle"
  | "awaiting_input"
  | "needs_human_guidance"
  | "completed"
  | "pr_created"
  | "failed"
  | "cancelled"
  | "skipped";
export interface SessionsListResponse {
  data: Session[];
  meta: { next_cursor?: string };
}

// SessionCounts comes from /api/v1/sessions/counts. Each bucket is capped at
// `cap` server-side, so values equal to `cap` should be rendered as e.g. "99+".
export interface SessionCounts {
  all: number;
  active: number;
  archived: number;
  cap: number;
}

export interface CodexAuthStatus {
  status: "pending" | "completed" | "expired" | "error" | "none";
  account_type?: string;
  message?: string;
}

export interface CodexDeviceAuth {
  user_code: string;
  verification_uri: string;
  expires_in: number;
}

export type CodexSubscriptionStatus =
  | "active"
  | "pending_auth"
  | "invalid"
  | "disabled";

export interface CodexSubscription {
  id: string;
  label: string;
  account_type?: string;
  status: CodexSubscriptionStatus;
  last_used_at?: string;
  created_by?: string;
  created_at?: string;
}

export interface ClaudeCodeInitiateResponse {
  authorize_url: string;
  state: string;
}

export interface ClaudeCodeCompleteResponse {
  account_type?: string;
}

export type ClaudeCodeSubscriptionStatus =
  | "active"
  | "pending_auth"
  | "invalid"
  | "disabled";

export interface ClaudeCodeSubscription {
  id: string;
  label: string;
  account_type?: string;
  auth_mode?: "rotating_oauth" | "setup_token";
  expires_at?: string;
  status: ClaudeCodeSubscriptionStatus;
  last_used_at?: string;
  created_by?: string;
  created_at?: string;
}

export interface InvitationResponse {
  id: string;
  email?: string | null;
  github_username?: string | null;
  acceptance_method: "email" | "github" | "either";
  role: string;
  status: string;
  invited_by: {
    id: string;
    name: string;
  };
  expires_at: string;
  created_at: string;
}

// JoinToken is a multi-use, revocable org join link backing the CLI install
// one-liner (`curl .../install/<token> | sh`). Only the display prefix is
// ever returned after creation.
export interface JoinToken {
  id: string;
  token_prefix: string;
  can_reveal: boolean;
  name: string;
  role: string;
  max_uses?: number | null;
  use_count: number;
  expires_at?: string | null;
  status: "active" | "revoked" | "expired" | "exhausted";
  created_at: string;
}

// CreatedJoinToken is the create response: the plaintext token and the
// ready-to-paste install command.
export interface CreatedJoinToken {
  id: string;
  token: string;
  token_prefix: string;
  role: string;
  name: string;
  expires_at?: string | null;
  max_uses?: number | null;
  install_command: string;
}

export interface JoinTokenLink {
  id: string;
  token_prefix: string;
  install_command: string;
}

// CliToken is one row in the user's own "CLI sessions" list — a per-device
// credential minted by `143-tools login`.
export interface CliToken {
  id: string;
  token_prefix: string;
  device_name: string;
  expires_at: string;
  last_used_at?: string | null;
  last_used_ip?: string | null;
  created_at: string;
}

// PendingInvitationForUser is the invitee-facing shape: the recipient of an
// invitation only needs to know which org they're being invited into, by whom,
// at what role, and when it expires. The token is intentionally omitted —
// accept/decline are id-routed and re-validated server-side.
export interface PendingInvitationForUser {
  id: string;
  org_id: string;
  org_name: string;
  role: string;
  invited_by: {
    id: string;
    name: string;
  };
  expires_at: string;
  created_at: string;
}

export type OrgDomainStatus = "pending" | "verified";

// OrganizationDomain is one verified-domain row from /api/v1/team/domains.
// The server decorates the row with the exact DNS TXT record to publish
// (dns_record_name / dns_record_value) so the UI never reconstructs the
// format itself.
export interface OrganizationDomain {
  id: string;
  org_id: string;
  domain: string;
  verification_token: string;
  status: OrgDomainStatus;
  auto_join_enabled: boolean;
  created_at: string;
  verified_at?: string | null;
  last_checked_at?: string | null;
  failed_checks: number;
  dns_record_name: string;
  dns_record_value: string;
}

export type GitHubOrgMembersPermission = "granted" | "missing";

export interface GitHubOrgAutoJoin {
  installation_id: number;
  account_login: string;
  account_type?: string;
  auto_join_enabled: boolean;
  members_permission: GitHubOrgMembersPermission;
  roster_synced_at?: string;
  captured_by_other_org: boolean;
  settings_url?: string;
}

export interface GitHubOrgAutoJoinResponse {
  github_orgs: GitHubOrgAutoJoin[];
}

// JoinableOrganization is a workspace the current user may join because
// their provider-verified email domain matches the org's verified
// auto-join domain.
export interface JoinableOrganization {
  org_id: string;
  org_name: string;
  domain: string;
}

// JoinableOrgsResponse wraps the joinable list with the hint that the
// user's domain IS captured but their email isn't verified yet — the org
// identity stays hidden until they prove the address.
export interface JoinableOrgsResponse {
  data: JoinableOrganization[];
  email_verification_required: boolean;
}

// ConfirmEmailVerificationResponse is the verify-email confirm payload.
export interface ConfirmEmailVerificationResponse {
  verified: boolean;
  joined_org?: JoinableOrganization | null;
}

export interface GitHubInviteStatus {
  connected: boolean;
}

export interface GitHubUserSuggestion {
  login: string;
  avatar_url?: string;
}

export interface CredentialSummary {
  provider: string;
  configured: boolean;
  status?: string;
  masked_key?: string;
  last_verified_at?: string;
  api_type?: string;
  app_name?: string;
  app_id?: number;
  account_type?: string;
}

// ResolvedCredential is a provider-keyed view of the caller's effective
// credentials, derived from the unified coding-credentials resolved stack.
// "personal" rows belong to the requesting user, "org" rows are the shared
// fallback; "none" marks a provider with no usable credential. The legacy
// "team_default" source is gone — org-scoped credentials fill that role.
export interface ResolvedCredential {
  provider: string;
  source: "personal" | "org" | "none";
  masked_key?: string;
}

export type CodingAuthAgent =
  | "codex"
  | "claude_code"
  | "amp"
  | "pi"
  | "opencode";
export type CodingAuthType = "subscription" | "api_key";
export type CodingAuthStatus =
  | "healthy"
  | "rate_limited"
  | "needs_reauth"
  | "invalid";

// CodingCredentialScope is the scope dimension of the unified
// coding-credentials API: "org" rows are visible to every member of the org as
// a fallback; "personal" rows belong to the requesting user only and run ahead
// of any org row in the resolver.
export type CodingCredentialScope = "org" | "personal";

// CodingCredentialSummary is the on-the-wire representation of a row from the
// unified coding_credentials table. Mirrors models.CodingCredentialSummary.
export interface CodingCredentialSummary {
  id: string;
  org_id: string;
  user_id?: string;
  scope: CodingCredentialScope;
  priority: number;
  agent: CodingAuthAgent;
  auth_type: CodingAuthType;
  provider: string;
  label: string;
  status: CodingAuthStatus;
  is_default: boolean;
  usage_note?: string;
  last_verified_at?: string;
  rate_limited_until?: string;
  rate_limit_message?: string;
  can_retry_rate_limit?: boolean;
  created_by?: string;
  created_at: string;
  updated_at: string;
}

// How the runtime picker walks a scope's coding-credential stack. Mirrors
// models.CodingCredentialDistribution.
export type CodingCredentialDistribution = "ordered" | "spread";

// Per-scope stack configuration. Mirrors models.CodingCredentialStackSettings.
export interface CodingCredentialStackSettings {
  scope: CodingCredentialScope;
  distribution: CodingCredentialDistribution;
}

export interface RepoSummary {
  repository_id: string;
  full_name: string;
  active_session_count: number;
  latest_session_status: SessionStatus | null;
  active_project_count: number;
}

export interface ListResponse<T> {
  data: T[];
  meta: {
    next_cursor?: string;
    total_count?: number;
    default_repository_id?: string;
  };
}

export interface SingleResponse<T> {
  data: T;
}

export interface ErrorResponse {
  error: {
    code: string;
    message: string;
    details?: unknown;
  };
}

export interface PriorityScore {
  id: string;
  issue_id: string;
  org_id: string;
  score: number;
  customer_impact_score: number;
  severity_score: number;
  recency_score: number;
  revenue_risk_score: number;
  direction_alignment: number;
  factors?: Record<string, unknown>;
  computed_at: string;
}

export interface ComplexityEstimate {
  id: string;
  issue_id: string;
  org_id: string;
  tier: number;
  label: string;
  confidence: number;
  issue_type?: string;
  reasoning?: string;
  estimated_files?: string[];
  estimated_tokens?: number;
  model_used?: string;
  computed_at: string;
  created_at: string;
}

// Project types
export type ProjectStatus = "draft" | "active" | "completed";
export type ProjectExecMode = "sequential" | "parallel" | "dependency_graph";
export type ProjectTaskStatus =
  | "pending"
  | "blocked"
  | "delegated"
  | "running"
  | "completed"
  | "failed"
  | "skipped"
  | "cancelled";

export interface ApproachRecord {
  task_title: string;
  approach: string;
  outcome: string;
  lesson?: string;
}

export interface Project {
  id: string;
  org_id: string;
  repository_id: string;
  title: string;
  goal: string;
  scope?: string;
  completion_criteria?: string;
  status: ProjectStatus;
  priority: number;
  execution_mode: ProjectExecMode;
  max_concurrent: number;
  auto_merge: boolean;
  base_branch: string;
  current_phase?: string;
  lessons_learned?: string[];
  approach_history?: ApproachRecord[];
  total_tasks: number;
  completed_tasks: number;
  failed_tasks: number;
  created_by?: string;
  created_at: string;
  updated_at: string;
  completed_at?: string;
  archived_at?: string;
}

export interface ProjectTask {
  id: string;
  project_id: string;
  org_id: string;
  title: string;
  description?: string;
  approach?: string;
  reasoning?: string;
  sort_order: number;
  depends_on?: string[];
  batch_number: number;
  status: ProjectTaskStatus;
  complexity?: string;
  confidence?: string;
  session_id?: string;
  issue_id?: string;
  branch_name?: string;
  pr_url?: string;
  outcome_notes?: string;
  retry_count: number;
  max_retries: number;
  created_at: string;
  updated_at: string;
  completed_at?: string;
}

export interface ProjectAttachment {
  id: string;
  project_id: string;
  org_id: string;
  file_name: string;
  file_url: string;
  file_type: string;
  thumbnail_url?: string;
  file_size?: number;
  category: string;
  caption?: string;
  sort_order: number;
  uploaded_by?: string;
  created_at: string;
  updated_at: string;
}

export interface ProjectSpec {
  id: string;
  project_id: string;
  org_id: string;
  title: string;
  content: string;
  spec_type: string;
  sort_order: number;
  version: number;
  created_by?: string;
  created_at: string;
  updated_at: string;
}

export interface ReferenceDocument {
  id: string;
  org_id: string;
  title: string;
  content: string;
  doc_type: string;
  sort_order: number;
  source_type: string;
  source_url?: string;
  source_id?: string;
  source_meta?: Record<string, unknown>;
  last_synced_at?: string;
  created_by?: string;
  created_at: string;
  updated_at: string;
}

export interface AISuggestion {
  type: string;
  title: string;
  description: string;
  priority: string;
}

export interface GeneratedProject {
  title: string;
  goal: string;
  scope?: string;
  completion_criteria?: string;
  execution_mode: string;
}

export interface AIImprovementResponse {
  suggestions: AISuggestion[];
  summary: string;
}

export type APIClientStatus = "enabled" | "disabled";

export interface APIClient {
  id: string;
  org_id: string;
  name: string;
  description?: string;
  status: APIClientStatus;
  created_by_user_id?: string;
  disabled_by_user_id?: string;
  disabled_at?: string;
  created_at: string;
  updated_at: string;
}

export interface APIToken {
  id: string;
  org_id: string;
  api_client_id: string;
  name: string;
  token_prefix: string;
  scopes: string[];
  repository_ids: string[];
  allowed_ip_cidrs: string[];
  expires_at?: string;
  last_used_at?: string;
  last_used_ip?: string;
  last_used_user_agent?: string;
  revoked_by_user_id?: string;
  revoked_at?: string;
  created_by_user_id?: string;
  created_at: string;
}

export interface CreateAPIKeyRequest {
  integration_name: string;
  description?: string;
  token_name: string;
  scopes: string[];
  repository_ids: string[];
  expires_at?: string | null;
  allowed_ip_cidrs: string[];
}

export interface CreateAPITokenRequest {
  name: string;
  scopes: string[];
  repository_ids: string[];
  expires_at?: string | null;
  allowed_ip_cidrs: string[];
}

export interface CreateAPIKeyResponse {
  client: APIClient;
  token: APIToken & { token: string };
}

// Audit log types
export type AuditActorType = "user" | "agent" | "system" | "webhook";
export type AuditResourceType =
  | "session"
  | "project"
  | "project_task"
  | "automation"
  | "issue"
  | "pm_plan"
  | "pm_decision"
  | "settings"
  | "team_member"
  | "invitation"
  | "integration"
  | "credential"
  | "user"
  | "api_client"
  | "api_token"
  | "session_review_comment"
  | "reference_document"
  | "reference_document_set"
  | "eval_task"
  | "eval_run"
  | "eval_batch"
  | "organization"
  | "preview_secret_bundle"
  | "preview_policy"
  | "code_review_policy"
  | "cli_token"
  | "org_join_token"
  | "cli_tool"
  | "organization_domain";

export interface AuditLog {
  id: number;
  org_id: string;
  actor_type: AuditActorType;
  actor_id: string;
  user_id?: string;
  action: string;
  resource_type: AuditResourceType;
  resource_id?: string;
  details?: Record<string, unknown>;
  request_id?: string;
  ip_address?: string;
  user_agent?: string;
  session_id?: string;
  project_id?: string;
  created_at: string;
}

export interface ProjectDetail {
  project: Project;
  tasks: ProjectTask[];
  attachments: ProjectAttachment[];
  specs: ProjectSpec[];
}

// --- Session file browsing types ---

export interface FileEntry {
  path: string;
  type: "file" | "dir";
  size: number;
}

export interface FileContent {
  path: string;
  content: string;
  language: string;
  truncated: boolean;
}

export interface FileLine {
  number: number;
  content: string;
}

export interface FileContextResponse {
  lines: FileLine[];
  start_line: number;
  end_line: number;
  has_more_above: boolean;
  has_more_below: boolean;
  total_lines: number;
}

// --- Eval types ---

export type EvalTaskSource = "manual" | "pr_bootstrap" | "failure_derived";
export type EvalComplexity = "trivial" | "simple" | "moderate" | "complex";
export type GraderType = "code_check" | "llm_judge";
export type EvalRunStatus =
  | "pending"
  | "running"
  | "grading"
  | "completed"
  | "failed";
export type EvalBatchStatus = "pending" | "running" | "completed" | "failed";
export type EvalBootstrapStatus =
  | "pending"
  | "running"
  | "completed"
  | "failed";
export type EvalBootstrapCandidateStatus =
  | "proposed"
  | "accepted"
  | "rejected"
  | "needs_revision";

export interface ScoringCriterion {
  name: string;
  notes: string;
  grader_type: GraderType;
  grader_config?: Record<string, unknown>;
  weight: number;
  required: boolean;
}

export interface CriterionResult {
  name: string;
  grader_type?: GraderType;
  score: number;
  pass: boolean;
  details?: string;
  reasoning?: string;
}

export interface EvalTask {
  id: string;
  org_id: string;
  repo_id: string;
  name: string;
  description: string;
  base_commit_sha: string;
  solution_commit_sha?: string;
  solution_diff?: string;
  issue_description: string;
  issue_context?: Record<string, unknown>;
  server_deploy_sha?: string;
  reference_context_set_pin_id?: string;
  org_settings_version_id?: string;
  memory_snapshot?: Record<string, unknown>;
  sandbox_image_digest?: string;
  context_overrides?: Record<string, unknown>;
  scoring_criteria: ScoringCriterion[];
  pass_threshold: number;
  source: EvalTaskSource;
  source_pr_number?: number;
  complexity: EvalComplexity;
  snapshot_broken: boolean;
  tags?: string[];
  created_by?: string;
  created_at: string;
  updated_at: string;
  archived_at?: string;
}

export interface EvalRun {
  id: string;
  task_id: string;
  org_id: string;
  batch_id?: string;
  session_id?: string;
  thread_id?: string;
  input_manifest?: Record<string, unknown>;
  model: string;
  server_deploy_sha?: string;
  reference_context_set_pin_id?: string;
  config_ref?: string;
  context_overrides?: Record<string, unknown>;
  agent_diff?: string;
  agent_trace?: Record<string, unknown>;
  token_usage?: Record<string, unknown>;
  criterion_results?: CriterionResult[];
  final_score?: number;
  passed?: boolean;
  status: EvalRunStatus;
  duration_seconds?: number;
  sandbox_id?: string;
  started_at?: string;
  completed_at?: string;
  error_message?: string;
  created_at: string;
}

export interface EvalBatch {
  id: string;
  org_id: string;
  name: string;
  status: EvalBatchStatus;
  task_count: number;
  run_count: number;
  created_by?: string;
  created_at: string;
  completed_at?: string;
}

export interface EvalBatchDetail extends EvalBatch {
  runs: EvalRun[];
  gate_decisions?: EvalReleaseGateDecision[];
}

export interface EvalBootstrapCandidate {
  id?: string;
  pr_number: number;
  pr_title: string;
  base_commit_sha: string;
  solution_commit_sha: string;
  solution_diff: string;
  issue_description: string;
  scoring_criteria: ScoringCriterion[];
  complexity: EvalComplexity;
  fitness_score: number;
  fitness_reasoning: string;
  status?: EvalBootstrapCandidateStatus;
  rejection_reason?: string;
  evidence?: Record<string, unknown>;
  warnings?: string[];
  validation_warnings?: EvalValidationWarning[];
  accepted_task_id?: string;
  created_task_id?: string;
}

export interface EvalValidationWarning {
  code: string;
  severity: "info" | "warning" | "error";
  message: string;
  suggestion?: string;
  blocking: boolean;
}

export interface EvalBootstrapRun {
  id: string;
  org_id: string;
  repo_id: string;
  status: EvalBootstrapStatus;
  candidates?: EvalBootstrapCandidate[];
  session_id?: string;
  thread_id?: string;
  created_by?: string;
  created_at: string;
  completed_at?: string;
  error_message?: string;
}

export type EvalDatasetType = "golden" | "shadow" | "adversarial";
export type EvalDatasetStatus = "active" | "archived";

export interface EvalDataset {
  id: string;
  org_id: string;
  repository_id?: string;
  name: string;
  dataset_type: EvalDatasetType;
  status: EvalDatasetStatus;
  description: string;
  source_summary: string;
  created_by_user_id?: string;
  created_at: string;
  updated_at: string;
  task_count: number;
}

export interface EvalDatasetTask {
  id: string;
  org_id: string;
  dataset_id: string;
  task_id: string;
  slice_key: string;
  created_at: string;
}

export interface EvalReleaseGate {
  id: string;
  org_id: string;
  gate_name: string;
  enabled: boolean;
  dataset_id?: string;
  min_pass_at_1: number;
  min_pass_at_k: number;
  max_policy_violations: number;
  max_regression_delta: number;
  canary_stages?: unknown;
  rollback_rules?: unknown;
  updated_by_user_id?: string;
  active: boolean;
  created_at: string;
}

export interface EvalReleaseGateDecision {
  id: string;
  org_id: string;
  batch_id: string;
  gate_id: string;
  status: "passed" | "failed" | "no_data";
  reason: string;
  metrics?: Record<string, unknown>;
  created_at: string;
}

// Lightweight signal arriving over the per-batch SSE stream. Mirrors
// models.EvalBatchUpdatedEvent. Consumers refetch the full EvalBatchDetail on
// receipt rather than reading fields from the event itself, so payload size
// stays bounded for large batches.
export interface EvalBatchUpdatedEvent {
  batch_id: string;
  org_id: string;
  status: EvalBatchStatus;
  updated_at: string;
}

// Lightweight signal arriving over the per-bootstrap-run SSE stream. Mirrors
// models.EvalBootstrapUpdatedEvent.
export interface EvalBootstrapUpdatedEvent {
  bootstrap_run_id: string;
  org_id: string;
  status: EvalBootstrapStatus;
  session_id?: string;
  updated_at: string;
}

export const evalComplexityConfig: Record<
  EvalComplexity,
  { color: string; label: string }
> = {
  trivial: { color: "bg-muted text-muted-foreground", label: "Trivial" },
  simple: {
    color: "bg-emerald-500/10 text-emerald-700 dark:text-emerald-400",
    label: "Simple",
  },
  moderate: {
    color: "bg-yellow-500/10 text-yellow-700 dark:text-yellow-400",
    label: "Moderate",
  },
  complex: {
    color: "bg-red-500/10 text-red-700 dark:text-red-400",
    label: "Complex",
  },
};

export const evalRunStatusConfig: Record<
  EvalRunStatus,
  { color: string; label: string }
> = {
  pending: { color: "bg-muted text-muted-foreground", label: "Pending" },
  running: { color: "bg-info/10 text-info", label: "Running" },
  grading: {
    color: "bg-violet-500/10 text-violet-700 dark:text-violet-400",
    label: "Grading",
  },
  completed: { color: "bg-success/10 text-success", label: "Completed" },
  failed: { color: "bg-destructive/10 text-destructive", label: "Failed" },
};

export const evalSourceConfig: Record<EvalTaskSource, { label: string }> = {
  manual: { label: "Manual" },
  pr_bootstrap: { label: "PR bootstrap" },
  failure_derived: { label: "Failure derived" },
};

// ── Usage & Billing Dashboard ──────────────────────────────────────────

export interface UsageSummary {
  org_id: string;
  period_start: string;
  period_end: string;
  total_container_minutes: number;
  total_sessions: number;
  peak_concurrent: number;
  by_capacity: CapacityBucket[];
  total_input_tokens: number;
  total_output_tokens: number;
  total_llm_cost_usd: number;
}

export interface CapacityBucket {
  cpu_limit: number;
  memory_limit_mb: number;
  disk_limit_mb: number;
  container_minutes: number;
  session_count: number;
}

export interface UsageTimeseriesBucket {
  hour_utc: string;
  user_id?: string;
  user_name?: string;
  capacity_tier?: string;
  agent_type?: string;
  model_used?: string;
  reasoning_effort?: string;
  series_key?: string;
  series_label?: string;
  total_container_minutes: number;
  total_sessions: number;
  total_container_starts: number;
  peak_concurrent: number;
  avg_duration_sec: number;
  p95_duration_sec: number;
  total_input_tokens: number;
  total_output_tokens: number;
  total_tokens: number;
  total_llm_cost_usd: number;
}

export interface UsageTimeseriesResponse {
  buckets: UsageTimeseriesBucket[];
  period_start: string;
  period_end: string;
}

export interface UsageBreakdownRow {
  key: string;
  label: string;
  total_container_minutes: number;
  total_sessions: number;
  total_container_starts: number;
  peak_concurrent: number;
  total_input_tokens: number;
  total_output_tokens: number;
  total_tokens: number;
  total_llm_cost_usd: number;
  percentage: number;
  share_of_sessions?: number;
  share_of_token_cost?: number;
  share_of_tokens?: number;
}

// Automation types
export type AutomationScheduleType = "interval" | "cron" | "none";
export interface AutomationSchedulePreview {
  next_run_at: string;
}
export type AutomationRunStatus =
  | "pending"
  | "running"
  | "completed"
  | "completed_noop"
  | "failed"
  | "skipped";
export type AutomationIdentityScope = "org" | "personal";
export type AutomationPublishPolicy = "pull_request" | "none";
// per_target continues one automation-owned session per pull request across
// runs; it requires a GitHub PR trigger and publish_policy "none". See design
// doc 125.
export type AutomationSessionContinuity = "per_run" | "per_target";
export type AutomationRunContinuationMode = "fresh" | "continued" | "reconstructed";
export type AutomationRunDispatchState = "waiting" | "executing" | "done";
export type AutomationRunHeadResolution = "authoritative" | "ambiguous" | "unresolved";
export type AutomationRunOutcomeReason =
  | "turn_completed"
  | "head_lookup_degraded"
  | "agent_failed"
  | "cancelled"
  | "awaiting_input"
  | "retries_exhausted"
  | "stale_head"
  | "duplicate_head"
  | "superseded"
  | "wait_timeout"
  | "wait_overflow"
  | "pr_closed"
  | "repository_unavailable";
export type AutomationGitHubEvent =
  | "github.pull_request.opened"
  | "github.pull_request.updated"
  | "github.pull_request.ready_for_review"
  | "github.pull_request.merged"
  | "github.check_suite.completed"
  | "github.check_run.completed"
  | "github.issue_comment.created"
  | "github.pull_request_review.submitted"
  | "github.pull_request_review_comment.created";

export type AutomationEventProvider = "github" | "pagerduty" | "linear";
export type PagerDutyEventType =
  | "incident.triggered"
  | "incident.acknowledged"
  | "incident.unacknowledged"
  | "incident.resolved"
  | "incident.reopened"
  | "incident.reassigned"
  | "incident.escalated"
  | "incident.priority_updated"
  | "incident.annotated"
  | "incident.status_update_published";
export type LinearEventType = "issue.created" | "issue.updated";
export type AutomationEventType = PagerDutyEventType | LinearEventType;

export interface PagerDutyEventTriggerFilter {
  service_ids?: string[];
  team_ids?: string[];
  statuses?: Array<"triggered" | "acknowledged" | "resolved">;
  urgencies?: Array<"high" | "low">;
  priority_names?: string[];
  incident_types?: string[];
  title_contains?: string;
  custom_fields?: Record<string, string[]>;
  cooldown_minutes?: number;
}

export interface LinearEventTriggerFilter {
  team_keys?: string[];
  team_ids?: string[];
  labels?: string[];
  tags?: string[];
  issue_types?: string[];
  state_types?: string[];
  state_names?: string[];
  priorities?: number[];
  title_contains?: string;
  cooldown_minutes?: number;
}

export type AutomationEventTriggerFilter =
  | PagerDutyEventTriggerFilter
  | LinearEventTriggerFilter;

export interface PagerDutyAutomationEventTrigger {
  id: string;
  org_id: string;
  automation_id: string;
  provider: "pagerduty";
  event_types: PagerDutyEventType[];
  filter: PagerDutyEventTriggerFilter;
  repository_id?: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface LinearAutomationEventTrigger {
  id: string;
  org_id: string;
  automation_id: string;
  provider: "linear";
  event_types: LinearEventType[];
  filter: LinearEventTriggerFilter;
  repository_id?: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export type AutomationEventTrigger =
  | PagerDutyAutomationEventTrigger
  | LinearAutomationEventTrigger;

export interface PagerDutyAutomationEventTriggerInput {
  provider: "pagerduty";
  event_types: PagerDutyEventType[];
  filter?: PagerDutyEventTriggerFilter;
  repository_id?: string;
  enabled?: boolean;
}

export interface LinearAutomationEventTriggerInput {
  provider: "linear";
  event_types: LinearEventType[];
  filter?: LinearEventTriggerFilter;
  repository_id?: string;
  enabled?: boolean;
}

export type AutomationEventTriggerInput =
  | PagerDutyAutomationEventTriggerInput
  | LinearAutomationEventTriggerInput;

export interface AutomationGitHubEventFilters {
  base_branches?: string[];
  authors?: string[];
  paths?: string[];
  labels?: string[];
  excluded_labels?: string[];
  feedback_types?: string[];
  review_states?: string[];
}

export interface Automation {
  id: string;
  org_id: string;
  repository_id?: string;
  name: string;
  goal: string;
  scope?: string;
  icon_type: "emoji";
  icon_value: string;
  agent_type?: string;
  model_override?: string;
  reasoning_effort?: Session["reasoning_effort"];
  execution_mode: string;
  max_concurrent: number;
  base_branch: string;
  identity_scope: AutomationIdentityScope;
  publish_policy: AutomationPublishPolicy;
  session_continuity?: AutomationSessionContinuity;
  pre_pr_review_loops: number;
  schedule_type: AutomationScheduleType;
  interval_value?: number;
  interval_unit?: "hours" | "days" | "weeks";
  interval_run_at?: string;
  cron_expression?: string;
  github_event_triggers?: AutomationGitHubEvent[];
  github_event_filters?: AutomationGitHubEventFilters;
  event_triggers?: AutomationEventTrigger[];
  timezone: string;
  next_run_at?: string;
  last_run_at?: string;
  enabled: boolean;
  created_by?: string;
  paused_by?: string;
  paused_at?: string;
  priority: number;
  created_at: string;
  updated_at: string;
}

export type AutomationGoalImprovementMode = "fast" | "deep";
export type AutomationGoalImprovementStatus =
  | "pending"
  | "running"
  | "completed"
  | "failed"
  | "canceled";

export interface AutomationGoalImprovementProposal {
  rationale?: string;
  changes?: string[];
  evidence?: string[];
  risks?: string[];
}

export interface AutomationGoalImprovement {
  id: string;
  org_id: string;
  automation_id?: string;
  repository_id?: string;
  mode: AutomationGoalImprovementMode;
  status: AutomationGoalImprovementStatus;
  input_name?: string;
  input_goal: string;
  input_config?: Record<string, unknown>;
  base_goal_hash: string;
  evidence_snapshot?: Record<string, unknown>;
  proposed_goal?: string;
  proposal?: AutomationGoalImprovementProposal;
  confidence?: string;
  warnings?: string[];
  error_message?: string;
  analysis_session_id?: string;
  applied_at?: string;
  created_at: string;
  updated_at: string;
}

export interface AutomationRun {
  id: string;
  automation_id: string;
  triggered_at: string;
  triggered_by: "schedule" | "manual" | "github";
  triggered_by_user_id?: string;
  scheduled_time?: string;
  provider?: AutomationEventProvider;
  provider_event_id?: string;
  trigger_context?: Record<string, unknown>;
  goal_snapshot: string;
  config_snapshot?: Record<string, unknown>;
  status: AutomationRunStatus;
  completed_at?: string;
  result_summary?: string;
  created_at: string;
  updated_at: string;
  capability_snapshot?: AgentCapabilitySnapshotItem[];
  // Compact view of the session this run spawned. Populated by the list
  // endpoint via a LATERAL join (see internal/db/automations.go); absent
  // when the run hasn't spawned a session yet (pending/skipped, or
  // mid-flight before the worker creates the session).
  session?: AutomationRunSession;
  trigger_target?: AutomationRunTriggerTarget;
  trigger_details?: AutomationRunTriggerDetails;
  // Per-target continuity fields (design doc 125). Absent on per-run rows and
  // on rows created before continuity existed.
  session_id?: string;
  thread_id?: string;
  target_id?: string;
  target_generation?: number;
  turn_number?: number;
  github_action?: string;
  head_epoch?: number;
  head_resolution?: AutomationRunHeadResolution;
  head_lookup_degraded?: boolean;
  continuation_mode?: AutomationRunContinuationMode;
  continuation_reason?: string;
  native_context?: boolean;
  previous_head_sha?: string;
  base_sha?: string;
  dispatch_state?: AutomationRunDispatchState;
  wait_reason?: "target_busy";
  outcome_reason?: AutomationRunOutcomeReason;
  superseded_by_run_id?: string;
  attempt?: number;
  restore_duration_ms?: number;
  turn_duration_ms?: number;
}

export interface AutomationRunTriggerTarget {
  repository: string;
  pull_request_number: number;
  pull_request_url: string;
  pull_request_title?: string;
  head_sha?: string;
}

export interface AutomationRunTriggerDetails {
  event: AutomationGitHubEvent;
  provider_event_id?: string;
  event_id?: string;
  dedupe_group_id?: string;
  actor?: string;
  actor_type?: string;
  bot_triggered: boolean;
}

export type AutomationOutcomeDecision =
  | "passed"
  | "changes_requested"
  | "advisory"
  | "not_applicable";

export type AutomationOutcomeSource = "agent_reported" | "legacy_inferred";

export type AutomationExternalActionType =
  | "github_review_changes_requested"
  | "github_review_approved"
  | "github_comment";

export type AutomationExternalActionVerificationStatus =
  | "reported"
  | "verified"
  | "unavailable";

export interface AutomationRunExternalAction {
  id: string;
  org_id: string;
  outcome_id: string;
  provider: string;
  action_type: AutomationExternalActionType;
  external_id?: string;
  url: string;
  verification_status: AutomationExternalActionVerificationStatus;
  created_at: string;
}

export interface AutomationRunOutcome {
  id: string;
  org_id: string;
  automation_id: string;
  automation_run_id: string;
  session_id: string;
  repository: string;
  pull_request_number: number;
  pull_request_url: string;
  pull_request_title?: string;
  head_sha?: string;
  decision: AutomationOutcomeDecision;
  reason: string;
  source: AutomationOutcomeSource;
  reported_at: string;
  created_at: string;
  external_action?: AutomationRunExternalAction;
}

export interface AutomationDecision {
  automation_id: string;
  run_id: string;
  session_id?: string;
  target: AutomationRunTriggerTarget;
  execution_status: AutomationRunStatus;
  triggered_at: string;
  completed_at?: string;
  attempt_count: number;
  outcome?: AutomationRunOutcome;
}

export interface AutomationDecisionStats {
  unique_pull_requests: number;
  unique_revisions: number;
  total_runs: number;
  evaluating: number;
  passed: number;
  changes_requested: number;
  advisory: number;
  not_applicable: number;
  outcome_not_reported: number;
  execution_failed: number;
}

// Mirrors the session publish lifecycle enums in internal/models/session_enums.go.
// Kept as a literal union so UI branches get exhaustiveness checks while only
// accepting backend-defined enum values.
export type SessionPublishState =
  | "idle"
  | "queued"
  | "pushing"
  | "succeeded"
  | "failed";

// Mirrors models.PRCreationState.
export type PRCreationState = SessionPublishState;

// Mirrors models.PRPushState.
export type PRPushState = SessionPublishState;

// Mirrors models.PRPushErrorCode.
export type PRPushErrorCode =
  | "branch_diverged"
  | "push_rejected"
  | "sandbox_auth_unavailable"
  | "generic";

// Mirrors models.BranchCreationState.
export type BranchCreationState = SessionPublishState;

export interface AutomationRunSession {
  id: string;
  title?: string;
  // Mirrors models.SessionStatus values; the row UI keys off this
  // (notably "needs_human_guidance") to choose between failure and
  // attention treatments.
  status: SessionStatus;
  diff_stats?: { added: number; removed: number; files_changed?: number };
  failure_explanation?: string;
  failure_category?: string;
  failure_next_steps?: string[];
  failure_retry_advised: boolean;
  pr_creation_state: PRCreationState;
  pr?: PRSummary;
}

export interface AutomationRunStatsBucket {
  bucket: string;
  total: number;
  completed: number;
  completed_noop: number;
  failed: number;
  skipped: number;
  running: number;
  pending: number;
  avg_duration_seconds: number;
}

export interface AutomationRunStatsTotals {
  total: number;
  completed: number;
  completed_noop: number;
  failed: number;
  skipped: number;
  running: number;
  pending: number;
  success_rate: number;
  avg_duration_seconds: number;
}

export interface AutomationRunStats {
  since: string;
  until: string;
  buckets: AutomationRunStatsBucket[];
  totals: AutomationRunStatsTotals;
}

// AutomationBulkFixupFailure names a cron automation that was resumed by a
// bulk action but whose next_run_at could not be recomputed — usually because
// cron_expression no longer parses. The row was still flipped enabled, but
// the scheduler will skip it until a user edits the expression.
export interface AutomationBulkFixupFailure {
  automation_id: string;
  reason: string;
}

// AutomationBulkResponse is the 200 OK body returned by POST /automations/bulk.
// `affected` lists the automation IDs that actually changed state (cross-org
// or deleted IDs are silently dropped). `fixup_failures` is always present but
// only populated on resume; callers should surface it so users understand why
// a "resumed" automation isn't firing.
export interface AutomationBulkResponse {
  affected: string[];
  fixup_failures: AutomationBulkFixupFailure[];
}

export interface CodeReviewSchedule {
 id: string; pull_request_id: string; repository_id: string;
 state: "idle" | "waiting" | "running" | "covered" | "paused" | "closed";
 wait_reason: string; automatic_paused: boolean; is_draft: boolean;
 head_sha: string; eligible_at: string | null; retry_at: string | null;
 first_pending_at: string | null; active_session_id: string | null;
}
export interface CodeReviewScheduledTarget {
 schedule: CodeReviewSchedule; title: string; github_pr_url: string; github_pr_number: number; github_repo: string;
}

export interface PackageRegistryCredentialSummary {
  id: string;
  repository_id: string;
  registry_url: string;
  package_scope: string;
  revision: string;
  created_at: string;
  updated_at: string;
}

export interface PackageRegistryCredentialCreateRequest {
  registry_url: string;
  package_scope: string;
  token: string;
}

export interface PackageRegistryCredentialRotateRequest {
  expected_revision: string;
  token: string;
}
