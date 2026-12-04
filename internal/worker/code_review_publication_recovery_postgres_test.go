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
	testpostgres "github.com/assembledhq/143/internal/testutil/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type inlineRecoveryPublisher struct {
	files           []codereviewsvc.PullRequestFile
	fileErr         error
	submitErr       error
	cancelSubmit    context.CancelFunc
	fileRequests    []codereviewsvc.PullRequestFilesRequest
	requests        []codereviewsvc.SubmitReviewRequest
	reconciliations []codereviewsvc.SubmitReviewRequest
}

func (p *inlineRecoveryPublisher) ListPullRequestFiles(_ context.Context, request codereviewsvc.PullRequestFilesRequest) ([]codereviewsvc.PullRequestFile, error) {
	p.fileRequests = append(p.fileRequests, request)
	return p.files, p.fileErr
}

func (p *inlineRecoveryPublisher) SubmitReview(_ context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
	p.requests = append(p.requests, request)
	if p.submitErr != nil {
		if p.cancelSubmit != nil {
			p.cancelSubmit()
		}
		return codereviewsvc.SubmitReviewResult{}, p.submitErr
	}
	comments := make([]codereviewsvc.SubmitReviewPostedComment, 0, len(request.Comments))
	for _, comment := range request.Comments {
		comments = append(comments, codereviewsvc.SubmitReviewPostedComment{ID: 123, Path: comment.Path, Line: comment.Line, Body: comment.Body, DedupeKey: comment.DedupeKey})
	}
	return codereviewsvc.SubmitReviewResult{ID: 77, URL: "https://example.invalid/review/77", Body: request.Body, Comments: comments}, nil
}

func (p *inlineRecoveryPublisher) ReconcileAssessmentPublication(_ context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	p.reconciliations = append(p.reconciliations, request)
	return codereviewsvc.SubmitReviewResult{}, false, nil
}

func TestStagedFullPublicationRecoveryPreservesInlineCommentsPostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL for PostgreSQL recovery proof")
	}
	tests := []struct {
		name             string
		publicationState models.CodeReviewPublicationState
		fileFailure      bool
		submitErr        error
		retired          bool
		cancelOnReject   bool
		disabled         bool
		preCapture       bool
	}{
		{name: "disabled after admission before assessment", disabled: true, preCapture: true, publicationState: models.CodeReviewPublicationNotStarted},
		{name: "disabled before send drops reserved full review", disabled: true, publicationState: models.CodeReviewPublicationReserved},
		{name: "disabled after an ambiguous send retains reconciliation", disabled: true, publicationState: models.CodeReviewPublicationUncertain},
		{name: "retry before publication reservation", publicationState: models.CodeReviewPublicationNotStarted},
		{name: "retry after publication reservation", publicationState: models.CodeReviewPublicationReserved},
		{name: "retry after uncertain publication", publicationState: models.CodeReviewPublicationUncertain},
		{name: "diff fetch failure remains retryable", publicationState: models.CodeReviewPublicationUncertain, fileFailure: true},
		{name: "definitive first rejection releases admission", publicationState: models.CodeReviewPublicationReserved, submitErr: fmt.Errorf("%w: %w", codereviewsvc.ErrReviewPublicationRejected, &ghservice.GitHubAPIError{StatusCode: 422}), retired: true},
		{name: "cancellation after rejection still releases admission", publicationState: models.CodeReviewPublicationReserved, submitErr: fmt.Errorf("%w: %w", codereviewsvc.ErrReviewPublicationRejected, &ghservice.GitHubAPIError{StatusCode: 422}), retired: true, cancelOnReject: true},
		{name: "later rejection cannot erase earlier uncertainty", publicationState: models.CodeReviewPublicationUncertain, submitErr: fmt.Errorf("%w: %w", codereviewsvc.ErrReviewPublicationRejected, &ghservice.GitHubAPIError{StatusCode: 422})},
		{name: "first ambiguous send remains blocked", publicationState: models.CodeReviewPublicationReserved, submitErr: errors.New("connection lost after send")},
		{name: "unclassified rejection remains blocked", publicationState: models.CodeReviewPublicationReserved, submitErr: &ghservice.GitHubAPIError{StatusCode: 422}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := fullRecoveryPostgresPool(t, ctx)
			org, integration, repo, pr, policy, session, metadata, assessment, findingID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
			jobID, lease := uuid.New(), uuid.New()
			repoName, key := "test/inline-recovery", "inline-publication-key"
			manifest := codereviewsvc.ReviewInputManifest{
				InputVersion: codereviewsvc.ReviewInputManifestVersion, ReuseEligible: true,
				InputDigest: "all", CodeDigest: "code", ContractDigest: "contract", IntentDigest: "intent", VisualDigest: "visual", RequestDigest: "request", GateDigest: "gates",
				Code: codereviewsvc.ReviewCodeInput{HeadSHA: "head", BaseSHA: "base", BaseRef: "main"},
			}
			manifestJSON, err := json.Marshal(manifest)
			require.NoError(t, err, "encode immutable assessment inputs")
			finding := models.CodeReviewFinding{Path: stringPtr("file.go"), StartLine: intPtr(347), EndLine: intPtr(354), Severity: models.CodeReviewFindingSeverityHigh, Summary: "Unresolved blocker", Body: "Fix this defect", DedupeKey: "stable-key"}
			body := models.BuildCodeReviewFinalReviewBody(models.CodeReviewFinalReviewInput{Decision: models.CodeReviewDecisionNeedsHumanReview, Findings: []models.CodeReviewFinding{finding}})
			status := models.CodeReviewAssessmentPublishing
			if tt.publicationState == models.CodeReviewPublicationNotStarted {
				status = models.CodeReviewAssessmentRunning
			}
			for _, seed := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO organizations(id,name) VALUES($1,'Inline Recovery Test')`, []any{org}},
				{`INSERT INTO integrations(id,org_id,provider) VALUES($1,$2,'github')`, []any{integration, org}},
				{`INSERT INTO repositories(id,org_id,integration_id,github_id,full_name,clone_url,installation_id) VALUES($1,$2,$3,1,$4,'https://example.invalid/recovery.git',1)`, []any{repo, org, integration, repoName}},
				{`INSERT INTO sessions(id,org_id,origin,status) VALUES($1,$2,'code_review','idle')`, []any{session, org}},
				{`INSERT INTO pull_requests(id,org_id,github_pr_number,github_pr_url,github_repo,title,head_sha,base_sha) VALUES($1,$2,7,'https://example.invalid/pr/7',$3,'Inline recovery','head','base')`, []any{pr, org, repoName}},
				{`INSERT INTO code_review_policies(id,org_id,repository_id,version,approval_mode,description_policy,risk_policy,agent_roster,review_instructions,automated_approval_policy,continuation_policy) VALUES($1,$2,NULL,1,'approve_acceptable','{}','{}','{}','','','{}')`, []any{policy, org}},
				{`INSERT INTO code_review_session_metadata(id,org_id,session_id,repository_id,pull_request_id,policy_id,base_sha,head_sha,trigger_source,status,review_output_key,additions,deletions) VALUES($1,$2,$3,$4,$5,$6,'base','head','slash_command','failed',$7,1,1)`, []any{metadata, org, session, repo, pr, policy, key}},
				{`INSERT INTO code_review_revision_assessments(id,org_id,repository_id,repository_full_name,pull_request_id,metadata_id,session_id,policy_id,generation,base_sha,base_ref,head_sha,input_version,code_digest,contract_digest,intent_digest,visual_digest,request_digest,gate_digest,input_digest,input_manifest,review_scope,route_reason,coverage_complete,status,result_origin,decision,acceptable,risk_reason_details,structured_outcome,rendered_body,publication_key,publication_state,submitted_commit_sha) VALUES($1,$2,$3,$4,$5,$6,$7,$8,1,'base','main','head',$9,'code','contract','intent','visual','request','gates','all',$10,'full','initial_full',false,$11,'executed','needs_human_review',false,'[]','{}',$12,$13,$14,'head')`, []any{assessment, org, repo, repoName, pr, metadata, session, policy, manifest.InputVersion, manifestJSON, status, body, key, tt.publicationState}},
				{`INSERT INTO code_review_findings(id,org_id,session_id,dedupe_key,severity,confidence,path,start_line,end_line,summary,body,selected_for_inline) VALUES($1,$2,$3,'stable-key','high','high','file.go',347,354,'Unresolved blocker','Fix this defect',true)`, []any{findingID, org, session}},
				{`INSERT INTO code_review_pr_state(org_id,repository_id,pull_request_id,head_sha,base_sha,base_ref,active_session_id,active_assessment_id,state) VALUES($1,$2,$3,'head','base','main',$4,$5,'running')`, []any{org, repo, pr, session, assessment}},
				{`INSERT INTO jobs(id,org_id,queue,job_type,payload,status,lock_token) VALUES($1,$2,'agent','run_code_review','{}','running',$3)`, []any{jobID, org, lease}},
			} {
				_, err := pool.Exec(ctx, seed.sql, seed.args...)
				require.NoError(t, err, "seed staged publication recovery state")
			}
			files := []codereviewsvc.PullRequestFile{{Filename: "file.go", Patch: "@@ -351 +351 @@\n-old\n+new", Additions: 1, Deletions: 1}}
			publisher := &inlineRecoveryPublisher{files: files, submitErr: tt.submitErr}
			if tt.fileFailure {
				publisher.fileErr = &ghservice.GitHubAPIError{StatusCode: http.StatusServiceUnavailable}
			}
			capture := &fixedRecheckCapture{result: codereviewsvc.AssessmentInputCaptureResult{Manifest: manifest, Policy: models.CodeReviewPolicyRecord{ID: policy}, Files: files}}
			stores := &Stores{CodeReviews: db.NewCodeReviewStore(pool), CodeReviewAssessments: db.NewCodeReviewAssessmentStore(pool), Repositories: db.NewRepositoryStore(pool), PullRequests: db.NewPullRequestStore(pool), ThreadSendTx: pool}
			services := &Services{CodeReviews: publisher, CodeReviewInputCapture: capture}
			job := runCodeReviewPayload{OrgID: org, SessionID: session, MetadataID: metadata, RepositoryID: repo, PullRequestID: pr, PolicyID: policy, PolicyVersion: 1, HeadSHA: "head", OutputKey: key}
			handlerCtx, cancelHandler := context.WithCancel(jobctx.WithDeadLetterHooks(jobctx.WithJobID(jobctx.WithLockToken(ctx, lease), jobID)))
			defer cancelHandler()
			if tt.cancelOnReject {
				publisher.cancelSubmit = cancelHandler
			}
			if tt.disabled {
				capture.captureErr = codereviewsvc.ErrAssessmentPolicyDisabled
				_, err := pool.Exec(ctx, `UPDATE code_review_session_metadata SET status='running' WHERE org_id=$1 AND id=$2`, org, metadata)
				require.NoError(t, err, "prepare active full review for policy disablement")
				if tt.preCapture {
					_, err = pool.Exec(ctx, `UPDATE code_review_pr_state SET active_assessment_id=NULL WHERE org_id=$1`, org)
					require.NoError(t, err, "replace staged scheduler fixture with a pre-capture controller")
					_, err = pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, org, assessment)
					require.NoError(t, err, "exercise ineligibility before assessment creation")
				}
				_, err = pool.Exec(ctx, `INSERT INTO code_review_requests(org_id,repository_id,pull_request_id,source_kind,source_identity,mode,input_hash,target_generation,session_id,status)
					VALUES($1,$2,$3,'fixture','disabled','review_now','input',1,$4,'joined')`, org, repo, pr, session)
				require.NoError(t, err, "seed a join bound to the review session")
				services.CodeReviewAssessmentsEnabled = true
				payload, err := json.Marshal(job)
				require.NoError(t, err, "encode full review controller job")
				handler := newRunCodeReviewHandler(stores, services, zerolog.Nop())
				err = handler(handlerCtx, "run_code_review", payload)
				require.Empty(t, publisher.requests, "disablement must suppress every new GitHub send")
				if tt.publicationState == models.CodeReviewPublicationUncertain {
					require.ErrorContains(t, err, "pending reconciliation", "an uncertain send without a receipt must remain pending")
					require.Len(t, publisher.reconciliations, 1, "only read-only reconciliation may run after disablement")
					uncertain, err := stores.CodeReviewAssessments.GetByID(ctx, org, assessment)
					require.NoError(t, err, "read pending publication")
					require.Equal(t, models.CodeReviewPublicationUncertain, uncertain.PublicationState, "uncertain publication must retain its fence")
					return
				}
				require.NoError(t, err, "confirmed unsent full review must settle without replacement")
				require.NoError(t, handler(handlerCtx, "run_code_review", payload), "a controller replay must keep the terminal settlement")
				require.Empty(t, publisher.reconciliations, "known-unsent work should not need marker reconciliation")
				if !tt.preCapture {
					superseded, err := stores.CodeReviewAssessments.GetByID(ctx, org, assessment)
					require.NoError(t, err, "read retired assessment")
					require.Equal(t, models.CodeReviewAssessmentSuperseded, superseded.Status, "unsent assessment must be durably superseded")
					require.Equal(t, fullAssessmentPolicyDisabledDetail, stringPtrValue(superseded.FailureDetail), "durable reason must explain disablement and prohibit fallback on replay")
				}
				retiredMetadata, err := stores.CodeReviews.GetBySessionID(ctx, org, session)
				require.NoError(t, err, "read retired session metadata")
				require.Equal(t, models.CodeReviewSessionStatusStale, retiredMetadata.Status, "disabled session must leave the active queue")
				require.Equal(t, fullAssessmentPolicyDisabledReason, stringPtrValue(retiredMetadata.FailureReason), "controller replay must preserve the policy-disabled reason")
				schedule, err := db.NewCodeReviewScheduleStore(pool).Get(ctx, org, pr)
				require.NoError(t, err, "read settled scheduler")
				require.Nil(t, schedule.ActiveSessionID, "scheduler must release the obsolete session")
				require.Nil(t, schedule.ActiveAssessmentID, "scheduler must release the obsolete assessment")
				var requestStatus string
				err = pool.QueryRow(ctx, `SELECT status FROM code_review_requests WHERE org_id=$1 AND session_id=$2`, org, session).Scan(&requestStatus)
				require.NoError(t, err, "read retired session join")
				require.Equal(t, "failed", requestStatus, "pre-capture join must reach a durable terminal state")
				return
			}
			if tt.retired {
				_, err = pool.Exec(ctx, `UPDATE code_review_session_metadata SET status='running' WHERE org_id=$1 AND id=$2`, org, metadata)
				require.NoError(t, err, "start with active metadata to exercise the full terminal hook")
				payload, marshalErr := json.Marshal(job)
				require.NoError(t, marshalErr, "encode full review controller job")
				err = newRunCodeReviewHandler(stores, services, zerolog.Nop())(handlerCtx, "run_code_review", payload)
				var fatal *FatalError
				require.ErrorAs(t, err, &fatal, "definitive rejection should immediately invoke the worker terminal path")
				jobctx.RunDeadLetterHooks(context.WithoutCancel(handlerCtx), err)
				currentMetadata, metadataErr := stores.CodeReviews.GetBySessionID(ctx, org, session)
				require.NoError(t, metadataErr, "read metadata after full review terminal hook")
				require.Equal(t, models.CodeReviewSessionStatusFailed, currentMetadata.Status, "terminal hook must fail the running review metadata")
				terminalAssessment, assessmentErr := stores.CodeReviewAssessments.GetByID(ctx, org, assessment)
				require.NoError(t, assessmentErr, "read assessment before the recovery sweeper")
				require.Equal(t, models.CodeReviewAssessmentFailed, terminalAssessment.Status, "full terminal hook must retire the rejected assessment without relying on a sweep")
				terminalSchedule, scheduleErr := db.NewCodeReviewScheduleStore(pool).Get(ctx, org, pr)
				require.NoError(t, scheduleErr, "read scheduler before the recovery sweeper")
				require.Nil(t, terminalSchedule.ActiveAssessmentID, "full terminal hook must release the scheduler reservation")

			} else {
				var recovered bool
				recovered, err = recoverStagedFullAssessment(handlerCtx, stores, services, job)
				require.True(t, recovered, "staged publication must take the early recovery path")
			}
			if tt.fileFailure {
				var retryable *RetryableError
				require.ErrorAs(t, err, &retryable, "a temporary diff fetch failure must retry instead of publishing without inline comments")
				require.Empty(t, publisher.requests, "no GitHub publication may occur without the required diff")
				return
			}
			if tt.submitErr != nil {
				require.ErrorIs(t, err, tt.submitErr, "original publication failure should reach the controller")
				terminalReason := codeReviewDeadLetterReason(err)
				schedule := db.NewCodeReviewScheduleStore(pool)
				require.NoError(t, schedule.ReconcileTerminalReviews(ctx, org, repo, pr), "reconcile failed controller after publication outcome")
				got, err := stores.CodeReviewAssessments.GetByID(ctx, org, assessment)
				require.NoError(t, err, "read reconciled assessment")
				wantStatus, wantPublication := models.CodeReviewAssessmentPublishing, models.CodeReviewPublicationUncertain
				if tt.retired {
					wantStatus, wantPublication = models.CodeReviewAssessmentFailed, models.CodeReviewPublicationReserved
					require.Equal(t, terminalReason, *got.FailureDetail, "retain the terminal rejection diagnostic")
				}
				require.Equal(t, wantStatus, got.Status, "retire only the definitely rejected assessment")
				require.Equal(t, wantPublication, got.PublicationState, "ambiguous sends must retain their publication fence")
				require.Equal(t, body, *got.RenderedBody, "recovery must preserve the staged review")
				require.Nil(t, got.PublicationReceipt, "rejection must not invent a successful receipt")
				tx, err := pool.Begin(ctx)
				require.NoError(t, err, "begin admission check")
				defer func() { _ = tx.Rollback(ctx) }()
				active, err := db.HasActiveCodeReview(ctx, tx, org, pr, time.Minute)
				require.NoError(t, err, "check replacement admission")
				require.Equal(t, !tt.retired, active, "only a definitive first-attempt rejection should unblock the queued review")
				return
			}
			require.NoError(t, err, "staged publication recovery should complete successfully")
			require.Equal(t, []codereviewsvc.PullRequestFilesRequest{{InstallationID: 1, Repository: repoName, PullNumber: 7}}, publisher.fileRequests, "recovery should restore the missing diff before constructing inline comments")
			require.Equal(t, []codereviewsvc.SubmitReviewRequest{{
				InstallationID: 1, Repository: repoName, PullNumber: 7, HeadSHA: "head", OutputKey: key,
				Decision: codereviewsvc.SubmitReviewDecisionNeedsHumanReview, Body: body, RequirePublicationReceipt: true,
				Comments: []codereviewsvc.SubmitReviewComment{{Path: "file.go", Line: 351, Body: "[P1] Fix this defect", DedupeKey: "stable-key"}},
			}}, publisher.requests, "recovery should retain the exact staged decision and publish the blocking finding at its mapped anchor")
			got, err := stores.CodeReviewAssessments.GetByID(ctx, org, assessment)
			require.NoError(t, err, "load the completed recovered assessment")
			require.Equal(t, models.CodeReviewAssessmentCompleted, got.Status, "recovered assessment should complete")
			require.Equal(t, models.CodeReviewPublicationConfirmed, got.PublicationState, "recovered publication must have a confirmed receipt")
			var commentID *int64
			err = pool.QueryRow(ctx, `SELECT github_comment_id FROM code_review_findings WHERE org_id=$1 AND id=$2`, org, findingID).Scan(&commentID)
			require.NoError(t, err, "load the original finding receipt")
			require.Equal(t, new(int64(123)), commentID, "the reanchored comment receipt should be stored on the original finding")
		})
	}
}

func TestConfirmedFullPublicationRecoversBeforeTerminalAndHeadChecksPostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL for PostgreSQL recovery proof")
	}
	tests := []struct {
		name            string
		overrideApplied bool
		wrongIdentity   bool
		wantErr         bool
	}{
		{name: "confirmed receipt recovers failed metadata after PR head moves"},
		{name: "confirmed receipt preserves an applied override after PR head moves", overrideApplied: true},
		{name: "controller identity mismatch fails closed", overrideApplied: true, wrongIdentity: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := fullRecoveryPostgresPool(t, ctx)
			org, integration, repo, pr, policy, session, metadata, assessment := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
			repoName, key, inputDigest := "test/full-recovery", "full-publication-key", strings.Repeat("a", 64)
			for _, seed := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO organizations(id,name) VALUES($1,'Review Recovery Test')`, []any{org}},
				{`INSERT INTO integrations(id,org_id,provider) VALUES($1,$2,'github')`, []any{integration, org}},
				{`INSERT INTO repositories(id,org_id,integration_id,github_id,full_name,clone_url,installation_id) VALUES($1,$2,$3,1,$4,'https://example.invalid/recovery.git',1)`, []any{repo, org, integration, repoName}},
				{`INSERT INTO sessions(id,org_id,origin,status) VALUES($1,$2,'code_review','idle')`, []any{session, org}},
				{`INSERT INTO pull_requests(id,org_id,github_pr_number,github_pr_url,github_repo,title,head_sha,base_sha) VALUES($1,$2,7,'https://example.invalid/pr/7',$3,'Review recovery','new-head','base')`, []any{pr, org, repoName}},
				{`INSERT INTO code_review_policies(id,org_id,repository_id,version,approval_mode,description_policy,risk_policy,agent_roster,review_instructions,automated_approval_policy,continuation_policy) VALUES($1,$2,NULL,1,'approve_acceptable','{}','{}','{}','','','{}')`, []any{policy, org}},
				{`INSERT INTO code_review_session_metadata(id,org_id,session_id,repository_id,pull_request_id,policy_id,base_sha,head_sha,trigger_source,status,review_output_key,additions,deletions,failure_reason) VALUES($1,$2,$3,$4,$5,$6,'base','old-head','slash_command','failed',$7,17,4,'worker retry exhausted')`, []any{metadata, org, session, repo, pr, policy, key}},
			} {
				_, err := pool.Exec(ctx, seed.sql, seed.args...)
				require.NoError(t, err, "seed recovery parent row")
			}
			reviewID := int64(9876)
			reviewURL := "https://example.invalid/review/9876"
			receipt, err := fullAssessmentPublicationReceipt(assessment, inputDigest, "old-head", &reviewID, &reviewURL, nil, nil)
			require.NoError(t, err, "build immutable confirmed publication receipt")
			outcome := json.RawMessage(`{"coverage_complete":false,"description_assessments":[]}`)
			if tt.overrideApplied {
				outcome, err = fullAssessmentOutcome(nil, models.CodeReviewDecisionEvaluation{
					OverriddenSizeLimits: []models.CodeReviewRiskReason{{Code: models.CodeReviewRiskReasonAdditionsLimitExceeded, Actual: 17, Limit: 10}},
				}, false)
				require.NoError(t, err, "encode the applied override with the staged review outcome")
			}
			body := "Published review for old-head"
			_, err = pool.Exec(ctx, `INSERT INTO code_review_revision_assessments(id,org_id,repository_id,repository_full_name,pull_request_id,metadata_id,session_id,policy_id,generation,base_sha,base_ref,head_sha,input_version,code_digest,contract_digest,intent_digest,visual_digest,request_digest,gate_digest,input_digest,input_manifest,review_scope,route_reason,coverage_complete,status,result_origin,decision,acceptable,risk_reason_details,structured_outcome,rendered_body,publication_key,publication_state,publication_receipt,github_review_id,github_review_url,submitted_commit_sha) VALUES($1,$2,$3,$4,$5,$6,$7,$8,1,'base','main','old-head',2,'code','contract','intent','visual','request','gate',$9,'{}','full','initial_full',false,'publishing','executed','blocked',false,'[]',$10,$11,$12,'confirmed',$13,$14,$15,'old-head')`, assessment, org, repo, repoName, pr, metadata, session, policy, inputDigest, outcome, body, key, receipt, reviewID, reviewURL)
			require.NoError(t, err, "seed staged full assessment with confirmed receipt")
			_, err = pool.Exec(ctx, `INSERT INTO code_review_pr_state(org_id,repository_id,pull_request_id,head_sha,base_sha,base_ref,active_session_id,active_assessment_id,state) VALUES($1,$2,$3,'new-head','base','main',$4,$5,'running')`, org, repo, pr, session, assessment)
			require.NoError(t, err, "seed scheduler active assessment on moved PR head")

			capture := &fixedRecheckCapture{}
			publisher := &fakeRecheckPublisher{}
			stores := &Stores{CodeReviews: db.NewCodeReviewStore(pool), CodeReviewAssessments: db.NewCodeReviewAssessmentStore(pool), ThreadSendTx: pool}
			services := &Services{CodeReviewInputCapture: capture, CodeReviews: publisher}
			job := runCodeReviewPayload{OrgID: org, SessionID: session, MetadataID: metadata, RepositoryID: repo, PullRequestID: pr, PolicyID: policy, PolicyVersion: 1, HeadSHA: "old-head", OutputKey: key}
			if tt.wrongIdentity {
				job.OutputKey = "wrong-publication-key"
			}
			payload, err := json.Marshal(job)
			require.NoError(t, err, "encode original full review job")
			err = newRunCodeReviewHandler(stores, services, zerolog.Nop())(ctx, "run_code_review", payload)
			if tt.wantErr {
				require.ErrorIs(t, err, db.ErrCodeReviewAssessmentState, "mismatched controller identity must fail closed")
			} else {
				require.NoError(t, err, "confirmed publication must recover before terminal metadata and changed-head exits")
			}
			require.Equal(t, 0, capture.calls, "confirmed publication recovery must not recapture current PR inputs")
			require.Empty(t, publisher.requests, "confirmed publication recovery must not resend a GitHub review")
			require.Empty(t, publisher.reconciliations, "confirmed receipt must not require network reconciliation")
			var status, decision, finalBody, failureReason string
			var additions, deletions int
			var storedReviewID *int64
			var overrideApplied bool
			err = pool.QueryRow(ctx, `SELECT status,COALESCE(decision,''),COALESCE(final_review_body,''),COALESCE(failure_reason,''),additions,deletions,github_review_id,size_limit_override_applied FROM code_review_session_metadata WHERE org_id=$1 AND session_id=$2`, org, session).Scan(&status, &decision, &finalBody, &failureReason, &additions, &deletions, &storedReviewID, &overrideApplied)
			require.NoError(t, err, "load legacy metadata after recovery")
			got, err := stores.CodeReviewAssessments.GetByID(ctx, org, assessment)
			require.NoError(t, err, "load assessment after recovery")
			var currentID, activeID *uuid.UUID
			var scheduleState string
			err = pool.QueryRow(ctx, `SELECT state,current_assessment_id,active_assessment_id FROM code_review_pr_state WHERE org_id=$1 AND pull_request_id=$2`, org, pr).Scan(&scheduleState, &currentID, &activeID)
			require.NoError(t, err, "load settled scheduler state")
			if tt.wantErr {
				require.Equal(t, "failed", status, "identity mismatch must leave terminal metadata unchanged")
				require.False(t, overrideApplied, "identity mismatch must not record an applied override")
				require.Equal(t, models.CodeReviewAssessmentPublishing, got.Status, "identity mismatch must retain staged assessment")
				require.Equal(t, &assessment, activeID, "identity mismatch must not settle scheduler")
				return
			}
			require.Equal(t, "completed", status, "legacy metadata should recover to completed")
			require.Equal(t, "blocked", decision, "staged decision should be preserved")
			require.Equal(t, body, finalBody, "staged review body should be preserved")
			require.Empty(t, failureReason, "terminal failure should be cleared after successful recovery")
			require.Equal(t, 17, additions, "stored additions should not be replaced by current PR changes")
			require.Equal(t, 4, deletions, "stored deletions should not be replaced by current PR changes")
			require.Equal(t, &reviewID, storedReviewID, "confirmed GitHub receipt should remain on legacy metadata")
			require.Equal(t, tt.overrideApplied, overrideApplied, "recovery should record the staged override even after the head moves")
			require.Equal(t, models.CodeReviewAssessmentCompleted, got.Status, "assessment should complete from staged outcome")
			require.Equal(t, models.CodeReviewPublicationConfirmed, got.PublicationState, "assessment receipt should remain confirmed")
			require.JSONEq(t, string(receipt), string(got.PublicationReceipt), "publication receipt must not be rewritten")
			require.JSONEq(t, string(outcome), string(got.StructuredOutcome), "structured outcome must remain staged")
			require.Nil(t, activeID, "scheduler active assessment should settle")
			require.Equal(t, &assessment, currentID, "scheduler current assessment should advance to recovered result")
			require.Equal(t, "idle", scheduleState, "moved PR head must not be marked covered")
		})
	}
}

func fullRecoveryPostgresPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	return fullRecoveryPostgresPoolWithMaxConns(t, ctx, 0)
}

func fullRecoveryPostgresPoolWithMaxConns(t *testing.T, ctx context.Context, maxConns int32) *pgxpool.Pool {
	t.Helper()
	return testpostgres.NewPool(t, ctx, "../../migrations", maxConns)
}

func TestVerifiedReviewReceiptPersistsBeforeInlineLinkRetryPostgres(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		retryID  int64
		retryErr error
		wantLink *int64
	}{
		{name: "links comments if the bounded retry succeeds", retryID: 77, wantLink: new(int64(123))},
		{name: "preserves receipt if GitHub still throttles inline lookup", retryErr: errors.New("rate limit")},
		{name: "rejects metadata from a different receipt", retryID: 78},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			finding := models.CodeReviewFinding{
				OrgID: f.job.OrgID, SessionID: f.job.SessionID, Path: new("file.go"), StartLine: new(351),
				Severity: models.CodeReviewFindingSeverityHigh, Confidence: models.CodeReviewFindingConfidenceHigh,
				DedupeKey: "finding", Summary: "Selected finding", Body: "Original inline finding", SelectedForInline: true,
			}
			require.NoError(t, f.stores.CodeReviews.CreateFinding(ctx, &finding), "seed a selected original inline finding")
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load the unpublished review")
			require.Nil(t, metadata.GitHubReviewID, "start without a previously saved provider receipt")

			var sentReq codereviewsvc.SubmitReviewRequest
			provider := &verifiedInlineLinkPublisher{
				lookup: func(lookupCtx context.Context, lookup codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
					persisted, err := f.stores.CodeReviews.GetBySessionID(lookupCtx, f.job.OrgID, f.job.SessionID)
					require.NoError(t, err, "observe committed review metadata before inline retry")
					require.Equal(t, new(int64(77)), persisted.GitHubReviewID, "commit the verified receipt before retrying inline metadata")
					expected := sentReq
					expected.ExpectedReviewID = 77
					require.Equal(t, expected, lookup, "retry the same immutable review and target only its saved provider ID")
					result := codereviewsvc.SubmitReviewResult{ID: tt.retryID, FormalApprovalID: new(int64(77))}
					result.Comments = []codereviewsvc.SubmitReviewPostedComment{{ID: 123, Path: "file.go", Line: 351, DedupeKey: finding.DedupeKey}}
					return result, tt.retryErr == nil, tt.retryErr
				},
			}
			files := []codereviewsvc.PullRequestFile{{Filename: "file.go", Patch: "@@ -351 +351 @@\n-old\n+new", Additions: 1, Deletions: 1}}
			review, sent, err := submitCodeReviewToGitHubWithOptions(f.ctx(), f.stores, &Services{CodeReviews: provider}, f.job, metadata,
				models.CodeReviewDecisionApproved, "Published review", files,
				func(_ context.Context, _ db.DBTX, req codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
					sentReq = req
					require.Len(t, req.Comments, 1, "the original receipt recovery had an inline finding")
					return codereviewsvc.SubmitReviewResult{ID: 77, URL: "https://example.invalid/review/77", FormalApprovalID: new(int64(77)), InlineCommentsPending: true}, true, nil
				}, true)
			require.NoError(t, err, "inline metadata failures do not invalidate the publication")
			require.False(t, sent, "recovery must not submit a new review")
			require.Equal(t, new(int64(77)), review.FormalApprovalID, "preserve the confirmed formal approval")
			require.Equal(t, 1, provider.lookups, "perform exactly one read-only retry")
			require.Empty(t, provider.requests, "no provider SubmitReview call should occur")
			findings, err := f.stores.CodeReviews.ListFindings(ctx, f.job.OrgID, f.job.SessionID, true)
			require.NoError(t, err, "read the stored inline link")
			require.Equal(t, tt.wantLink, findings[0].GitHubCommentID, "record only links from the same verified review identity")
		})
	}
}

type verifiedInlineLinkPublisher struct {
	inlineRecoveryPublisher
	lookup  func(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error)
	lookups int
}

func (p *verifiedInlineLinkPublisher) ReconcileAssessmentPublication(ctx context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	p.lookups++
	return p.lookup(ctx, request)
}
