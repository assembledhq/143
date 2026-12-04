package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestSyncCodeReviewStatusCommentHandlerRendersCurrentDurableState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                      string
		schedulingEnabled         bool
		initialStatus             models.CodeReviewSessionStatus
		lockedStatus              models.CodeReviewSessionStatus
		lockedFinalBody           *string
		lockedReviewID            *int64
		historicalReceipt         bool
		lockedFailureReason       *string
		lockedReplacement         bool
		queuedReplacement         bool
		previousFinalBody         *string
		previousHeadSHA           string
		previousPublishedReview   bool
		previousHistoricalReceipt bool
		storedCommentID           any
		expectedExistingCommentID *int64
		expectedBody              string
		expectedAdditionalBody    string
		expectedHiddenBody        string
		expectReassessmentHistory bool
		expectedCalls             []string
		finalizeErr               error
		clearErr                  error
		expectErr                 bool
	}{
		{
			name:              "announces running review with session link",
			schedulingEnabled: true,
			initialStatus:     models.CodeReviewSessionStatusRunning,
			lockedStatus:      models.CodeReviewSessionStatusRunning,
			expectedBody:      `143 Code Reviewer has started reviewing this pull request at <relative-time datetime="2026-09-25T12:23:16Z">Sep 25, 2026 at 8:23 AM EDT</relative-time>.`,
			expectedCalls:     []string{"upsert"},
		},
		{
			name:            "publishes durable provisional blockers while review continues",
			initialStatus:   models.CodeReviewSessionStatusRunning,
			lockedStatus:    models.CodeReviewSessionStatusRunning,
			lockedFinalBody: statusCommentStringPtr(models.CodeReviewProvisionalReviewHeading + "\n\nSubstantive review is still running."),
			expectedBody:    models.CodeReviewProvisionalReviewHeading + "\n\nSubstantive review is still running.",
			expectedCalls:   []string{"upsert"},
		},
		{
			name:            "does not expose a terminal body before the decision commits",
			initialStatus:   models.CodeReviewSessionStatusRunning,
			lockedStatus:    models.CodeReviewSessionStatusRunning,
			lockedFinalBody: statusCommentStringPtr("❌ 143 Code Reviewer needs human review."),
			expectedBody:    `143 Code Reviewer has started reviewing this pull request at <relative-time datetime="2026-09-25T12:23:16Z">Sep 25, 2026 at 8:23 AM EDT</relative-time>.`,
			expectedCalls:   []string{"upsert"},
		},
		{
			name:                      "keeps the previous verdict visible during reassessment",
			initialStatus:             models.CodeReviewSessionStatusRunning,
			lockedStatus:              models.CodeReviewSessionStatusRunning,
			previousFinalBody:         statusCommentStringPtr("❌ **143 Code Reviewer needs human review**\n\n**Why:** Sensitive workflow changes require a human decision."),
			previousHeadSHA:           "previous-head-sha",
			expectedBody:              "❌ **143 Code Reviewer needs human review**\n\n**Why:** Sensitive workflow changes require a human decision.",
			expectedAdditionalBody:    "<summary>Review history</summary>",
			expectReassessmentHistory: true,
			expectedCalls:             []string{"upsert"},
		},
		{
			name:                      "adds provisional blockers without hiding the previous verdict",
			initialStatus:             models.CodeReviewSessionStatusRunning,
			lockedStatus:              models.CodeReviewSessionStatusRunning,
			lockedFinalBody:           statusCommentStringPtr(models.CodeReviewProvisionalReviewHeading + "\n\nSubstantive review is still running."),
			previousFinalBody:         statusCommentStringPtr("❌ **143 Code Reviewer needs human review**\n\n**Why:** Sensitive workflow changes require a human decision."),
			previousHeadSHA:           "previous-head-sha",
			expectedBody:              models.CodeReviewProvisionalReviewHeading + "\n\nSubstantive review is still running.",
			expectedAdditionalBody:    "❌ **143 Code Reviewer needs human review**",
			expectReassessmentHistory: true,
			expectedCalls:             []string{"upsert"},
		},
		{
			name:                   "publishes a historical link in the status comment without editing the provider review",
			initialStatus:          models.CodeReviewSessionStatusRunning,
			lockedStatus:           models.CodeReviewSessionStatusCompleted,
			lockedReviewID:         statusCommentInt64Ptr(143),
			historicalReceipt:      true,
			expectedBody:           models.CodeReviewHistoricalPublicationMessage,
			expectedAdditionalBody: "[View GitHub review](https://github.test/review/143)",
			expectedCalls:          []string{"upsert"},
		},
		{
			name:                    "links to the prior formal review without repeating its verdict",
			initialStatus:           models.CodeReviewSessionStatusRunning,
			lockedStatus:            models.CodeReviewSessionStatusRunning,
			previousFinalBody:       statusCommentStringPtr("❌ **143 Code Reviewer needs human review**\n\n**Why:** Prior sensitive workflow change."),
			previousHeadSHA:         "previous-head-sha",
			previousPublishedReview: true,
			expectedBody:            "143 Code Reviewer has started reviewing this pull request",
			expectedAdditionalBody:  "[View previous review](https://github.com/acme/repo/pull/42#pullrequestreview-123)",
			expectedHiddenBody:      "Prior sensitive workflow change.",
			expectedCalls:           []string{"finalize", "upsert"},
		},
		{
			name:                      "subsequent progress only links to an earlier historical provider review",
			initialStatus:             models.CodeReviewSessionStatusRunning,
			lockedStatus:              models.CodeReviewSessionStatusRunning,
			previousFinalBody:         statusCommentStringPtr("Prior recorded provider body."),
			previousHeadSHA:           "prior-head",
			previousHistoricalReceipt: true,
			expectedBody:              "143 Code Reviewer has started reviewing this pull request",
			expectedAdditionalBody:    "[View previous review](https://github.com/acme/repo/pull/42#pullrequestreview-123)",
			expectedCalls:             []string{"upsert"},
		},
		{
			name:                      "refreshes state under lock before publishing completed result",
			initialStatus:             models.CodeReviewSessionStatusRunning,
			lockedStatus:              models.CodeReviewSessionStatusCompleted,
			lockedFinalBody:           statusCommentStringPtr("143 Code Reviewer approved this PR.\n\nWhy: The change met policy."),
			lockedReviewID:            statusCommentInt64Ptr(143),
			storedCommentID:           int64(7331),
			expectedExistingCommentID: statusCommentInt64Ptr(7331),
			expectedBody:              "143 Code Reviewer approved this PR.\n\nWhy: The change met policy.",
			expectedCalls:             []string{"finalize"},
		},
		{
			name:                      "preserves progress when finalization fails",
			initialStatus:             models.CodeReviewSessionStatusRunning,
			lockedStatus:              models.CodeReviewSessionStatusCompleted,
			lockedFinalBody:           statusCommentStringPtr("143 Code Reviewer did not approve this PR."),
			lockedReviewID:            statusCommentInt64Ptr(143),
			storedCommentID:           int64(7331),
			expectedExistingCommentID: statusCommentInt64Ptr(7331),
			expectedBody:              "143 Code Reviewer did not approve this PR.",
			expectedCalls:             []string{"finalize"},
			finalizeErr:               errors.New("github unavailable"),
			expectErr:                 true,
		},
		{
			name:                      "replaces a stale recommendation with the failure before removing progress",
			initialStatus:             models.CodeReviewSessionStatusRunning,
			lockedStatus:              models.CodeReviewSessionStatusFailed,
			lockedFinalBody:           statusCommentStringPtr("Stale visible recommendation."),
			lockedReviewID:            statusCommentInt64Ptr(143),
			storedCommentID:           int64(7331),
			expectedExistingCommentID: statusCommentInt64Ptr(7331),
			expectedBody:              "143 Code Reviewer could not complete this review.",
			expectedCalls:             []string{"finalize"},
		},
		{
			name:            "keeps the result visible when no formal review was published",
			initialStatus:   models.CodeReviewSessionStatusRunning,
			lockedStatus:    models.CodeReviewSessionStatusCompleted,
			lockedFinalBody: statusCommentStringPtr("❌ **143 Code Reviewer needs human review**\n\n**Why:** Publication is unavailable."),
			expectedBody:    "❌ **143 Code Reviewer needs human review**\n\n**Why:** Publication is unavailable.",
			expectedCalls:   []string{"upsert"},
		},
		{
			name:            "retries if clearing the deleted progress identity fails",
			initialStatus:   models.CodeReviewSessionStatusRunning,
			lockedStatus:    models.CodeReviewSessionStatusCompleted,
			lockedFinalBody: statusCommentStringPtr("143 Code Reviewer completed its review."),
			lockedReviewID:  statusCommentInt64Ptr(143),
			expectedBody:    "143 Code Reviewer completed its review.",
			expectedCalls:   []string{"finalize"},
			clearErr:        errors.New("database unavailable"),
			expectErr:       true,
		},
		{
			name:                   "explains the changed head and recorded replacement from the locked row",
			initialStatus:          models.CodeReviewSessionStatusStale,
			lockedStatus:           models.CodeReviewSessionStatusStale,
			lockedFailureReason:    statusCommentStringPtr("PR head changed before final recommendation"),
			lockedReplacement:      true,
			expectedBody:           "the pull request code changed before publication",
			expectedAdditionalBody: "A replacement review was queued.",
			expectedCalls:          []string{"upsert"},
		},
		{
			name:                   "reports a durably queued replacement before a session is allocated",
			initialStatus:          models.CodeReviewSessionStatusStale,
			lockedStatus:           models.CodeReviewSessionStatusStale,
			lockedFailureReason:    statusCommentStringPtr("repository review policy changed before publication"),
			queuedReplacement:      true,
			expectedBody:           "the repository review policy changed before publication",
			expectedAdditionalBody: "A replacement review was queued.",
			expectedCalls:          []string{"upsert"},
		},
		{
			name:                "disabled policy retires the review without announcing a replacement",
			initialStatus:       models.CodeReviewSessionStatusRunning,
			lockedStatus:        models.CodeReviewSessionStatusStale,
			lockedFailureReason: statusCommentStringPtr(fullAssessmentPolicyDisabledReason),
			expectedBody:        "143 Code Reviewer stopped this review because reviews were disabled for this repository before publication.",
			expectedHiddenBody:  "A replacement review was queued.",
			expectedCalls:       []string{"upsert"},
		},
		{
			name:               "stale review without persisted provenance makes no replacement claim",
			initialStatus:      models.CodeReviewSessionStatusStale,
			lockedStatus:       models.CodeReviewSessionStatusStale,
			expectedBody:       "143 Code Reviewer superseded this assessment before publication.",
			expectedHiddenBody: "A replacement review was queued.",
			expectedCalls:      []string{"upsert"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock, err := pgxmock.NewPool()
			require.NoError(t, err, "pgxmock should initialize")
			defer mock.Close()

			orgID := uuid.New()
			sessionID := uuid.New()
			repositoryID := uuid.New()
			pullRequestID := uuid.New()
			policyID := uuid.New()
			metadataID := uuid.New()
			now := time.Date(2026, time.September, 25, 12, 23, 16, 0, time.UTC)
			metadataRows := func(status models.CodeReviewSessionStatus, finalBody *string, reviewID *int64, failureReason *string, replacement *uuid.UUID) *pgxmock.Rows {
				var completedAt *time.Time
				if status == models.CodeReviewSessionStatusCompleted {
					completedAt = &now
				}
				var message, reviewURL *string
				if status == models.CodeReviewSessionStatusCompleted && tt.historicalReceipt {
					message = statusCommentStringPtr(models.CodeReviewHistoricalPublicationMessage)
					reviewURL = statusCommentStringPtr("https://github.test/review/143")
				}
				return newCodeReviewMetadataRows().AddRow(
					metadataID, orgID, sessionID, repositoryID, pullRequestID, policyID,
					"base", "head", false, models.CodeReviewTriggerSourceTeamReviewer,
					status, nil, nil, message, nil, nil, false, nil, nil, status == models.CodeReviewSessionStatusStale, replacement,
					"output-key", nil, reviewID, reviewURL, finalBody, failureReason, completedAt, now,
				)
			}
			mock.ExpectQuery("(?s)SELECT .*FROM code_review_session_metadata").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": sessionID}).
				WillReturnRows(metadataRows(tt.initialStatus, nil, nil, nil, nil))
			mock.ExpectQuery("(?s)FROM code_review_session_metadata.*pull_request_id = @pull_request_id").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
				WillReturnRows(metadataRows(tt.initialStatus, nil, nil, nil, nil))
			repository := models.Repository{
				ID: repositoryID, OrgID: orgID, IntegrationID: uuid.New(), FullName: "acme/repo",
				InstallationID: 99, Status: models.RepositoryStatusActive, Settings: json.RawMessage(`{}`),
				CreatedAt: now, UpdatedAt: now,
			}
			mock.ExpectQuery("(?s)FROM repositories.*WHERE id = @id AND org_id = @org_id").
				WithArgs(pgx.NamedArgs{"id": repositoryID, "org_id": orgID}).
				WillReturnRows(workerRepositoryRows(repository))
			mock.ExpectQuery("(?s)FROM pull_requests.*WHERE id = @id AND org_id = @org_id").
				WithArgs(pgx.NamedArgs{"id": pullRequestID, "org_id": orgID}).
				WillReturnRows(pgxmock.NewRows(workerPullRequestColumns).
					AddRow(workerPullRequestRow(pullRequestID, sessionID, orgID, "acme/repo", "feature/review", now)...))
			mock.ExpectBegin()
			mock.ExpectExec("SET LOCAL lock_timeout").
				WillReturnResult(pgxmock.NewResult("SET", 0))
			mock.ExpectExec("SET LOCAL statement_timeout").
				WillReturnResult(pgxmock.NewResult("SET", 0))
			mock.ExpectExec("SET LOCAL idle_in_transaction_session_timeout").
				WillReturnResult(pgxmock.NewResult("SET", 0))
			mock.ExpectExec("SELECT pg_advisory_xact_lock").
				WithArgs(pgx.NamedArgs{"lock_key": "code_review_status_comment:" + orgID.String() + ":" + pullRequestID.String()}).
				WillReturnResult(pgxmock.NewResult("SELECT", 1))
			var replacement *uuid.UUID
			if tt.lockedReplacement {
				replacement = new(uuid.New())
			}
			mock.ExpectQuery("(?s)FROM code_review_session_metadata.*pull_request_id = @pull_request_id").
				WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
				WillReturnRows(metadataRows(tt.lockedStatus, tt.lockedFinalBody, tt.lockedReviewID, tt.lockedFailureReason, replacement))
			if !codeReviewMetadataTerminal(tt.lockedStatus) {
				previousRows := newCodeReviewMetadataRows()
				if tt.previousFinalBody != nil {
					previousDecision := new(models.CodeReviewDecisionNeedsHumanReview)
					var previousMessage *string
					if tt.previousHistoricalReceipt {
						previousDecision = nil
						previousMessage = statusCommentStringPtr(models.CodeReviewHistoricalPublicationMessage)
					}
					var previousReviewID *int64
					var previousReviewURL *string
					if tt.previousPublishedReview || tt.previousHistoricalReceipt {
						previousReviewID = statusCommentInt64Ptr(123)
						previousReviewURL = statusCommentStringPtr("https://github.com/acme/repo/pull/42#pullrequestreview-123")
					}
					previousRows.AddRow(
						uuid.New(), orgID, uuid.New(), repositoryID, pullRequestID, policyID,
						"base", tt.previousHeadSHA, false, models.CodeReviewTriggerSourceTeamReviewer,
						models.CodeReviewSessionStatusCompleted, nil, nil, previousMessage, nil, nil, false, previousDecision, nil, false, nil,
						"previous-output-key", nil, previousReviewID, previousReviewURL, tt.previousFinalBody, nil, &now, now.Add(-time.Minute),
					)
				}
				mock.ExpectQuery("(?s)FROM code_review_session_metadata.*status = 'completed'.*decision IS NOT NULL.*status_message").
					WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID, "historical_message": models.CodeReviewHistoricalPublicationMessage}).
					WillReturnRows(previousRows)
			}
			if tt.lockedStatus == models.CodeReviewSessionStatusStale && !tt.lockedReplacement {
				mock.ExpectQuery("(?s)SELECT EXISTS.*code_review_pr_state.*FROM jobs").
					WithArgs(orgID, pullRequestID, sessionID).
					WillReturnRows(pgxmock.NewRows([]string{"queued"}).AddRow(tt.queuedReplacement))
			}
			if codeReviewMetadataTerminal(tt.lockedStatus) && tt.lockedReviewID != nil && !tt.historicalReceipt {
				if tt.finalizeErr == nil {
					clear := mock.ExpectExec("(?s)UPDATE pull_requests.*code_review_status_comment_id = NULL.*org_id = @org_id.*id = @id").
						WithArgs(pgx.NamedArgs{"org_id": orgID, "id": pullRequestID})
					if tt.clearErr != nil {
						clear.WillReturnError(tt.clearErr)
					} else {
						clear.WillReturnResult(pgxmock.NewResult("UPDATE", 1))
					}
				}
			} else {
				mock.ExpectQuery("SELECT code_review_status_comment_id").
					WithArgs(pgx.NamedArgs{"org_id": orgID, "id": pullRequestID}).
					WillReturnRows(pgxmock.NewRows([]string{"code_review_status_comment_id"}).AddRow(tt.storedCommentID))
				mock.ExpectQuery("(?s)UPDATE pull_requests.*code_review_status_comment_id = @comment_id").
					WithArgs(pgx.NamedArgs{"org_id": orgID, "id": pullRequestID, "comment_id": int64(7331)}).
					WillReturnRows(pgxmock.NewRows([]string{"code_review_status_comment_id"}).AddRow(int64(7331)))
			}
			if tt.expectErr {
				mock.ExpectRollback()
			} else {
				mock.ExpectCommit()
			}

			submitter := &statusCommentSubmitterStub{commentID: 7331, finalizeErr: tt.finalizeErr}
			payload, err := json.Marshal(codereviewsvc.SyncReviewStatusCommentJobPayload{
				OrgID: orgID, SessionID: sessionID, RepositoryID: repositoryID, PullRequestID: pullRequestID,
			})
			require.NoError(t, err, "status comment payload should marshal")

			err = newSyncCodeReviewStatusCommentHandler(&Stores{
				CodeReviews:  db.NewCodeReviewStore(mock),
				Repositories: db.NewRepositoryStore(mock),
				PullRequests: db.NewPullRequestStore(mock),
			}, &Services{
				CodeReviews:         submitter,
				CodeReviewLifecycle: &statusCommentSchedulingStub{enabled: tt.schedulingEnabled},
				FrontendURL:         "https://143.test",
			}, zerolog.Nop())(context.Background(), models.JobTypeSyncCodeReviewStatusComment, payload)

			if tt.expectErr {
				require.Error(t, err, "failed finalization should retain the durable progress comment and retry")
			} else {
				require.NoError(t, err, "status comment handler should synchronize the current review state")
			}
			var publishedBody string
			if codeReviewMetadataTerminal(tt.lockedStatus) && tt.lockedReviewID != nil && !tt.historicalReceipt {
				publishedBody = submitter.finalRequest.Body
				require.Equal(t, codereviewsvc.SyncReviewSummaryRequest{
					InstallationID: 99, Repository: "acme/repo", PullNumber: 42,
					ReviewID: *tt.lockedReviewID, OutputKey: "output-key", Body: publishedBody,
					RemoveProgressComment: true,
				}, submitter.finalRequest, "terminal result should finalize the existing formal review")
				require.Equal(t, codereviewsvc.UpsertReviewStatusCommentRequest{}, submitter.request, "published terminal result must not create or refresh a duplicate issue comment")
			} else {
				publishedBody = submitter.request.Body
				require.Equal(t, int64(99), submitter.request.InstallationID, "status comment should use the repository installation")
				require.Equal(t, "acme/repo", submitter.request.Repository, "status comment should target the pull request repository")
				require.Equal(t, 42, submitter.request.PullNumber, "status comment should target the pull request number")
				require.Equal(t, tt.expectedExistingCommentID, submitter.request.ExistingCommentID, "status comment should use the durable GitHub comment id when available")
				if tt.previousPublishedReview {
					require.Equal(t, int64(123), submitter.finalRequest.ReviewID, "reassessment should restore the previous formal review before replacing its issue summary")
					require.Equal(t, "previous-output-key", submitter.finalRequest.OutputKey, "restoring the prior review must retain its publication identity")
					require.Contains(t, submitter.finalRequest.Body, *tt.previousFinalBody, "previous review must recover its full persisted result")
					require.False(t, submitter.finalRequest.RemoveProgressComment, "restoring prior output must preserve current progress")
				}
			}
			require.Contains(t, publishedBody, tt.expectedBody, "status comment should render the current durable outcome")
			if tt.expectedAdditionalBody != "" {
				require.Contains(t, publishedBody, tt.expectedAdditionalBody, "status comment should retain the complete previous verdict during reassessment")
			}
			if tt.expectedHiddenBody != "" {
				require.NotContains(t, publishedBody, tt.expectedHiddenBody, "status comment should omit content unsupported by the current durable state")
			}
			if tt.expectReassessmentHistory {
				expectedEntry := "- <relative-time datetime=\"2026-09-25T12:23:16Z\">Sep 25, 2026 at 8:23 AM EDT" +
					"</relative-time> — **Reassessment started** for `head` — [Follow the review session](https://143.test/sessions/" + sessionID.String() + ")"
				require.Contains(t, publishedBody, expectedEntry, "reassessment history should identify when the active assessment started and link to its session")
				require.NotContains(t, publishedBody, "143 Code Reviewer is reassessing this pull request", "reassessment status should appear in history instead of a standalone paragraph")
				require.NotContains(t, publishedBody, "remains visible until the new review finishes", "reassessment history should replace the redundant visibility explanation")
			}
			require.Contains(t, publishedBody, "https://143.test/sessions/"+sessionID.String(), "status comment should link to the review session")
			if tt.schedulingEnabled && codeReviewMetadataTerminal(tt.lockedStatus) && tt.lockedStatus != models.CodeReviewSessionStatusStale {
				require.Contains(t, publishedBody, "[Request review](https://143.test/code-reviews?review_now="+sessionID.String()+")", "enabled worker publishes a usable review action for a terminal unsuccessful review")
			} else {
				require.NotContains(t, publishedBody, "[Request review]", "unavailable scheduling or active review omits the action")
			}
			require.Equal(t, tt.expectedCalls, submitter.calls, "completed reviews should finalize once while progress updates use only the issue comment")
			require.NoError(t, mock.ExpectationsWereMet(), "status comment handler should use org-scoped review, repository, and pull request reads")
		})
	}
}

func TestSyncCodeReviewStatusCommentHandlerSkipsSupersededSession(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()

	orgID := uuid.New()
	oldSessionID := uuid.New()
	newSessionID := uuid.New()
	repositoryID := uuid.New()
	pullRequestID := uuid.New()
	policyID := uuid.New()
	now := time.Now().UTC()
	metadataRows := func(sessionID uuid.UUID, createdAt time.Time) *pgxmock.Rows {
		return newCodeReviewMetadataRows().AddRow(
			uuid.New(), orgID, sessionID, repositoryID, pullRequestID, policyID,
			"base", "head", false, models.CodeReviewTriggerSourceTeamReviewer,
			models.CodeReviewSessionStatusRunning, nil, nil, nil, nil, nil, false, nil, nil, false, nil,
			"output-"+sessionID.String(), nil, nil, nil, nil, nil, nil, createdAt,
		)
	}
	mock.ExpectQuery("(?s)SELECT .*FROM code_review_session_metadata").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "session_id": oldSessionID}).
		WillReturnRows(metadataRows(oldSessionID, now.Add(-time.Minute)))
	mock.ExpectQuery("(?s)FROM code_review_session_metadata.*pull_request_id = @pull_request_id").
		WithArgs(pgx.NamedArgs{"org_id": orgID, "pull_request_id": pullRequestID}).
		WillReturnRows(metadataRows(newSessionID, now))

	submitter := &statusCommentSubmitterStub{commentID: 7331}
	payload, err := json.Marshal(codereviewsvc.SyncReviewStatusCommentJobPayload{
		OrgID: orgID, SessionID: oldSessionID, RepositoryID: repositoryID, PullRequestID: pullRequestID,
	})
	require.NoError(t, err, "status comment payload should marshal")

	err = newSyncCodeReviewStatusCommentHandler(&Stores{
		CodeReviews: db.NewCodeReviewStore(mock),
	}, &Services{CodeReviews: submitter, FrontendURL: "https://143.test"}, zerolog.Nop())(
		context.Background(), models.JobTypeSyncCodeReviewStatusComment, payload,
	)

	require.NoError(t, err, "a delayed status sync should harmlessly skip a superseded review")
	require.Equal(t, codereviewsvc.UpsertReviewStatusCommentRequest{}, submitter.request, "an older review must not overwrite the current rolling comment")
	require.NoError(t, mock.ExpectationsWereMet(), "supersession check should stop before repository or GitHub work")
}

type statusCommentSubmitterStub struct {
	request      codereviewsvc.UpsertReviewStatusCommentRequest
	finalRequest codereviewsvc.SyncReviewSummaryRequest
	commentID    int64
	err          error
	finalizeErr  error
	calls        []string
}

func (s *statusCommentSubmitterStub) SubmitReview(context.Context, codereviewsvc.SubmitReviewRequest) (codereviewsvc.SubmitReviewResult, error) {
	return codereviewsvc.SubmitReviewResult{}, nil
}

func (s *statusCommentSubmitterStub) UpsertReviewStatusComment(_ context.Context, request codereviewsvc.UpsertReviewStatusCommentRequest) (int64, error) {
	s.request = request
	s.calls = append(s.calls, "upsert")
	return s.commentID, s.err
}

func (s *statusCommentSubmitterStub) SyncReviewSummary(_ context.Context, request codereviewsvc.SyncReviewSummaryRequest) error {
	s.finalRequest = request
	s.calls = append(s.calls, "finalize")
	return s.finalizeErr
}

func statusCommentStringPtr(value string) *string {
	return &value
}

func statusCommentInt64Ptr(value int64) *int64 {
	return &value
}

func TestCodeReviewStatusCommentReviewNowLink(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		status  models.CodeReviewSessionStatus
		enabled bool
		present bool
	}{
		{"running", models.CodeReviewSessionStatusRunning, true, false},
		{"queued", models.CodeReviewSessionStatusQueued, true, false},
		{"completed", models.CodeReviewSessionStatusCompleted, true, true},
		{"failed", models.CodeReviewSessionStatusFailed, true, true},
		{"cancelled", models.CodeReviewSessionStatusCancelled, true, true},
		{"superseded", models.CodeReviewSessionStatusStale, true, false},
		{"scheduling service unavailable", models.CodeReviewSessionStatusCompleted, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sessionID := uuid.MustParse("90d8a47d-d87e-4780-90af-040f5144685a")
			link := ""
			if tt.enabled {
				link = codeReviewNowURL("https://143.test/", sessionID)
			}
			body := codeReviewStatusCommentBody(models.CodeReviewSessionMetadata{SessionID: sessionID, Status: tt.status}, nil, "https://143.test/sessions/"+sessionID.String(), link, false)
			expected := "[Request review](https://143.test/code-reviews?review_now=" + sessionID.String() + ")"
			if tt.present {
				require.Contains(t, body, expected, "rolling comment links to the authenticated confirmation for its source session")
			} else {
				require.NotContains(t, body, "[Request review]", "unsupported or superseded comment must not advertise action")
			}
			require.NotContains(t, body, "Open 143 to request", "confirmation explanation belongs in the destination dialog")
			require.NotContains(t, body, "/api/", "comment link never directly invokes a mutation endpoint")
		})
	}
}

func TestCodeReviewStatusCommentStartTime(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		status    models.CodeReviewSessionStatus
		createdAt time.Time
		expected  string
	}{
		{
			name:      "running review localizes with a daylight saving fallback",
			status:    models.CodeReviewSessionStatusRunning,
			createdAt: time.Date(2026, time.July, 23, 2, 14, 8, 0, time.UTC),
			expected:  `143 Code Reviewer has started reviewing this pull request at <relative-time datetime="2026-07-23T02:14:08Z">Jul 22, 2026 at 10:14 PM EDT</relative-time>.`,
		},
		{
			name:      "queued review localizes with a standard time fallback",
			status:    models.CodeReviewSessionStatusQueued,
			createdAt: time.Date(2026, time.January, 25, 12, 23, 16, 0, time.UTC),
			expected:  `143 Code Reviewer has started reviewing this pull request at <relative-time datetime="2026-01-25T12:23:16Z">Jan 25, 2026 at 7:23 AM EST</relative-time>.`,
		},
		{
			name:     "missing start time omits the timestamp",
			status:   models.CodeReviewSessionStatusRunning,
			expected: "143 Code Reviewer has started reviewing this pull request.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			metadata := models.CodeReviewSessionMetadata{Status: tt.status, CreatedAt: tt.createdAt}
			body := codeReviewStatusCommentBody(metadata, nil, "", "", false)
			require.Equal(t, tt.expected, body, "review announcement should use the recorded start time with a localized element and an Eastern fallback")
		})
	}
}

func TestCodeReviewStatusCommentFooterRoutes(t *testing.T) {
	t.Parallel()
	const detailURL = "https://143.test/sessions/current"
	const assessmentURL = "https://143.test/code-reviews?assessment=current"
	const reviewURL = "https://143.test/code-reviews?review_now=current"
	const evidenceURL = "https://143.test/code-reviews?recheck=baseline"
	const overrideURL = "https://143.test/code-reviews?override_size_limits=true&review_now=current"
	const start = "<!-- 143-code-review-footer:start -->"
	const end = "<!-- 143-code-review-footer:end -->"
	const oldMarkedBody = "Preserved blocker details.\n\n" + start + "\n[Re-check evidence](" + evidenceURL + ") · [View full review](https://143.test/sessions/old)\n" + end
	const cancellationReason = "Review cancelled after three consecutive attempts could not publish on unchanged analysis inputs. Push a new revision or explicitly request a fresh review to retry."
	tests := []struct {
		name            string
		status          models.CodeReviewSessionStatus
		body            string
		statusMessage   string
		failureReason   string
		replacement     bool
		decision        models.CodeReviewDecision
		acceptable      bool
		assessment      bool
		noURLs          bool
		expectedContent string
		expectedLinks   string
	}{
		{name: "approved removes saved action", status: models.CodeReviewSessionStatusCompleted, body: oldMarkedBody, decision: models.CodeReviewDecisionApproved, expectedContent: "Preserved blocker details.", expectedLinks: "[View full review](" + detailURL + ")"},
		{name: "acceptable comment is view only", status: models.CodeReviewSessionStatusCompleted, body: oldMarkedBody, decision: models.CodeReviewDecisionNeedsHumanReview, acceptable: true, expectedContent: "Preserved blocker details.", expectedLinks: "[View full review](" + detailURL + ")"},
		{name: "completed evidence action takes priority", status: models.CodeReviewSessionStatusCompleted, body: oldMarkedBody, expectedContent: "Preserved blocker details.", expectedLinks: "[Re-check evidence](" + evidenceURL + ") · [View full review](" + detailURL + ")"},
		{name: "completed recheck uses assessment detail", status: models.CodeReviewSessionStatusCompleted, body: oldMarkedBody, assessment: true, expectedContent: "Preserved blocker details.", expectedLinks: "[Re-check evidence](" + evidenceURL + ") · [View assessment](" + assessmentURL + ")"},
		{name: "completed legacy body receives action footer", status: models.CodeReviewSessionStatusCompleted, body: "❌ **143 Code Reviewer needs human review**\n\nPreserved blocker details.\n\n[View the full review](https://143.test/sessions/old)", expectedContent: "❌ **143 Code Reviewer needs human review**\n\nPreserved blocker details.", expectedLinks: "[Request review](" + reviewURL + ") · [View full review](" + detailURL + ")"},
		{name: "missing completed body", status: models.CodeReviewSessionStatusCompleted, expectedContent: "143 Code Reviewer completed its review.", expectedLinks: "[Request review](" + reviewURL + ") · [View full review](" + detailURL + ")"},
		{name: "missing approved body", status: models.CodeReviewSessionStatusCompleted, decision: models.CodeReviewDecisionApproved, expectedContent: "143 Code Reviewer approved this PR.", expectedLinks: "[View full review](" + detailURL + ")"},
		{name: "failed discards staged result", status: models.CodeReviewSessionStatusFailed, body: oldMarkedBody, expectedContent: "143 Code Reviewer could not complete this review.", expectedLinks: "[Request review](" + reviewURL + ") · [View full review](" + detailURL + ")"},
		{name: "failed recheck has details only", status: models.CodeReviewSessionStatusFailed, body: oldMarkedBody, assessment: true, expectedContent: "143 Code Reviewer could not complete this review.", expectedLinks: "[View assessment](" + assessmentURL + ")"},
		{name: "cancelled discards saved evidence action", status: models.CodeReviewSessionStatusCancelled, body: oldMarkedBody, expectedContent: "This 143 code review was cancelled.", expectedLinks: "[Request review](" + reviewURL + ") · [View full review](" + detailURL + ")"},
		{name: "loop cancellation preserves reason before retry footer", status: models.CodeReviewSessionStatusCancelled, body: oldMarkedBody, statusMessage: " " + cancellationReason + " ", expectedContent: "This 143 code review was cancelled.\n\n" + cancellationReason, expectedLinks: "[Request review](" + reviewURL + ") · [View full review](" + detailURL + ")"},
		{name: "superseded is view only", status: models.CodeReviewSessionStatusStale, body: oldMarkedBody, expectedContent: "143 Code Reviewer superseded this assessment before publication.", expectedLinks: "[View full review](" + detailURL + ")"},
		{name: "disabled repository has no replacement", status: models.CodeReviewSessionStatusStale, failureReason: fullAssessmentPolicyDisabledReason, expectedContent: "143 Code Reviewer stopped this review because reviews were disabled for this repository before publication.", expectedLinks: "[View full review](" + detailURL + ")"},
		{name: "generic ineligibility has no replacement", status: models.CodeReviewSessionStatusStale, failureReason: fullAssessmentIneligibleReason, expectedContent: "143 Code Reviewer stopped this review because it was no longer eligible for publication.", expectedLinks: "[View full review](" + detailURL + ")"},
		{name: "confirmed replacement is visible", status: models.CodeReviewSessionStatusStale, failureReason: "repository review policy changed before publication", replacement: true, expectedContent: "143 Code Reviewer superseded this assessment because the repository review policy changed before publication.\n\nA replacement review was queued.", expectedLinks: "[View full review](" + detailURL + ")"},
		{name: "active staged result remains hidden", status: models.CodeReviewSessionStatusRunning, body: oldMarkedBody, expectedContent: "143 Code Reviewer has started reviewing this pull request.", expectedLinks: "[Follow review](" + detailURL + ")"},
		{name: "queued uses follow", status: models.CodeReviewSessionStatusQueued, expectedContent: "143 Code Reviewer has started reviewing this pull request.", expectedLinks: "[Follow review](" + detailURL + ")"},
		{name: "active provisional strips actions", status: models.CodeReviewSessionStatusRunning, body: models.CodeReviewProvisionalReviewHeading + "\n\n" + oldMarkedBody, expectedContent: models.CodeReviewProvisionalReviewHeading + "\n\nPreserved blocker details.", expectedLinks: "[Follow review](" + detailURL + ")"},
		{name: "active provisional keeps the size override", status: models.CodeReviewSessionStatusRunning, body: models.CodeReviewProvisionalReviewHeading + "\n\nPreserved blocker details.\n\n" + start + "\n[Re-check evidence](" + evidenceURL + ") · [Override size limits](" + overrideURL + ") · [Follow review](" + detailURL + ")\n" + end, expectedContent: models.CodeReviewProvisionalReviewHeading + "\n\nPreserved blocker details.", expectedLinks: "[Override size limits](" + overrideURL + ") · [Follow review](" + detailURL + ")"},
		{name: "empty URLs omit footer", status: models.CodeReviewSessionStatusCompleted, body: "Preserved blocker details.", noURLs: true, expectedContent: "Preserved blocker details."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stored := tt.body
			metadata := models.CodeReviewSessionMetadata{Status: tt.status, StatusMessage: &tt.statusMessage, FinalReviewBody: &stored, Acceptable: &tt.acceptable}
			metadata.FailureReason = &tt.failureReason
			if tt.replacement {
				metadata.SupersededBySessionID = new(uuid.New())
			}
			if tt.decision != "" {
				metadata.Decision = &tt.decision
			}
			detail, request := detailURL, reviewURL
			if tt.assessment {
				detail, request = assessmentURL, ""
			}
			if tt.noURLs {
				detail, request = "", ""
			}
			expected := tt.expectedContent
			if tt.expectedLinks != "" {
				expected += "\n\n" + start + "\n" + tt.expectedLinks + "\n" + end
			}
			actual := codeReviewStatusCommentBody(metadata, nil, detail, request, false)
			require.Equal(t, expected, actual, "status should preserve its relevant result and expose only the applicable grouped footer")
			require.Equal(t, tt.body, stored, "rolling comment formatting must not rewrite the stored publication body")
		})
	}
}

func TestCodeReviewActiveCommentPreservesHistoricalDetailWithoutActions(t *testing.T) {
	t.Parallel()
	const previousURL = "https://143.test/sessions/previous"
	const currentURL = "https://143.test/sessions/current"
	tests := []struct{ name, previousBody string }{
		{name: "legacy links", previousBody: "❌ **143 Code Reviewer needs human review**\n\nPrevious blockers.\n\n[View the full review](" + previousURL + ")\n\n[Request Full Re-Review Now](https://143.test/code-reviews?review_now=previous) · Open 143 to request a review of your latest pushed changes. If a running or completed review already covers those changes, 143 may use it instead of starting another."},
		{name: "marked evidence footer", previousBody: "❌ **143 Code Reviewer needs human review**\n\nPrevious blockers.\n\n<!-- 143-code-review-footer:start -->\n[Re-check evidence](https://143.test/code-reviews?recheck=previous) · [View full review](" + previousURL + ")\n<!-- 143-code-review-footer:end -->"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stored := tt.previousBody
			message := "Waiting for GitHub checks."
			provisional := models.CodeReviewProvisionalReviewHeading + "\n\nCurrent policy blocker."
			body := codeReviewStatusCommentBody(models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusRunning, StatusMessage: &message, FinalReviewBody: &provisional}, &models.CodeReviewSessionMetadata{FinalReviewBody: &stored}, currentURL, "https://143.test/code-reviews?review_now=current", false)
			require.Contains(t, body, provisional+"\n\n"+message, "current blockers and operational progress should precede the prior verdict")
			require.Contains(t, body, "<summary>Previous review result</summary>\n\n❌ **143 Code Reviewer needs human review**\n\nPrevious blockers.\n\n[View previous review]("+previousURL+")", "prior result and detail navigation should remain explicitly historical")
			require.NotContains(t, body, "?recheck=", "historical evidence action must not compete with the active review")
			require.NotContains(t, body, "?review_now=", "active comment must not expose a new review request")
			require.Equal(t, 1, strings.Count(body, "<!-- 143-code-review-footer:start -->"), "active comment should have exactly one primary footer")
			require.True(t, strings.HasSuffix(body, "[Follow review]("+currentURL+")\n<!-- 143-code-review-footer:end -->"), "active detail belongs in the final footer")
			require.Equal(t, tt.previousBody, stored, "history composition must leave the saved previous body unchanged")
		})
	}
}

func TestCodeReviewActiveCommentMissingPreviousBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		decision   models.CodeReviewDecision
		acceptable bool
		expected   string
	}{
		{name: "approved previous review", decision: models.CodeReviewDecisionApproved, acceptable: true, expected: "143 Code Reviewer approved this PR."},
		{name: "acceptable comment only", decision: models.CodeReviewDecisionCommentOnly, acceptable: true, expected: "143 Code Reviewer completed its previous review."},
		{name: "blocked previous review", decision: models.CodeReviewDecisionNeedsHumanReview, expected: "143 Code Reviewer completed its previous review."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			previous := models.CodeReviewSessionMetadata{Decision: &tt.decision, Acceptable: &tt.acceptable}
			actual := codeReviewStatusCommentBody(models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusRunning}, &previous, "", "", false)
			expected := "143 Code Reviewer has started reviewing this pull request.\n\n<details>\n<summary>Previous review result</summary>\n\n" + tt.expected + "\n\n</details>"
			require.Equal(t, expected, actual, "missing previous body must distinguish acceptable comment-only outcomes from an actual approval")
		})
	}
}

type statusCommentSchedulingStub struct {
	*codeReviewLifecycleStub
	enabled bool
}

func (s *statusCommentSchedulingStub) SchedulingEnabled() bool { return s.enabled }
func (s *statusCommentSchedulingStub) ReconcileSchedule(context.Context, models.CodeReviewScheduleWake) error {
	panic("comment rendering must not execute review scheduling")
}

func TestCodeReviewStatusCommentCancelledReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		message  *string
		expected string
	}{
		{name: "ordinary cancellation", expected: "This 143 code review was cancelled."},
		{name: "blank cancellation message", message: statusCommentStringPtr("  "), expected: "This 143 code review was cancelled."},
		{name: "loop cancellation explains recovery", message: statusCommentStringPtr(" Review cancelled after three consecutive attempts could not publish on unchanged analysis inputs. Push a new revision or explicitly request a fresh review to retry. "), expected: "This 143 code review was cancelled.\n\nReview cancelled after three consecutive attempts could not publish on unchanged analysis inputs. Push a new revision or explicitly request a fresh review to retry."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := codeReviewStatusCommentBody(models.CodeReviewSessionMetadata{Status: models.CodeReviewSessionStatusCancelled, StatusMessage: tt.message}, nil, "", "", false)
			require.Equal(t, tt.expected, body, "cancelled status comment must preserve its actionable reason")
		})
	}
}
