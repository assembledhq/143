package codereview

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
)

type retryCandidateStoreStub struct {
	candidates []models.CodeReviewRetryCandidate
	err        error
	orgID      uuid.UUID
	filter     models.CodeReviewRetryCandidateFilter
}

func (s *retryCandidateStoreStub) ListRetryCandidates(_ context.Context, orgID uuid.UUID, filter models.CodeReviewRetryCandidateFilter) ([]models.CodeReviewRetryCandidate, error) {
	s.orgID, s.filter = orgID, filter
	if s.err != nil {
		return nil, s.err
	}
	candidates := s.candidates
	if filter.AfterCreatedAt != nil {
		// Fixtures use distinct timestamps, so created_at alone orders them.
		candidates = nil
		for _, candidate := range s.candidates {
			if candidate.CreatedAt.After(*filter.AfterCreatedAt) {
				candidates = append(candidates, candidate)
			}
		}
	}
	if len(candidates) > filter.Limit {
		return candidates[:filter.Limit], nil
	}
	return candidates, nil
}

type retryCall struct {
	result RetryReviewResult
	err    error
}

type bulkRetryFuncStub struct {
	responses map[uuid.UUID]retryCall
	calls     []RetryReviewInput
}

func (s *bulkRetryFuncStub) retry(_ context.Context, input RetryReviewInput) (RetryReviewResult, error) {
	s.calls = append(s.calls, input)
	response, ok := s.responses[input.SessionID]
	if !ok {
		return RetryReviewResult{PreviousSessionID: input.SessionID, SessionID: uuid.New()}, nil
	}
	return response.result, response.err
}

func newRetryCandidate(orgID uuid.UUID, createdAt time.Time, mutate func(*models.CodeReviewRetryCandidate)) models.CodeReviewRetryCandidate {
	head := "head-sha"
	code := models.CodeReviewStatusCodeReviewerFailed
	message := "The reviewer timed out."
	candidate := models.CodeReviewRetryCandidate{
		CodeReviewSessionMetadata: models.CodeReviewSessionMetadata{
			ID: uuid.New(), OrgID: orgID, SessionID: uuid.New(), RepositoryID: uuid.New(),
			PullRequestID: uuid.New(), HeadSHA: head, TriggerSource: models.CodeReviewTriggerSourceAutoPolicy,
			Status: models.CodeReviewSessionStatusFailed, RetryableFailure: true,
			StatusCode: &code, StatusMessage: &message, CreatedAt: createdAt,
		},
		GitHubRepo: "example-org/example-repo", GitHubPRNumber: 7,
		PullRequestStatus: models.PullRequestStatusOpen, CurrentHeadSHA: &head,
	}
	if mutate != nil {
		mutate(&candidate)
	}
	return candidate
}

func TestRunBulkRetry(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	future := base.Add(time.Hour)
	tests := []struct {
		name string
		// build returns candidates, per-session retry responses, and the input.
		build    func(orgID uuid.UUID) ([]models.CodeReviewRetryCandidate, map[uuid.UUID]retryCall, BulkRetryInput)
		expected func(candidates []models.CodeReviewRetryCandidate, input BulkRetryInput) (BulkRetryResult, int)
	}{
		{
			name: "dry run predicts outcomes and never retries",
			build: func(orgID uuid.UUID) ([]models.CodeReviewRetryCandidate, map[uuid.UUID]retryCall, BulkRetryInput) {
				candidates := []models.CodeReviewRetryCandidate{
					newRetryCandidate(orgID, base, nil),
					newRetryCandidate(orgID, base.Add(time.Minute), func(c *models.CodeReviewRetryCandidate) { c.HasNewerAttempt = true }),
				}
				return candidates, nil, BulkRetryInput{OrgID: orgID, Filter: models.CodeReviewRetryCandidateFilter{Limit: 5}, Deadline: future}
			},
			expected: func(candidates []models.CodeReviewRetryCandidate, _ BulkRetryInput) (BulkRetryResult, int) {
				first, second := newBulkRetryItem(candidates[0]), newBulkRetryItem(candidates[1])
				first.Outcome = BulkRetryOutcomeEligible
				second.Outcome, second.SkipReason = BulkRetryOutcomeSkipped, RetryReviewConflictNewerAttempt
				return BulkRetryResult{Items: []BulkRetryItem{first, second}, Done: true}, 0
			},
		},
		{
			name: "dry run page reports a cursor when more candidates remain",
			build: func(orgID uuid.UUID) ([]models.CodeReviewRetryCandidate, map[uuid.UUID]retryCall, BulkRetryInput) {
				candidates := []models.CodeReviewRetryCandidate{
					newRetryCandidate(orgID, base, nil),
					newRetryCandidate(orgID, base.Add(time.Minute), nil),
				}
				return candidates, nil, BulkRetryInput{OrgID: orgID, Filter: models.CodeReviewRetryCandidateFilter{Limit: 1}}
			},
			expected: func(candidates []models.CodeReviewRetryCandidate, _ BulkRetryInput) (BulkRetryResult, int) {
				item := newBulkRetryItem(candidates[0])
				item.Outcome = BulkRetryOutcomeEligible
				return BulkRetryResult{
					Items: []BulkRetryItem{item},
					Next:  &BulkRetryCursor{CreatedAt: candidates[0].CreatedAt, MetadataID: candidates[0].ID},
				}, 0
			},
		},
		{
			name: "execute reports started, conflict, ineligible, and dispatch failures",
			build: func(orgID uuid.UUID) ([]models.CodeReviewRetryCandidate, map[uuid.UUID]retryCall, BulkRetryInput) {
				candidates := []models.CodeReviewRetryCandidate{
					newRetryCandidate(orgID, base, nil),
					newRetryCandidate(orgID, base.Add(time.Minute), nil),
					newRetryCandidate(orgID, base.Add(2*time.Minute), nil),
					newRetryCandidate(orgID, base.Add(3*time.Minute), nil),
					newRetryCandidate(orgID, base.Add(4*time.Minute), func(c *models.CodeReviewRetryCandidate) { c.RetryableFailure = false }),
				}
				replacement := uuid.New()
				responses := map[uuid.UUID]retryCall{
					candidates[0].SessionID: {result: RetryReviewResult{PreviousSessionID: candidates[0].SessionID, SessionID: replacement}},
					candidates[1].SessionID: {err: &RetryReviewConflictError{Code: RetryReviewConflictHeadChanged, Message: "head changed"}},
					candidates[2].SessionID: {err: ErrReviewIneligible},
					candidates[3].SessionID: {
						result: RetryReviewResult{PreviousSessionID: candidates[3].SessionID, SessionID: replacement},
						err:    errors.New("queue unavailable"),
					},
				}
				return candidates, responses, BulkRetryInput{OrgID: orgID, Execute: true, Filter: models.CodeReviewRetryCandidateFilter{Limit: 10}, Deadline: future}
			},
			expected: func(candidates []models.CodeReviewRetryCandidate, _ BulkRetryInput) (BulkRetryResult, int) {
				items := make([]BulkRetryItem, len(candidates))
				for i := range candidates {
					items[i] = newBulkRetryItem(candidates[i])
				}
				items[0].Outcome = BulkRetryOutcomeStarted
				items[1].Outcome, items[1].ConflictCode = BulkRetryOutcomeConflict, RetryReviewConflictHeadChanged
				items[2].Outcome, items[2].ConflictCode = BulkRetryOutcomeConflict, RetryReviewConflictIneligible
				items[3].Outcome, items[3].Error = BulkRetryOutcomeError, "queue unavailable"
				items[4].Outcome, items[4].SkipReason = BulkRetryOutcomeSkipped, RetryReviewConflictNotRetryable
				return BulkRetryResult{Items: items, Done: true}, 4
			},
		},
		{
			name: "execute lets live state decide pull request and policy skips",
			build: func(orgID uuid.UUID) ([]models.CodeReviewRetryCandidate, map[uuid.UUID]retryCall, BulkRetryInput) {
				otherHead := "other-head"
				candidates := []models.CodeReviewRetryCandidate{
					newRetryCandidate(orgID, base, func(c *models.CodeReviewRetryCandidate) { c.PullRequestStatus = models.PullRequestStatusClosed }),
					newRetryCandidate(orgID, base.Add(time.Minute), func(c *models.CodeReviewRetryCandidate) { c.CurrentHeadSHA = &otherHead }),
					newRetryCandidate(orgID, base.Add(2*time.Minute), func(c *models.CodeReviewRetryCandidate) { c.HasNewerAttempt = true }),
					newRetryCandidate(orgID, base.Add(3*time.Minute), func(c *models.CodeReviewRetryCandidate) { c.PullRequestApproved = true }),
					newRetryCandidate(orgID, base.Add(4*time.Minute), func(c *models.CodeReviewRetryCandidate) { c.PolicyDisabled = true }),
					newRetryCandidate(orgID, base.Add(5*time.Minute), nil),
				}
				responses := map[uuid.UUID]retryCall{
					candidates[1].SessionID: {err: &RetryReviewConflictError{Code: RetryReviewConflictHeadChanged, Message: "head changed"}},
					candidates[5].SessionID: {err: &RetryReviewConflictError{Code: RetryReviewConflictPolicyOff, Message: "policy disabled"}},
				}
				return candidates, responses, BulkRetryInput{OrgID: orgID, Execute: true, Filter: models.CodeReviewRetryCandidateFilter{Limit: 10}, Deadline: future}
			},
			expected: func(candidates []models.CodeReviewRetryCandidate, _ BulkRetryInput) (BulkRetryResult, int) {
				items := make([]BulkRetryItem, len(candidates))
				for i := range candidates {
					items[i] = newBulkRetryItem(candidates[i])
				}
				items[0].Outcome = BulkRetryOutcomeStarted
				items[1].Outcome, items[1].ConflictCode = BulkRetryOutcomeConflict, RetryReviewConflictHeadChanged
				items[2].Outcome, items[2].SkipReason = BulkRetryOutcomeSkipped, RetryReviewConflictNewerAttempt
				items[3].Outcome, items[3].SkipReason = BulkRetryOutcomeSkipped, RetryReviewConflictCompleted
				items[4].Outcome = BulkRetryOutcomeStarted
				items[5].Outcome, items[5].ConflictCode = BulkRetryOutcomeConflict, RetryReviewConflictPolicyOff
				return BulkRetryResult{Items: items, Done: true}, 4
			},
		},
		{
			name: "capacity conflict stops the page before the unsettled attempt",
			build: func(orgID uuid.UUID) ([]models.CodeReviewRetryCandidate, map[uuid.UUID]retryCall, BulkRetryInput) {
				candidates := []models.CodeReviewRetryCandidate{
					newRetryCandidate(orgID, base, nil),
					newRetryCandidate(orgID, base.Add(time.Minute), nil),
					newRetryCandidate(orgID, base.Add(2*time.Minute), nil),
				}
				responses := map[uuid.UUID]retryCall{
					candidates[0].SessionID: {result: RetryReviewResult{PreviousSessionID: candidates[0].SessionID, SessionID: candidates[0].SessionID}},
					candidates[1].SessionID: {err: &RetryReviewConflictError{Code: RetryReviewConflictCapacity, Message: "no sandbox"}},
				}
				return candidates, responses, BulkRetryInput{OrgID: orgID, Execute: true, Filter: models.CodeReviewRetryCandidateFilter{Limit: 10}, Deadline: future}
			},
			expected: func(candidates []models.CodeReviewRetryCandidate, _ BulkRetryInput) (BulkRetryResult, int) {
				items := make([]BulkRetryItem, len(candidates))
				for i := range candidates {
					items[i] = newBulkRetryItem(candidates[i])
				}
				items[0].Outcome = BulkRetryOutcomeStarted
				items[0].Retry = &RetryReviewResult{PreviousSessionID: candidates[0].SessionID, SessionID: candidates[0].SessionID}
				items[1].Outcome, items[1].ConflictCode = BulkRetryOutcomeConflict, RetryReviewConflictCapacity
				items[2].Outcome = BulkRetryOutcomeNotAttempted
				return BulkRetryResult{
					Items:      items,
					Next:       &BulkRetryCursor{CreatedAt: candidates[0].CreatedAt, MetadataID: candidates[0].ID},
					StopReason: BulkRetryStopCapacity,
				}, 2
			},
		},
		{
			name: "rate limit stops the page and reports the wait",
			build: func(orgID uuid.UUID) ([]models.CodeReviewRetryCandidate, map[uuid.UUID]retryCall, BulkRetryInput) {
				candidates := []models.CodeReviewRetryCandidate{newRetryCandidate(orgID, base, nil)}
				responses := map[uuid.UUID]retryCall{
					candidates[0].SessionID: {err: &ghservice.GitHubAPIError{
						Method: http.MethodGet, Path: "/repos/example-org/example-repo/pulls/7", StatusCode: http.StatusTooManyRequests,
						Header: http.Header{"Retry-After": []string{"30"}},
					}},
				}
				after := base.Add(-time.Hour)
				afterID := uuid.New()
				return candidates, responses, BulkRetryInput{OrgID: orgID, Execute: true, Deadline: future,
					Filter: models.CodeReviewRetryCandidateFilter{Limit: 10, AfterCreatedAt: &after, AfterID: &afterID}}
			},
			expected: func(candidates []models.CodeReviewRetryCandidate, input BulkRetryInput) (BulkRetryResult, int) {
				item := newBulkRetryItem(candidates[0])
				item.Outcome = BulkRetryOutcomeError
				item.Error = (&ghservice.GitHubAPIError{
					Method: http.MethodGet, Path: "/repos/example-org/example-repo/pulls/7", StatusCode: http.StatusTooManyRequests,
					Header: http.Header{"Retry-After": []string{"30"}},
				}).Error()
				wait := 30 * time.Second
				return BulkRetryResult{
					Items:      []BulkRetryItem{item},
					Next:       &BulkRetryCursor{CreatedAt: *input.Filter.AfterCreatedAt, MetadataID: *input.Filter.AfterID},
					StopReason: BulkRetryStopRateLimited,
					RetryAfter: &wait,
				}, 1
			},
		},
		{
			name: "expired time budget leaves every eligible attempt for the next page",
			build: func(orgID uuid.UUID) ([]models.CodeReviewRetryCandidate, map[uuid.UUID]retryCall, BulkRetryInput) {
				candidates := []models.CodeReviewRetryCandidate{
					newRetryCandidate(orgID, base, nil),
					newRetryCandidate(orgID, base.Add(time.Minute), nil),
				}
				return candidates, nil, BulkRetryInput{OrgID: orgID, Execute: true, Filter: models.CodeReviewRetryCandidateFilter{Limit: 10}, Deadline: base}
			},
			expected: func(candidates []models.CodeReviewRetryCandidate, _ BulkRetryInput) (BulkRetryResult, int) {
				first, second := newBulkRetryItem(candidates[0]), newBulkRetryItem(candidates[1])
				first.Outcome, second.Outcome = BulkRetryOutcomeNotAttempted, BulkRetryOutcomeNotAttempted
				return BulkRetryResult{Items: []BulkRetryItem{first, second}, StopReason: BulkRetryStopTimeBudget}, 0
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orgID := uuid.New()
			candidates, responses, input := tt.build(orgID)
			store := &retryCandidateStoreStub{candidates: candidates}
			retry := &bulkRetryFuncStub{responses: responses}

			result, err := runBulkRetry(context.Background(), store, retry.retry, input, func() time.Time { return base })

			require.NoError(t, err, "bulk retry page should succeed")
			expected, expectedCalls := tt.expected(candidates, input)
			for i := range result.Items {
				// Replacement ids are generated by the stub for the default
				// success path; compare them through the recorded calls instead.
				if result.Items[i].Outcome == BulkRetryOutcomeStarted && expected.Items[i].Retry == nil {
					require.NotNil(t, result.Items[i].Retry, "a started retry should identify its replacement")
					result.Items[i].Retry = nil
				}
				if result.Items[i].Outcome == BulkRetryOutcomeError && result.Items[i].Retry != nil {
					require.Equal(t, candidates[i].SessionID, result.Items[i].Retry.PreviousSessionID, "a failed dispatch should keep its replacement for auditing")
					result.Items[i].Retry = nil
				}
			}
			require.Equal(t, expected, result, "bulk retry page should report every attempt's outcome and the resume position")
			require.Len(t, retry.calls, expectedCalls, "bulk retry should only call the retry service for predicted-eligible attempts it reached")
			for _, call := range retry.calls {
				require.Equal(t, orgID, call.OrgID, "every retry should stay in the caller's org")
			}
			require.Equal(t, orgID, store.orgID, "candidate selection should be org scoped")
			require.Equal(t, input.Filter.Limit+1, store.filter.Limit, "selection should read one extra row to detect another page")
		})
	}
}

// TestRunBulkRetry_ResumesAfterTimeBudget proves a page that runs out of time
// mid-way hands back a cursor that retries exactly the attempts it left.
func TestRunBulkRetry_ResumesAfterTimeBudget(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	candidates := make([]models.CodeReviewRetryCandidate, 4)
	for i := range candidates {
		candidates[i] = newRetryCandidate(orgID, base.Add(time.Duration(i)*time.Minute), nil)
	}
	store := &retryCandidateStoreStub{candidates: candidates}
	retry := &bulkRetryFuncStub{}
	// Each deadline check advances the clock 5s, so an 8s budget admits two
	// retries and stops before the third.
	steppingClock := func() func() time.Time {
		elapsed := time.Duration(0)
		return func() time.Time {
			now := base.Add(elapsed)
			elapsed += 5 * time.Second
			return now
		}
	}
	input := BulkRetryInput{OrgID: orgID, Execute: true, Deadline: base.Add(8 * time.Second),
		Filter: models.CodeReviewRetryCandidateFilter{Limit: 10}}

	first, err := runBulkRetry(context.Background(), store, retry.retry, input, steppingClock())

	require.NoError(t, err, "first page should succeed")
	outcomes := make([]BulkRetryOutcome, 0, len(first.Items))
	for _, item := range first.Items {
		outcomes = append(outcomes, item.Outcome)
	}
	require.Equal(t, []BulkRetryOutcome{BulkRetryOutcomeStarted, BulkRetryOutcomeStarted, BulkRetryOutcomeNotAttempted, BulkRetryOutcomeNotAttempted}, outcomes,
		"the page should retry until the budget runs out and leave the rest unattempted")
	require.Equal(t, BulkRetryStopTimeBudget, first.StopReason, "the page should explain that it ran out of time")
	require.False(t, first.Done, "a page that ran out of time is not done")
	require.Equal(t, &BulkRetryCursor{CreatedAt: candidates[1].CreatedAt, MetadataID: candidates[1].ID}, first.Next,
		"the cursor should follow the last retried attempt")

	input.Filter.AfterCreatedAt, input.Filter.AfterID = &first.Next.CreatedAt, &first.Next.MetadataID
	input.Deadline = base.Add(time.Hour)
	second, err := runBulkRetry(context.Background(), store, retry.retry, input, steppingClock())

	require.NoError(t, err, "resumed page should succeed")
	require.True(t, second.Done, "the resumed page should finish the selection")
	retried := make([]uuid.UUID, 0, len(retry.calls))
	for _, call := range retry.calls {
		retried = append(retried, call.SessionID)
	}
	require.Equal(t, []uuid.UUID{candidates[0].SessionID, candidates[1].SessionID, candidates[2].SessionID, candidates[3].SessionID}, retried,
		"resuming should retry each attempt exactly once, in order")
}

func TestRunBulkRetry_RejectsInvalidInput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    BulkRetryInput
		storeErr error
		expected string
	}{
		{name: "requires an org", input: BulkRetryInput{Filter: models.CodeReviewRetryCandidateFilter{Limit: 1}}, expected: "org_id is required"},
		{name: "requires a positive limit", input: BulkRetryInput{OrgID: uuid.New()}, expected: "limit must be positive"},
		{name: "returns selection failures", input: BulkRetryInput{OrgID: uuid.New(), Filter: models.CodeReviewRetryCandidateFilter{Limit: 1}}, storeErr: errors.New("db down"), expected: "db down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			retry := &bulkRetryFuncStub{}
			_, err := runBulkRetry(context.Background(), &retryCandidateStoreStub{err: tt.storeErr}, retry.retry, tt.input, time.Now)

			require.ErrorContains(t, err, tt.expected, "invalid bulk retry input should be rejected")
			require.Empty(t, retry.calls, "rejected input should not retry anything")
		})
	}
}

func TestService_BulkRetryReviewsRequiresCandidateStore(t *testing.T) {
	t.Parallel()

	svc := NewService(newPolicyStub(), &metadataStub{}, &sessionStub{}, &jobStub{}, zerolog.Nop(), Config{})

	_, err := svc.BulkRetryReviews(context.Background(), BulkRetryInput{OrgID: uuid.New(), Filter: models.CodeReviewRetryCandidateFilter{Limit: 1}})

	require.ErrorContains(t, err, "bulk retry dependencies are unavailable", "bulk retry should fail closed without its candidate store")
}

// TestPredictRetrySkip_MatchesRetryReview runs the same fixture through the
// dry-run predictor and the real RetryReview path. A dry run is only useful if
// it predicts what the service will accept.
func TestPredictRetrySkip_MatchesRetryReview(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		retryable      bool
		policyDisabled bool
		superseded     bool
		approved       bool
		newerAttempt   bool
		prStatus       models.PullRequestStatus
		currentHead    string
		expected       RetryReviewConflictCode
	}{
		{name: "eligible failure", retryable: true, prStatus: models.PullRequestStatusOpen, currentHead: "head"},
		{name: "effective policy disabled", retryable: true, policyDisabled: true, prStatus: models.PullRequestStatusOpen, currentHead: "head", expected: RetryReviewConflictPolicyOff},
		{name: "non-retryable failure", prStatus: models.PullRequestStatusOpen, currentHead: "head", expected: RetryReviewConflictNotRetryable},
		{name: "superseded failure", retryable: true, superseded: true, prStatus: models.PullRequestStatusOpen, currentHead: "head", expected: RetryReviewConflictSuperseded},
		{name: "approved pull request", retryable: true, approved: true, prStatus: models.PullRequestStatusOpen, currentHead: "head", expected: RetryReviewConflictCompleted},
		{name: "newer attempt", retryable: true, newerAttempt: true, prStatus: models.PullRequestStatusOpen, currentHead: "head", expected: RetryReviewConflictNewerAttempt},
		{name: "closed pull request", retryable: true, prStatus: models.PullRequestStatusClosed, currentHead: "head", expected: RetryReviewConflictPRClosed},
		{name: "merged pull request", retryable: true, prStatus: models.PullRequestStatusMerged, currentHead: "head", expected: RetryReviewConflictPRClosed},
		{name: "changed head takes precedence over disabled policy", retryable: true, policyDisabled: true, prStatus: models.PullRequestStatusOpen, currentHead: "new-head", expected: RetryReviewConflictHeadChanged},
		{name: "unknown head", retryable: true, prStatus: models.PullRequestStatusOpen, expected: RetryReviewConflictHeadChanged},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			orgID := uuid.New()
			pullRequestID := uuid.New()
			source := models.CodeReviewSessionMetadata{
				ID: uuid.New(), OrgID: orgID, SessionID: uuid.New(), RepositoryID: uuid.New(),
				PullRequestID: pullRequestID, PolicyID: uuid.New(), BaseSHA: "base", HeadSHA: "head",
				TriggerSource: models.CodeReviewTriggerSourceAppReviewer,
				Status:        models.CodeReviewSessionStatusFailed, RetryableFailure: tt.retryable,
				ReviewOutputKey: "failed-output", CreatedAt: time.Now().Add(-time.Minute),
			}
			if tt.superseded {
				replacement := uuid.New()
				source.SupersededBySessionID = &replacement
			}
			metadata := &metadataStub{latest: source, getBySession: source, approved: tt.approved}
			if tt.newerAttempt {
				newer := source
				newer.ID, newer.SessionID = uuid.New(), uuid.New()
				newer.CreatedAt = source.CreatedAt.Add(time.Second)
				metadata.latestByPullRequest = newer
			}
			base := "base"
			pullRequests := &pullRequestStub{
				result: models.PullRequest{
					ID: pullRequestID, OrgID: orgID, GitHubRepo: "example-org/example-repo", GitHubPRNumber: 7,
					Status: tt.prStatus, BaseSHA: &base,
				},
				health: models.PullRequestHealthCurrent{PullRequestID: pullRequestID, OrgID: orgID, HeadSHA: tt.currentHead, BaseSHA: "base"},
			}
			var currentHead *string
			if tt.currentHead != "" {
				head := tt.currentHead
				currentHead = &head
			}
			candidate := models.CodeReviewRetryCandidate{
				CodeReviewSessionMetadata: source,
				PullRequestStatus:         tt.prStatus,
				CurrentHeadSHA:            currentHead,
				HasNewerAttempt:           tt.newerAttempt,
				PullRequestApproved:       tt.approved,
				PolicyDisabled:            tt.policyDisabled,
			}
			sessions := &sessionStub{getResult: models.Session{RevisionContext: json.RawMessage(`{}`)}}
			policy := newPolicyStub()
			policy.resolved.Config.Enabled = !tt.policyDisabled
			svc := NewService(policy, metadata, sessions, &jobStub{jobID: uuid.New(), active: true}, zerolog.Nop(), Config{})
			svc.SetRetryDependencies(pullRequests, &pullRequestSyncerStub{})

			predicted := predictRetrySkip(candidate)
			_, err := svc.RetryReview(context.Background(), RetryReviewInput{OrgID: orgID, SessionID: source.SessionID})

			require.Equal(t, tt.expected, predicted, "dry run should predict the expected skip reason")
			if tt.expected == "" {
				require.NoError(t, err, "a predicted-eligible failure should be accepted by RetryReview")
				return
			}
			var conflict *RetryReviewConflictError
			require.ErrorAs(t, err, &conflict, "a predicted skip should be a RetryReview conflict")
			require.Equal(t, predicted, conflict.Code, "dry run prediction should match the RetryReview conflict code")
		})
	}
}
