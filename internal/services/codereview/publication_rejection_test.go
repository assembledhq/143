package codereview

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	ghservice "github.com/assembledhq/143/internal/services/github"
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
		noFormalPost   bool
		writes         []string
	}{
		{name: "new review rejected", failAt: 1, status: 422, rejected: true, writes: []string{"POST /repos/acme/repo/pulls/2/reviews"}},
		{name: "new review server error", failAt: 1, status: 503, writes: []string{"POST /repos/acme/repo/pulls/2/reviews"}},
		{name: "inline rejected", existing: true, failAt: 1, status: 422, rejected: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments"}},
		{name: "second inline rejected after first posted", existing: true, failAt: 2, status: 422, rejected: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments", "POST /repos/acme/repo/pulls/2/comments"}},
		{name: "inline response lost", existing: true, failAt: 1, transportError: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments"}},
		{name: "inline server error", existing: true, failAt: 1, status: 503, writes: []string{"POST /repos/acme/repo/pulls/2/comments"}},
		{name: "summary rejected", existing: true, failAt: 3, status: 422, rejected: true, noFormalPost: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments", "POST /repos/acme/repo/pulls/2/comments", "PUT /repos/acme/repo/pulls/2/reviews/10"}},
		{name: "rolling summary response lost before approval", existing: true, failAt: 3, transportError: true, noFormalPost: true, writes: []string{"POST /repos/acme/repo/pulls/2/comments", "POST /repos/acme/repo/pulls/2/comments", "PUT /repos/acme/repo/pulls/2/reviews/10"}},
		{name: "approval rejected after summary published stays uncertain", existing: true, failAt: 4, status: 422, writes: []string{"POST /repos/acme/repo/pulls/2/comments", "POST /repos/acme/repo/pulls/2/comments", "PUT /repos/acme/repo/pulls/2/reviews/10", "POST /repos/acme/repo/pulls/2/reviews"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var writes []string
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				status, body := 200, "[]"
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews/10") {
					body = `{"id":10,"user":{"type":"Bot"},"performed_via_github_app":{"id":143}}`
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
			req := SubmitReviewRequest{InstallationID: 1, Repository: "acme/repo", PullNumber: 2, HeadSHA: "head", OutputKey: "new-output", Decision: SubmitReviewDecisionApproved, Body: "summary", RequirePublicationReceipt: true}
			if tt.existing {
				req.ExistingReviewID = 10
				req.Comments = []SubmitReviewComment{{Path: "file.go", Line: 1, Body: "first", DedupeKey: "first"}, {Path: "file.go", Line: 2, Body: "second", DedupeKey: "second"}}
			}
			_, err := s.SubmitReview(context.Background(), req)
			require.Error(t, err, "the simulated publication failure must reach the controller")
			require.Equal(t, tt.rejected, errors.Is(err, ErrReviewPublicationRejected), "only definitive rejection before summary publication can clear this attempt's uncertainty")
			require.Equal(t, tt.noFormalPost, errors.Is(err, ErrReviewFormalApprovalNotAttempted), "a summary update failure is insufficient to infer a summary write or a formal approval send")
			require.Equal(t, tt.writes, writes, "publication must stop at the failed stage")
			if !tt.transportError {
				var apiErr *ghservice.GitHubAPIError
				require.ErrorAs(t, err, &apiErr, "the original GitHub error must remain available to retry classification")
				require.Equal(t, tt.status, apiErr.StatusCode, "preserve the provider rejection status")
			}
		})
	}
}

func TestSubmitReviewClassifiesReadsBeforeFirstMutation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		rollingID  int64
		failedPath string
		wantUnsent bool
	}{
		{name: "new review discovery", failedPath: "/reviews", wantUnsent: true},
		{name: "rolling summary ownership", rollingID: 10, failedPath: "/reviews/10", wantUnsent: true},
		{name: "rolling inline discovery", rollingID: 10, failedPath: "/comments", wantUnsent: true},
		{name: "formal approval discovery after rolling summary update", rollingID: 10, failedPath: "/reviews"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mutated := false
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, "[]"
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, tt.failedPath):
					status, body = http.StatusTooManyRequests, `{"message":"please retry later"}`
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews/10"):
					body = `{"id":10,"user":{"type":"Bot"},"performed_via_github_app":{"id":143}}`
				case r.Method == http.MethodPut:
					mutated, body = true, `{"id":10}`
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			publisher := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(client))
			request := SubmitReviewRequest{InstallationID: 1, Repository: "example/repo", PullNumber: 2, OutputKey: "output", HeadSHA: "head", ExistingReviewID: tt.rollingID, Decision: SubmitReviewDecisionApproved}
			if tt.failedPath == "/comments" {
				request.Comments = []SubmitReviewComment{{Path: "synthetic.go", Line: 4, Body: "Finding", DedupeKey: "finding"}}
			}
			_, err := publisher.SubmitReview(t.Context(), request)
			require.Equal(t, tt.wantUnsent, errors.Is(err, ErrReviewPublicationNotAttempted), "only a read failure before the first mutation proves this attempt unsent")
			require.Equal(t, !tt.wantUnsent, mutated, "the provider should see the expected mutation boundary")
			var apiErr *ghservice.GitHubAPIError
			require.ErrorAs(t, err, &apiErr, "preserve the original error for retry handling")
			require.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode, "preserve the HTTP status")
		})
	}
}
