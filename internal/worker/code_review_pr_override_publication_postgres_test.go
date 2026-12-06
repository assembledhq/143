package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestUncapturedPROverridePublicationPostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to verify uncaptured review publication")
	}
	pool := fullRecoveryPostgresPool(t, context.Background())
	reviews := db.NewCodeReviewStore(pool)
	tests := []struct {
		name         string
		restored     bool
		policyAllows bool
		receipt      bool
		replace      bool
		publish      bool
		ordinary     bool
	}{
		{name: "effective grant sends", policyAllows: true, publish: true},
		{name: "restore blocks an already prepared result", policyAllows: true, restored: true},
		{name: "current policy withdraws permission and queues a replacement", replace: true},
		{name: "receipt survives restore", policyAllows: true, restored: true, receipt: true},
		{name: "superseded ordinary review cannot send", restored: true, ordinary: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := seedUncapturedPublicationReview(t, pool, tt.policyAllows, !tt.restored)
			f.stores.CodeReviews = reviews
			ctx := f.ctx()
			if tt.ordinary {
				f.job.RequestContext = nil
			}
			queued, err := reviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "keep the worker snapshot from before the restore")
			if tt.restored {
				_, err = reviews.MarkActiveReviewStale(ctx, f.job.OrgID, f.job.SessionID, "size limit override restored")
				require.NoError(t, err, "reflect the committed restore's review revocation")
			}
			if tt.receipt {
				_, err = reviews.RecordGitHubReview(ctx, f.job.OrgID, f.job.SessionID, 42, "https://example.invalid/review/42", "already published")
				require.NoError(t, err, "retain the provider receipt after release of the publication lock")
			}
			publisher := &inlineRecoveryPublisher{}
			lifecycle := &uncapturedPROverrideReplacement{}
			services := &Services{CodeReviews: publisher, CodeReviewLifecycle: lifecycle}
			submission, sent, err := submitFullReviewWithAssessment(ctx, f.stores, services, f.job, queued, nil, models.CodeReviewDecisionApproved, "computed under the PR override", nil)
			if tt.publish || tt.receipt {
				require.NoError(t, err, "allow a current grant or return an already-recorded receipt")
			} else {
				require.ErrorIs(t, err, errCodeReviewPublicationSuperseded, "retire the obsolete override publication")
			}
			require.Equal(t, tt.publish, sent, "only a current permitted grant can authorize a provider submission")
			require.Equal(t, tt.replace, lifecycle.request != nil, "only active revoked policy needs replacement handoff")
			if tt.replace {
				require.Equal(t, f.job.SessionID, lifecycle.request.PriorSessionID, "queue replacement for the exact obsolete attempt")
				current, err := reviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
				require.NoError(t, err, "load metadata after the replacement")
				require.Equal(t, models.CodeReviewSessionStatusStale, current.Status, "finish the old active review after durable handoff")
			}
			if tt.publish {
				require.Len(t, publisher.requests, 1, "send the permitted outcome once")
			} else {
				require.Empty(t, publisher.requests, "never resend a restored, forbidden, or confirmed outcome")
			}
			if tt.receipt {
				require.Equal(t, new(int64(42)), submission.GitHubReviewID, "return the original provider receipt")
			}
		})
	}
}

func seedUncapturedPublicationReview(t *testing.T, pool *pgxpool.Pool, policyAllows, granted bool) strandedReviewFixture {
	t.Helper()
	f := seedStrandedReview(t, pool, "running")
	f.job.RequestContext = &codereviewsvc.ReviewRequestContext{PRSizeLimitOverride: true}
	ctx := f.ctx()
	_, err := pool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
	require.NoError(t, err, "exercise full publication without assessment capture")
	_, err = pool.Exec(ctx, `UPDATE code_review_policies SET risk_policy=jsonb_build_object('allow_size_limit_override',$2::boolean) WHERE org_id=$1`, f.job.OrgID, policyAllows)
	require.NoError(t, err, "apply the current organization override policy")
	_, err = pool.Exec(ctx, `INSERT INTO code_review_pr_size_limit_overrides(org_id,pull_request_id,size_limits_overridden,size_limit_override_version) VALUES($1,$2,$3,1)`, f.job.OrgID, f.job.PullRequestID, granted)
	require.NoError(t, err, "establish the current PR grant")
	return f
}

func TestUncapturedPublicationRestoreReconcilesLostResponsePostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to verify uncaptured publication recovery")
	}
	pool := fullRecoveryPostgresPool(t, context.Background())
	f := seedUncapturedPublicationReview(t, pool, true, true)
	ctx := f.ctx()
	reviews := f.stores.CodeReviews
	metadata, err := reviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
	require.NoError(t, err, "load the active uncaptured review")
	publisher := &uncapturedPublicationTestPublisher{}
	services := &Services{CodeReviews: publisher}
	responseLost := errors.New("provider accepted the review and the response was lost")
	publisher.submit = func(sendCtx context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
		saved, err := loadUncapturedPublicationIntent(sendCtx, reviews, f.job)
		require.NoError(t, err, "publication intent must be committed before invoking the provider")
		require.NotNil(t, saved, "persist a publication intent before sending")
		require.Equal(t, request, saved.Request, "persist the exact output, decision and marker")
		return codereviewsvc.SubmitReviewResult{}, responseLost
	}
	completion := db.CompleteCodeReviewParams{SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionApproved, Acceptable: true, SizeLimitOverrideApplied: true}
	_, _, err = submitFullReviewWithAssessment(ctx, f.stores, services, f.job, metadata, nil, models.CodeReviewDecisionApproved, "original review", nil, completion)
	require.ErrorIs(t, err, responseLost, "retain the unresolved intent when the response is lost")
	err = db.NewCodeReviewScheduleStore(pool).WithLockedPRPublication(ctx, f.job.OrgID, f.job.RepositoryID, f.job.PullRequestID, func(tx pgx.Tx, state *models.CodeReviewPRState) error {
		state.SizeLimitsOverridden = false
		state.Generation++
		state.SizeLimitOverrideVersion++
		return db.RevokeScheduledCodeReviews(ctx, tx, f.job.OrgID, f.job.PullRequestID, "", nil, state)
	})
	require.NoError(t, err, "restore the size guard and supersede the uncaptured review")
	payload, err := json.Marshal(f.job)
	require.NoError(t, err, "encode the original controller payload")
	root := newRunCodeReviewHandler(f.stores, services, zerolog.Nop())
	require.ErrorIs(t, root(ctx, "", payload), errUncapturedPublicationPending, "a temporarily invisible receipt keeps read-only recovery pending")
	require.Len(t, publisher.requests, 1, "revocation forbids all further sends")
	require.Equal(t, publisher.requests, publisher.lookups, "reconcile the original immutable request")

	_, err = pool.Exec(ctx, `UPDATE jobs SET status='dead_letter',updated_at=now()-interval '2 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
	require.NoError(t, err, "exhaust the original controller before the provider receipt is visible")
	scheduler := db.NewCodeReviewScheduleStore(pool)
	require.NoError(t, scheduler.RepairMissingWakes(ctx), "restore receipt reconciliation after job exhaustion")
	require.NoError(t, scheduler.RepairMissingWakes(ctx), "deduplicate repaired controllers")
	err = pool.QueryRow(ctx, `SELECT payload FROM jobs WHERE org_id=$1 AND job_type='run_code_review' AND status='pending'`, f.job.OrgID).Scan(&payload)
	require.NoError(t, err, "load the recovered controller's exact publication identity")

	publisher.receipt = codereviewsvc.SubmitReviewResult{ID: 77, URL: "https://example.invalid/review/77", Body: "original review", SubmittedCommitSHA: f.job.HeadSHA, ReviewState: "APPROVED", FormalApprovalID: new(int64(77))}
	require.NoError(t, root(ctx, "", payload), "reconcile before acknowledging the stale job")
	current, err := reviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
	require.NoError(t, err, "load the recovered receipt")
	require.Equal(t, models.CodeReviewSessionStatusStale, current.Status, "receipt recovery preserves revocation")
	require.Equal(t, new(int64(77)), current.GitHubReviewID, "persist the accepted provider receipt")
	_, err = reviews.GetUncapturedPublicationIntent(ctx, f.job.OrgID, f.job.SessionID)
	require.ErrorIs(t, err, pgx.ErrNoRows, "clear the pending intent atomically with its receipt")
	require.Len(t, publisher.requests, 1, "recovered publication does not resend")
}

func TestUncapturedPublicationCompletesExactOutcomePostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to verify receipt and outcome recovery")
	}
	pool := fullRecoveryPostgresPool(t, context.Background())
	tests := []struct {
		name          string
		rejected      bool
		notStarted    bool
		legacyReceipt bool
	}{
		{name: "ambiguous send recovers original completion"},
		{name: "definitive first rejection releases intent", rejected: true},
		{name: "pre-write failure releases intent for a new send", notStarted: true},
		{name: "legacy worker receipt releases the marker guard", legacyReceipt: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := seedUncapturedPublicationReview(t, pool, true, true)
			ctx := f.ctx()
			f.job.ExistingGitHubReviewID = new(int64(39))
			metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "load the uncaptured review")
			submitErr := errors.New("response lost")
			if tt.rejected {
				submitErr = codereviewsvc.ErrReviewPublicationRejected
			}
			if tt.notStarted {
				submitErr = codereviewsvc.ErrReviewPublicationNotStarted
			}
			publisher := &uncapturedPublicationTestPublisher{submit: func(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
				return codereviewsvc.SubmitReviewResult{}, submitErr
			}}
			services := &Services{CodeReviews: publisher}
			completion := db.CompleteCodeReviewParams{SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionApproved, Acceptable: true, SizeLimitOverrideApplied: true}
			_, _, err = submitFullReviewWithAssessment(ctx, f.stores, services, f.job, metadata, nil, completion.Decision, "original approved body", nil, completion)
			require.ErrorIs(t, err, submitErr, "preserve the provider error")
			err = guardReviewSummaryEdit(ctx, f.stores.CodeReviews, f.job.OrgID, f.job.PullRequestID, uuid.Nil, 39)
			if tt.rejected || tt.notStarted {
				require.NoError(t, err, "a definitive initial failure leaves the summary available")
				_, err = f.stores.CodeReviews.GetUncapturedPublicationIntent(ctx, f.job.OrgID, f.job.SessionID)
				require.ErrorIs(t, err, pgx.ErrNoRows, "release the intent only when the send could not publish")
				if tt.notStarted {
					publisher.submit = func(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
						return codereviewsvc.SubmitReviewResult{ID: 39, URL: "https://example.invalid/review/39"}, nil
					}
					submission, sent, err := submitFullReviewWithAssessment(ctx, f.stores, services, f.job, metadata, nil, completion.Decision, "retry after preflight restored", nil, completion)
					require.NoError(t, err, "retry crosses the network once preflight succeeds")
					require.True(t, sent && submission.Completed, "retry records a complete review")
					require.Empty(t, publisher.lookups, "definite pre-write failure needs no receipt lookup")
				}
				return
			}
			require.ErrorIs(t, err, errUncapturedPublicationPending, "prevent a different review from erasing the unresolved provider marker")
			if tt.legacyReceipt {
				_, err := f.stores.CodeReviews.RecordGitHubReview(ctx, f.job.OrgID, f.job.SessionID, 39, "https://example.invalid/review/39", "original approved body")
				require.NoError(t, err, "simulate a worker that stores the receipt without removing the intent")
				require.NoError(t, guardReviewSummaryEdit(ctx, f.stores.CodeReviews, f.job.OrgID, f.job.PullRequestID, uuid.Nil, 39), "the durable receipt releases the guard despite the legacy intent row")
				_, err = f.stores.CodeReviews.GetUncapturedPublicationIntent(ctx, f.job.OrgID, f.job.SessionID)
				require.NoError(t, err, "the guard does not mutate the pending intent row")
				return
			}
			publisher.receipt = codereviewsvc.SubmitReviewResult{ID: 39, URL: "https://example.invalid/review/39", FormalApprovalID: new(int64(40))}
			completion.Decision, completion.Acceptable, completion.SizeLimitOverrideApplied = models.CodeReviewDecisionBlocked, false, false
			submission, sent, err := submitFullReviewWithAssessment(ctx, f.stores, services, f.job, metadata, nil, completion.Decision, "recomputed blocked body", nil, completion)
			require.NoError(t, err, "complete from the original accepted provider outcome")
			require.False(t, sent, "reconcile without issuing a second send")
			require.True(t, submission.Completed, "commit the original completion with its receipt")
			updated, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
			require.NoError(t, err, "read the exact original completion")
			require.Equal(t, models.CodeReviewSessionStatusCompleted, updated.Status, "finalize the active review")
			require.Equal(t, new(models.CodeReviewDecisionApproved), updated.Decision, "retain the sent decision")
			require.Equal(t, new(true), updated.Acceptable, "retain the sent acceptability")
			var applied bool
			err = pool.QueryRow(ctx, `SELECT size_limit_override_applied FROM code_review_session_metadata WHERE org_id=$1 AND session_id=$2`, f.job.OrgID, f.job.SessionID).Scan(&applied)
			require.NoError(t, err, "read the original evaluation's override telemetry")
			require.True(t, applied, "retain the applied override")
			require.Equal(t, new("original approved body"), updated.FinalReviewBody, "retain the sent body")
		})
	}
}

func TestUncapturedPublicationSerializesPolicyRevocationPostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to verify policy and publication locking")
	}
	pool := fullRecoveryPostgresPool(t, context.Background())
	f := seedUncapturedPublicationReview(t, pool, true, true)
	ctx, cancel := context.WithTimeout(f.ctx(), 10*time.Second)
	defer cancel()
	metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
	require.NoError(t, err, "load the active uncaptured review")
	sending, release := make(chan struct{}), make(chan struct{})
	publisher := &uncapturedPublicationTestPublisher{submit: func(ctx context.Context, _ codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
		close(sending)
		select {
		case <-release:
			return codereviewsvc.SubmitReviewResult{ID: 88, URL: "https://example.invalid/review/88"}, nil
		case <-ctx.Done():
			return codereviewsvc.SubmitReviewResult{}, ctx.Err()
		}
	}}
	done := make(chan error, 1)
	go func() {
		_, _, err := submitFullReviewWithAssessment(ctx, f.stores, &Services{CodeReviews: publisher}, f.job, metadata, nil, models.CodeReviewDecisionApproved, "policy allows this review", nil)
		done <- err
	}()
	select {
	case <-sending:
	case err := <-done:
		t.Fatalf("publisher did not reach the provider: %v", err)
	case <-ctx.Done():
		t.Fatalf("wait for publication: %v", ctx.Err())
	}
	var acquired bool
	err = pool.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, "code_review_policy:"+f.job.OrgID.String()).Scan(&acquired)
	require.NoError(t, err, "probe the exclusive policy writer lock during the provider call")
	require.False(t, acquired, "policy revocation cannot commit while the authorized send is in flight")
	config := models.DefaultCodeReviewPolicyConfig()
	policyDone := make(chan error, 1)
	go func() {
		_, err := f.stores.CodeReviews.SavePolicy(ctx, f.job.OrgID, config, nil)
		policyDone <- err
	}()
	close(release)
	require.NoError(t, <-done, "finish the send that preceded policy revocation")
	require.NoError(t, <-policyDone, "the policy writer proceeds when publication finishes")
	current, err := f.stores.CodeReviews.ResolvePolicy(ctx, f.job.OrgID)
	require.NoError(t, err, "load the new policy")
	require.False(t, current.Config.RiskPolicy.AllowSizeLimitOverride, "the organization revoked permission")
}

func TestExpiredSummaryIntentRoutesLaterPublicationToSeparateReviewPostgres(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to verify the separate publication target")
	}
	pool := fullRecoveryPostgresPool(t, context.Background())
	f := seedUncapturedPublicationReview(t, pool, true, true)
	ctx := f.ctx()
	reviews := f.stores.CodeReviews
	priorReviewID := int64(39)
	oldRequest := uncapturedPublicationIntent{Request: codereviewsvc.SubmitReviewRequest{ExistingReviewID: priorReviewID, OutputKey: f.job.OutputKey, HeadSHA: f.job.HeadSHA}}
	raw, err := json.Marshal(oldRequest)
	require.NoError(t, err, "encode the provider target of the uncertain summary edit")
	require.NoError(t, reviews.RecordUncapturedPublicationIntent(ctx, f.job.OrgID, f.job.SessionID, raw), "leave the older summary edit unresolved")
	_, err = reviews.MarkActiveReviewStale(ctx, f.job.OrgID, f.job.SessionID, "size limits restored")
	require.NoError(t, err, "supersede the earlier attempt without clearing its receipt intent")

	// A separate later full review targets the same PR and prior GitHub summary.
	job := f.job
	job.SessionID, job.MetadataID, job.OutputKey = uuid.New(), uuid.New(), "later-review"
	job.RequestContext = nil
	job.ExistingGitHubReviewID = &priorReviewID
	job.PreviousReviewBody = new("Previous review findings.")
	_, err = pool.Exec(ctx, `INSERT INTO sessions(id,org_id,repository_id,origin,status) VALUES($1,$2,$3,'code_review','running')`, job.SessionID, job.OrgID, job.RepositoryID)
	require.NoError(t, err, "create a later review session")
	_, err = pool.Exec(ctx, `INSERT INTO code_review_session_metadata(id,org_id,session_id,repository_id,pull_request_id,policy_id,base_sha,head_sha,trigger_source,status,phase,review_output_key)
 VALUES($1,$2,$3,$4,$5,$6,'base','head','slash_command','running','publishing',$7)`, job.MetadataID, job.OrgID, job.SessionID, job.RepositoryID, job.PullRequestID, job.PolicyID, job.OutputKey)
	require.NoError(t, err, "admit a later, independent review of the same pull request")
	metadata, err := reviews.GetBySessionID(ctx, job.OrgID, job.SessionID)
	require.NoError(t, err, "load later review metadata")

	publisher := &inlineRecoveryPublisher{submitErr: errors.New("new review response was lost")}
	services := &Services{CodeReviews: publisher}
	_, _, err = submitFullReviewWithAssessment(ctx, f.stores, services, job, metadata, nil, models.CodeReviewDecisionApproved, "New review findings.", nil)
	require.ErrorIs(t, err, errUncapturedPublicationPending, "wait while the older summary can still resolve normally")
	require.Empty(t, publisher.requests, "the newer review must not overwrite a live receipt marker")
	_, err = pool.Exec(ctx, `UPDATE code_review_uncaptured_publications SET created_at=now()-interval '3 hours' WHERE org_id=$1 AND session_id=$2`, f.job.OrgID, f.job.SessionID)
	require.NoError(t, err, "expire automatic recovery without removing the original intent")

	check := codereviewsvc.SubmitReviewRequest{ExistingReviewID: priorReviewID, OutputKey: "earlier-uncertain"}
	err = reviews.RunWithGitHubPublicationLock(ctx, job.OrgID, job.PullRequestID, func(lockCtx context.Context, lockDB db.DBTX) error {
		return routeReviewSummaryPublication(lockCtx, db.NewCodeReviewStore(lockDB), reviews, job.OrgID, job.PullRequestID, job.SessionID, metadata.CreatedAt, true, false, &check)
	})
	require.ErrorIs(t, err, errUncapturedPublicationPending, "expiry cannot change the existing target of an already attempted edit")
	require.Equal(t, priorReviewID, check.ExistingReviewID, "respect the uncertain attempt's exact original target")

	_, _, err = submitFullReviewWithAssessment(ctx, f.stores, services, job, metadata, nil, models.CodeReviewDecisionApproved, "New review findings.", nil)
	require.ErrorIs(t, err, publisher.submitErr, "the later authorized attempt creates its own formal review")
	require.Len(t, publisher.requests, 1, "exactly one attempt reached GitHub")
	require.Zero(t, publisher.requests[0].ExistingReviewID, "separate review must create instead of overwriting the protected summary")
	require.True(t, publisher.requests[0].IncludePreviousReviewHistory, "detached review carries the previous review context")
	foreignTarget, err := reviews.GetReviewSummaryPublicationTarget(ctx, uuid.New(), job.PullRequestID, job.SessionID, job.OutputKey, priorReviewID)
	require.NoError(t, err, "read under a different organization")
	require.Equal(t, db.CodeReviewPublicationTarget{}, foreignTarget, "another organization cannot observe the mapping or guarded intent")
	_, err = reviews.GetUncapturedPublicationIntent(ctx, job.OrgID, job.SessionID)
	require.ErrorIs(t, err, pgx.ErrNoRows, "ordinary review attempts keep the marker-based retry path")
	require.ErrorIs(t, guardReviewSummaryEdit(ctx, reviews, job.OrgID, job.PullRequestID, uuid.Nil, priorReviewID), errUncapturedPublicationPending, "age never unprotects the earlier provider marker")

	require.NoError(t, reviews.ClearUncapturedPublicationIntent(ctx, f.job.OrgID, f.job.SessionID), "simulate late reconciliation clearing the older intent")
	// Captured read-only reconciliation restores the same target held by the
	// attempted request, independent of the previous summary's current state.
	check.OutputKey = job.OutputKey
	err = reviews.RunWithGitHubPublicationLock(ctx, job.OrgID, job.PullRequestID, func(lockCtx context.Context, lockDB db.DBTX) error {
		return routeReviewSummaryPublication(lockCtx, db.NewCodeReviewStore(lockDB), reviews, job.OrgID, job.PullRequestID, job.SessionID, metadata.CreatedAt, false, false, &check)
	})
	require.NoError(t, err, "load a detached target during read-only reconciliation")
	require.Zero(t, check.ExistingReviewID, "read-only reconciliation must look for the detached review")
	publisher.submitErr = nil
	submission, sent, err := submitFullReviewWithAssessment(ctx, f.stores, services, job, metadata, nil, models.CodeReviewDecisionApproved, "New review findings.", nil)
	require.NoError(t, err, "retry with the same marker-based provider request")
	require.True(t, sent, "ordinary ambiguous publication continues through its provider marker path")
	require.Equal(t, new(int64(77)), submission.GitHubReviewID, "the new receipt has its own provider review ID")
	require.Equal(t, []codereviewsvc.SubmitReviewRequest{publisher.requests[0], publisher.requests[0]}, publisher.requests, "retry retains the separately routed request after the earlier intent resolves")
}

type uncapturedPublicationTestPublisher struct {
	inlineRecoveryPublisher
	submit  func(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error)
	lookups []codereviewsvc.SubmitReviewRequest
	receipt codereviewsvc.SubmitReviewResult
}

func (p *uncapturedPublicationTestPublisher) SubmitReview(ctx context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
	p.requests = append(p.requests, request)
	return p.submit(ctx, request)
}

func (p *uncapturedPublicationTestPublisher) ReconcileAssessmentPublication(_ context.Context, request codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, bool, error) {
	p.lookups = append(p.lookups, request)
	return p.receipt, p.receipt.ID != 0, nil
}

type uncapturedPROverrideReplacement struct {
	codeReviewLifecycle
	request *codereviewsvc.ReviewChangedInput
}

func (l *uncapturedPROverrideReplacement) QueueCapturedIdentityReplacement(_ context.Context, input codereviewsvc.ReviewChangedInput) (codereviewsvc.ReviewRequestedResult, error) {
	l.request = &input
	return codereviewsvc.ReviewRequestedResult{Processed: true, Deferred: true}, nil
}
