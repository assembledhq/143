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
				// A different bot can now have the installation's former configured slug.
				{ID: 6, User: githubReviewAuthor{Login: "former-reviewer[bot]", Type: "Bot"}},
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
			submitter := NewGitHubSubmitter(&receiptInstallationTokenStub{
				details: ghservice.InstallationDetails{ID: 1, AppID: 143, AppSlug: "reviewer"},
			}, WithGitHubSubmitterHTTPClient(client))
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
			require.Equal(t, tt.want, owned, "use the installation's verified App slug when a receipt has no numeric App identity")
			require.Equal(t, tt.wantErr, err != nil, "an inconsistent installation result must stop reconciliation")
		})
	}
}

func TestRollingPublicationChecksOnlyMatchingInlineCommentOwnership(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		comments  []SubmitReviewComment
		wantCalls []string
	}{
		{name: "summary only skips PR comment list", wantCalls: []string{"GET /reviews/9", "PUT /reviews/9"}},
		{
			name: "unrelated ambiguous bot comment cannot delay the summary",
			comments: []SubmitReviewComment{
				{Path: "synthetic.go", Line: 4, Body: "Current finding", DedupeKey: "current"},
			},
			wantCalls: []string{"GET /reviews/9", "GET /comments", "PUT /reviews/9"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls []string
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				endpoint := strings.TrimPrefix(r.URL.Path, "/repos/example/repo/pulls/2")
				calls = append(calls, r.Method+" "+endpoint)
				var content any
				switch r.Method + " " + endpoint {
				case "GET /comments":
					content = []githubReviewCommentItem{
						{ID: 8, Body: withCodeReviewFindingMarker("Other comment", "unrelated"), User: githubReviewAuthor{Type: "Bot"}},
						{ID: 12, Path: "synthetic.go", Line: 4, Body: withCodeReviewFindingMarker("Current finding", "current"), User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}},
					}
				case "GET /reviews/9", "PUT /reviews/9":
					content = githubReviewListItem{ID: 9, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}}
				default:
					t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
				}
				body, err := json.Marshal(content)
				require.NoError(t, err, "encode GitHub response")
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body))), Request: r}, nil
			})}
			submitter := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(client))
			result, err := submitter.SubmitReview(t.Context(), SubmitReviewRequest{
				InstallationID: 1, Repository: "example/repo", PullNumber: 2, ExistingReviewID: 9,
				HeadSHA: "head", OutputKey: "output", Body: "New summary", Decision: SubmitReviewDecisionCommentOnly,
				Comments: tt.comments,
			})
			require.NoError(t, err, "rolling review should publish without verifying ownership of unrelated comments")
			require.Equal(t, int64(9), result.ID, "retain the existing rolling summary identity")
			require.Equal(t, tt.wantCalls, calls, "query only the endpoints needed for this publication")
		})
	}
}

func TestDismissedApprovalIsOnlyALegacyPublicationReceipt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		rolling   bool
		wrongHead bool
		wrongApp  bool
		wantFound bool
	}{
		{name: "standalone dismissal", wantFound: true},
		{name: "rolling formal dismissal", rolling: true, wantFound: true},
		{name: "rolling dismissal on another commit", rolling: true, wrongHead: true},
		{name: "standalone dismissal from another App", wrongApp: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := SubmitReviewRequest{InstallationID: 1, Repository: "example/repo", PullNumber: 2, OutputKey: "output", HeadSHA: "head", Decision: SubmitReviewDecisionApproved}
			review := githubReviewListItem{ID: 9, State: "DISMISSED", CommitID: "head", User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, Body: withCodeReviewOutputMarker("Summary", "output")}
			if tt.wrongHead {
				review.CommitID = "other-head"
			}
			if tt.wrongApp {
				review.App.ID = 123
			}
			reviews := []githubReviewListItem{review}
			if tt.rolling {
				req.ExistingReviewID = 9
				reviews[0].State = "COMMENTED"
				reviews[0].CommitID = "prior-head"
				review.ID = 10
				review.Body = withCodeReviewOutputMarker("", "output:formal-approval")
				reviews = append(reviews, review)
			}
			encoded, err := json.Marshal(reviews)
			require.NoError(t, err, "encode provider reviews")
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodGet, r.Method, "receipt inspection must not publish or rewrite a review")
				body := "[]"
				if strings.HasSuffix(r.URL.Path, "/reviews") {
					body = string(encoded)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			provider := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(client))
			active, found, err := provider.ReconcileAssessmentPublication(t.Context(), req)
			require.NoError(t, err, "strict assessment lookup should complete")
			require.False(t, found, "dismissal cannot confirm an active assessment approval")
			require.Nil(t, active.FormalApprovalID, "dismissal yields no formal approval identity")
			historical, found, err := provider.ReconcileLegacyPublicationReceipt(t.Context(), req)
			require.NoError(t, err, "legacy lookup should keep ownership and commit guards")
			require.Equal(t, tt.wantFound, found, "only a verified dismissal can establish historical publication")
			require.Equal(t, tt.wantFound, historical.Dismissed, "return dismissal separately from an active approval")
			require.Nil(t, historical.FormalApprovalID, "dismissal cannot establish a new recorded approval")
			if found {
				require.Equal(t, int64(9), historical.ID, "link to the verified summary")
				require.Equal(t, "", historical.FormalApprovalCommitSHA, "dismissal creates no verified approval commit")
			}
		})
	}
}

func TestRollingReceiptCompletesWhenSelectedFindingsAreResolved(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		pageOne   []string
		pageTwo   []string
		wantPages int
		wantIDs   []int64
	}{
		{name: "preferred markers skip trailing pagination failures", pageOne: []string{"first", "second"}, wantPages: 1, wantIDs: []int64{1, 2}},
		{name: "preferred markers on later pages supersede aliases", pageOne: []string{"output\nfirst", "prior\nsecond"}, pageTwo: []string{"first", "second"}, wantPages: 2, wantIDs: []int64{11, 12}},
		{name: "unresolved findings use the most recent available alias", pageOne: []string{"first", "prior\nsecond"}, pageTwo: []string{"output\nsecond"}, wantPages: 2, wantIDs: []int64{1, 11}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			commentPage := func(keys []string, offset int64) []githubReviewCommentItem {
				result := make([]githubReviewCommentItem, 0, len(keys))
				for i, key := range keys {
					app := githubAppIdentity{ID: 143}
					if tt.name == "preferred markers on later pages supersede aliases" && offset == 0 {
						app.ID = 0 // Ownership resolution for unused aliases would fail.
					}
					result = append(result, githubReviewCommentItem{
						ID: offset + int64(i) + 1, Body: withCodeReviewFindingMarker("Finding", key),
						User: githubReviewAuthor{Type: "Bot"}, App: app,
					})
				}
				return result
			}
			commentPages := 0
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodGet, r.Method, "receipt recovery is read-only")
				var content any = []any{}
				header := make(http.Header)
				status := http.StatusOK
				switch r.URL.Path {
				case "/repos/example/repo/pulls/2/reviews":
					content = []githubReviewListItem{{ID: 9, State: "COMMENTED", User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, Body: withCodeReviewOutputMarker("Summary", "output")}}
				case "/repos/example/repo/pulls/2/comments":
					commentPages++
					if r.URL.Query().Get("page") == "2" {
						if tt.pageTwo == nil {
							status = http.StatusTooManyRequests
						} else {
							content = commentPage(tt.pageTwo, 10)
						}
					} else {
						content = commentPage(tt.pageOne, 0)
						header.Set("Link", "<https://api.github.com/repos/example/repo/pulls/2/comments?page=2>; rel=\"next\"")
					}
				}
				payload, err := json.Marshal(content)
				require.NoError(t, err, "encode GitHub response")
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(string(payload))), Request: r}, nil
			})}
			submitter := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(client))
			receipt, found, err := submitter.ReconcileAssessmentPublication(t.Context(), SubmitReviewRequest{
				InstallationID: 1, Repository: "example/repo", PullNumber: 2, ExistingReviewID: 9,
				HeadSHA: "head", OutputKey: "output", PreviousOutputKey: "prior", Decision: SubmitReviewDecisionCommentOnly,
				Comments: []SubmitReviewComment{
					{Path: "one.go", Line: 1, Body: "First", DedupeKey: "first"},
					{Path: "two.go", Line: 2, Body: "Second", DedupeKey: "second"},
				},
			})
			require.NoError(t, err, "matching the selected findings should settle the rolling publication")
			require.True(t, found, "the verified summary is a publication receipt")
			require.Equal(t, tt.wantPages, commentPages, "only remaining preferred finding markers justify another page")
			var ids []int64
			for _, comment := range receipt.Comments {
				ids = append(ids, comment.ID)
			}
			require.Equal(t, tt.wantIDs, ids, "each selected finding has exactly one receipt")
		})
	}
}

func TestRollingSubmitDoesNotRewriteDismissedApproval(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method, "a previously published but dismissed approval cannot cause another provider write")
		var content any
		switch r.URL.Path {
		case "/repos/example/repo/pulls/2/reviews/9":
			content = githubReviewListItem{ID: 9, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, Body: withCodeReviewOutputMarker("Original summary", "output")}
		case "/repos/example/repo/pulls/2/reviews":
			content = []githubReviewListItem{{
				ID: 10, State: "DISMISSED", CommitID: "head", User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143},
				Body: withCodeReviewOutputMarker("", "output:formal-approval"),
			}}
		default:
			content = []any{}
		}
		payload, err := json.Marshal(content)
		require.NoError(t, err, "encode GitHub response")
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(payload))), Request: r}, nil
	})}
	submitter := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(client))
	result, err := submitter.SubmitReview(t.Context(), SubmitReviewRequest{
		InstallationID: 1, Repository: "example/repo", PullNumber: 2, ExistingReviewID: 9,
		HeadSHA: "head", OutputKey: "output", Body: "Overwrite summary", Decision: SubmitReviewDecisionApproved,
	})
	require.ErrorContains(t, err, "existing formal approval was dismissed", "reject the active send and leave historical proof for recovery")
	require.Nil(t, result.FormalApprovalID, "dismissal must not create an active approval receipt")
}

func TestInlineCommentLookupFailureRemainsRetryable(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		rolling bool
		submit  bool
		fresh   bool
	}{
		{name: "standalone receipt"},
		{name: "rolling receipt and formal approval", rolling: true},
		{name: "standalone submit discovers an existing receipt", submit: true},
		{name: "standalone submit gets its first receipt", submit: true, fresh: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := SubmitReviewRequest{
				InstallationID: 1, Repository: "example/repo", PullNumber: 2, OutputKey: "output", HeadSHA: "head",
				Decision: SubmitReviewDecisionApproved,
				Comments: []SubmitReviewComment{{Path: "synthetic.go", Line: 4, Body: "Finding", DedupeKey: "finding"}},
			}
			reviews := []githubReviewListItem{
				{ID: 9, CommitID: "head", State: "APPROVED", User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, Body: withCodeReviewOutputMarker("Summary", "output")},
			}
			if tt.rolling {
				req.ExistingReviewID = 9
				reviews[0].State = "COMMENTED"
				formal := reviews[0]
				formal.ID, formal.State, formal.Body = 11, "APPROVED", withCodeReviewOutputMarker("", "output:formal-approval")
				reviews = append(reviews, formal)
			}
			if tt.fresh {
				reviews = []githubReviewListItem{}
			}
			reviewJSON, err := json.Marshal(reviews)
			require.NoError(t, err, "encode verified GitHub reviews")
			var commentsReads, writes int
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, string(reviewJSON)
				switch {
				case r.Method == http.MethodPost && tt.fresh:
					writes++
					body = `{"id":9}`
				case tt.fresh && strings.HasSuffix(r.URL.Path, "/pulls/2/comments"):
					body = "[]"
				case strings.HasSuffix(r.URL.Path, "/comments"):
					commentsReads++
					status, body = http.StatusTooManyRequests, `{"message":"retry later"}`
				default:
					require.Equal(t, http.MethodGet, r.Method, "receipt reconciliation never writes")
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			submitter := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(client))
			var receipt SubmitReviewResult
			if tt.submit {
				receipt, err = submitter.SubmitReview(t.Context(), req)
			} else {
				var found bool
				receipt, found, err = submitter.ReconcileAssessmentPublication(t.Context(), req)
				require.False(t, found, "old workers must not complete a receipt without its requested inline metadata")
			}
			require.ErrorContains(t, err, "retry later", "preserve the transient provider error for the worker to retry")
			require.NotErrorIs(t, err, ErrReviewPublicationNotAttempted, "a verified review may already exist on GitHub")
			require.Equal(t, SubmitReviewResult{}, receipt, "old workers must retry from the exact persisted request")
			require.Equal(t, 1, commentsReads, "the failure comes from the inline lookup")
			wantWrites := 0
			if tt.fresh {
				wantWrites = 1
			}
			require.Equal(t, wantWrites, writes, "only the fresh attempt may create a review")
		})
	}
}
