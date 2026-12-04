import { getActiveOrgId, getActiveOrgSelectionVersion, isCurrentWorkspace, ORG_MEMBERSHIP_REVOKED_EVENT, RETURNED_WORKSPACE_SETTINGS_SAVED_EVENT, WORKSPACE_CHANGED_MESSAGE } from './active-org';
import { normalizeAPIResponse } from './api-normalize';
import type { Organization, SingleResponse } from './types';

const API_BASE = process.env.NEXT_PUBLIC_API_URL || '';

export class ApiError extends Error {
  constructor(
    public code: string,
    message: string,
    public details?: unknown,
    public status?: number,
    public organizationMembershipRevoked = false,
  ) {
    super(message);
    this.name = 'ApiError';
  }
}

async function parseSuccessBody<T>(res: Response): Promise<T> {
  if (res.status === 204 || res.status === 205) {
    return undefined as T;
  }

  const text = await res.text();
  if (text.length === 0) {
    return undefined as T;
  }

  return normalizeAPIResponse(JSON.parse(text)) as T;
}

function getCSRFToken(): string {
  const match = document.cookie
    .split('; ')
    .find(row => row.startsWith('csrf_token='));
  return match ? decodeURIComponent(match.substring('csrf_token='.length)) : '';
}

// N parallel requests after a membership revocation all see the header, and
// without a guard each one would fire a fresh event → fresh toast. Collapse
// bursts into a single dispatch per short window; listeners still get woken
// up for any later revocation that lands after the window closes.
let lastRevokedDispatchAt = 0;
const REVOKED_DISPATCH_MIN_INTERVAL_MS = 1000;
function maybeDispatchRevoked(): void {
  const now = Date.now();
  if (now - lastRevokedDispatchAt < REVOKED_DISPATCH_MIN_INTERVAL_MS) return;
  lastRevokedDispatchAt = now;
  window.dispatchEvent(new CustomEvent(ORG_MEMBERSHIP_REVOKED_EVENT));
}

async function request<T>(path: string, options?: RequestInit, { rejectRevokedOrganization = false } = {}): Promise<T> {
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
    ...(options?.headers as Record<string, string>),
  };

  // Attach CSRF token on state-changing requests.
  const method = options?.method?.toUpperCase() || 'GET';
  if (method !== 'GET' && method !== 'HEAD') {
    headers['X-CSRF-Token'] = getCSRFToken();
  }

  // Only attach the active-org header on org-scoped routes. Auth endpoints
  // (login, register, logout, me, memberships) are user-scoped — they operate
  // on session/user state regardless of the selected workspace, so sending a
  // stale org id here would only give the server a way to misattribute the
  // request or echo back an irrelevant header. Creating a new org (POST
  // /api/v1/organizations) is also user-scoped: the handler runs outside
  // OrgContext, and forwarding a just-revoked active-org id would trip the
  // upstream auth middleware into emitting X-Org-Membership-Revoked *during*
  // the create flow, firing a confusing "your access changed" toast.
  const activeOrgId = getActiveOrgId();
  const isUserScopedRoute =
    path.startsWith('/api/v1/auth/') ||
    (method === 'POST' && path === '/api/v1/organizations');
  if (activeOrgId && !isUserScopedRoute) {
    headers['X-Active-Org-ID'] = activeOrgId;
  }

  const res = await fetch(`${API_BASE}${path}`, {
    ...options,
    credentials: 'include',
    headers,
  });

  const organizationMembershipRevoked = res.headers.get('X-Org-Membership-Revoked') === '1';
  if (typeof window !== 'undefined' && organizationMembershipRevoked) {
    maybeDispatchRevoked();
  }

  if (!res.ok) {
    const body = await res.json().catch(() => ({}));
    throw new ApiError(
      body?.error?.code || 'UNKNOWN',
      body?.error?.message || res.statusText,
      body?.error?.details,
      res.status,
      organizationMembershipRevoked,
    );
  }

  if (organizationMembershipRevoked && rejectRevokedOrganization) {
    throw new ApiError('ORG_MEMBERSHIP_REVOKED', 'The active organization changed during the request.', undefined, res.status, true);
  }
  return parseSuccessBody<T>(res);
}

// Older policy APIs do not echo the resolved organization. Label their reads
// with the request's tab scope for display, without treating it as verified.
async function readWorkspacePolicy<T extends object>(path: string) {
  const requestOrganizationId = getActiveOrgId();
  const result = await request<T>(path, undefined, { rejectRevokedOrganization: true });
  if (getActiveOrgId() !== requestOrganizationId) {
    throw new ApiError('CODE_REVIEW_POLICY_ORG_MISMATCH', 'The active organization changed during the request.');
  }
  return { ...result, requestOrganizationId };
}

function get<T>(path: string, options?: RequestInit): Promise<T> {
  return request<T>(path, options);
}

function timeoutSignal(timeoutMs: number, parent?: AbortSignal): AbortSignal {
  const controller = new AbortController();
  const timeout = globalThis.setTimeout(() => controller.abort(), timeoutMs);
  const abort = () => controller.abort();
  parent?.addEventListener('abort', abort, { once: true });
  controller.signal.addEventListener('abort', () => {
    globalThis.clearTimeout(timeout);
    parent?.removeEventListener('abort', abort);
  }, { once: true });
  return controller.signal;
}

function post<T>(path: string, body?: unknown, options?: RequestInit): Promise<T> {
  return request<T>(path, {
    ...options,
    method: 'POST',
    body: body ? JSON.stringify(body) : undefined,
  });
}

function patch<T>(path: string, body: unknown): Promise<T> {
  return request<T>(path, {
    method: 'PATCH',
    body: JSON.stringify(body),
  });
}

// The settings endpoint has no revision precondition. A later visit to the same
// workspace must wait for its outstanding PATCH before sending another one.
const settingsWrites = new Map<string, Promise<SingleResponse<Organization>>>();
async function updateOrganizationSettings(data: Record<string, unknown>): Promise<SingleResponse<Organization>> {
  const organization = getActiveOrgId();
  if (!organization) throw new ApiError('WORKSPACE_SELECTION_REQUIRED', 'Select a workspace before changing its settings.');
  const visit = getActiveOrgSelectionVersion();
  const send = () => {
    if (!isCurrentWorkspace(organization, visit)) throw new ApiError('AUTOSAVE_WORKSPACE_CHANGED', WORKSPACE_CHANGED_MESSAGE);
    return patch<SingleResponse<Organization>>('/api/v1/settings', data);
  };
  const previous = settingsWrites.get(organization);
  const write = previous ? previous.then(send, send) : send();
  settingsWrites.set(organization, write);
  try {
    const response = await write;
    if (response.data.id === organization && getActiveOrgId() === organization && visit !== getActiveOrgSelectionVersion()) {
      window.dispatchEvent(new CustomEvent<string>(RETURNED_WORKSPACE_SETTINGS_SAVED_EVENT, { detail: organization }));
    }
    return response;
  } finally {
    if (settingsWrites.get(organization) === write) settingsWrites.delete(organization);
  }
}

function del<T>(path: string): Promise<T> {
  return request<T>(path, { method: 'DELETE' });
}

async function uploadFile(file: File): Promise<{ url: string; file_name: string; content_type: string }> {
  const formData = new FormData();
  formData.append('file', file);

  const headers: Record<string, string> = {
    'X-CSRF-Token': getCSRFToken(),
  };
  const activeOrgId = getActiveOrgId();
  if (activeOrgId) {
    headers['X-Active-Org-ID'] = activeOrgId;
  }
  // Do NOT set Content-Type — the browser sets it with the multipart boundary.

  const res = await fetch(`${API_BASE}/api/v1/uploads`, {
    method: 'POST',
    credentials: 'include',
    headers,
    body: formData,
  });

  const organizationMembershipRevoked = res.headers.get('X-Org-Membership-Revoked') === '1';
  if (typeof window !== 'undefined' && organizationMembershipRevoked) {
    maybeDispatchRevoked();
  }

  if (!res.ok) {
    const body = await res.json().catch(() => ({}));
    throw new ApiError(
      body?.error?.code || 'UNKNOWN',
      body?.error?.message || res.statusText,
      body?.error?.details,
      res.status,
      organizationMembershipRevoked,
    );
  }

  return res.json();
}

function repositoryPolicyPath(repositoryId: string): string {
  return `/api/v1/repositories/${encodeURIComponent(repositoryId)}/code-review-policy`;
}

export const api = {
  applicationConfig: {
    get: () => get<import('./types').SingleResponse<import('./types').ApplicationConfig>>('/api/v1/application-config'),
  },
  sessionActivity: {
    recordEvent: (body: import('./session-activity-events').SessionActivityUIEvent) => post<void>('/api/v1/session-activity-events', body),
  },
  uploads: {
    upload: uploadFile,
  },
  auth: {
    providers: () => get<import('./types').SingleResponse<import('./types').AuthProviders>>('/api/v1/auth/providers'),
    me: () => get<import('./types').SingleResponse<import('./types').User>>('/api/v1/auth/me'),
    updateSettings: (body: import('./types').UserSettingsUpdateRequest) =>
      patch<import('./types').SingleResponse<import('./types').User>>('/api/v1/auth/me/settings', body),
    login: (invitation?: string) => {
      const searchParams = new URLSearchParams();
      if (invitation) searchParams.set('invitation', invitation);
      if (window.location.pathname) searchParams.set('return_to', window.location.pathname);
      const qs = searchParams.toString();
      window.location.href = `${API_BASE}/api/v1/auth/github/login${qs ? `?${qs}` : ''}`;
    },
    loginGoogle: (invitation?: string) => {
      const searchParams = new URLSearchParams();
      if (invitation) searchParams.set('invitation', invitation);
      if (window.location.pathname) searchParams.set('return_to', window.location.pathname);
      const qs = searchParams.toString();
      window.location.href = `${API_BASE}/api/v1/auth/google/login${qs ? `?${qs}` : ''}`;
    },
    loginSentry: () => {
      window.location.href = `${API_BASE}/api/v1/integrations/sentry/login`;
    },
    loginEmail: (email: string, password: string) =>
      post<import('./types').SingleResponse<import('./types').User>>('/api/v1/auth/login', { email, password }),
    register: (email: string, password: string, name: string, invitation?: string) =>
      post<import('./types').SingleResponse<import('./types').User>>('/api/v1/auth/register', { email, password, name, ...(invitation && { invitation }) }),
    claimInvitation: (token: string) =>
      post<import('./types').SingleResponse<import('./types').ClaimInvitationResponse>>('/api/v1/invitations/claim', { token }),
    setActiveOrg: (orgId: string) =>
      post('/api/v1/auth/active-org', { org_id: orgId }),
    logout: () => post('/api/v1/auth/logout'),
    memberships: () =>
      get<import('./types').SingleResponse<import('./types').MembershipsResponse>>('/api/v1/auth/memberships'),
    // (Re)send the email-verification link to the signed-in user's own
    // address. Verifying unlocks email-domain auto-join for password
    // accounts; OAuth accounts are attested by their provider already.
    sendEmailVerification: () => post<void>('/api/v1/auth/email-verifications'),
    confirmEmailVerification: (token: string) =>
      post<import('./types').SingleResponse<import('./types').ConfirmEmailVerificationResponse>>(
        '/api/v1/auth/email-verifications/confirm',
        { token },
      ),
  },
  organizations: {
    create: (name: string) =>
      post<import('./types').SingleResponse<import('./types').OrganizationCreated>>('/api/v1/organizations', { name }),
    // Workspaces the current user can join because their provider-verified
    // email domain matches an org's verified auto-join domain. User-scoped,
    // works for zero-membership users — same family as invitations.listPending.
    listJoinable: () =>
      get<import('./types').JoinableOrgsResponse>('/api/v1/orgs/joinable'),
    join: (orgId: string) =>
      post<import('./types').SingleResponse<import('./types').MembershipSummary>>(`/api/v1/orgs/${orgId}/join`),
  },
  repositories: {
    list: (opts?: { includeDisconnected?: boolean }) => {
      const qs = opts?.includeDisconnected ? '?include_disconnected=true' : '';
      return get<import('./types').ListResponse<import('./types').Repository>>(`/api/v1/repositories${qs}`);
    },
    get: (id: string) => get<import('./types').SingleResponse<import('./types').Repository>>(`/api/v1/repositories/${id}`),
    update: (id: string, data: Record<string, unknown>) =>
      patch<import('./types').SingleResponse<import('./types').Repository>>(`/api/v1/repositories/${id}`, data),
    delete: (id: string) => del(`/api/v1/repositories/${id}`),
    disconnect: (id: string) =>
      post<import('./types').SingleResponse<import('./types').Repository>>(`/api/v1/repositories/${id}/disconnect`),
    reconnect: (id: string) =>
      post<import('./types').SingleResponse<import('./types').Repository>>(`/api/v1/repositories/${id}/reconnect`),
    summary: () => get<import('./types').ListResponse<import('./types').RepoSummary>>('/api/v1/repositories/summary'),
    branches: (id: string, query?: string) =>
      get<import('./types').ListResponse<{ name: string; protected: boolean }>>(
        `/api/v1/repositories/${id}/branches${query ? `?query=${encodeURIComponent(query)}` : ''}`,
      ),
    detectPreview: (owner: string, repo: string) => get<import('./preview-types').PreviewDetectionResult>(`/api/v1/repos/${owner}/${repo}/preview/detect`),
    packageRegistryCredentials: {
      list: (repositoryId: string) =>
        get<import('./types').ListResponse<import('./types').PackageRegistryCredentialSummary>>(`/api/v1/repositories/${repositoryId}/package-registry-credentials`),
      create: (repositoryId: string, body: import('./types').PackageRegistryCredentialCreateRequest) =>
        post<import('./types').SingleResponse<import('./types').PackageRegistryCredentialSummary>>(`/api/v1/repositories/${repositoryId}/package-registry-credentials`, body),
      rotate: (repositoryId: string, credentialId: string, body: import('./types').PackageRegistryCredentialRotateRequest) =>
        request<import('./types').SingleResponse<import('./types').PackageRegistryCredentialSummary>>(`/api/v1/repositories/${repositoryId}/package-registry-credentials/${credentialId}`, { method: 'PUT', body: JSON.stringify(body) }),
      delete: (repositoryId: string, credentialId: string, expectedRevision: string) =>
        del<void>(`/api/v1/repositories/${repositoryId}/package-registry-credentials/${credentialId}?expected_revision=${encodeURIComponent(expectedRevision)}`),
    },
    previewSecretBundles: {
      list: (id: string) =>
        get<import('./types').ListResponse<import('./types').PreviewSecretBundleSummary>>(`/api/v1/repositories/${id}/preview-secret-bundles`),
      upsert: (id: string, body: import('./types').PreviewSecretBundleUpsertRequest) =>
        post<import('./types').SingleResponse<import('./types').PreviewSecretBundleSummary>>(`/api/v1/repositories/${id}/preview-secret-bundles`, body),
      patch: (bundleId: string, body: import('./types').PreviewSecretBundlePatchRequest) =>
        patch<import('./types').SingleResponse<import('./types').PreviewSecretBundleSummary>>(`/api/v1/preview-secret-bundles/${bundleId}`, body),
      test: (bundleId: string) =>
        post<import('./types').SingleResponse<import('./types').PreviewSecretBundleTestResult>>(`/api/v1/preview-secret-bundles/${bundleId}/test`),
      reveal: (bundleId: string) =>
        post<import('./types').SingleResponse<import('./types').PreviewSecretBundleRevealResult>>(`/api/v1/preview-secret-bundles/${bundleId}/reveal`),
      delete: (id: string, name: string) =>
        del(`/api/v1/repositories/${id}/preview-secret-bundles/${encodeURIComponent(name)}`),
    },
  },
  codeReviews: {
    list: (params?: {
      repository_id?: string;
      decision?: import('./types').CodeReviewDecision;
      outcome?: import('./types').CodeReviewListOutcome;
      activity_status?: import('./types').CodeReviewActivityStatus;
      status?: import('./types').CodeReviewSessionStatus;
      risk?: "acceptable" | "needs_review";
      reason?: import('./code-review-reasons').CodeReviewReasonCode;
      author?: string;
      search?: string;
      created_after?: string;
      created_before?: string;
      sort_by?: "pull_request" | "outcome" | "risk" | "run_status" | "repository" | "completed";
      sort_order?: "asc" | "desc";
      limit?: number;
      cursor?: string;
    }) => {
      const searchParams = new URLSearchParams();
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      if (params?.decision) searchParams.set('decision', params.decision);
      if (params?.outcome) searchParams.set('outcome', params.outcome);
      if (params?.activity_status) searchParams.set('activity_status', params.activity_status);
      if (params?.status) searchParams.set('status', params.status);
      if (params?.risk) searchParams.set('risk', params.risk);
      if (params?.reason) searchParams.set('reason', params.reason);
      if (params?.author) searchParams.set('author', params.author);
      if (params?.search) searchParams.set('search', params.search);
      if (params?.created_after) searchParams.set('created_after', params.created_after);
      if (params?.created_before) searchParams.set('created_before', params.created_before);
      if (params?.sort_by) searchParams.set('sort_by', params.sort_by);
      if (params?.sort_order) searchParams.set('sort_order', params.sort_order);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').CodeReviewListItem>>(`/api/v1/code-reviews${qs ? `?${qs}` : ''}`);
    },
    stats: (params?: {
      repository_id?: string;
      decision?: import('./types').CodeReviewDecision;
      outcome?: import('./types').CodeReviewListOutcome;
      activity_status?: import('./types').CodeReviewActivityStatus;
      status?: import('./types').CodeReviewSessionStatus;
      risk?: "acceptable" | "needs_review";
      reason?: import('./code-review-reasons').CodeReviewReasonCode;
      author?: string;
      search?: string;
      created_after?: string;
      created_before?: string;
    }) => {
      const searchParams = new URLSearchParams();
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      if (params?.decision) searchParams.set('decision', params.decision);
      if (params?.outcome) searchParams.set('outcome', params.outcome);
      if (params?.activity_status) searchParams.set('activity_status', params.activity_status);
      if (params?.status) searchParams.set('status', params.status);
      if (params?.risk) searchParams.set('risk', params.risk);
      if (params?.reason) searchParams.set('reason', params.reason);
      if (params?.author) searchParams.set('author', params.author);
      if (params?.search) searchParams.set('search', params.search);
      if (params?.created_after) searchParams.set('created_after', params.created_after);
      if (params?.created_before) searchParams.set('created_before', params.created_before);
      const qs = searchParams.toString();
      return get<import('./types').SingleResponse<import('./types').CodeReviewStats>>(`/api/v1/code-reviews/stats${qs ? `?${qs}` : ''}`);
    },
    analytics: (params?: {
      repository_id?: string;
      author_sort_by?: "author" | "reviews" | "approved" | "not_approved" | "approval_rate" | "first_round" | "median_rounds" | "median_additions" | "median_deletions";
      author_sort_order?: "asc" | "desc";
      created_after?: string;
      created_before?: string;
      include_trend?: boolean;
      trend_span_seconds?: number;
      trend_current_start?: string;
      trend_current_end?: string;
      trend_previous_start?: string;
      trend_previous_end?: string;
    }) => {
      const searchParams = new URLSearchParams();
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      if (params?.author_sort_by) searchParams.set('author_sort_by', params.author_sort_by);
      if (params?.author_sort_order) searchParams.set('author_sort_order', params.author_sort_order);
      if (params?.created_after) searchParams.set('created_after', params.created_after);
      if (params?.created_before) searchParams.set('created_before', params.created_before);
      if (params?.include_trend !== undefined) searchParams.set('include_trend', String(params.include_trend));
      if (params?.trend_span_seconds !== undefined) searchParams.set('trend_span_seconds', String(params.trend_span_seconds));
      for (const name of ['trend_current_start', 'trend_current_end', 'trend_previous_start', 'trend_previous_end'] as const) {
        if (params?.[name]) searchParams.set(name, params[name]);
      }
      const qs = searchParams.toString();
      return get<import('./types').SingleResponse<import('./types').CodeReviewAnalytics>>(`/api/v1/code-reviews/analytics${qs ? `?${qs}` : ''}`);
    },
    promptExamples: () => get<import('./types').SingleResponse<import('./types').CodeReviewPromptExamplesResponse>>('/api/v1/code-reviews/prompt-examples'),
    policyEvent: (body: import('./types').CodeReviewPolicyAnalyticsEvent) => post<void>('/api/v1/code-reviews/policy-events', body),
    get: (sessionId: string) =>
      get<import('./types').SingleResponse<import('./types').CodeReviewListItem>>(`/api/v1/code-reviews/${sessionId}`),
    evidence: (sessionId: string) =>
      get<import('./types').SingleResponse<import('./types').CodeReviewEvidence>>(`/api/v1/code-reviews/${sessionId}/evidence`),
    assessment: (assessmentId: string) =>
      get<import('./types').SingleResponse<import('./types').CodeReviewAssessmentDetail>>(`/api/v1/code-review-assessments/${assessmentId}`),
    assessmentEvidence: (assessmentId: string) =>
      get<import('./types').SingleResponse<import('./types').CodeReviewAssessmentEvidence>>(`/api/v1/code-review-assessments/${assessmentId}/evidence`),
    disputes: (sessionId: string, cursor?: string) =>
      get<import('./types').ListResponse<import('./types').CodeReviewDispute>>(`/api/v1/code-reviews/${sessionId}/disputes${cursor ? `?cursor=${encodeURIComponent(cursor)}` : ''}`),
    createDispute: (sessionId: string, body: { body: string; contested_reason_codes?: string[] }) =>
      post<import('./types').SingleResponse<import('./types').CodeReviewDispute>>(`/api/v1/code-reviews/${sessionId}/disputes`, body),
    escalateDispute: (disputeId: string, note?: string) =>
      post<import('./types').SingleResponse<import('./types').CodeReviewDispute>>(`/api/v1/code-review-disputes/${disputeId}/escalate`, { note }),
    disputeQueue: (params?: { adjudication_status?: import('./types').CodeReviewDisputeAdjudicationStatus; repository_id?: string; direction?: import('./types').CodeReviewDisputeDirection; cursor?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.adjudication_status) searchParams.set('adjudication_status', params.adjudication_status);
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      if (params?.direction) searchParams.set('direction', params.direction);
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').CodeReviewDispute>>(`/api/v1/code-review-disputes${qs ? `?${qs}` : ''}`);
    },
    adjudicateDispute: (disputeId: string, body: { expected_version: number; adjudication_status?: "upheld" | "rejected" | "needs_context"; adjudication_note?: string; policy_owner_active_seconds?: number; trust_override?: boolean }) =>
      patch<import('./types').SingleResponse<import('./types').CodeReviewDispute>>(`/api/v1/code-review-disputes/${disputeId}`, body),
    retry: (sessionId: string) =>
      post<import('./types').SingleResponse<import('./types').CodeReviewRetryResult>>(`/api/v1/code-reviews/${sessionId}/retry`),
    getPolicy: async () => {
      const response = await readWorkspacePolicy<import('./types').SingleResponse<import('./types').CodeReviewResolvedPolicy>>('/api/v1/code-review-policies');
      if (response.data.org_id !== undefined && response.requestOrganizationId !== null && response.data.org_id !== response.requestOrganizationId) {
        throw new ApiError('CODE_REVIEW_POLICY_ORG_MISMATCH', 'The request resolved to a different organization.');
      }
      return response;
    },
    getRepositoryPolicy: (repositoryId: string) =>
      get<import('./types').SingleResponse<import('./types').RepositoryReviewPolicy>>(repositoryPolicyPath(repositoryId)),
    patchRepositoryPolicy: (repositoryId: string, body: import('./types').RepositoryPolicyPatch) =>
      patch<import('./types').SingleResponse<import('./types').RepositoryReviewPolicy>>(repositoryPolicyPath(repositoryId), body),
    applyRepositoryPolicyRevision: (repositoryId: string, revision: import('./types').RepositoryPolicyRevision, versionId?: string, preview = false) => {
      const action = versionId ? `versions/${encodeURIComponent(versionId)}/restore` : 'reset';
      return post<import('./types').SingleResponse<import('./types').RepositoryReviewPolicy>>(
        `${repositoryPolicyPath(repositoryId)}/${action}${preview ? '/preview' : ''}`,
        { expected_revision: revision },
      );
    },
    listRepositoryPolicyVersions: (repositoryId: string, cursor?: string) =>
      get<import('./types').ListResponse<import('./types').RepositoryPolicyVersion>>(
        `${repositoryPolicyPath(repositoryId)}/versions?limit=20${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}`,
      ),
    compareRepositoryPolicyVersions: (repositoryId: string, newerId: string, olderId: string) => {
      const searchParams = new URLSearchParams({ newer_id: newerId, older_id: olderId });
      return get<import('./types').SingleResponse<import('./types').RepositoryPolicyComparison>>(
        `${repositoryPolicyPath(repositoryId)}/compare?${searchParams.toString()}`,
      );
    },
    listPolicyVersions: (params?: { limit?: number; cursor?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.limit) searchParams.set('limit', String(params.limit));
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      const qs = searchParams.toString();
      return readWorkspacePolicy<import('./types').ListResponse<import('./types').CodeReviewPolicyVersionSummary>>(`/api/v1/code-review-policies/versions${qs ? `?${qs}` : ''}`);
    },
    comparePolicyVersions: (newerId: string, olderId: string) => {
      const searchParams = new URLSearchParams({ newer_id: newerId, older_id: olderId });
      return readWorkspacePolicy<import('./types').SingleResponse<import('./types').CodeReviewPolicyComparison>>(`/api/v1/code-review-policies/compare?${searchParams.toString()}`);
    },
    restorePolicyVersion: (policyId: string, expectedVersion: number) =>
      post<import('./types').SingleResponse<import('./types').CodeReviewPolicyRestoreResult>>(`/api/v1/code-review-policies/versions/${policyId}/restore`, {
        expected_version: expectedVersion,
      }),
    getGitHubTrigger: (repositoryId: string) =>
      get<import('./types').SingleResponse<import('./types').CodeReviewGitHubTriggerResponse>>(
        `/api/v1/code-review-github-trigger?repository_id=${encodeURIComponent(repositoryId)}`,
      ),
    listGitHubTriggers: () =>
      get<import('./types').ListResponse<import('./types').CodeReviewGitHubTriggerResponse>>(
        '/api/v1/code-review-github-triggers',
      ),
    setupGitHubTrigger: (repositoryId: string) =>
      post<import('./types').SingleResponse<import('./types').CodeReviewGitHubTriggerResponse>>(
        '/api/v1/code-review-github-trigger/setup',
        { repository_id: repositoryId },
      ),
    deleteGitHubTrigger: (repositoryId: string) =>
      del<void>(`/api/v1/code-review-github-trigger?repository_id=${encodeURIComponent(repositoryId)}`),
    pendingSchedules: (cursor?: string, limit = 25) => readWorkspacePolicy<import('./types').ListResponse<import('./types').CodeReviewScheduledTarget>>(`/api/v1/code-review-targets?limit=${limit}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}`),
    requestReview: (prID: string, body: { request_id: string; mode: 'review_now' | 'recheck' | 'force_fresh'; reason?: string; override_size_limits?: boolean; override_review_session_id?: string; use_review_history?: boolean }) =>
      post<import('./types').SingleResponse<import('./types').CodeReviewRequestResponse>>(`/api/v1/pull-requests/${prID}/code-review/requests`, body),
    reviewNow: (prID: string, requestID: string) => api.codeReviews.requestReview(prID, { request_id: requestID, mode: 'review_now' }),
    pauseSchedule: (prID: string, paused: boolean) => request<import('./types').SingleResponse<import('./types').CodeReviewSchedule>>(`/api/v1/pull-requests/${prID}/code-review`, { method: 'PATCH', body: JSON.stringify({ automatic_paused: paused }) }),
    patchPolicy: (organizationId: string, body: { config: import('./code-review-autosave').PolicyPatch; expected_version: number; source?: import('./types').CodeReviewPolicyEditSource }) =>
      request<import('./types').SingleResponse<import('./types').CodeReviewPolicyRecord>>(
        `/api/v1/organizations/${encodeURIComponent(organizationId)}/code-review-policy`,
        { method: 'PATCH', body: JSON.stringify(body) },
      ),
    updatePolicy: (body: { config: import('./types').CodeReviewPolicyConfig; source?: import('./types').CodeReviewPolicyEditSource }) =>
      request<import('./types').SingleResponse<import('./types').CodeReviewPolicyRecord>>('/api/v1/code-review-policies', {
        method: 'PUT',
        body: JSON.stringify(body),
      }),
  },
  pullRequests: {
    getHealth: (id: string) => get<import('./types').SingleResponse<import('./types').PullRequestHealthResponse>>(`/api/v1/pull-requests/${id}/health`),
    getFeedbackFollowThrough: (id: string) => get<import('./types').SingleResponse<import('./types').PullRequestFeedbackState>>(`/api/v1/pull-requests/${id}/feedback-follow-through`),
    updateFeedbackFollowThrough: (id: string, monitoring: import('./types').PRFeedbackMonitoring) => patch<import('./types').SingleResponse<import('./types').PullRequestFeedbackState>>(`/api/v1/pull-requests/${id}/feedback-follow-through`, { monitoring }),
    retryFeedbackBatch: (id: string, batchId: string) => post<import('./types').SingleResponse<import('./types').PullRequestFeedbackState>>(`/api/v1/pull-requests/${id}/feedback-follow-through/${batchId}/retry`, {}),
    fixTests: (id: string, body?: import('./types').PullRequestRepairRequest) => post<import('./types').SingleResponse<import('./types').PullRequestRepairResponse>>(`/api/v1/pull-requests/${id}/repair/fix-tests`, body ?? {}),
    resolveConflicts: (id: string, body?: import('./types').PullRequestRepairRequest) => post<import('./types').SingleResponse<import('./types').PullRequestRepairResponse>>(`/api/v1/pull-requests/${id}/repair/resolve-conflicts`, body ?? {}),
    merge: (id: string) => post<import('./types').SingleResponse<import('./types').PullRequestMergeResponse>>(`/api/v1/pull-requests/${id}/merge`),
    queueMergeWhenReady: (id: string) => post<import('./types').SingleResponse<import('./types').PullRequestMergeWhenReadyStatus>>(`/api/v1/pull-requests/${id}/merge-when-ready`),
    cancelMergeWhenReady: (id: string) => del<import('./types').SingleResponse<import('./types').PullRequestMergeWhenReadyStatus>>(`/api/v1/pull-requests/${id}/merge-when-ready`),
  },
  previews: {
    current: {
      list: (params?: { repository_id?: string; scope?: 'running' | 'resumable' | 'attention' | 'recent'; pinned?: boolean; q?: string; limit?: number; cursor?: string }) => {
        const searchParams = new URLSearchParams();
        if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
        if (params?.scope) searchParams.set('scope', params.scope);
        if (params?.pinned !== undefined) searchParams.set('pinned', String(params.pinned));
        if (params?.q) searchParams.set('q', params.q);
        if (params?.limit) searchParams.set('limit', String(params.limit));
        if (params?.cursor) searchParams.set('cursor', params.cursor);
        const query = searchParams.toString();
        return get<import('./types').ListResponse<import('./types').PreviewCurrentResponse> & { meta: import('./types').PreviewListMeta }>(`/api/v1/previews/current${query ? `?${query}` : ''}`);
      },
      get: (id: string) =>
        get<import('./types').SingleResponse<import('./types').PreviewCurrentResponse>>(`/api/v1/previews/current/${id}`),
      history: (id: string, params?: { limit?: number; cursor?: string }) => {
        const searchParams = new URLSearchParams();
        if (params?.limit) searchParams.set('limit', String(params.limit));
        if (params?.cursor) searchParams.set('cursor', params.cursor);
        const query = searchParams.toString();
        return get<import('./types').ListResponse<unknown>>(`/api/v1/previews/current/${id}/history${query ? `?${query}` : ''}`);
      },
      startLatest: (id: string, body?: { restart?: boolean; ttl_seconds?: number }) =>
        post<import('./types').SingleResponse<import('./types').PreviewCurrentResponse>>(`/api/v1/previews/current/${id}/start-latest`, body ?? {}),
      restart: (id: string, body?: { restart?: boolean; ttl_seconds?: number }) =>
        post<import('./types').SingleResponse<import('./types').PreviewCurrentResponse>>(`/api/v1/previews/current/${id}/restart`, body ?? {}),
      stop: (id: string) =>
        post<import('./types').SingleResponse<import('./types').PreviewCurrentResponse>>(`/api/v1/previews/current/${id}/stop`),
    },
    list: (params?: { repository_id?: string; branch?: string; status?: string; scope?: 'running' | 'resumable' | 'recent'; q?: string; limit?: number; cursor?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      if (params?.branch) searchParams.set('branch', params.branch);
      if (params?.status) searchParams.set('status', params.status);
      if (params?.scope) searchParams.set('scope', params.scope);
      if (params?.q) searchParams.set('q', params.q);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      const query = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').BranchPreviewResponse> & { meta: import('./types').PreviewListMeta }>(`/api/v1/previews${query ? `?${query}` : ''}`);
    },
    create: (body: import('./types').BranchPreviewCreateRequest) =>
      post<import('./types').SingleResponse<import('./types').BranchPreviewResponse>>('/api/v1/previews', body),
    configOptions: (params: { repository_id: string; branch?: string; commit_sha?: string; preview_config_name?: string }) => {
      const searchParams = new URLSearchParams({ repository_id: params.repository_id });
      if (params.branch) searchParams.set('branch', params.branch);
      if (params.commit_sha) searchParams.set('commit_sha', params.commit_sha);
      if (params.preview_config_name) searchParams.set('preview_config_name', params.preview_config_name);
      return get<import('./types').SingleResponse<import('./types').BranchPreviewConfigOptions>>(`/api/v1/previews/configs?${searchParams.toString()}`);
    },
    resolveLink: (type: 'target' | 'pull_request', slug: string) =>
      get<import('./types').SingleResponse<import('./types').BranchPreviewResponse>>(`/api/v1/previews/links/${type}/${slug}`),
    get: (id: string) =>
      get<import('./types').SingleResponse<import('./types').BranchPreviewResponse>>(`/api/v1/previews/${id}`),
    getPullRequest: (owner: string, repo: string, number: string | number, params?: { intent?: 'open' | 'status' | 'diagnose' }) => {
      const searchParams = new URLSearchParams();
      if (params?.intent) searchParams.set('intent', params.intent);
      const qs = searchParams.toString();
      return get<import('./types').SingleResponse<import('./types').BranchPreviewResponse>>(`/api/v1/previews/github/${encodeURIComponent(owner)}/${encodeURIComponent(repo)}/pull/${number}${qs ? `?${qs}` : ''}`);
    },
    restart: (id: string, body?: { start_latest?: boolean }) =>
      post<import('./types').SingleResponse<import('./types').BranchPreviewResponse>>(`/api/v1/previews/${id}/restart`, body ?? {}),
    startLatest: (id: string) =>
      post<import('./types').SingleResponse<import('./types').BranchPreviewResponse>>(`/api/v1/previews/${id}/start-latest`),
    stop: (id: string) =>
      post<import('./types').SingleResponse<import('./types').BranchPreviewResponse>>(`/api/v1/previews/${id}/stop`),
    bootstrap: (id: string) =>
      post<import('./types').SingleResponse<{ token: string; preview_id: string }>>(`/api/v1/previews/${id}/bootstrap`),
    policies: {
      list: () => get<import('./types').ListResponse<import('./types').PreviewPolicySummary>>('/api/v1/previews/policies'),
      update: (repositoryId: string, body: {
        auto_mode?: 'off' | 'warm' | 'on';
        session_prewarm_mode?: 'off' | 'cache' | 'smart';
        session_prewarm_untrusted_fork?: boolean;
        pr_preview_surfaces_enabled?: boolean;
        github_pr_comment_enabled?: boolean;
        github_commit_status_enabled?: boolean;
        preview_config_name?: string;
      }) =>
        request<import('./types').SingleResponse<unknown>>(`/api/v1/repositories/${repositoryId}/preview-policy`, {
          method: 'PUT',
          body: JSON.stringify(body),
        }),
      testPreview: (repositoryId: string, body?: { preview_config_name?: string }) =>
        post<import('./types').SingleResponse<import('./types').BranchPreviewResponse>>(
          `/api/v1/repositories/${repositoryId}/preview-policy/test-preview`,
          body ?? {},
        ),
    },
  },
  apiKeys: {
    create: (body: import('./types').CreateAPIKeyRequest) =>
      post<import('./types').SingleResponse<import('./types').CreateAPIKeyResponse>>('/api/v1/api-keys', body),
    listClients: () =>
      get<import('./types').ListResponse<import('./types').APIClient>>('/api/v1/api-keys'),
    updateClient: (id: string, body: Partial<Pick<import('./types').APIClient, 'name' | 'description' | 'status'>>) =>
      patch<import('./types').SingleResponse<import('./types').APIClient>>(`/api/v1/api-keys/${id}`, body),
    disableClient: (id: string) =>
      del<void>(`/api/v1/api-keys/${id}`),
    listTokens: (clientId: string) =>
      get<import('./types').ListResponse<import('./types').APIToken>>(`/api/v1/api-keys/${clientId}/tokens`),
    createToken: (clientId: string, body: import('./types').CreateAPITokenRequest) =>
      post<import('./types').SingleResponse<import('./types').APIToken & { token: string }>>(`/api/v1/api-keys/${clientId}/tokens`, body),
    revokeToken: (clientId: string, tokenId: string) =>
      del<void>(`/api/v1/api-keys/${clientId}/tokens/${tokenId}`),
  },
  sessionComposer: {
    files: (repositoryId: string, branch: string, query: string) => {
      const searchParams = new URLSearchParams({ repository_id: repositoryId, q: query });
      if (branch) {
        searchParams.set("branch", branch);
      }
      return get<import('./types').ListResponse<import('./types').SessionInputReference>>(`/api/v1/session-composer/files?${searchParams.toString()}`);
    },
    slashCommands: (params: { agentType: string; query?: string; repositoryId?: string; branch?: string }) => {
      const searchParams = new URLSearchParams({ agent_type: params.agentType });
      if (params.query) searchParams.set("q", params.query);
      if (params.repositoryId) searchParams.set("repository_id", params.repositoryId);
      if (params.branch) searchParams.set("branch", params.branch);
      return get<import('./types').SlashCommandListResponse>(`/api/v1/session-composer/slash-commands?${searchParams.toString()}`);
    },
    slashCommandDetail: (params: { agentType: string; name: string; repositoryId: string; branch?: string }) => {
      const searchParams = new URLSearchParams({
        agent_type: params.agentType,
        name: params.name,
        repository_id: params.repositoryId,
      });
      if (params.branch) searchParams.set("branch", params.branch);
      return get<import('./types').SlashCommandDetailResponse>(`/api/v1/session-composer/slash-commands/details?${searchParams.toString()}`);
    },
  },
  issues: {
    list: (params?: { status?: string; source?: string; severity?: string; sort?: string; cursor?: string; limit?: number }) => {
      const searchParams = new URLSearchParams();
      if (params?.status) searchParams.set('status', params.status);
      if (params?.source) searchParams.set('source', params.source);
      if (params?.severity) searchParams.set('severity', params.severity);
      if (params?.sort) searchParams.set('sort', params.sort);
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').Issue>>(`/api/v1/issues${qs ? `?${qs}` : ''}`);
    },
    get: (id: string) => get<import('./types').SingleResponse<import('./types').Issue>>(`/api/v1/issues/${id}`),
    triggerFix: (issueId: string, options?: { agent_type?: string; autonomy_level?: string; token_mode?: string; message?: string }) =>
      post<import('./types').SingleResponse<import('./types').Session>>(`/api/v1/issues/${issueId}/fix`, options),
  },
  referenceDocuments: {
    listDocuments: () =>
      get<import('./types').ListResponse<import('./types').ReferenceDocument>>('/api/v1/reference-documents'),
    getDocument: (docId: string) =>
      get<import('./types').SingleResponse<import('./types').ReferenceDocument>>(`/api/v1/reference-documents/${docId}`),
    createDocument: (body: { title: string; content?: string; doc_type?: string; source_type?: string; source_url?: string; source_id?: string; source_meta?: Record<string, unknown> }) =>
      post<import('./types').SingleResponse<import('./types').ReferenceDocument>>('/api/v1/reference-documents', body),
    updateDocument: (docId: string, body: Record<string, unknown>) =>
      patch<import('./types').SingleResponse<import('./types').ReferenceDocument>>(`/api/v1/reference-documents/${docId}`, body),
    deleteDocument: (docId: string) =>
      del(`/api/v1/reference-documents/${docId}`),
  },
  sessions: {
    list: (params?: { status?: string; cursor?: string; limit?: number; repository_id?: string; triggered_by_user_id?: string; triggered_by_user_ids?: string[]; search?: string; include_archived?: boolean; only_archived?: boolean }) => {
      const searchParams = new URLSearchParams();
      if (params?.status) searchParams.set('status', params.status);
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      if (params?.triggered_by_user_ids?.length) searchParams.set('triggered_by_user_ids', params.triggered_by_user_ids.join(','));
      if (params?.triggered_by_user_id) searchParams.set('triggered_by_user_id', params.triggered_by_user_id);
      if (params?.search) searchParams.set('search', params.search);
      if (params?.only_archived) searchParams.set('only_archived', 'true');
      else if (params?.include_archived) searchParams.set('include_archived', 'true');
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').SessionListItem>>(`/api/v1/sessions${qs ? `?${qs}` : ''}`);
    },
    counts: (params?: { repository_id?: string; triggered_by_user_id?: string; triggered_by_user_ids?: string[] }) => {
      const searchParams = new URLSearchParams();
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      if (params?.triggered_by_user_ids?.length) searchParams.set('triggered_by_user_ids', params.triggered_by_user_ids.join(','));
      if (params?.triggered_by_user_id) searchParams.set('triggered_by_user_id', params.triggered_by_user_id);
      const qs = searchParams.toString();
      return get<import('./types').SingleResponse<import('./types').SessionCounts>>(`/api/v1/sessions/counts${qs ? `?${qs}` : ''}`);
    },
    recordView: (sessionId: string) => post<{ status: string }>(`/api/v1/sessions/${sessionId}/view`, {}),
    get: (id: string) => get<import('./types').SingleResponse<import('./types').SessionDetail>>(`/api/v1/sessions/${id}`),
    getDiff: (id: string, changesetId?: string) => get<import('./types').SingleResponse<import('./types').SessionDiff>>(
      `/api/v1/sessions/${id}/diff${changesetId ? `?changeset_id=${encodeURIComponent(changesetId)}` : ''}`,
      { cache: 'no-store' },
    ),
    update: (id: string, body: { title: string }) =>
      patch<import('./types').SingleResponse<import('./types').Session>>(`/api/v1/sessions/${id}`, body),
    getLogs: (sessionId: string) => get<import('./types').ListResponse<import('./types').SessionLog>>(`/api/v1/sessions/${sessionId}/logs`),
    getLogDetail: (sessionId: string, logId: number) =>
      get<import('./types').SingleResponse<import('./types').SessionLogDetail>>(`/api/v1/sessions/${sessionId}/logs/${logId}`),
    getTimeline: (sessionId: string) => get<import('./types').ListResponse<import('./types').SessionTimelineEntry>>(`/api/v1/sessions/${sessionId}/timeline`),
    getPR: (sessionId: string, changesetId?: string) => get<import('./types').SingleResponse<import('./types').PullRequest | null>>(
      `/api/v1/sessions/${sessionId}/pr${changesetId ? `?changeset_id=${encodeURIComponent(changesetId)}` : ''}`,
    ),
    listChangesets: (sessionId: string) =>
      get<import('./types').ListResponse<import('./types').ChangesetSummary>>(`/api/v1/sessions/${sessionId}/changesets`),
    createChangeset: (sessionId: string, body: { title: string; summary?: string; stacked_on_changeset_id?: string }) =>
      post<import('./types').SingleResponse<import('./types').ChangesetSummary>>(`/api/v1/sessions/${sessionId}/changesets`, body),
    updateChangeset: (sessionId: string, changesetId: string, body: { title?: string; summary?: string }) =>
      patch<import('./types').SingleResponse<import('./types').ChangesetSummary>>(`/api/v1/sessions/${sessionId}/changesets/${changesetId}`, body),
    publishChangeset: (sessionId: string, changesetId: string) =>
      post<{ status: string; job_id?: string }>(`/api/v1/sessions/${sessionId}/changesets/${changesetId}/publish`),
    publishChangesetStack: (sessionId: string) =>
      post<{
        status: string;
        publications: Array<{
          changeset_id: string;
          status: string;
          publication_id?: string | null;
          error_code?: string;
          reason?: string | null;
        }>;
      }>(`/api/v1/sessions/${sessionId}/changesets/publish-stack`),
    restackChangesetDescendants: (sessionId: string, changesetId: string) =>
      post<{ status: string; job_id: string }>(`/api/v1/sessions/${sessionId}/changesets/${changesetId}/restack-descendants`),
    confirmChangesetRestack: (sessionId: string, changesetId: string) =>
      post<{ status: string }>(`/api/v1/sessions/${sessionId}/changesets/${changesetId}/confirm-restack`),
    createPR: (sessionId: string, options?: { draft?: boolean; authorMode?: 'auto' | 'user' | 'app'; resumeToken?: string; mergeWhenReady?: boolean; changesetId?: string }) =>
      post<{ status: string }>(`/api/v1/sessions/${sessionId}/pr${options?.changesetId ? `?changeset_id=${encodeURIComponent(options.changesetId)}` : ''}`, options ? {
        ...(options.draft !== undefined ? { draft: options.draft } : {}),
        ...(options.authorMode ? { author_mode: options.authorMode } : {}),
        ...(options.resumeToken ? { resume_token: options.resumeToken } : {}),
        ...(options.mergeWhenReady ? { merge_when_ready: true } : {}),
      } : undefined),
    createBranch: (sessionId: string, options?: { authorMode?: 'auto' | 'user' | 'app'; resumeToken?: string }) =>
      post<{ status: string }>(`/api/v1/sessions/${sessionId}/branch`, options ? {
        ...(options.authorMode ? { author_mode: options.authorMode } : {}),
        ...(options.resumeToken ? { resume_token: options.resumeToken } : {}),
      } : undefined),
    pushChangesToPR: (sessionId: string, options?: { authorMode?: 'auto' | 'user' | 'app'; resumeToken?: string; changesetId?: string }) =>
      post<{ status: string }>(`/api/v1/sessions/${sessionId}/pr/push${options?.changesetId ? `?changeset_id=${encodeURIComponent(options.changesetId)}` : ''}`, options ? {
        ...(options.authorMode ? { author_mode: options.authorMode } : {}),
        ...(options.resumeToken ? { resume_token: options.resumeToken } : {}),
      } : undefined),
    getQuestions: (sessionId: string) => get<import('./types').ListResponse<import('./types').SessionQuestion>>(`/api/v1/sessions/${sessionId}/questions`),
    answerQuestion: (sessionId: string, questionId: string, answer: string) =>
      post<import('./types').SingleResponse<import('./types').SessionQuestion>>(`/api/v1/sessions/${sessionId}/questions/${questionId}/answer`, { answer }),
    getHumanInputRequests: (sessionId: string, params?: { status?: string; threadId?: string | null }) => {
      const searchParams = new URLSearchParams();
      if (params?.status) searchParams.set('status', params.status);
      if (params?.threadId) searchParams.set('thread_id', params.threadId);
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').HumanInputRequest>>(`/api/v1/sessions/${sessionId}/human-input-requests${qs ? `?${qs}` : ''}`);
    },
    answerHumanInputRequest: (sessionId: string, requestId: string, body: import('./types').HumanInputAnswerBody) =>
      post<import('./types').SingleResponse<import('./types').HumanInputRequest>>(`/api/v1/sessions/${sessionId}/human-input-requests/${requestId}/answer`, body),
    cancelHumanInputRequest: (sessionId: string, requestId: string) =>
      post<import('./types').SingleResponse<import('./types').HumanInputRequest>>(`/api/v1/sessions/${sessionId}/human-input-requests/${requestId}/cancel`, {}),
    createManual: (body: { message: string; images?: string[]; references?: import('./types').SessionInputReference[]; commands?: import('./types').SessionInputCommand[]; agent_type?: string; model?: string; reasoning_effort?: 'low' | 'medium' | 'high' | 'xhigh' | 'max'; autonomy_level?: string; token_mode?: string; repository_id?: string; branch?: string; linear_private?: boolean; linear_state_sync_disabled?: boolean }) =>
      post<import('./types').SingleResponse<import('./types').Session>>('/api/v1/sessions/manual', body),
    getMessages: (sessionId: string) =>
      get<import('./types').ListResponse<import('./types').SessionMessage>>(`/api/v1/sessions/${sessionId}/messages`),
    sendMessage: (sessionId: string, body: { message: string; changesetId?: string; images?: string[]; references?: import('./types').SessionInputReference[]; commands?: import('./types').SessionInputCommand[]; planMode?: boolean; model?: string; resolveReviewCommentIDs?: string[] }) =>
      post<import('./types').SingleResponse<import('./types').SessionMessage>>(
        `/api/v1/sessions/${sessionId}/messages`,
        {
          message: body.message,
          changeset_id: body.changesetId || undefined,
          images: body.images,
          references: body.references && body.references.length > 0 ? body.references : undefined,
          commands: body.commands && body.commands.length > 0 ? body.commands : undefined,
          plan_mode: body.planMode || undefined,
          ...(body.model ? { model: body.model } : {}),
          resolve_review_comment_ids: body.resolveReviewCommentIDs && body.resolveReviewCommentIDs.length > 0 ? body.resolveReviewCommentIDs : undefined,
        },
      ),
    endSession: (sessionId: string) =>
      post<import('./types').SingleResponse<import('./types').Session>>(`/api/v1/sessions/${sessionId}/end`),
    retry: (sessionId: string, body?: import('./types').RetrySessionRequest) =>
      post<import('./types').SingleResponse<import('./types').Session>>(`/api/v1/sessions/${sessionId}/retry`, body ?? {}),
    cancelSession: (sessionId: string, body?: { reason?: string }) =>
      post<import('./types').SingleResponse<import('./types').Session>>(`/api/v1/sessions/${sessionId}/cancel`, body),
    archive: (sessionId: string) =>
      post<{ status: string }>(`/api/v1/sessions/${sessionId}/archive`, {}),
    unarchive: (sessionId: string) =>
      post<{ status: string }>(`/api/v1/sessions/${sessionId}/unarchive`, {}),
    // Thread endpoints
    listThreads: (sessionId: string) =>
      get<import('./types').ListResponse<import('./types').SessionThread>>(`/api/v1/sessions/${sessionId}/threads`),
    getThread: (sessionId: string, threadId: string) =>
      get<import('./types').SingleResponse<import('./types').SessionThread>>(`/api/v1/sessions/${sessionId}/threads/${threadId}`),
    createThread: (sessionId: string, body: { agent_type?: string; model?: string; label: string; instructions?: string; file_scope?: string[] }) =>
      post<import('./types').SingleResponse<import('./types').SessionThread>>(`/api/v1/sessions/${sessionId}/threads`, body),
    // model: omit to keep the existing override, pass null to clear it, pass a
    // string to set/validate it. The backend distinguishes these three states.
    updateThread: (sessionId: string, threadId: string, body: { agent_type?: string; model?: string | null; label: string }) =>
      patch<import('./types').SingleResponse<import('./types').SessionThread>>(`/api/v1/sessions/${sessionId}/threads/${threadId}`, body),
    archiveThread: (sessionId: string, threadId: string) =>
      post<import('./types').SingleResponse<import('./types').SessionThread>>(`/api/v1/sessions/${sessionId}/threads/${threadId}/archive`, {}),
    sendThreadMessage: (sessionId: string, threadId: string, body: { message: string; changesetId?: string; clientMessageID?: string; images?: string[]; references?: import('./types').SessionInputReference[]; commands?: import('./types').SessionInputCommand[]; planMode?: boolean; resolveReviewCommentIDs?: string[] }) =>
      post<import('./types').SingleResponse<import('./types').SendThreadMessageResponse>>(
        `/api/v1/sessions/${sessionId}/threads/${threadId}/messages`,
        {
          message: body.message,
          changeset_id: body.changesetId || undefined,
          client_message_id: body.clientMessageID || undefined,
          images: body.images,
          references: body.references && body.references.length > 0 ? body.references : undefined,
          commands: body.commands && body.commands.length > 0 ? body.commands : undefined,
          plan_mode: body.planMode || undefined,
          resolve_review_comment_ids: body.resolveReviewCommentIDs && body.resolveReviewCommentIDs.length > 0 ? body.resolveReviewCommentIDs : undefined,
        },
      ),
    endThread: (sessionId: string, threadId: string) =>
      post<import('./types').SingleResponse<import('./types').SessionThread>>(`/api/v1/sessions/${sessionId}/threads/${threadId}/end`),
    cancelThread: (sessionId: string, threadId: string, body?: { reason?: string }) =>
      post<import('./types').SingleResponse<import('./types').SessionThread>>(`/api/v1/sessions/${sessionId}/threads/${threadId}/cancel`, body),
    forkThread: (sessionId: string, threadId: string, body: { label?: string } = {}) =>
      post<import('./types').SingleResponse<import('./types').ForkResult>>(`/api/v1/sessions/${sessionId}/threads/${threadId}/fork`, body),
    revertThread: (sessionId: string, threadId: string) =>
      post<import('./types').SingleResponse<import('./types').ForkResult>>(`/api/v1/sessions/${sessionId}/threads/${threadId}/revert`),
    getThreadMessages: (sessionId: string, threadId: string) =>
      get<import('./types').ListResponse<import('./types').SessionMessage>>(`/api/v1/sessions/${sessionId}/threads/${threadId}/messages`),
    getThreadTranscriptWindow: (sessionId: string, threadId: string, params: { position?: 'latest' | 'around'; before?: string; after?: string; anchorEntryId?: string; anchorMessageId?: number; anchorTurnNumber?: number; limitTurns?: number; include?: Array<'messages' | 'tools' | 'human_inputs' | 'system'> } = { position: 'latest' }) => {
      const searchParams = new URLSearchParams();
      if (params.position) searchParams.set('position', params.position);
      if (params.before) searchParams.set('before', params.before);
      if (params.after) searchParams.set('after', params.after);
      if (params.anchorEntryId) searchParams.set('anchor_entry_id', params.anchorEntryId);
      if (params.anchorMessageId != null) searchParams.set('anchor_message_id', String(params.anchorMessageId));
      if (params.anchorTurnNumber != null) searchParams.set('anchor_turn_number', String(params.anchorTurnNumber));
      if (params.limitTurns != null) searchParams.set('limit_turns', String(params.limitTurns));
      if (params.include?.length) searchParams.set('include', params.include.join(','));
      const qs = searchParams.toString();
      return get<import('./types').SessionTranscriptWindowResponse>(`/api/v1/sessions/${sessionId}/threads/${threadId}/transcript${qs ? `?${qs}` : ''}`);
    },
    listRecoverableThreadInboxEntries: (sessionId: string, threadId: string) =>
      get<import('./types').ListResponse<import('./types').ThreadInboxEntry>>(`/api/v1/sessions/${sessionId}/threads/${threadId}/inbox/recoverable`),
    retryThreadInboxEntry: (sessionId: string, threadId: string, entryId: string, opts: { replayUnknownDelivery?: boolean } = {}) =>
      post<import('./types').SingleResponse<import('./types').ThreadInboxEntry>>(`/api/v1/sessions/${sessionId}/threads/${threadId}/inbox/${entryId}/retry`, {
        replay_unknown_delivery: opts.replayUnknownDelivery || undefined,
      }),
    listThreadFileEvents: (sessionId: string, since?: string) => {
      const qs = since ? `?since=${encodeURIComponent(since)}` : '';
      return get<import('./types').ListResponse<import('./types').SessionThreadFileEvent>>(`/api/v1/sessions/${sessionId}/thread-file-events${qs}`);
    },
    listReviewComments: (sessionId: string) =>
      get<import('./types').ListResponse<import('./types').SessionReviewComment>>(`/api/v1/sessions/${sessionId}/review-comments`),
    listReviewLoops: (sessionId: string) =>
      get<import('./types').ListResponse<import('./types').SessionReviewLoop>>(`/api/v1/sessions/${sessionId}/review-loops`),
    startReviewLoop: (sessionId: string, body: { agent_type?: string; model?: string; max_passes: number; fix_mode?: import('./types').ReviewLoopFixMode }) =>
      post<import('./types').SingleResponse<import('./types').SessionReviewLoop>>(`/api/v1/sessions/${sessionId}/review-loops`, body),
    getReviewLoop: (sessionId: string, loopId: string) =>
      get<import('./types').SingleResponse<import('./types').SessionReviewLoop>>(`/api/v1/sessions/${sessionId}/review-loops/${loopId}`),
    cancelReviewLoop: (sessionId: string, loopId: string) =>
      post<{ status: string }>(`/api/v1/sessions/${sessionId}/review-loops/${loopId}/cancel`, {}),
    createReviewComment: (sessionId: string, body: { file_path: string; line_number: number; side?: string; body: string }) =>
      post<import('./types').SingleResponse<import('./types').SessionReviewComment>>(`/api/v1/sessions/${sessionId}/review-comments`, body),
    updateReviewComment: (sessionId: string, commentId: string, body: { body?: string; resolved?: boolean }) =>
      patch<import('./types').SingleResponse<import('./types').SessionReviewComment>>(`/api/v1/sessions/${sessionId}/review-comments/${commentId}`, body),
    deleteReviewComment: (sessionId: string, commentId: string) =>
      del(`/api/v1/sessions/${sessionId}/review-comments/${commentId}`),
    sendReviewComments: (sessionId: string) =>
      post<import('./types').SingleResponse<{ message: string; sent: boolean }>>(`/api/v1/sessions/${sessionId}/review-comments/send`),
    composerFiles: (sessionId: string, query: string) => {
      const params = new URLSearchParams({ q: query });
      return get<import('./types').ListResponse<import('./types').SessionInputReference>>(`/api/v1/sessions/${sessionId}/composer/files?${params.toString()}`);
    },
    listFiles: (sessionId: string, path?: string) => {
      const params = new URLSearchParams();
      if (path) params.set('path', path);
      const qs = params.toString();
      return get<import('./types').ListResponse<import('./types').FileEntry>>(`/api/v1/sessions/${sessionId}/files${qs ? `?${qs}` : ''}`);
    },
    getFileContent: (sessionId: string, path: string) =>
      get<import('./types').SingleResponse<import('./types').FileContent>>(`/api/v1/sessions/${sessionId}/files/content?path=${encodeURIComponent(path)}`),
    getFileContext: (sessionId: string, path: string, line: number, above?: number, below?: number, opts?: { signal?: AbortSignal; timeoutMs?: number }) => {
      const params = new URLSearchParams({ path, line: String(line) });
      if (above != null) params.set('above', String(above));
      if (below != null) params.set('below', String(below));
      return get<import('./types').SingleResponse<import('./types').FileContextResponse>>(
        `/api/v1/sessions/${sessionId}/files/context?${params.toString()}`,
        { signal: timeoutSignal(opts?.timeoutMs ?? 2000, opts?.signal) },
      );
    },
    preview: {
      get: (sessionId: string) =>
        get<import('./types').SingleResponse<import('./preview-types').PreviewStatusResponse>>(`/api/v1/sessions/${sessionId}/preview`)
          .then(r => r.data),
      start: (sessionId: string, config?: Record<string, unknown>) =>
        post<import('./types').SingleResponse<import('./preview-types').PreviewInstance>>(`/api/v1/sessions/${sessionId}/preview`, config ? { config } : undefined)
          .then(r => r.data),
      ensure: (sessionId: string, config?: Record<string, unknown>) =>
        post<import('./types').SingleResponse<import('./preview-types').EnsurePreviewResponse>>(`/api/v1/sessions/${sessionId}/preview/ensure`, config ? { config } : undefined)
          .then(r => r.data),
      stop: (sessionId: string) => del(`/api/v1/sessions/${sessionId}/preview`),
      restart: (sessionId: string) => post(`/api/v1/sessions/${sessionId}/preview/restart`),
      setLifetime: (sessionId: string, body: { duration_seconds: number }) =>
        patch(`/api/v1/sessions/${sessionId}/preview/lifetime`, body),
      bootstrap: (sessionId: string) =>
        post<import('./types').SingleResponse<{ token: string; preview_id: string }>>(`/api/v1/sessions/${sessionId}/preview/bootstrap`)
          .then(r => r.data),
      services: (sessionId: string) =>
        get<import('./types').ListResponse<import('./preview-types').PreviewService>>(`/api/v1/sessions/${sessionId}/preview/services`)
          .then(r => r.data ?? []),
      logs: (sessionId: string, opts?: { tail?: boolean }) => {
        const searchParams = new URLSearchParams();
        if (opts?.tail) searchParams.set('tail', 'true');
        const qs = searchParams.toString();
        return get<import('./types').ListResponse<import('./preview-types').PreviewLog>>(`/api/v1/sessions/${sessionId}/preview/logs${qs ? `?${qs}` : ''}`)
          .then(r => r.data ?? []);
      },
      console: (sessionId: string, opts?: { signal?: AbortSignal; timeoutMs?: number }) =>
        get<import('./types').ListResponse<import('./preview-types').ConsoleMessage>>(
          `/api/v1/sessions/${sessionId}/preview/console`,
          { signal: timeoutSignal(opts?.timeoutMs ?? 5000, opts?.signal) },
        )
          .then(r => r.data ?? []),
      inspect: (sessionId: string, x: number, y: number) =>
        post<import('./types').SingleResponse<import('./preview-types').ElementInfo>>(`/api/v1/sessions/${sessionId}/preview/inspect`, { x, y })
          .then(r => r.data),
      observeBrowser: (sessionId: string, opts?: { signal?: AbortSignal; timeoutMs?: number }) =>
        post<import('./types').SingleResponse<import('./preview-types').PreviewBrowserObservation>>(
          `/api/v1/sessions/${sessionId}/preview/watch`,
          {},
          { signal: timeoutSignal(opts?.timeoutMs ?? 55_000, opts?.signal) },
        )
          .then(r => r.data),
      browserControl: (sessionId: string) =>
        get<import('./types').SingleResponse<import('./preview-types').PreviewBrowserControlStatus>>(`/api/v1/sessions/${sessionId}/preview/control`)
          .then(r => r.data),
      verifications: (sessionId: string) =>
        get<import('./types').ListResponse<import('./preview-types').PreviewVerificationRun>>(`/api/v1/sessions/${sessionId}/preview/verifications`)
          .then(r => r.data ?? []),
      acquireBrowserControl: (sessionId: string) =>
        post<import('./types').SingleResponse<import('./preview-types').PreviewBrowserControlStatus>>(`/api/v1/sessions/${sessionId}/preview/control/acquire`, { duration_seconds: 300 })
          .then(r => r.data),
      returnBrowserControl: (sessionId: string) =>
        post<import('./types').SingleResponse<import('./preview-types').PreviewBrowserControlStatus>>(`/api/v1/sessions/${sessionId}/preview/control/return`)
          .then(r => r.data),
      actAsHuman: (sessionId: string, steps: Array<Record<string, unknown>>) =>
        post<import('./types').SingleResponse<import('./preview-types').PreviewBrowserActResult>>(`/api/v1/sessions/${sessionId}/preview/control/act`, { steps, inline_base64: true, ephemeral: true })
          .then(r => r.data),
      designFeedback: (sessionId: string, feedback: import('./preview-types').DesignModeFeedback) => post(`/api/v1/sessions/${sessionId}/preview/design-feedback`, feedback),
    },
  },
  settings: {
    get: () => get<import('./types').SingleResponse<import('./types').Organization>>('/api/v1/settings'),
    update: updateOrganizationSettings,
    hasPendingWrite: () => {
      const organization = getActiveOrgId();
      return organization !== null && settingsWrites.has(organization);
    },
    getAgentCapabilities: () =>
      get<import('./types').ListResponse<import('./types').AgentCapabilityDefinition>>('/api/v1/agent-capabilities'),
    getAgentCapabilityPolicy: () =>
      get<import('./types').SingleResponse<import('./types').AgentCapabilityPolicyResponse>>('/api/v1/settings/agent/capabilities'),
    updateAgentCapabilityPolicy: (capabilities: import('./types').AgentCapabilityGrant[]) =>
      patch<import('./types').SingleResponse<import('./types').AgentCapabilityPolicyResponse>>('/api/v1/settings/agent/capabilities', { capabilities }),
    getNetworkStatus: () => get<import('./types').SingleResponse<import('./types').NetworkSettingsStatus>>('/api/v1/settings/network'),
    getRuntimeStatus: () => get<import('./types').SingleResponse<import('./types').RuntimeSettingsStatus>>('/api/v1/settings/runtime/status'),
    getLLMDefaults: () => get<{ data: Record<string, string> }>('/api/v1/settings/llm-defaults'),
    getLLMModels: () => get<{ data: Record<string, string[]> }>('/api/v1/settings/llm-models'),
    getOpenCodeModels: () =>
      get<{ data: import('./types').OpenCodeModelInfo[] }>('/api/v1/settings/opencode-models'),
  },
  credentials: {
    list: () => get<import('./types').ListResponse<import('./types').CredentialSummary>>('/api/v1/settings/credentials'),
    update: (provider: string, config: Record<string, unknown>) =>
      request<import('./types').SingleResponse<import('./types').CredentialSummary>>(`/api/v1/settings/credentials/${provider}`, {
        method: 'PUT',
        body: JSON.stringify(config),
      }),
    delete: (provider: string) => del(`/api/v1/settings/credentials/${provider}`),
  },
  // Unified coding-credentials API — replaces the legacy split
  // userCredentials + codingAuths surface, whose endpoints now return
  // 410 Gone. See docs/design/future/65-unified-coding-credentials.md.
  codingCredentials: {
    checkRateLimit: (id: string, scope: 'org' | 'personal') =>
      post<void>(`/api/v1/coding-credentials/${encodeURIComponent(id)}/check-rate-limit?scope=${scope}`),
    retryRateLimit: (id: string, scope: 'org' | 'personal') =>
      post<void>(`/api/v1/coding-credentials/${encodeURIComponent(id)}/retry-rate-limit?scope=${scope}`),
    list: (scope: 'org' | 'personal' | 'resolved' = 'personal') =>
      get<import('./types').ListResponse<import('./types').CodingCredentialSummary>>(
        `/api/v1/coding-credentials?scope=${scope}`,
      ),
    create: (body: {
      scope: 'org' | 'personal';
      agent: string;
      auth_type: 'api_key';
      label?: string;
      api_key?: string;
      api_type?: string;
      base_url?: string;
      agent_defaults?: Record<string, string>;
    }) =>
      post<import('./types').CodingCredentialSummary>('/api/v1/coding-credentials', body),
    update: (id: string, body: { scope: 'org' | 'personal'; label?: string; status?: string }) =>
      request<import('./types').CodingCredentialSummary>(`/api/v1/coding-credentials/${id}`, {
        method: 'PATCH',
        body: JSON.stringify(body),
      }),
    delete: (id: string, scope: 'org' | 'personal' = 'personal') =>
      del(`/api/v1/coding-credentials/${id}?scope=${scope}`),
    move: (id: string, body: { scope: 'org' | 'personal'; before_id?: string; after_id?: string; to_top?: boolean; to_bottom?: boolean }) =>
      request(`/api/v1/coding-credentials/${id}/move`, {
        method: 'PATCH',
        body: JSON.stringify(body),
      }),
    reorder: (scope: 'org' | 'personal', orderedIDs: string[]) =>
      request('/api/v1/coding-credentials/reorder', {
        method: 'PATCH',
        body: JSON.stringify({ scope, ordered_ids: orderedIDs }),
      }),
    getStackSettings: (scope: 'org' | 'personal') =>
      get<import('./types').SingleResponse<import('./types').CodingCredentialStackSettings>>(
        `/api/v1/coding-credentials/stack-settings?scope=${scope}`,
      ),
    updateStackSettings: (body: { scope: 'org' | 'personal'; distribution: import('./types').CodingCredentialDistribution }) =>
      request<import('./types').SingleResponse<import('./types').CodingCredentialStackSettings>>(
        '/api/v1/coding-credentials/stack-settings',
        {
          method: 'PATCH',
          body: JSON.stringify(body),
        },
      ),
  },
  integrations: {
    list: () => get<import('./types').ListResponse<import('./types').Integration>>('/api/v1/integrations'),
    listExternalUserLinks: () => get<import('./types').ListResponse<import('./types').ExternalUserLink>>('/api/v1/integrations/external-user-links'),
    createExternalUserLink: (body: { provider: import('./types').ExternalIdentityProvider; provider_workspace_id: string; provider_user_id: string; user_id: string; external_email?: string; external_handle?: string; external_display_name?: string; replace?: boolean }) =>
      post<import('./types').SingleResponse<import('./types').ExternalUserLink>>('/api/v1/integrations/external-user-links', body),
    deleteExternalUserLink: (id: string) => del<void>(`/api/v1/integrations/external-user-links/${encodeURIComponent(id)}`),
    listExternalUserLinkSuggestions: () => get<import('./types').ListResponse<import('./types').ExternalUserLinkSuggestion>>('/api/v1/integrations/external-user-link-suggestions'),
    listUnmappedExternalUsers: () => get<import('./types').ListResponse<import('./types').ExternalUserObservation>>('/api/v1/integrations/external-unmapped-users'),
    approveExternalUserLinkSuggestion: (id: string) => post<import('./types').SingleResponse<import('./types').ExternalUserLink>>(`/api/v1/integrations/external-user-link-suggestions/${encodeURIComponent(id)}/approve`),
    dismissExternalUserLinkSuggestion: (id: string) => post<void>(`/api/v1/integrations/external-user-link-suggestions/${encodeURIComponent(id)}/dismiss`),
    listMyExternalIdentities: () => get<import('./types').ListResponse<import('./types').ExternalUserLink>>('/api/v1/users/me/external-identities'),
    deleteMyExternalIdentity: (id: string) => del<void>(`/api/v1/users/me/external-identities/${encodeURIComponent(id)}`),
    claimExternalIdentity: (token: string) => post<import('./types').SingleResponse<import('./types').ExternalUserLink>>(`/api/v1/integrations/external-user-link-claims/${encodeURIComponent(token)}/claim`),
    loginGitHub: (returnTo?: string) => {
      const query = returnTo ? `?return_to=${encodeURIComponent(returnTo)}` : '';
      window.location.href = `${API_BASE}/api/v1/integrations/github/login${query}`;
    },
    loginLinear: () => {
      window.location.href = `${API_BASE}/api/v1/integrations/linear/login`;
    },
    loginSentry: () => {
      window.location.href = `${API_BASE}/api/v1/integrations/sentry/login`;
    },
    connectLinear: () => post<import('./types').SingleResponse<import('./types').Integration>>('/api/v1/integrations/linear/connect'),
    loginSlack: () => {
      window.location.href = `${API_BASE}/api/v1/integrations/slack/login`;
    },
    connectSlack: () => post<import('./types').SingleResponse<import('./types').Integration>>('/api/v1/integrations/slack/connect'),
    getSlackHealth: () => get<import('./types').SingleResponse<import('./types').SlackInstallationHealth>>('/api/v1/integrations/slack/health'),
    getSlackSettings: () => get<import('./types').SingleResponse<import('./types').SlackBotSettings>>('/api/v1/integrations/slack/settings'),
    updateSlackSettings: (settings: import('./types').SlackBotSettingsUpdate) =>
      request<import('./types').SingleResponse<import('./types').SlackBotSettings>>('/api/v1/integrations/slack/settings', {
        method: 'PATCH',
        body: JSON.stringify(settings),
      }),
    listSlackUserLinks: () => get<import('./types').ListResponse<import('./types').SlackUserLink>>('/api/v1/integrations/slack/user-links'),
    upsertSlackUserLink: (link: import('./types').SlackUserLinkUpsert) =>
      request<import('./types').SingleResponse<import('./types').SlackUserLink>>('/api/v1/integrations/slack/user-links', {
        method: 'POST',
        body: JSON.stringify(link),
      }),
    deleteSlackUserLink: (id: string) => del<void>(`/api/v1/integrations/slack/user-links/${encodeURIComponent(id)}`),
    listSlackChannels: () => get<{ data: import('./types').SlackChannel[] }>('/api/v1/integrations/slack/channels'),
    updateSlackChannels: (channelIds: string[]) => request('/api/v1/integrations/slack/channels', {
      method: 'PATCH',
      body: JSON.stringify({ channel_ids: channelIds }),
    }),
    updateSlackChannelSettings: (channelId: string, settings: import('./types').SlackChannelSettingsUpdate) =>
      request<import('./types').SingleResponse<unknown>>(`/api/v1/integrations/slack/channels/${encodeURIComponent(channelId)}`, {
        method: 'PATCH',
        body: JSON.stringify(settings),
      }),
    connectNotion: (accessToken: string) => post<import('./types').SingleResponse<import('./types').Integration>>('/api/v1/integrations/notion/connect', { access_token: accessToken }),
    connectCircleCI: (authToken: string, projectSlug: string) =>
      post<import('./types').SingleResponse<import('./types').Integration>>('/api/v1/integrations/circleci/connect', {
        auth_token: authToken,
        project_slug: projectSlug,
      }),
    connectMezmo: (apiKey: string, baseUrl?: string) =>
      post<import('./types').SingleResponse<import('./types').Integration>>('/api/v1/integrations/mezmo/connect', {
        api_key: apiKey,
        base_url: baseUrl ?? '',
      }),
    listPagerDuty: () =>
      get<import('./types').ListResponse<import('./types').PagerDutyIntegration>>('/api/v1/integrations/pagerduty'),
    loginPagerDuty: () => {
      window.location.href = `${API_BASE}/api/v1/integrations/pagerduty/login`;
    },
    connectPagerDuty: (body: import('./types').PagerDutyConnectRequest) =>
      post<import('./types').SingleResponse<import('./types').PagerDutyIntegration>>('/api/v1/integrations/pagerduty/connect', body),
    updatePagerDuty: (
      body: {
        default_repository_id?: string | null;
        writeback_enabled?: boolean;
        auto_create_webhook?: boolean;
        status?: import('./types').PagerDutyIntegrationStatus;
      },
      integrationId?: string,
    ) => {
      const qs = integrationId ? `?id=${encodeURIComponent(integrationId)}` : '';
      return request<import('./types').SingleResponse<import('./types').PagerDutyIntegration>>(
        `/api/v1/integrations/pagerduty${qs}`,
        {
          method: 'PATCH',
          body: JSON.stringify(body),
        },
      );
    },
    testPagerDuty: (integrationId?: string) => {
      const qs = integrationId ? `?id=${encodeURIComponent(integrationId)}` : '';
      return post<import('./types').SingleResponse<import('./types').PagerDutyHealth>>(`/api/v1/integrations/pagerduty/test${qs}`);
    },
    listPagerDutyServices: (integrationId?: string) => {
      const qs = integrationId ? `?id=${encodeURIComponent(integrationId)}` : '';
      return get<import('./types').ListResponse<import('./types').PagerDutyServiceSummary>>(`/api/v1/integrations/pagerduty/services${qs}`);
    },
    getPagerDutyWebhookSetup: (integrationId?: string) => {
      const qs = integrationId ? `?id=${encodeURIComponent(integrationId)}` : '';
      return get<import('./types').SingleResponse<import('./types').PagerDutyWebhookSetup>>(`/api/v1/integrations/pagerduty/webhook-setup${qs}`);
    },
    createPagerDutyWebhookSetup: (body: import('./types').PagerDutyWebhookSetupRequest, integrationId?: string) => {
      const qs = integrationId ? `?id=${encodeURIComponent(integrationId)}` : '';
      return post<import('./types').SingleResponse<import('./types').PagerDutyWebhookSetup>>(`/api/v1/integrations/pagerduty/webhook-setup${qs}`, body);
    },
    listPagerDutyMappings: (integrationId: string) =>
      get<import('./types').ListResponse<import('./types').PagerDutyServiceRepoMapping>>(
        `/api/v1/integrations/pagerduty/mappings?integration_id=${encodeURIComponent(integrationId)}`,
      ),
    upsertPagerDutyMapping: (body: import('./types').PagerDutyServiceRepoMappingUpsert) =>
      post<import('./types').SingleResponse<import('./types').PagerDutyServiceRepoMapping>>('/api/v1/integrations/pagerduty/mappings', body),
    listPagerDutyIncidents: (params: import('./types').PagerDutyIncidentListParams = {}) => {
      const qs = new URLSearchParams();
      if (params.integration_id) qs.set('integration_id', params.integration_id);
      if (params.status) qs.set('status', params.status);
      if (params.service_id) qs.set('service_id', params.service_id);
      if (params.limit) qs.set('limit', String(params.limit));
      const suffix = qs.toString() ? `?${qs.toString()}` : '';
      return get<import('./types').ListResponse<import('./types').PagerDutyIncident>>(`/api/v1/integrations/pagerduty/incidents${suffix}`);
    },
    getPagerDutyIncident: (incidentId: string, integrationId?: string) => {
      const qs = integrationId ? `?pagerduty_integration_id=${encodeURIComponent(integrationId)}` : '';
      return get<import('./types').SingleResponse<import('./types').PagerDutyIncident>>(
        `/api/v1/integrations/pagerduty/incidents/${encodeURIComponent(incidentId)}${qs}`,
      );
    },
    startPagerDutyIncidentSession: (incidentId: string, body: import('./types').PagerDutyIncidentSessionStartRequest = {}) =>
      post<import('./types').SingleResponse<import('./types').Session>>(
        `/api/v1/integrations/pagerduty/incidents/${encodeURIComponent(incidentId)}/session`,
        body,
      ),
    disconnect: (provider: string) => del(`/api/v1/integrations/${provider}/disconnect`),
    syncGitHub: () => post<{ data: { repos_synced: number; repos_seen?: number; errors: number } }>('/api/v1/integrations/github/sync'),
    listGitHubRepositories: (installationId?: number) => {
      const qs = installationId ? `?installation_id=${encodeURIComponent(String(installationId))}` : '';
      return get<import('./types').ListResponse<import('./types').GitHubRepositoryClaimCandidate>>(
        `/api/v1/integrations/github/repositories${qs}`,
      );
    },
    claimGitHubRepositories: (installationId: number, githubIds: number[], allowTransfer = false) =>
      post<{ data: { claimed: number } }>('/api/v1/integrations/github/repositories/claim', {
        installation_id: installationId,
        github_ids: githubIds,
        allow_transfer: allowTransfer,
      }),
    getLinearAgentStatus: () =>
      get<import('./types').SingleResponse<import('./types').LinearAgentStatus>>('/api/v1/integrations/linear/agent'),
    updateLinearAgentSettings: (body: { enabled?: boolean; default_repo_id?: string | null }) =>
      request('/api/v1/integrations/linear/agent', {
        method: 'PATCH',
        body: JSON.stringify(body),
      }),
    listLinearAgentMappings: () =>
      get<import('./types').ListResponse<import('./types').LinearTeamRepoMapping>>('/api/v1/integrations/linear/agent/mappings'),
    upsertLinearAgentMapping: (body: { linear_team_id: string; linear_project_id?: string; repository_id: string; default_branch?: string; priority?: number }) =>
      post<import('./types').SingleResponse<import('./types').LinearTeamRepoMapping>>('/api/v1/integrations/linear/agent/mappings', body),
    deleteLinearAgentMapping: (id: string) => del(`/api/v1/integrations/linear/agent/mappings/${id}`),
  },
  codexAuth: {
    // `scope` defaults to "org" on the server; pass "personal" to write the
    // pending-auth row against the caller's user_id in coding_credentials so
    // the resulting subscription appears in the user's personal stack.
    initiate: (label?: string, scope?: 'org' | 'personal') =>
      post<import('./types').SingleResponse<import('./types').CodexDeviceAuth>>(
        '/api/v1/settings/codex-auth/initiate',
        { label: label ?? '', ...(scope ? { scope } : {}) },
      ),
    status: (label?: string, scope?: 'org' | 'personal') => {
      const params = new URLSearchParams();
      if (label) params.set('label', label);
      if (scope) params.set('scope', scope);
      const qs = params.toString();
      return get<import('./types').SingleResponse<import('./types').CodexAuthStatus>>(
        `/api/v1/settings/codex-auth/status${qs ? `?${qs}` : ''}`,
      );
    },
    listSubscriptions: () => get<import('./types').ListResponse<import('./types').CodexSubscription>>('/api/v1/settings/codex-auth/subscriptions'),
    removeSubscription: (id: string) => del(`/api/v1/settings/codex-auth/subscriptions/${id}`),
    // Disconnects every ChatGPT subscription for the org. Used by the
    // single-subscription UI (account settings, agent settings editor) where
    // there is no per-subscription picker.
    disconnectAll: () => post<import('./types').SingleResponse<{ disconnected: boolean }>>('/api/v1/settings/codex-auth/disconnect'),
  },
  claudeCodeAuth: {
    // Starts a PKCE auth flow. The response's authorize_url is opened in the
    // user's browser; after logging in the user pastes `<code>#<state>` back
    // and the caller invokes complete() with it. `scope` defaults to "org"
    // on the server; "personal" routes the pending row into the caller's
    // own user-scoped credential stack.
    initiate: (label: string, scope?: 'org' | 'personal') =>
      post<import('./types').SingleResponse<import('./types').ClaudeCodeInitiateResponse>>(
        '/api/v1/settings/claude-code-auth/initiate',
        { label, ...(scope ? { scope } : {}) },
      ),
    complete: (label: string, code: string, scope?: 'org' | 'personal') =>
      post<import('./types').SingleResponse<import('./types').ClaudeCodeCompleteResponse>>(
        '/api/v1/settings/claude-code-auth/complete',
        { label, code, ...(scope ? { scope } : {}) },
      ),
    storeOAuthToken: (label: string, oauthToken: string, scope?: 'org' | 'personal') =>
      post<import('./types').SingleResponse<import('./types').ClaudeCodeCompleteResponse>>(
        '/api/v1/settings/claude-code-auth/oauth-token',
        { label, oauth_token: oauthToken, ...(scope ? { scope } : {}) },
      ),
    listSubscriptions: () => get<import('./types').ListResponse<import('./types').ClaudeCodeSubscription>>('/api/v1/settings/claude-code-auth/subscriptions'),
    removeSubscription: (id: string) => del(`/api/v1/settings/claude-code-auth/subscriptions/${id}`),
    // Disconnects every Claude subscription for the org while leaving any
    // Anthropic API-key fallback in place.
    disconnectAll: () => post<import('./types').SingleResponse<{ disconnected: boolean }>>('/api/v1/settings/claude-code-auth/disconnect'),
  },
  githubStatus: {
    get: () => get<{ connected: boolean; has_repo_scope: boolean; github_login?: string; pr_authorship_mode: string; pr_draft_default: boolean; account_requirement: 'required' | 'recommended' | 'optional'; needs_reconnect: boolean }>('/api/v1/users/me/github-status'),
    connect: (resumeToken?: string, returnTo?: string) => {
      const searchParams = new URLSearchParams();
      if (resumeToken) searchParams.set('resume_token', resumeToken);
      if (returnTo) searchParams.set('return_to', returnTo);
      const qs = searchParams.toString();
      window.location.href = `${API_BASE}/api/v1/users/me/github/connect${qs ? `?${qs}` : ''}`;
    },
    disconnect: () => post('/api/v1/users/me/github/disconnect'),
  },
  priority: {
    getForIssue: (issueId: string) => get<import('./types').SingleResponse<import('./types').PriorityScore>>(`/api/v1/issues/${issueId}/priority`),
    getComplexity: (issueId: string) => get<import('./types').SingleResponse<import('./types').ComplexityEstimate>>(`/api/v1/issues/${issueId}/complexity`),
    list: (params?: { eligible_only?: boolean; limit?: number }) => {
      const searchParams = new URLSearchParams();
      if (params?.eligible_only) searchParams.set('eligible_only', 'true');
      if (params?.limit) searchParams.set('limit', String(params.limit));
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').PriorityScore>>(`/api/v1/priority-scores${qs ? `?${qs}` : ''}`);
    },
    reprioritize: (issueId: string) => post(`/api/v1/issues/${issueId}/reprioritize`),
  },
  memories: {
    listByRepo: (repo: string, params?: { status?: string; cursor?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.status) searchParams.set('status', params.status);
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').Memory>>(`/api/v1/memories/${repo}${qs ? `?${qs}` : ''}`);
    },
    updateStatus: (id: string, status: 'active' | 'dismissed') =>
      patch<import('./types').SingleResponse<import('./types').Memory>>(`/api/v1/memories/${id}`, { status }),
    updateRule: (id: string, rule: string) => {
      return request<import('./types').SingleResponse<import('./types').Memory>>(`/api/v1/memories/${id}`, {
        method: 'PUT',
        body: JSON.stringify({ rule }),
      });
    },
    create: (memory: { repo: string; rule: string; category?: string; scope?: string; file_patterns?: string[] }) =>
      post<import('./types').SingleResponse<import('./types').Memory>>('/api/v1/memories', memory),
  },
  // Invitations addressed to the current user, across orgs. Distinct from
  // `team.listInvitations` (which lists invitations the *current org's admins*
  // have sent out): these are the invites *I* can claim, surfaced in the org
  // switcher's "Pending invitations" section.
  invitations: {
    listPending: () =>
      get<import('./types').ListResponse<import('./types').PendingInvitationForUser>>(
        '/api/v1/invitations/pending',
      ),
    accept: (id: string) =>
      post<import('./types').SingleResponse<{ org_id: string; role: string }>>(
        `/api/v1/invitations/${id}/accept`,
      ),
    decline: (id: string) => post<void>(`/api/v1/invitations/${id}/decline`),
  },
  team: {
    listMembers: () => get<import('./types').ListResponse<import('./types').User>>('/api/v1/team/members'),
    changeRole: (id: string, role: string) =>
      patch<import('./types').SingleResponse<import('./types').User>>(`/api/v1/team/members/${id}/role`, { role }),
    removeMember: (id: string) => del<void>(`/api/v1/team/members/${id}`),
    listInvitations: () =>
      get<import('./types').ListResponse<import('./types').InvitationResponse>>('/api/v1/team/invitations'),
    createInvitation: (body: { email?: string; github_username?: string; acceptance_method?: 'email' | 'github' | 'either'; role: string }) =>
      post<import('./types').SingleResponse<import('./types').InvitationResponse>>('/api/v1/team/invitations', body),
    revokeInvitation: (id: string) => del<void>(`/api/v1/team/invitations/${id}`),
    listDomains: () =>
      get<import('./types').ListResponse<import('./types').OrganizationDomain>>('/api/v1/team/domains'),
    addDomain: (domain: string) =>
      post<import('./types').SingleResponse<import('./types').OrganizationDomain>>('/api/v1/team/domains', { domain }),
    verifyDomain: (id: string) =>
      post<import('./types').SingleResponse<import('./types').OrganizationDomain>>(`/api/v1/team/domains/${id}/verify`),
    updateDomain: (id: string, body: { auto_join_enabled: boolean }) =>
      patch<import('./types').SingleResponse<import('./types').OrganizationDomain>>(`/api/v1/team/domains/${id}`, body),
    removeDomain: (id: string) => del<void>(`/api/v1/team/domains/${id}`),
    listGitHubOrgs: () =>
      get<import('./types').GitHubOrgAutoJoinResponse>('/api/v1/team/github-orgs'),
    updateGitHubOrg: (installationId: number, body: { auto_join_enabled: boolean }) =>
      patch<import('./types').SingleResponse<unknown>>(`/api/v1/team/github-orgs/${installationId}`, body),
    githubInviteStatus: () =>
      get<import('./types').SingleResponse<import('./types').GitHubInviteStatus>>('/api/v1/team/github/status'),
    searchGitHubUsers: (q: string) =>
      get<import('./types').ListResponse<import('./types').GitHubUserSuggestion>>(
        `/api/v1/team/github/users?q=${encodeURIComponent(q)}`,
      ),
  },
  cli: {
    // Org join links for the `curl .../install/<token> | sh` onboarding flow (admin-only).
    listJoinTokens: () =>
      get<import('./types').ListResponse<import('./types').JoinToken>>('/api/v1/org/join-tokens'),
    createJoinToken: (body: { name?: string; role?: string; max_uses?: number; expires_in_days?: number }) =>
      post<import('./types').SingleResponse<import('./types').CreatedJoinToken>>('/api/v1/org/join-tokens', body),
    getJoinTokenLink: (id: string) =>
      get<import('./types').SingleResponse<import('./types').JoinTokenLink>>(`/api/v1/org/join-tokens/${id}/link`),
    revokeJoinToken: (id: string) => del<void>(`/api/v1/org/join-tokens/${id}`),
    // The caller's own CLI device tokens (any authenticated user).
    listCliTokens: () =>
      get<import('./types').ListResponse<import('./types').CliToken>>('/api/v1/auth/cli-tokens'),
    revokeCliToken: (id: string) => del<void>(`/api/v1/auth/cli-tokens/${id}`),
  },
  projects: {
    list: (params?: { status?: string; cursor?: string; limit?: number; repository_id?: string; search?: string; created_by?: string; created_by_ids?: string[]; include_archived?: boolean; only_archived?: boolean }) => {
      const searchParams = new URLSearchParams();
      if (params?.status) searchParams.set('status', params.status);
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      if (params?.search) searchParams.set('search', params.search);
      if (params?.created_by_ids?.length) searchParams.set('created_by_ids', params.created_by_ids.join(','));
      if (params?.created_by) searchParams.set('created_by', params.created_by);
      if (params?.only_archived) searchParams.set('only_archived', 'true');
      else if (params?.include_archived) searchParams.set('include_archived', 'true');
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').Project>>(`/api/v1/projects${qs ? `?${qs}` : ''}`);
    },
    get: (id: string) => get<import('./types').SingleResponse<import('./types').ProjectDetail>>(`/api/v1/projects/${id}`),
    create: (body: { title: string; goal: string; repository_id: string; scope?: string; completion_criteria?: string; execution_mode?: string; max_concurrent?: number; priority?: number; base_branch?: string; agent_type?: string; model?: string }) =>
      post<import('./types').SingleResponse<import('./types').Project>>('/api/v1/projects', body),
    update: (id: string, body: Record<string, unknown>) =>
      patch<import('./types').SingleResponse<import('./types').Project>>(`/api/v1/projects/${id}`, body),
    del: (id: string) => del(`/api/v1/projects/${id}`),
    start: (id: string) => post(`/api/v1/projects/${id}/start`),
    archive: (projectId: string) =>
      post<{ status: string }>(`/api/v1/projects/${projectId}/archive`, {}),
    unarchive: (projectId: string) =>
      post<{ status: string }>(`/api/v1/projects/${projectId}/unarchive`, {}),
    createTask: (projectId: string, body: { title: string; description?: string; approach?: string }) =>
      post<import('./types').SingleResponse<import('./types').ProjectTask>>(`/api/v1/projects/${projectId}/tasks`, body),
    updateTask: (projectId: string, taskId: string, body: Record<string, unknown>) =>
      patch<import('./types').SingleResponse<import('./types').ProjectTask>>(`/api/v1/projects/${projectId}/tasks/${taskId}`, body),
    deleteTask: (projectId: string, taskId: string) => del(`/api/v1/projects/${projectId}/tasks/${taskId}`),
    retryTask: (projectId: string, taskId: string) =>
      post<import('./types').SingleResponse<import('./types').ProjectTask>>(`/api/v1/projects/${projectId}/tasks/${taskId}/retry`),
    // Attachments
    listAttachments: (projectId: string) =>
      get<import('./types').ListResponse<import('./types').ProjectAttachment>>(`/api/v1/projects/${projectId}/attachments`),
    createAttachment: (projectId: string, body: { file_name: string; file_url: string; file_type?: string; thumbnail_url?: string; file_size?: number; category?: string; caption?: string }) =>
      post<import('./types').SingleResponse<import('./types').ProjectAttachment>>(`/api/v1/projects/${projectId}/attachments`, body),
    updateAttachment: (projectId: string, attachmentId: string, body: Record<string, unknown>) =>
      patch<import('./types').SingleResponse<import('./types').ProjectAttachment>>(`/api/v1/projects/${projectId}/attachments/${attachmentId}`, body),
    deleteAttachment: (projectId: string, attachmentId: string) =>
      del(`/api/v1/projects/${projectId}/attachments/${attachmentId}`),
    // Specs
    listSpecs: (projectId: string) =>
      get<import('./types').ListResponse<import('./types').ProjectSpec>>(`/api/v1/projects/${projectId}/specs`),
    createSpec: (projectId: string, body: { title: string; content?: string; spec_type?: string }) =>
      post<import('./types').SingleResponse<import('./types').ProjectSpec>>(`/api/v1/projects/${projectId}/specs`, body),
    getSpec: (projectId: string, specId: string) =>
      get<import('./types').SingleResponse<import('./types').ProjectSpec>>(`/api/v1/projects/${projectId}/specs/${specId}`),
    updateSpec: (projectId: string, specId: string, body: Record<string, unknown>) =>
      patch<import('./types').SingleResponse<import('./types').ProjectSpec>>(`/api/v1/projects/${projectId}/specs/${specId}`, body),
    deleteSpec: (projectId: string, specId: string) =>
      del(`/api/v1/projects/${projectId}/specs/${specId}`),
    // AI
    aiImprove: (projectId: string, body: { target: string; spec_id?: string; prompt?: string }) =>
      post<import('./types').SingleResponse<import('./types').AIImprovementResponse>>(`/api/v1/projects/${projectId}/ai/improve`, body),
    aiGenerate: (body: { description: string }) =>
      post<{ data: import('./types').GeneratedProject }>('/api/v1/projects/ai/generate', body),
  },
  automations: {
    list: (params?: { enabled?: boolean; cursor?: string; limit?: number; search?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.enabled !== undefined) searchParams.set('enabled', String(params.enabled));
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      if (params?.search) searchParams.set('search', params.search);
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').Automation>>(`/api/v1/automations${qs ? `?${qs}` : ''}`);
    },
    get: (id: string) =>
      get<import('./types').SingleResponse<import('./types').Automation>>(`/api/v1/automations/${id}`),
    create: (body: Record<string, unknown>) =>
      post<import('./types').SingleResponse<import('./types').Automation>>('/api/v1/automations', body),
    previewSchedule: (body: Record<string, unknown>) =>
      post<import('./types').SingleResponse<import('./types').AutomationSchedulePreview>>('/api/v1/automations/schedule-preview', body),
    update: (id: string, body: Record<string, unknown>) =>
      patch<import('./types').SingleResponse<import('./types').Automation>>(`/api/v1/automations/${id}`, body),
    improveGoalDraft: (body: {
      mode: import('./types').AutomationGoalImprovementMode;
      name?: string;
      goal: string;
      repository_id?: string;
      scope?: string;
      config?: Record<string, unknown>;
    }) =>
      post<import('./types').SingleResponse<import('./types').AutomationGoalImprovement>>('/api/v1/automations/goal-improvements', body),
    improveGoalSaved: (id: string, body: { mode: import('./types').AutomationGoalImprovementMode; include_recent_runs?: number }) =>
      post<import('./types').SingleResponse<import('./types').AutomationGoalImprovement>>(`/api/v1/automations/${id}/goal-improvements`, body),
    listGoalImprovements: (id: string, limit = 10) =>
      get<import('./types').ListResponse<import('./types').AutomationGoalImprovement>>(`/api/v1/automations/${id}/goal-improvements?limit=${limit}`),
    getGoalImprovement: (id: string) =>
      get<import('./types').SingleResponse<import('./types').AutomationGoalImprovement>>(`/api/v1/automations/goal-improvements/${id}`),
    cancelGoalImprovement: (id: string) =>
      post<import('./types').SingleResponse<import('./types').AutomationGoalImprovement>>(`/api/v1/automations/goal-improvements/${id}/cancel`),
    applyGoalImprovement: (automationId: string, improvementId: string, body: { expected_base_goal_hash: string; proposed_goal: string }) =>
      post<import('./types').SingleResponse<import('./types').Automation>>(`/api/v1/automations/${automationId}/goal-improvements/${improvementId}/apply`, body),
    del: (id: string) => del(`/api/v1/automations/${id}`),
    pause: (id: string) =>
      post<import('./types').SingleResponse<import('./types').Automation>>(`/api/v1/automations/${id}/pause`),
    resume: (id: string) =>
      post<import('./types').SingleResponse<import('./types').Automation>>(`/api/v1/automations/${id}/resume`),
    runNow: (id: string) =>
      post<import('./types').SingleResponse<import('./types').AutomationRun>>(`/api/v1/automations/${id}/run`),
    bulk: (body: { action: 'pause' | 'resume' | 'delete'; automation_ids?: string[] }) =>
      post<import('./types').AutomationBulkResponse>('/api/v1/automations/bulk', body),
    listRuns: (id: string, params?: { cursor?: string; limit?: number }) => {
      const searchParams = new URLSearchParams();
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').AutomationRun>>(`/api/v1/automations/${id}/runs${qs ? `?${qs}` : ''}`);
    },
    listDecisions: (id: string, params?: { cursor?: string; limit?: number; outcome?: string; pr?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      if (params?.outcome) searchParams.set('outcome', params.outcome);
      if (params?.pr) searchParams.set('pr', params.pr);
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').AutomationDecision>>(`/api/v1/automations/${id}/decisions${qs ? `?${qs}` : ''}`);
    },
    decisionStats: (id: string) =>
      get<import('./types').SingleResponse<import('./types').AutomationDecisionStats>>(`/api/v1/automations/${id}/decision-stats`),
    getRun: (id: string, runId: string) =>
      get<import('./types').SingleResponse<import('./types').AutomationRun>>(`/api/v1/automations/${id}/runs/${runId}`),
    getCapabilities: (id: string) =>
      get<import('./types').SingleResponse<import('./types').AgentCapabilityPolicyResponse>>(`/api/v1/automations/${id}/capabilities`),
    updateCapabilities: (id: string, capabilities: import('./types').AgentCapabilityGrant[]) =>
      patch<import('./types').SingleResponse<import('./types').AgentCapabilityPolicyResponse>>(`/api/v1/automations/${id}/capabilities`, { capabilities }),
    listEventTriggers: (id: string) =>
      get<import('./types').ListResponse<import('./types').AutomationEventTrigger>>(`/api/v1/automations/${id}/event-triggers`),
    replaceEventTriggers: (id: string, triggers: import('./types').AutomationEventTriggerInput[]) =>
      request<import('./types').ListResponse<import('./types').AutomationEventTrigger>>(`/api/v1/automations/${id}/event-triggers`, {
        method: 'PUT',
        body: JSON.stringify(triggers),
      }),
    stats: (id: string, params?: { since?: string; until?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.since) searchParams.set('since', params.since);
      if (params?.until) searchParams.set('until', params.until);
      const qs = searchParams.toString();
      return get<import('./types').SingleResponse<import('./types').AutomationRunStats>>(`/api/v1/automations/${id}/stats${qs ? `?${qs}` : ''}`);
    },
  },
  auditLogs: {
    list: (params?: {
      actor_type?: string;
      action?: string;
      action_prefix?: string;
      resource_type?: string;
      resource_id?: string;
      user_id?: string;
      session_id?: string;
      project_id?: string;
      since?: string;
      until?: string;
      cursor?: string;
      limit?: number;
    }) => {
      const searchParams = new URLSearchParams();
      if (params?.actor_type) searchParams.set('actor_type', params.actor_type);
      if (params?.action) searchParams.set('action', params.action);
      if (params?.action_prefix) searchParams.set('action_prefix', params.action_prefix);
      if (params?.resource_type) searchParams.set('resource_type', params.resource_type);
      if (params?.resource_id) searchParams.set('resource_id', params.resource_id);
      if (params?.user_id) searchParams.set('user_id', params.user_id);
      if (params?.session_id) searchParams.set('session_id', params.session_id);
      if (params?.project_id) searchParams.set('project_id', params.project_id);
      if (params?.since) searchParams.set('since', params.since);
      if (params?.until) searchParams.set('until', params.until);
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').AuditLog>>(`/api/v1/audit-logs${qs ? `?${qs}` : ''}`);
    },
    get: (id: number) => get<import('./types').SingleResponse<import('./types').AuditLog>>(`/api/v1/audit-logs/${id}`),
  },
  evals: {
    // Tasks
    listTasks: (params?: { source?: string; complexity?: string; archived?: string; tags?: string; cursor?: string; limit?: number }) => {
      const searchParams = new URLSearchParams();
      if (params?.source) searchParams.set('source', params.source);
      if (params?.complexity) searchParams.set('complexity', params.complexity);
      if (params?.archived) searchParams.set('archived', params.archived);
      if (params?.tags) searchParams.set('tags', params.tags);
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').EvalTask>>(`/api/v1/evals/tasks${qs ? `?${qs}` : ''}`);
    },
    getTask: (id: string) => get<import('./types').SingleResponse<import('./types').EvalTask>>(`/api/v1/evals/tasks/${id}`),
    createTask: (body: {
      repo_id: string;
      name: string;
      description: string;
      base_commit_sha: string;
      solution_commit_sha?: string;
      solution_diff?: string;
      issue_description: string;
      issue_context?: Record<string, unknown>;
      scoring_criteria: import('./types').ScoringCriterion[];
      pass_threshold: number;
      source?: string;
      source_pr_number?: number;
      complexity: string;
      tags?: string[];
    }) => post<import('./types').SingleResponse<import('./types').EvalTask>>('/api/v1/evals/tasks', body),
    updateTask: (id: string, body: Record<string, unknown>) =>
      patch<import('./types').SingleResponse<import('./types').EvalTask>>(`/api/v1/evals/tasks/${id}`, body),
    archiveTask: (id: string) => del(`/api/v1/evals/tasks/${id}`),
    // Runs
    startRun: (taskId: string, body: { model: string; config_ref?: string; context_overrides?: Record<string, unknown> }) =>
      post<import('./types').SingleResponse<import('./types').EvalRun>>(`/api/v1/evals/tasks/${taskId}/runs`, body),
    listRuns: (taskId: string, params?: { cursor?: string; limit?: number }) => {
      const searchParams = new URLSearchParams();
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      if (params?.limit) searchParams.set('limit', String(params.limit));
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').EvalRun>>(`/api/v1/evals/tasks/${taskId}/runs${qs ? `?${qs}` : ''}`);
    },
    getRun: (id: string) => get<import('./types').SingleResponse<import('./types').EvalRun>>(`/api/v1/evals/runs/${id}`),
    // Batch
    listBatches: (params?: { limit?: number }) => {
      const searchParams = new URLSearchParams();
      if (params?.limit) searchParams.set('limit', String(params.limit));
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').EvalBatch>>(`/api/v1/evals/batch${qs ? `?${qs}` : ''}`);
    },
    startBatch: (body: { name: string; task_ids: string[]; configs: Array<{ model: string; config_ref?: string }> }) =>
      post<import('./types').SingleResponse<import('./types').EvalBatch>>('/api/v1/evals/batch', body),
    compare: (body: {
      name?: string;
      task_ids: string[];
      baseline_config: { model: string; config_ref?: string };
      candidate_configs: Array<{ model: string; config_ref?: string }>;
    }) => post<import('./types').SingleResponse<import('./types').EvalBatch>>('/api/v1/evals/compare', body),
    getBatch: (id: string) => get<import('./types').SingleResponse<import('./types').EvalBatchDetail>>(`/api/v1/evals/batch/${id}`),
    // Bootstrap
    bootstrap: (body: { repo_id: string }) =>
      post<import('./types').SingleResponse<import('./types').EvalBootstrapRun>>('/api/v1/evals/bootstrap', body),
    getBootstrapCandidates: (params?: { repo_id?: string; bootstrap_run_id?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.repo_id) searchParams.set('repo_id', params.repo_id);
      if (params?.bootstrap_run_id) searchParams.set('bootstrap_run_id', params.bootstrap_run_id);
      const qs = searchParams.toString();
      return get<import('./types').SingleResponse<import('./types').EvalBootstrapRun>>(`/api/v1/evals/bootstrap/candidates${qs ? `?${qs}` : ''}`);
    },
    acceptBootstrapCandidates: (body: { bootstrap_run_id: string; candidate_indices?: number[]; candidate_ids?: string[] }) =>
      post<import('./types').ListResponse<import('./types').EvalTask>>('/api/v1/evals/bootstrap/accept', body),
    reviewBootstrapCandidate: (candidateId: string, body: { status: import('./types').EvalBootstrapCandidateStatus; rejection_reason?: string }) =>
      patch<import('./types').SingleResponse<{ candidate_id: string; status: import('./types').EvalBootstrapCandidateStatus; rejection_reason?: string }>>(`/api/v1/evals/bootstrap/candidates/${candidateId}`, body),
    listDatasets: (params?: { repository_id?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.repository_id) searchParams.set('repository_id', params.repository_id);
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').EvalDataset>>(`/api/v1/evals/datasets${qs ? `?${qs}` : ''}`);
    },
    createDataset: (body: { name: string; dataset_type: import('./types').EvalDatasetType; repository_id?: string; description?: string; source_summary?: string }) =>
      post<import('./types').SingleResponse<import('./types').EvalDataset>>('/api/v1/evals/datasets', body),
    addDatasetTask: (datasetId: string, body: { task_id: string; slice_key?: string }) =>
      post<import('./types').SingleResponse<import('./types').EvalDatasetTask>>(`/api/v1/evals/datasets/${datasetId}/tasks`, body),
    listReleaseGates: () =>
      get<import('./types').ListResponse<import('./types').EvalReleaseGate>>('/api/v1/evals/release-gates'),
    upsertReleaseGate: (body: {
      gate_name: string;
      enabled?: boolean;
      dataset_id?: string;
      min_pass_at_1?: number;
      min_pass_at_k?: number;
      max_policy_violations?: number;
      max_regression_delta?: number;
      canary_stages?: unknown;
      rollback_rules?: unknown;
    }) => post<import('./types').SingleResponse<import('./types').EvalReleaseGate>>('/api/v1/evals/release-gates', body),
  },
  usage: {
    getSummary: (params?: { start?: string; end?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.start) searchParams.set('start', params.start);
      if (params?.end) searchParams.set('end', params.end);
      const qs = searchParams.toString();
      return get<import('./types').SingleResponse<import('./types').UsageSummary>>(`/api/v1/usage${qs ? `?${qs}` : ''}`);
    },
    getTimeseries: (params: { start: string; end: string; group_by?: string; stack_by?: string; user_id?: string; capacity?: string; agent?: string; model?: string; reasoning?: string }) => {
      const searchParams = new URLSearchParams({ start: params.start, end: params.end });
      if (params.group_by) searchParams.set('group_by', params.group_by);
      if (params.stack_by) searchParams.set('stack_by', params.stack_by);
      if (params.user_id) searchParams.set('user_id', params.user_id);
      if (params.capacity) searchParams.set('capacity', params.capacity);
      if (params.agent) searchParams.set('agent', params.agent);
      if (params.model) searchParams.set('model', params.model);
      if (params.reasoning) searchParams.set('reasoning', params.reasoning);
      return get<import('./types').SingleResponse<import('./types').UsageTimeseriesResponse>>(`/api/v1/usage/timeseries?${searchParams.toString()}`);
    },
    getBreakdown: (params: { start: string; end: string; dimension?: string; sort?: string; limit?: number; agent?: string; model?: string; reasoning?: string }) => {
      const searchParams = new URLSearchParams({ start: params.start, end: params.end });
      if (params.dimension) searchParams.set('dimension', params.dimension);
      if (params.sort) searchParams.set('sort', params.sort);
      if (params.limit) searchParams.set('limit', String(params.limit));
      if (params.agent) searchParams.set('agent', params.agent);
      if (params.model) searchParams.set('model', params.model);
      if (params.reasoning) searchParams.set('reasoning', params.reasoning);
      return get<import('./types').ListResponse<import('./types').UsageBreakdownRow>>(`/api/v1/usage/breakdown?${searchParams.toString()}`);
    },
    getExportUrl: (params: { start: string; end: string; granularity?: string; dimension?: string; tz?: string; agent?: string; model?: string; reasoning?: string }) => {
      const searchParams = new URLSearchParams({ start: params.start, end: params.end });
      if (params.granularity) searchParams.set('granularity', params.granularity);
      if (params.dimension) searchParams.set('dimension', params.dimension);
      if (params.tz) searchParams.set('tz', params.tz);
      if (params.agent) searchParams.set('agent', params.agent);
      if (params.model) searchParams.set('model', params.model);
      if (params.reasoning) searchParams.set('reasoning', params.reasoning);
      // window.open() can't send X-Active-Org-ID, so for multi-org users the
      // backend's session-hint org may not match the actively-viewed org.
      // Pass org_id explicitly; backend membership-checks it.
      const activeOrgId = getActiveOrgId();
      if (activeOrgId) searchParams.set('org_id', activeOrgId);
      return `${API_BASE}/api/v1/usage/export?${searchParams.toString()}`;
    },
  },
  reviewComments: {
    list: (params?: { pull_request_id?: string; filter_status?: string; cursor?: string }) => {
      const searchParams = new URLSearchParams();
      if (params?.pull_request_id) searchParams.set('pull_request_id', params.pull_request_id);
      if (params?.filter_status) searchParams.set('filter_status', params.filter_status);
      if (params?.cursor) searchParams.set('cursor', params.cursor);
      const qs = searchParams.toString();
      return get<import('./types').ListResponse<import('./types').ReviewComment>>(`/api/v1/review-comments${qs ? `?${qs}` : ''}`);
    },
  },
};
