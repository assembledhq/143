package codereview

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/assembledhq/143/internal/services/github/telemetry"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type assessmentOrgFixture struct{ org models.Organization }

type assessmentExternalFixture struct{ digest string }

type assessmentTeamFixture struct {
	active bool
	err    error
}

func (f assessmentTeamFixture) IsActiveTeamMember(context.Context, int64, string, string, string) (bool, error) {
	return f.active, f.err
}

func (f assessmentExternalFixture) ResolveCodeReviewExternalContext(context.Context, uuid.UUID) (string, string, error) {
	if f.digest == "" {
		return "review tool instructions", "external-digest", nil
	}
	return "review tool instructions", f.digest, nil
}

func (f assessmentOrgFixture) GetByID(context.Context, uuid.UUID) (models.Organization, error) {
	return f.org, nil
}

type assessmentVisualFixture struct {
	snapshot models.CodeReviewVisualEvidenceSnapshot
	request  CaptureVisualEvidenceInput
	restored bool
}

func (f *assessmentVisualFixture) Capture(ctx context.Context, in CaptureVisualEvidenceInput) (models.CodeReviewVisualEvidenceSnapshot, error) {
	f.request = in
	if !f.restored && in.Discover != nil {
		if _, err := in.Discover(ctx); err != nil {
			return models.CodeReviewVisualEvidenceSnapshot{}, err
		}
	}
	return f.snapshot, nil
}

type assessmentFilesFixture struct{}

func (assessmentFilesFixture) ListPullRequestFiles(context.Context, PullRequestFilesRequest) ([]PullRequestFile, error) {
	return []PullRequestFile{{Filename: "web/view.tsx", Status: "modified", Patch: "@@ -1 +1 @@\n-old\n+new"}}, nil
}

type assessmentSnapshotFixture struct {
	guidance                          *models.CodeReviewRepositoryGuidance
	guidanceErr                       error
	guidanceCalls                     int
	snapshot                          ghservice.CodeReviewPullRequestSnapshot
	changeDuringCapture               bool
	calls, snapshotCalls, healthCalls int
	syncErr                           error
	textSources                       []ghservice.CodeReviewTextSource
	textCalls, combinedCalls          int
	discoveryErr                      error
	textHead, textBody                *string
	incompleteText                    bool
	metadata                          []telemetry.RequestMetadata
}

func (f *assessmentSnapshotFixture) CaptureCodeReviewRepositoryGuidance(context.Context, uuid.UUID, uuid.UUID) (models.CodeReviewRepositoryGuidance, error) {
	f.guidanceCalls++
	if f.guidance != nil {
		return *f.guidance, f.guidanceErr
	}
	return models.CodeReviewRepositoryGuidance{Branch: "master"}, f.guidanceErr
}

func (f *assessmentSnapshotFixture) recordMetadata(ctx context.Context) {
	metadata, _ := telemetry.RequestMetadataFromContext(ctx)
	f.metadata = append(f.metadata, metadata)
}

func (f *assessmentSnapshotFixture) PrepareCodeReviewPullRequestSnapshot(ctx context.Context, _ uuid.UUID, _ uuid.UUID) (ghservice.CodeReviewPullRequestSnapshotReader, error) {
	f.recordMetadata(ctx)
	return func(ctx context.Context, _ int) (ghservice.CodeReviewPullRequestSnapshot, error) {
		f.recordMetadata(ctx)
		f.calls++
		f.snapshotCalls++
		snapshot := f.snapshot
		if f.changeDuringCapture && f.calls > 1 {
			snapshot.Body += " changed intent"
		}
		return snapshot, nil
	}, nil
}
func (f *assessmentSnapshotFixture) SyncCodeReviewPullRequestState(ctx context.Context, _ uuid.UUID, _ uuid.UUID) (ghservice.CodeReviewPullRequestSnapshot, error) {
	f.recordMetadata(ctx)
	f.calls++
	f.healthCalls++
	return f.snapshot, f.syncErr
}
func (f *assessmentSnapshotFixture) DiscoverCodeReviewTextEvidence(ctx context.Context, _ uuid.UUID, _ uuid.UUID, _ int) (ghservice.CodeReviewTextDiscovery, error) {
	f.recordMetadata(ctx)
	f.textCalls++
	return f.textDiscovery(), f.discoveryErr
}

func (f *assessmentSnapshotFixture) textDiscovery() ghservice.CodeReviewTextDiscovery {
	discovery := ghservice.CodeReviewTextDiscovery{HeadSHA: f.snapshot.HeadSHA, Body: f.snapshot.Body, Sources: f.textSources, Complete: !f.incompleteText}
	if f.textHead != nil {
		discovery.HeadSHA = *f.textHead
	}
	if f.textBody != nil {
		discovery.Body = *f.textBody
	}
	return discovery
}

func (f *assessmentSnapshotFixture) DiscoverCodeReviewEvidence(ctx context.Context, _ uuid.UUID, _ uuid.UUID, _ int) (ghservice.CodeReviewEvidenceDiscovery, error) {
	f.recordMetadata(ctx)
	f.combinedCalls++
	return ghservice.CodeReviewEvidenceDiscovery{Text: f.textDiscovery()}, f.discoveryErr
}

type assessmentScheduleFixture func(context.Context, uuid.UUID, uuid.UUID) (models.CodeReviewPRState, error)

func (f assessmentScheduleFixture) Get(ctx context.Context, orgID, prID uuid.UUID) (models.CodeReviewPRState, error) {
	return f(ctx, orgID, prID)
}

func TestAssessmentInputCaptureBracketsMutableSources(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                                                                                  string
		guidanceFailure                                                                       bool
		change, staleHealth, incompleteVisual, overflow, closed, syncFailure, invalidSettings bool
		restored, discoveryFailure, incompleteText, textHeadChanged, textBodyChanged          bool
	}{
		{name: "guidance fetch failure", guidanceFailure: true}, {name: "complete capture"}, {name: "restored visual captures only text", restored: true}, {name: "shared provider failure", discoveryFailure: true}, {name: "shared text over budget", incompleteText: true}, {name: "shared text head changes", textHeadChanged: true}, {name: "shared text body changes", textBodyChanged: true}, {name: "intent changes during capture", change: true}, {name: "health for old head", staleHealth: true}, {name: "incomplete visual discovery", incompleteVisual: true}, {name: "visual source overflow", overflow: true}, {name: "closed target", closed: true}, {name: "failed gate refresh", syncFailure: true}, {name: "invalid settings JSON", invalidSettings: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orgID, repoID, prID, policyID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			in := AssessmentInputCaptureRequest{OrgID: orgID, RepositoryID: repoID, PullRequestID: prID, SessionID: uuid.New(), AssessmentID: uuid.New(), Fresh: true}
			head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
			policy := models.CodeReviewPolicyRecord{ID: policyID, OrgID: orgID, Version: 1, Enabled: true}
			cfg := policy.Config()
			policies := &policyStub{resolved: models.CodeReviewResolvedPolicy{Config: cfg, Policy: &policy}}
			snapshots := &assessmentSnapshotFixture{snapshot: ghservice.CodeReviewPullRequestSnapshot{State: "open", Number: 42, Title: "Update view", Body: "Intent stays unchanged", HeadSHA: head, BaseSHA: base, BaseRef: "main"}, changeDuringCapture: tt.change}
			if tt.guidanceFailure {
				snapshots.guidanceErr = errors.New("guidance unavailable")
			}
			if tt.discoveryFailure {
				snapshots.discoveryErr = errors.New("shared inventory unavailable")
			}
			snapshots.incompleteText = tt.incompleteText
			if tt.textHeadChanged {
				changed := strings.Repeat("c", 40)
				snapshots.textHead = &changed
			}
			if tt.textBodyChanged {
				changed := "changed description"
				snapshots.textBody = &changed
			}
			if tt.closed {
				snapshots.snapshot.State = "closed"
			}
			if tt.syncFailure {
				snapshots.syncErr = errors.New("provider unavailable")
			}
			health := models.PullRequestHealthCurrent{HeadSHA: head, BaseSHA: base, SummaryJSON: json.RawMessage(`{"checks_confirmed":true,"check_set_complete":true,"checks":[]}`)}
			if tt.staleHealth {
				health.HeadSHA = "old"
			}
			prs := &pullRequestStub{result: models.PullRequest{ID: prID, OrgID: orgID, GitHubRepo: "acme/web", GitHubPRNumber: 42}, health: health}
			visual := &assessmentVisualFixture{snapshot: models.CodeReviewVisualEvidenceSnapshot{AssessmentID: &in.AssessmentID, Complete: !tt.incompleteVisual, Overflow: tt.overflow}, restored: tt.restored}
			orgSettings := json.RawMessage(`{}`)
			if tt.invalidSettings {
				orgSettings = json.RawMessage(`{broken`)
			}
			s := NewAssessmentInputCaptureService(policies, prs, &visualEvidenceRepositoryStoreStub{repository: models.Repository{ID: repoID, OrgID: orgID, FullName: "acme/web", InstallationID: 1}}, assessmentOrgFixture{models.Organization{Settings: orgSettings}}, snapshots, visual, assessmentFilesFixture{})
			s.SetExternalContextResolver(assessmentExternalFixture{})
			parentMetadata := telemetry.RequestMetadata{Caller: "review_fixture", SyncReason: "code_review", HealthOrigin: "direct", InstallationID: 1}
			ctx := telemetry.WithRequestMetadata(context.Background(), parentMetadata)
			result, err := s.CaptureAssessmentInputs(ctx, in)
			expectedMetadata := parentMetadata
			expectedMetadata.OrgID = orgID.String()
			expectedMetadata.SessionID = in.SessionID.String()
			expectedMetadata.AssessmentID = in.AssessmentID
			expectedMetadata.PullRequestID = prID
			for _, actual := range snapshots.metadata {
				require.Equal(t, expectedMetadata, actual, "all snapshot preparation, health, discovery and final bracket calls must retain validated ownership and caller metadata")
			}
			if tt.guidanceFailure || tt.change || tt.staleHealth || tt.incompleteVisual || tt.overflow || tt.closed || tt.syncFailure || tt.invalidSettings || tt.discoveryFailure || tt.incompleteText || tt.textHeadChanged || tt.textBodyChanged {
				require.Error(t, err, "capture must reject mixed, stale, or unavailable inputs")
				if tt.guidanceFailure {
					require.NotErrorIs(t, err, ErrAssessmentReuseUnavailable, "guidance failure must not allow unguided legacy fallback")
				}
				if tt.closed {
					require.ErrorIs(t, err, ErrReviewIneligible, "terminal snapshots must remain deterministic ineligibility rather than a retryable capture error")
				}
				if tt.overflow {
					require.ErrorIs(t, err, ErrAssessmentReuseUnavailable, "visual source overflow should permit legacy full review without reuse")
				}
				if tt.invalidSettings {
					require.ErrorIs(t, err, ErrAssessmentReuseUnavailable, "invalid raw settings must never hash as an empty contract")
				}
				return
			}
			require.NoError(t, err, "complete authoritative inputs should produce a manifest")
			require.NoError(t, ValidateReviewInputManifest(result.Manifest), "persisted manifest must rebuild exactly")
			require.Equal(t, "main", result.Manifest.Code.BaseRef, "base ref must come from GitHub rather than repository default")
			require.Equal(t, &models.CodeReviewRepositoryGuidance{Branch: "master"}, result.Manifest.Contract.RepositoryGuidance, "guidance must come from default branch independently of PR base")
			require.True(t, result.Manifest.Gates.ChecksVerified, "complete confirmed check inventory should support check-only rechecks")
			require.Equal(t, head, result.Health.HeadSHA, "captured health must describe the exact reviewed head")
			require.True(t, result.Health.ChecksConfirmed, "captured health should preserve confirmed check provenance")
			require.Equal(t, []ReviewTextEvidence{newReviewTextEvidence("pull_request_description", "42", "https://github.com/acme/web/pull/42", "", "Intent stays unchanged", "full")}, result.Manifest.TextEvidence.Items, "full PR description should be immutable citable text")
			if tt.restored {
				require.Equal(t, 0, snapshots.combinedCalls, "restored visual checkpoint should avoid combined remote discovery")
				require.Equal(t, 1, snapshots.textCalls, "restored capture should read fresh bounded text once")
			} else {
				require.Equal(t, 1, snapshots.combinedCalls, "uncached capture should share one discovery between text and images")
				require.Equal(t, 0, snapshots.textCalls, "shared inventory must avoid a second standalone text discovery")
			}
			require.Equal(t, 2, snapshots.calls, "provider snapshot must bracket files and visual capture")
			require.Equal(t, 1, snapshots.healthCalls, "assessment must reuse the authoritative snapshot from one fresh health refresh")
			require.Equal(t, 1, snapshots.snapshotCalls, "assessment must keep one independent final PR read without an initial duplicate")
			require.True(t, visual.request.Fresh, "publication refresh must bypass immutable visual snapshot restoration")
			require.Equal(t, in.AssessmentID, *visual.request.AssessmentID, "capture must retain assessment identity")
			in.RequestContext = &ReviewRequestContext{UseReviewHistory: true}
			historyCapture, err := s.CaptureAssessmentInputs(context.Background(), in)
			require.NoError(t, err, "history enrollment should be captured for retry and fallback")
			require.Equal(t, ReviewRequestInput{UseReviewHistory: true}, historyCapture.Manifest.Request, "capture must preserve the per-request history option")
			require.NotEqual(t, result.Manifest.RequestDigest, historyCapture.Manifest.RequestDigest, "history selection must change captured request identity")
			// Repeated settings with different versions must never reproduce an
			// input digest for an older, uncertain publication.
			var schedule models.CodeReviewPRState
			s.SetPRSizeLimitOverrideReader(assessmentScheduleFixture(func(_ context.Context, actualOrgID, actualPRID uuid.UUID) (models.CodeReviewPRState, error) {
				require.Equal(t, []uuid.UUID{orgID, prID}, []uuid.UUID{actualOrgID, actualPRID}, "lookup must scope the saved override to its tenant and PR")
				return schedule, nil
			}))
			in.RequestContext = &ReviewRequestContext{PRSizeLimitOverride: true, OverrideSizeLimits: true}
			policies.resolved.Config.RiskPolicy.AllowSizeLimitOverride = true
			schedule = models.CodeReviewPRState{SizeLimitsOverridden: true, SizeLimitOverrideVersion: 1}
			firstGrant, err := s.CaptureAssessmentInputs(ctx, in)
			require.NoError(t, err, "capture should fingerprint the current grant")
			require.Equal(t, ReviewRequestInput{PRSizeLimitOverride: true, PRSizeLimitOverrideVersion: 1}, firstGrant.Manifest.Request, "the first saved override should participate in input identity")
			schedule = models.CodeReviewPRState{SizeLimitOverrideVersion: 2}
			restoredLimits, err := s.CaptureAssessmentInputs(ctx, in)
			require.NoError(t, err, "capture should fingerprint restored limits")
			require.Equal(t, ReviewRequestInput{PRSizeLimitOverrideVersion: 2}, restoredLimits.Manifest.Request, "the historical request context must not override restored limits")
			schedule = models.CodeReviewPRState{SizeLimitsOverridden: true, SizeLimitOverrideVersion: 3}
			secondGrant, err := s.CaptureAssessmentInputs(ctx, in)
			require.NoError(t, err, "capture should accept a later grant")
			require.NotEqual(t, firstGrant.Manifest.InputDigest, secondGrant.Manifest.InputDigest, "a later grant must not reauthorize an older publication")
			policies.resolved.Config.RiskPolicy.AllowSizeLimitOverride = false
			policyDisabled, err := s.CaptureAssessmentInputs(ctx, in)
			require.NoError(t, err, "capture should still work after disabling overrides in the org policy")
			require.Equal(t, ReviewRequestInput{PRSizeLimitOverrideVersion: 3}, policyDisabled.Manifest.Request, "an active saved setting must require current policy permission")
			s.SetPRSizeLimitOverrideReader(nil)
			in.RequestContext = nil
			snapshots.guidance = &models.CodeReviewRepositoryGuidance{Branch: "master", Present: true, BlobSHA: strings.Repeat("d", 40), Content: "Updated default branch guidance"}
			updatedGuidance, err := s.CaptureAssessmentInputs(context.Background(), in)
			require.NoError(t, err, "same-head review must recapture current default branch guidance")
			require.Equal(t, snapshots.guidance, updatedGuidance.Manifest.Contract.RepositoryGuidance, "captured manifest must preserve actual guidance bytes")
			require.Equal(t, RecheckReasonContractChanged, RecheckBaselineChange(updatedGuidance.Manifest, result.Manifest), "guidance updates must force a full review without a rebase")
			calls := snapshots.guidanceCalls
			snapshots.guidanceErr = errors.New("live guidance is unavailable after reviewers start")
			for _, contract := range []ReviewContractInput{result.Manifest.Contract, {}} {
				in.CapturedContract = &contract
				pinned, err := s.CaptureAssessmentInputs(ctx, in)
				require.NoError(t, err, "post-start capture should preserve pinned and historical guidance")
				require.Equal(t, contract.RepositoryGuidance, pinned.Manifest.Contract.RepositoryGuidance, "post-start capture must keep the exact guidance used by reviewers")
				require.Equal(t, calls, snapshots.guidanceCalls, "post-start capture must avoid the repository guidance endpoint")
			}
			in.CapturedContract = nil
			snapshots.guidanceErr = nil
			s.SetExternalContextResolver(assessmentExternalFixture{digest: "changed-integration-tools"})
			changed, err := s.CaptureAssessmentInputs(context.Background(), in)
			require.NoError(t, err, "changed external prompt context should remain capturable")
			require.NotEqual(t, result.Manifest.ContractDigest, changed.Manifest.ContractDigest, "integration prompt changes must invalidate source contract")
			policies.resolved.Config.RiskPolicy.EligibleAuthorTeams = []string{"acme/reviewers"}
			snapshots.snapshot.AuthorLogin = "alice"
			_, err = s.CaptureAssessmentInputs(context.Background(), in)
			require.ErrorIs(t, err, ErrAssessmentReuseUnavailable, "unfingerprinted author team membership must disallow reuse")
			s.SetAuthorTeamMembershipChecker(assessmentTeamFixture{err: errors.New("provider unavailable")})
			_, err = s.CaptureAssessmentInputs(context.Background(), in)
			require.Error(t, err, "author team provider failure must remain retryable")
			require.NotErrorIs(t, err, ErrAssessmentReuseUnavailable, "team provider failure must not be treated as deterministic ineligibility")
			s.SetAuthorTeamMembershipChecker(assessmentTeamFixture{active: true})
			member, err := s.CaptureAssessmentInputs(context.Background(), in)
			require.NoError(t, err, "active author membership should be captured")
			s.SetAuthorTeamMembershipChecker(assessmentTeamFixture{active: false})
			nonmember, err := s.CaptureAssessmentInputs(context.Background(), in)
			require.NoError(t, err, "inactive author membership should be captured")
			require.NotEqual(t, member.Manifest.GateDigest, nonmember.Manifest.GateDigest, "author team membership changes must invalidate approval gates")
		})
	}
}

func TestAssessmentInputCaptureCheckStatusProvenance(t *testing.T) {
	t.Parallel()
	orgID, repoID, prID := uuid.New(), uuid.New(), uuid.New()
	in := AssessmentInputCaptureRequest{OrgID: orgID, RepositoryID: repoID, PullRequestID: prID, SessionID: uuid.New(), AssessmentID: uuid.New()}
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	policy := models.CodeReviewPolicyRecord{ID: uuid.New(), OrgID: orgID, Version: 1, Enabled: true}
	policies := &policyStub{resolved: models.CodeReviewResolvedPolicy{Config: policy.Config(), Policy: &policy}}
	snapshots := &assessmentSnapshotFixture{snapshot: ghservice.CodeReviewPullRequestSnapshot{State: "open", Number: 42, Title: "Update view", Body: "Purpose\n## Testing\nPending CI\n", HeadSHA: head, BaseSHA: base, BaseRef: "main"}}
	prs := &pullRequestStub{result: models.PullRequest{ID: prID, OrgID: orgID, GitHubRepo: "acme/web", GitHubPRNumber: 42}, health: models.PullRequestHealthCurrent{HeadSHA: head, BaseSHA: base, SummaryJSON: json.RawMessage(`{"merge_state":"blocked","needs_agent_action":true,"failing_test_count":1,"checks_confirmed":true,"check_set_complete":true,"checks":[{"name":"unit","category":"test","status":"failed","provider":"GitHub","details_url":"https://example.test/check","summary":"tests failed"}]}`)}}
	visual := &assessmentVisualFixture{snapshot: models.CodeReviewVisualEvidenceSnapshot{AssessmentID: &in.AssessmentID, Complete: true}}
	s := NewAssessmentInputCaptureService(policies, prs, &visualEvidenceRepositoryStoreStub{repository: models.Repository{ID: repoID, OrgID: orgID, FullName: "acme/web", InstallationID: 1}}, assessmentOrgFixture{models.Organization{Settings: json.RawMessage(`{}`)}}, snapshots, visual, assessmentFilesFixture{})
	s.SetExternalContextResolver(assessmentExternalFixture{})
	failed, err := s.CaptureAssessmentInputs(context.Background(), in)
	require.NoError(t, err, "failed check projection should be capturable")
	require.Equal(t, 3, len(failed.Manifest.TextEvidence.Items), "full body, Testing section, and check status should be citable")
	check := failed.Manifest.TextEvidence.Items[0]
	for _, item := range failed.Manifest.TextEvidence.Items {
		if item.Surface == "check_status" {
			check = item
		}
	}
	require.Equal(t, "status", check.Section, "check source should declare status-only semantics")
	require.Contains(t, check.Content, "Status: failed", "check evidence should quote the authoritative status")
	require.Equal(t, "https://example.test/check", check.SourceURL, "details URL should be retained as provenance")
	prs.health.SummaryJSON = json.RawMessage(`{"merge_state":"clean","needs_agent_action":false,"failing_test_count":0,"checks_confirmed":true,"check_set_complete":true,"checks":[{"name":"unit","category":"test","status":"passed","provider":"GitHub","details_url":"https://example.test/check","summary":"tests passed"}]}`)
	passed, err := s.CaptureAssessmentInputs(context.Background(), in)
	require.NoError(t, err, "passing check projection should be capturable")
	require.Equal(t, failed.Manifest.Gates.EligibilityDigest, passed.Manifest.Gates.EligibilityDigest, "check-only update should preserve independent eligibility gates")
	require.NotEqual(t, failed.Manifest.Gates.ChecksDigest, passed.Manifest.Gates.ChecksDigest, "check status change should alter the verified check digest")
	require.NotEqual(t, failed.Manifest.TextDigest, passed.Manifest.TextDigest, "check status change should alter citable text evidence")
	plan := PlanReviewRecheck(RecheckPlanInput{Current: &passed.Manifest, Baseline: &RecheckBaseline{Inputs: failed.Manifest, CompletedFull: true, CoverageComplete: true}})
	require.Equal(t, RecheckPlan{Route: RecheckRouteEvidenceOnly, Reason: RecheckReasonChecksChanged}, plan, "fresh verified CI success should qualify without changing code or intent")
}
