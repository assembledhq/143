package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/assembledhq/143/internal/api/middleware"
	"github.com/assembledhq/143/internal/db"
	"github.com/assembledhq/143/internal/models"
	"github.com/assembledhq/143/internal/services/preview"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
)

// OrgSettingsInvalidator drops cached org settings so that a write here is
// observed by the orchestrator's Amp/Pi config lookup immediately, rather
// than waiting for the cache TTL to expire. Declared locally (not imported
// from services/agent) so this handler doesn't pull in the agent package.
type OrgSettingsInvalidator interface {
	InvalidateOrg(orgID uuid.UUID)
}

type StaticEgressWorkerChecker interface {
	HasStaticEgressCapableWorker(ctx context.Context, publicIP string) (bool, error)
}

type StaticEgressWorkerDiagnosticsProvider interface {
	StaticEgressWorkerDiagnostics(ctx context.Context, publicIP string) (preview.StaticEgressWorkerDiagnostics, error)
}

type RuntimeStatusSessionCounter interface {
	CountRunningByOrg(ctx context.Context, orgID uuid.UUID) (int, error)
}

type RuntimeStatusPreviewCounter interface {
	CountActivePreviewsByOrg(ctx context.Context, orgID uuid.UUID) (int, error)
}

// RuntimeStatusFleetCapacityReader reports advisory worker-fleet sandbox
// capacity for the runtime status surface. It is cross-org telemetry about
// shared infrastructure, not tenant data.
type RuntimeStatusFleetCapacityReader interface {
	FleetSandboxCapacity(ctx context.Context) (db.FleetSandboxCapacity, error)
}

type SettingsHandler struct {
	orgStore     *db.OrganizationStore
	llmDefaults  map[string]string // provider name → masked key (from server env)
	audit        *db.AuditEmitter
	logger       zerolog.Logger
	invalidator  OrgSettingsInvalidator
	staticEgress StaticEgressStatus
	workers      StaticEgressWorkerChecker
	sessions     RuntimeStatusSessionCounter
	previews     RuntimeStatusPreviewCounter
	fleet        RuntimeStatusFleetCapacityReader
}

// StaticEgressStatus is platform-level availability for the opt-in static
// sandbox egress path.
type StaticEgressStatus struct {
	Available         bool
	PublicIP          string
	UnavailableReason string
}

type networkStatusResponse struct {
	StaticEgressAvailable         bool   `json:"static_egress_available"`
	StaticEgressEnabled           bool   `json:"static_egress_enabled"`
	StaticEgressPublicIP          string `json:"static_egress_public_ip,omitempty"`
	StaticEgressUnavailableReason string `json:"static_egress_unavailable_reason,omitempty"`
}

type runtimeStatusStaticEgressResponse struct {
	Available bool   `json:"available"`
	Enabled   bool   `json:"enabled"`
	PublicIP  string `json:"public_ip,omitempty"`
}

// runtimeStatusFleetResponse is advisory context for sizing the org's
// max_concurrent_runs quota. TelemetryAvailable is false when no fresh worker
// reports capacity (local dev, a drained fleet, or a failed lookup) so the UI
// can show "unavailable" instead of a misleading zero. Only the fleet's size
// is exposed: the route is readable by every org member and the fleet is
// shared across orgs, so live utilization stays server-side. Preview-held
// sandboxes consume the same slots, and local per-node admission remains
// authoritative.
type runtimeStatusFleetResponse struct {
	TelemetryAvailable bool `json:"telemetry_available"`
	Workers            int  `json:"workers"`
	MaxSandboxes       int  `json:"max_sandboxes"`
}

type runtimeStatusCapacityResponse struct {
	State                  string                     `json:"state"`
	ActiveAgentRuns        int                        `json:"active_agent_runs"`
	MaxConcurrentAgentRuns int                        `json:"max_concurrent_agent_runs"`
	ActivePreviews         int                        `json:"active_previews"`
	MaxPreviewsPerUser     int                        `json:"max_previews_per_user"`
	Fleet                  runtimeStatusFleetResponse `json:"fleet"`
}

type runtimeStatusResponse struct {
	StaticEgress runtimeStatusStaticEgressResponse `json:"static_egress"`
	Capacity     runtimeStatusCapacityResponse     `json:"capacity"`
}

// SetAuditEmitter injects the audit emitter for logging settings events.
func (h *SettingsHandler) SetAuditEmitter(audit *db.AuditEmitter) {
	h.audit = audit
}

// SetLogger wires a logger used by marshalAuditDetails so a failure to
// JSON-encode the settings diff surfaces in logs instead of silently
// dropping the audit payload.
func (h *SettingsHandler) SetLogger(logger zerolog.Logger) {
	h.logger = logger
}

// SetOrgSettingsInvalidator injects the cache invalidator. When set, the
// Update handler will call InvalidateOrg after a successful write so the
// orchestrator's Amp/Pi env lookup picks up the new config on the next
// session start without waiting for the cache TTL.
func (h *SettingsHandler) SetOrgSettingsInvalidator(invalidator OrgSettingsInvalidator) {
	h.invalidator = invalidator
}

// SetStaticEgressStatus injects platform-level static egress availability.
func (h *SettingsHandler) SetStaticEgressStatus(status StaticEgressStatus) {
	h.staticEgress = status
}

func (h *SettingsHandler) SetStaticEgressWorkerChecker(workers StaticEgressWorkerChecker) {
	h.workers = workers
}

func (h *SettingsHandler) SetRuntimeStatusCounters(sessions RuntimeStatusSessionCounter, previews RuntimeStatusPreviewCounter) {
	h.sessions = sessions
	h.previews = previews
}

// SetRuntimeStatusFleetCapacity wires the advisory worker-fleet capacity
// reader into the runtime status endpoint.
func (h *SettingsHandler) SetRuntimeStatusFleetCapacity(fleet RuntimeStatusFleetCapacityReader) {
	h.fleet = fleet
}

func NewSettingsHandler(orgStore *db.OrganizationStore, llmDefaults map[string]string) *SettingsHandler {
	return &SettingsHandler{
		orgStore:    orgStore,
		llmDefaults: llmDefaults,
		logger:      zerolog.Nop(),
	}
}

func (h *SettingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	org, err := h.orgStore.GetByID(r.Context(), orgID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "NOT_FOUND", "organization not found")
		return
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[models.Organization]{Data: org})
}

// GetLLMDefaults returns which LLM providers have platform-level API keys
// configured, with keys masked. This lets the frontend show whether a platform
// fallback is available when the org hasn't configured their own key.
func (h *SettingsHandler) GetLLMDefaults(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"data": h.llmDefaults,
	})
}

// GetLLMModels returns the available LLM models grouped by provider.
// This is the source of truth — the frontend should use this instead of
// maintaining its own hardcoded list.
func (h *SettingsHandler) GetLLMModels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"data": models.LLMModelsByProvider()})
}

// GetOpenCodeModels returns the OpenCode logical-model registry — one entry per
// model with its ordered routes (transports). This is the source of truth for
// the frontend picker and per-model route availability; see
// docs/design/115-logical-models-and-route-resolution.md.
func (h *SettingsHandler) GetOpenCodeModels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"data": models.OpenCodeModelsForAPI()})
}

// GetNetworkStatus returns the customer-facing network settings status.
func (h *SettingsHandler) GetNetworkStatus(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	org, err := h.orgStore.GetByID(r.Context(), orgID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "NOT_FOUND", "organization not found")
		return
	}
	settings, err := models.ParseOrgSettings(org.Settings)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "INVALID_SETTINGS", "failed to parse organization settings", err)
		return
	}
	status, reason, availabilityErr := h.staticEgressAvailability(r.Context(), false)
	if availabilityErr != nil {
		h.logger.Warn().Err(availabilityErr).Msg("failed to verify static egress worker availability")
	}
	writeJSON(w, http.StatusOK, models.SingleResponse[networkStatusResponse]{Data: networkStatusResponse{
		StaticEgressAvailable:         status.Available,
		StaticEgressEnabled:           settings.SandboxNetwork.StaticEgressEnabled,
		StaticEgressPublicIP:          status.PublicIP,
		StaticEgressUnavailableReason: reason,
	}})
}

func (h *SettingsHandler) GetRuntimeStatus(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	org, err := h.orgStore.GetByID(r.Context(), orgID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "NOT_FOUND", "organization not found")
		return
	}
	settings, err := models.ParseOrgSettings(org.Settings)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "INVALID_SETTINGS", "failed to parse organization settings", err)
		return
	}

	status, _, availabilityErr := h.staticEgressAvailability(r.Context(), false)
	if availabilityErr != nil {
		h.logger.Warn().Err(availabilityErr).Msg("failed to verify static egress worker availability")
	}

	activeAgentRuns := 0
	if h.sessions != nil {
		activeAgentRuns, err = h.sessions.CountRunningByOrg(r.Context(), orgID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "RUNTIME_STATUS_FAILED", "failed to count active agent runs", err)
			return
		}
	}

	activePreviews := 0
	if h.previews != nil {
		activePreviews, err = h.previews.CountActivePreviewsByOrg(r.Context(), orgID)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "RUNTIME_STATUS_FAILED", "failed to count active previews", err)
			return
		}
	}

	capacityState := "normal"
	if activeAgentRuns >= settings.MaxConcurrentRuns || activePreviews >= settings.PreviewMaxPreviewsPerUser {
		capacityState = "limited"
	}

	// Fleet capacity is advisory: a lookup failure must not take down the
	// status endpoint, and a fleet reporting no capacity is "unavailable",
	// not "zero", so the UI never clamps a positive quota against it.
	fleet := runtimeStatusFleetResponse{}
	if h.fleet != nil {
		fleetCapacity, fleetErr := h.fleet.FleetSandboxCapacity(r.Context())
		if fleetErr != nil {
			zerolog.Ctx(r.Context()).Warn().Err(fleetErr).Msg("failed to read worker fleet sandbox capacity for runtime status")
		} else if fleetCapacity.Workers > 0 && fleetCapacity.MaxSandboxes > 0 {
			fleet = runtimeStatusFleetResponse{
				TelemetryAvailable: true,
				Workers:            fleetCapacity.Workers,
				MaxSandboxes:       fleetCapacity.MaxSandboxes,
			}
		}
	}

	writeJSON(w, http.StatusOK, models.SingleResponse[runtimeStatusResponse]{Data: runtimeStatusResponse{
		StaticEgress: runtimeStatusStaticEgressResponse{
			Available: status.Available,
			Enabled:   settings.SandboxNetwork.StaticEgressEnabled,
			PublicIP:  status.PublicIP,
		},
		Capacity: runtimeStatusCapacityResponse{
			State:                  capacityState,
			ActiveAgentRuns:        activeAgentRuns,
			MaxConcurrentAgentRuns: settings.MaxConcurrentRuns,
			ActivePreviews:         activePreviews,
			MaxPreviewsPerUser:     settings.PreviewMaxPreviewsPerUser,
			Fleet:                  fleet,
		},
	}})
}

func (h *SettingsHandler) staticEgressAvailability(ctx context.Context, requireWorkerChecker bool) (StaticEgressStatus, string, error) {
	status := h.staticEgress
	reason := status.UnavailableReason
	if status.Available {
		if h.workers == nil {
			if requireWorkerChecker {
				status.Available = false
				reason = "static egress worker availability checker is not configured"
			}
		} else {
			hasWorker, diagnostics, workerErr := h.staticEgressWorkerAvailability(ctx, status.PublicIP)
			if workerErr != nil {
				status.Available = false
				reason = "failed to verify static egress worker availability"
				return status, reason, workerErr
			}
			if !hasWorker {
				status.Available = false
				reason = "static egress is not currently available for new sandbox starts"
				h.logger.Warn().
					Str("static_egress_public_ip", status.PublicIP).
					Interface("static_egress_worker_mismatches", diagnostics.Mismatches).
					Msg("static egress worker capability mismatch")
			}
		}
	}
	if !status.Available && reason == "" {
		reason = "static egress gateway is not configured for this environment"
	}
	return status, reason, nil
}

func (h *SettingsHandler) staticEgressWorkerAvailability(ctx context.Context, publicIP string) (bool, preview.StaticEgressWorkerDiagnostics, error) {
	if diagnosticsProvider, ok := h.workers.(StaticEgressWorkerDiagnosticsProvider); ok {
		diagnostics, err := diagnosticsProvider.StaticEgressWorkerDiagnostics(ctx, publicIP)
		if err != nil {
			return false, preview.StaticEgressWorkerDiagnostics{}, err
		}
		return diagnostics.Available, diagnostics, nil
	}
	hasWorker, err := h.workers.HasStaticEgressCapableWorker(ctx, publicIP)
	return hasWorker, preview.StaticEgressWorkerDiagnostics{Available: hasWorker}, err
}

func staticEgressEnableTransition(beforeRaw, afterRaw json.RawMessage) (bool, error) {
	before, err := models.ParseOrgSettings(beforeRaw)
	if err != nil {
		return false, err
	}
	after, err := models.ParseOrgSettings(afterRaw)
	if err != nil {
		return false, err
	}
	return !before.SandboxNetwork.StaticEgressEnabled && after.SandboxNetwork.StaticEgressEnabled, nil
}

func (h *SettingsHandler) Update(w http.ResponseWriter, r *http.Request) {
	orgID := middleware.OrgIDFromContext(r.Context())
	logger := zerolog.Ctx(r.Context())
	var req struct {
		Name     *string          `json:"name"`
		Settings *json.RawMessage `json:"settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
		return
	}

	if req.Settings != nil {
		var parsedSettings models.OrgSettings
		if err := json.Unmarshal(*req.Settings, &parsedSettings); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_SETTINGS", "invalid settings JSON", err)
			return
		}
		if err := models.ValidateSettingsModels(parsedSettings); err != nil {
			writeError(w, r, http.StatusBadRequest, "INVALID_SETTINGS", err.Error())
			return
		}
		if parsedSettings.LLMModel != "" {
			if err := models.ValidateLLMModelAccess(parsedSettings.LLMModel, nil, h.platformLLMProviders()); err != nil {
				writeError(w, r, http.StatusBadRequest, "INVALID_SETTINGS", err.Error())
				return
			}
		}
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" {
			writeError(w, r, http.StatusBadRequest, "MISSING_NAME", "Name is required.")
			return
		}
		if len([]rune(trimmed)) > maxOrgNameLen {
			writeError(w, r, http.StatusBadRequest, "NAME_TOO_LONG", "Name must be 120 characters or fewer.")
			return
		}
		req.Name = &trimmed
	}

	// Merge into the current document under a row lock, so a concurrent
	// writer's change (for example an egress host an admin just removed) is
	// never overwritten by this request's older snapshot.
	var mergeErr, parseErr error
	var changes map[string]any
	before, org, err := h.orgStore.UpdateLocked(r.Context(), orgID, func(current models.Organization) (models.Organization, error) {
		next := current
		if req.Name != nil {
			next.Name = *req.Name
		}
		if req.Settings != nil {
			merged, err := mergeSettingsJSON(current.Settings, *req.Settings)
			if err != nil {
				mergeErr = err
				return next, err
			}
			if _, err := models.ParseOrgSettings(merged); err != nil {
				parseErr = err
				return next, err
			}
			next.Settings = merged
		}
		// Build the audit diff from what actually changed. Skip the write
		// (and the audit) entirely when nothing changed so a no-op PATCH
		// (client re-saving the current values) doesn't pollute the timeline.
		changes = map[string]any{}
		if req.Name != nil && next.Name != current.Name {
			changes["name"] = map[string]any{"before": current.Name, "after": next.Name}
		}
		if req.Settings != nil {
			for k, v := range settingsAuditDiff(current.Settings, next.Settings) {
				changes[k] = v
			}
		}
		if len(changes) == 0 {
			return next, db.ErrNoOrganizationChange
		}
		return next, nil
	})
	switch {
	case mergeErr != nil:
		writeError(w, r, http.StatusBadRequest, "INVALID_JSON", "failed to merge settings")
		return
	case parseErr != nil:
		writeError(w, r, http.StatusBadRequest, "INVALID_SETTINGS", "invalid organization settings", parseErr)
		return
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, r, http.StatusNotFound, "NOT_FOUND", "organization not found")
		return
	case err != nil:
		writeError(w, r, http.StatusInternalServerError, "UPDATE_FAILED", "failed to update organization", err)
		return
	}

	changedKeys := sortedSettingsChangeKeys(changes)
	requestSettingsKeys := topLevelSettingsPatchKeys(req.Settings)
	patchLogger := logger.Info().
		Str("path", r.URL.Path).
		Str("origin", r.Header.Get("Origin")).
		Str("referer", r.Referer()).
		Str("user_agent", r.UserAgent()).
		Bool("has_name_patch", req.Name != nil).
		Strs("request_settings_keys", requestSettingsKeys).
		Strs("changed_keys", changedKeys)

	if len(changes) == 0 {
		patchLogger.Bool("noop", true).Msg("settings patch noop")
		writeJSON(w, http.StatusOK, models.SingleResponse[models.Organization]{Data: org})
		return
	}

	if req.Settings != nil {
		enableStaticEgress, transitionErr := staticEgressEnableTransition(before.Settings, org.Settings)
		if transitionErr != nil {
			logger.Warn().Err(transitionErr).Msg("failed to parse organization settings for the static egress check")
		} else if enableStaticEgress {
			status, _, availabilityErr := h.staticEgressAvailability(r.Context(), false)
			if availabilityErr != nil {
				logger.Warn().Err(availabilityErr).Msg("failed to verify static egress availability after settings update")
			} else if !status.Available {
				logger.Warn().Str("org_id", orgID.String()).Msg("static egress enabled while worker availability is degraded")
			}
		}
	}

	// Drop any cached agent_config for this org so the next Amp/Pi session
	// start observes the write. Skipping invalidation would leave stale env
	// overrides in place until the cache TTL expires.
	if h.invalidator != nil {
		h.invalidator.InvalidateOrg(orgID)
	}

	if len(changes) > 0 {
		orgIDStr := orgID.String()
		emitUserAudit(h.audit, r, models.AuditActionSettingsUpdated, models.AuditResourceSettings, &orgIDStr,
			marshalAuditDetails(h.logger, map[string]any{"changes": changes}))
	}
	patchLogger.Bool("noop", false).Msg("settings patch applied")
	writeJSON(w, http.StatusOK, models.SingleResponse[models.Organization]{Data: org})
}

// mergeSettingsJSON deep-merges a settings patch into the existing settings
// blob. Objects merge recursively (so patching
// `agent_config.codex.OPENAI_API_KEY` leaves sibling providers intact);
// arrays and scalars replace wholesale at whichever level they appear. This
// matches autosave semantics on the client, where every field mutation needs
// to be safe against concurrent edits of unrelated fields.
//
// Top-level shape is strict: the patch MUST be a JSON object. A top-level
// scalar, array, or explicit `null` is rejected rather than silently ignored
// — "no-op" settings PATCHes are a class of bug we want to surface loudly.
//
// Nested values are permissive by design: a nested `null` (e.g.
// `{"product_context": null}`) propagates through as a real JSON `null` that
// replaces the existing value at that key. This is how the client clears a
// nested object — see `TestMergeSettingsJSON_NullIncomingValueReplaces`. Do
// not confuse the two: top-level null is rejected, nested null clears.
func mergeSettingsJSON(existing, patch json.RawMessage) (json.RawMessage, error) {
	// Use UseNumber() on both sides so integers survive the round-trip as
	// json.Number rather than being promoted to float64 and re-serialized.
	// Without this, large integers (>2^53) would lose precision, and any
	// external diffing of the raw settings blob would see spurious changes
	// on values like `4` that Go's default encoder prints identically but
	// our test doubles compare byte-for-byte.
	base, err := decodeJSONObject(existing, true /* allowEmpty */)
	if err != nil {
		return nil, err
	}
	if len(patch) == 0 || bytes.Equal(bytes.TrimSpace(patch), []byte("null")) {
		return nil, errors.New("settings patch must be a JSON object, got null")
	}
	incoming, err := decodeJSONObject(patch, false /* allowEmpty */)
	if err != nil {
		return nil, err
	}
	merged := deepMergeMap(base, incoming)
	return json.Marshal(merged)
}

// decodeJSONObject unmarshals a JSON object into map[string]any while keeping
// numeric literals as json.Number. An empty/nil input is treated as an empty
// object when `allowEmpty` is set; otherwise it's an error.
func decodeJSONObject(raw json.RawMessage, allowEmpty bool) (map[string]any, error) {
	if len(raw) == 0 {
		if allowEmpty {
			return map[string]any{}, nil
		}
		return nil, errors.New("settings patch must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var out map[string]any
	if err := decoder.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		if allowEmpty {
			return map[string]any{}, nil
		}
		return nil, errors.New("settings patch must be a JSON object")
	}
	return out, nil
}

// deepMergeMap returns a new map where keys from `incoming` overlay `base`.
// When both sides hold an object at the same key, it recurses; otherwise the
// incoming value replaces. Arrays are replaced (not index-merged) — removing
// an element from a list is a valid edit and must propagate.
func deepMergeMap(base, incoming map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(incoming))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range incoming {
		if existing, ok := out[k]; ok {
			if existingMap, isMap := existing.(map[string]any); isMap {
				if incomingMap, isIncomingMap := v.(map[string]any); isIncomingMap {
					out[k] = deepMergeMap(existingMap, incomingMap)
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}

func sortedSettingsChangeKeys(changes map[string]any) []string {
	keys := make([]string, 0, len(changes))
	for key := range changes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// platformLLMProviders returns the set of provider names that have a
// platform-default key from the server environment.
func (h *SettingsHandler) platformLLMProviders() map[string]bool {
	out := make(map[string]bool, len(h.llmDefaults))
	for provider := range h.llmDefaults {
		out[provider] = true
	}
	return out
}

func topLevelSettingsPatchKeys(raw *json.RawMessage) []string {
	if raw == nil || len(*raw) == 0 {
		return nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(*raw, &payload); err != nil {
		return nil
	}
	keys := make([]string, 0, len(payload))
	for key := range payload {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
