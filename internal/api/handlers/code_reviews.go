package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/api/sse"
	"github.com/assembledhq/143/internal/cache"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/metrics"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

var (
	errCodeReviewStreamOrgInvalid   = errors.New("invalid code review stream org")
	errCodeReviewStreamOrgForbidden = errors.New("forbidden code review stream org")
	errCodeReviewStreamUnauthorized = errors.New("unauthorized code review stream request")
)

type codeReviewMembershipStore interface {
	Get(ctx context.Context, userID, orgID uuid.UUID) (models.OrganizationMembership, error)
}

type codeReviewRetryService interface {
	RetryReview(ctx context.Context, input codereviewsvc.RetryReviewInput) (codereviewsvc.RetryReviewResult, error)
}

// codeReviewDisputeService is the handler's view of the dispute service. It is
// an interface for the same reason codeReviewRetryService is: the endpoints
// carry authorization, version-conflict, and error-classification logic that
// has to be testable without a database.
type codeReviewDisputeService interface {
	FileInApp(ctx context.Context, input codereviewsvc.FileCodeReviewDisputeInput) (models.CodeReviewDispute, error)
	ListBySession(ctx context.Context, orgID, sessionID uuid.UUID, cursor *uuid.UUID, limit int) (models.CodeReviewDisputePage, error)
	ListQueue(ctx context.Context, orgID uuid.UUID, filters models.CodeReviewDisputeListFilters) (models.CodeReviewDisputePage, error)
	Escalate(ctx context.Context, orgID, disputeID, userID uuid.UUID, note string) (models.CodeReviewDispute, error)
	Adjudicate(ctx context.Context, orgID, disputeID, userID uuid.UUID, update models.CodeReviewDisputeAdjudicationUpdate) (models.CodeReviewDispute, error)
}

type codeReviewPolicyHistoryService interface {
	List(ctx context.Context, orgID uuid.UUID, beforeVersion *int, limit int) (codereviewsvc.CodeReviewPolicyHistoryPage, error)
	Compare(ctx context.Context, orgID, newerID, olderID uuid.UUID) (models.CodeReviewPolicyComparison, error)
	Restore(ctx context.Context, orgID, policyID, userID uuid.UUID, expectedVersion int) (models.CodeReviewPolicyRestoreResult, error)
}

type codeReviewListCursor struct {
	ID        uuid.UUID             `json:"id"`
	CreatedAt time.Time             `json:"created_at"`
	Sort      *codeReviewSortCursor `json:"sort,omitempty"`
	Scope     [32]byte              `json:"scope"`
}

type codeReviewSortCursor struct {
	Null bool       `json:"null,omitempty"`
	Text *string    `json:"text,omitempty"`
	Int  *int       `json:"int,omitempty"`
	Time *time.Time `json:"time,omitempty"`
}

type codeReviewCursorScope struct {
	OrgID          uuid.UUID                        `json:"org_id"`
	RepositoryID   *uuid.UUID                       `json:"repository_id,omitempty"`
	Decision       *models.CodeReviewDecision       `json:"decision,omitempty"`
	Outcome        *models.CodeReviewListOutcome    `json:"outcome,omitempty"`
	ActivityStatus *models.CodeReviewActivityStatus `json:"activity_status,omitempty"`
	Status         *models.CodeReviewSessionStatus  `json:"status,omitempty"`
	Acceptable     *bool                            `json:"acceptable,omitempty"`
	Reason         *models.CodeReviewRiskReasonCode `json:"reason,omitempty"`
	Author         string                           `json:"author,omitempty"`
	Search         string                           `json:"search,omitempty"`
	CreatedAfter   *time.Time                       `json:"created_after,omitempty"`
	CreatedBefore  *time.Time                       `json:"created_before,omitempty"`
	SortBy         string                           `json:"sort_by,omitempty"`
	SortOrder      string                           `json:"sort_order,omitempty"`
}

func codeReviewListCursorScopeHash(orgID uuid.UUID, filters db.CodeReviewListFilters) ([32]byte, error) {
	encoded, err := json.Marshal(codeReviewCursorScope{
		OrgID:          orgID,
		RepositoryID:   filters.RepositoryID,
		Decision:       filters.Decision,
		Outcome:        filters.Outcome,
		ActivityStatus: filters.ActivityStatus,
		Status:         filters.Status,
		Acceptable:     filters.Acceptable,
		Reason:         filters.Reason,
		Author:         strings.TrimSpace(filters.Author),
		Search:         strings.TrimSpace(filters.Search),
		CreatedAfter:   filters.CreatedAfter,
		CreatedBefore:  filters.CreatedBefore,
		SortBy:         filters.SortBy,
		SortOrder:      filters.SortOrder,
	})
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

func encodeCodeReviewListCursor(orgID uuid.UUID, filters db.CodeReviewListFilters, id uuid.UUID, createdAt time.Time, sort *codeReviewSortCursor) (string, error) {
	scope, err := codeReviewListCursorScopeHash(orgID, filters)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(codeReviewListCursor{ID: id, CreatedAt: createdAt, Sort: sort, Scope: scope})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

func decodeCodeReviewListCursor(raw string, orgID uuid.UUID, filters db.CodeReviewListFilters) (codeReviewListCursor, error) {
	encoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return codeReviewListCursor{}, err
	}
	var cursor codeReviewListCursor
	if err := json.Unmarshal(encoded, &cursor); err != nil {
		return codeReviewListCursor{}, err
	}
	if cursor.ID == uuid.Nil || cursor.CreatedAt.IsZero() {
		return codeReviewListCursor{}, errors.New("cursor anchor is incomplete")
	}
	scope, err := codeReviewListCursorScopeHash(orgID, filters)
	if err != nil {
		return codeReviewListCursor{}, err
	}
	if cursor.Scope != scope {
		return codeReviewListCursor{}, errors.New("cursor does not match the active filters")
	}
	if filters.SortBy != "" && cursor.Sort == nil {
		return codeReviewListCursor{}, errors.New("sorted cursor anchor is incomplete")
	}
	return cursor, nil
}

func codeReviewSortCursorForItem(sortBy string, item models.CodeReviewListItem) (*codeReviewSortCursor, error) {
	if sortBy == "" {
		return nil, nil
	}
	// Outcome, risk, and run status order by the rank of the label the row
	// displays, so the cursor has to anchor on that same rank.
	if rank, ok := db.CodeReviewSortRankForItem(sortBy, item); ok {
		return &codeReviewSortCursor{Int: &rank}, nil
	}
	switch sortBy {
	case "pull_request":
		value := item.GitHubPRNumber
		return &codeReviewSortCursor{Int: &value}, nil
	case "repository":
		// repositories.full_name is NOT NULL behind an inner join. A null
		// anchor here would query a partition holding no rows and end
		// pagination early, so surface the broken invariant instead.
		if item.RepositoryName == nil {
			return nil, errors.New("review is missing the repository name its cursor sorts on")
		}
		return &codeReviewSortCursor{Text: item.RepositoryName}, nil
	case "completed":
		if item.CompletedAt == nil {
			return &codeReviewSortCursor{Null: true}, nil
		}
		return &codeReviewSortCursor{Time: item.CompletedAt}, nil
	default:
		return nil, fmt.Errorf("unsupported code review sort: %q", sortBy)
	}
}

func applyCodeReviewSortCursor(filters *db.CodeReviewListFilters, sort *codeReviewSortCursor) error {
	if filters.SortBy == "" {
		return nil
	}
	if sort == nil {
		return errors.New("sorted cursor anchor is missing")
	}
	// The scope hash covers the filters, not the anchor, so a client can edit a
	// legitimate cursor's null flag. Reject an anchor the sort cannot produce
	// here rather than letting the query layer fail the whole request.
	nullable, err := db.CodeReviewListSortIsNullable(filters.SortBy)
	if err != nil {
		return err
	}
	if sort.Null && !nullable {
		return fmt.Errorf("code review sort %q cannot anchor on a null value", filters.SortBy)
	}
	filters.CursorSortNull = sort.Null
	switch filters.SortBy {
	case "pull_request", "outcome", "risk", "run_status":
		if sort.Int != nil {
			filters.CursorSortValue = *sort.Int
		}
	case "repository":
		if sort.Text != nil {
			filters.CursorSortValue = *sort.Text
		}
	case "completed":
		if sort.Time != nil {
			filters.CursorSortValue = *sort.Time
		}
	default:
		return fmt.Errorf("unsupported code review sort: %q", filters.SortBy)
	}
	if !sort.Null && filters.CursorSortValue == nil {
		return errors.New("sorted cursor value has the wrong type")
	}
	return nil
}

type CodeReviewHandler struct {
	assessments                  *db.CodeReviewAssessmentStore
	rechecks                     *db.CodeReviewRecheckStore
	assessmentPRs                *db.PullRequestStore
	store                        *db.CodeReviewStore
	repos                        *db.RepositoryStore
	triggerSetup                 *codereviewsvc.GitHubTriggerSetupService
	streams                      *cache.CodeReviewStreams
	audit                        *db.AuditEmitter
	memberships                  codeReviewMembershipStore
	retryService                 codeReviewRetryService
	bulkRetryService             codeReviewBulkRetryService
	disputes                     codeReviewDisputeService
	policyHistory                codeReviewPolicyHistoryService
	conditionalRecheckCapability bool
	reviewHistoryCapability      bool
	repositoryPolicyWrites       bool
}

// SetContinuationCapabilities is wired from the server's staged rollout
// flags. Assessment capture alone does not expose the recheck action.
func (h *CodeReviewHandler) SetContinuationCapabilities(assessmentsEnabled, rechecksEnabled bool) {
	h.conditionalRecheckCapability = assessmentsEnabled && rechecksEnabled
}

// SetReviewHistoryCapability exposes the opt-in only after supporting workers
// have been deployed and the installation's rollout flag is enabled.
func (h *CodeReviewHandler) SetReviewHistoryCapability(enabled bool) {
	h.reviewHistoryCapability = enabled
}

func (h *CodeReviewHandler) SetAuditEmitter(audit *db.AuditEmitter) { h.audit = audit }

func NewCodeReviewHandler(store *db.CodeReviewStore, repos *db.RepositoryStore) *CodeReviewHandler {
	return &CodeReviewHandler{store: store, repos: repos}
}

func (h *CodeReviewHandler) SetGitHubTriggerSetupService(service *codereviewsvc.GitHubTriggerSetupService) {
	h.triggerSetup = service
}

func (h *CodeReviewHandler) SetStreams(streams *cache.CodeReviewStreams) {
	h.streams = streams
}

func (h *CodeReviewHandler) SetMembershipStore(store codeReviewMembershipStore) {
	h.memberships = store
}

func (h *CodeReviewHandler) SetRetryService(service codeReviewRetryService) {
	h.retryService = service
}

func (h *CodeReviewHandler) SetPolicyHistoryService(service *codereviewsvc.PolicyHistoryService) {
	if service == nil {
		h.policyHistory = nil
		return
	}
	h.policyHistory = service
}

// SetDisputeService takes the concrete service so a nil pointer stays a nil
// interface: the endpoints answer 503 on `h.disputes == nil`, and a typed-nil
// would sail past that check into a nil-receiver call.
func (h *CodeReviewHandler) SetDisputeService(service *codereviewsvc.DisputeService) {
	if service == nil {
		h.disputes = nil
		return
	}
	h.disputes = service
}

// StreamUpdates is the org-scoped SSE endpoint backing the live code reviews
// list. It mirrors PullRequestHandler.StreamUpdates: subscribe to the org's
// Redis channel, heartbeat every 15s, and forward each lifecycle event as a
// named "code_review.updated" SSE event.
func (h *CodeReviewHandler) StreamUpdates(w http.ResponseWriter, r *http.Request) {
	if h.streams == nil || !h.streams.Available() {
		http.Error(w, "code review streams unavailable", http.StatusServiceUnavailable)
		return
	}
	_ = middleware.OrgIDFromContext(r.Context())

	sw := sse.NewWriter(w)
	if sw == nil {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	orgID, err := h.streamOrgIDFromRequest(r)
	if err != nil {
		switch {
		case errors.Is(err, errCodeReviewStreamOrgInvalid):
			http.Error(w, "invalid code review stream org", http.StatusBadRequest)
		case errors.Is(err, errCodeReviewStreamOrgForbidden):
			http.Error(w, "forbidden code review stream org", http.StatusForbidden)
		case errors.Is(err, errCodeReviewStreamUnauthorized):
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		default:
			http.Error(w, "failed to authorize code review stream", http.StatusInternalServerError)
		}
		return
	}
	sub, err := h.streams.Subscribe(orgID)
	if err != nil {
		http.Error(w, "code review streams unavailable", http.StatusServiceUnavailable)
		return
	}
	defer sub.Close()

	logger := zerolog.Ctx(r.Context())
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if err := sw.WriteHeartbeat(); err != nil {
				logger.Warn().Err(err).Msg("failed to write code review stream heartbeat")
				return
			}
			sw.Flush()
		case event, ok := <-sub.C:
			if !ok {
				logger.Warn().Str("reason", sub.CloseReason()).Msg("code review update subscription closed")
				return
			}
			if err := sw.WriteEvent(sse.EventType("code_review.updated"), event); err != nil {
				logEvent := logger.Warn().Err(err).Str("org_id", event.OrgID.String())
				if event.SessionID != nil {
					logEvent = logEvent.Str("session_id", event.SessionID.String())
				}
				logEvent.Msg("failed to write code review update event")
				return
			}
			sw.Flush()
		}
	}
}

func (h *CodeReviewHandler) streamOrgIDFromRequest(r *http.Request) (uuid.UUID, error) {
	orgID := middleware.OrgIDFromContext(r.Context())
	requestedRaw := strings.TrimSpace(r.URL.Query().Get("org_id"))
	if requestedRaw == "" {
		return orgID, nil
	}

	requestedOrgID, err := uuid.Parse(requestedRaw)
	if err != nil {
		return uuid.Nil, errCodeReviewStreamOrgInvalid
	}
	if requestedOrgID == orgID {
		return requestedOrgID, nil
	}

	user := middleware.UserFromContext(r.Context())
	if user == nil {
		return uuid.Nil, errCodeReviewStreamUnauthorized
	}
	if h.memberships == nil {
		return uuid.Nil, errors.New("membership store not configured")
	}
	if _, err := h.memberships.Get(r.Context(), user.ID, requestedOrgID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, errCodeReviewStreamOrgForbidden
		}
		return uuid.Nil, err
	}

	return requestedOrgID, nil
}

func parseCodeReviewTimeFilters(w http.ResponseWriter, r *http.Request) (*time.Time, *time.Time, bool) {
	var createdAfter, createdBefore *time.Time
	if raw := r.URL.Query().Get("created_after"); raw != "" {
		parsed, ok := parseOptionalRFC3339(w, r, &raw)
		if !ok {
			return nil, nil, false
		}
		createdAfter = parsed
	}
	if raw := r.URL.Query().Get("created_before"); raw != "" {
		parsed, ok := parseOptionalRFC3339(w, r, &raw)
		if !ok {
			return nil, nil, false
		}
		createdBefore = parsed
	}
	return createdAfter, createdBefore, true
}

func parseCodeReviewFilters(w http.ResponseWriter, r *http.Request) (db.CodeReviewListFilters, bool) {
	repositoryID, ok := parseOptionalUUIDQuery(w, r, "repository_id")
	if !ok {
		return db.CodeReviewListFilters{}, false
	}
	createdAfter, createdBefore, ok := parseCodeReviewTimeFilters(w, r)
	if !ok {
		return db.CodeReviewListFilters{}, false
	}
	filters := db.CodeReviewListFilters{
		RepositoryID:  repositoryID,
		Author:        strings.TrimSpace(r.URL.Query().Get("author")),
		Search:        strings.TrimSpace(r.URL.Query().Get("search")),
		CreatedAfter:  createdAfter,
		CreatedBefore: createdBefore,
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("decision")); raw != "" {
		decision := models.CodeReviewDecision(raw)
		if err := decision.Validate(); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_DECISION", "invalid decision")
			return db.CodeReviewListFilters{}, false
		}
		filters.Decision = &decision
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("outcome")); raw != "" {
		outcome := models.CodeReviewListOutcome(raw)
		if err := outcome.Validate(); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_OUTCOME", "invalid outcome")
			return db.CodeReviewListFilters{}, false
		}
		filters.Outcome = &outcome
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("activity_status")); raw != "" {
		activityStatus := models.CodeReviewActivityStatus(raw)
		if err := activityStatus.Validate(); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_ACTIVITY_STATUS", "invalid activity status")
			return db.CodeReviewListFilters{}, false
		}
		filters.ActivityStatus = &activityStatus
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
		status := models.CodeReviewSessionStatus(raw)
		if err := status.Validate(); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_STATUS", "invalid status")
			return db.CodeReviewListFilters{}, false
		}
		filters.Status = &status
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("risk")); raw != "" {
		switch raw {
		case "acceptable":
			acceptable := true
			filters.Acceptable = &acceptable
		case "needs_review":
			acceptable := false
			filters.Acceptable = &acceptable
		default:
			writeError(w, r, http.StatusBadRequest, "INVALID_RISK", "risk must be acceptable or needs_review")
			return db.CodeReviewListFilters{}, false
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("reason")); raw != "" {
		reason := models.CodeReviewRiskReasonCode(raw)
		if err := reason.Validate(); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_REASON", "invalid reason")
			return db.CodeReviewListFilters{}, false
		}
		filters.Reason = &reason
	}
	return filters, true
}

// parseCodeReviewListSort reads the ordering the reviews table asks for. It is
// list-only: /stats and /analytics share the filter parser but have their own
// ordering (or none), so they must not accept or reject these parameters.
func parseCodeReviewListSort(w http.ResponseWriter, r *http.Request, filters *db.CodeReviewListFilters) bool {
	raw := strings.TrimSpace(r.URL.Query().Get("sort_by"))
	if raw == "" {
		return true
	}
	switch raw {
	case "pull_request", "outcome", "risk", "run_status", "repository", "completed":
		filters.SortBy = raw
	default:
		writeError(w, r, http.StatusBadRequest, "INVALID_SORT", "invalid sort_by")
		return false
	}
	order := strings.TrimSpace(r.URL.Query().Get("sort_order"))
	if order == "" {
		order = "asc"
	}
	if order != "asc" && order != "desc" {
		writeError(w, r, http.StatusBadRequest, "INVALID_SORT_ORDER", "sort_order must be asc or desc")
		return false
	}
	filters.SortOrder = order
	return true
}

func (h *CodeReviewHandler) List(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	filters, ok := parseCodeReviewFilters(w, r)
	if !ok {
		return
	}
	// Must run before the cursor is decoded: the sort is part of the cursor
	// scope hash, so a cursor issued under one order cannot be replayed here.
	if !parseCodeReviewListSort(w, r, &filters) {
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			writeError(w, r, http.StatusBadRequest, "INVALID_LIMIT", "limit must be between 1 and 100")
			return
		}
		limit = parsed
	}
	filters.Limit = limit
	rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	if rawCursor != "" {
		cursor, err := decodeCodeReviewListCursor(rawCursor, orgID, filters)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_CURSOR", "cursor is invalid or does not match the active filters")
			return
		}
		filters.Cursor = &cursor.ID
		filters.CursorCreatedAt = &cursor.CreatedAt
		if err := applyCodeReviewSortCursor(&filters, cursor.Sort); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_CURSOR", "cursor sort anchor is invalid")
			return
		}
	}
	page, err := h.store.ListReviewsPage(r.Context(), orgID, filters)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEWS_LOAD_FAILED", "failed to load code reviews", err)
		return
	}
	nextCursor := ""
	if page.NextCursor != "" {
		cursorID, err := uuid.Parse(page.NextCursor)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "CODE_REVIEWS_LOAD_FAILED", "failed to encode code review cursor", err)
			return
		}
		lastItem := page.Items[len(page.Items)-1]
		sortCursor, sortErr := codeReviewSortCursorForItem(filters.SortBy, lastItem)
		if sortErr != nil {
			writeError(w, r, http.StatusInternalServerError, "CODE_REVIEWS_LOAD_FAILED", "failed to encode review sort cursor", sortErr)
			return
		}
		nextCursor, err = encodeCodeReviewListCursor(orgID, filters, cursorID, page.NextCursorCreatedAt, sortCursor)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "CODE_REVIEWS_LOAD_FAILED", "failed to encode code review cursor", err)
			return
		}
	}
	page.Items, err = h.withAssessmentSummaries(r.Context(), orgID, page.Items)
	if err != nil {
		writeError(w, r, 500, "CODE_REVIEW_ASSESSMENT_FAILED", "failed to load current review assessments", err)
		return
	}
	writeJSON(w, http.StatusOK, models.ListResponse[models.CodeReviewListItem]{
		Data: page.Items,
		Meta: models.PaginationMeta{NextCursor: nextCursor, TotalCount: &page.TotalCount},
	})
}

func (h *CodeReviewHandler) Stats(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	filters, ok := parseCodeReviewFilters(w, r)
	if !ok {
		return
	}
	stats, err := h.store.GetReviewStats(r.Context(), orgID, db.CodeReviewStatsFilters{
		RepositoryID:   filters.RepositoryID,
		Decision:       filters.Decision,
		Outcome:        filters.Outcome,
		ActivityStatus: filters.ActivityStatus,
		Status:         filters.Status,
		Acceptable:     filters.Acceptable,
		Reason:         filters.Reason,
		Author:         filters.Author,
		Search:         filters.Search,
		CreatedAfter:   filters.CreatedAfter,
		CreatedBefore:  filters.CreatedBefore,
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_STATS_LOAD_FAILED", "failed to load code review stats", err)
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewStats]{Data: stats})
}

func parseCodeReviewAnalyticsFilters(w http.ResponseWriter, r *http.Request) (db.CodeReviewAnalyticsFilters, bool) {
	// This endpoint has always answered a bad repository UUID with the specific
	// INVALID_REPOSITORY_ID rather than the generic INVALID_QUERY the shared
	// list parser returns, so it parses the cohort repository itself.
	var repositoryID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repository_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_REPOSITORY_ID", "invalid repository_id")
			return db.CodeReviewAnalyticsFilters{}, false
		}
		repositoryID = &parsed
	}
	createdAfter, createdBefore, ok := parseCodeReviewTimeFilters(w, r)
	if !ok {
		return db.CodeReviewAnalyticsFilters{}, false
	}
	analyticsFilters := db.CodeReviewAnalyticsFilters{
		RepositoryID: repositoryID, CreatedAfter: createdAfter, CreatedBefore: createdBefore,
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("author_sort_by")); raw != "" {
		switch raw {
		case "author", "reviews", "approved", "not_approved", "approval_rate", "first_round", "median_rounds", "median_additions", "median_deletions":
			analyticsFilters.AuthorSortBy = raw
		default:
			writeError(w, r, http.StatusBadRequest, "INVALID_ANALYTICS_SORT", "invalid author_sort_by")
			return db.CodeReviewAnalyticsFilters{}, false
		}
		order := strings.TrimSpace(r.URL.Query().Get("author_sort_order"))
		if order == "" {
			order = "asc"
		}
		if order != "asc" && order != "desc" {
			writeError(w, r, http.StatusBadRequest, "INVALID_SORT_ORDER", "author_sort_order must be asc or desc")
			return db.CodeReviewAnalyticsFilters{}, false
		}
		analyticsFilters.AuthorSortOrder = order
	}
	if !parseCodeReviewTrendFilters(w, r, &analyticsFilters) {
		return db.CodeReviewAnalyticsFilters{}, false
	}
	return analyticsFilters, true
}

func (h *CodeReviewHandler) Analytics(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	filters, ok := parseCodeReviewAnalyticsFilters(w, r)
	if !ok {
		return
	}
	analytics, err := h.store.GetReviewAnalytics(r.Context(), orgID, filters)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_ANALYTICS_LOAD_FAILED", "failed to load code review analytics", err)
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewAnalytics]{Data: analytics})
}

func (h *CodeReviewHandler) PromptExamples(w http.ResponseWriter, r *http.Request) {
	_ = middleware.OrgIDFromContext(r.Context())
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewPromptExamplesResponse]{Data: models.CodeReviewPromptExamplesResponse{
		ReviewInstructions: models.CodeReviewPromptExamples(), AutomatedApprovalPolicies: models.CodeReviewAutomatedApprovalExamples(),
	}})
}

func (h *CodeReviewHandler) PolicyEvent(w http.ResponseWriter, r *http.Request) {
	_ = middleware.OrgIDFromContext(r.Context())
	var req struct {
		Event           string `json:"event"`
		Scope           string `json:"scope"`
		Source          string `json:"source"`
		ExampleKey      string `json:"example_key"`
		CharacterBucket string `json:"character_bucket"`
		Subsection      string `json:"subsection"`
		Configured      bool   `json:"configured"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid event body")
		return
	}
	allowed := map[string]bool{"code_review_policy_viewed": true, "code_review_prompt_edited": true, "code_review_prompt_example_previewed": true, "code_review_prompt_example_applied": true, "code_review_advanced_opened": true, "code_review_policy_enabled": true, "code_review_approval_mode_changed": true, "code_review_github_setup_completed": true, "code_review_github_setup_failed": true}
	if !allowed[req.Event] {
		writeError(w, r, http.StatusBadRequest, "INVALID_EVENT", "invalid policy event")
		return
	}
	if !oneOfOrEmpty(req.Scope, "organization", "repository") || !oneOfOrEmpty(req.Source, "manual", "example", "reset") || !oneOfOrEmpty(req.ExampleKey, "balanced", "security_focused", "minimal", "conservative_low_risk", "documentation_only", "small_routine_changes") || !oneOfOrEmpty(req.CharacterBucket, "0", "1-250", "251-1000", "1001-4000", "4001-8000") || !oneOfOrEmpty(req.Subsection, "all", "approval_criteria", "quality_gates", "paths_authors_checks", "reviewers_agents", "structured_description_checks") {
		writeError(w, r, http.StatusBadRequest, "INVALID_EVENT_ATTRIBUTES", "invalid policy event attributes")
		return
	}
	metrics.RecordCodeReviewPolicyEvent(r.Context(), req.Event, req.Scope, req.Source, req.ExampleKey, req.CharacterBucket, req.Subsection, req.Configured)
	w.WriteHeader(http.StatusNoContent)
}

func oneOfOrEmpty(value string, allowed ...string) bool {
	if value == "" {
		return true
	}
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}

// Get returns a single review by session ID. The list endpoint is windowed and
// paginated, so deep links -- the dispute queue's "View evidence" action and the
// link in every GitHub dispute reply -- cannot rely on the review still being in
// the loaded page.
func (h *CodeReviewHandler) Get(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	sessionID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid session ID")
		return
	}
	item, err := h.store.GetListItemBySessionID(r.Context(), orgID, sessionID)
	if err != nil {
		if errors.Is(err, codereviewsvc.ErrReviewIneligible) {
			writeScheduleError(w, r, err)
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, r, http.StatusNotFound, "CODE_REVIEW_NOT_FOUND", "code review not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_LOAD_FAILED", "failed to load code review", err)
		return
	}
	items, err := h.withAssessmentSummaries(r.Context(), orgID, []models.CodeReviewListItem{item})
	if err != nil {
		writeError(w, r, 500, "CODE_REVIEW_ASSESSMENT_FAILED", "failed to load current review assessments", err)
		return
	}
	snapshot, err := codereviewsvc.LoadDecisionPolicySnapshot(r.Context(), h.store, orgID, item.RepositoryID, item.PolicyID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_POLICY_LOAD_FAILED", "failed to load the review's policy snapshot", err)
		return
	}
	items[0].PolicySnapshot = &snapshot
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewListItem]{Data: items[0]})
}

func (h *CodeReviewHandler) Evidence(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	sessionID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid session ID")
		return
	}
	results, err := h.store.ListAgentResults(r.Context(), orgID, sessionID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_RESULTS_LOAD_FAILED", "failed to load code review agent results", err)
		return
	}
	findings, err := h.store.ListFindings(r.Context(), orgID, sessionID, false)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_FINDINGS_LOAD_FAILED", "failed to load code review findings", err)
		return
	}
	var sourceFindings []models.CodeReviewFinding
	var findingReassessments []models.CodeReviewFindingReassessment
	var currentAssessmentID *uuid.UUID
	var currentAssessment *models.CodeReviewAssessment
	if h.assessments != nil {
		current, loadErr := h.store.GetLatestCompletedAssessmentBySessionID(r.Context(), orgID, sessionID)
		if loadErr != nil && !errors.Is(loadErr, pgx.ErrNoRows) {
			writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_EVIDENCE_FAILED", "failed to load current review assessment", loadErr)
			return
		}
		if loadErr == nil {
			currentAssessment = &current
			source := current
			if current.SourceAssessmentID != nil {
				source, loadErr = h.assessments.GetByID(r.Context(), orgID, *current.SourceAssessmentID)
				if loadErr != nil {
					writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_EVIDENCE_FAILED", "failed to load source review assessment", loadErr)
					return
				}
			}
			sourceFindings, loadErr = h.assessments.ListFindings(r.Context(), orgID, source.ID)
			if loadErr != nil {
				writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_EVIDENCE_FAILED", "failed to load source review findings", loadErr)
				return
			}
			findings, findingReassessments, loadErr = codereviewsvc.EffectiveAssessmentFindings(current, source, sourceFindings)
			if loadErr != nil {
				writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_EVIDENCE_FAILED", "failed to project current review findings", loadErr)
				return
			}
			currentAssessmentID = &current.ID
		}
	}
	records, err := h.store.ListPromptRecords(r.Context(), orgID, sessionID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_PROMPTS_LOAD_FAILED", "failed to load code review prompt records", err)
		return
	}
	if h.assessments != nil {
		baseline, loadErr := h.assessments.GetBySessionID(r.Context(), orgID, sessionID)
		if loadErr != nil && !errors.Is(loadErr, pgx.ErrNoRows) {
			writeError(w, r, 500, "CODE_REVIEW_EVIDENCE_FAILED", "failed to load assessment evidence", loadErr)
			return
		}
		if loadErr == nil && baseline.Status == models.CodeReviewAssessmentCompleted {
			records, err = h.assessments.ListPromptRecords(r.Context(), orgID, baseline.ID)
			if err != nil {
				writeError(w, r, 500, "CODE_REVIEW_EVIDENCE_FAILED", "failed to load baseline evidence", err)
				return
			}
		}
	}
	visualEvidence, citedVisualEvidenceIDs, err := codeReviewVisualEvidenceForAPI(orgID, sessionID, records, results)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_VISUAL_EVIDENCE_LOAD_FAILED", "failed to load code review visual evidence", err)
		return
	}
	var reasonCodes []models.CodeReviewRiskReasonCode
	if currentAssessment != nil {
		var reasons []models.CodeReviewRiskReason
		if len(currentAssessment.RiskReasonDetails) > 0 {
			if err := json.Unmarshal(currentAssessment.RiskReasonDetails, &reasons); err != nil {
				writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_EVIDENCE_FAILED", "failed to load current review reasons", err)
				return
			}
		}
		reasonCodes = make([]models.CodeReviewRiskReasonCode, 0, len(reasons))
		for _, reason := range reasons {
			if err := reason.Code.Validate(); err != nil {
				writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_EVIDENCE_FAILED", "failed to validate current review reasons", err)
				return
			}
			reasonCodes = append(reasonCodes, reason.Code)
		}
	} else {
		reasonCodes, err = h.store.GetRiskReasonCodesBySession(r.Context(), orgID, sessionID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_REASONS_LOAD_FAILED", "failed to load code review reason codes", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewEvidence]{Data: models.CodeReviewEvidence{
		AgentResults: results, Findings: findings, SourceFindings: sourceFindings, FindingReassessments: findingReassessments, CurrentAssessmentID: currentAssessmentID, PromptRecords: records, RiskReasonCodes: reasonCodes,
		VisualEvidence: visualEvidence, CitedVisualEvidenceIDs: citedVisualEvidenceIDs,
	}})
}

func codeReviewVisualEvidenceForAPI(orgID, sessionID uuid.UUID, records []models.CodeReviewPromptRecord, results []models.CodeReviewAgentResult) (*models.CodeReviewVisualEvidenceSnapshot, []string, error) {
	var snapshot *models.CodeReviewVisualEvidenceSnapshot
	for _, record := range records {
		if record.Role != "visual_evidence" {
			continue
		}
		if snapshot != nil {
			return nil, nil, errors.New("multiple visual evidence snapshots were recorded for one assessment")
		}
		var decoded models.CodeReviewVisualEvidenceSnapshot
		if err := json.Unmarshal(record.Metadata, &decoded); err != nil {
			return nil, nil, fmt.Errorf("decode visual evidence prompt record: %w", err)
		}
		if decoded.Version != 1 || !decoded.Complete || decoded.RepositoryID == uuid.Nil || decoded.PullRequestNumber <= 0 || strings.TrimSpace(decoded.HeadSHA) == "" {
			return nil, nil, errors.New("visual evidence prompt record is incomplete")
		}
		if err := codereviewsvc.ValidateVisualEvidenceSnapshot(decoded, orgID, sessionID); err != nil {
			return nil, nil, fmt.Errorf("validate visual evidence prompt record: %w", err)
		}
		snapshot = &decoded
	}
	if snapshot == nil {
		return nil, nil, nil
	}
	availableIDs := make(map[string]struct{}, len(snapshot.Evidence))
	for _, evidence := range snapshot.Evidence {
		if evidence.EvidenceID != "" && evidence.Status == models.CodeReviewVisualEvidenceFetchStatusAvailable {
			availableIDs[evidence.EvidenceID] = struct{}{}
		}
	}
	cited := make([]string, 0)
	seen := make(map[string]struct{})
	for _, result := range results {
		if result.Role != models.CodeReviewAgentRoleOrchestrator || result.Status != models.CodeReviewAgentResultStatusCompleted {
			continue
		}
		var structured struct {
			SynthesisValidated bool `json:"synthesis_validated"`
			Synthesis          struct {
				DescriptionAssessments []struct {
					Status        string                                    `json:"status"`
					EvidenceBasis models.CodeReviewDescriptionEvidenceBasis `json:"evidence_basis"`
					EvidenceIDs   []string                                  `json:"evidence_ids"`
				} `json:"description_assessments"`
			} `json:"synthesis"`
		}
		if err := json.Unmarshal(result.StructuredResult, &structured); err != nil || !structured.SynthesisValidated {
			continue
		}
		for _, assessment := range structured.Synthesis.DescriptionAssessments {
			if assessment.Status != "satisfied" || assessment.EvidenceBasis != models.CodeReviewDescriptionEvidenceBasisImage {
				continue
			}
			for _, rawID := range assessment.EvidenceIDs {
				evidenceID := strings.TrimSpace(rawID)
				if _, available := availableIDs[evidenceID]; !available {
					continue
				}
				if _, duplicate := seen[evidenceID]; duplicate {
					continue
				}
				seen[evidenceID] = struct{}{}
				cited = append(cited, evidenceID)
			}
		}
	}
	return snapshot, cited, nil
}

func (h *CodeReviewHandler) Retry(w http.ResponseWriter, r *http.Request) {
	if h.retryService == nil {
		writeError(w, r, http.StatusServiceUnavailable, "CODE_REVIEW_RETRY_UNAVAILABLE", "code review retry is unavailable")
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	sessionID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid session ID")
		return
	}
	result, err := h.retryService.RetryReview(r.Context(), codereviewsvc.RetryReviewInput{
		OrgID: orgID, SessionID: sessionID,
	})
	if err != nil {
		if result.SessionID != uuid.Nil {
			h.emitRetryAudit(r, result, "dispatch_failed")
		}
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, r, http.StatusNotFound, "CODE_REVIEW_NOT_FOUND", "code review not found")
			return
		}
		if errors.Is(err, codereviewsvc.ErrReviewIneligible) {
			writeScheduleError(w, r, err)
			return
		}

		var conflict *codereviewsvc.RetryReviewConflictError
		if errors.As(err, &conflict) {
			writeErrorWithDetails(w, r, http.StatusConflict, "CODE_REVIEW_RETRY_CONFLICT", conflict.Message,
				map[string]string{"reason": string(conflict.Code)}, err)
			return
		}
		classification := ghservice.ClassifyRetry(err, time.Now())
		if classification.RateLimited {
			if classification.RetryAfter != nil {
				seconds := int64((*classification.RetryAfter + time.Second - 1) / time.Second)
				if seconds < 1 {
					seconds = 1
				}
				w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
			}
			writeError(w, r, http.StatusTooManyRequests, "GITHUB_RATE_LIMITED", "GitHub is rate-limited; retry after the requested wait", err)
			return
		}
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_RETRY_FAILED", "failed to retry code review", err)
		return
	}

	writeJSON(w, http.StatusAccepted, models.SingleResponse[codereviewsvc.RetryReviewResult]{Data: result})
	h.emitRetryAudit(r, result, "queued")
}

func (h *CodeReviewHandler) emitRetryAudit(r *http.Request, result codereviewsvc.RetryReviewResult, dispatchStatus string) {
	h.emitRetryAuditWithDetails(r, result, dispatchStatus, nil)
}

// emitRetryAuditWithDetails records one retry with the same action, resource,
// and detail keys as the single retry endpoint. extra adds caller context,
// such as the bulk marker, without changing those keys.
func (h *CodeReviewHandler) emitRetryAuditWithDetails(r *http.Request, result codereviewsvc.RetryReviewResult, dispatchStatus string, extra map[string]any) {
	resourceID := result.PreviousSessionID.String()
	newSessionID := result.SessionID
	detailValues := map[string]any{
		"previous_session_id":    result.PreviousSessionID,
		"replacement_session_id": result.SessionID,
		"metadata_id":            result.MetadataID,
		"dispatch_status":        dispatchStatus,
	}
	if result.JobID != uuid.Nil {
		detailValues["job_id"] = result.JobID
	}
	for key, value := range extra {
		if _, reserved := detailValues[key]; !reserved {
			detailValues[key] = value
		}
	}
	details := marshalAuditDetails(*zerolog.Ctx(r.Context()), detailValues)
	emitUserAuditWithSession(h.audit, r, models.AuditActionCodeReviewRetried, models.AuditResourceCodeReview,
		&resourceID, &newSessionID, nil, details)
}

func (h *CodeReviewHandler) GetPolicy(w http.ResponseWriter, r *http.Request) {
	if rejectRepositoryPolicyScope(w, r, organizationPolicyScopeHints{}) {
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	resolved, err := h.store.ResolvePolicy(r.Context(), orgID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_POLICY_LOAD_FAILED", "failed to load code review policy", err)
		return
	}
	resolved.OrgID = &orgID
	resolved.Capabilities = h.PolicyCapabilities()
	history, err := h.store.HasRepositoryReviewPolicyHistory(r.Context(), orgID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_POLICY_LOAD_FAILED", "failed to check repository policy history", err)
		return
	}
	resolved.Capabilities["repository_policy_history"] = history

	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewResolvedPolicy]{Data: resolved})
}

func (h *CodeReviewHandler) ListPolicyVersions(w http.ResponseWriter, r *http.Request) {
	if rejectRepositoryPolicyScope(w, r, organizationPolicyScopeHints{}) {
		return
	}
	if h.policyHistory == nil {
		writeError(w, r, http.StatusServiceUnavailable, "CODE_REVIEW_POLICY_HISTORY_UNAVAILABLE", "code review policy history is unavailable")
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	beforeVersion, limit, ok := parsePolicyVersionPage(w, r)
	if !ok {
		return
	}
	page, err := h.policyHistory.List(r.Context(), orgID, beforeVersion, limit)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_POLICY_HISTORY_LOAD_FAILED", "failed to load code review policy history", err)
		return
	}
	writeJSON(w, http.StatusOK, models.ListResponse[models.CodeReviewPolicyVersionSummary]{
		Data: page.Versions,
		Meta: models.PaginationMeta{NextCursor: page.NextCursor},
	})
}

func (h *CodeReviewHandler) ComparePolicyVersions(w http.ResponseWriter, r *http.Request) {
	if rejectRepositoryPolicyScope(w, r, organizationPolicyScopeHints{}) {
		return
	}
	if h.policyHistory == nil {
		writeError(w, r, http.StatusServiceUnavailable, "CODE_REVIEW_POLICY_HISTORY_UNAVAILABLE", "code review policy history is unavailable")
		return
	}
	newerID, olderID, ok := parsePolicyComparison(w, r)
	if !ok {
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	comparison, err := h.policyHistory.Compare(r.Context(), orgID, newerID, olderID)
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			writeError(w, r, http.StatusNotFound, "CODE_REVIEW_POLICY_VERSION_NOT_FOUND", "code review policy version not found")
		case errors.Is(err, codereviewsvc.ErrCodeReviewPolicyComparisonOrder):
			writeError(w, r, http.StatusBadRequest, "INVALID_POLICY_COMPARISON", "newer_id must identify a newer policy version", err)
		default:
			writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_POLICY_COMPARE_FAILED", "failed to compare code review policy versions", err)
		}
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewPolicyComparison]{Data: comparison})
}

func (h *CodeReviewHandler) RestorePolicyVersion(w http.ResponseWriter, r *http.Request) {
	if rejectRepositoryPolicyScope(w, r, organizationPolicyScopeHints{}) {
		return
	}
	if h.policyHistory == nil {
		writeError(w, r, http.StatusServiceUnavailable, "CODE_REVIEW_POLICY_HISTORY_UNAVAILABLE", "code review policy history is unavailable")
		return
	}
	policyID, err := uuid.Parse(chi.URLParam(r, "policy_id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_POLICY_ID", "invalid policy ID")
		return
	}
	var req struct {
		organizationPolicyScopeHints
		ExpectedVersion *int `json:"expected_version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid request body")
		return
	}
	if rejectRepositoryPolicyScope(w, r, req.organizationPolicyScopeHints) {
		return
	}
	if req.ExpectedVersion == nil || *req.ExpectedVersion <= 0 {
		writeError(w, r, http.StatusBadRequest, "EXPECTED_VERSION_REQUIRED", "expected_version must be the active policy version")
		return
	}
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "user is required")
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	toRestore, err := h.store.GetPolicyByID(r.Context(), orgID, policyID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, r, http.StatusNotFound, "CODE_REVIEW_POLICY_VERSION_NOT_FOUND", "code review policy version not found")
		} else {
			writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_POLICY_LOAD_FAILED", "failed to load code review policy", err)
		}
		return
	}
	if toRestore.RepositoryID != nil {
		writeError(w, r, http.StatusNotFound, "CODE_REVIEW_POLICY_VERSION_NOT_FOUND", "code review policy version not found")
		return
	}
	if (toRestore.ContinuationPolicy.Effective().Enabled && !h.conditionalRecheckCapability) || toRestore.ContinuationPolicy.Effective().AutomaticEvidenceRechecks {
		writeError(w, r, http.StatusConflict, "CODE_REVIEW_CAPABILITY_UNAVAILABLE", "code review continuation is not available")
		return
	}
	result, err := h.policyHistory.Restore(r.Context(), orgID, policyID, user.ID, *req.ExpectedVersion)
	if err != nil {
		if writePolicyWriteBusy(w, r, err) || writePolicyInheritanceConflict(w, r, err, nil) {
			return
		}
		var conflict *codereviewsvc.CodeReviewPolicyRestoreConflictError
		if writePolicyWriteBusy(w, r, err) || writePolicyInheritanceConflict(w, r, err, nil) {
			return
		}
		var validationErr *models.CodeReviewPolicyValidationError
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			writeError(w, r, http.StatusNotFound, "CODE_REVIEW_POLICY_VERSION_NOT_FOUND", "code review policy version not found")
		case errors.Is(err, codereviewsvc.ErrCodeReviewPolicyAlreadyActive):
			writeError(w, r, http.StatusConflict, "CODE_REVIEW_POLICY_ALREADY_ACTIVE", "the selected policy version is already active", err)
		case errors.As(err, &conflict):
			writeErrorWithDetails(w, r, http.StatusConflict, "CODE_REVIEW_POLICY_VERSION_CONFLICT", "the policy changed before the restore completed", map[string]int{"current_version": conflict.CurrentVersion}, err)
		case errors.As(err, &validationErr):
			writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_RESTORE_INVALID", "the selected policy version is no longer valid", map[string]string{"field": validationErr.Field}, err)
		default:
			writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_POLICY_RESTORE_FAILED", "failed to restore code review policy version", err)
		}
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewPolicyRestoreResult]{Data: result})
	resourceID := result.Policy.ID.String()
	details := marshalAuditDetails(*zerolog.Ctx(r.Context()), map[string]any{
		"scope":                   "organization",
		"source":                  "restore",
		"changed_keys":            result.Policy.ChangedKeys,
		"repository_versions":     result.Policy.PropagatedRepositoryVersions,
		"version":                 result.Policy.Version,
		"expected_version":        *req.ExpectedVersion,
		"restored_from_policy_id": result.RestoredFrom.ID,
		"restored_from_version":   result.RestoredFrom.Version,
	})
	emitUserAudit(h.audit, r, models.AuditActionCodeReviewPolicyRestored, models.AuditResourceCodeReviewPolicy, &resourceID, details)
}

func (h *CodeReviewHandler) PutPolicy(w http.ResponseWriter, r *http.Request) {
	if rejectRepositoryPolicyScope(w, r, organizationPolicyScopeHints{}) {
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	var req struct {
		organizationPolicyScopeHints
		Config json.RawMessage                   `json:"config"`
		Source models.CodeReviewPolicyEditSource `json:"source,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid request body")
		return
	}
	if req.Source == "" {
		req.Source = models.CodeReviewPolicyEditSourceManual
	}
	if err := req.Source.Validate(); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_SOURCE", "invalid policy edit source", err)
		return
	}
	if rejectRepositoryPolicyScope(w, r, req.organizationPolicyScopeHints) {
		return
	}
	var config models.CodeReviewPolicyConfig
	if err := json.Unmarshal(req.Config, &config); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid policy config")
		return
	}
	var supplied map[string]json.RawMessage
	if err := json.Unmarshal(req.Config, &supplied); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid policy config")
		return
	}
	if rejectRepositoryPolicyConfigScope(w, r, supplied) {
		return
	}
	if raw, present := supplied["scheduling_policy"]; present && string(raw) == "null" {
		config.SchedulingPolicy = &models.CodeReviewSchedulingPolicy{}
	}
	if raw, present := supplied["continuation_policy"]; present && string(raw) == "null" {
		config.ContinuationPolicy = &models.CodeReviewContinuationPolicy{}
	}
	if config.ContinuationPolicy != nil && ((config.ContinuationPolicy.Enabled && !h.conditionalRecheckCapability) || config.ContinuationPolicy.AutomaticEvidenceRechecks) {
		writeError(w, r, http.StatusConflict, "CODE_REVIEW_CAPABILITY_UNAVAILABLE", "code review continuation is not available")
		return
	}
	_, reviewInstructionsSupplied := supplied["review_instructions"]
	_, automatedApprovalPolicySupplied := supplied["automated_approval_policy"]
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "user is required")
		return
	}
	record, err := h.store.SavePolicyPreservingPromptFields(r.Context(), orgID, config, reviewInstructionsSupplied, automatedApprovalPolicySupplied, &user.ID)
	if err != nil {
		if writePolicyWriteBusy(w, r, err) || writePolicyInheritanceConflict(w, r, err, nil) {
			return
		}
		var validationErr *models.CodeReviewPolicyValidationError
		if errors.As(err, &validationErr) {
			writeErrorWithDetails(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", "invalid code review policy", map[string]string{"field": validationErr.Field}, err)
			return
		}
		writeError(w, r, http.StatusBadRequest, "CODE_REVIEW_POLICY_INVALID", "invalid code review policy", err)
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewPolicyRecord]{Data: record})
	details := marshalAuditDetails(*zerolog.Ctx(r.Context()), map[string]any{"scope": "organization", "source": req.Source, "version": record.Version, "changed_keys": record.ChangedKeys, "repository_versions": record.PropagatedRepositoryVersions, "review_instructions_runes": utf8.RuneCountInString(record.ReviewInstructions), "automated_approval_policy_runes": utf8.RuneCountInString(record.AutomatedApprovalPolicy)})
	resourceID := record.ID.String()
	emitUserAudit(h.audit, r, models.AuditActionCodeReviewPolicyUpdated, models.AuditResourceCodeReviewPolicy, &resourceID, details)
}

func (h *CodeReviewHandler) GetGitHubTrigger(w http.ResponseWriter, r *http.Request) {
	if h.triggerSetup == nil {
		writeError(w, r, http.StatusServiceUnavailable, "GITHUB_TRIGGER_SETUP_NOT_CONFIGURED", "GitHub reviewer trigger setup is not configured")
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "user is required")
		return
	}
	repositoryID, ok := parseRequiredUUIDQuery(w, r, "repository_id")
	if !ok {
		return
	}
	resp, err := h.triggerSetup.Status(r.Context(), orgID, user.ID, repositoryID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, r, http.StatusNotFound, "REPOSITORY_NOT_FOUND", "repository not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, "GITHUB_TRIGGER_STATUS_FAILED", "failed to load GitHub reviewer trigger status", err)
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewGitHubTriggerResponse]{Data: resp})
}

func (h *CodeReviewHandler) ListGitHubTriggers(w http.ResponseWriter, r *http.Request) {
	if h.triggerSetup == nil {
		writeError(w, r, http.StatusServiceUnavailable, "GITHUB_TRIGGER_SETUP_NOT_CONFIGURED", "GitHub reviewer trigger setup is not configured")
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "user is required")
		return
	}
	responses, err := h.triggerSetup.ListStatus(r.Context(), orgID, user.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "GITHUB_TRIGGER_STATUS_FAILED", "failed to load GitHub reviewer trigger statuses", err)
		return
	}
	if responses == nil {
		responses = []models.CodeReviewGitHubTriggerResponse{}
	}
	writeJSON(w, http.StatusOK, models.ListResponse[models.CodeReviewGitHubTriggerResponse]{Data: responses})
}

func (h *CodeReviewHandler) SetupGitHubTrigger(w http.ResponseWriter, r *http.Request) {
	if h.triggerSetup == nil {
		writeError(w, r, http.StatusServiceUnavailable, "GITHUB_TRIGGER_SETUP_NOT_CONFIGURED", "GitHub reviewer trigger setup is not configured")
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "user is required")
		return
	}
	var req struct {
		RepositoryID uuid.UUID `json:"repository_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid request body")
		return
	}
	if req.RepositoryID == uuid.Nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_REPOSITORY_ID", "repository_id is required")
		return
	}
	resp, err := h.triggerSetup.Setup(r.Context(), codereviewsvc.GitHubTriggerSetupInput{
		OrgID:        orgID,
		UserID:       user.ID,
		RepositoryID: req.RepositoryID,
	})
	if err != nil {
		switch {
		case errors.Is(err, codereviewsvc.ErrGitHubTriggerAuthRequired):
			writeError(w, r, http.StatusConflict, "GITHUB_USER_AUTH_REQUIRED", "connect your GitHub account before creating the reviewer team", err)
		case errors.Is(err, codereviewsvc.ErrGitHubTriggerPermissionRequired):
			writeError(w, r, http.StatusForbidden, "GITHUB_TRIGGER_PERMISSION_REQUIRED", "GitHub rejected setup; an org owner may need to approve Organization Members write and Repository Administration write permissions for the GitHub App", err)
		case errors.Is(err, codereviewsvc.ErrGitHubTriggerRepoDisconnected):
			writeError(w, r, http.StatusConflict, "GITHUB_REPOSITORY_DISCONNECTED", "reconnect this repository before setting up its GitHub reviewer", err)
		case errors.Is(err, pgx.ErrNoRows):
			writeError(w, r, http.StatusNotFound, "REPOSITORY_NOT_FOUND", "repository not found")
		default:
			writeError(w, r, http.StatusInternalServerError, "GITHUB_TRIGGER_SETUP_FAILED", "failed to set up GitHub reviewer trigger", err)
		}
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.CodeReviewGitHubTriggerResponse]{Data: resp})
}

func (h *CodeReviewHandler) DeleteGitHubTrigger(w http.ResponseWriter, r *http.Request) {
	if h.triggerSetup == nil {
		writeError(w, r, http.StatusServiceUnavailable, "GITHUB_TRIGGER_SETUP_NOT_CONFIGURED", "GitHub reviewer trigger setup is not configured")
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "user is required")
		return
	}
	repositoryID, ok := parseRequiredUUIDQuery(w, r, "repository_id")
	if !ok {
		return
	}
	if err := h.triggerSetup.Deactivate(r.Context(), orgID, user.ID, repositoryID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, r, http.StatusNotFound, "REPOSITORY_NOT_FOUND", "repository not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, "GITHUB_TRIGGER_DELETE_FAILED", "failed to disable GitHub reviewer trigger", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *CodeReviewHandler) CreateAgentResult(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	sessionID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid session ID")
		return
	}
	var result models.CodeReviewAgentResult
	if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid request body")
		return
	}
	if _, err := h.store.GetBySessionID(r.Context(), orgID, sessionID); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, r, http.StatusNotFound, "CODE_REVIEW_NOT_FOUND", "code review session not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_LOAD_FAILED", "failed to load code review session", err)
		return
	}
	result.OrgID = orgID
	result.SessionID = sessionID
	if err := h.store.CreateAgentResult(r.Context(), &result); err != nil {
		writeError(w, r, http.StatusBadRequest, "CODE_REVIEW_AGENT_RESULT_INVALID", "failed to save code review agent result", err)
		return
	}
	writeJSON(w, http.StatusCreated, models.SingleResponse[models.CodeReviewAgentResult]{Data: result})
}

func (h *CodeReviewHandler) CreateFinding(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	sessionID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_ID", "invalid session ID")
		return
	}
	var finding models.CodeReviewFinding
	if err := json.NewDecoder(r.Body).Decode(&finding); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_BODY", "invalid request body")
		return
	}
	if _, err := h.store.GetBySessionID(r.Context(), orgID, sessionID); err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, r, http.StatusNotFound, "CODE_REVIEW_NOT_FOUND", "code review session not found")
			return
		}
		writeError(w, r, http.StatusInternalServerError, "CODE_REVIEW_LOAD_FAILED", "failed to load code review session", err)
		return
	}
	finding.OrgID = orgID
	finding.SessionID = sessionID
	if err := h.store.CreateFinding(r.Context(), &finding); err != nil {
		writeError(w, r, http.StatusBadRequest, "CODE_REVIEW_FINDING_INVALID", "failed to save code review finding", err)
		return
	}
	writeJSON(w, http.StatusCreated, models.SingleResponse[models.CodeReviewFinding]{Data: finding})
}
