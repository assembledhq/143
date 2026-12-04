package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestLegacyPublicationWithOneWorkerConnectionPostgres(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	workerPool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 1)
	require.Equal(t, int32(1), workerPool.Config().MaxConns, "limit the data pool to one connection as supported by worker configuration")
	f := seedStrandedReview(t, workerPool, "idle")
	_, err := workerPool.Exec(ctx, `DELETE FROM code_review_revision_assessments WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.assessment)
	require.NoError(t, err, "seed a legacy review with no assessment")
	_, err = workerPool.Exec(ctx, `UPDATE jobs SET lease_expires_at=now()+interval '5 minutes' WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
	require.NoError(t, err, "give the legacy controller a live lease")
	metadata, err := f.stores.CodeReviews.GetBySessionID(ctx, f.job.OrgID, f.job.SessionID)
	require.NoError(t, err, "load the admitted legacy review")

	controlPool, err := pgxpool.NewWithConfig(ctx, workerPool.Config())
	require.NoError(t, err, "open an independent one-connection pool in the same test database")
	t.Cleanup(controlPool.Close)
	f.stores.LegacyCodeReviewCheckpoints = db.NewCodeReviewStore(controlPool)

	completion := db.CompleteCodeReviewParams{
		SessionID: f.job.SessionID, Decision: models.CodeReviewDecisionNeedsHumanReview,
		FinalReviewBody: "Review needs a human decision.",
	}
	providerFailure := errors.New("synthetic provider response lost")
	provider := &legacyReceiptPublisher{}
	provider.submitErr = providerFailure
	publicationCtx, cancel := context.WithTimeout(f.ctx(), 5*time.Second)
	defer cancel()
	provider.cancelSubmit = func() {
		var raw []byte
		require.NoError(t, controlPool.QueryRow(publicationCtx, `SELECT payload FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&raw),
			"another connection should see the durable publication checkpoint before the provider send")
		var job runCodeReviewPayload
		require.NoError(t, json.Unmarshal(raw, &job), "decode the checkpoint on the independent connection")
		require.NotNil(t, job.LegacyPublication, "stage the original review before the provider send")
		require.Equal(t, provider.requests[0], job.LegacyPublication.Request, "persist the exact outbound request before the provider send")
		require.False(t, job.LegacyPublication.NoWriteAttempted, "clear affirmative no-write proof before the provider send")
	}
	_, _, err = submitFullReviewWithAssessment(publicationCtx, f.stores, &Services{CodeReviews: provider}, f.job, metadata, nil,
		completion.Decision, completion.FinalReviewBody, []codereviewsvc.PullRequestFile{}, &completion)
	require.ErrorIs(t, err, providerFailure, "publication must reach the provider even when the worker data pool has only one connection")
	require.Len(t, provider.requests, 1, "make exactly one fresh legacy send")
}
