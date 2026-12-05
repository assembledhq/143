package codereview

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	ghservice "github.com/assembledhq/143/internal/services/github"

	"github.com/stretchr/testify/require"
)

type assessmentPublicationTransport func(*http.Request) (*http.Response, error)

func (f assessmentPublicationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestReconcileAssessmentPublication(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                        string
		decision                    SubmitReviewDecision
		approvalHead, approvalState string
		includeApproval, expected   bool
	}{
		{"both receipts", SubmitReviewDecisionApproved, "head", "APPROVED", true, true},
		{"summary alone is not approval", SubmitReviewDecisionApproved, "head", "APPROVED", false, false},
		{"approval for another commit", SubmitReviewDecisionApproved, "old-head", "APPROVED", true, false},
		{"dismissed approval", SubmitReviewDecisionApproved, "head", "DISMISSED", true, false},
		{"comment needs only summary", SubmitReviewDecisionCommentOnly, "", "", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			key := "assessment-output"
			requests := 0
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				requests++
				require.Equal(t, http.MethodGet, r.Method, "reconciliation must never replay an external mutation")
				body := "[]"
				if strings.HasSuffix(r.URL.Path, "/reviews") {
					reviews := []githubReviewListItem{{ID: 10, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, HTMLURL: "https://github.test/summary", Body: withCodeReviewOutputMarker("summary", key)}}
					if tt.includeApproval {
						reviews = append(reviews, githubReviewListItem{ID: 11, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, HTMLURL: "https://github.test/approval", Body: withCodeReviewOutputMarker("", key+":formal-approval"), CommitID: tt.approvalHead, State: tt.approvalState})
					}
					raw, err := json.Marshal(reviews)
					require.NoError(t, err, "fixture reviews must encode")
					body = string(raw)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			s := NewGitHubSubmitter(&tokenStub{token: "test"}, WithGitHubSubmitterHTTPClient(client))
			result, found, err := s.ReconcileAssessmentPublication(context.Background(), SubmitReviewRequest{InstallationID: 1, Repository: "acme/repo", PullNumber: 2, HeadSHA: "head", OutputKey: key, ExistingReviewID: 10, Decision: tt.decision, Body: "immutable assessment"})
			require.NoError(t, err, "reconciliation should read both publication identities")
			require.Equal(t, tt.expected, found, "approval must require the exact commit and confirmed formal marker")
			if found {
				require.Equal(t, int64(10), result.ID, "persistent summary ID should remain distinct from formal approval")
				if tt.decision == SubmitReviewDecisionApproved {
					require.Equal(t, int64(11), *result.FormalApprovalID, "receipt must preserve separate formal approval ID")
				}
			}
			require.Positive(t, requests, "reconciliation must check GitHub before reporting success")
		})
	}
}

func TestFormalApprovalRequiresReceiptWhenRequested(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, body  string
		expectError bool
	}{
		{"confirmed identity", `{"id":42,"html_url":"https://github.test/approval"}`, false},
		{"empty body", "", true}, {"missing id", `{}`, true}, {"truncated body", `{"id":`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			s := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(&http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 201, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tt.body)), Request: r}, nil
			})}))
			result, err := s.ensureFormalApprovalReceipt(context.Background(), "test", "acme", "repo", SubmitReviewRequest{RequirePublicationReceipt: true, PullNumber: 2, HeadSHA: "head"})
			if tt.expectError {
				require.Error(t, err, "ambiguous success must remain unresolved until marker reconciliation")
			} else {
				require.NoError(t, err, "confirmed identity should be retained")
				require.Equal(t, int64(42), result.ID, "formal approval receipt must include returned ID")
			}
			require.Equal(t, 1, calls, "an ambiguous response must not trigger a blind second approval")
		})
	}
}

func TestFormalApprovalMarkerMustConfirmCommitAndState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, head, state string
		wantError         bool
	}{
		{"same approved commit", "head", "APPROVED", false},
		{"different commit", "old", "APPROVED", true},
		{"dismissed approval", "head", "DISMISSED", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(&http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodGet, r.Method, "an existing marker must never trigger duplicate approval")
				body, err := json.Marshal([]githubReviewListItem{{ID: 42, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, CommitID: tt.head, State: tt.state, Body: withCodeReviewOutputMarker("", "output:formal-approval")}})
				require.NoError(t, err, "fixture should encode")
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body))), Request: r}, nil
			})}))
			_, err := s.ensureFormalApprovalReceipt(context.Background(), "token", "acme", "repo", SubmitReviewRequest{RequirePublicationReceipt: true, OutputKey: "output", HeadSHA: "head", PullNumber: 2})
			if tt.wantError {
				require.Error(t, err, "stale or dismissed approval cannot confirm an assessment")
			} else {
				require.NoError(t, err, "exact approved commit should reconcile")
			}
		})
	}
}

func TestReconcileLegacyPublicationRepairsOnlyMatchingPartialApproval(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		approval     bool
		providerWait bool
		guarded      bool
		readFails    bool
		claimFails   bool
		wantClaims   int
		oldSummary   bool
		thirdReview  bool
		unchanged    bool
		putStatus    int
		wantPuts     int
	}{
		{name: "matching incomplete approval restores the prior review", wantPuts: 1},
		{name: "complete approval receipt needs no correction", approval: true},
		{name: "failed approval lookup never corrects the body", providerWait: true},
		{name: "advanced summary is left alone", oldSummary: true},
		{name: "final repair claims only after verifying the live rolling review", guarded: true, wantClaims: 1, wantPuts: 1},
		{name: "unavailable live rolling review leaves final repair unclaimed", guarded: true, readFails: true},
		{name: "a failed claim prevents the corrective write", guarded: true, claimFails: true, wantClaims: 1},
		{name: "already corrected summary needs no final claim", guarded: true, unchanged: true},
		{name: "ambiguous restore success is not repeated", putStatus: 503, wantPuts: 1},
		{name: "third review restores the second review with its first decision in history", thirdReview: true, wantPuts: 1},
		{name: "unchanged second review settles with its prior marker and history intact", thirdReview: true, unchanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const outputKey = "staged-approval"
			const previousKey = "prior-review"
			const previousBody = "This review needs human input."
			previousVisibleBody := previousBody
			if tt.thirdReview {
				previousVisibleBody = withCodeReviewHistoryEntries(previousBody, []string{"- Earlier review — **Blocked**"})
			}
			visible := withCodeReviewOutputMarker("Approved in appearance only.", outputKey)
			if tt.unchanged {
				visible = withCodeReviewOutputMarker(previousVisibleBody, previousKey)
			}
			var puts, lists, ownedReads, claims int
			client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				status := http.StatusOK
				body := "[]"
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews"):
					lists++
					reviews := []githubReviewListItem{{ID: 10, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, Body: visible}}
					if tt.approval {
						reviews = append(reviews, githubReviewListItem{ID: 11, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, CommitID: "head", State: "APPROVED", Body: withCodeReviewOutputMarker("", outputKey+":formal-approval")})
					}
					raw, err := json.Marshal(reviews)
					require.NoError(t, err, "marshal review receipts")
					body = string(raw)
					if tt.providerWait && lists == 2 {
						status, body = http.StatusServiceUnavailable, `{"message":"temporarily unavailable"}`
					}
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews/10"):
					ownedReads++
					if tt.oldSummary {
						visible = withCodeReviewOutputMarker("A newer result.", "newer-output")
					}
					raw, err := json.Marshal(githubReviewListItem{ID: 10, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, Body: visible})
					require.NoError(t, err, "marshal the current body on the exact review ID")
					body = string(raw)
					if tt.readFails {
						status, body = http.StatusServiceUnavailable, `{"message":"temporarily unavailable"}`
					}
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comments"):
				case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/reviews/10"):
					puts++
					if tt.guarded {
						require.Equal(t, 1, claims, "the corrective PUT must follow the final claim")
					}
					var update map[string]string
					require.NoError(t, json.NewDecoder(r.Body).Decode(&update), "decode the summary correction")
					require.Equal(t, map[string]string{"body": withCodeReviewOutputMarker(previousVisibleBody, previousKey)}, update,
						"restore the previous published body, including its decision history and receipt marker")
					visible = update["body"]
					body = `{"id":10}`
					if tt.putStatus != 0 {
						status, body = tt.putStatus, `{"message":"temporarily unavailable"}`
					}
				default:
					t.Fatalf("unexpected provider request %s %s", r.Method, r.URL.Path)
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			submitter := NewGitHubSubmitter(&tokenStub{token: "test"}, WithGitHubSubmitterHTTPClient(client))
			request := SubmitReviewRequest{
				InstallationID: 1, Repository: "test/repo", PullNumber: 2, HeadSHA: "head",
				OutputKey: outputKey, ExistingReviewID: 10, Decision: SubmitReviewDecisionApproved,
				PreviousOutputKey: previousKey, PreviousBody: previousBody,
			}
			if tt.thirdReview && !tt.unchanged {
				request.PreviousPublishedBody = previousVisibleBody
			}
			var result SubmitReviewResult
			var found bool
			var err error
			if tt.guarded {
				result, found, err = submitter.RepairIncompleteApprovalPublication(t.Context(), request, func() error {
					require.Equal(t, 1, ownedReads, "claim only after the last authenticated review read")
					require.Zero(t, puts, "claim before applying the correction")
					claims++
					if tt.claimFails {
						return io.ErrClosedPipe
					}
					return nil
				})
			} else {
				result, found, err = submitter.ReconcileLegacyPublication(t.Context(), request)
			}
			if tt.claimFails {
				require.ErrorIs(t, err, io.ErrClosedPipe, "propagate the rejected final claim")
			} else if tt.providerWait || tt.putStatus != 0 || tt.readFails {
				require.Error(t, err, "surface provider failure for worker retry before retiring the review")
			} else {
				require.NoError(t, err, "reconcile persisted GitHub state")
			}
			require.Equal(t, tt.approval, found, "only a valid formal receipt confirms approval")
			if tt.thirdReview || tt.unchanged {
				require.True(t, result.SummaryRestored, "the third assessment can settle after verifying the previous review")
				require.Equal(t, withCodeReviewOutputMarker(previousVisibleBody, previousKey), visible, "preserve the second review and its original decision history")
			}
			if tt.approval {
				require.Equal(t, int64(11), *result.FormalApprovalID, "retain the valid approval receipt")
			}
			if tt.putStatus != 0 {
				result, found, err = submitter.ReconcileLegacyPublication(t.Context(), request)
				require.NoError(t, err, "retry should observe the previously restored marker")
				require.False(t, found, "a restored body does not imply formal approval")
				require.True(t, result.SummaryRestored, "the exact restored body and absence of a formal approval should settle recovery")
			}
			require.Equal(t, tt.wantClaims, claims, "only an authenticated pending correction can claim a final write")
			require.Equal(t, tt.wantPuts, puts, "only the original partial approval may trigger a body correction")
		})
	}
}

func TestFormalApprovalSendBoundary(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		failLookup bool
		wantPosts  int
	}{
		{name: "lookup failure proves no approval POST", failLookup: true},
		{name: "approval POST transport failure remains ambiguous", wantPosts: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			posts := 0
			cause := errors.New("synthetic transport failure")
			s := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(&http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts++
					return nil, cause
				}
				require.Equal(t, http.MethodGet, r.Method, "only approval receipt lookup may occur before the send")
				if tt.failLookup {
					return nil, cause
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("[]")), Request: r}, nil
			})}))
			_, err := s.ensureFormalApprovalReceipt(t.Context(), "token", "test", "repo", SubmitReviewRequest{
				OutputKey: "staged-output", HeadSHA: "head", PullNumber: 2, RequirePublicationReceipt: true,
			})
			require.ErrorIs(t, err, cause, "preserve provider retry classification")
			require.Equal(t, tt.failLookup, errors.Is(err, ErrReviewFormalApprovalNotAttempted), "proof must distinguish lookup failure from ambiguous mutation")
			require.Equal(t, tt.wantPosts, posts, "a failed lookup can never authorize a formal approval send")
		})
	}
}

func TestHistoricalRollingReviewRequiresExactFormalApproval(t *testing.T) {
	t.Parallel()
	const (
		approvedHeading = "✅ **143 Code Reviewer approved this PR**"
		humanHeading    = "❌ **143 Code Reviewer needs human review**"
		commentHeading  = "❌ **143 Code Reviewer completed its review without approving this PR**"
		key             = "legacy-output"
	)
	tests := []struct {
		name, heading              string
		formalHead, formalState    string
		formalAppID                int64
		distinctFormalMarker       bool
		wantFound, wantFormalProof bool
	}{
		{name: "human review ignores approval in history", heading: humanHeading + "\n\n" + approvedHeading, wantFound: true},
		{name: "known comment is already terminal", heading: commentHeading, wantFound: true},
		{name: "approval summary alone remains pending", heading: approvedHeading},
		{name: "unrecognized summary remains pending", heading: "A historical rolling body"},
		{name: "other app cannot confirm approval", heading: approvedHeading, formalAppID: 999, formalHead: "head", formalState: "APPROVED", distinctFormalMarker: true},
		{name: "formal receipt for another commit remains pending", heading: approvedHeading, formalAppID: 143, formalHead: "old", formalState: "APPROVED", distinctFormalMarker: true},
		{name: "dismissed formal receipt remains pending", heading: approvedHeading, formalAppID: 143, formalHead: "head", formalState: "DISMISSED", distinctFormalMarker: true},
		{name: "old summary state cannot substitute for the separate marker", heading: approvedHeading, formalAppID: 143, formalHead: "head", formalState: "APPROVED"},
		{name: "exact formal receipt confirms the rolling approval", heading: approvedHeading, formalAppID: 143, formalHead: "head", formalState: "APPROVED", distinctFormalMarker: true, wantFound: true, wantFormalProof: true},
		{name: "formal receipt independently proves an ambiguous historical body", heading: "Previous renderer", formalAppID: 143, formalHead: "head", formalState: "APPROVED", distinctFormalMarker: true, wantFound: true, wantFormalProof: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reviews := []githubReviewListItem{{
				ID: 10, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143},
				Body: withCodeReviewOutputMarker(tt.heading, key), CommitID: "old-head", State: "APPROVED",
			}}
			if tt.formalAppID > 0 {
				formalKey := "a-different-review:formal-approval"
				if tt.distinctFormalMarker {
					formalKey = key + ":formal-approval"
				}
				reviews = append(reviews, githubReviewListItem{
					ID: 11, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: tt.formalAppID},
					Body: withCodeReviewOutputMarker("", formalKey), CommitID: tt.formalHead, State: tt.formalState,
				})
			}
			reviewLists := 0
			submitter := NewGitHubSubmitter(&tokenStub{}, WithGitHubSubmitterHTTPClient(&http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodGet, r.Method, "historical verification never repairs or sends")
				payload := []byte("[]")
				if strings.HasSuffix(r.URL.Path, "/reviews") {
					var err error
					payload, err = json.Marshal(reviews)
					require.NoError(t, err, "encode the synthetic GitHub reviews")
					reviewLists++
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(payload))), Request: r}, nil
			})}))
			rec, found, err := submitter.ReconcileAssessmentPublication(t.Context(), SubmitReviewRequest{
				InstallationID: 1, Repository: "test/repo", PullNumber: 2, HeadSHA: "head",
				OutputKey: key, ExistingReviewID: 10, Decision: SubmitReviewDecisionCommentOnly, HistoricalOutcome: true,
			})
			require.Equal(t, tt.wantFound, found, "historical completion must reject unproven rolling approvals and ambiguous summaries")
			if !tt.wantFound {
				require.ErrorIs(t, err, ErrHistoricalRollingApprovalUnverified, "an observed incomplete marker must stay distinct from an absent marker")
				require.Equal(t, 2, reviewLists, "look for the separate formal marker before rejecting an approval")
				return
			}
			require.NoError(t, err, "verified receipt must retain its summary")
			require.Equal(t, int64(10), rec.ID, "the tracked review remains the original rolling summary")
			if tt.wantFormalProof {
				require.Equal(t, new(int64(11)), rec.FormalApprovalID, "the exact separate receipt identifies the actual approval")
				require.Equal(t, "head", rec.FormalApprovalCommitSHA, "the stored approval proof must use the formal receipt's commit")
			} else {
				require.Nil(t, rec.FormalApprovalID, "the summary's old approval state must not become formal proof")
				require.Equal(t, 1, reviewLists, "known non-approval never needs a separate formal lookup")
			}
		})
	}
}

func TestRollingAssessmentReconciliationRecoversOnlyAppComments(t *testing.T) {
	t.Parallel()
	const output = "assessment-output"
	const key = "finding-key"
	body := withCodeReviewFindingMarker("Finding", codeReviewFindingMarkerKey("", key))
	lookups := 0
	tokens := &reviewIdentityTokenFixture{
		tokenStub: tokenStub{token: "test"},
		lookup: func(_ context.Context, installationID int64) (ghservice.InstallationDetails, error) {
			lookups++
			require.Equal(t, int64(29), installationID, "look up the installation associated with the publication")
			return ghservice.InstallationDetails{ID: 29, AppID: 143, AppSlug: "test-reviewer"}, nil
		},
	}
	client := &http.Client{Transport: assessmentPublicationTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method, "recovery should only read GitHub")
		var fixture any
		switch r.URL.Path {
		case "/repos/acme/repo/pulls/2/reviews":
			fixture = []githubReviewListItem{{ID: 10, User: githubReviewAuthor{Type: "Bot"}, App: githubAppIdentity{ID: 143}, Body: withCodeReviewOutputMarker("summary", output)}}
		case "/repos/acme/repo/pulls/2/reviews/10/comments":
			fixture = []githubReviewCommentItem{}
		case "/repos/acme/repo/pulls/2/comments":
			fixture = []githubReviewCommentItem{
				{ID: 20, Path: "file.go", Line: 2, Body: body, User: githubReviewAuthor{Type: "User", Login: "contributor"}, App: githubAppIdentity{ID: 143}},
				{ID: 21, Path: "file.go", Line: 2, Body: body, User: githubReviewAuthor{Type: "Bot", Login: "test-reviewer[bot]"}, App: githubAppIdentity{ID: 123}},
				{ID: 22, Path: "file.go", Line: 2, Body: body, User: githubReviewAuthor{Type: "Bot", Login: "other[bot]"}},
				{ID: 23, Path: "file.go", Line: 2, Body: body, User: githubReviewAuthor{Type: "Bot", Login: "test-reviewer[bot]"}},
			}
		default:
			t.Fatalf("unexpected request to %s", r.URL.Path)
		}
		raw, err := json.Marshal(fixture)
		require.NoError(t, err, "encode the GitHub fixture")
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(raw))), Request: r}, nil
	})}
	s := NewGitHubSubmitter(tokens, WithGitHubSubmitterHTTPClient(client))
	result, found, err := s.ReconcileAssessmentPublication(t.Context(), SubmitReviewRequest{
		InstallationID: 29, Repository: "acme/repo", PullNumber: 2, HeadSHA: "head",
		OutputKey: output, ExistingReviewID: 10, Decision: SubmitReviewDecisionCommentOnly,
		Comments: []SubmitReviewComment{{DedupeKey: key, Path: "file.go", Line: 2, Body: "Finding"}},
	})
	require.NoError(t, err, "reconcile the App's rolling publication")
	require.True(t, found, "retain the verified summary receipt")
	require.Equal(t, []SubmitReviewPostedComment{{ID: 23, Path: "file.go", Line: 2, Body: body, DedupeKey: key}}, result.Comments, "copied markers only resolve to the verified installation bot's comment")
	require.Equal(t, 1, lookups, "all fallback ownership checks share the verified installation identity")
}
