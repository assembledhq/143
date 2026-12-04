package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestLegacyPublicationChecksLiveLeaseAfterProviderPreparationPostgres(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		expire             bool
		expireBeforeFormal bool
		wantWrites         []string
	}{
		{name: "renew while listing inline comments", wantWrites: []string{http.MethodPost, http.MethodPut}},
		{name: "expired lease cannot mutate after listing", expire: true},
		{name: "expired lease retains proof when formal approval never started", expireBeforeFormal: true, wantWrites: []string{http.MethodPost, http.MethodPut}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := fullRecoveryPostgresPoolWithMaxConns(t, ctx, 4)
			f := seedStrandedReview(t, pool, "idle")
			_, err := pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=clock_timestamp()+interval '5 minutes'
				WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
			require.NoError(t, err, "claim the rolling review with a live lease")
			err = f.stores.CodeReviews.CheckLegacyCodeReviewPublicationJob(ctx, uuid.New(), f.jobID, f.token, f.job.SessionID, f.job.OutputKey)
			require.ErrorIs(t, err, pgx.ErrNoRows, "another organization cannot use this controller's lease")
			req := codereviewsvc.SubmitReviewRequest{
				InstallationID: 1, Repository: "example/repo", PullNumber: 1, HeadSHA: f.job.HeadSHA, OutputKey: f.job.OutputKey,
				ExistingReviewID: 42, Decision: codereviewsvc.SubmitReviewDecisionCommentOnly, Body: "Synthetic outcome",
				Comments: []codereviewsvc.SubmitReviewComment{{Path: "example.go", Line: 1, DedupeKey: "finding", Body: "Synthetic finding"}},
			}
			if tt.expireBeforeFormal {
				req.Decision = codereviewsvc.SubmitReviewDecisionApproved
			}
			payload, err := json.Marshal(legacyCodeReviewPublication{Request: req, NoWriteAttempted: true})
			require.NoError(t, err, "marshal the original publication intent")
			require.NoError(t, f.stores.CodeReviews.StageLegacyCodeReviewPublication(ctx, f.job.OrgID, f.jobID, f.token, f.job.SessionID, f.job.OutputKey, payload),
				"stage the original output before attempting the provider call")
			var writes []string
			var listed bool
			transport := legacyLeaseTransport(func(r *http.Request) (*http.Response, error) {
				var body string
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews/42"):
					body = `{"id":42,"user":{"type":"Bot"},"performed_via_github_app":{"id":143},"body":"Prior review"}`
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
					listed = true
					checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					if tt.expire {
						_, err := pool.Exec(checkCtx, `UPDATE jobs SET lease_expires_at=clock_timestamp()-interval '1 second'
							WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
						require.NoError(t, err, "expire the controller during the provider read")
					} else {
						_, ok, err := db.NewJobStore(pool).RenewLease(checkCtx, f.jobID, f.token, time.Minute)
						require.NoError(t, err, "lease renewal must complete while the provider is reading")
						require.True(t, ok, "the same controller retains its lease")
					}
					body = `[]`
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews"):
					require.True(t, tt.expireBeforeFormal, "only the rolling approval looks up a formal receipt")
					_, err := pool.Exec(ctx, `UPDATE jobs SET lease_expires_at=clock_timestamp()-interval '1 second'
						WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID)
					require.NoError(t, err, "expire the lease after applying the rolling summary")
					body = `[]`
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
					writes = append(writes, r.Method)
					body = `{"id":50,"path":"example.go","line":1}`
				case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/reviews/42"):
					writes = append(writes, r.Method)
					body = `{"id":42}`
				default:
					t.Fatalf("unexpected provider request %s %s", r.Method, r.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			provider := codereviewsvc.NewGitHubSubmitter(legacyLeaseToken{}, codereviewsvc.WithGitHubSubmitterHTTPClient(&http.Client{Transport: transport}))
			err = f.stores.CodeReviews.RunWithGitHubPublicationLock(f.ctx(), f.job.OrgID, f.job.PullRequestID, func(lockCtx context.Context, tx db.DBTX) error {
				sendErr := db.RunWithCodeReviewPublicationPolicyFence(lockCtx, tx, f.job.OrgID, f.job.RepositoryID, func(fence db.DBTX) error {
					var result codereviewsvc.SubmitReviewResult
					return sendLegacyCodeReview(lockCtx, fence, f.stores, &Services{CodeReviews: provider}, f.job, req, &result, f.jobID, f.token, true, false)
				})
				return recordLegacySendProof(lockCtx, f.stores, f.job, true, false, sendErr)
			})
			require.True(t, listed, "reach the inline comment listing before trying to mutate")
			require.Equal(t, tt.wantWrites, writes, "only a live lease can send inline and summary writes")
			if tt.expire {
				require.ErrorIs(t, err, pgx.ErrNoRows, "return the lost lease cause")
				require.ErrorIs(t, err, codereviewsvc.ErrReviewPublicationNotAttempted, "record that no provider mutation started")
				var noWrite bool
				require.NoError(t, pool.QueryRow(ctx, `SELECT (payload#>>'{legacy_publication,no_write_attempted}')::boolean
					FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&noWrite), "load restored proof")
				require.True(t, noWrite, "keep affirmative proof despite the expired lease")
			} else if tt.expireBeforeFormal {
				require.ErrorIs(t, err, codereviewsvc.ErrReviewFormalApprovalNotAttempted, "prove the formal POST never started")
				var noWrite, noFormal bool
				require.NoError(t, pool.QueryRow(ctx, `SELECT (payload#>>'{legacy_publication,no_write_attempted}')::boolean,
					(payload#>>'{legacy_publication,formal_approval_not_attempted}')::boolean
					FROM jobs WHERE org_id=$1 AND id=$2`, f.job.OrgID, f.jobID).Scan(&noWrite, &noFormal),
					"read the original attempt’s checkpoint after the lease expires")
				require.False(t, noWrite, "the summary and inline writes already occurred")
				require.True(t, noFormal, "preserve affirmative proof of the formal request’s absence")
			} else {
				require.NoError(t, err, "submit the rolling review with uninterrupted lease renewal")
			}
		})
	}
}

type legacyLeaseTransport func(*http.Request) (*http.Response, error)

func (f legacyLeaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type legacyLeaseToken struct{}

func (legacyLeaseToken) GetInstallationToken(context.Context, int64) (string, error) {
	return "synthetic", nil
}
func (legacyLeaseToken) GitHubAppID() int64 { return 143 }
