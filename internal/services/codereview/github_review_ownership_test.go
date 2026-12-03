package codereview

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/stretchr/testify/require"
)

func TestReceiptLookupRequiresGitHubAppAndRecordedReview(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		rollingID      int64
		receiptID      int64
		decision       SubmitReviewDecision
		reviews        []githubReviewListItem
		wantID         int64
		wantApprovalID int64
	}{
		{
			name: "standalone result skips unrelated reviews", decision: SubmitReviewDecisionNeedsHumanReview,
			reviews: []githubReviewListItem{
				{ID: 1, User: githubReviewAuthor{Login: "teammate", Type: "User"}, App: githubAppIdentity{ID: 143}},
				{ID: 2, User: githubReviewAuthor{Login: "other[bot]", Type: "Bot"}, App: githubAppIdentity{ID: 543}},
				{ID: 4, Body: "quoted marker\n" + codeReviewOutputMarker("output") + "\nend of quotation", User: githubReviewAuthor{Login: "reviewer[bot]", Type: "Bot"}},
				{ID: 3, User: githubReviewAuthor{Login: "reviewer[bot]", Type: "Bot"}},
			}, wantID: 3,
		},
		{
			name: "rolling probe accepts only the recorded summary", rollingID: 9, decision: SubmitReviewDecisionCommentOnly,
			reviews: []githubReviewListItem{
				{ID: 7, User: githubReviewAuthor{Login: "reviewer[bot]", Type: "Bot"}},
				{ID: 9, CommitID: "original-head", User: githubReviewAuthor{Login: "reviewer[bot]", Type: "Bot"}},
			}, wantID: 9,
		},
		{
			name: "stored standalone receipt requires its recorded ID", receiptID: 9, decision: SubmitReviewDecisionCommentOnly,
			reviews: []githubReviewListItem{{ID: 7, User: githubReviewAuthor{Login: "reviewer[bot]", Type: "Bot"}}},
		},
		{
			name: "standalone receipt requires its original commit", receiptID: 9, decision: SubmitReviewDecisionCommentOnly,
			reviews: []githubReviewListItem{{ID: 9, CommitID: "another-head", User: githubReviewAuthor{Login: "reviewer[bot]", Type: "Bot"}}},
		},
		{
			name: "separate formal approval needs bot provenance", rollingID: 9, decision: SubmitReviewDecisionApproved,
			reviews: []githubReviewListItem{
				{ID: 9, User: githubReviewAuthor{Login: "reviewer[bot]", Type: "Bot"}},
				{ID: 10, State: "APPROVED", User: githubReviewAuthor{Login: "teammate", Type: "User"}},
				{ID: 11, State: "APPROVED", User: githubReviewAuthor{Login: "reviewer[bot]", Type: "Bot"}},
			}, wantID: 9, wantApprovalID: 11,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for i := range tt.reviews {
				review := &tt.reviews[i]
				key := "output"
				if review.State == "APPROVED" {
					key += ":formal-approval"
				}
				if review.Body == "" {
					review.Body = withCodeReviewOutputMarker("Previously published body.", key)
				}
				if review.CommitID == "" {
					review.CommitID = "head"
				}
			}
			reviews, err := json.Marshal(tt.reviews)
			require.NoError(t, err, "encode provider review objects")
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodGet, r.Method, "a receipt lookup must be read-only")
				body := "[]"
				if strings.HasSuffix(r.URL.Path, "/reviews") {
					body = string(reviews)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			submitter := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterAppSlug("reviewer"), WithGitHubSubmitterHTTPClient(client))
			req := SubmitReviewRequest{InstallationID: 1, Repository: "example/repo", PullNumber: 2, OutputKey: "output", HeadSHA: "head", ExistingReviewID: tt.rollingID, ExpectedReviewID: tt.receiptID, Decision: tt.decision}
			receipt, found, err := submitter.ReconcileAssessmentPublication(t.Context(), req)
			require.NoError(t, err, "look up the staged publication within its PR")
			require.Equal(t, tt.wantID > 0, found, "only the intended App publication can confirm the attempt")
			if found {
				require.Equal(t, tt.wantID, receipt.ID, "retain the expected review ID")
				require.Equal(t, withCodeReviewOutputMarker("Previously published body.", "output"), receipt.ProviderBody, "preserve the actual GitHub summary for historical recovery")
			}
			if tt.wantApprovalID != 0 {
				require.Equal(t, &tt.wantApprovalID, receipt.FormalApprovalID, "retain the App's formal approval ID")
			}
		})
	}
}

type receiptInstallationTokenStub struct {
	tokenStub
	details ghservice.InstallationDetails
}

func (s *receiptInstallationTokenStub) GetInstallationDetails(context.Context, int64) (ghservice.InstallationDetails, error) {
	return s.details, nil
}

func TestReviewOwnershipResolvesOptionalAppSlug(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		details ghservice.InstallationDetails
		login   string
		want    bool
		wantErr bool
	}{
		{name: "configured installation confirms bot login", details: ghservice.InstallationDetails{ID: 2, AppID: 143, AppSlug: "reviewer"}, login: "reviewer[bot]", want: true},
		{name: "another bot has a different login", details: ghservice.InstallationDetails{ID: 2, AppID: 143, AppSlug: "reviewer"}, login: "other[bot]"},
		{name: "another app cannot establish identity", details: ghservice.InstallationDetails{ID: 2, AppID: 543, AppSlug: "reviewer"}, login: "reviewer[bot]", wantErr: true},
		{name: "another installation cannot establish identity", details: ghservice.InstallationDetails{ID: 3, AppID: 143, AppSlug: "reviewer"}, login: "reviewer[bot]", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			submitter := NewGitHubSubmitter(&receiptInstallationTokenStub{details: tt.details})
			owned, err := submitter.ownsReview(t.Context(), 2, githubReviewListItem{User: githubReviewAuthor{Type: "Bot", Login: tt.login}})
			require.Equal(t, tt.want, owned, "use the installation's verified App slug when the operator omitted it")
			require.Equal(t, tt.wantErr, err != nil, "an inconsistent installation result must stop reconciliation")
		})
	}
}
