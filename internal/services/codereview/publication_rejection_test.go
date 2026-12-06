package codereview

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/assembledhq/143/internal/services/github/ratelimit"
	"github.com/stretchr/testify/require"
)

func TestSubmitReviewPublicationRejection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		existing       bool
		failAt         int
		status         int
		transportError bool
		rejected       bool
		readFails      string
		tokenFails     bool
		writes         []string
	}{
		{name: "new review rejected", failAt: 1, status: 422, rejected: true, writes: []string{"POST /repos/acme/repo/pulls/2/reviews"}},
		{name: "new review server error", failAt: 1, status: 503, writes: []string{"POST /repos/acme/repo/pulls/2/reviews"}},
		{name: "inline rejected", existing: true, failAt: 1, status: 422, rejected: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments"}},
		{name: "second inline rejected after first posted", existing: true, failAt: 2, status: 422, rejected: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments", "POST /repos/acme/repo/pulls/2/comments"}},
		{name: "inline response lost", existing: true, failAt: 1, transportError: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments"}},
		{name: "inline server error", existing: true, failAt: 1, status: 503, writes: []string{"POST /repos/acme/repo/pulls/2/comments"}},
		{name: "summary rejected", existing: true, failAt: 3, status: 422, rejected: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments", "POST /repos/acme/repo/pulls/2/comments", "PUT /repos/acme/repo/pulls/2/reviews/10"}},
		{name: "approval rejected after summary published stays uncertain", existing: true, failAt: 4, status: 422, writes: []string{"POST /repos/acme/repo/pulls/2/comments", "POST /repos/acme/repo/pulls/2/comments", "PUT /repos/acme/repo/pulls/2/reviews/10", "POST /repos/acme/repo/pulls/2/reviews"}},
		{name: "token lookup fails before any write", tokenFails: true, transportError: true},
		{name: "review list fails before any write", readFails: "/repos/acme/repo/pulls/2/reviews", status: 503},
		{name: "incremental comment list fails before any write", existing: true, readFails: "/repos/acme/repo/pulls/2/comments", status: 503},
		{name: "fresh review comment list fails before any write", readFails: "/repos/acme/repo/pulls/2/comments", status: 503},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var writes []string
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				status, body := 200, "[]"
				if r.Method == http.MethodGet && r.URL.Path == tt.readFails {
					status, body = tt.status, `{"message":"Preflight lookup failed"}`
				}
				if r.Method != http.MethodGet {
					writes = append(writes, r.Method+" "+r.URL.Path)
					status, body = 200, `{"id":10,"html_url":"https://github.test/review/10"}`
					if len(writes) == tt.failAt {
						if tt.transportError {
							return nil, io.ErrUnexpectedEOF
						}
						status, body = tt.status, `{"message":"Validation Failed"}`
					}
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			s := NewGitHubSubmitter(&tokenStub{token: "test"}, WithGitHubSubmitterHTTPClient(client))
			if tt.tokenFails {
				s.tokens = failedPublicationToken{}
			}
			req := SubmitReviewRequest{InstallationID: 1, Repository: "acme/repo", PullNumber: 2, HeadSHA: "head", OutputKey: "new-output", Decision: SubmitReviewDecisionApproved, Body: "summary", RequirePublicationReceipt: true}
			if tt.existing {
				req.ExistingReviewID = 10
			}
			if tt.existing || strings.HasSuffix(tt.readFails, "/comments") {
				req.Comments = []SubmitReviewComment{{Path: "file.go", Line: 1, Body: "first", DedupeKey: "first"}, {Path: "file.go", Line: 2, Body: "second", DedupeKey: "second"}}
			}
			_, err := s.SubmitReview(context.Background(), req)
			require.Error(t, err, "the simulated publication failure must reach the controller")
			require.Equal(t, tt.rejected, errors.Is(err, ErrReviewPublicationRejected), "only definitive rejection before summary publication can clear this attempt's uncertainty")
			require.Equal(t, tt.tokenFails || tt.readFails != "", errors.Is(err, ErrReviewPublicationNotStarted), "only a provable pre-write failure may release a fresh intent")
			require.Equal(t, tt.writes, writes, "publication must stop at the failed stage")
			if !tt.transportError {
				var apiErr *ghservice.GitHubAPIError
				require.ErrorAs(t, err, &apiErr, "the original GitHub error must remain available to retry classification")
				require.Equal(t, tt.status, apiErr.StatusCode, "preserve the provider rejection status")
			}
		})
	}
}

func TestSubmitReviewLocalMutationDeferral(t *testing.T) {
	t.Parallel()

	const (
		reviewPost = "POST /repos/acme/repo/pulls/2/reviews"
		inlinePost = "POST /repos/acme/repo/pulls/2/comments"
		inlineEdit = "PATCH /repos/acme/repo/pulls/comments/21"
		summaryPut = "PUT /repos/acme/repo/pulls/2/reviews/10"
	)
	tests := []struct {
		name         string
		existing     bool
		inline       bool
		stagedInline bool
		outbound429  bool
		attempts     []string
		outbound     []string
		notStarted   bool
	}{
		{name: "new formal review deferred after marker preflight", attempts: []string{reviewPost}, notStarted: true},
		{name: "first inline create deferred", existing: true, inline: true, attempts: []string{inlinePost}, notStarted: true},
		{name: "first inline edit deferred", inline: true, stagedInline: true, attempts: []string{inlineEdit}, notStarted: true},
		{name: "new review deferred after inline edit", inline: true, stagedInline: true, attempts: []string{inlineEdit, reviewPost}, outbound: []string{inlineEdit}},
		{name: "first summary update deferred", existing: true, attempts: []string{summaryPut}, notStarted: true},
		{name: "summary deferred after inline create", existing: true, inline: true, attempts: []string{inlinePost, summaryPut}, outbound: []string{inlinePost}},
		{name: "formal approval deferred after summary update", existing: true, attempts: []string{summaryPut, reviewPost}, outbound: []string{summaryPut}},
		{name: "controller metadata on an outbound throttle remains uncertain", outbound429: true, attempts: []string{reviewPost}, outbound: []string{reviewPost}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			request := SubmitReviewRequest{InstallationID: 1, Repository: "acme/repo", PullNumber: 2, HeadSHA: "head", OutputKey: "output", Decision: SubmitReviewDecisionApproved, Body: "summary", RequirePublicationReceipt: true}
			if tt.existing {
				request.ExistingReviewID = 10
			}
			if tt.inline {
				request.Comments = []SubmitReviewComment{{Path: "file.go", Line: 1, Body: "updated finding", DedupeKey: "finding"}}
			}
			retryAt := time.Date(2026, time.December, 5, 13, 0, 0, 0, time.UTC)
			deferral := &ratelimit.Deferral{InstallationID: 1, RetryAt: retryAt}
			var attempts, outbound []string
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				body := "[]"
				if r.Method == http.MethodGet && tt.stagedInline && strings.HasSuffix(r.URL.Path, "/comments") {
					existing := []githubReviewCommentItem{{ID: 21, Path: "file.go", Line: 1, Body: withCodeReviewFindingMarker("prior finding", codeReviewFindingMarkerKey(request.OutputKey, "finding"))}}
					raw, err := json.Marshal(existing)
					require.NoError(t, err, "encode the already-staged inline finding")
					body = string(raw)
				}
				if r.Method != http.MethodGet {
					route := r.Method + " " + r.URL.Path
					attempts = append(attempts, route)
					if len(attempts) == len(tt.attempts) && !tt.outbound429 {
						return nil, deferral
					}
					outbound = append(outbound, route)
					if tt.outbound429 {
						return nil, &ratelimit.ControlledError{
							Err: &ghservice.GitHubAPIError{StatusCode: http.StatusTooManyRequests}, Deferral: *deferral,
						}
					}
					body = `{"id":10,"html_url":"https://github.test/review/10"}`
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			submitter := NewGitHubSubmitter(&tokenStub{token: "test"}, WithGitHubSubmitterHTTPClient(client))
			_, err := submitter.SubmitReview(context.Background(), request)
			require.Error(t, err, "deferral must propagate for retry")
			require.Equal(t, tt.notStarted, errors.Is(err, ErrReviewPublicationNotStarted), "only local deferral before every outbound mutation can release the intent")
			require.Equal(t, tt.attempts, attempts, "submission must stop at the deferred call")
			require.Equal(t, tt.outbound, outbound, "a local deferral should never be counted as a provider write")
			retry, ok := ratelimit.AsDeferral(err)
			require.True(t, ok, "retry must retain controller rate-limit metadata")
			require.Equal(t, retryAt, retry.RetryAt, "retry must preserve the shared cooldown deadline")
		})
	}
}

type failedPublicationToken struct{}

func (failedPublicationToken) GetInstallationToken(context.Context, int64) (string, error) {
	return "", io.ErrUnexpectedEOF
}
