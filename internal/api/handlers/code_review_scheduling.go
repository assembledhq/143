package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

type codeReviewSchedulingService interface {
	SchedulingEnabled() bool
	GetSchedule(context.Context, uuid.UUID, uuid.UUID) (models.CodeReviewPRState, error)
	RequestScheduledReview(context.Context, codereviewsvc.ScheduleRequestInput) (codereviewsvc.ScheduleRequestResult, error)
	RestoreSizeLimits(context.Context, uuid.UUID, uuid.UUID) (models.CodeReviewPRState, bool, error)
	PauseSchedule(context.Context, uuid.UUID, uuid.UUID, bool) error
	ListPendingSchedules(context.Context, uuid.UUID, *uuid.UUID, *uuid.UUID, int) ([]models.CodeReviewScheduledTarget, error)
}

func (h *CodeReviewHandler) scheduler(w http.ResponseWriter, r *http.Request) (codeReviewSchedulingService, bool) {
	s, ok := h.retryService.(codeReviewSchedulingService)
	if !ok || !s.SchedulingEnabled() {
		writeError(w, r, 503, "CODE_REVIEW_SCHEDULING_UNAVAILABLE", "review scheduling is unavailable")
		return nil, false
	}
	return s, true
}
func (h *CodeReviewHandler) GetSchedule(w http.ResponseWriter, r *http.Request) {
	s, ok := h.scheduler(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid pull request ID")
		return
	}
	result, err := s.GetSchedule(r.Context(), middleware.OrgIDFromContext(r.Context()), id)
	if err != nil {
		writeScheduleError(w, r, err)
		return
	}
	writeJSON(w, 200, models.SingleResponse[models.CodeReviewPRState]{Data: result})
}
func (h *CodeReviewHandler) RequestReviewNow(w http.ResponseWriter, r *http.Request) {
	s, ok := h.scheduler(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid pull request ID")
		return
	}
	user := middleware.UserFromContext(r.Context())
	if user == nil {
		writeError(w, r, 401, "UNAUTHORIZED", "user is required")
		return
	}
	var req struct {
		RequestID               uuid.UUID                    `json:"request_id"`
		Mode                    models.CodeReviewRequestMode `json:"mode"`
		Reason                  string                       `json:"reason,omitempty"`
		OverridePRSizeLimits    bool                         `json:"override_pr_size_limits,omitempty"`
		OverrideSizeLimits      bool                         `json:"override_size_limits,omitempty"`
		OverrideReviewSessionID *uuid.UUID                   `json:"override_review_session_id,omitempty"`
		UseReviewHistory        bool                         `json:"use_review_history,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestID == uuid.Nil {
		writeError(w, r, 400, "CODE_REVIEW_REQUEST_INVALID", "request_id and mode are required")
		return
	}
	if err := req.Mode.Validate(); err != nil {
		writeError(w, r, 400, "CODE_REVIEW_REQUEST_INVALID", "invalid request mode", err)
		return
	}
	if req.UseReviewHistory && req.Mode != models.CodeReviewReviewNow {
		writeError(w, r, 400, "CODE_REVIEW_REQUEST_INVALID", "use_review_history requires review_now")
		return
	}
	if req.UseReviewHistory && !h.reviewHistoryCapability {
		writeError(w, r, 409, "CODE_REVIEW_CAPABILITY_UNAVAILABLE", "reviews using earlier history are not available")
		return
	}
	input := codereviewsvc.ScheduleRequestInput{
		OrgID: middleware.OrgIDFromContext(r.Context()), PullRequestID: id,
		RequestID: req.RequestID, RequesterID: &user.ID, Mode: req.Mode, Reason: strings.TrimSpace(req.Reason),
		OverridePRSizeLimits: req.OverridePRSizeLimits, OverrideSizeLimits: req.OverrideSizeLimits, OverrideReviewSessionID: req.OverrideReviewSessionID,
		UseReviewHistory: req.UseReviewHistory,
	}
	if err := input.ValidateSizeLimitOverride(); err != nil {
		writeError(w, r, 400, "CODE_REVIEW_REQUEST_INVALID", err.Error())
		return
	}
	if req.Mode == models.CodeReviewRecheck || req.Mode == models.CodeReviewForceFresh {
		if !h.conditionalRecheckCapability {
			writeError(w, r, 409, "CODE_REVIEW_CAPABILITY_UNAVAILABLE", "review continuation is not available")
			return
		}
	}
	if req.Mode == models.CodeReviewForceFresh && (strings.TrimSpace(req.Reason) == "" || utf8.RuneCountInString(req.Reason) > 2000) {
		writeError(w, r, 400, "CODE_REVIEW_REQUEST_INVALID", "force_fresh requires a reason of at most 2000 characters")
		return
	}
	result, err := s.RequestScheduledReview(r.Context(), input)
	if err != nil {
		writeScheduleError(w, r, err)
		return
	}
	status := http.StatusAccepted
	if result.Disposition == models.CodeReviewRequestReused || result.Disposition == models.CodeReviewRequestCancelled {
		status = http.StatusOK
	}
	writeJSON(w, status, models.SingleResponse[codereviewsvc.ScheduleRequestResult]{Data: result})
	resourceID := id.String()
	details := marshalAuditDetails(*zerolog.Ctx(r.Context()), map[string]any{"request_id": req.RequestID, "mode": req.Mode, "disposition": result.Disposition, "override_size_limits": req.OverrideSizeLimits, "override_pr_size_limits": req.OverridePRSizeLimits, "override_review_session_id": req.OverrideReviewSessionID, "size_limits_overridden": result.Schedule.SizeLimitsOverridden, "use_review_history": req.UseReviewHistory})
	emitUserAudit(h.audit, r, models.AuditActionCodeReviewRequested, models.AuditResourcePullRequest, &resourceID, details)
}
func (h *CodeReviewHandler) RestoreSizeLimits(w http.ResponseWriter, r *http.Request) {
	s, ok := h.scheduler(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid pull request ID")
		return
	}
	if middleware.UserFromContext(r.Context()) == nil {
		writeError(w, r, 401, "UNAUTHORIZED", "user is required")
		return
	}
	state, changed, err := s.RestoreSizeLimits(r.Context(), middleware.OrgIDFromContext(r.Context()), id)
	if err != nil {
		writeScheduleError(w, r, err)
		return
	}
	if changed {
		resourceID := id.String()
		details := marshalAuditDetails(*zerolog.Ctx(r.Context()), map[string]any{"size_limits_overridden": false})
		emitUserAudit(h.audit, r, models.AuditActionCodeReviewScheduleUpdated, models.AuditResourcePullRequest, &resourceID, details)
	}
	writeJSON(w, 200, models.SingleResponse[models.CodeReviewPRState]{Data: state})
}

func (h *CodeReviewHandler) PauseSchedule(w http.ResponseWriter, r *http.Request) {
	s, ok := h.scheduler(w, r)
	if !ok {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, r, 400, "INVALID_ID", "invalid pull request ID")
		return
	}
	var req struct {
		Paused *bool `json:"automatic_paused"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Paused == nil {
		writeError(w, r, 400, "CODE_REVIEW_REQUEST_INVALID", "automatic_paused is required")
		return
	}
	orgID := middleware.OrgIDFromContext(r.Context())
	if err := s.PauseSchedule(r.Context(), orgID, id, *req.Paused); err != nil {
		writeScheduleError(w, r, err)
		return
	}
	resourceID := id.String()
	details := marshalAuditDetails(*zerolog.Ctx(r.Context()), map[string]any{"automatic_paused": *req.Paused})
	emitUserAudit(h.audit, r, models.AuditActionCodeReviewScheduleUpdated, models.AuditResourcePullRequest, &resourceID, details)
	h.GetSchedule(w, r)
}
func (h *CodeReviewHandler) ListPendingSchedules(w http.ResponseWriter, r *http.Request) {
	s, ok := h.scheduler(w, r)
	if !ok {
		return
	}
	var repoID, after *uuid.UUID
	for key, target := range map[string]**uuid.UUID{"repository_id": &repoID, "cursor": &after} {
		if raw := r.URL.Query().Get(key); raw != "" {
			id, err := uuid.Parse(raw)
			if err != nil {
				writeError(w, r, 400, "INVALID_FILTER", "invalid "+key)
				return
			}
			*target = &id
		}
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 100 {
			writeError(w, r, 400, "INVALID_LIMIT", "limit must be between 1 and 100")
			return
		}
		limit = value
	}
	rows, err := s.ListPendingSchedules(r.Context(), middleware.OrgIDFromContext(r.Context()), repoID, after, limit)
	if err != nil {
		writeScheduleError(w, r, err)
		return
	}
	next := ""
	if len(rows) == limit {
		next = rows[len(rows)-1].Schedule.ID.String()
	}
	writeJSON(w, 200, map[string]any{"data": rows, "meta": map[string]any{"next_cursor": next}})
}
func writeScheduleError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, r, 404, "CODE_REVIEW_NOT_FOUND", "review target not found")
	case errors.Is(err, db.ErrCodeReviewRequestConflict):
		writeError(w, r, 409, "CODE_REVIEW_REQUEST_ID_CONFLICT", "request ID was already used for different input")
	case errors.Is(err, codereviewsvc.ErrReviewIneligible):
		writeError(w, r, 409, "CODE_REVIEW_PR_INELIGIBLE", "Review requires an open pull request and an enabled policy.")
	case errors.Is(err, db.ErrCodeReviewPublicationLockBusy):
		writeError(w, r, 409, "CODE_REVIEW_PUBLICATION_BUSY", "A review is publishing. Try again shortly.")
	case errors.Is(err, codereviewsvc.ErrPRSizeLimitOverrideUnavailable):
		writeError(w, r, 409, "CODE_REVIEW_OVERRIDE_UNAVAILABLE", "Pull request size limit overrides are unavailable during rollout.")
	case errors.Is(err, codereviewsvc.ErrSizeLimitOverrideDisabled):
		writeError(w, r, 409, "CODE_REVIEW_OVERRIDE_DISABLED", "The current review policy does not allow size limit overrides.")
	case errors.Is(err, codereviewsvc.ErrStaleSizeLimitOverride):
		writeError(w, r, 409, "CODE_REVIEW_OVERRIDE_STALE", "This override link no longer matches the pull request. Turn off the override to request a standard review, or open the override link from the latest review.")
	case errors.Is(err, codereviewsvc.ErrRecheckUnavailable):
		writeError(w, r, 409, "CODE_REVIEW_RECHECK_UNAVAILABLE", "Evidence could not be captured. Try again or request a full review.")
	default:
		writeError(w, r, 500, "CODE_REVIEW_SCHEDULING_FAILED", "failed to update review scheduling", err)
	}
}
