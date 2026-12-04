package db

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type reviewTimingBoundary struct {
	minutes      int
	status       string
	resultOrigin *string
	dispatched   bool
}

// Review timing must come from append-only sandbox start events bounded to the
// review attempt, never from per-turn timestamps on sessions or threads.
func TestCodeReviewFirstSandboxStartPostgres(t *testing.T) {
	t.Parallel()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set TEST_DATABASE_URL for code review sandbox timing proof")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, url)
	require.NoError(t, err, "connect disposable PostgreSQL")
	t.Cleanup(func() { require.NoError(t, admin.Close(context.Background()), "close admin connection") })
	schema := "review_sandbox_start_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err, "create isolated schema")
	t.Cleanup(func() {
		_, err := admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`)
		require.NoError(t, err, "remove isolated schema")
	})
	_, err = admin.Exec(ctx, `
 CREATE TABLE `+schema+`.code_review_session_metadata(org_id uuid NOT NULL,session_id uuid NOT NULL,status text NOT NULL,created_at timestamptz NOT NULL);
 CREATE TABLE `+schema+`.code_review_revision_assessments(id uuid NOT NULL,org_id uuid NOT NULL,session_id uuid NOT NULL,status text NOT NULL,result_origin text,created_at timestamptz NOT NULL);
 CREATE TABLE `+schema+`.code_review_recheck_dispatches(org_id uuid NOT NULL,assessment_id uuid NOT NULL);
 CREATE TABLE `+schema+`.container_usage_events(org_id uuid NOT NULL,session_id uuid NOT NULL,started_at timestamptz NOT NULL,created_at timestamptz NOT NULL);`)
	require.NoError(t, err, "create the table shapes the timing queries read")
	cfg, err := pgxpool.ParseConfig(url)
	require.NoError(t, err, "parse test database URL")
	cfg.MaxConns = 4
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err, "open bounded test pool")
	t.Cleanup(pool.Close)

	base := time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC)
	at := func(minutes int) *time.Time {
		value := base.Add(time.Duration(minutes) * time.Minute)
		return &value
	}
	executed, reused, evidenceOnly := "executed", "reused", "evidence_only"
	org, otherOrg := uuid.New(), uuid.New()
	tests := []struct {
		name        string
		review      reviewTimingBoundary
		assessments []reviewTimingBoundary
		sandboxesAt []int
		otherOrgAt  []int
		// workerLag is how far the worker clock that stamps started_at runs
		// behind the database clock that stamps created_at.
		workerLag   time.Duration
		wantReview  *time.Time
		wantAttempt *time.Time
	}{
		{
			name:        "first review reports its first sandbox, not later turns",
			review:      reviewTimingBoundary{minutes: 0, status: "completed"},
			sandboxesAt: []int{2, 20, 34},
			wantReview:  at(2),
			wantAttempt: at(2),
		},
		{
			name:        "running review without a sandbox yet has no start",
			review:      reviewTimingBoundary{minutes: 0, status: "running"},
			wantReview:  nil,
			wantAttempt: nil,
		},
		{
			name:   "recheck on a reused session reports the recheck's sandbox",
			review: reviewTimingBoundary{minutes: 0, status: "completed"},
			assessments: []reviewTimingBoundary{
				{minutes: 1, status: "completed", resultOrigin: &executed},
				{minutes: 60, status: "completed", resultOrigin: &executed},
			},
			sandboxesAt: []int{2, 63, 70},
			wantReview:  at(2),
			wantAttempt: at(63),
		},
		{
			name:   "in-flight recheck without a sandbox yet has no start",
			review: reviewTimingBoundary{minutes: 0, status: "completed"},
			assessments: []reviewTimingBoundary{
				{minutes: 1, status: "completed", resultOrigin: &executed},
				{minutes: 60, status: "running"},
			},
			sandboxesAt: []int{2},
			wantReview:  at(2),
			wantAttempt: nil,
		},
		{
			name:   "recheck settled by reusing a result keeps the executed attempt's timing",
			review: reviewTimingBoundary{minutes: 0, status: "completed"},
			assessments: []reviewTimingBoundary{
				{minutes: 1, status: "completed", resultOrigin: &executed},
				{minutes: 60, status: "completed", resultOrigin: &reused},
			},
			sandboxesAt: []int{2, 20},
			wantReview:  at(2),
			wantAttempt: at(2),
		},
		{
			name:   "evidence recheck whose sandbox start was not recorded has no start",
			review: reviewTimingBoundary{minutes: 0, status: "completed"},
			assessments: []reviewTimingBoundary{
				{minutes: 1, status: "completed", resultOrigin: &executed},
				{minutes: 60, status: "completed", resultOrigin: &evidenceOnly, dispatched: true},
			},
			sandboxesAt: []int{2},
			wantReview:  at(2),
			wantAttempt: nil,
		},
		{
			name:   "dispatched recheck that failed before a sandbox has no start",
			review: reviewTimingBoundary{minutes: 0, status: "completed"},
			assessments: []reviewTimingBoundary{
				{minutes: 1, status: "completed", resultOrigin: &executed},
				{minutes: 60, status: "failed", dispatched: true},
			},
			sandboxesAt: []int{2},
			wantReview:  at(2),
			wantAttempt: nil,
		},
		{
			name:   "recheck that failed before dispatch keeps the executed attempt's timing",
			review: reviewTimingBoundary{minutes: 0, status: "completed"},
			assessments: []reviewTimingBoundary{
				{minutes: 1, status: "completed", resultOrigin: &executed},
				{minutes: 60, status: "failed"},
			},
			sandboxesAt: []int{2},
			wantReview:  at(2),
			wantAttempt: at(2),
		},
		{
			name:        "a lagging worker clock does not drop the first sandbox",
			review:      reviewTimingBoundary{minutes: 0, status: "completed"},
			sandboxesAt: []int{2},
			workerLag:   5 * time.Minute,
			wantReview:  at(2),
			wantAttempt: at(2),
		},
		{
			name:        "another organization's sandbox is not counted",
			review:      reviewTimingBoundary{minutes: 0, status: "completed"},
			otherOrgAt:  []int{1},
			sandboxesAt: []int{5},
			wantReview:  at(5),
			wantAttempt: at(5),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			session := uuid.New()
			_, err := pool.Exec(ctx, `INSERT INTO code_review_session_metadata VALUES($1,$2,$3,$4)`, org, session, tt.review.status, *at(tt.review.minutes))
			require.NoError(t, err, "seed review metadata")
			for _, assessment := range tt.assessments {
				id := uuid.New()
				_, err = pool.Exec(ctx, `INSERT INTO code_review_revision_assessments VALUES($1,$2,$3,$4,$5,$6)`, id, org, session, assessment.status, assessment.resultOrigin, *at(assessment.minutes))
				require.NoError(t, err, "seed review assessment")
				if assessment.dispatched {
					_, err = pool.Exec(ctx, `INSERT INTO code_review_recheck_dispatches VALUES($1,$2)`, org, id)
					require.NoError(t, err, "seed recheck dispatch")
				}
			}
			for _, minutes := range tt.sandboxesAt {
				_, err = pool.Exec(ctx, `INSERT INTO container_usage_events VALUES($1,$2,$3,$4)`, org, session, at(minutes).Add(-tt.workerLag), *at(minutes))
				require.NoError(t, err, "seed sandbox start")
			}
			for _, minutes := range tt.otherOrgAt {
				_, err = pool.Exec(ctx, `INSERT INTO container_usage_events VALUES($1,$2,$3,$4)`, otherOrg, session, *at(minutes), *at(minutes))
				require.NoError(t, err, "seed another organization's sandbox start")
			}

			review, err := NewCodeReviewStore(pool).FirstSandboxStartedAt(ctx, org, session, *at(tt.review.minutes))
			require.NoError(t, err, "review timing query should succeed")
			requireSameInstant(t, tt.wantReview, review, "review timing should use the first sandbox start since the review was created")

			attempt, err := NewSessionStore(pool).CodeReviewAttemptFirstSandboxStartedAt(ctx, org, session)
			require.NoError(t, err, "attempt timing query should succeed")
			requireSameInstant(t, tt.wantAttempt, attempt, "attempt timing should use the first sandbox start of the current attempt")
		})
	}
}

func requireSameInstant(t *testing.T, want, got *time.Time, msg string) {
	t.Helper()
	if want == nil {
		require.Nil(t, got, msg)
		return
	}
	require.NotNil(t, got, msg)
	require.True(t, want.Equal(*got), "%s: want %s, got %s", msg, want, got)
}
