package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

// Authentication may fall back to a different membership when the selected
// workspace is no longer accessible. Bind explicit write intent to that scope.
func activeOrgHeaderMatches(r *http.Request, orgID uuid.UUID) bool {
	requested := r.Header.Values(middleware.ActiveOrgHeader)
	return len(requested) == 0 ||
		(len(requested) == 1 && orgID != uuid.Nil && strings.EqualFold(strings.TrimSpace(requested[0]), orgID.String()))
}

type browserOperationStartContextKey struct{}

// encodeCursor produces an opaque, base64-encoded cursor from a created_at
// timestamp and a string-encoded ID. Format: "RFC3339Nano,id" → base64.
func encodeCursor(createdAt time.Time, id string) string {
	raw := fmt.Sprintf("%s,%s", createdAt.UTC().Format(time.RFC3339Nano), id)
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

// decodeCursor is the inverse of encodeCursor. It returns the timestamp and the
// raw ID string; callers are responsible for parsing the ID into its final type.
func decodeCursor(cursor string) (time.Time, string, error) {
	b, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid cursor encoding: %w", err)
	}
	parts := strings.SplitN(string(b), ",", 2)
	if len(parts) != 2 {
		return time.Time{}, "", fmt.Errorf("invalid cursor format")
	}
	t, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid cursor timestamp: %w", err)
	}
	return t, parts[1], nil
}

func queryInt(r *http.Request, key string, defaultVal int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return defaultVal
	}
	return n
}

// clampListLimit bounds a page-size request to [1, maxLimit], substituting the
// default when zero/negative. Keeping the clamp in the handler (not silently
// inside the store) means the value passed to the store equals the value used
// to compute next_cursor — otherwise a caller who asked for limit=1000 could
// get back 25 rows with no cursor and believe there were no more pages.
func clampListLimit(requested, defaultLimit, maxLimit int) int {
	if requested <= 0 {
		return defaultLimit
	}
	if requested > maxLimit {
		return maxLimit
	}
	return requested
}

func parsePositiveInt(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("value must be a positive integer")
	}
	return n, nil
}

func parsePositiveInt64(raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("value must be a positive integer")
	}
	return n, nil
}

func parseUUIDList(raw string) ([]uuid.UUID, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("no valid UUIDs provided")
	}

	parts := strings.Split(raw, ",")
	ids := make([]uuid.UUID, 0, len(parts))
	seen := make(map[uuid.UUID]struct{}, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := uuid.Parse(part)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no valid UUIDs provided")
	}
	return ids, nil
}

func parseRequiredUUIDQuery(w http.ResponseWriter, r *http.Request, key string) (uuid.UUID, bool) {
	value := strings.TrimSpace(r.URL.Query().Get(key))
	if value == "" {
		writeError(w, r, http.StatusBadRequest, "INVALID_QUERY", key+" is required")
		return uuid.Nil, false
	}
	id, err := uuid.Parse(value)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_QUERY", "invalid "+key)
		return uuid.Nil, false
	}
	return id, true
}

func strPtr(s string) *string { return &s }

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func apiTokenAllowsRepository(token *models.APIToken, repoID uuid.UUID) bool {
	if token == nil || len(token.RepositoryIDs) == 0 {
		return true
	}
	for _, allowed := range token.RepositoryIDs {
		if allowed == repoID {
			return true
		}
	}
	return false
}

// clearWriteDeadline disables the global http.Server WriteTimeout for a
// single in-flight request. Use it at the top of handlers whose work can
// legitimately exceed the server-wide WriteTimeout — preview start in
// particular blends snapshot restore (~10s), infra image pull (~30s), and
// readiness probes (90s default), and the 15s server WriteTimeout will
// otherwise drop the connection mid-handler. The dropped connection
// surfaces to the API caller as `EOF` and to the user as a 502 with no
// usable error code, hiding the real failure.
//
// Scoped per-response: Go's http.Server re-arms WriteTimeout on the next
// request that arrives on the same keep-alive connection. The request
// context's own deadline (driven by the client connection or the
// worker_client's 10-minute timeout) still bounds the handler.
//
// Stop / StopActivePreviewForSession deliberately do NOT clear the
// deadline: those paths only signal an existing container and complete
// well within the 15s budget; keeping the default catches a genuinely
// stuck stop instead of letting it hang the connection.
//
// Logs at Debug and returns silently on response writers that don't
// support http.ResponseController — this is a perf/UX optimization, not
// a correctness requirement, so degrading to the default WriteTimeout
// is acceptable for those cases.
func clearWriteDeadline(w http.ResponseWriter, r *http.Request) {
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		zerolog.Ctx(r.Context()).Debug().Err(err).Msg("could not clear write deadline; continuing with server default")
	}
}

// setResponseWriteDeadline replaces the server-wide write deadline with a
// bounded operation-specific deadline. This preserves a useful JSON error when
// a long browser operation reaches its own timeout instead of surfacing EOF.
func setResponseWriteDeadline(w http.ResponseWriter, r *http.Request, timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		zerolog.Ctx(r.Context()).Debug().Err(err).Dur("response_timeout", timeout).Msg("response writer does not support an operation-specific write deadline")
	}
}

func withBrowserOperationStart(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), browserOperationStartContextKey{}, time.Now()))
}

func browserOperationElapsed(r *http.Request) time.Duration {
	if r == nil {
		return 0
	}
	startedAt, _ := r.Context().Value(browserOperationStartContextKey{}).(time.Time)
	if startedAt.IsZero() {
		return 0
	}
	return time.Since(startedAt)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Encode directly to the response writer. If encoding fails, the status
	// header is already sent so we can only log — http.Error would attempt a
	// second WriteHeader which is a no-op and prints a warning.
	_ = json.NewEncoder(w).Encode(v)
}

// writeError logs the error and writes a JSON error response. It logs at Error
// level for 5xx status codes and Info level for 4xx. If an error is provided
// via errs, it is attached to the log entry with .Err().
func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string, errs ...error) {
	writeErrorWithDetails(w, r, status, code, message, nil, errs...)
}

func writeErrorWithDetails(w http.ResponseWriter, r *http.Request, status int, code, message string, details any, errs ...error) {
	logger := zerolog.Ctx(r.Context()).With().Str("code", code).Int("status", status).Logger()
	var evt *zerolog.Event
	if status >= 500 {
		evt = logger.Error()
	} else {
		evt = logger.Info()
	}
	if len(errs) > 0 && errs[0] != nil {
		evt = evt.Err(errs[0])
	}
	evt.Msg(message)

	writeJSON(w, status, models.ErrorResponse{
		Error: models.ErrorDetail{Code: code, Message: message, Details: details},
	})
}

// nilIfEmpty returns a pointer to s, or nil when s is the empty string.
// Used when mapping optional string fields to nullable DB columns.
func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func trimOptionalString(s *string) *string {
	if s == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func parseOptionalRFC3339(w http.ResponseWriter, r *http.Request, raw *string) (*time.Time, bool) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, true
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*raw))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_TIMESTAMP", "timestamp must be RFC3339")
		return nil, false
	}
	return &parsed, true
}

// derefStrPtr dereferences a nullable string pointer, returning "" for nil.
func derefStrPtr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// automationOwnershipGuard reports whether a per-target automation
// generation owns a session. It is a narrow interface so a handler depends
// on the check rather than on the session store, and so a test can install
// an owned session without a database.
type automationOwnershipGuard interface {
	RejectIfAutomationOwned(ctx context.Context, orgID, sessionID uuid.UUID) error
}

// rejectAutomationOwnedSession answers 409 SESSION_AUTOMATION_OWNED when a
// per-target automation generation owns the session, and reports whether it
// answered. An owned session accepts no human turn: its thread belongs to
// the automation's next turn (design doc 125). The details name the target
// and the Reset action that hands the session back, and say whether the
// release is already pending because the generation is retired and the
// current turn is still finishing.
func rejectAutomationOwnedSession(w http.ResponseWriter, r *http.Request, guard automationOwnershipGuard, orgID, sessionID uuid.UUID) bool {
	if guard == nil {
		return false
	}
	err := guard.RejectIfAutomationOwned(r.Context(), orgID, sessionID)
	if err == nil {
		return false
	}
	var owned *models.SessionAutomationOwnedError
	if !errors.As(err, &owned) {
		writeError(w, r, http.StatusInternalServerError, "SESSION_LOOKUP_FAILED", "failed to check session ownership", err)
		return true
	}
	writeErrorWithDetails(w, r, http.StatusConflict, "SESSION_AUTOMATION_OWNED",
		"this session belongs to an automation target; reset the target to take it over",
		owned.Owner)
	return true
}

// writeAutomationOwnedError answers a *models.SessionAutomationOwnedError
// returned from a service, and reports whether it answered.
func writeAutomationOwnedError(w http.ResponseWriter, r *http.Request, err error) bool {
	var owned *models.SessionAutomationOwnedError
	if !errors.As(err, &owned) {
		return false
	}
	writeErrorWithDetails(w, r, http.StatusConflict, "SESSION_AUTOMATION_OWNED",
		"this session belongs to an automation target; reset the target to take it over",
		owned.Owner)
	return true
}

// rejectCodeReviewOwnedSession keeps the reused orchestrator conversation
// behind review actions, including the period between two assessments.
func rejectCodeReviewOwnedSession(w http.ResponseWriter, r *http.Request, guard any, orgID, sessionID uuid.UUID) bool {
	owner, ok := guard.(interface {
		RejectIfCodeReviewOwned(context.Context, uuid.UUID, uuid.UUID) error
	})
	if !ok {
		return false
	}
	err := owner.RejectIfCodeReviewOwned(r.Context(), orgID, sessionID)
	if err == nil {
		return false
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, http.StatusNotFound, "NOT_FOUND", "session not found")
		return true
	}
	if writeCodeReviewOwnedError(w, r, err) {
		return true
	}
	writeError(w, r, http.StatusInternalServerError, "SESSION_LOOKUP_FAILED", "failed to check code review ownership", err)
	return true
}

func writeCodeReviewOwnedError(w http.ResponseWriter, r *http.Request, err error) bool {
	var owned *models.SessionCodeReviewOwnedError
	if !errors.As(err, &owned) {
		return false
	}
	writeErrorWithDetails(w, r, http.StatusConflict, "SESSION_CODE_REVIEW_OWNED",
		"this session belongs to a code review; use the pull request review actions",
		map[string]any{"pull_request_id": owned.PullRequestID, "release_pending": false})
	return true
}
