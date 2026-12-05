package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

func TestRecheckPublicationInvalidGuidancePostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL for invalid guidance publication proof")
	}
	tests := []struct {
		name      string
		uncertain bool
		cause     error
	}{
		{name: "unsent invalid guidance fails promptly", cause: models.ErrInvalidCodeReviewGuidanceFile},
		{name: "uncertain send still reconciles invalid guidance", uncertain: true, cause: models.ErrInvalidCodeReviewGuidanceFile},
		{name: "unsent incomplete discovery fails promptly", cause: models.ErrIncompleteCodeReviewGuidance},
		{name: "uncertain send still reconciles incomplete discovery", uncertain: true, cause: models.ErrIncompleteCodeReviewGuidance},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f, _ := seedDeadLetterRecheck(t, pool)
			f.stores.CodeReviewRechecks = db.NewCodeReviewRecheckStore(pool)
			manifest := f.manifest
			manifest.InputDigest = "recheck-input"
			raw, err := json.Marshal(manifest)
			require.NoError(t, err, "encode the saved review inputs")
			_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET input_manifest=$3 WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment, raw)
			require.NoError(t, err, "retain the saved capture")
			require.NoError(t, f.stores.CodeReviewAssessments.ReservePublication(ctx, f.job.OrgID, f.assessment, 2, manifest.InputDigest, f.job.HeadSHA), "reserve the unsent review")
			if tt.uncertain {
				require.NoError(t, f.stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(ctx, f.job.OrgID, f.assessment, 2, manifest.InputDigest), "retain a possible previous send")
			}
			publisher := &fakeRecheckPublisher{}
			capture := &fixedRecheckCapture{captureErr: fmt.Errorf("default branch guidance: %w", tt.cause)}
			services := &Services{CodeReviewInputCapture: capture, CodeReviews: publisher}
			job, err := json.Marshal(codeReviewRecheckJob{OrgID: f.job.OrgID, AssessmentID: f.assessment})
			require.NoError(t, err, "encode the publication supervisor")
			ctx = jobctx.WithLockToken(jobctx.WithJobID(ctx, f.jobID), f.token)
			err = newRunCodeReviewRecheckHandler(f.stores, services, zerolog.Nop())(ctx, models.JobTypeRunCodeReviewRecheck, job)
			require.Empty(t, publisher.requests, "invalid guidance must never authorize a new GitHub write")
			if tt.uncertain {
				var retryable *RetryableError
				require.ErrorAs(t, err, &retryable, "a possible send must retain receipt reconciliation")
				require.Equal(t, 1, len(publisher.reconciliations), "uncertain publication must look for the existing receipt")
			} else {
				var fatal *FatalError
				require.ErrorAs(t, err, &fatal, "an unsent review must stop instead of retrying permanent invalid guidance")
				require.ErrorIs(t, err, tt.cause, "terminal failure must preserve the permanent guidance cause")
				require.Empty(t, publisher.reconciliations, "no send means there is no receipt to reconcile")
			}
		})
	}
}

func TestRecheckPublicationRateLimitRecoveryPostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL for publication retry recovery proof")
	}
	tests := []struct {
		name      string
		uncertain bool
		submit    bool
	}{
		{name: "reserved capture and receipt lookup throttle"},
		{name: "uncertain capture and receipt lookup throttle", uncertain: true},
		{name: "reserved submit throttle", submit: true},
		{name: "uncertain submit throttle", uncertain: true, submit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := fullRecoveryPostgresPool(t, ctx)
			f, baseline := seedDeadLetterRecheck(t, pool)
			f.stores.CodeReviewRechecks = db.NewCodeReviewRecheckStore(pool)
			manifest := f.manifest
			manifest.InputDigest = "recheck-input"
			raw, err := json.Marshal(manifest)
			require.NoError(t, err, "encode the original saved recheck capture")
			publication := models.CodeReviewPublicationReserved
			if tt.uncertain {
				publication = models.CodeReviewPublicationUncertain
			}
			_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET input_manifest=$3 WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment, raw)
			require.NoError(t, err, "retain the saved result and its immutable capture")
			require.NoError(t, f.stores.CodeReviewAssessments.ReservePublication(ctx, f.job.OrgID, f.assessment, 2, manifest.InputDigest, f.job.HeadSHA), "reserve publication with its real submitted-head fence")
			if tt.uncertain {
				require.NoError(t, f.stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(ctx, f.job.OrgID, f.assessment, 2, manifest.InputDigest), "retain a prior real uncertain-send fence")
			}
			node := "recheck-retry-" + uuid.NewString()
			_, err = pool.Exec(ctx, `INSERT INTO nodes(id,mode) VALUES($1,'worker')`, node)
			require.NoError(t, err, "register an isolated publication worker")
			_, err = pool.Exec(ctx, `UPDATE jobs SET status='pending',lock_token=NULL,attempts=7,max_attempts=8,priority=100000,target_node_id=$3,run_at=now() WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID, node)
			require.NoError(t, err, "reproduce publication reaching the last ordinary attempt")
			reset := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
			throttle := fmt.Errorf("GitHub publication operation: %w", &ghservice.GitHubAPIError{StatusCode: http.StatusForbidden, Header: http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {fmt.Sprint(reset.Unix())}}, Body: []byte(`{"message":"API rate limit exceeded for installation ID 42"}`)})
			capture := &fixedRecheckCapture{result: codereviewsvc.AssessmentInputCaptureResult{Manifest: manifest}}
			publisher := &fakeRecheckPublisher{}
			if tt.submit {
				publisher.submitErr = throttle
			} else {
				capture.captureErr, publisher.reconcileErr = throttle, throttle
			}
			services := &Services{CodeReviewInputCapture: capture, CodeReviews: publisher}
			worker := New(pool, zerolog.Nop(), node)
			worker.Register(models.JobTypeRunCodeReviewRecheck, newRunCodeReviewRecheckHandler(f.stores, services, zerolog.Nop()))
			worker.poll(ctx)
			var status models.JobStatus
			var attempts int
			var retryStart *time.Time
			var runAt time.Time
			var lastError *string
			require.NoError(t, pool.QueryRow(ctx, `SELECT status,attempts,retry_window_started_at,run_at,last_error FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&status, &attempts, &retryStart, &runAt, &lastError), "read the durable publication recovery schedule")
			require.Equal(t, models.JobStatusPending, status, "publication throttling must defer the original supervisor on its eighth claim: %s", stringPtrValue(lastError))
			require.Equal(t, 7, attempts, "publication throttling must refund the ordinary attempt")
			require.NotNil(t, retryStart, "publication must persist its finite GitHub recovery window")
			require.WithinDuration(t, reset.Add(15*time.Second), runAt, 15*time.Second, "publication must wait for GitHub's reset with bounded jitter")
			waiting, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, err, "read the retained original staged result")
			require.Equal(t, models.CodeReviewAssessmentPublishing, waiting.Status, "throttling must retain completed continuation work for publication recovery")
			if tt.submit {
				publication = models.CodeReviewPublicationUncertain
				require.Equal(t, 1, len(publisher.requests), "one failed send attempt must remain fenced")
			} else {
				require.Empty(t, publisher.requests, "failed freshness capture must not send while attempting receipt reconciliation")
				require.Equal(t, 1, len(publisher.reconciliations), "failed capture must still reconcile any prior uncertain send")
			}
			require.Equal(t, publication, waiting.PublicationState, "rate-limit recovery must preserve the correct unsent or uncertain fence")
			capture.captureErr, publisher.reconcileErr, publisher.submitErr = nil, nil, nil
			_, err = pool.Exec(ctx, `UPDATE jobs SET run_at=now() WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
			require.NoError(t, err, "advance the isolated fixture past GitHub reset without sleeping")
			worker.poll(ctx)
			require.NoError(t, pool.QueryRow(ctx, `SELECT status,last_error FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&status, &lastError), "read the same supervisor after recovery")
			require.Equal(t, models.JobStatusSucceeded, status, "the original publication supervisor must finish after recovery: %s", stringPtrValue(lastError))
			completed, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, err, "read the same published evidence assessment")
			require.Equal(t, models.CodeReviewAssessmentCompleted, completed.Status, "the saved continuation must publish without replacement")
			require.Equal(t, models.CodeReviewPublicationConfirmed, completed.PublicationState, "recovery must persist a confirmed receipt")
			require.Equal(t, waiting.InputManifest, completed.InputManifest, "publication retries must retain the immutable capture")
			require.Equal(t, waiting.RenderedBody, completed.RenderedBody, "publication retries must retain the saved review body")
			retainedBaseline, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, baseline.ID)
			require.NoError(t, err, "read the immutable source full review after publication")
			require.Equal(t, baseline, retainedBaseline, "retrying evidence publication must not rewrite its source review")
			var counts []int
			require.NoError(t, pool.QueryRow(ctx, `SELECT ARRAY[(SELECT count(*)::int FROM code_review_revision_assessments WHERE org_id=$1),(SELECT count(*)::int FROM code_review_agent_results WHERE org_id=$1),(SELECT count(*)::int FROM jobs WHERE org_id=$1 AND job_type IN ('run_agent','continue_session','prepare_code_review_workspace'))]`, f.job.OrgID).Scan(&counts), "count preserved source and continuation work")
			require.Equal(t, []int{2, 2, 0}, counts, "recovery must preserve both assessments and original reviewers without a new model dispatch")
		})
	}
}

func TestIneligibleRecheckPublicationPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		uncertain bool
	}{
		{name: "unsent result is superseded without replacement"},
		{name: "possible send keeps read-only reconciliation", uncertain: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f, _ := seedDeadLetterRecheck(t, pool)
			f.stores.CodeReviewRechecks = db.NewCodeReviewRecheckStore(pool)
			require.NoError(t, f.stores.CodeReviewAssessments.ReservePublication(ctx, f.job.OrgID, f.assessment, 2, "recheck-input", f.job.HeadSHA), "reserve the staged evidence result")
			if tt.uncertain {
				require.NoError(t, f.stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(ctx, f.job.OrgID, f.assessment, 2, "recheck-input"), "persist intent before a possible external send")
			}
			publisher := &fakeRecheckPublisher{}
			services := &Services{CodeReviewInputCapture: &fixedRecheckCapture{captureErr: codereviewsvc.ErrReviewIneligible}, CodeReviews: publisher}
			job, err := json.Marshal(codeReviewRecheckJob{OrgID: f.job.OrgID, AssessmentID: f.assessment})
			require.NoError(t, err, "encode the publication supervisor")
			jobCtx := jobctx.WithLockToken(jobctx.WithJobID(ctx, f.jobID), f.token)
			err = newRunCodeReviewRecheckHandler(f.stores, services, zerolog.Nop())(jobCtx, models.JobTypeRunCodeReviewRecheck, job)
			require.Empty(t, publisher.requests, "ineligibility must never permit a GitHub send")
			current, loadErr := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, loadErr, "read the durable publication fence")
			if tt.uncertain {
				var retry *RetryableError
				require.ErrorAs(t, err, &retry, "a possible send stays pending receipt reconciliation")
				require.Len(t, publisher.reconciliations, 1, "an uncertain send looks for the existing GitHub marker")
				require.Equal(t, models.CodeReviewAssessmentPublishing, current.Status, "a possibly published result remains open")
				require.Equal(t, models.CodeReviewPublicationUncertain, current.PublicationState, "retain the original uncertain send intent")
				return
			}
			require.NoError(t, err, "an unsent ineligible result should settle without a replacement admission")
			require.Empty(t, publisher.reconciliations, "no send was attempted so no external lookup is required")
			require.Equal(t, models.CodeReviewAssessmentSuperseded, current.Status, "an unsent reserved result should become terminal")
			var activeAssessment *uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `SELECT active_assessment_id FROM code_review_pr_state WHERE org_id=$1 AND pull_request_id=$2`, f.job.OrgID, f.job.PullRequestID).Scan(&activeAssessment), "read the settled scheduler slot")
			require.Nil(t, activeAssessment, "settlement should release the disabled assessment's slot")
		})
	}
}

type recheckApprovalRepairPublisher struct {
	fakeRecheckPublisher
	repairs   []codereviewsvc.SubmitReviewRequest
	repairErr error
	unowned   bool
}

func (p *recheckApprovalRepairPublisher) ReconcileAssessmentPublication(ctx context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	_, _, err := p.fakeRecheckPublisher.ReconcileAssessmentPublication(ctx, request)
	if p.unowned {
		return codereviewsvc.SubmitReviewResult{}, false, err
	}
	return codereviewsvc.SubmitReviewResult{ID: request.ExistingReviewID}, false, err
}

func (p *recheckApprovalRepairPublisher) RepairIncompleteApprovalPublication(_ context.Context, req codereviewsvc.SubmitReviewRequest, beforeWrite func() error) (codereviewsvc.SubmitReviewResult, bool, error) {
	p.repairs = append(p.repairs, req)
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return codereviewsvc.SubmitReviewResult{}, false, err
		}
	}
	return codereviewsvc.SubmitReviewResult{SummaryRestored: p.repairErr == nil}, false, p.repairErr
}

func TestRecheckPublicationPolicyChangesDuringCapturePostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		uncertain  bool
		partial    bool
		expired    bool
		outage     bool
		liveChecks string
	}{
		{name: "unsent approval gets superseded"},
		{name: "uncertain approval only reconciles its receipt", uncertain: true},
		{name: "repair a published summary when its formal approval was never attempted", partial: true},
		{name: "an expired known partial gets one repair", partial: true, expired: true},
		{name: "expiry stops repeating an unavailable repair", partial: true, expired: true, outage: true},
		{name: "expired passing checks keep the original approval read-only", partial: true, expired: true, liveChecks: "passed"},
		{name: "expired failed required checks authorize correction under the same policy", partial: true, expired: true, liveChecks: "failed"},
		{name: "expired missing check inventory keeps repair pending under the same policy", partial: true, expired: true, liveChecks: "unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f, baseline := seedDeadLetterRecheck(t, pool)
			f.stores.CodeReviewRechecks = db.NewCodeReviewRecheckStore(pool)
			manifest := f.manifest
			manifest.InputDigest = "recheck-input"
			raw, err := json.Marshal(manifest)
			require.NoError(t, err, "encode staged assessment inputs")
			_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET publication_state='confirmed', github_review_id=77, submitted_commit_sha=head_sha, publication_receipt='{}' WHERE org_id=$1 AND id=$2`, f.job.OrgID, baseline.ID)
			require.NoError(t, err, "set the confirmed original review used as the rolling summary")
			_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET previous_published_assessment_id=$4, input_manifest=$3, decision='approved', acceptable=true WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment, raw, baseline.ID)
			require.NoError(t, err, "stage approval from the original approval-enabled policy")
			require.NoError(t, f.stores.CodeReviewAssessments.ReservePublication(ctx, f.job.OrgID, f.assessment, 2, manifest.InputDigest, f.job.HeadSHA), "reserve the staged approval")
			if tt.uncertain {
				require.NoError(t, f.stores.CodeReviewAssessments.MarkPublicationAttemptUncertain(ctx, f.job.OrgID, f.assessment, 2, manifest.InputDigest), "retain the prior unknown send outcome")
			}
			roster, err := json.Marshal(models.DefaultCodeReviewPolicyConfig().AgentRoster)
			require.NoError(t, err, "encode the complete test policy roster")
			_, err = pool.Exec(ctx, `UPDATE code_review_policies SET agent_roster=$3 WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.job.PolicyID, roster)
			require.NoError(t, err, "seed an editable approval policy")
			if tt.liveChecks != "" {
				_, err = pool.Exec(ctx, `UPDATE code_review_policies SET risk_policy=jsonb_set(risk_policy,'{require_passing_checks}','true') WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.job.PolicyID)
				require.NoError(t, err, "capture required checks under the original policy ID")
			}
			editor, err := f.stores.CodeReviews.GetRepositoryReviewPolicy(ctx, f.job.OrgID, f.job.RepositoryID)
			require.NoError(t, err, "read the original edit revision")
			require.Equal(t, models.CodeReviewApprovalModeApproveAcceptable, editor.Config.ApprovalMode, "approval must initially be enabled")
			capture := &fixedRecheckCapture{
				result: codereviewsvc.AssessmentInputCaptureResult{Manifest: manifest},
				onCapture: func(captureCtx context.Context) {
					_, editErr := f.stores.CodeReviews.EditRepositoryReviewPolicy(captureCtx, f.job.OrgID, f.job.RepositoryID, models.CodeReviewRepositoryPolicyEdit{
						ExpectedRevision: editor.Revision,
						Set:              map[string]json.RawMessage{"approval_mode": json.RawMessage(`"comment_only"`)},
					}, nil, nil)
					require.NoError(t, editErr, "commit the approval restriction during capture before returning the old manifest")
				},
			}
			publisher := &recheckApprovalRepairPublisher{}
			lifecycle := &fakeRecheckLifecycle{assessments: f.stores.CodeReviewAssessments, txStarter: pool}
			services := &Services{CodeReviewInputCapture: capture, CodeReviews: publisher, CodeReviewLifecycle: lifecycle}
			job, err := json.Marshal(codeReviewRecheckJob{OrgID: f.job.OrgID, AssessmentID: f.assessment})
			require.NoError(t, err, "encode the publication supervisor")
			jobCtx := jobctx.WithLockToken(jobctx.WithJobID(ctx, f.jobID), f.token)
			handle := newRunCodeReviewRecheckHandler(f.stores, services, zerolog.Nop())
			if tt.partial {
				editPolicy := capture.onCapture
				capture.onCapture = nil
				publisher.submitErr = codereviewsvc.ErrReviewFormalApprovalNotAttempted
				require.ErrorIs(t, handle(jobCtx, models.JobTypeRunCodeReviewRecheck, job), publisher.submitErr, "persist that the first send changed only the rolling summary")
				require.Len(t, publisher.requests, 1, "the original policy allows the first send")
				capture.onCapture = editPolicy
				publisher.submitErr = nil
			}
			if tt.expired {
				if tt.liveChecks == "" {
					capture.onCapture(ctx)
				} else {
					policy, err := f.stores.CodeReviews.GetPolicyByID(ctx, f.job.OrgID, f.job.PolicyID)
					require.NoError(t, err, "load the original approval policy on recovery")
					capture.result.Policy = policy
					capture.result.Manifest.Gates.Complete = true
					capture.result.Manifest.Gates.ChecksVerified = tt.liveChecks != "unavailable"
					capture.result.Health = &models.PullRequestHealthResponse{
						HeadSHA: manifest.Code.HeadSHA, BaseSHA: manifest.Code.BaseSHA, ChecksConfirmed: tt.liveChecks != "unavailable",
						Checks: []models.PullRequestCheckSummary{{Name: "required tests", Status: models.PullRequestCheckStatus(tt.liveChecks)}},
					}
					if tt.liveChecks != "passed" {
						capture.result.Manifest.GateDigest = "changed-required-check-inventory"
						capture.result.Manifest.InputDigest = "changed-live-input"
					}
				}
				capture.onCapture = nil
				_, err := pool.Exec(ctx, `UPDATE code_review_revision_assessments SET created_at=now()-interval '3 hours' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
				require.NoError(t, err, "age the assessment past its automatic reconciliation window")
				_, err = pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
				require.NoError(t, err, "give final verification a live supervisor lease")
				require.NoError(t, db.NewCodeReviewScheduleStore(pool).RepairMissingWakes(ctx), "run the scheduler sweep before the final repair")
			}
			if tt.outage {
				publisher.repairErr = errors.New("repair PUT response unavailable")
			}
			sends := len(publisher.requests)
			if tt.expired && !tt.outage && tt.liveChecks == "" {
				a, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
				require.NoError(t, err, "load the aged evidence assessment")
				requireApprovalRepairSurvivesPublicationLockTimeout(t, pool, a, func() error {
					return handle(jobCtx, models.JobTypeRunCodeReviewRecheck, job)
				})
				require.Empty(t, publisher.repairs, "a blocked PR lock cannot spend the final provider repair")
				publisher.reconcileErr = errors.New("could not verify the GitHub review's App ownership")
				require.ErrorIs(t, handle(jobCtx, models.JobTypeRunCodeReviewRecheck, job), publisher.reconcileErr,
					"an unavailable read-only verification should preserve the cause")
				stillPending, err := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
				require.NoError(t, err, "read preverification progress")
				require.True(t, strings.HasPrefix(stringPtrValue(stillPending.FailureDetail), db.CodeReviewPublicationFormalApprovalRepairPendingPrefix),
					"failure before authenticated verification must preserve the final mutation opportunity")
				publisher.reconcileErr = nil
				publisher.reconciliations = nil
				publisher.unowned = true
				var pending *RetryableError
				require.ErrorAs(t, handle(jobCtx, models.JobTypeRunCodeReviewRecheck, job), &pending,
					"neither a staged nor a prior marker verifies ownership")
				stillPending, err = f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
				require.NoError(t, err, "read progress after ownership mismatch")
				require.True(t, strings.HasPrefix(stringPtrValue(stillPending.FailureDetail), db.CodeReviewPublicationFormalApprovalRepairPendingPrefix),
					"unverified ownership must not claim or mutate the final provider repair")
				require.Empty(t, publisher.repairs, "unowned provider targets are never repaired")
				publisher.unowned = false
				publisher.reconciliations = nil
			}
			err = handle(jobCtx, models.JobTypeRunCodeReviewRecheck, job)
			require.Len(t, publisher.requests, sends, "the obsolete policy must authorize no further GitHub send")
			current, loadErr := f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
			require.NoError(t, loadErr, "read the durable publication state")
			if tt.liveChecks == "passed" || tt.liveChecks == "unavailable" {
				var retry *RetryableError
				require.ErrorAs(t, err, &retry, "keep bounded eligibility preflight when checks pass or cannot be verified")
				require.Equal(t, 2, capture.calls, "compare current eligibility with the original staged inputs")
				require.Len(t, publisher.reconciliations, 1, "read original receipt without spending the next repair")
				require.NotEqual(t, db.CodeReviewPublicationFormalApprovalFinalRepair, stringPtrValue(current.FailureDetail), "local eligibility cannot claim a corrective attempt")
				require.Empty(t, publisher.repairs, "a still-eligible summary cannot be rolled back as superseded")
				require.Equal(t, models.CodeReviewPublicationUncertain, current.PublicationState, "preserve the provider outcome for operator verification")
				_, err = pool.Exec(ctx, `UPDATE code_review_revision_assessments SET failure_detail=$3 WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment,
					db.CodeReviewPublicationFormalApprovalRepairPendingPrefix+"1000000000")
				require.NoError(t, err, "expire the remembered preflight deadline")
				require.NoError(t, db.NewCodeReviewScheduleStore(pool).RepairMissingWakes(ctx), "sweeper must stop expired prerequisite retries")
				current, err = f.stores.CodeReviewAssessments.GetByID(ctx, f.job.OrgID, f.assessment)
				require.NoError(t, err, "reload the terminated preflight")
				require.Equal(t, db.CodeReviewPublicationFormalApprovalRepairExpired, stringPtrValue(current.FailureDetail), "deadline expiry must preserve proof for an operator")
				require.NoError(t, handle(jobCtx, models.JobTypeRunCodeReviewRecheck, job), "expired preflight must stop without provider operations")
				require.Len(t, publisher.reconciliations, 1, "a terminal preflight cannot call the provider repeatedly")
				return
			}
			if tt.partial {
				require.Len(t, publisher.repairs, 1, "a known partial approval must restore its exact previous summary")
				require.Equal(t, int64(77), publisher.repairs[0].ExistingReviewID, "only the rolling GitHub review may be repaired")
				require.Equal(t, stringPtrValue(baseline.RenderedBody), publisher.repairs[0].PreviousBody, "restore the saved previous text")
			} else {
				require.Empty(t, publisher.repairs, "a missing receipt alone cannot authorize a summary repair")
			}
			if tt.outage {
				require.ErrorIs(t, err, publisher.repairErr, "preserve the provider failure from the final repair")
				require.Equal(t, models.CodeReviewPublicationUncertain, current.PublicationState, "keep the pending summary visible for investigation")
				capture.onCapture = nil
				require.NoError(t, handle(jobCtx, models.JobTypeRunCodeReviewRecheck, job), "subsequent automatic invocations stop at the reconciliation limit")
				require.Len(t, publisher.repairs, 1, "a provider outage must not start an unbounded retry loop")
				require.Len(t, publisher.requests, sends, "an expired partial approval can never send a new approval")
				return
			}
			if tt.uncertain {
				var retry *RetryableError
				require.ErrorAs(t, err, &retry, "keep looking up the original uncertain receipt")
				require.Len(t, publisher.reconciliations, 1, "look up the original approval receipt once")
				require.Equal(t, codereviewsvc.SubmitReviewDecisionApproved, publisher.reconciliations[0].Decision, "reconcile the staged approval decision")
				require.Equal(t, models.CodeReviewPublicationUncertain, current.PublicationState, "preserve the original send intent")
				return
			}
			require.NoError(t, err, "supersede the obsolete unsent result")
			if tt.expired {
				require.Len(t, publisher.reconciliations, 1, "final recovery verifies the receipt before its single repair")
			} else {
				require.Empty(t, publisher.reconciliations, "an unsent review has no receipt to reconcile")
			}
			require.Equal(t, models.CodeReviewAssessmentSuperseded, current.Status, "retire the unsent result under the old policy")
			require.Equal(t, []uuid.UUID{f.assessment}, lifecycle.refreshes, "refresh eligible evidence under the new policy")
		})
	}
}
