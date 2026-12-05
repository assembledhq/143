package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type fixedRecheckCapture struct {
	result          codereviewsvc.AssessmentInputCaptureResult
	changedManifest *codereviewsvc.ReviewInputManifest
	flipOnCall      int
	calls           int
	captureErr      error
	failOnCall      int
	onCapture       func(context.Context)
}

func (f *fixedRecheckCapture) CaptureAssessmentInputs(ctx context.Context, _ codereviewsvc.AssessmentInputCaptureRequest) (codereviewsvc.AssessmentInputCaptureResult, error) {
	f.calls++
	if f.onCapture != nil {
		f.onCapture(ctx)
	}
	if f.captureErr != nil && (f.failOnCall == 0 || f.calls == f.failOnCall) {
		return codereviewsvc.AssessmentInputCaptureResult{}, f.captureErr
	}
	result := f.result
	if f.changedManifest != nil && f.calls >= f.flipOnCall {
		result.Manifest = *f.changedManifest
	}
	return result, nil
}

type fakeRecheckPublisher struct {
	submitErr       error
	reconcileErr    error
	requests        []codereviewsvc.SubmitReviewRequest
	reconciliations []codereviewsvc.SubmitReviewRequest
}

type fakeRecheckLifecycle struct {
	fallbacks   []uuid.UUID
	refreshes   []uuid.UUID
	assessments *db.CodeReviewAssessmentStore
	txStarter   db.TxStarter
}

func (*fakeRecheckLifecycle) QueueReviewChanged(context.Context, codereviewsvc.ReviewChangedInput) (codereviewsvc.ReviewRequestedResult, error) {
	return codereviewsvc.ReviewRequestedResult{}, nil
}

func (*fakeRecheckLifecycle) HandleReviewChanged(context.Context, codereviewsvc.ReviewChangedInput) (codereviewsvc.ReviewRequestedResult, error) {
	return codereviewsvc.ReviewRequestedResult{}, nil
}

func (f *fakeRecheckLifecycle) FallbackAssessmentToFull(_ context.Context, _ uuid.UUID, assessmentID uuid.UUID, _ string) error {
	f.fallbacks = append(f.fallbacks, assessmentID)
	return nil
}

func (f *fakeRecheckLifecycle) RefreshUnsentEvidenceAssessment(ctx context.Context, orgID, assessmentID uuid.UUID, reason string) error {
	a, err := f.assessments.GetByID(ctx, orgID, assessmentID)
	if err != nil {
		return err
	}
	if a.Status == models.CodeReviewAssessmentSuperseded && a.FailureDetail != nil && strings.HasPrefix(*a.FailureDetail, "evidence_recheck:") {
		f.refreshes = append(f.refreshes, assessmentID)
		return nil
	}
	if a.Status == models.CodeReviewAssessmentPublishing {
		err = f.assessments.SupersedeUnsentPublication(ctx, orgID, assessmentID, a.Generation, a.InputDigest, "evidence_recheck:"+reason)
	} else {
		err = f.assessments.Supersede(ctx, orgID, assessmentID, a.Generation, a.InputDigest, "evidence_recheck:"+reason)
	}
	if err != nil {
		return err
	}
	if err = db.NewCodeReviewScheduleStore(f.txStarter).SettleAssessment(ctx, orgID, assessmentID); err != nil {
		return err
	}
	f.refreshes = append(f.refreshes, assessmentID)
	return nil
}

func (f *fakeRecheckPublisher) SubmitReview(_ context.Context, req codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
	f.requests = append(f.requests, req)
	if f.submitErr != nil {
		return codereviewsvc.SubmitReviewResult{}, f.submitErr
	}
	return codereviewsvc.SubmitReviewResult{ID: 77, URL: "https://example.invalid/review/77", SubmittedCommitSHA: req.HeadSHA}, nil
}

func (f *fakeRecheckPublisher) ReconcileAssessmentPublication(_ context.Context, req codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	f.reconciliations = append(f.reconciliations, req)
	return codereviewsvc.SubmitReviewResult{}, false, f.reconcileErr
}

// This fixture deliberately uses the complete migration chain. It checks the
// supervisor against real assessment, dispatch, message, inbox, and job rows;
// adapter execution and GitHub publication are separate boundaries.
//
//nolint:paralleltest // Rejection subtests share one supervisor fixture and PR reservation.
func TestCodeReviewRecheckSupervisorPostgres(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL for PostgreSQL supervisor proof")
	}
	ctx := context.Background()
	pool := fullRecoveryPostgresPool(t, ctx)
	var err error
	org, integration, repo, pr, policy, session, thread, metadata, baseline, recheck := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	repoName := "test/recheck"
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO organizations(id,name) VALUES($1,'Review Test')`, []any{org}},
		{`INSERT INTO integrations(id,org_id,provider) VALUES($1,$2,'github')`, []any{integration, org}},
		{`INSERT INTO repositories(id,org_id,integration_id,github_id,full_name,clone_url,installation_id) VALUES($1,$2,$3,1,$4,'https://example.invalid/recheck.git',1)`, []any{repo, org, integration, repoName}},
		{`INSERT INTO sessions(id,org_id,origin,status) VALUES($1,$2,'code_review','idle')`, []any{session, org}},
		{`INSERT INTO pull_requests(id,org_id,github_pr_number,github_pr_url,github_repo,title) VALUES($1,$2,7,'https://example.invalid/pr/7',$3,'Visual change')`, []any{pr, org, repoName}},
		{`INSERT INTO code_review_policies(id,org_id,repository_id,version,approval_mode,description_policy,risk_policy,agent_roster,review_instructions,automated_approval_policy,continuation_policy) VALUES($1,$2,NULL,1,'approve_acceptable','{}','{}','{}','','', '{"enabled":true}')`, []any{policy, org}},
		{`INSERT INTO code_review_session_metadata(id,org_id,session_id,repository_id,pull_request_id,policy_id,base_sha,head_sha,trigger_source,status,review_output_key) VALUES($1,$2,$3,$4,$5,$6,'base','head','slash_command','completed','baseline-output')`, []any{metadata, org, session, repo, pr, policy}},
		{`INSERT INTO session_threads(id,org_id,session_id,agent_type,label,status,execution_mode,filesystem_mode) VALUES($1,$2,$3,'codex','Orchestrator','idle','review','read_only')`, []any{thread, org, session}},
	} {
		_, err = pool.Exec(ctx, stmt.sql, stmt.args...)
		require.NoError(t, err, "seed complete supervisor parent")
	}
	visualReq := models.CodeReviewDescriptionRequirement{Key: "screenshot", Title: "Screenshot", Prompt: "Show UI", Required: true, EvidenceKind: models.CodeReviewDescriptionEvidenceKindVisual}
	policyConfig := models.DefaultCodeReviewPolicyConfig()
	policyConfig.ContinuationPolicy = &models.CodeReviewContinuationPolicy{Enabled: true}
	policyConfig.ApprovalMode = models.CodeReviewApprovalModeApproveAcceptable
	policyConfig.AgentRoster.RequireReviewerQuorum = 1
	policyConfig.AgentRoster.Reviewers = []models.AgentType{models.AgentTypeCodex}
	policyConfig.DescriptionPolicy.Requirements = []models.CodeReviewDescriptionRequirement{visualReq}
	manifestInput := codereviewsvc.ReviewInputCapture{
		Code:     codereviewsvc.ReviewCodeInput{OrgID: org, RepositoryID: repo, PullRequestID: pr, HeadSHA: "head", BaseSHA: "base", BaseRef: "main", FilesComplete: true},
		Contract: codereviewsvc.ReviewContractInput{PolicyID: policy, PolicyVersion: 1, PolicyDigest: strings.Repeat("a", 64), RosterDigest: strings.Repeat("b", 64), ModelConfigurationDigest: strings.Repeat("c", 64), PromptContractVersion: "1", PromptContentDigest: strings.Repeat("d", 64), InstructionsDigest: strings.Repeat("e", 64), ExternalInputsComplete: true},
		Title:    "Visual change", Description: "Adds a screenshot for the UI change.", Visual: codereviewsvc.ReviewVisualInput{CaptureComplete: true, SourceProvenanceComplete: true, Images: []codereviewsvc.ReviewVisualImage{{SourceID: "image-1", SourceURL: "https://example.invalid/image.png", ContentDigest: strings.Repeat("f", 64)}}}, Gates: codereviewsvc.ReviewGateInput{SnapshotDigest: strings.Repeat("1", 64), EligibilityDigest: strings.Repeat("2", 64), ChecksDigest: strings.Repeat("3", 64), DynamicDigest: strings.Repeat("4", 64), ChecksVerified: true, Complete: true},
	}
	manifestInput.TextEvidence = codereviewsvc.ReviewTextInput{Complete: true, SourceProvenanceComplete: true, UnclassifiedDigest: strings.Repeat("0", 64), Items: []codereviewsvc.ReviewTextEvidence{
		{EvidenceID: "pr-body", Surface: "pull_request_description", ProviderObjectID: "7", SourceURL: "https://example.invalid/pr/7", Section: "full", Content: manifestInput.Description, ContentDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(manifestInput.Description)))},
		{EvidenceID: "test-log", Surface: "pull_request_comment", ProviderObjectID: "77", SourceURL: "https://example.invalid/pr/7#issuecomment-77", Section: "testing", Content: "The browser test passes with the changed UI.", ContentDigest: fmt.Sprintf("%x", sha256.Sum256([]byte("The browser test passes with the changed UI.")))},
	}}
	baselineInput := manifestInput
	baselineInput.TextEvidence.FullDiscussionCaptured = true
	baselineInput.Visual.Images = nil
	baselineInput.Title = "Original title"
	baselineInput.Description = "Screenshots pending. Requested by: original-author"
	baselineInput.Contract.PromptContentDigest = strings.Repeat("9", 64)
	baselineInput.Gates.ChecksVerified = false
	baselineInput.Gates.ChecksDigest = strings.Repeat("8", 64)
	baselineInput.TextEvidence.Items = append([]codereviewsvc.ReviewTextEvidence(nil), manifestInput.TextEvidence.Items[:1]...)
	baselineInput.TextEvidence.Items[0].Content = baselineInput.Description
	baselineInput.TextEvidence.Items[0].ContentDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(baselineInput.Description)))
	manifestInput.Request.SubstantiveText = "Check the new evidence."
	baselineManifest, err := codereviewsvc.BuildReviewInputManifest(baselineInput)
	require.NoError(t, err, "build prior full-review input manifest")
	baselineManifestJSON, err := json.Marshal(baselineManifest)
	require.NoError(t, err, "encode prior full-review input manifest")
	manifest, err := codereviewsvc.BuildReviewInputManifest(manifestInput)
	require.NoError(t, err, "build comparable immutable input manifest")
	manifestJSON, err := json.Marshal(manifest)
	require.NoError(t, err, "encode captured input manifest")
	assessmentSQL := `INSERT INTO code_review_revision_assessments(id,org_id,repository_id,repository_full_name,pull_request_id,metadata_id,session_id,policy_id,generation,source_assessment_id,base_sha,base_ref,head_sha,input_version,code_digest,contract_digest,intent_digest,visual_digest,request_digest,gate_digest,input_digest,input_manifest,review_scope,route_reason,coverage_complete,status,result_origin,decision,acceptable,structured_outcome,publication_key,publication_state,completed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'base','main','head',$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30)`
	_, err = pool.Exec(ctx, assessmentSQL, baseline, org, repo, repoName, pr, metadata, session, policy, 1, nil, baselineManifest.InputVersion, baselineManifest.CodeDigest, baselineManifest.ContractDigest, baselineManifest.IntentDigest, baselineManifest.VisualDigest, baselineManifest.RequestDigest, baselineManifest.GateDigest, baselineManifest.InputDigest, baselineManifestJSON, "full", "initial_full", true, "completed", "executed", "needs_human_review", false, json.RawMessage(`{}`), "baseline-publication", "not_required", time.Now().UTC())
	require.NoError(t, err, "seed complete full baseline assessment")
	_, err = pool.Exec(ctx, assessmentSQL, recheck, org, repo, repoName, pr, metadata, session, policy, 2, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "recheck-publication", "not_started", nil)
	require.NoError(t, err, "seed running evidence-only assessment")
	synthesis := codeReviewOrchestratorSynthesis{Summary: "Code is sound", ReviewSummary: "Visual evidence missing", DescriptionAssessments: []codeReviewDescriptionAssessment{{Key: "screenshot", Status: codeReviewDescriptionAssessmentMissing, EvidenceBasis: models.CodeReviewDescriptionEvidenceBasisMissing, Reason: "No screenshot yet"}}, Findings: []codeReviewOrchestratorFinding{}, HumanReviewReasons: []codeReviewOrchestratorHumanReviewReason{}}
	structured, err := json.Marshal(codeReviewOrchestratorStructuredResult{ThreadID: thread.String(), Synthesis: synthesis, SynthesisValidated: true, ReadOnly: true})
	require.NoError(t, err, "encode baseline orchestrator evidence")
	_, err = pool.Exec(ctx, `INSERT INTO code_review_agent_results(id,org_id,session_id,agent_provider,role,status,structured_result,assessment_id) VALUES($1,$2,$3,'codex','orchestrator','completed',$4,$5)`, uuid.New(), org, session, structured, baseline)
	require.NoError(t, err, "seed one completed baseline orchestrator")
	visual := models.CodeReviewVisualEvidenceSnapshot{Complete: true, Evidence: []models.CodeReviewVisualEvidence{{EvidenceID: "image-1", Source: models.CodeReviewVisualEvidenceSource{SourceID: "image-1"}, Status: models.CodeReviewVisualEvidenceFetchStatusAvailable, StoredURL: "https://example.invalid/image.png", ContentSHA256: strings.Repeat("f", 64)}}}
	capture := &fixedRecheckCapture{result: codereviewsvc.AssessmentInputCaptureResult{Manifest: manifest, VisualEvidence: visual, Policy: models.CodeReviewPolicyRecord{ContinuationPolicy: policyConfig.ContinuationPolicy, DescriptionPolicy: policyConfig.DescriptionPolicy, ApprovalMode: policyConfig.ApprovalMode, AgentRoster: policyConfig.AgentRoster, Enabled: true}}}
	stores := &Stores{CodeReviews: db.NewCodeReviewStore(pool), CodeReviewAssessments: db.NewCodeReviewAssessmentStore(pool), CodeReviewRechecks: db.NewCodeReviewRecheckStore(pool), SessionThreads: db.NewSessionThreadStore(pool), SessionMessages: db.NewSessionMessageStore(pool), ThreadSendTx: pool, Repositories: db.NewRepositoryStore(pool), PullRequests: db.NewPullRequestStore(pool)}
	publisher := &fakeRecheckPublisher{}
	services := &Services{CodeReviewInputCapture: capture, CodeReviewRechecksEnabled: true, CodeReviews: publisher, FrontendURL: "https://app.example.invalid"}
	handler := newRunCodeReviewRecheckHandler(stores, services, zerolog.Nop())
	jobJSON, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: recheck})
	require.NoError(t, err, "encode recheck job")
	supervisorJobID, supervisorLease := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO jobs(id,org_id,queue,job_type,payload,status,lock_token,dedupe_key) VALUES($1,$2,'agent','run_code_review_recheck',$3,'running',$4,$5)`, supervisorJobID, org, jobJSON, supervisorLease, "code_review_recheck:"+recheck.String())
	require.NoError(t, err, "seed real claimed supervisor job with admission dedupe")
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		consume bool
	}{
		{name: "rate limit preserves supervisor attempts", status: 403, body: `{"message":"API rate limit exceeded for installation ID 42"}`},
		{name: "transient capture consumes supervisor attempts", status: 503, consume: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// These cases exercise the same reserved supervisor before its first dispatch.
			capture.captureErr = fmt.Errorf("capture recheck inputs: %w", &ghservice.GitHubAPIError{StatusCode: tt.status, Body: []byte(tt.body)})
			captureErr := handler(jobctx.WithJobID(jobctx.WithLockToken(ctx, supervisorLease), supervisorJobID), "run_code_review_recheck", jobJSON)
			var retry *RetryableError
			require.ErrorAs(t, captureErr, &retry, "capture failures must enter the GitHub recovery policy before supervisor dispatch")
			require.Equal(t, tt.consume, retry.ConsumeAttempt, "GitHub throttling must not consume the supervisor's attempt budget")
			require.Equal(t, new(githubRateLimitMaxRetryDuration), retry.MaxRetryDuration, "supervisor capture retries must remain bounded by the GitHub recovery window")
		})
	}
	capture.captureErr = nil
	err = handler(jobctx.WithJobID(jobctx.WithLockToken(ctx, supervisorLease), supervisorJobID), "run_code_review_recheck", jobJSON)
	require.Error(t, err, "supervisor should wait for its bounded orchestrator turn")
	dispatch, err := stores.CodeReviewRechecks.Get(ctx, org, recheck)
	require.NoError(t, err, "one orchestrator dispatch should be durable")
	require.Equal(t, models.CodeReviewRecheckDispatchPending, dispatch.Status, "supervisor should await exact orchestrator receipt")
	priorCaptures := capture.calls
	err = handler(jobctx.WithJobID(jobctx.WithLockToken(ctx, supervisorLease), supervisorJobID), "run_code_review_recheck", jobJSON)
	require.Error(t, err, "pending exact continuation should keep supervisor waiting")
	require.Equal(t, priorCaptures, capture.calls, "pending supervisor poll should not recapture provider evidence")
	var reviewerJobs, continuationJobs int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE job_type='run_code_review'),COUNT(*) FILTER (WHERE job_type='continue_session') FROM jobs WHERE org_id=$1`, org).Scan(&reviewerJobs, &continuationJobs), "count reviewer and continuation jobs")
	require.Equal(t, 0, reviewerJobs, "visual-only recheck must not queue reviewers")
	require.Equal(t, 1, continuationJobs, "running supervisor dedupe must allow its one orchestrator continuation")
	lease := uuid.New()
	_, err = pool.Exec(ctx, `UPDATE jobs SET status='running',lock_token=$2 WHERE org_id=$1 AND id=$3`, org, lease, dispatch.JobID)
	require.NoError(t, err, "lease orchestrator continuation")
	owned, err := stores.CodeReviewRechecks.Claim(ctx, org, recheck, dispatch.JobID, lease, session, thread, dispatch.ExpectedTurn, dispatch.MessageID)
	require.NoError(t, err, "claim exact orchestrator turn")
	require.True(t, owned, "same job lease should own orchestrator turn")
	_, err = stores.CodeReviewRechecks.Complete(ctx, models.CodeReviewRecheckTurnCompletion{OrgID: org, AssessmentID: recheck, SessionID: session, ThreadID: thread, JobID: dispatch.JobID, LockToken: lease, ExpectedTurn: dispatch.ExpectedTurn, SessionTurn: 1, Summary: `{"wrong":"shape"}`, Result: &models.SessionResult{}, ProviderSessionID: "test-provider", SnapshotKey: "test-snapshot"})
	require.NoError(t, err, "persist synthetically malformed exact assistant turn")
	err = handler(ctx, "run_code_review_recheck", jobJSON)
	require.NoError(t, err, "malformed output should fail the assessment without publishing")
	afterMalformed, err := stores.CodeReviewAssessments.GetByID(ctx, org, recheck)
	require.NoError(t, err, "read malformed assessment")
	require.Equal(t, models.CodeReviewAssessmentFailed, afterMalformed.Status, "malformed output must retain baseline blockers and fail closed")
	require.Nil(t, afterMalformed.Decision, "malformed output cannot publish an approval")
	var totalJobs int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM jobs WHERE org_id=$1`, org).Scan(&totalJobs), "count all jobs after malformed response")
	require.Equal(t, 2, totalJobs, "malformed result must not enqueue a reviewer or another orchestrator")
	// Admission and execution enforce the same code/policy boundary. Even a
	// pre-created evidence assessment must start a new full review after drift.
	guardLifecycle := &fakeRecheckLifecycle{}
	services.CodeReviewLifecycle = guardLifecycle
	var expectedFallbacks []uuid.UUID
	for i, tt := range []struct {
		name   string
		change func(*codereviewsvc.ReviewInputCapture)
	}{
		{name: "code", change: func(c *codereviewsvc.ReviewInputCapture) { c.Code.HeadSHA = "new-head" }},
		{name: "policy", change: func(c *codereviewsvc.ReviewInputCapture) { c.Contract.PolicyDigest = strings.Repeat("7", 64) }},
	} {
		changed := manifestInput
		tt.change(&changed)
		changedManifest, buildErr := codereviewsvc.BuildReviewInputManifest(changed)
		require.NoError(t, buildErr, "build changed %s inputs", tt.name)
		changedJSON, marshalErr := json.Marshal(changedManifest)
		require.NoError(t, marshalErr, "encode changed %s inputs", tt.name)
		guardAssessment := uuid.New()
		_, err = pool.Exec(ctx, assessmentSQL, guardAssessment, org, repo, repoName, pr, metadata, session, policy, 20+i, baseline, changedManifest.InputVersion, changedManifest.CodeDigest, changedManifest.ContractDigest, changedManifest.IntentDigest, changedManifest.VisualDigest, changedManifest.RequestDigest, changedManifest.GateDigest, changedManifest.InputDigest, changedJSON, "evidence_only", "evidence_changed", false, "running", nil, nil, nil, nil, "guard-"+tt.name, "not_started", nil)
		require.NoError(t, err, "seed evidence assessment with changed %s", tt.name)
		_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET head_sha=$3 WHERE org_id=$1 AND id=$2`, org, guardAssessment, changedManifest.Code.HeadSHA)
		require.NoError(t, err, "align captured head for changed %s", tt.name)
		capture.result.Manifest = changedManifest
		guardJob, marshalErr := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: guardAssessment})
		require.NoError(t, marshalErr, "encode changed %s job", tt.name)
		require.NoError(t, handler(ctx, "run_code_review_recheck", guardJob), "changed %s must settle with a full-review fallback", tt.name)
		guardOutcome, loadErr := stores.CodeReviewAssessments.GetByID(ctx, org, guardAssessment)
		require.NoError(t, loadErr, "load changed %s outcome", tt.name)
		require.Equal(t, models.CodeReviewAssessmentFailed, guardOutcome.Status, "changed %s cannot reuse code coverage", tt.name)
		require.Equal(t, "full_review:baseline code or review policy changed", *guardOutcome.FailureDetail, "changed %s must force a full review", tt.name)
		expectedFallbacks = append(expectedFallbacks, guardAssessment)
	}
	require.Equal(t, expectedFallbacks, guardLifecycle.fallbacks, "both code and policy changes must request full reviews")
	capture.result.Manifest = manifest
	services.CodeReviewLifecycle = nil
	changedAssessment := uuid.New()
	changedInput := manifestInput
	changedInput.Visual.Images = []codereviewsvc.ReviewVisualImage{{SourceID: "image-1", SourceURL: "https://example.invalid/image.png", ContentDigest: strings.Repeat("9", 64)}}
	changedManifest, err := codereviewsvc.BuildReviewInputManifest(changedInput)
	require.NoError(t, err, "build valid changed screenshot capture")
	changedManifestJSON, err := json.Marshal(changedManifest)
	require.NoError(t, err, "encode changed captured manifest")
	_, err = pool.Exec(ctx, assessmentSQL, changedAssessment, org, repo, repoName, pr, metadata, session, policy, 3, baseline, changedManifest.InputVersion, changedManifest.CodeDigest, changedManifest.ContractDigest, changedManifest.IntentDigest, changedManifest.VisualDigest, changedManifest.RequestDigest, changedManifest.GateDigest, changedManifest.InputDigest, changedManifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "changed-publication", "not_started", nil)
	require.NoError(t, err, "seed changed-input assessment")
	changedJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: changedAssessment})
	require.NoError(t, err, "encode changed-input assessment job")
	lifecycle := &fakeRecheckLifecycle{assessments: stores.CodeReviewAssessments, txStarter: pool}
	services.CodeReviewLifecycle = lifecycle
	err = handler(ctx, "run_code_review_recheck", changedJob)
	require.NoError(t, err, "changed evidence should retire the unsent assessment for a fresh evidence recheck")
	afterChange, err := stores.CodeReviewAssessments.GetByID(ctx, org, changedAssessment)
	require.NoError(t, err, "read changed-input assessment")
	require.Equal(t, models.CodeReviewAssessmentSuperseded, afterChange.Status, "changed evidence must retire the old unsent assessment")
	require.Contains(t, *afterChange.FailureDetail, "evidence_recheck:inputs changed", "changed evidence should retain the recheck route reason")
	require.Equal(t, []uuid.UUID{changedAssessment}, lifecycle.refreshes, "one fresh evidence assessment should be requested")
	err = handler(ctx, "run_code_review_recheck", changedJob)
	require.NoError(t, err, "superseded evidence refresh should replay after a worker interruption")
	require.Equal(t, []uuid.UUID{changedAssessment, changedAssessment}, lifecycle.refreshes, "terminal replay should resume the same deterministic refresh")
	require.Empty(t, lifecycle.fallbacks, "evidence-only change should not force a full panel")
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM jobs WHERE org_id=$1`, org).Scan(&totalJobs), "count jobs after changed input")
	require.Equal(t, 2, totalJobs, "changed input must not queue an unsafe continuation")
	gateAssessment := uuid.New()
	gateInput := manifestInput
	gateInput.Gates.ChecksDigest = strings.Repeat("5", 64)
	gateManifest, err := codereviewsvc.BuildReviewInputManifest(gateInput)
	require.NoError(t, err, "build admitted gate-only snapshot")
	gateManifestJSON, err := json.Marshal(gateManifest)
	require.NoError(t, err, "encode gate-only snapshot")
	_, err = pool.Exec(ctx, assessmentSQL, gateAssessment, org, repo, repoName, pr, metadata, session, policy, 8, baseline, gateManifest.InputVersion, gateManifest.CodeDigest, gateManifest.ContractDigest, gateManifest.IntentDigest, gateManifest.VisualDigest, gateManifest.RequestDigest, gateManifest.GateDigest, gateManifest.InputDigest, gateManifestJSON, "evidence_only", "gates_changed", false, "running", nil, nil, nil, nil, "gate-publication", "not_started", nil)
	require.NoError(t, err, "seed gate-only changed assessment")
	gateJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: gateAssessment})
	require.NoError(t, err, "encode gate-only assessment job")
	err = handler(ctx, "run_code_review_recheck", gateJob)
	require.NoError(t, err, "changed gate snapshot should retire the unsent assessment for fresh evaluation")
	gateOutcome, err := stores.CodeReviewAssessments.GetByID(ctx, org, gateAssessment)
	require.NoError(t, err, "read changed-gate assessment")
	require.Equal(t, models.CodeReviewAssessmentSuperseded, gateOutcome.Status, "changed gate must not reinterpret the admitted snapshot")
	require.Equal(t, []uuid.UUID{changedAssessment, changedAssessment, gateAssessment}, lifecycle.refreshes, "gate-only change should request a fresh evidence assessment")
	require.Empty(t, lifecycle.fallbacks, "gate-only change should not force full review")
	reviewerResultID, findingID := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO code_review_agent_results(id,org_id,session_id,agent_provider,role,status,assessment_id) VALUES($1,$2,$3,'codex','reviewer','completed',$4)`, reviewerResultID, org, session, baseline)
	require.NoError(t, err, "seed one usable original reviewer result")
	_, err = pool.Exec(ctx, `INSERT INTO code_review_findings(id,org_id,session_id,agent_result_id,assessment_id,dedupe_key,severity,confidence,summary,body) VALUES($1,$2,$3,$4,$5,'missing-test-proof','high','high','Test coverage unproven','No current test output was present')`, findingID, org, session, reviewerResultID, baseline)
	require.NoError(t, err, "seed original high-severity finding with durable assessment identity")
	_, err = pool.Exec(ctx, `UPDATE pull_requests SET head_sha='head',base_sha='base',merge_state='clean',has_conflicts=false,failing_test_count=0 WHERE org_id=$1 AND id=$2`, org, pr)
	require.NoError(t, err, "seed current clean PR health")
	capture.result.PullRequest, err = stores.PullRequests.GetByID(ctx, org, pr)
	require.NoError(t, err, "load exact current PR for fresh capture")
	happyAssessment := uuid.New()
	_, err = pool.Exec(ctx, assessmentSQL, happyAssessment, org, repo, repoName, pr, metadata, session, policy, 4, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "happy-publication", "not_started", nil)
	require.NoError(t, err, "seed exact-current-input assessment")
	happyJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: happyAssessment})
	require.NoError(t, err, "encode exact-current-input assessment")
	err = handler(ctx, "run_code_review_recheck", happyJob)
	require.Error(t, err, "supervisor should wait for exact second orchestrator turn")
	happyDispatch, err := stores.CodeReviewRechecks.Get(ctx, org, happyAssessment)
	require.NoError(t, err, "read second exact dispatch")
	happyLease := uuid.New()
	_, err = pool.Exec(ctx, `UPDATE jobs SET status='running',lock_token=$2 WHERE org_id=$1 AND id=$3`, org, happyLease, happyDispatch.JobID)
	require.NoError(t, err, "lease exact second continuation")
	owned, err = stores.CodeReviewRechecks.Claim(ctx, org, happyAssessment, happyDispatch.JobID, happyLease, session, thread, happyDispatch.ExpectedTurn, happyDispatch.MessageID)
	require.NoError(t, err, "claim exact second turn")
	require.True(t, owned, "second continuation owns current turn")
	noEscalation := false
	requirements := []models.CodeReviewRequirementReassessment{{Key: "screenshot", Status: models.CodeReviewRequirementSatisfied, EvidenceCitations: []models.CodeReviewEvidenceCitation{{EvidenceID: "image-1"}}, Reason: "The current screenshot shows the changed UI"}}
	findings := []models.CodeReviewFindingReassessment{{FindingID: findingID, Status: models.CodeReviewFindingResolved, Reason: "Current passing browser test addresses the original coverage concern", EvidenceCitations: []models.CodeReviewEvidenceCitation{
		{EvidenceID: "test-log", Quote: "The browser test passes with the changed UI."},
		{EvidenceID: "test-log", Quote: "browser test passes"},
	}}}
	response, err := json.Marshal(codeReviewRecheckResponse{BaselineAssessmentID: baseline, InputDigest: manifest.InputDigest, EscalateFullReview: &noEscalation, Requirements: &requirements, Findings: &findings})
	require.NoError(t, err, "encode exact evidence answer")
	baselineFindings, err := stores.CodeReviewAssessments.ListFindings(ctx, org, baseline)
	require.NoError(t, err, "read original finding rows by assessment")
	validated, err := validateCodeReviewRecheckResponse(codeReviewRecheckValidationInput{Raw: string(response), BaselineID: baseline, InputDigest: manifest.InputDigest, Requirements: []models.CodeReviewDescriptionRequirement{visualReq}, BaselineSynthesis: synthesis, BaselineFindings: baselineFindings, BaselineManifest: baselineManifest, CurrentManifest: manifest, VisualEvidence: visual})
	require.NoError(t, err, "exact response should pass strict validation")
	require.Empty(t, validated.EscalationReason, "current screenshot should not trigger full review")
	_, err = codeReviewDescriptionEvaluationFromSynthesis(capture.result.Policy.Config(), nil, validated.Synthesis, visual)
	require.NoError(t, err, "merged description evidence should remain valid")
	_, err = stores.CodeReviewRechecks.Complete(ctx, models.CodeReviewRecheckTurnCompletion{OrgID: org, AssessmentID: happyAssessment, SessionID: session, ThreadID: thread, JobID: happyDispatch.JobID, LockToken: happyLease, ExpectedTurn: happyDispatch.ExpectedTurn, SessionTurn: 2, Summary: string(response), Result: &models.SessionResult{}, ProviderSessionID: "test-provider", SnapshotKey: "test-snapshot-2"})
	require.NoError(t, err, "persist synthetic exact current assistant turn")
	publicationJobID, publicationLease := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO jobs(id,org_id,queue,job_type,payload,status,lock_token) VALUES($1,$2,'agent','run_code_review_recheck','{}','running',$3)`, publicationJobID, org, publicationLease)
	require.NoError(t, err, "lease separate publication supervisor job")
	publicationCtx := jobctx.WithJobID(jobctx.WithLockToken(ctx, publicationLease), publicationJobID)
	capture.captureErr = &ghservice.GitHubAPIError{StatusCode: 403, Body: []byte(`{"message":"API rate limit exceeded for installation ID 42"}`)}
	capture.failOnCall = capture.calls + 2
	err = handler(publicationCtx, "run_code_review_recheck", happyJob)
	var captureRetry *RetryableError
	require.ErrorAs(t, err, &captureRetry, "capture after the completed continuation must use GitHub recovery")
	require.False(t, captureRetry.ConsumeAttempt, "completed continuation work must survive rate limiting during its final capture")
	require.Equal(t, new(githubRateLimitMaxRetryDuration), captureRetry.MaxRetryDuration, "post-continuation capture must retain bounded automatic recovery")
	require.Empty(t, publisher.requests, "throttled final evidence capture must not publish")
	retainedTurn, err := stores.CodeReviewRechecks.Get(ctx, org, happyAssessment)
	require.NoError(t, err, "read the exact completed continuation receipt after throttling")
	require.Equal(t, models.CodeReviewRecheckDispatchCompleted, retainedTurn.Status, "retry must preserve the completed continuation receipt")
	capture.captureErr, capture.failOnCall = nil, 0
	err = handler(publicationCtx, "run_code_review_recheck", happyJob)
	require.NoError(t, err, "exact current response should finalize through staged publication")
	approved, err := stores.CodeReviewAssessments.GetByID(ctx, org, happyAssessment)
	require.NoError(t, err, "read published evidence assessment")
	require.Equal(t, models.CodeReviewAssessmentCompleted, approved.Status, "exact response should complete assessment")
	require.Equal(t, models.CodeReviewDecisionApproved, *approved.Decision, "only validated current evidence may approve")
	require.Equal(t, 1, len(publisher.requests), "one formal publication should occur")
	priorApproved, err := stores.CodeReviews.HasApprovedByPullRequest(ctx, org, pr)
	require.NoError(t, err, "read current PR approval projection")
	require.True(t, priorApproved, "evidence-only approval must stop later automatic review spending")
	retainedAssessment := uuid.New()
	_, err = pool.Exec(ctx, assessmentSQL, retainedAssessment, org, repo, repoName, pr, metadata, session, policy, 10, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "retained-publication", "not_started", nil)
	require.NoError(t, err, "seed a separate assessment retaining the original high finding")
	retainedJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: retainedAssessment})
	require.NoError(t, err, "encode retained-finding assessment")
	err = handler(ctx, "run_code_review_recheck", retainedJob)
	require.Error(t, err, "retained-finding assessment should await one exact continuation")
	retainedDispatch, err := stores.CodeReviewRechecks.Get(ctx, org, retainedAssessment)
	require.NoError(t, err, "read retained-finding dispatch")
	retainedLease := uuid.New()
	_, err = pool.Exec(ctx, `UPDATE jobs SET status='running',lock_token=$2 WHERE org_id=$1 AND id=$3`, org, retainedLease, retainedDispatch.JobID)
	require.NoError(t, err, "lease retained-finding continuation")
	owned, err = stores.CodeReviewRechecks.Claim(ctx, org, retainedAssessment, retainedDispatch.JobID, retainedLease, session, thread, retainedDispatch.ExpectedTurn, retainedDispatch.MessageID)
	require.NoError(t, err, "claim retained-finding turn")
	require.True(t, owned, "retained-finding turn should have one lease owner")
	retainedFindings := []models.CodeReviewFindingReassessment{{FindingID: findingID, Status: models.CodeReviewFindingRetained, Reason: "The original high finding still needs review"}}
	retainedResponse, err := json.Marshal(codeReviewRecheckResponse{BaselineAssessmentID: baseline, InputDigest: manifest.InputDigest, EscalateFullReview: &noEscalation, Requirements: &requirements, Findings: &retainedFindings})
	require.NoError(t, err, "encode explicit retained blocker")
	_, err = stores.CodeReviewRechecks.Complete(ctx, models.CodeReviewRecheckTurnCompletion{OrgID: org, AssessmentID: retainedAssessment, SessionID: session, ThreadID: thread, JobID: retainedDispatch.JobID, LockToken: retainedLease, ExpectedTurn: retainedDispatch.ExpectedTurn, SessionTurn: 3, Summary: string(retainedResponse), Result: &models.SessionResult{}, ProviderSessionID: "test-provider", SnapshotKey: "test-snapshot-3"})
	require.NoError(t, err, "persist exact retained-finding assistant turn")
	retainedPublicationJobID, retainedPublicationLease := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO jobs(id,org_id,queue,job_type,payload,status,lock_token) VALUES($1,$2,'agent','run_code_review_recheck','{}','running',$3)`, retainedPublicationJobID, org, retainedPublicationLease)
	require.NoError(t, err, "lease retained-finding publication")
	err = handler(jobctx.WithJobID(jobctx.WithLockToken(ctx, retainedPublicationLease), retainedPublicationJobID), "run_code_review_recheck", retainedJob)
	require.NoError(t, err, "retained blocker should complete with a human-review decision")
	retainedOutcome, err := stores.CodeReviewAssessments.GetByID(ctx, org, retainedAssessment)
	require.NoError(t, err, "read retained blocker outcome")
	require.Equal(t, models.CodeReviewDecisionNeedsHumanReview, *retainedOutcome.Decision, "original high finding must remain a blocker when retained")
	staleAssessment := uuid.New()
	_, err = pool.Exec(ctx, assessmentSQL, staleAssessment, org, repo, repoName, pr, metadata, session, policy, 5, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "stale-publication", "not_started", nil)
	require.NoError(t, err, "seed evidence assessment whose inputs change at publication")
	staleJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: staleAssessment})
	require.NoError(t, err, "encode publication-race assessment")
	err = handler(ctx, "run_code_review_recheck", staleJob)
	require.Error(t, err, "third orchestrator turn should be durably dispatched")
	staleDispatch, err := stores.CodeReviewRechecks.Get(ctx, org, staleAssessment)
	require.NoError(t, err, "read publication-race dispatch")
	staleLease := uuid.New()
	_, err = pool.Exec(ctx, `UPDATE jobs SET status='running',lock_token=$2 WHERE org_id=$1 AND id=$3`, org, staleLease, staleDispatch.JobID)
	require.NoError(t, err, "lease publication-race continuation")
	owned, err = stores.CodeReviewRechecks.Claim(ctx, org, staleAssessment, staleDispatch.JobID, staleLease, session, thread, staleDispatch.ExpectedTurn, staleDispatch.MessageID)
	require.NoError(t, err, "claim publication-race turn")
	require.True(t, owned, "publication-race continuation should own exact turn")
	_, err = stores.CodeReviewRechecks.Complete(ctx, models.CodeReviewRecheckTurnCompletion{OrgID: org, AssessmentID: staleAssessment, SessionID: session, ThreadID: thread, JobID: staleDispatch.JobID, LockToken: staleLease, ExpectedTurn: staleDispatch.ExpectedTurn, SessionTurn: 3, Summary: string(response), Result: &models.SessionResult{}, ProviderSessionID: "test-provider", SnapshotKey: "test-snapshot-3"})
	require.NoError(t, err, "persist exact turn before publication-only input change")
	stalePublicationJobID, stalePublicationLease := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO jobs(id,org_id,queue,job_type,payload,status,lock_token) VALUES($1,$2,'agent','run_code_review_recheck','{}','running',$3)`, stalePublicationJobID, org, stalePublicationLease)
	require.NoError(t, err, "lease publication-race supervisor")
	services.CodeReviewLifecycle = lifecycle
	capture.changedManifest = &changedManifest
	capture.flipOnCall = capture.calls + 3 // first two captures build the result; third occurs under the publication lock.
	err = handler(jobctx.WithJobID(jobctx.WithLockToken(ctx, stalePublicationLease), stalePublicationJobID), "run_code_review_recheck", staleJob)
	require.NoError(t, err, "changed input at the locked publication boundary should refresh evidence")
	staleOutcome, err := stores.CodeReviewAssessments.GetByID(ctx, org, staleAssessment)
	require.NoError(t, err, "read settled publication-race assessment")
	require.Equal(t, models.CodeReviewAssessmentSuperseded, staleOutcome.Status, "unsent staged approval must be superseded when input changes under publication lock")
	require.Equal(t, []uuid.UUID{changedAssessment, changedAssessment, gateAssessment, staleAssessment}, lifecycle.refreshes, "each changed unsent assessment should request a fresh evidence assessment")
	require.Empty(t, lifecycle.fallbacks, "visual evidence drift should not request a full panel")
	require.Equal(t, 2, len(publisher.requests), "changed input must not send another formal review")
	capture.changedManifest = nil
	services.CodeReviewLifecycle = nil
	incompatibleAssessment := uuid.New()
	_, err = pool.Exec(ctx, assessmentSQL, incompatibleAssessment, org, repo, repoName, pr, metadata, session, policy, 6, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "incompatible-publication", "not_started", nil)
	require.NoError(t, err, "seed recheck with source inputs that cannot establish reuse")
	incompatibleJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: incompatibleAssessment})
	require.NoError(t, err, "encode incompatible assessment job")
	capture.captureErr = codereviewsvc.ErrAssessmentReuseUnavailable
	services.CodeReviewLifecycle = lifecycle
	err = handler(ctx, "run_code_review_recheck", incompatibleJob)
	require.NoError(t, err, "unavailable evidence should settle without a full review")
	incompatibleOutcome, err := stores.CodeReviewAssessments.GetByID(ctx, org, incompatibleAssessment)
	require.NoError(t, err, "read incompatible recheck assessment")
	require.Equal(t, models.CodeReviewAssessmentFailed, incompatibleOutcome.Status, "reuse incompatibility must fail the bounded recheck")
	require.Equal(t, "assessment inputs cannot establish reusable coverage", *incompatibleOutcome.FailureDetail, "fallback reason should survive retries")
	require.Empty(t, lifecycle.fallbacks, "unavailable evidence must not rerun unchanged code")
	capture.captureErr = nil
	services.CodeReviewLifecycle = nil
	escalatedAssessment := uuid.New()
	_, err = pool.Exec(ctx, assessmentSQL, escalatedAssessment, org, repo, repoName, pr, metadata, session, policy, 7, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "escalated-publication", "not_started", nil)
	require.NoError(t, err, "seed evidence assessment with a new model concern")
	escalatedJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: escalatedAssessment})
	require.NoError(t, err, "encode escalated assessment job")
	err = handler(ctx, "run_code_review_recheck", escalatedJob)
	require.Error(t, err, "new concern assessment should await exact orchestrator turn")
	escalatedDispatch, err := stores.CodeReviewRechecks.Get(ctx, org, escalatedAssessment)
	require.NoError(t, err, "read escalated assessment dispatch")
	escalatedLease := uuid.New()
	_, err = pool.Exec(ctx, `UPDATE jobs SET status='running',lock_token=$2 WHERE org_id=$1 AND id=$3`, org, escalatedLease, escalatedDispatch.JobID)
	require.NoError(t, err, "lease escalation continuation")
	owned, err = stores.CodeReviewRechecks.Claim(ctx, org, escalatedAssessment, escalatedDispatch.JobID, escalatedLease, session, thread, escalatedDispatch.ExpectedTurn, escalatedDispatch.MessageID)
	require.NoError(t, err, "claim exact escalation turn")
	require.True(t, owned, "escalation continuation should own exact turn")
	escalationConcern := "Screenshot reveals a broken save action"
	yesEscalate := true
	escalatedResponse, err := json.Marshal(codeReviewRecheckResponse{BaselineAssessmentID: baseline, InputDigest: manifest.InputDigest, EscalateFullReview: &yesEscalate, EscalationReason: escalationConcern})
	require.NoError(t, err, "encode bounded escalation with concrete concern")
	_, err = stores.CodeReviewRechecks.Complete(ctx, models.CodeReviewRecheckTurnCompletion{OrgID: org, AssessmentID: escalatedAssessment, SessionID: session, ThreadID: thread, JobID: escalatedDispatch.JobID, LockToken: escalatedLease, ExpectedTurn: escalatedDispatch.ExpectedTurn, SessionTurn: 4, Summary: string(escalatedResponse), Result: &models.SessionResult{}, ProviderSessionID: "test-provider", SnapshotKey: "test-snapshot-4"})
	require.NoError(t, err, "persist exact escalation turn")
	services.CodeReviewLifecycle = lifecycle
	err = handler(ctx, "run_code_review_recheck", escalatedJob)
	require.NoError(t, err, "concrete new concern should stop for human review")
	escalatedOutcome, err := stores.CodeReviewAssessments.GetByID(ctx, org, escalatedAssessment)
	require.NoError(t, err, "read durable escalation reason")
	require.Equal(t, "evidence recheck needs human review: "+escalationConcern, *escalatedOutcome.FailureDetail, "assessment must retain the model concern for human review")
	require.Empty(t, lifecycle.fallbacks, "model uncertainty must not automatically rerun unchanged code")
	services.CodeReviewLifecycle = nil
	replacementSession, replacementMetadata, replacementAssessment := uuid.New(), uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO sessions(id,org_id,origin,status) VALUES($1,$2,'code_review','idle')`, replacementSession, org)
	require.NoError(t, err, "seed separate force-fresh review conversation")
	_, err = pool.Exec(ctx, `INSERT INTO code_review_session_metadata(id,org_id,session_id,repository_id,pull_request_id,policy_id,base_sha,head_sha,trigger_source,status,review_output_key) VALUES($1,$2,$3,$4,$5,$6,'base','head','slash_command','completed','replacement-output')`, replacementMetadata, org, replacementSession, repo, pr, policy)
	require.NoError(t, err, "seed completed replacement metadata")
	_, err = pool.Exec(ctx, assessmentSQL, replacementAssessment, org, repo, repoName, pr, replacementMetadata, replacementSession, policy, 22, nil, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "full", "force_fresh", true, "completed", "executed", "approved", true, json.RawMessage(`{}`), "replacement-publication", "not_required", time.Now().UTC())
	require.NoError(t, err, "seed newer completed full assessment")
	retireTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin old conversation retirement")
	defer func() { _ = retireTx.Rollback(ctx) }()
	released, err := stores.CodeReviewRechecks.RetireOwnerForCompletedReplacement(ctx, retireTx, org, session, pr, replacementAssessment)
	require.NoError(t, err, "retire drained old review conversation")
	require.True(t, released, "new completed full assessment should release drained old owner")
	require.NoError(t, retireTx.Commit(ctx), "commit old conversation retirement")
	completedDispatch, err := stores.CodeReviewRechecks.Get(ctx, org, happyAssessment)
	require.NoError(t, err, "completed receipt should remain readable after retirement")
	require.Equal(t, models.CodeReviewRecheckDispatchCompleted, completedDispatch.Status, "retirement should preserve completed dispatch receipt")
	var retiredOwner *uuid.UUID
	err = pool.QueryRow(ctx, `SELECT code_review_owner_pr_id FROM sessions WHERE org_id=$1 AND id=$2`, org, session).Scan(&retiredOwner)
	require.NoError(t, err, "read retired session owner")
	require.Nil(t, retiredOwner, "completed replacement should release the drained old session")

	for i, tt := range []struct {
		name             string
		priorUncertainty bool
	}{
		{name: "first evidence publication rejection"},
		{name: "rejection following an uncertain evidence send", priorUncertainty: true},
	} {
		// This scenario shares the supervisor fixture and runs serially because
		// only one active assessment per PR is allowed.
		t.Run(tt.name, func(t *testing.T) {
			rejectedID, rejectedJobID, rejectedLease := uuid.New(), uuid.New(), uuid.New()
			generation := int64(30 + i)
			_, err := pool.Exec(ctx, assessmentSQL, rejectedID, org, repo, repoName, pr, metadata, session, policy, generation, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, rejectedID.String(), "not_started", nil)
			require.NoError(t, err, "seed evidence publication rejection")
			completion := models.CodeReviewAssessmentCompletion{ResultOrigin: models.CodeReviewResultEvidenceOnly, Decision: models.CodeReviewDecisionNeedsHumanReview, StructuredOutcome: json.RawMessage(`{}`), RenderedBody: "saved evidence review"}
			require.NoError(t, stores.CodeReviewAssessments.StageOutcome(ctx, org, rejectedID, generation, manifest.InputDigest, completion), "stage rejected evidence outcome")
			require.NoError(t, stores.CodeReviewAssessments.ReservePublication(ctx, org, rejectedID, generation, manifest.InputDigest, "head"), "reserve evidence publication")
			if tt.priorUncertainty {
				require.NoError(t, stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(ctx, org, rejectedID, generation, manifest.InputDigest), "retain earlier send uncertainty")
			}
			_, err = pool.Exec(ctx, `UPDATE code_review_pr_state SET active_assessment_id=$3,active_session_id=$4 WHERE org_id=$1 AND pull_request_id=$2`, org, pr, rejectedID, session)
			require.NoError(t, err, "point scheduler at the evidence review")
			_, err = pool.Exec(ctx, `INSERT INTO jobs(id,org_id,queue,job_type,payload,status,lock_token) VALUES($1,$2,'agent','run_code_review_recheck','{}','running',$3)`, rejectedJobID, org, rejectedLease)
			require.NoError(t, err, "lease rejected evidence supervisor")
			payload, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: rejectedID})
			require.NoError(t, err, "encode evidence supervisor payload")
			capture.changedManifest = nil
			publisher.submitErr = fmt.Errorf("%w: %w", codereviewsvc.ErrReviewPublicationRejected, &ghservice.GitHubAPIError{StatusCode: 422})
			hookCtx := jobctx.WithDeadLetterHooks(jobctx.WithJobID(jobctx.WithLockToken(ctx, rejectedLease), rejectedJobID))
			err = handler(hookCtx, "run_code_review_recheck", payload)
			require.ErrorIs(t, err, codereviewsvc.ErrReviewPublicationRejected, "rejection should reach the supervisor")
			var fatal *FatalError
			require.ErrorAs(t, err, &fatal, "definitive rejection must dead-letter on the first attempt instead of retrying eight times")
			jobctx.RunDeadLetterHooks(hookCtx, err)
			got, err := stores.CodeReviewAssessments.GetByID(ctx, org, rejectedID)
			require.NoError(t, err, "read evidence assessment after terminal hooks")
			wantStatus, wantPublication := models.CodeReviewAssessmentFailed, models.CodeReviewPublicationReserved
			if tt.priorUncertainty {
				wantStatus, wantPublication = models.CodeReviewAssessmentPublishing, models.CodeReviewPublicationUncertain
			}
			require.Equal(t, wantStatus, got.Status, "only definite first rejection should retire evidence assessment")
			require.Equal(t, wantPublication, got.PublicationState, "prior uncertain publication must remain fenced")
			require.Equal(t, completion.RenderedBody, *got.RenderedBody, "terminal hooks must retain saved evidence")
			state, err := db.NewCodeReviewScheduleStore(pool).Get(ctx, org, pr)
			require.NoError(t, err, "read scheduler after evidence rejection")
			if tt.priorUncertainty {
				require.Equal(t, &rejectedID, state.ActiveAssessmentID, "uncertain assessment must retain its scheduler reservation")
			} else {
				require.Nil(t, state.ActiveAssessmentID, "terminal evidence rejection must release the active assessment pointer")
			}

			if tt.priorUncertainty {
				// Test-fixture cleanup only: release this PR for the subsequent scenario.
				_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET status='failed',completed_at=now() WHERE org_id=$1 AND id=$2`, org, rejectedID)
				require.NoError(t, err, "release isolated fixture reservation")
			}
		})
	}
	publisher.submitErr = nil
	disabledAssessment := uuid.New()
	_, err = pool.Exec(ctx, assessmentSQL, disabledAssessment, org, repo, repoName, pr, metadata, session, policy, 11, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "disabled-publication", "not_started", nil)
	require.NoError(t, err, "seed the admitted recheck before policy disablement")
	_, err = pool.Exec(ctx, `UPDATE code_review_pr_state SET generation=11, active_assessment_id=$3, active_session_id=$4 WHERE org_id=$1 AND pull_request_id=$2`, org, pr, disabledAssessment, session)
	require.NoError(t, err, "bind the disabled recheck to the scheduler slot")
	disabledJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: disabledAssessment})
	require.NoError(t, err, "encode the disabled recheck supervisor")
	capture.captureErr = fmt.Errorf("capture recheck inputs: %w", codereviewsvc.ErrReviewIneligible)
	sendsBeforeDisable := len(publisher.requests)
	require.NoError(t, handler(ctx, "run_code_review_recheck", disabledJob), "an ineligible repository should settle without retrying")
	disabledOutcome, err := stores.CodeReviewAssessments.GetByID(ctx, org, disabledAssessment)
	require.NoError(t, err, "read the settled disabled recheck")
	require.Equal(t, models.CodeReviewAssessmentSuperseded, disabledOutcome.Status, "ineligible unsent work should be superseded")
	require.Equal(t, models.CodeReviewPublicationNotStarted, disabledOutcome.PublicationState, "no external send should start")
	require.Equal(t, sendsBeforeDisable, len(publisher.requests), "disabling the repository prevents a new GitHub send")
	var activeAssessment *uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT active_assessment_id FROM code_review_pr_state WHERE org_id=$1 AND pull_request_id=$2`, org, pr).Scan(&activeAssessment), "read the settled scheduler slot")
	require.Nil(t, activeAssessment, "settlement should release the disabled assessment's slot")
	require.NoError(t, handler(ctx, "run_code_review_recheck", disabledJob), "a superseded assessment should settle idempotently after retry")
	capture.captureErr = nil
	uncertainAssessment := uuid.New()
	_, err = pool.Exec(ctx, assessmentSQL, uncertainAssessment, org, repo, repoName, pr, metadata, session, policy, 9, baseline, manifest.InputVersion, manifest.CodeDigest, manifest.ContractDigest, manifest.IntentDigest, manifest.VisualDigest, manifest.RequestDigest, manifest.GateDigest, manifest.InputDigest, manifestJSON, "evidence_only", "visual_changed", false, "running", nil, nil, nil, nil, "uncertain-publication", "not_started", nil)
	require.NoError(t, err, "seed assessment with a prior unresolved external send")
	uncertainCompletion := models.CodeReviewAssessmentCompletion{ResultOrigin: models.CodeReviewResultEvidenceOnly, CoverageComplete: true, Decision: models.CodeReviewDecisionNeedsHumanReview, Acceptable: false, StructuredOutcome: json.RawMessage(`{"synthesis":{}}`), RenderedBody: "staged review body"}
	require.NoError(t, stores.CodeReviewAssessments.StageOutcome(ctx, org, uncertainAssessment, 9, manifest.InputDigest, uncertainCompletion), "stage immutable uncertain publication")
	require.NoError(t, stores.CodeReviewAssessments.ReservePublication(ctx, org, uncertainAssessment, 9, manifest.InputDigest, "head"), "reserve uncertain publication")
	require.NoError(t, stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(ctx, org, uncertainAssessment, 9, manifest.InputDigest), "record durable send intent")
	uncertainJobID, uncertainLease := uuid.New(), uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO jobs(id,org_id,queue,job_type,payload,status,lock_token) VALUES($1,$2,'agent','run_code_review_recheck','{}','running',$3)`, uncertainJobID, org, uncertainLease)
	require.NoError(t, err, "lease uncertain publication reconciliation")
	uncertainJob, err := json.Marshal(codeReviewRecheckJob{OrgID: org, AssessmentID: uncertainAssessment})
	require.NoError(t, err, "encode uncertain assessment job")
	capture.changedManifest = &changedManifest
	capture.flipOnCall = capture.calls + 1
	err = handler(jobctx.WithJobID(jobctx.WithLockToken(ctx, uncertainLease), uncertainJobID), "run_code_review_recheck", uncertainJob)
	require.Error(t, err, "unresolved uncertain publication should request another reconciliation")
	var publicationWait *RetryableError
	require.ErrorAs(t, err, &publicationWait, "missing publication marker should defer reconciliation")
	require.False(t, publicationWait.ResetRetryWindow, "publication lookup is not agent progress and must preserve the dependency deadline")
	uncertainOutcome, err := stores.CodeReviewAssessments.GetByID(ctx, org, uncertainAssessment)
	require.NoError(t, err, "read uncertain assessment after changed input")
	require.Equal(t, models.CodeReviewAssessmentPublishing, uncertainOutcome.Status, "uncertain external send cannot be declared unsent")
	require.Equal(t, models.CodeReviewPublicationUncertain, uncertainOutcome.PublicationState, "uncertain receipt must remain unresolved")
	require.Equal(t, "review marker not found after input change; pending reconciliation", *uncertainOutcome.FailureDetail, "persist actionable no-marker detail for operators")
	require.Equal(t, 1, len(publisher.reconciliations), "changed input should only read the GitHub review marker")
	require.Equal(t, 4, len(publisher.requests), "changed input must not retry an uncertain write")
	_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET created_at=now()-interval '3 hours' WHERE org_id=$1 AND id=$2`, org, uncertainAssessment)
	require.NoError(t, err, "age unresolved send past bounded reconciliation window")
	otherOrgPaused, err := stores.CodeReviewAssessments.PauseExpiredPublication(ctx, uuid.New(), uncertainAssessment, 9, manifest.InputDigest)
	require.NoError(t, err, "foreign tenant pause lookup should be harmless")
	require.False(t, otherOrgPaused, "foreign tenant cannot pause another assessment's publication")
	capturesBeforePause, reconciliationsBeforePause, sendsBeforePause := capture.calls, len(publisher.reconciliations), len(publisher.requests)
	err = handler(jobctx.WithJobID(jobctx.WithLockToken(ctx, uncertainLease), uncertainJobID), "run_code_review_recheck", uncertainJob)
	require.NoError(t, err, "expired uncertain send should pause for operator reconciliation")
	pausedOutcome, err := stores.CodeReviewAssessments.GetByID(ctx, org, uncertainAssessment)
	require.NoError(t, err, "load paused uncertain assessment")
	require.Equal(t, models.CodeReviewAssessmentPublishing, pausedOutcome.Status, "pause must retain immutable staged publication")
	require.Equal(t, models.CodeReviewPublicationUncertain, pausedOutcome.PublicationState, "pause must retain unresolved send identity")
	require.Contains(t, *pausedOutcome.FailureDetail, "operator_reconciliation_required:", "pause must expose actionable operator detail")
	require.Equal(t, capturesBeforePause, capture.calls, "pause must avoid additional provider capture")
	require.Equal(t, reconciliationsBeforePause, len(publisher.reconciliations), "pause must avoid another marker reconciliation")
	require.Equal(t, sendsBeforePause, len(publisher.requests), "pause must avoid an additional external send")

}
