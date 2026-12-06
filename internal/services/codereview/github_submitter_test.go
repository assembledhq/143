package codereview

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/models"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/assembledhq/143/internal/services/github/ratelimit"
	githubtelemetry "github.com/assembledhq/143/internal/services/github/telemetry"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestGitHubSubmitter_UpsertReviewStatusCommentCreatesThenUpdatesStickyComment(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		storedBody string
		listCalls  int
		postCalls  int
		patchCalls int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/issues/42/comments":
			listCalls++
			if storedBody == "" {
				if err := json.NewEncoder(w).Encode([]any{}); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
				}
				return
			}
			if err := json.NewEncoder(w).Encode([]map[string]any{{"id": int64(7331), "body": storedBody}}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/issues/42/comments":
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			postCalls++
			storedBody = payload["body"]
			if err := json.NewEncoder(w).Encode(map[string]any{"id": int64(7331), "body": storedBody}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/repo/issues/comments/7331":
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			patchCalls++
			storedBody = payload["body"]
			if err := json.NewEncoder(w).Encode(map[string]any{"id": int64(7331), "body": storedBody}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))
	request := UpsertReviewStatusCommentRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		Body:           "143 Code Reviewer has started.\n\n[Follow the review session](https://143.test/sessions/one)",
	}
	commentID, err := submitter.UpsertReviewStatusComment(context.Background(), request)
	require.NoError(t, err, "first status sync should create the rolling PR comment")
	require.Equal(t, int64(7331), commentID, "created status sync should return the issue comment id")

	request.Body = "143 Code Reviewer approved this PR.\n\n[View the full review](https://143.test/sessions/two)"
	request.ExistingCommentID = &commentID
	commentID, err = submitter.UpsertReviewStatusComment(context.Background(), request)
	require.NoError(t, err, "subsequent review status should update the marker-backed comment")
	require.Equal(t, int64(7331), commentID, "subsequent review should preserve the same issue comment id")

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, listCalls, "only the first status sync should scan PR comments")
	require.Equal(t, 1, postCalls, "the PR should receive exactly one rolling status comment")
	require.Equal(t, 1, patchCalls, "the durable comment id should update the existing status comment directly")
	require.Contains(t, storedBody, codeReviewStatusCommentMarker, "the rolling comment should retain its recovery marker")
	require.Contains(t, storedBody, "approved this PR", "the rolling comment should contain the latest review result")
}

func TestGitHubSubmitter_UpsertReviewStatusCommentRecoversStaleIDFromAppAuthoredMarker(t *testing.T) {
	t.Parallel()

	var patchedCommentID int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/repo/issues/comments/7000":
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/issues/42/comments":
			require.NoError(t, json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":                       int64(8000),
					"body":                     codeReviewStatusCommentMarker + "\n\nHuman-authored marker",
					"performed_via_github_app": map[string]any{"id": int64(999)},
				},
				{
					"id":                       int64(8001),
					"body":                     codeReviewStatusCommentMarker + "\n\nOld app status",
					"performed_via_github_app": map[string]any{"id": int64(143)},
				},
			}), "marker recovery response should encode")
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/repo/issues/comments/8001":
			patchedCommentID = 8001
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": patchedCommentID}), "marker recovery update should encode")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	staleCommentID := int64(7000)
	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token", appID: 143}, WithGitHubSubmitterBaseURL(server.URL))
	commentID, err := submitter.UpsertReviewStatusComment(context.Background(), UpsertReviewStatusCommentRequest{
		InstallationID:    99,
		Repository:        "acme/repo",
		PullNumber:        42,
		Body:              "143 Code Reviewer completed its review.",
		ExistingCommentID: &staleCommentID,
	})

	require.NoError(t, err, "a deleted durable comment should recover through the app-authored marker")
	require.Equal(t, int64(8001), commentID, "marker recovery should return the replacement durable comment id")
	require.Equal(t, int64(8001), patchedCommentID, "marker recovery must ignore a marker authored by another GitHub app")
}

func TestGitHubSubmitter_SeparateReviewRetriesByMarker(t *testing.T) {
	t.Parallel()
	req := SubmitReviewRequest{
		InstallationID: 1, Repository: "acme/repo", PullNumber: 2, HeadSHA: "head",
		OutputKey: "later-review", Decision: SubmitReviewDecisionApproved, Body: "New result",
		IncludePreviousReviewHistory: true, PreviousDecision: SubmitReviewDecisionCommentOnly,
		PreviousDecidedAt: time.Date(2026, time.December, 4, 13, 0, 0, 0, time.UTC),
	}
	posts := 0
	var acceptedBody string
	client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
		body := "[]"
		switch r.Method {
		case http.MethodPost:
			posts++
			var sent struct {
				Body string `json:"body"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&sent), "read the detached GitHub review body")
			acceptedBody = sent.Body
			return nil, io.ErrUnexpectedEOF
		case http.MethodGet:
			if strings.HasSuffix(r.URL.Path, "/reviews") && acceptedBody != "" {
				raw, err := json.Marshal([]githubReviewListItem{{ID: 77, CommitID: req.HeadSHA, State: "APPROVED", Body: acceptedBody}})
				require.NoError(t, err, "recreate the provider's accepted review")
				body = string(raw)
			}
		default:
			t.Fatalf("separate review must not rewrite an existing summary: %s", r.Method)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	submitter := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(client))
	_, err := submitter.SubmitReview(context.Background(), req)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the initial response is lost after the provider accepts the review")
	confirmed, err := submitter.SubmitReview(context.Background(), req)
	require.NoError(t, err, "ordinary retry reconciles the marker on the newly created review")
	require.Equal(t, int64(77), confirmed.ID, "retain the accepted separate review ID")
	require.Equal(t, 1, posts, "retry must not send another review")
	history := withCodeReviewHistory(req.Body, req.PreviousBody, req.PreviousDecision, req.PreviousDecidedAt)
	require.NotEqual(t, req.Body, history, "fixture exercises carry-forward history")
	require.Equal(t, withCodeReviewOutputMarker(history, req.OutputKey), acceptedBody, "separate review preserves history and its own unique receipt marker")
}

func TestGitHubSubmitter_SyncReviewSummary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		body          string
		comments      string
		updateStatus  int
		listStatus    int
		deleteStatus  int
		repeat        bool
		keepProgress  bool
		preserveBody  bool
		newerReview   bool
		expectedCalls []string
		expectedError string
	}{
		{
			name:          "cleans up stale progress without rewriting the recovered review",
			preserveBody:  true,
			comments:      `[{"id":7331,"body":"<!-- 143-code-review-status -->","performed_via_github_app":{"id":143}}]`,
			expectedCalls: []string{"GET /repos/acme/repo/issues/42/comments?per_page=100", "DELETE /repos/acme/repo/issues/comments/7331"},
		},
		{
			name:          "retains the complete approval before removing progress",
			body:          "✅ **143 Code Reviewer approved this PR**\n\n**Why:** Tests and policy passed.\n\n[View full review](https://143.test/sessions/review)",
			comments:      `[{"id":7331,"body":"<!-- 143-code-review-status -->\nReview is running","performed_via_github_app":{"id":143}}]`,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100", "DELETE /repos/acme/repo/issues/comments/7331"},
		},
		{
			name:          "retains the complete human review result",
			body:          "❌ **143 Code Reviewer needs human review**\n\n**Human judgment needed:** Review the workflow change.",
			comments:      `[{"id":7331,"body":"<!-- 143-code-review-status -->\nOld duplicate summary","performed_via_github_app":{"id":143}}]`,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100", "DELETE /repos/acme/repo/issues/comments/7331"},
		},
		{
			name: "already removed progress is idempotent",
			body: "143 Code Reviewer completed its review.", comments: `[]`,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100"},
		},
		{
			name:          "a retried finalization does not create another result",
			body:          "143 Code Reviewer completed its review.\n\nFull assessment details.",
			comments:      `[{"id":7331,"body":"<!-- 143-code-review-status -->","performed_via_github_app":{"id":143}}]`,
			repeat:        true,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100", "DELETE /repos/acme/repo/issues/comments/7331", "PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100"},
		},
		{
			name:          "preserves human and other app comments with copied markers",
			body:          "143 Code Reviewer completed its review.",
			comments:      `[{"id":7331,"body":"<!-- 143-code-review-status -->\nHuman comment"},{"id":7332,"body":"<!-- 143-code-review-status -->\nAnother app","performed_via_github_app":{"id":999}}]`,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100"},
		},
		{
			name:          "restores a prior full result without removing current progress",
			body:          "❌ **143 Code Reviewer needs human review**\n\nComplete previous assessment.",
			keepProgress:  true,
			expectedCalls: []string{"GET /repos/acme/repo/pulls/42/reviews/143", "PUT /repos/acme/repo/pulls/42/reviews/143"},
		},
		{
			name:          "does not overwrite a newer publication while its assessment settles",
			body:          "Previous assessment result.",
			keepProgress:  true,
			newerReview:   true,
			expectedCalls: []string{"GET /repos/acme/repo/pulls/42/reviews/143"},
		},
		{
			name: "preserves progress when formal review update fails",
			body: "143 Code Reviewer completed its review.", updateStatus: http.StatusServiceUnavailable,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143"},
			expectedError: "finalize GitHub review summary",
		},
		{
			name: "retries a failed progress lookup",
			body: "143 Code Reviewer completed its review.", listStatus: http.StatusServiceUnavailable,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100"},
			expectedError: "list GitHub pull request issue comments",
		},
		{
			name: "retries a failed deletion without clearing the full result",
			body: "143 Code Reviewer completed its review.", deleteStatus: http.StatusServiceUnavailable,
			comments:      `[{"id":7331,"body":"<!-- 143-code-review-status -->","performed_via_github_app":{"id":143}}]`,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100", "DELETE /repos/acme/repo/issues/comments/7331"},
			expectedError: "delete GitHub progress comment",
		},
		{
			name: "concurrent deletion is harmless",
			body: "143 Code Reviewer completed its review.", deleteStatus: http.StatusNotFound,
			comments:      `[{"id":7331,"body":"<!-- 143-code-review-status -->","performed_via_github_app":{"id":143}}]`,
			expectedCalls: []string{"PUT /repos/acme/repo/pulls/42/reviews/143", "GET /repos/acme/repo/issues/42/comments?per_page=100", "DELETE /repos/acme/repo/issues/comments/7331"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var calls []string
			var deleted bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.RequestURI())
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodPut:
					var body map[string]string
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body), "formal review update should decode")
					require.Equal(t, map[string]string{"body": withCodeReviewOutputMarker(tt.body, "review-output")}, body, "formal review should retain the entire result and publication marker")
					if tt.updateStatus != 0 {
						w.WriteHeader(tt.updateStatus)
					}
					_, err := w.Write([]byte(`{"id":143,"html_url":"https://github.com/acme/repo/pull/42#pullrequestreview-143"}`))
					require.NoError(t, err, "review update response should write")
				case http.MethodGet:
					if r.URL.Path == "/repos/acme/repo/pulls/42/reviews/143" {
						outputKey := "review-output"
						if tt.newerReview {
							outputKey = "newer-output"
						}
						require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": 143, "body": withCodeReviewOutputMarker("Existing review", outputKey)}), "review readback should identify its exact publication")
						return
					}
					if tt.listStatus != 0 {
						w.WriteHeader(tt.listStatus)
						_, err := w.Write([]byte(`{"message":"unavailable"}`))
						require.NoError(t, err, "lookup failure should write")
						return
					}
					comments := tt.comments
					if deleted {
						comments = `[]`
					}
					_, err := w.Write([]byte(comments))
					require.NoError(t, err, "progress lookup response should write")
				case http.MethodDelete:
					status := tt.deleteStatus
					if status == 0 {
						status = http.StatusNoContent
					}
					deleted = status == http.StatusNoContent || status == http.StatusNotFound
					w.WriteHeader(status)
				default:
					t.Errorf("finalization must not create another comment or review: %s", r.Method)
				}
			}))
			defer server.Close()

			submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token", appID: 143}, WithGitHubSubmitterBaseURL(server.URL))
			request := SyncReviewSummaryRequest{
				InstallationID: 99, Repository: "acme/repo", PullNumber: 42,
				ReviewID: 143, OutputKey: "review-output", Body: tt.body,
				RemoveProgressComment: !tt.keepProgress,
				PreserveReviewBody:    tt.preserveBody,
			}
			err := submitter.SyncReviewSummary(context.Background(), request)
			if tt.expectedError != "" {
				require.ErrorContains(t, err, tt.expectedError, "failed finalization should be retried without losing the visible result")
			} else {
				require.NoError(t, err, "finalization should leave the formal review as the only result")
			}
			if tt.repeat {
				require.NoError(t, submitter.SyncReviewSummary(context.Background(), request), "a retry after cleanup must preserve the same review without recreating a comment")
			}
			require.Equal(t, tt.expectedCalls, calls, "finalization should confirm the review before deleting only its own progress comment")
		})
	}
}

func TestGitHubSubmitter_SyncReviewSummaryRequiresBodyAndAppIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		appID         int64
		body          string
		expectedError string
	}{
		{name: "missing body", appID: 143, expectedError: "review body is required"},
		{name: "blank body", appID: 143, body: " \n\t ", expectedError: "review body is required"},
		{name: "unknown app identity", body: "Review complete.", expectedError: "GitHub app identity is required to finalize the review summary"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("invalid finalization must not make a GitHub request")
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()
			submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token", appID: tt.appID}, WithGitHubSubmitterBaseURL(server.URL))
			submitter.appID = tt.appID
			err := submitter.SyncReviewSummary(context.Background(), SyncReviewSummaryRequest{
				InstallationID: 99, Repository: "acme/repo", PullNumber: 42,
				ReviewID: 143, OutputKey: "review-output", Body: tt.body,
			})
			require.EqualError(t, err, tt.expectedError, "invalid finalization should preserve existing comments")
		})
	}
}

func TestGitHubSubmitter_EmitsInstallationTelemetry(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/repos/acme/repo/pulls/42/files", r.URL.Path, "file lookup should use the expected GitHub route")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Date", "Wed, 14 Oct 2026 20:00:00 GMT")
		require.NoError(t, json.NewEncoder(w).Encode([]PullRequestFile{}), "test response should encode")
	}))
	defer server.Close()

	var logs bytes.Buffer
	client := githubtelemetry.NewHTTPClient(time.Second, zerolog.New(&logs))
	submitter := NewGitHubSubmitter(
		&tokenStub{token: "fixture-unregistered-review-telemetry"},
		WithGitHubSubmitterBaseURL(server.URL),
		WithGitHubSubmitterHTTPClient(client),
	)

	beforeRequest := time.Now().UTC()
	files, err := submitter.ListPullRequestFiles(context.Background(), PullRequestFilesRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
	})

	afterRequest := time.Now().UTC()

	require.NoError(t, err, "file lookup should succeed")
	require.Equal(t, []PullRequestFile{}, files, "file lookup should preserve the empty GitHub response")
	var event map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &event), "GitHub telemetry should be valid JSON")
	timingKeys := []string{"github_request_started_at", "github_response_headers_at", "github_request_completed_at"}
	timings := make([]time.Time, len(timingKeys))
	previous := beforeRequest
	for i, key := range timingKeys {
		raw, ok := event[key].(string)
		require.True(t, ok, "request timing %s should be a precise timestamp", key)
		parsed, parseErr := time.Parse(time.RFC3339Nano, raw)
		require.NoError(t, parseErr, "request timing %s should use RFC3339 nanosecond precision", key)
		require.False(t, parsed.Before(previous), "request timing %s should follow its preceding transport milestone", key)
		require.False(t, parsed.After(afterRequest), "request timing %s should precede the caller receiving its result", key)
		timings[i] = parsed
		previous = parsed
		delete(event, key)
	}
	// Parsed timestamps use wall time; the duration retains Go's monotonic clock.
	require.InDelta(t, float64(timings[2].Sub(timings[0]).Microseconds())/1000, event["github_duration_ms"], 0.002, "request duration should cover outbound start through completed response observation within two microseconds of clock precision")
	delete(event, "github_duration_ms")
	require.Equal(t, map[string]any{
		"level":                                     "info",
		"message":                                   "github api request",
		"github_method":                             http.MethodGet,
		"github_route":                              "/repos/:owner/:repo/pulls/:id/files",
		"github_auth_type":                          githubtelemetry.AuthTypeAppInstallation,
		"github_status_code":                        float64(http.StatusOK),
		"github_status_class":                       "2xx",
		"github_result":                             "success",
		"github_rate_limited":                       false,
		"github_caller":                             "code_review",
		"github_repository":                         "acme/repo",
		"github_installation_id":                    float64(99),
		"github_timing_source":                      "host_transport",
		"github_token_correlation_status":           "unknown",
		"github_provider_date":                      "2026-10-14T20:00:00Z",
		"github_target_host_class":                  "other",
		"github_transport_write_attempts_observed":  float64(1),
		"github_transport_write_errors_observed":    float64(0),
		"github_transport_write_observation_cutoff": "request_summary",
		"github_transport_write_observation_status": "callbacks_observed",
	}, event, "submitter requests should emit bounded installation-scoped telemetry")
}

func TestGitHubSubmitterGraphQLDecoderRecoversOversizedSuccessfulProbe(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.September, 15, 12, 0, 0, 0, time.UTC)
	controller, err := ratelimit.NewController(ratelimit.Config{
		Mode: ratelimit.ModeEnforce, Environment: "test", AppID: 1, InstallationAllowlist: []int64{42},
		Logger: zerolog.Nop(), Now: func() time.Time { return now }, Owner: "submitter-graphql",
	})
	require.NoError(t, err, "controller should initialize")
	seed, err := controller.Before(context.Background(), ratelimit.Scope{InstallationID: 42})
	require.NoError(t, err, "seed request should be admitted")
	seedResult := controller.Observe(context.Background(), seed, ratelimit.Observation{
		StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"1"}},
	})
	now = seedResult.Deferral.RetryAt
	body := `{"data":{"padding":"` + strings.Repeat("x", 1<<20+4096) + `"}}`
	// The cooldown clock is virtual. The bounded in-memory transport and suite
	// timeout govern execution without a real client deadline racing decoding.
	client := githubtelemetry.NewControlledHTTPClient(0, zerolog.Nop(), controller, "code_review", roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	submitter := NewGitHubSubmitter(&tokenStub{token: "token"}, WithGitHubSubmitterHTTPClient(client))
	ctx := githubtelemetry.WithInstallationRequestMetadata(context.Background(), 42, "code_review")

	actual, err := submitter.doGitHubGraphQL(ctx, "token", "query { viewer { login } }", nil)
	require.NoError(t, err, "owned decoder should accept the complete oversized successful response")
	require.Equal(t, body, string(actual), "submitter should preserve the complete oversized response")
	permit, err := controller.Before(context.Background(), ratelimit.Scope{InstallationID: 42})
	require.NoError(t, err, "authoritative oversized success should close the recovery episode")
	require.False(t, permit.Probe, "recovered installation should admit ordinary work")
}

func TestGitHubSubmitter_SubmitReview(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		gotAuth    string
		gotPath    string
		gotPayload map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			if r.URL.Path == "/repos/acme/repo/pulls/42/reviews" {
				w.Header().Set("Content-Type", "application/json")
				_, err := w.Write([]byte(`[]`))
				require.NoError(t, err, "test response should report no existing marked review")
				return
			}
			require.Equal(t, "/repos/acme/repo/pulls/42/reviews/123/comments", r.URL.Path, "SubmitReview should fetch created review comments")
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`[{"id":456,"path":"src/auth/session.go","line":42,"body":"Check this edge case."}]`))
			require.NoError(t, err, "test response should write comments")
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotPayload), "request body should decode")
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"id":123,"html_url":"https://github.com/acme/repo/pull/42#pullrequestreview-123"}`))
		require.NoError(t, err, "test response should write")
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))

	result, err := submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		HeadSHA:        "abc123",
		OutputKey:      "review-output",
		Decision:       "approved",
		Body:           "143 Code Reviewer approved this PR",
		Comments: []SubmitReviewComment{
			{Path: "src/auth/session.go", Line: 42, Body: "Check this edge case."},
		},
	})

	require.NoError(t, err, "SubmitReview should post a GitHub review")
	require.Equal(t, int64(123), result.ID, "SubmitReview should return review id")
	require.Equal(t, "https://github.com/acme/repo/pull/42#pullrequestreview-123", result.URL, "SubmitReview should return review URL")
	require.Equal(t, "143 Code Reviewer approved this PR", result.Body, "SubmitReview should return the visible body persisted for future history updates")
	require.Equal(t, []SubmitReviewPostedComment{
		{ID: 456, Path: "src/auth/session.go", Line: 42, Body: "Check this edge case."},
	}, result.Comments, "SubmitReview should recover posted inline comment ids")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "Bearer ghs_token", gotAuth, "SubmitReview should use installation token")
	require.Equal(t, "/repos/acme/repo/pulls/42/reviews", gotPath, "SubmitReview should call pull review endpoint")
	require.Equal(t, "APPROVE", gotPayload["event"], "approved decision should map to GitHub approval event")
	require.Equal(t, "abc123", gotPayload["commit_id"], "SubmitReview should pin reviewed head SHA")
	require.Equal(t, withCodeReviewOutputMarker("143 Code Reviewer approved this PR", "review-output"), gotPayload["body"], "formal review should retain the complete final result and publication marker")
	comments, ok := gotPayload["comments"].([]any)
	require.True(t, ok, "comments should be an array")
	require.Len(t, comments, 1, "one inline comment should be submitted")
}

func TestGitHubSubmitter_SubmitReviewPreservesRateLimitResponse(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "29")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, err := w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		require.NoError(t, err, "test response should write the rate-limit body")
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))
	_, err := submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		HeadSHA:        "abc123",
		OutputKey:      "review-output",
		Decision:       SubmitReviewDecisionCommentOnly,
		Body:           "Review summary",
	})

	var apiErr *ghservice.GitHubAPIError
	require.ErrorAs(t, err, &apiErr, "SubmitReview should expose typed GitHub API errors through wrapped context")
	require.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode, "SubmitReview should preserve GitHub's response status")
	require.Equal(t, "29", apiErr.Header.Get("Retry-After"), "SubmitReview should preserve GitHub's retry delay")
	require.Equal(t, "0", apiErr.Header.Get("X-RateLimit-Remaining"), "SubmitReview should preserve GitHub's remaining budget")
}

func TestGitHubSubmitter_SubmitReviewReturnsExistingMarkedReview(t *testing.T) {
	t.Parallel()

	postCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/reviews":
			w.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(w).Encode([]map[string]any{{
				"id":       123,
				"html_url": "https://github.com/acme/repo/pull/42#pullrequestreview-123",
				"body":     codeReviewOutputMarker("review-output-key"),
			}})
			require.NoError(t, err, "test response should write existing review")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/reviews/123/comments":
			w.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(w).Encode([]map[string]any{{
				"id":   456,
				"path": "src/auth/session.go",
				"line": 42,
				"body": withCodeReviewFindingMarker("Check this edge case.", "finding-key"),
			}})
			require.NoError(t, err, "test response should write existing comments")
		case r.Method == http.MethodPost:
			postCalled = true
			http.Error(w, "unexpected post", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))

	result, err := submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		HeadSHA:        "abc123",
		OutputKey:      "review-output-key",
		Decision:       SubmitReviewDecisionApproved,
		Body:           "Done.",
		Comments: []SubmitReviewComment{
			{Path: "src/auth/session.go", Line: 42, Body: "Check this edge case.", DedupeKey: "finding-key"},
		},
	})

	require.NoError(t, err, "SubmitReview should reuse an existing marked review")
	require.False(t, postCalled, "SubmitReview should not create a duplicate review when the output marker already exists")
	require.Equal(t, int64(123), result.ID, "SubmitReview should return the existing review id")
	require.Equal(t, []SubmitReviewPostedComment{
		{ID: 456, Path: "src/auth/session.go", Line: 42, Body: withCodeReviewFindingMarker("Check this edge case.", "finding-key")},
	}, result.Comments, "SubmitReview should recover comments attached to the existing review")
}

func TestGitHubSubmitter_SubmitReviewUpdatesExistingAssessment(t *testing.T) {
	t.Parallel()

	previousDecidedAt := time.Date(2026, time.July, 22, 19, 14, 8, 0, time.FixedZone("PDT", -7*60*60))
	var (
		reviewUpdate  map[string]string
		commentUpdate map[string]string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/comments":
			w.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(w).Encode([]map[string]any{{
				"id": 456, "path": "src/auth/session.go", "line": 42,
				"body": withCodeReviewFindingMarker("Old finding.", codeReviewFindingMarkerKey("prior-output", "finding-key")),
			}})
			require.NoError(t, err, "test response should write prior inline comment")
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/repo/pulls/comments/456":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&commentUpdate), "inline update should decode")
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"id":456}`))
			require.NoError(t, err, "test response should write inline update")
		case r.Method == http.MethodPut && r.URL.Path == "/repos/acme/repo/pulls/42/reviews/143":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&reviewUpdate), "review update should decode")
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"id":143,"html_url":"https://github.com/acme/repo/pull/42#pullrequestreview-143"}`))
			require.NoError(t, err, "test response should write review update")
		default:
			http.Error(w, "unexpected request", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))
	footer := models.CodeReviewCommentFooter{
		DetailURL:          "https://143.test/code-reviews?session=updated",
		EvidenceRecheckURL: "https://143.test/code-reviews?recheck=updated",
	}
	result, err := submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID:    99,
		Repository:        "acme/repo",
		PullNumber:        42,
		HeadSHA:           "new-head",
		OutputKey:         "updated-output",
		PreviousOutputKey: "prior-output",
		ExistingReviewID:  143,
		ExistingReviewURL: "https://github.com/acme/repo/pull/42#pullrequestreview-143",
		Decision:          SubmitReviewDecisionCommentOnly,
		PreviousDecision:  SubmitReviewDecisionBlocked,
		PreviousDecidedAt: previousDecidedAt,
		PreviousBody:      "143 Code Reviewer did not approve this PR\n\nWhy: blocking findings remained.",
		Body:              models.WithCodeReviewCommentFooter("143 Code Reviewer did not approve this PR\n\nWhy: required checks are failing.", footer),
		Comments: []SubmitReviewComment{{
			Path: "src/auth/session.go", Line: 42, Body: "Updated finding.", DedupeKey: "finding-key",
		}},
	})

	require.NoError(t, err, "SubmitReview should update an existing GitHub assessment")
	require.Equal(t, int64(143), result.ID, "updated assessment should retain the original review id")
	require.Equal(t, "https://github.com/acme/repo/pull/42#pullrequestreview-143", result.URL, "updated assessment should retain the original review URL")
	expectedVisibleBody := "143 Code Reviewer did not approve this PR\n\nWhy: required checks are failing.\n\n" +
		codeReviewHistoryStartMarker + "\n<details>\n<summary>Review history</summary>\n\n" +
		"- <relative-time datetime=\"2026-07-23T02:14:08Z\">Jul 22, 2026 at 10:14 PM EDT</relative-time> — **Not approved — blocked**\n" +
		"\n</details>\n" + codeReviewHistoryEndMarker
	expectedVisibleBody = models.WithCodeReviewCommentFooter(expectedVisibleBody, footer)
	require.Equal(t, expectedVisibleBody, result.Body, "updated assessment should return the visible review body with prior decision history")
	require.Equal(t, withCodeReviewOutputMarker(expectedVisibleBody, "updated-output"), reviewUpdate["body"], "formal review update should retain the complete final result and publication marker")
	require.Equal(t, withCodeReviewFindingMarker("Updated finding.", "finding-key"), commentUpdate["body"], "matching prior inline finding should be updated in place with a stable reassessment marker")
	require.Equal(t, []SubmitReviewPostedComment{{
		ID: 456, Path: "src/auth/session.go", Line: 42,
		Body:      withCodeReviewFindingMarker("Updated finding.", "finding-key"),
		DedupeKey: "finding-key",
	}}, result.Comments, "updated assessment should return the reused inline comment")
}

func TestGitHubSubmitter_SubmitReviewPreservesExistingApproval(t *testing.T) {
	t.Parallel()

	previousDecidedAt := time.Date(2026, time.July, 28, 19, 14, 8, 0, time.UTC)
	var reviewUpdate map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/comments":
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`[]`))
			require.NoError(t, err, "test response should write no inline comments")
		case r.Method == http.MethodPut && r.URL.Path == "/repos/acme/repo/pulls/42/reviews/143":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&reviewUpdate), "approved review update should decode")
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"id":143,"html_url":"https://github.com/acme/repo/pull/42#pullrequestreview-143"}`))
			require.NoError(t, err, "test response should write the preserved review")
		default:
			http.Error(w, "unexpected approval-changing request", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))
	result, err := submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID:    99,
		Repository:        "acme/repo",
		PullNumber:        42,
		HeadSHA:           "same-head",
		OutputKey:         "post-approval-output",
		ExistingReviewID:  143,
		ExistingReviewURL: "https://github.com/acme/repo/pull/42#pullrequestreview-143",
		Decision:          SubmitReviewDecisionBlocked,
		PreviousDecision:  SubmitReviewDecisionApproved,
		PreviousDecidedAt: previousDecidedAt,
		PreviousBody:      "143 Code Reviewer approved this PR.",
		Body:              "143 Code Reviewer did not approve this follow-up review.",
	})

	require.NoError(t, err, "a non-approving follow-up should update the review without changing its approval state")
	require.Equal(t, int64(143), result.ID, "follow-up should retain the approved GitHub review id")
	require.Equal(t, map[string]any{
		"body": withCodeReviewOutputMarker(
			withCodeReviewHistory(
				"143 Code Reviewer did not approve this follow-up review.",
				"143 Code Reviewer approved this PR.",
				SubmitReviewDecisionApproved,
				previousDecidedAt,
			),
			"post-approval-output",
		),
	}, reviewUpdate, "follow-up should send only a body update and no approval-changing review event")
}

func TestGitHubSubmitter_SubmitReviewPromotesUpdatedAssessmentWithFormalApproval(t *testing.T) {
	t.Parallel()

	var (
		reviewUpdate  map[string]string
		approvalPost  map[string]any
		approvalPosts int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/comments":
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`[]`))
			require.NoError(t, err, "test response should write no inline comments")
		case r.Method == http.MethodPut && r.URL.Path == "/repos/acme/repo/pulls/42/reviews/143":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&reviewUpdate), "sticky review update should decode")
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"id":143,"html_url":"https://github.com/acme/repo/pull/42#pullrequestreview-143"}`))
			require.NoError(t, err, "test response should write sticky review update")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/reviews":
			w.Header().Set("Content-Type", "application/json")
			if approvalPosts == 0 {
				_, err := w.Write([]byte(`[]`))
				require.NoError(t, err, "test response should report no existing formal approval")
				break
			}
			err := json.NewEncoder(w).Encode([]map[string]any{{
				"id": 144, "html_url": "https://github.com/acme/repo/pull/42#pullrequestreview-144",
				"body": codeReviewOutputMarker("approved-output:formal-approval"),
			}})
			require.NoError(t, err, "test response should report the existing formal approval")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/reviews/144/comments":
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`[]`))
			require.NoError(t, err, "test response should report no formal approval comments")
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls/42/reviews":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&approvalPost), "formal approval request should decode")
			approvalPosts++
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"id":144,"html_url":"https://github.com/acme/repo/pull/42#pullrequestreview-144"}`))
			require.NoError(t, err, "test response should write formal approval")
		default:
			http.Error(w, "unexpected request", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))
	result, err := submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID:    99,
		Repository:        "acme/repo",
		PullNumber:        42,
		HeadSHA:           "new-head",
		OutputKey:         "approved-output",
		PreviousOutputKey: "prior-output",
		ExistingReviewID:  143,
		ExistingReviewURL: "https://github.com/acme/repo/pull/42#pullrequestreview-143",
		Decision:          SubmitReviewDecisionApproved,
		Body:              "143 Code Reviewer approved this PR.",
	})

	require.NoError(t, err, "passing reassessment should update the sticky assessment and submit a formal approval")
	require.Equal(t, int64(143), result.ID, "sticky assessment should remain the persisted review reference")
	require.Equal(t, withCodeReviewOutputMarker("143 Code Reviewer approved this PR.", "approved-output"), reviewUpdate["body"], "formal review update should retain the complete final result and publication marker")
	require.Equal(t, "APPROVE", approvalPost["event"], "passing reassessment should create a real GitHub approval")
	require.Equal(t, "new-head", approvalPost["commit_id"], "formal approval should target the reassessed head")
	require.Contains(t, approvalPost["body"], "143-code-review-output", "formal approval should carry a loop-suppression marker")
	_, err = submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID:    99,
		Repository:        "acme/repo",
		PullNumber:        42,
		HeadSHA:           "new-head",
		OutputKey:         "approved-output",
		PreviousOutputKey: "prior-output",
		ExistingReviewID:  143,
		ExistingReviewURL: "https://github.com/acme/repo/pull/42#pullrequestreview-143",
		Decision:          SubmitReviewDecisionApproved,
		Body:              "143 Code Reviewer approved this PR.",
	})
	require.NoError(t, err, "retry should reuse the marker-backed formal approval")
	require.Equal(t, 1, approvalPosts, "retry should not post a duplicate formal approval")
}

func TestIsCodeReviewAuthoredBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		body     string
		expected bool
	}{
		{name: "review summary marker", body: "result\n\n" + codeReviewOutputMarker("output"), expected: true},
		{name: "inline finding marker", body: withCodeReviewFindingMarker("finding", "key"), expected: true},
		{name: "rolling status marker", body: codeReviewStatusCommentMarker + "\n\nReviewing", expected: true},
		{name: "human review", body: "Please add a regression test.", expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expected, IsCodeReviewAuthoredBody(tt.body), "marker detection should classify review authorship")
		})
	}
}

func TestWithCodeReviewHistory(t *testing.T) {
	t.Parallel()

	firstDecisionAt := time.Date(2026, time.July, 20, 10, 30, 0, 0, time.UTC)
	secondDecisionAt := time.Date(2026, time.July, 21, 15, 45, 12, 0, time.UTC)
	legacyFirstHistory := codeReviewHistoryStartMarker + "\nHistory of 143 code reviews:\n" +
		"- `2026-07-20T10:30:00Z` — **Not approved — needs human review**\n" + codeReviewHistoryEndMarker
	firstHistory := codeReviewHistoryStartMarker + "\n<details>\n<summary>Review history</summary>\n\n" +
		"- <relative-time datetime=\"2026-07-20T10:30:00Z\">Jul 20, 2026 at 6:30 AM EDT</relative-time> — **Not approved — needs human review**\n" +
		"\n</details>\n" + codeReviewHistoryEndMarker
	tests := []struct {
		name         string
		body         string
		previousBody string
		decision     SubmitReviewDecision
		decidedAt    time.Time
		expected     string
	}{
		{
			name:         "leaves current body unchanged without a complete prior decision",
			body:         "Current assessment.",
			previousBody: "Prior assessment.",
			expected:     "Current assessment.",
		},
		{
			name:         "adds one timestamped line for the prior decision",
			body:         "Current assessment.",
			previousBody: "Prior assessment.",
			decision:     SubmitReviewDecisionNeedsHumanReview,
			decidedAt:    firstDecisionAt,
			expected:     "Current assessment.\n\n" + firstHistory,
		},
		{
			name:         "upgrades and preserves earlier history when another assessment replaces the comment",
			body:         "Newest assessment.",
			previousBody: "Prior assessment.\n\n" + legacyFirstHistory,
			decision:     SubmitReviewDecisionCommentOnly,
			decidedAt:    secondDecisionAt,
			expected: "Newest assessment.\n\n" + codeReviewHistoryStartMarker + "\n<details>\n<summary>Review history</summary>\n\n" +
				"- <relative-time datetime=\"2026-07-20T10:30:00Z\">Jul 20, 2026 at 6:30 AM EDT</relative-time> — **Not approved — needs human review**\n" +
				"- <relative-time datetime=\"2026-07-21T15:45:12Z\">Jul 21, 2026 at 11:45 AM EDT</relative-time> — **Not approved**\n" +
				"\n</details>\n" + codeReviewHistoryEndMarker,
		},
		{
			name:         "does not duplicate a legacy entry when publishing is retried",
			body:         "Current assessment.",
			previousBody: "Prior assessment.\n\n" + legacyFirstHistory,
			decision:     SubmitReviewDecisionNeedsHumanReview,
			decidedAt:    firstDecisionAt,
			expected:     "Current assessment.\n\n" + firstHistory,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual := withCodeReviewHistory(tt.body, tt.previousBody, tt.decision, tt.decidedAt)

			require.Equal(t, tt.expected, actual, "history rendering should preserve the current assessment and expected prior-decision lines")
		})
	}
}

func TestWithCodeReviewReassessmentHistory(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, time.August, 5, 20, 18, 7, 0, time.UTC)
	previousBody := "Previous assessment.\n\n" + codeReviewHistoryStartMarker + "\nPrevious 143 code reviews:\n" +
		"- `2026-08-05T18:30:56Z` — **Not approved — needs human review**\n" + codeReviewHistoryEndMarker

	actual := WithCodeReviewReassessmentHistory(
		previousBody,
		"a38531c4f6b35b0fbcfdf9d3457ed70c79f118c1",
		startedAt,
		"https://143.test/sessions/reassessment",
	)

	expected := "Previous assessment.\n\n" + codeReviewHistoryStartMarker + "\n<details>\n<summary>Review history</summary>\n\n" +
		"- <relative-time datetime=\"2026-08-05T18:30:56Z\">Aug 5, 2026 at 2:30 PM EDT</relative-time> — **Not approved — needs human review**\n" +
		"- <relative-time datetime=\"2026-08-05T20:18:07Z\">Aug 5, 2026 at 4:18 PM EDT</relative-time> — **Reassessment started** for `a38531c` — [Follow the review session](https://143.test/sessions/reassessment)\n" +
		"\n</details>\n" + codeReviewHistoryEndMarker
	require.Equal(t, expected, actual, "reassessment history should preserve completed decisions and include the active review's kickoff time, head, and session link")
}

func TestCodeReviewDecisionLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		decision SubmitReviewDecision
		expected string
	}{
		{name: "approved", decision: SubmitReviewDecisionApproved, expected: "Approved"},
		{name: "comment only", decision: SubmitReviewDecisionCommentOnly, expected: "Not approved"},
		{name: "needs human review", decision: SubmitReviewDecisionNeedsHumanReview, expected: "Not approved — needs human review"},
		{name: "blocked", decision: SubmitReviewDecisionBlocked, expected: "Not approved — blocked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual := codeReviewDecisionLabel(tt.decision)

			require.Equal(t, tt.expected, actual, "history should use an approval-oriented label for every decision")
		})
	}
}

func TestGitHubSubmitter_SubmitReviewUpdatesExistingMarkedInlineComment(t *testing.T) {
	t.Parallel()

	var (
		patchBody map[string]string
		postBody  map[string]any
	)
	outputKey := "review-output-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/reviews":
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`[]`))
			require.NoError(t, err, "test response should write no existing reviews")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/comments":
			w.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(w).Encode([]map[string]any{{
				"id":   456,
				"path": "src/auth/session.go",
				"line": 42,
				"body": withCodeReviewFindingMarker("Old body.", codeReviewFindingMarkerKey(outputKey, "finding-key")),
			}})
			require.NoError(t, err, "test response should write pull comments")
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/repo/pulls/comments/456":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&patchBody), "patch body should decode")
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"id":456}`))
			require.NoError(t, err, "test response should write patch response")
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls/42/reviews":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&postBody), "post body should decode")
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"id":123,"html_url":"https://github.com/acme/repo/pull/42#pullrequestreview-123"}`))
			require.NoError(t, err, "test response should write review")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/reviews/123/comments":
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`[]`))
			require.NoError(t, err, "test response should write no new comments")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))

	result, err := submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		HeadSHA:        "abc123",
		OutputKey:      outputKey,
		Decision:       SubmitReviewDecisionCommentOnly,
		Body:           "Review complete.",
		Comments: []SubmitReviewComment{
			{Path: "src/auth/session.go", Line: 42, Body: "New body.", DedupeKey: "finding-key"},
		},
	})

	require.NoError(t, err, "SubmitReview should update a matching marked inline comment")
	require.Equal(t, int64(123), result.ID, "SubmitReview should still submit the formal GitHub review")
	require.Equal(t, withCodeReviewOutputMarker("Review complete.", outputKey), postBody["body"], "formal review should retain the complete final result and publication marker")
	require.Equal(t, withCodeReviewFindingMarker("New body.", codeReviewFindingMarkerKey(outputKey, "finding-key")), patchBody["body"], "SubmitReview should update the stale inline comment body")
	require.NotContains(t, postBody, "comments", "SubmitReview should not post a duplicate inline comment when an existing marker was updated")
	require.Equal(t, []SubmitReviewPostedComment{
		{ID: 456, Path: "src/auth/session.go", Line: 42, Body: withCodeReviewFindingMarker("New body.", codeReviewFindingMarkerKey(outputKey, "finding-key")), DedupeKey: "finding-key"},
	}, result.Comments, "SubmitReview should return the existing updated comment id with the original finding key")
}

func TestGitHubSubmitter_SubmitReviewDoesNotReuseMarkedInlineCommentFromDifferentOutput(t *testing.T) {
	t.Parallel()

	var (
		patchCalled bool
		postBody    map[string]any
	)
	outputKey := "new-output-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/reviews":
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`[]`))
			require.NoError(t, err, "test response should write no existing reviews")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/comments":
			w.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(w).Encode([]map[string]any{{
				"id":   456,
				"path": "src/auth/session.go",
				"line": 42,
				"body": withCodeReviewFindingMarker("Old body.", codeReviewFindingMarkerKey("old-output-key", "finding-key")),
			}})
			require.NoError(t, err, "test response should write pull comments")
		case r.Method == http.MethodPatch:
			patchCalled = true
			http.Error(w, "unexpected patch", http.StatusInternalServerError)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls/42/reviews":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&postBody), "post body should decode")
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"id":123,"html_url":"https://github.com/acme/repo/pull/42#pullrequestreview-123"}`))
			require.NoError(t, err, "test response should write review")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls/42/reviews/123/comments":
			w.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(w).Encode([]map[string]any{{
				"id":   789,
				"path": "src/auth/session.go",
				"line": 42,
				"body": withCodeReviewFindingMarker("New body.", codeReviewFindingMarkerKey(outputKey, "finding-key")),
			}})
			require.NoError(t, err, "test response should write created review comments")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))

	result, err := submitter.SubmitReview(context.Background(), SubmitReviewRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		HeadSHA:        "abc123",
		OutputKey:      outputKey,
		Decision:       SubmitReviewDecisionCommentOnly,
		Body:           "Review complete.",
		Comments: []SubmitReviewComment{
			{Path: "src/auth/session.go", Line: 42, Body: "New body.", DedupeKey: "finding-key"},
		},
	})

	require.NoError(t, err, "SubmitReview should post a fresh inline comment when only old-output markers exist")
	require.False(t, patchCalled, "SubmitReview should not patch comments marked for a different review output")
	require.Equal(t, withCodeReviewOutputMarker("Review complete.", outputKey), postBody["body"], "formal review should retain the complete final result and publication marker")
	comments, ok := postBody["comments"].([]any)
	require.True(t, ok, "new review payload should include inline comments")
	require.Len(t, comments, 1, "new review payload should include the finding for the new output")
	require.Equal(t, []SubmitReviewPostedComment{
		{ID: 789, Path: "src/auth/session.go", Line: 42, Body: withCodeReviewFindingMarker("New body.", codeReviewFindingMarkerKey(outputKey, "finding-key")), DedupeKey: "finding-key"},
	}, result.Comments, "SubmitReview should return the newly posted comment with the original finding key")
}

func TestGitHubSubmitter_ListPullRequestFiles(t *testing.T) {
	t.Parallel()

	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`[
			{"filename":"internal/api/router.go","additions":10,"deletions":2,"status":"modified"},
			{"filename":"go.mod","additions":1,"deletions":0,"status":"modified"}
		]`))
		require.NoError(t, err, "test response should write")
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))

	files, err := submitter.ListPullRequestFiles(context.Background(), PullRequestFilesRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
	})

	require.NoError(t, err, "ListPullRequestFiles should load changed files from GitHub")
	require.Equal(t, "/repos/acme/repo/pulls/42/files?per_page=100", gotPath, "ListPullRequestFiles should call the GitHub files endpoint")
	require.Equal(t, []PullRequestFile{
		{Filename: "internal/api/router.go", Additions: 10, Deletions: 2, Status: "modified"},
		{Filename: "go.mod", Additions: 1, Deletions: 0, Status: "modified"},
	}, files, "ListPullRequestFiles should decode file stats")
}

func TestGitHubSubmitter_ListReviewContextPaginatesGraphQLConnections(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		gotPayloads []map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/graphql", r.URL.Path, "ListReviewContext should call the GraphQL endpoint")
		require.Equal(t, "Bearer ghs_token", r.Header.Get("Authorization"), "ListReviewContext should authenticate with installation token")

		var payload struct {
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload), "GraphQL request body should decode")

		mu.Lock()
		gotPayloads = append(gotPayloads, payload.Variables)
		pageNumber := len(gotPayloads)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch pageNumber {
		case 1:
			require.Nil(t, payload.Variables["threadCursor"], "first page should not send a review thread cursor")
			require.Nil(t, payload.Variables["reviewCursor"], "first page should not send a reviews cursor")
			_, err := w.Write([]byte(`{
				"data": {"repository": {"pullRequest": {
					"reviewThreads": {
						"nodes": [
							{"isResolved": false, "comments": {"nodes": [
								{"author": {"login": "alice"}, "pullRequestReview": null}
							]}}
						],
						"pageInfo": {"hasNextPage": true, "endCursor": "thread-page-1"}
					},
					"reviews": {
						"nodes": [
							{"state": "CHANGES_REQUESTED", "author": {"login": "143-code-reviewer"}}
						],
						"pageInfo": {"hasNextPage": true, "endCursor": "review-page-1"}
					}
				}}}
			}`))
			require.NoError(t, err, "test response should write first page")
		case 2:
			require.Equal(t, "thread-page-1", payload.Variables["threadCursor"], "second page should advance review thread cursor")
			require.Equal(t, "review-page-1", payload.Variables["reviewCursor"], "second page should advance reviews cursor")
			_, err := w.Write([]byte(`{
				"data": {"repository": {"pullRequest": {
					"reviewThreads": {
						"nodes": [
							{"isResolved": true, "comments": {"nodes": [
								{"author": {"login": "bob"}, "pullRequestReview": null}
							]}},
							{"isResolved": false, "comments": {"nodes": [
								{"author": {"login": "143-code-reviewer"}, "pullRequestReview": null}
							]}}
						],
						"pageInfo": {"hasNextPage": false, "endCursor": "thread-page-2"}
					},
					"reviews": {
						"nodes": [
							{"state": "CHANGES_REQUESTED", "author": {"login": "bob"}},
							{"state": "APPROVED", "author": {"login": "alice"}}
						],
						"pageInfo": {"hasNextPage": false, "endCursor": "review-page-2"}
					}
				}}}
			}`))
			require.NoError(t, err, "test response should write second page")
		default:
			http.Error(w, "unexpected GraphQL page", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))

	ctx, err := submitter.ListReviewContext(context.Background(), ReviewContextRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		BotLogins:      []string{"143-code-reviewer"},
	})

	require.NoError(t, err, "ListReviewContext should paginate GitHub review context")
	require.Equal(t, ReviewContext{UnresolvedHumanThreads: 1, BlockingHumanReviews: 1}, ctx, "ListReviewContext should aggregate only human blockers across all pages")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, gotPayloads, 2, "ListReviewContext should stop after both GraphQL connections are exhausted")
}

func TestGitHubSubmitter_RemoveRequestedReviewers(t *testing.T) {
	t.Parallel()

	var (
		gotPath    string
		gotPayload map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotPayload), "request body should decode")
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{}`))
		require.NoError(t, err, "test response should write")
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))

	err := submitter.RemoveRequestedReviewers(context.Background(), RequestedReviewersRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		Reviewers:      []string{"143-code-reviewer"},
		TeamReviewers:  []string{"ai-reviewers"},
	})

	require.NoError(t, err, "RemoveRequestedReviewers should remove stale reviewer requests")
	require.Equal(t, "/repos/acme/repo/pulls/42/requested_reviewers", gotPath, "RemoveRequestedReviewers should call requested reviewers endpoint")
	require.Equal(t, []any{"143-code-reviewer"}, gotPayload["reviewers"], "RemoveRequestedReviewers should include user reviewers")
	require.Equal(t, []any{"ai-reviewers"}, gotPayload["team_reviewers"], "RemoveRequestedReviewers should include team reviewers")
}

func TestGitHubSubmitter_RemoveRequestedReviewersIncludesEmptyReviewersForTeamOnlyRemoval(t *testing.T) {
	t.Parallel()

	var gotPayload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotPayload), "request body should decode")
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{}`))
		require.NoError(t, err, "test response should write")
	}))
	defer server.Close()

	submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"}, WithGitHubSubmitterBaseURL(server.URL))

	err := submitter.RemoveRequestedReviewers(context.Background(), RequestedReviewersRequest{
		InstallationID: 99,
		Repository:     "acme/repo",
		PullNumber:     42,
		TeamReviewers:  []string{"ai-reviewers"},
	})

	require.NoError(t, err, "RemoveRequestedReviewers should remove a team-only review request")
	require.Equal(t, []any{}, gotPayload["reviewers"], "RemoveRequestedReviewers should include the required empty reviewers array")
	require.Equal(t, []any{"ai-reviewers"}, gotPayload["team_reviewers"], "RemoveRequestedReviewers should include team reviewers")
}

func TestGitHubSubmitter_SubmitReviewRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		req  SubmitReviewRequest
	}{
		{
			name: "missing installation id",
			req: SubmitReviewRequest{
				Repository: "acme/repo",
				PullNumber: 42,
				HeadSHA:    "abc123",
				OutputKey:  "review-output",
				Decision:   SubmitReviewDecisionCommentOnly,
			},
		},
		{
			name: "missing head sha",
			req: SubmitReviewRequest{
				InstallationID: 99,
				Repository:     "acme/repo",
				PullNumber:     42,
				OutputKey:      "review-output",
				Decision:       SubmitReviewDecisionCommentOnly,
			},
		},
		{
			name: "missing output key",
			req: SubmitReviewRequest{
				InstallationID: 99,
				Repository:     "acme/repo",
				PullNumber:     42,
				HeadSHA:        "abc123",
				Decision:       SubmitReviewDecisionCommentOnly,
			},
		},
		{
			name: "unknown decision",
			req: SubmitReviewRequest{
				InstallationID: 99,
				Repository:     "acme/repo",
				PullNumber:     42,
				HeadSHA:        "abc123",
				OutputKey:      "review-output",
				Decision:       "dismiss",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			submitter := NewGitHubSubmitter(&tokenStub{token: "ghs_token"})
			_, err := submitter.SubmitReview(context.Background(), tt.req)
			require.Error(t, err, "SubmitReview should reject invalid input before calling GitHub")
		})
	}
}

type tokenStub struct {
	token string
	appID int64
}

func (s *tokenStub) GetInstallationToken(context.Context, int64) (string, error) {
	return s.token, nil
}

func (s *tokenStub) GitHubAppID() int64 {
	if s.appID > 0 {
		return s.appID
	}
	return 143
}

func TestGitHubSubmitterRequestErrorsPreserveCallerContext(t *testing.T) {
	t.Parallel()

	requests := []struct {
		name string
		call func(context.Context, *GitHubSubmitter) error
	}{
		{
			name: "REST read",
			call: func(ctx context.Context, submitter *GitHubSubmitter) error {
				var target any
				_, err := submitter.getGitHubJSONPage(ctx, "token", "/repos/acme/repo", &target)
				return err
			},
		},
		{
			name: "GraphQL",
			call: func(ctx context.Context, submitter *GitHubSubmitter) error {
				_, err := submitter.doGitHubGraphQL(ctx, "token", "query { viewer { login } }", nil)
				return err
			},
		},
		{
			name: "REST mutation",
			call: func(ctx context.Context, submitter *GitHubSubmitter) error {
				return submitter.updateReviewComment(ctx, "token", "acme", "repo", 123, "updated comment")
			},
		},
	}
	failures := []struct {
		name              string
		clientTimeout     time.Duration
		callerDeadline    bool
		cancelCaller      bool
		expectedCause     error
		expectedCallerErr error
		expected          ghservice.RetryClassification
	}{
		{
			name: "caller deadline before headers", callerDeadline: true,
			expectedCause: context.DeadlineExceeded, expectedCallerErr: context.DeadlineExceeded,
		},
		{
			name: "caller cancellation before headers", cancelCaller: true,
			expectedCause: context.Canceled, expectedCallerErr: context.Canceled,
		},
		{
			name: "client timeout with live caller", clientTimeout: 10 * time.Millisecond,
			expectedCause: context.DeadlineExceeded, expected: ghservice.RetryClassification{Retryable: true},
		},
	}
	for _, request := range requests {
		t.Run(request.name, func(t *testing.T) {
			t.Parallel()
			for _, failure := range failures {
				t.Run(failure.name, func(t *testing.T) {
					t.Parallel()

					ctx, cancel := context.WithCancel(context.Background())
					if failure.callerDeadline {
						cancel()
						ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
					}
					t.Cleanup(cancel)
					client := &http.Client{
						Timeout: failure.clientTimeout,
						Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
							if failure.cancelCaller {
								cancel()
							}
							<-req.Context().Done()
							return nil, req.Context().Err()
						}),
					}
					submitter := NewGitHubSubmitter(&tokenStub{token: "token"}, WithGitHubSubmitterHTTPClient(client))

					err := request.call(ctx, submitter)
					require.ErrorIs(t, err, failure.expectedCause, "submitter errors should preserve the transport cancellation or deadline cause")
					var requestErr *ghservice.GitHubRequestError
					require.ErrorAs(t, err, &requestErr, "submitter HTTP failures should retain caller context provenance before headers")
					require.Equal(t, failure.expectedCallerErr, requestErr.CallerContextErr, "only caller termination should stop durable recovery")
					require.Equal(t, failure.expectedCallerErr, ctx.Err(), "client timeout should leave the caller context live")
					require.Equal(t, failure.expected, ghservice.ClassifyRetry(err, time.Now()), "submitter retry classification should distinguish caller and client timeouts")

					cancel()
					require.Equal(t, failure.expected, ghservice.ClassifyRetry(fmt.Errorf("recover GitHub submission: %w", err), time.Now()), "later context cleanup and wrapping should preserve the captured timeout provenance")
				})
			}
		})
	}
}
