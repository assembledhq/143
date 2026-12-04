package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
)

type codeReviewBulkRetryServiceStub struct {
	calls       int
	input       codereviewsvc.BulkRetryInput
	ctxDeadline time.Time
	result      codereviewsvc.BulkRetryResult
	err         error
}

func (s *codeReviewBulkRetryServiceStub) BulkRetryReviews(ctx context.Context, input codereviewsvc.BulkRetryInput) (codereviewsvc.BulkRetryResult, error) {
	s.calls++
	s.input = input
	s.ctxDeadline, _ = ctx.Deadline()
	return s.result, s.err
}

// newBulkRetryRequest pins org_id to the request's org, as the documented
// client does, then delegates to newRawBulkRetryRequest.
func newBulkRetryRequest(t *testing.T, orgID, userID uuid.UUID, body string) *http.Request {
	t.Helper()
	require.True(t, strings.HasPrefix(body, "{"), "bulk retry test bodies should be JSON objects")
	pinned := `{"org_id":"` + orgID.String() + `"`
	if rest := strings.TrimPrefix(body, "{"); rest != "}" {
		pinned += "," + rest
	} else {
		pinned += "}"
	}
	return newRawBulkRetryRequest(t, orgID, userID, pinned)
}

func newRawBulkRetryRequest(t *testing.T, orgID, userID uuid.UUID, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/code-reviews/bulk-retry", strings.NewReader(body))
	ctx := middleware.WithOrgID(req.Context(), orgID)
	ctx = middleware.WithUser(ctx, &models.User{ID: userID, OrgID: orgID, Role: "admin"})
	return req.WithContext(ctx)
}

func TestCodeReviewHandler_BulkRetryRejectsInvalidRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		body         string
		expectedBody string
	}{
		{name: "requires a window", body: `{}`, expectedBody: "created_after and created_before are required"},
		{name: "requires an ordered window", body: `{"created_after":"2026-01-02T00:00:00Z","created_before":"2026-01-01T00:00:00Z"}`, expectedBody: "created_before must be after created_after"},
		{name: "bounds the window", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-03-01T00:00:00Z"}`, expectedBody: "31 days or shorter"},
		{name: "bounds the page size", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","limit":51}`, expectedBody: "limit must be between 1 and 50"},
		{name: "rejects negative page size", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","limit":-1}`, expectedBody: "limit must be between 1 and 50"},
		{name: "rejects unknown status codes", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","status_codes":["nope"]}`, expectedBody: "unknown status code"},
		{name: "rejects unknown trigger sources", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","trigger_source":"nope"}`, expectedBody: "not a known trigger source"},
		{name: "rejects malformed cursors", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","cursor":"!!"}`, expectedBody: "cursor is invalid"},
		{name: "rejects cursors without a uuid", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","cursor":"` + encodeCursor(time.Now(), "not-a-uuid") + `"}`, expectedBody: "cursor is invalid"},
		{name: "rejects long reason filters", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","reason_contains":"` + strings.Repeat("x", 201) + `"}`, expectedBody: "200 characters or fewer"},
		{name: "rejects unknown fields", body: `{"surprise":true}`, expectedBody: "INVALID_BODY"},
		{name: "rejects a window ending in the future", body: `{"created_after":"2026-01-01T00:00:00Z","created_before":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`, expectedBody: "must not be in the future"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			service := &codeReviewBulkRetryServiceStub{}
			handler := NewCodeReviewHandler(nil, nil)
			handler.SetBulkRetryService(service)
			rr := httptest.NewRecorder()

			handler.BulkRetry(rr, newBulkRetryRequest(t, uuid.New(), uuid.New(), tt.body))

			require.Equal(t, http.StatusBadRequest, rr.Code, "invalid bulk retry requests should be rejected")
			require.Contains(t, rr.Body.String(), tt.expectedBody, "rejection should explain the invalid field")
			require.Equal(t, 0, service.calls, "invalid requests should not select or retry reviews")
		})
	}
}

func TestCodeReviewHandler_BulkRetryPinsTheOrganization(t *testing.T) {
	t.Parallel()

	window := `"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","execute":true`
	tests := []struct {
		name         string
		body         func(activeOrgID uuid.UUID) string
		expectedCode int
		expectedBody string
	}{
		{name: "requires the intended org", body: func(uuid.UUID) string { return `{` + window + `}` }, expectedCode: http.StatusBadRequest, expectedBody: "org_id is required"},
		{name: "rejects a nil org", body: func(uuid.UUID) string { return `{"org_id":"` + uuid.Nil.String() + `",` + window + `}` }, expectedCode: http.StatusBadRequest, expectedBody: "org_id is required"},
		{
			name:         "rejects a session that resolved to a different org",
			body:         func(uuid.UUID) string { return `{"org_id":"` + uuid.NewString() + `",` + window + `}` },
			expectedCode: http.StatusConflict, expectedBody: "ORG_MISMATCH",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			activeOrgID := uuid.New()
			service := &codeReviewBulkRetryServiceStub{}
			handler := NewCodeReviewHandler(nil, nil)
			handler.SetBulkRetryService(service)
			rr := httptest.NewRecorder()

			handler.BulkRetry(rr, newRawBulkRetryRequest(t, activeOrgID, uuid.New(), tt.body(activeOrgID)))

			require.Equal(t, tt.expectedCode, rr.Code, "bulk retry should refuse to act on an org the operator did not pin")
			require.Contains(t, rr.Body.String(), tt.expectedBody, "the refusal should name the org problem")
			require.Equal(t, 0, service.calls, "an unpinned or mismatched org must not select or retry reviews")
		})
	}
}

func TestCodeReviewHandler_BulkRetryReportsServiceState(t *testing.T) {
	t.Parallel()

	body := `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z"}`
	tests := []struct {
		name         string
		service      *codeReviewBulkRetryServiceStub
		expectedCode int
		expectedBody string
	}{
		{name: "fails closed without a service", expectedCode: http.StatusServiceUnavailable, expectedBody: "CODE_REVIEW_RETRY_UNAVAILABLE"},
		{name: "reports selection failures", service: &codeReviewBulkRetryServiceStub{err: errors.New("db down")}, expectedCode: http.StatusInternalServerError, expectedBody: "CODE_REVIEW_BULK_RETRY_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := NewCodeReviewHandler(nil, nil)
			if tt.service != nil {
				handler.SetBulkRetryService(tt.service)
			}
			rr := httptest.NewRecorder()

			handler.BulkRetry(rr, newBulkRetryRequest(t, uuid.New(), uuid.New(), body))

			require.Equal(t, tt.expectedCode, rr.Code, "bulk retry should surface service availability")
			require.Contains(t, rr.Body.String(), tt.expectedBody, "bulk retry should return a stable error code")
		})
	}
}

func TestCodeReviewHandler_BulkRetryDryRunPassesFilters(t *testing.T) {
	t.Parallel()

	orgID := uuid.New()
	cursorAt := time.Date(2026, 1, 1, 6, 0, 0, 0, time.UTC)
	cursorID := uuid.New()
	nextID := uuid.New()
	nextAt := time.Date(2026, 1, 1, 7, 0, 0, 0, time.UTC)
	eligible := codereviewsvc.BulkRetryItem{SessionID: uuid.New(), Outcome: codereviewsvc.BulkRetryOutcomeEligible}
	skipped := codereviewsvc.BulkRetryItem{SessionID: uuid.New(), Outcome: codereviewsvc.BulkRetryOutcomeSkipped, SkipReason: codereviewsvc.RetryReviewConflictHeadChanged}
	service := &codeReviewBulkRetryServiceStub{result: codereviewsvc.BulkRetryResult{
		Items: []codereviewsvc.BulkRetryItem{eligible, skipped},
		Next:  &codereviewsvc.BulkRetryCursor{CreatedAt: nextAt, MetadataID: nextID},
	}}
	handler := NewCodeReviewHandler(nil, nil)
	handler.SetBulkRetryService(service)
	body := `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z",` +
		`"status_codes":["reviewer_failed"],"reason_contains":" timed out ","trigger_source":"auto_policy",` +
		`"limit":10,"cursor":"` + encodeCursor(cursorAt, cursorID.String()) + `"}`
	rr := httptest.NewRecorder()
	before := time.Now()

	handler.BulkRetry(rr, newBulkRetryRequest(t, orgID, uuid.New(), body))

	require.Equal(t, http.StatusOK, rr.Code, "dry run should succeed")
	triggerSource := models.CodeReviewTriggerSourceAutoPolicy
	require.Equal(t, models.CodeReviewRetryCandidateFilter{
		CreatedAfter:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		CreatedBefore:  time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		StatusCodes:    []models.CodeReviewStatusCode{models.CodeReviewStatusCodeReviewerFailed},
		ReasonContains: "timed out",
		TriggerSource:  &triggerSource,
		AfterCreatedAt: &cursorAt,
		AfterID:        &cursorID,
		Limit:          10,
	}, service.input.Filter, "handler should pass the parsed filter to the service")
	require.Equal(t, orgID, service.input.OrgID, "bulk retry should be scoped to the caller's org")
	require.False(t, service.input.Execute, "bulk retry should default to a dry run")
	require.Equal(t, codeReviewBulkRetryDelay, service.input.Delay, "bulk retry should pace retries")
	require.WithinDuration(t, before.Add(codeReviewBulkRetryTimeBudget), service.input.Deadline, 2*time.Second, "bulk retry should stop starting retries well inside the write timeout")
	require.WithinDuration(t, before.Add(codeReviewBulkRetryHardLimit), service.ctxDeadline, 2*time.Second, "bulk retry should cancel in-flight work before the write timeout")
	require.Less(t, codeReviewBulkRetryHardLimit, 15*time.Second, "the hard limit should leave time to write the response")

	var response models.SingleResponse[codeReviewBulkRetryResponse]
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &response), "response should decode")
	nextCursor := encodeCursor(nextAt, nextID.String())
	require.Equal(t, codeReviewBulkRetryResponse{
		Items:      []codereviewsvc.BulkRetryItem{eligible, skipped},
		Summary:    codeReviewBulkRetrySummary{Eligible: 1, Skipped: 1},
		NextCursor: &nextCursor,
	}, response.Data, "dry run should list every candidate with a summary and resume cursor")
}

func TestCodeReviewHandler_BulkRetryDefaultsPageSize(t *testing.T) {
	t.Parallel()

	service := &codeReviewBulkRetryServiceStub{result: codereviewsvc.BulkRetryResult{Done: true}}
	handler := NewCodeReviewHandler(nil, nil)
	handler.SetBulkRetryService(service)
	rr := httptest.NewRecorder()

	handler.BulkRetry(rr, newBulkRetryRequest(t, uuid.New(), uuid.New(), `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z"}`))

	require.Equal(t, http.StatusOK, rr.Code, "dry run should succeed")
	require.Equal(t, codeReviewBulkRetryDefaultLimit, service.input.Filter.Limit, "an omitted limit should use the default page size")
	require.JSONEq(t, `{"data":{"execute":false,"items":[],"summary":{"eligible":0,"skipped":0,"started":0,"conflict":0,"error":0,"not_attempted":0},"done":true,"next_cursor":null}}`,
		rr.Body.String(), "an exhausted selection should report done without a cursor")
}

// auditDetailsMatcher matches the audit details argument by decoded value.
type auditDetailsMatcher struct {
	expected map[string]any
}

func (m auditDetailsMatcher) Match(value any) bool {
	raw, ok := value.(json.RawMessage)
	if !ok {
		return false
	}
	var actual map[string]any
	if err := json.Unmarshal(raw, &actual); err != nil {
		return false
	}
	for key, want := range m.expected {
		if actual[key] != want {
			return false
		}
	}
	return true
}

func expectBulkRetryAuditInsert(mock pgxmock.PgxPoolIface, orgID uuid.UUID, previous, replacement uuid.UUID, dispatchStatus string) {
	resourceID := previous.String()
	mock.ExpectQuery("INSERT INTO audit_logs").
		WithArgs(
			orgID, pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			models.AuditActionCodeReviewRetried, models.AuditResourceCodeReview, &resourceID,
			auditDetailsMatcher{expected: map[string]any{
				"previous_session_id":    previous.String(),
				"replacement_session_id": replacement.String(),
				"dispatch_status":        dispatchStatus,
				"bulk":                   true,
			}},
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), &replacement, pgxmock.AnyArg(),
		).
		WillReturnRows(pgxmock.NewRows([]string{"id", "created_at"}).AddRow(int64(1), time.Now()))
}

func TestCodeReviewHandler_BulkRetryExecuteAuditsEachReplacement(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	orgID := uuid.New()
	started := codereviewsvc.BulkRetryItem{SessionID: uuid.New(), Outcome: codereviewsvc.BulkRetryOutcomeStarted}
	started.Retry = &codereviewsvc.RetryReviewResult{PreviousSessionID: started.SessionID, SessionID: uuid.New(), MetadataID: uuid.New(), JobID: uuid.New()}
	dispatchFailed := codereviewsvc.BulkRetryItem{SessionID: uuid.New(), Outcome: codereviewsvc.BulkRetryOutcomeError, Error: "queue unavailable"}
	dispatchFailed.Retry = &codereviewsvc.RetryReviewResult{PreviousSessionID: dispatchFailed.SessionID, SessionID: uuid.New(), MetadataID: uuid.New()}
	conflict := codereviewsvc.BulkRetryItem{SessionID: uuid.New(), Outcome: codereviewsvc.BulkRetryOutcomeConflict, ConflictCode: codereviewsvc.RetryReviewConflictPRClosed}
	notAttempted := codereviewsvc.BulkRetryItem{SessionID: uuid.New(), Outcome: codereviewsvc.BulkRetryOutcomeNotAttempted}
	wait := 1500 * time.Millisecond
	service := &codeReviewBulkRetryServiceStub{result: codereviewsvc.BulkRetryResult{
		Items:      []codereviewsvc.BulkRetryItem{started, dispatchFailed, conflict, notAttempted},
		StopReason: codereviewsvc.BulkRetryStopRateLimited,
		RetryAfter: &wait,
	}}
	handler := NewCodeReviewHandler(nil, nil)
	handler.SetBulkRetryService(service)
	handler.SetAuditEmitter(newAuditEmitterForTest(mock))
	expectBulkRetryAuditInsert(mock, orgID, started.SessionID, started.Retry.SessionID, "queued")
	expectBulkRetryAuditInsert(mock, orgID, dispatchFailed.SessionID, dispatchFailed.Retry.SessionID, "dispatch_failed")
	rr := httptest.NewRecorder()

	handler.BulkRetry(rr, newBulkRetryRequest(t, orgID, uuid.New(), `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","execute":true}`))

	require.Equal(t, http.StatusOK, rr.Code, "an execute page should report per-item outcomes")
	require.True(t, service.input.Execute, "execute should be passed to the service")
	require.Equal(t, "2", rr.Header().Get("Retry-After"), "a rate-limited page should round the wait up to whole seconds")
	require.NoError(t, mock.ExpectationsWereMet(), "every created replacement should be audited like a single retry")
	var response models.SingleResponse[codeReviewBulkRetryResponse]
	require.NoError(t, json.NewDecoder(bytes.NewReader(rr.Body.Bytes())).Decode(&response), "response should decode")
	require.Equal(t, codeReviewBulkRetrySummary{Started: 1, Conflict: 1, Error: 1, NotAttempted: 1}, response.Data.Summary, "summary should count each outcome")
	require.Equal(t, codereviewsvc.BulkRetryStopRateLimited, response.Data.StopReason, "response should explain why the page stopped")
	require.False(t, response.Data.Done, "a stopped page should not report done")
	require.Nil(t, response.Data.NextCursor, "a page that settled nothing should resume from the start")
}

func TestCodeReviewHandler_BulkRetryAuditsAfterClientCancellation(t *testing.T) {
	t.Parallel()

	mock, err := pgxmock.NewPool()
	require.NoError(t, err, "pgxmock should initialize")
	defer mock.Close()
	orgID := uuid.New()
	started := codereviewsvc.BulkRetryItem{SessionID: uuid.New(), Outcome: codereviewsvc.BulkRetryOutcomeStarted}
	started.Retry = &codereviewsvc.RetryReviewResult{PreviousSessionID: started.SessionID, SessionID: uuid.New(), MetadataID: uuid.New()}
	handler := NewCodeReviewHandler(nil, nil)
	handler.SetBulkRetryService(&codeReviewBulkRetryServiceStub{result: codereviewsvc.BulkRetryResult{Items: []codereviewsvc.BulkRetryItem{started}, Done: true}})
	cancelledInserts := &cancellationRecordingDB{DBTX: mock}
	handler.SetAuditEmitter(db.NewAuditEmitter(db.NewAuditLogStore(cancelledInserts), zerolog.Nop()))
	expectBulkRetryAuditInsert(mock, orgID, started.SessionID, started.Retry.SessionID, "queued")
	req := newBulkRetryRequest(t, orgID, uuid.New(), `{"created_after":"2026-01-01T00:00:00Z","created_before":"2026-01-02T00:00:00Z","execute":true}`)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	rr := httptest.NewRecorder()

	handler.BulkRetry(rr, req.WithContext(ctx))

	require.NoError(t, mock.ExpectationsWereMet(), "a committed replacement should be audited even after the caller disconnects")
	require.Equal(t, 0, cancelledInserts.cancelled, "audit inserts should not run on the caller's cancelled context")
}

// cancellationRecordingDB counts queries issued on an already-cancelled
// context; pgxmock itself ignores cancellation.
type cancellationRecordingDB struct {
	db.DBTX
	cancelled int
}

func (d *cancellationRecordingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if ctx.Err() != nil {
		d.cancelled++
	}
	return d.DBTX.QueryRow(ctx, sql, args...)
}
