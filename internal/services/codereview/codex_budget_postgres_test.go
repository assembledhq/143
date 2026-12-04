package codereview

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/jobctx"
	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// seedCodexSubscriptions adds org-scope OpenAI subscription credentials. The
// first cooling credentials carry an active rate-limit cooldown.
func seedCodexSubscriptions(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, healthy, cooling int) {
	t.Helper()
	seedCodingCredentials(t, pool, org, "openai_subscription", healthy, cooling)
}

func seedCodingCredentials(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, provider string, healthy, cooling int) {
	t.Helper()
	ctx := context.Background()
	for i := range healthy + cooling {
		id := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO coding_credentials(id,org_id,provider,label,config) VALUES($1,$2,$3,$4,'\x00')`, id, org, provider, fmt.Sprintf("%s-%d", provider, i))
		require.NoError(t, err, "seed a synthetic org subscription credential")
		var until *time.Time
		if i < cooling {
			value := time.Now().Add(15 * time.Minute)
			until = &value
		}
		_, err = pool.Exec(ctx, `INSERT INTO coding_credential_runtime_state(credential_id,org_id,status,rate_limited_until) VALUES($1,$2,'active',$3)`, id, org, until)
		require.NoError(t, err, "seed the credential's runtime health")
	}
}

// seedInFlightReview adds a queued review whose controller job is runnable, the
// commitment shape fleet admission counts.
func seedInFlightReview(t *testing.T, pool *pgxpool.Pool, org, repo, pr, policy uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	session := uuid.New()
	key := "in-flight-" + session.String()
	_, err := pool.Exec(ctx, `INSERT INTO sessions(id,org_id,title,status,origin) VALUES($1,$2,'In-flight review','idle','code_review')`, session, org)
	require.NoError(t, err, "seed an in-flight review session")
	_, err = pool.Exec(ctx, `INSERT INTO code_review_session_metadata(org_id,session_id,repository_id,pull_request_id,policy_id,base_sha,head_sha,trigger_source,status,review_output_key) VALUES($1,$2,$3,$4,$5,'base',$6,'slash_command','queued',$7)`, org, session, repo, pr, policy, "head-"+session.String(), key)
	require.NoError(t, err, "seed in-flight review metadata")
	payload, err := json.Marshal(map[string]string{"session_id": session.String(), "review_output_key": key})
	require.NoError(t, err, "encode the review controller identity")
	var job uuid.UUID
	err = pool.QueryRow(ctx, `INSERT INTO jobs(org_id,queue,job_type,payload,run_at) VALUES($1,'default','run_code_review',$2,now()+interval '1 hour') RETURNING id`, org, payload).Scan(&job)
	require.NoError(t, err, "seed a runnable review controller")
	// Fleet admission counts every org's runnable commitments, so later cases
	// in the shared lifecycle database must not inherit these.
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), `DELETE FROM jobs WHERE org_id=$1 AND id=$2`, org, job)
		require.NoError(t, err, "remove the seeded review controller")
	})
}

func codexBudgetPolicy(usesCodex bool) models.CodeReviewPolicyConfig {
	config := models.DefaultCodeReviewPolicyConfig()
	zero := 0
	config.SchedulingPolicy = &models.CodeReviewSchedulingPolicy{QuietPeriodSeconds: &zero, MinimumIntervalSeconds: &zero}
	if !usesCodex {
		config.AgentRoster.Reviewers = []models.AgentType{models.AgentTypeClaudeCode}
		config.AgentRoster.ReviewerCount = 1
		config.AgentRoster.ReviewerModels = []string{models.DefaultClaudeCodeModel}
		config.AgentRoster.ReviewerReasoningEfforts = []models.ReasoningEffort{models.ReasoningEffortHigh}
		config.AgentRoster.RequireReviewerQuorum = 1
	}
	return config
}

func testCodexCredentialBudget(t *testing.T, pool *pgxpool.Pool, _, repo, pr uuid.UUID, _ *schedulingSnapshotFixture) {
	t.Helper()
	ctx := context.Background()
	tests := []struct {
		name          string
		usesCodex     bool
		healthy       int
		cooling       int
		apiKeys       int
		inFlight      int
		otherInFlight int
		want          db.CodeReviewCodexBudget
	}{
		{
			name: "below budget admits", usesCodex: true, healthy: 3, inFlight: 5,
			want: db.CodeReviewCodexBudget{UsesCodex: true, Credentials: 3, HealthyCredentials: 3, InFlight: 5, Limit: 6},
		},
		{
			name: "at budget defers", usesCodex: true, healthy: 3, inFlight: 6,
			want: db.CodeReviewCodexBudget{UsesCodex: true, Credentials: 3, HealthyCredentials: 3, InFlight: 6, Limit: 6},
		},
		{
			name: "a cooling credential shrinks the budget", usesCodex: true, healthy: 2, cooling: 1, inFlight: 4,
			want: db.CodeReviewCodexBudget{UsesCodex: true, Credentials: 3, HealthyCredentials: 2, InFlight: 4, Limit: 4},
		},
		{
			name: "an all-cooling pool still admits one credential's worth", usesCodex: true, cooling: 3, inFlight: 1,
			want: db.CodeReviewCodexBudget{UsesCodex: true, Credentials: 3, HealthyCredentials: 0, InFlight: 1, Limit: 2},
		},
		{
			name: "a roster without Codex is not paced", usesCodex: false, healthy: 1, inFlight: 9,
			want: db.CodeReviewCodexBudget{UsesCodex: false, Credentials: 1, HealthyCredentials: 1, InFlight: 9},
		},
		{
			name: "a pool with an OpenAI API key is not paced", usesCodex: true, healthy: 1, apiKeys: 1, inFlight: 9,
			want: db.CodeReviewCodexBudget{UsesCodex: true, Credentials: 1, HealthyCredentials: 1, APIKeyCredentials: 1, InFlight: 9},
		},
		{
			name: "no subscription credentials is not paced", usesCodex: true, inFlight: 9,
			want: db.CodeReviewCodexBudget{UsesCodex: true, InFlight: 9},
		},
		{
			name: "another organization's reviews do not count", usesCodex: true, healthy: 1, inFlight: 1, otherInFlight: 5,
			want: db.CodeReviewCodexBudget{UsesCodex: true, Credentials: 1, HealthyCredentials: 1, InFlight: 1, Limit: 2},
		},
	}
	store := db.NewCodeReviewStore(pool)
	seedOrg := func(t *testing.T, usesCodex bool) (uuid.UUID, uuid.UUID) {
		t.Helper()
		id := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO organizations(id,name) VALUES($1,'Codex budget test')`, id)
		require.NoError(t, err, "seed a budget test org")
		policy, err := store.SavePolicy(ctx, id, codexBudgetPolicy(usesCodex), nil)
		require.NoError(t, err, "seed the org's review roster")
		return id, policy.ID
	}
	// Each case seeds its own organizations so counts stay isolated; the
	// harness org only lends its repository and PR to the seeded reviews.
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caseOrg, policy := seedOrg(t, tt.usesCodex)
			seedCodexSubscriptions(t, pool, caseOrg, tt.healthy, tt.cooling)
			seedCodingCredentials(t, pool, caseOrg, "openai", tt.apiKeys, 0)
			for range tt.inFlight {
				seedInFlightReview(t, pool, caseOrg, repo, pr, policy)
			}
			if tt.otherInFlight > 0 {
				other, otherPolicy := seedOrg(t, true)
				for range tt.otherInFlight {
					seedInFlightReview(t, pool, other, repo, pr, otherPolicy)
				}
			}
			tx, err := pool.Begin(ctx)
			require.NoError(t, err, "open an admission transaction")
			defer func() { require.NoError(t, tx.Rollback(ctx), "release the admission transaction") }()
			got, err := db.CodeReviewCodexCredentialBudget(ctx, tx, caseOrg, 2, true)
			require.NoError(t, err, "budget read should succeed")
			require.Equal(t, tt.want, got, "budget should reflect the org's roster, healthy pool and in-flight reviews")
			require.Equal(t, tt.want.Limit == 0 || tt.want.InFlight < tt.want.Limit, got.Available(), "availability should follow the in-flight ceiling")
		})
	}
}

// A burst of review requests from one org must start no more reviews than its
// Codex subscriptions can carry, and park the rest durably.
func testSchedulingCodexBudgetBurst(t *testing.T, pool *pgxpool.Pool, org, repo, pr uuid.UUID, snapshot *schedulingSnapshotFixture) {
	t.Helper()
	ctx := context.Background()
	store := db.NewCodeReviewStore(pool)
	_, err := store.SavePolicy(ctx, org, codexBudgetPolicy(true), nil)
	require.NoError(t, err, "enable immediate reviews with a Codex roster")
	seedCodexSubscriptions(t, pool, org, 2, 1)
	worker := uuid.NewString()
	_, err = pool.Exec(ctx, `INSERT INTO nodes(id,host,mode,status,metadata) VALUES($1,$1,'worker','active','{"sandbox_host_id":"192.0.2.40","max_active_sandboxes":64,"live_sandbox_count":0,"reserved_sandbox_count":0}')`, worker)
	require.NoError(t, err, "seed ample sandbox capacity so only the credential budget binds")
	t.Cleanup(func() {
		_, err := pool.Exec(ctx, `UPDATE nodes SET status='draining',drain_intent='planned_rollout' WHERE id=$1`, worker)
		require.NoError(t, err, "retire this burst's advertised worker")
	})
	const burst = 12
	type target struct {
		id      uuid.UUID
		service *Service
	}
	targets := make([]target, burst)
	for i := range burst {
		id := uuid.New()
		number := i + 300
		_, err = pool.Exec(ctx, `INSERT INTO pull_requests(id,org_id,github_pr_number,github_pr_url,github_repo,title) VALUES($1,$2,$3,$4,'test/repo','Burst review')`, id, org, number, fmt.Sprintf("https://github.com/test/repo/pull/%d", number))
		require.NoError(t, err, "seed an independent synthetic burst PR")
		provider := &schedulingSnapshotFixture{snapshot: snapshot.snapshot}
		provider.snapshot.Number = number
		provider.snapshot.HTMLURL = fmt.Sprintf("https://github.com/test/repo/pull/%d", number)
		service := NewService(store, store, db.NewSessionStore(pool), db.NewJobStore(pool), zerolog.Nop(), Config{})
		service.SetScheduling(db.NewCodeReviewScheduleStore(pool), provider)
		service.SetSandboxAdmission()
		service.SetCodexCredentialBudget(2)
		_, err = service.scheduleReview(ctx, ReviewChangedInput{OrgID: org, RepositoryID: repo, PullRequestID: id, ExplicitRequest: true, GitHubDeliveryID: uuid.NewString(), TriggerSource: models.CodeReviewTriggerSourceSlashCommand}, models.CodeReviewReviewNow, false, nil)
		require.NoError(t, err, "persist every incoming review request")
		targets[i] = target{id, service}
	}
	claim := func(prID uuid.UUID) (context.Context, uuid.UUID, error) {
		token := uuid.New()
		var job uuid.UUID
		err := pool.QueryRow(ctx, `UPDATE jobs SET status='running',lock_token=$3,lease_expires_at=clock_timestamp()+interval '5 minutes',attempts=attempts+1 WHERE org_id=$1 AND dedupe_key=$2 AND status='pending' RETURNING id`, org, "code_review_schedule:"+prID.String(), token).Scan(&job)
		return jobctx.WithLockToken(jobctx.WithJobID(ctx, job), token), job, err
	}
	errs := make(chan error, burst)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, target := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			jobCtx, _, err := claim(target.id)
			if err == nil {
				err = target.service.ReconcileSchedule(jobCtx, models.CodeReviewScheduleWake{OrgID: org, PullRequestID: target.id})
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err, "each concurrent start must admit or durably defer")
	}
	var admitted, waiting int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM code_review_session_metadata WHERE org_id=$1 AND pull_request_id<>$2`, org, pr).Scan(&admitted), "read started reviews")
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM code_review_pr_state WHERE org_id=$1 AND pending_input IS NOT NULL AND wait_reason='sandbox_capacity'`, org).Scan(&waiting), "read parked review requests")
	require.Equal(t, []int{4, burst - 4}, []int{admitted, waiting}, "two healthy subscriptions at two reviews each should bound the burst")

	var parked uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT pull_request_id FROM code_review_pr_state WHERE org_id=$1 AND pending_input IS NOT NULL AND wait_reason='sandbox_capacity' LIMIT 1`, org).Scan(&parked), "pick a parked request")
	var service *Service
	for _, target := range targets {
		if target.id == parked {
			service = target.service
		}
	}
	require.NotNil(t, service, "the parked request should belong to the burst")
	jobCtx, job, err := claim(parked)
	require.NoError(t, err, "claim the parked request's wake")
	require.NoError(t, service.ReconcileSchedule(jobCtx, models.CodeReviewScheduleWake{OrgID: org, PullRequestID: parked}), "a repeated wake should defer cheaply")
	var lastError string
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(last_error,'') FROM jobs WHERE org_id=$1 AND id=$2`, org, job).Scan(&lastError), "read the wake's retry reason")
	require.True(t, strings.Contains(lastError, "Codex credential budget"), "the retry should name the credential budget, not sandbox capacity: %q", lastError)
	var after int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM code_review_session_metadata WHERE org_id=$1 AND pull_request_id<>$2`, org, pr).Scan(&after), "re-read started reviews")
	require.Equal(t, admitted, after, "a deferred wake must not start a review")
}
