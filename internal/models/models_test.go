package models

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRepository_IsActive(t *testing.T) {
	t.Parallel()

	cases := []struct {
		status RepositoryStatus
		want   bool
	}{
		{RepositoryStatusActive, true},
		{RepositoryStatusPaused, false},
		{RepositoryStatusDisconnected, false},
		{"", false},
		{"unknown", false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(string(tc.status), func(t *testing.T) {
			t.Parallel()
			repo := Repository{Status: tc.status}
			if got := repo.IsActive(); got != tc.want {
				t.Fatalf("IsActive() = %v, want %v (status %q)", got, tc.want, tc.status)
			}
		})
	}
}

func TestSessionListItem_MarshalJSON_PreservesEnrichment(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().Round(time.Second)
	repositoryID := uuid.New()
	primaryIssueID := uuid.New()
	prNumber := 42
	item := SessionListItem{
		Session: Session{
			ID:               uuid.New(),
			PrimaryIssueID:   &primaryIssueID,
			OrgID:            uuid.New(),
			Origin:           SessionOriginIssueTrigger,
			InteractionMode:  SessionInteractionModeSingleRun,
			ValidationPolicy: SessionValidationPolicyOnTurnComplete,
			AgentType:        AgentTypeClaudeCode,
			Status:           SessionStatusRunning,
			AutonomyLevel:    "supervised",
			TokenMode:        "low",
			LastActivityAt:   now,
			RepositoryID:     &repositoryID,
			CreatedAt:        now,
		},
		LastViewedAt: &now,
		PRSummary: &PRSummary{
			Status:   "open",
			CIStatus: PullRequestCIStatusSuccess,
			Number:   prNumber,
			URL:      "https://example.com/pr/42",
		},
	}

	raw, err := json.Marshal(item)
	require.NoError(t, err, "marshaling a SessionListItem should succeed")

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded), "marshaled SessionListItem should decode into a map")
	require.Contains(t, decoded, "last_viewed_at", "SessionListItem JSON should preserve last_viewed_at from the wrapper")
	require.Contains(t, decoded, "pr_summary", "SessionListItem JSON should preserve pr_summary from the wrapper")
}

func TestSessionPrimaryIssueHelpers(t *testing.T) {
	t.Parallel()

	primaryIssueID := uuid.New()

	tests := []struct {
		name               string
		session            Session
		wantHasPrimary     bool
		wantInteractive    bool
		wantValidateOnTurn bool
		wantValidateOnEnd  bool
	}{
		{
			name: "with primary issue linked",
			session: Session{
				PrimaryIssueID:   &primaryIssueID,
				InteractionMode:  SessionInteractionModeSingleRun,
				ValidationPolicy: SessionValidationPolicyOnTurnComplete,
			},
			wantHasPrimary:     true,
			wantInteractive:    false,
			wantValidateOnTurn: true,
			wantValidateOnEnd:  false,
		},
		{
			name: "interactive session end validation",
			session: Session{
				PrimaryIssueID:   &primaryIssueID,
				InteractionMode:  SessionInteractionModeInteractive,
				ValidationPolicy: SessionValidationPolicyOnSessionEnd,
			},
			wantHasPrimary:     true,
			wantInteractive:    true,
			wantValidateOnTurn: false,
			wantValidateOnEnd:  true,
		},
		{
			name: "zero-issue session is a first-class path",
			session: Session{
				InteractionMode:  SessionInteractionModeSingleRun,
				ValidationPolicy: SessionValidationPolicySkip,
			},
			wantHasPrimary:     false,
			wantInteractive:    false,
			wantValidateOnTurn: false,
			wantValidateOnEnd:  false,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.wantHasPrimary, tt.session.HasPrimaryIssue(), "HasPrimaryIssue should match the primary issue state")
			require.Equal(t, tt.wantInteractive, tt.session.IsInteractive(), "IsInteractive should reflect the interaction mode")
			require.Equal(t, tt.wantValidateOnTurn, tt.session.ShouldValidateOnTurnComplete(), "ShouldValidateOnTurnComplete should reflect the validation policy")
			require.Equal(t, tt.wantValidateOnEnd, tt.session.ShouldValidateOnSessionEnd(), "ShouldValidateOnSessionEnd should reflect the validation policy")
		})
	}
}

func TestSession_UnmarshalJSON_FallsBackToLegacyIssueID(t *testing.T) {
	t.Parallel()

	primaryID := uuid.New()
	legacyID := uuid.New()

	t.Run("primary_issue_id wins when present", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"id":"` + uuid.New().String() + `","primary_issue_id":"` + primaryID.String() + `","issue_id":"` + legacyID.String() + `"}`)
		var s Session
		require.NoError(t, json.Unmarshal(raw, &s), "decoder should accept canonical Phase 2 payloads")
		require.NotNil(t, s.PrimaryIssueID, "PrimaryIssueID should be populated from primary_issue_id")
		require.Equal(t, primaryID, *s.PrimaryIssueID, "primary_issue_id must take precedence over legacy issue_id")
	})

	t.Run("legacy issue_id backfills when primary_issue_id missing", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"id":"` + uuid.New().String() + `","issue_id":"` + legacyID.String() + `"}`)
		var s Session
		require.NoError(t, json.Unmarshal(raw, &s), "decoder should accept legacy Phase 1 payloads")
		require.NotNil(t, s.PrimaryIssueID, "PrimaryIssueID should be backfilled from legacy issue_id")
		require.Equal(t, legacyID, *s.PrimaryIssueID, "decoder should preserve the legacy issue identity")
	})

	t.Run("legacy uuid.Nil does not backfill", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"id":"` + uuid.New().String() + `","issue_id":"00000000-0000-0000-0000-000000000000"}`)
		var s Session
		require.NoError(t, json.Unmarshal(raw, &s), "decoder should accept zero-uuid legacy issue_id")
		require.Nil(t, s.PrimaryIssueID, "zero-uuid legacy issue_id should not backfill PrimaryIssueID")
	})
}

func newSessionJSONFixture() Session {
	primaryIssueID := uuid.New()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return Session{
		ID:               uuid.New(),
		PrimaryIssueID:   &primaryIssueID,
		OrgID:            uuid.New(),
		Origin:           SessionOriginIssueTrigger,
		InteractionMode:  SessionInteractionModeSingleRun,
		ValidationPolicy: SessionValidationPolicyOnTurnComplete,
		Status:           SessionStatusRunning,
		LastActivityAt:   now,
		CreatedAt:        now,
	}
}

func mustMarshalJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err, "fixture value should encode as JSON")
	return raw
}

// mustMarshalJSONObject encodes value and splits the result into its
// top-level keys so two encodings can be compared key by key.
func mustMarshalJSONObject(t *testing.T, value any) map[string]json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(mustMarshalJSON(t, value), &object), "encoded value should be a JSON object")
	return object
}

// requireEveryDetailFieldSet fails when a fixture leaves a SessionDetail field
// at its zero value. An unset omitempty field is missing from both the
// expected and the actual JSON, so without this check a newly added field
// that never reaches the API response would still pass.
func requireEveryDetailFieldSet(t *testing.T, detail SessionDetail) {
	t.Helper()
	value := reflect.ValueOf(detail)
	for i := range value.NumField() {
		field := value.Type().Field(i)
		if field.Anonymous {
			continue
		}
		require.False(t, value.Field(i).IsZero(), "fixture should set SessionDetail.%s so the test proves it reaches the JSON", field.Name)
	}
}

func TestSessionDetail_MarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// build returns the detail to encode and the value expected under each
		// SessionDetail-level key. Every key of the encoded Session is
		// expected alongside them.
		build                     func() (SessionDetail, map[string]any)
		populatesEveryDetailField bool
	}{
		{
			name: "every field populated",
			build: func() (SessionDetail, map[string]any) {
				repositoryFullName := "example/widgets"
				threads := []SessionThread{{ID: uuid.New(), Label: "main"}}
				changesets := []ChangesetSummary{{ID: uuid.New(), IsPrimary: true, Title: "Primary", Status: ChangesetStatusPlanned}}
				publications := []SessionPublication{{
					ID:          uuid.New(),
					ChangesetID: changesets[0].ID,
					State:       SessionPublicationStateRequested,
					Source:      SessionPublicationSourceUser,
				}}
				policy := &SessionPublicationPolicy{CreatePRWhenAgentReady: true, ReviewMaxPasses: 2}
				firstSandboxStartedAt := time.Date(2026, time.January, 5, 9, 2, 0, 0, time.UTC)
				return SessionDetail{
						Session:               newSessionJSONFixture(),
						RepositoryFullName:    &repositoryFullName,
						Threads:               threads,
						Changesets:            changesets,
						Publications:          publications,
						ChangesetStackState:   ChangesetStackStateOnePR,
						PublicationPolicy:     policy,
						FirstSandboxStartedAt: &firstSandboxStartedAt,
					}, map[string]any{
						"repository_full_name":     repositoryFullName,
						"threads":                  threads,
						"changesets":               changesets,
						"publications":             publications,
						"changeset_stack_state":    ChangesetStackStateOnePR,
						"publication_policy":       policy,
						"first_sandbox_started_at": firstSandboxStartedAt,
					}
			},
			populatesEveryDetailField: true,
		},
		{
			name: "empty collections keep non-omitempty keys",
			build: func() (SessionDetail, map[string]any) {
				return SessionDetail{
						Session:      newSessionJSONFixture(),
						Threads:      []SessionThread{},
						Changesets:   []ChangesetSummary{},
						Publications: []SessionPublication{},
					}, map[string]any{
						"threads":               []SessionThread{},
						"changesets":            []ChangesetSummary{},
						"changeset_stack_state": ChangesetStackState(""),
					}
			},
		},
		{
			name: "zero values omit omitempty fields",
			build: func() (SessionDetail, map[string]any) {
				return SessionDetail{Session: newSessionJSONFixture()}, map[string]any{
					"threads":               []SessionThread(nil),
					"changesets":            []ChangesetSummary(nil),
					"changeset_stack_state": ChangesetStackState(""),
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			detail, wantDetailFields := tt.build()
			if tt.populatesEveryDetailField {
				requireEveryDetailFieldSet(t, detail)
			}

			want := mustMarshalJSONObject(t, detail.Session)
			for key, value := range wantDetailFields {
				require.NotContains(t, want, key, "SessionDetail key %q should not shadow a Session key", key)
				want[key] = mustMarshalJSON(t, value)
			}

			got := mustMarshalJSONObject(t, detail)
			require.Equal(t, want, got, "SessionDetail JSON should be every Session key plus every SessionDetail field, honoring omitempty")
		})
	}
}

func TestSessionJSONHelpers_SurfaceEncodingErrors(t *testing.T) {
	t.Parallel()

	badJSON := json.RawMessage(`{bad-json`)
	session := Session{DiffStats: badJSON}

	_, err := session.marshalJSONMap()
	require.Error(t, err, "marshalJSONMap should fail when embedded raw JSON is invalid")

	_, err = json.Marshal(SessionDetail{Session: session})
	require.Error(t, err, "SessionDetail encoding should propagate session JSON encoding failures")

	_, err = json.Marshal(SessionListItem{Session: session})
	require.Error(t, err, "SessionListItem MarshalJSON should propagate session JSON encoding failures")
}
