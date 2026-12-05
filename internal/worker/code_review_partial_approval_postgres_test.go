package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type partialAssessmentApprovalPublisher struct {
	inlineRecoveryPublisher
	repairs      []codereviewsvc.SubmitReviewRequest
	repairResult codereviewsvc.SubmitReviewResult
	repairFound  bool
	repairErr    error
}

func (p *partialAssessmentApprovalPublisher) ReconcileAssessmentPublication(ctx context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	_, _, err := p.inlineRecoveryPublisher.ReconcileAssessmentPublication(ctx, request)
	return codereviewsvc.SubmitReviewResult{ID: request.ExistingReviewID}, false, err
}

func (p *partialAssessmentApprovalPublisher) RepairIncompleteApprovalPublication(_ context.Context, request codereviewsvc.SubmitReviewRequest, beforeWrite func() error) (codereviewsvc.SubmitReviewResult, bool, error) {
	p.repairs = append(p.repairs, request)
	if p.repairErr == nil && !p.repairFound && p.repairResult.SummaryRestored && beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return codereviewsvc.SubmitReviewResult{}, false, err
		}
	}
	return p.repairResult, p.repairFound, p.repairErr
}

func TestPreviousAssessmentPublicationBodyPostgres(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
	f, baseline := seedDeadLetterRecheck(t, pool)
	const reviewID = int64(91)
	_, err := pool.Exec(ctx, `UPDATE code_review_revision_assessments SET publication_state='confirmed',submitted_commit_sha=head_sha,github_review_id=$3,publication_receipt='{}' WHERE org_id=$1 AND pull_request_id=$2`, baseline.OrgID, baseline.PullRequestID, reviewID)
	require.NoError(t, err, "bind both earlier assessments to the rolling GitHub review")
	_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET status='completed',completed_at=now(),previous_published_assessment_id=$3 WHERE org_id=$1 AND id=$2`, baseline.OrgID, f.assessment, baseline.ID)
	require.NoError(t, err, "complete the second assessment over the first published review")
	const fullVisibleBody = "Original review as published with review history."
	_, err = f.stores.CodeReviews.RecordGitHubReview(ctx, baseline.OrgID, baseline.SessionID, reviewID, "https://example.test/review", fullVisibleBody)
	require.NoError(t, err, "save the visible full review body alongside the exact receipt")
	second, err := f.stores.CodeReviewAssessments.GetByID(ctx, baseline.OrgID, f.assessment)
	require.NoError(t, err, "read the completed evidence-only review")
	req := codereviewsvc.SubmitReviewRequest{ExistingReviewID: reviewID, PreviousOutputKey: baseline.PublicationKey}
	body, err := previousAssessmentPublicationBody(ctx, f.stores, second, req)
	require.NoError(t, err, "recover the previous full publication")
	require.Equal(t, fullVisibleBody, body, "prefer the body associated with the full review receipt and output key")

	third := models.CodeReviewAssessment{OrgID: baseline.OrgID, PreviousPublishedAssessmentID: &second.ID}
	req.PreviousOutputKey = second.PublicationKey
	body, err = previousAssessmentPublicationBody(ctx, f.stores, third, req)
	require.NoError(t, err, "rebuild the second review for the third assessment's rollback")
	expected := codereviewsvc.SubmitReviewRequest{ExistingReviewID: reviewID, Body: *second.RenderedBody, PreviousBody: *baseline.RenderedBody,
		PreviousDecision: codereviewsvc.SubmitReviewDecisionNeedsHumanReview, PreviousDecidedAt: *baseline.CompletedAt}
	require.Equal(t, expected.VisibleBody(), body, "an evidence-only receipt must retain its first decision in history and the second assessment's text")
}

func TestFullAssessmentRepairsProvenIncompleteApprovalPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		proof      bool
		disable    bool
		confirmed  bool
		racedPrior bool
		aged       bool
		liveChecks string
	}{
		{name: "comment-only policy restores and replaces proven partial approval", proof: true},
		{name: "disabled policy restores and retires proven partial approval", proof: true, disable: true},
		{name: "confirmed formal receipt wins over repair", proof: true, confirmed: true},
		{name: "ambiguous first approval remains read-only"},
		{name: "pre-POST failure cannot erase previously ambiguous approval", proof: true, racedPrior: true},
		{name: "aged known partial retains one guarded repair despite expiry", proof: true, aged: true},
		{name: "aged same-policy approval with a failing required check repairs", proof: true, aged: true, liveChecks: "failed"},
		{name: "aged same-policy approval with passing checks remains read-only", proof: true, aged: true, liveChecks: "passed"},
		{name: "aged same-policy approval with unavailable checks remains read-only", proof: true, aged: true, liveChecks: "unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			previousID := uuid.New()
			_, err := pool.Exec(ctx, `UPDATE code_review_revision_assessments SET generation=2, result_origin='executed', decision='approved',
				acceptable=true, risk_reason_details='[]', structured_outcome='{}', rendered_body='Unconfirmed approval'
				WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
			require.NoError(t, err, "stage the original immutable approved outcome")
			_, err = pool.Exec(ctx, `INSERT INTO code_review_revision_assessments
				(id,org_id,repository_id,repository_full_name,pull_request_id,metadata_id,session_id,policy_id,generation,
				 base_sha,base_ref,head_sha,input_version,code_digest,contract_digest,intent_digest,visual_digest,request_digest,gate_digest,
				 input_digest,input_manifest,review_scope,route_reason,status,result_origin,decision,acceptable,risk_reason_details,
				 structured_outcome,rendered_body,publication_key,publication_state,submitted_commit_sha,publication_receipt,
				 github_review_id,github_review_url,completed_at)
				SELECT $3,org_id,repository_id,repository_full_name,pull_request_id,metadata_id,session_id,policy_id,1,
				 base_sha,base_ref,head_sha,input_version,code_digest,contract_digest,intent_digest,visual_digest,request_digest,gate_digest,
				 input_digest,input_manifest,review_scope,route_reason,'completed','executed','needs_human_review',false,'[]',
				 '{}','Original rolling body','previous-publication-key','confirmed',head_sha,'{}',91,'https://example.invalid/review/91',now()
				FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment, previousID)
			require.NoError(t, err, "seed a previously confirmed rolling summary")
			_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET previous_published_assessment_id=$3 WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment, previousID)
			require.NoError(t, err, "link the rolling summary to the current staged assessment")
			_, err = pool.Exec(ctx, `UPDATE code_review_pr_state SET active_assessment_id=$3 WHERE org_id=$1 AND pull_request_id=$2`, f.job.OrgID, f.job.PullRequestID, f.assessment)
			require.NoError(t, err, "put the staged attempt in the active scheduling slot")
			require.NoError(t, f.stores.CodeReviewAssessments.ReservePublication(ctx, f.job.OrgID, f.assessment, 2, f.manifest.InputDigest, f.job.HeadSHA), "reserve the staged approval before attempting it")
			reserved, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, err, "read reserved assessment generation and input")
			publisher := &partialAssessmentApprovalPublisher{repairFound: tt.confirmed, repairResult: codereviewsvc.SubmitReviewResult{SummaryRestored: !tt.confirmed}}
			if tt.confirmed {
				publisher.repairResult = codereviewsvc.SubmitReviewResult{ID: 91, URL: "https://example.invalid/review/91", FormalApprovalID: new(int64(92)), FormalApprovalURL: new("https://example.invalid/review/92")}
			}
			publisher.submitErr = errors.New("formal approval response lost")
			if tt.proof {
				publisher.submitErr = codereviewsvc.ErrReviewFormalApprovalNotAttempted
			}
			lifecycle := &fakeRecheckLifecycle{}
			capture := &fixedRecheckCapture{}
			services := &Services{CodeReviews: publisher, CodeReviewInputCapture: capture, CodeReviewLifecycle: lifecycle}
			require.NoError(t, f.stores.CodeReviews.RunWithGitHubPublicationLock(ctx, f.job.OrgID, f.job.PullRequestID, func(lockCtx context.Context, tx db.DBTX) error {
				if err := db.NewCodeReviewStore(tx).LockAssessmentPublicationJob(lockCtx, f.job.OrgID, f.jobID, f.token); err != nil {
					return err
				}
				if err := f.stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(lockCtx, f.job.OrgID, f.assessment, 2, f.manifest.InputDigest); err != nil {
					return err
				}
				if tt.racedPrior {
					var err error
					reserved, err = f.stores.CodeReviewAssessments.GetByID(lockCtx, f.job.OrgID, f.assessment)
					if err != nil {
						return err
					}
				}
				request := codereviewsvc.SubmitReviewRequest{ExistingReviewID: 91, Decision: codereviewsvc.SubmitReviewDecisionApproved}
				_, err := submitAssessmentPublication(lockCtx, f.stores, services, reserved, request, !tt.racedPrior)
				require.ErrorIs(t, err, publisher.submitErr, "retain original provider errors")
				return nil
			}), "simulate the preceding send while the worker owns publication")
			before, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, err, "reload durable send evidence")
			canRepair := tt.proof && !tt.racedPrior
			require.Equal(t, canRepair, hasAssessmentFormalApprovalNotAttempted(before), "only prior clean publication authority can establish no approval POST")
			if tt.aged {
				_, err := pool.Exec(ctx, `UPDATE code_review_revision_assessments SET created_at=now()-interval '3 hours' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
				require.NoError(t, err, "age the staged attempt past automatic reconciliation")
				_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
				require.NoError(t, err, "give final reconciliation a live controller lease")
				before, err = f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
				require.NoError(t, err, "read the aged proof")
				paused, err := pauseExpiredCodeReviewPublication(ctx, f.stores, before)
				require.NoError(t, err, "open bounded repair preflight")
				require.False(t, paused, "affirmative proof must get one last repair instead of being erased")
				before, err = f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
				require.NoError(t, err, "load the pending repair preflight")
				require.True(t, hasAssessmentFormalApprovalNotAttempted(before), "preflight preserves no-approval-send proof")
				require.True(t, isFinalApprovalRepair(before), "aged proof must not authorize new approval sends")
			}
			if tt.liveChecks == "" {
				config := models.DefaultCodeReviewPolicyConfig()
				config.Enabled = !tt.disable
				current, err := f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, config, nil)
				require.NoError(t, err, "commit the approval restriction while the first attempt is between retries")
				capture.result = codereviewsvc.AssessmentInputCaptureResult{Manifest: f.manifest, Policy: current}
				if tt.disable {
					capture.captureErr = codereviewsvc.ErrAssessmentPolicyDisabled
				}
			} else {
				f.job.FromFork = false
				capture.result = seedFinalFullApprovalChecks(t, pool, f, tt.liveChecks)
				if tt.liveChecks == "passed" {
					require.NoError(t, verifyFullAssessmentApproval(ctx, f.stores.CodeReviews, f.stores, services, f.job, capture.result),
						"prove no unrelated gate makes the passing-check approval ineligible")
				}
			}
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load the original review controller")
			if tt.aged && tt.liveChecks == "" {
				invoke := func() error {
					_, _, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, f.job, metadata, &before,
						models.CodeReviewDecisionApproved, "Unconfirmed approval", []codereviewsvc.PullRequestFile{}, nil)
					return err
				}
				requireApprovalRepairSurvivesPublicationLockTimeout(t, pool, before, invoke)
				require.Empty(t, publisher.repairs, "a PR lock failure cannot begin GitHub verification or repair")
				_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()-interval '1 second' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
				require.NoError(t, err, "expire the controller lease before its next wake")
				require.Error(t, invoke(), "an expired job cannot claim the final repair")
				require.Empty(t, publisher.reconciliations, "an expired job cannot start the final receipt lookup")
				afterLease, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
				require.NoError(t, err, "reload the still-available repair")
				require.Equal(t, before.FailureDetail, afterLease.FailureDetail, "expired lease must preserve the original pending deadline")
				_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
				require.NoError(t, err, "let a live controller finish the final repair")
				publisher.repairErr = errors.New("GitHub rolling summary read unavailable")
				require.ErrorIs(t, invoke(), publisher.repairErr, "preserve the read failure after initial verification")
				afterRead, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
				require.NoError(t, err, "read final repair progress after GitHub read failure")
				require.Equal(t, before.FailureDetail, afterRead.FailureDetail, "the last read failure must not spend the final write")
				publisher.repairErr = nil
				publisher.repairs = nil
				publisher.reconciliations = nil
			}
			result, sent, err := submitFullReviewWithAssessment(f.ctx(), f.stores, services, f.job, metadata, &before,
				models.CodeReviewDecisionApproved, "Unconfirmed approval", []codereviewsvc.PullRequestFile{}, nil)
			require.False(t, sent, "reconciliation must never issue a new approval")
			require.Len(t, publisher.requests, 1, "only the original publication was attempted")
			after, loadErr := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, loadErr, "read the final assessment publication fence")
			if tt.liveChecks == "passed" || tt.liveChecks == "unavailable" {
				var retry *RetryableError
				require.ErrorAs(t, err, &retry, "passing or unavailable evidence cannot authorize a correction")
				require.Equal(t, 1, capture.calls, "reuse one live evidence capture under the final repair lock")
				require.Empty(t, publisher.repairs, "do not spend the mutation on passing or uncertain checks")
				require.Equal(t, before.FailureDetail, after.FailureDetail, "keep the original final repair deadline")
				return
			}
			if !canRepair {
				require.ErrorContains(t, err, "pending reconciliation", "ambiguous approval must remain guarded")
				require.Empty(t, publisher.repairs, "absence of a marker cannot authorize rolling rollback of ambiguous sends")
				require.Len(t, publisher.reconciliations, 1, "only read for the original receipt")
				require.Equal(t, models.CodeReviewPublicationUncertain, after.PublicationState, "retain prior uncertainty")
				return
			}
			require.Len(t, publisher.repairs, 1, "the guarded provider must inspect the owned rolling summary")
			require.Equal(t, int64(91), publisher.repairs[0].ExistingReviewID, "restore only the exact prior summary")
			require.Equal(t, "Original rolling body", publisher.repairs[0].PreviousBody, "reuse the immutable previous outcome")
			if tt.confirmed {
				require.NoError(t, err, "retain an independently verified formal approval receipt")
				require.Equal(t, publisher.repairResult.FormalApprovalID, result.FormalApprovalID, "hold the original formal approval")
				require.Equal(t, models.CodeReviewPublicationConfirmed, after.PublicationState, "persist confirmed publication fact")
				return
			}
			require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "retire the assessment after verified correction")
			require.Equal(t, models.CodeReviewAssessmentSuperseded, after.Status, "release the stale assessment")
			schedule, loadErr := db.NewCodeReviewScheduleStore(pool).Get(ctx, f.job.OrgID, f.job.PullRequestID)
			require.NoError(t, loadErr, "load scheduler after repair")
			require.Nil(t, schedule.ActiveAssessmentID, "a corrected partial approval cannot strand scheduler admission")
			if tt.disable {
				require.Empty(t, lifecycle.fallbacks, "disabled policy must not enqueue a replacement")
			} else {
				require.Equal(t, []uuid.UUID{f.assessment}, lifecycle.fallbacks, "an enabled policy must admit a current-input replacement")
			}
		})
	}
}

func seedFinalFullApprovalChecks(t *testing.T, pool *pgxpool.Pool, fixture strandedReviewFixture, checks string) codereviewsvc.AssessmentInputCaptureResult {
	t.Helper()
	ctx := t.Context()
	body := "Fixes sample behavior. Testing: go test ./..."
	pr := models.PullRequest{OrgID: fixture.job.OrgID, Body: &body, HeadSHA: stringPtr("head"), Status: models.PullRequestStatusOpen}
	visual := models.CodeReviewVisualEvidenceSnapshot{Complete: true}
	config := models.DefaultCodeReviewPolicyConfig()
	config.ApprovalMode = models.CodeReviewApprovalModeApproveAcceptable
	config.RiskPolicy.RequirePassingChecks = true
	config.AgentRoster.Reviewers = []models.AgentType{models.AgentTypeCodex}
	config.AgentRoster.ReviewerCount = 1
	config.AgentRoster.RequireReviewerQuorum = 1
	config.DescriptionPolicy.Requirements = []models.CodeReviewDescriptionRequirement{{
		Key: "description", Title: "Description", Required: true, EvidenceKind: models.CodeReviewDescriptionEvidenceKindGeneral, Prompt: "Explain the change",
	}}
	risk, err := json.Marshal(config.RiskPolicy)
	require.NoError(t, err, "encode approval-required checks policy")
	_, err = pool.Exec(ctx, `UPDATE code_review_policies SET risk_policy=$3 WHERE org_id=$1 AND id=$2`, fixture.job.OrgID, fixture.job.PolicyID, risk)
	require.NoError(t, err, "keep the originally pinned approval policy")
	synthesis := codeReviewOrchestratorSynthesis{
		Summary: "Code is sound", ReviewSummary: "No blocking issues", ApprovalRecommended: true,
		DescriptionInputHash: codeReviewDescriptionInputHash(pr, visual),
		DescriptionAssessments: []codeReviewDescriptionAssessment{{Key: "description", Status: codeReviewDescriptionAssessmentSatisfied,
			EvidenceBasis: models.CodeReviewDescriptionEvidenceBasisPullRequestDescription, Reason: "The description explains the change"}},
		RiskNotes: []string{}, Findings: []codeReviewOrchestratorFinding{}, HumanReviewReasons: []codeReviewOrchestratorHumanReviewReason{},
	}
	structured := marshalCodeReviewOrchestratorStructuredResult(codeReviewOrchestratorStructuredResult{DescriptionInputHash: synthesis.DescriptionInputHash, SynthesisValidated: true, Synthesis: synthesis})
	_, err = pool.Exec(ctx, `INSERT INTO code_review_agent_results(org_id,session_id,agent_provider,role,status,structured_result)
	 VALUES($1,$2,'codex','reviewer','completed','{}'),($1,$2,'codex','orchestrator','completed',$3)`, fixture.job.OrgID, fixture.job.SessionID, []byte(structured))
	require.NoError(t, err, "reuse an approval-capable original reviewer panel")
	fresh := codereviewsvc.AssessmentInputCaptureResult{Manifest: fixture.manifest, Policy: codeReviewPolicyRecordForTest(config), PullRequest: pr, VisualEvidence: visual}
	fresh.Policy.ID = fixture.job.PolicyID
	fresh.Manifest.Gates.Complete = true
	fresh.Manifest.Gates.ChecksVerified = checks != "unavailable"
	fresh.Health = &models.PullRequestHealthResponse{HeadSHA: "head", BaseSHA: "base", Status: models.PullRequestStatusOpen, CanMerge: true, MergeState: models.PullRequestMergeStateClean,
		ChecksConfirmed: checks != "unavailable", Checks: []models.PullRequestCheckSummary{{Name: "tests", Status: models.PullRequestCheckStatus(checks)}}}
	return fresh
}

func requireApprovalRepairSurvivesPublicationLockTimeout(t *testing.T, pool *pgxpool.Pool, assessment models.CodeReviewAssessment, run func() error) {
	t.Helper()
	ctx := t.Context()
	holder, err := pool.Begin(ctx)
	require.NoError(t, err, "simulate a preceding status sync holding the PR publication lock")
	defer func() { _ = holder.Rollback(ctx) }()
	key := fmt.Sprintf("code_review_status_comment:%s:%s", assessment.OrgID, assessment.PullRequestID)
	_, err = holder.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key)
	require.NoError(t, err, "hold the actual PR publication lock until the worker times out")
	err = run()
	require.ErrorIs(t, err, db.ErrCodeReviewPublicationLockBusy, "the competing lock must force bounded retry before GitHub verification")
	require.NoError(t, holder.Rollback(ctx), "release the competing status sync lock")
	require.NoError(t, db.NewCodeReviewScheduleStore(pool).RepairMissingWakes(ctx), "repair sweep must preserve an unclaimed final opportunity")
	current, err := db.NewCodeReviewAssessmentStore(pool).GetByID(ctx, assessment.OrgID, assessment.ID)
	require.NoError(t, err, "load the assessment after lock timeout and sweep")
	require.True(t, hasAssessmentFormalApprovalNotAttempted(current), "keep the no-approval-send proof")
	require.NotEqual(t, db.CodeReviewPublicationFormalApprovalFinalRepair, stringPtrValue(current.FailureDetail), "lock timeout must not claim the final repair")
}
