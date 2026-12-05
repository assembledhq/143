package models

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCodeReviewRepositoryPolicyRegistryCoverage(t *testing.T) {
	t.Parallel()

	coupled := map[string]string{
		"agent_roster.reviewers":                  "agent_roster.reviewer_candidates",
		"agent_roster.reviewer_models":            "agent_roster.reviewer_candidates",
		"agent_roster.reviewer_reasoning_efforts": "agent_roster.reviewer_candidates",
		"agent_roster.orchestrator":               "agent_roster.orchestrator_choice",
		"agent_roster.orchestrator_model":         "agent_roster.orchestrator_choice",
		"agent_roster.reasoning_effort":           "agent_roster.orchestrator_choice",
	}
	expected := make(map[string]bool)
	configType := reflect.TypeFor[CodeReviewPolicyConfig]()
	for i := range configType.NumField() {
		field := configType.Field(i)
		if !field.IsExported() {
			continue
		}
		key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		fieldType := field.Type
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}
		if fieldType.Kind() != reflect.Struct {
			expected[key] = true
			continue
		}
		for j := range fieldType.NumField() {
			child := fieldType.Field(j)
			if !child.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(child.Tag.Get("json"), ",")
			path := key + "." + name
			if composite, ok := coupled[path]; ok {
				path = composite
			}
			expected[path] = true
		}
	}
	require.Equal(t, slices.Sorted(maps.Keys(expected)), slices.Sorted(maps.Keys(repositoryPolicySettings)), "every configurable field should have a canonical repository policy key")
}

func TestCodeReviewRepositoryPolicyComposition(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, key, value, wantField string
	}{
		{name: "blank approval guidance", key: "automated_approval_policy", value: `""`},
		{name: "empty eligible authors", key: "risk_policy.eligible_authors", value: `[]`},
		{name: "zero quiet period", key: "scheduling_policy.quiet_period_seconds", value: `0`},
		{name: "false automatic review", key: "scheduling_policy.automatic_re_review", value: `false`},
		{name: "null is not a value", key: "enabled", value: `null`, wantField: "enabled"},
		{name: "list rejects null entries", key: "risk_policy.required_checks", value: `[null]`, wantField: "risk_policy.required_checks"},
		{name: "invalid scalar type", key: "scheduling_policy.quiet_period_seconds", value: `"0"`, wantField: "scheduling_policy.quiet_period_seconds"},
		{name: "unknown field", key: "risk_policy.max_lines_changed", value: `7`, wantField: "risk_policy.max_lines_changed"},
		{name: "description requires a nonempty list", key: "description_policy.requirements", value: `[]`, wantField: "description_policy.requirements"},
		{name: "zero reviewer count is invalid", key: "agent_roster.reviewer_count", value: `0`, wantField: "agent_roster.reviewer_count"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config := DefaultCodeReviewPolicyConfig()
			config.RiskPolicy.EligibleAuthors = []string{"example"}
			config.RiskPolicy.EligibleAuthorTeams = []string{"example/reviewers"}
			resolved, err := ComposeCodeReviewRepositoryPolicy(config, map[string]json.RawMessage{tt.key: json.RawMessage(tt.value)})
			if tt.wantField != "" {
				var fieldErr *CodeReviewPolicyValidationError
				require.ErrorAs(t, err, &fieldErr, "invalid overrides should report their field")
				require.Equal(t, tt.wantField, fieldErr.Field, "validation should name the canonical key")
				return
			}
			require.NoError(t, err, "valid override should compose")
			require.Equal(t, resolved, ResolveCodeReviewPolicyConfig(&resolved), "runtime normalization should preserve modern explicit values")
			values, err := CodeReviewRepositoryPolicyValues(resolved)
			require.NoError(t, err, "composed values should encode")
			require.JSONEq(t, tt.value, string(values[tt.key]), "explicit type and value should survive composition")
			require.Equal(t, []string{"example/reviewers"}, resolved.RiskPolicy.EligibleAuthorTeams, "unmodified list should inherit independently")
			require.Equal(t, []string{"example"}, config.RiskPolicy.EligibleAuthors, "composition should preserve the input config")
		})
	}
}

func TestCodeReviewRepositoryPolicyRiskEncoding(t *testing.T) {
	t.Parallel()

	org := DefaultCodeReviewPolicyConfig()
	config, err := ComposeCodeReviewRepositoryPolicy(org, map[string]json.RawMessage{
		"risk_policy.eligible_authors": json.RawMessage("[]"),
	})
	require.NoError(t, err, "compose modern snapshot")
	legacyJSON, err := json.Marshal(org.RiskPolicy)
	require.NoError(t, err, "encode legacy organization risk policy")
	require.NotContains(t, string(legacyJSON), `"sensitive_paths":`, "legacy organization reads preserve omission for the empty list")
	modernJSON, err := json.Marshal(config.RiskPolicy)
	require.NoError(t, err, "encode modern repository risk policy")
	require.Contains(t, string(modernJSON), `"eligible_authors":[]`, "modern snapshots must encode the pinned empty list")
	require.Contains(t, string(modernJSON), `"allow_size_limit_override":false`, "complete repository configs must contain inherited false values")
}

func TestRepositoryPolicyRejectsNULBeforePersistence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, field, value string
	}{
		{name: "plain prompt", field: "review_instructions", value: `"contains\u0000NUL"`},
		{name: "list entry", field: "risk_policy.allowed_path_patterns", value: `["safe","bad\u0000value"]`},
		{name: "nested requirement prompt", field: "description_policy.requirements", value: `[{"key":"test","title":"Test","prompt":"Includes\u0000NUL","evidence_kind":"general"}]`},
		{name: "overwritten nested model", field: "agent_roster.orchestrator_choice", value: `{"agent_type":"claude_code","model":"invalid\u0000value","model":null}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ComposeCodeReviewRepositoryPolicy(DefaultCodeReviewPolicyConfig(), map[string]json.RawMessage{tt.field: json.RawMessage(tt.value)})
			var validation *CodeReviewPolicyValidationError
			require.ErrorAs(t, err, &validation, "a NUL must fail validation before persistence")
			require.Equal(t, tt.field, validation.Field, "validation should name the setting containing an invalid NUL")
		})
	}
}

func TestRepositoryPolicyAllowsLiteralNULNotation(t *testing.T) {
	t.Parallel()
	config, err := ComposeCodeReviewRepositoryPolicy(DefaultCodeReviewPolicyConfig(), map[string]json.RawMessage{
		"review_instructions": json.RawMessage(`"Look for literal \\u0000 notation"`),
	})
	require.NoError(t, err, "the text of a JSON escape is not a NUL character")
	require.Equal(t, `Look for literal \u0000 notation`, config.ReviewInstructions, "preserve the literal notation")
}

func TestRepositoryPolicyValidatesRawJSONUnicode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, value, want, errorText string
	}{
		{name: "unpaired high", value: `"contains \uD800"`, errorText: "unpaired Unicode surrogate"},
		{name: "unpaired low", value: `"contains \udc00"`, errorText: "unpaired Unicode surrogate"},
		{name: "separated pair", value: `"\ud800x\udc00"`, errorText: "unpaired Unicode surrogate"},
		{name: "high followed by literal escape", value: `"\ud800\\udc00"`, errorText: "unpaired Unicode surrogate"},
		{name: "valid surrogate pair", value: `"\ud800\udc00"`, want: "\U00010000"},
		{name: "valid replacement character", value: `"\ufffd"`, want: "\uFFFD"},
		{name: "escaped literal text", value: `"\\uD800"`, want: `\uD800`},
		{name: "invalid raw UTF-8", value: "\"\xff\"", errorText: "valid UTF-8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config, err := ComposeCodeReviewRepositoryPolicy(DefaultCodeReviewPolicyConfig(), map[string]json.RawMessage{
				"review_instructions": json.RawMessage(tt.value),
			})
			if tt.errorText != "" {
				require.ErrorContains(t, err, tt.errorText, "reject text Go would silently replace before JSONB storage")
				return
			}
			require.NoError(t, err, "valid Unicode and literal escape notation remain supported")
			require.Equal(t, tt.want, config.ReviewInstructions, "preserve the decoded policy value")
		})
	}
}

func TestCodeReviewRepositoryAgentReasoningDefaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, choice string
		want         ReasoningEffort
	}{
		{name: "omitted effort for Codex", choice: `{"agent_type":"codex","model":null}`, want: ReasoningEffortHigh},
		{name: "empty effort for OpenCode", choice: `{"agent_type":"opencode","model":null,"reasoning_effort":""}`, want: ReasoningEffortHigh},
		{name: "explicit valid effort", choice: `{"agent_type":"codex","model":null,"reasoning_effort":"medium"}`, want: ReasoningEffortMedium},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parent := DefaultCodeReviewPolicyConfig()
			parent.AgentRoster.ReasoningEffort = ReasoningEffortLow
			config, err := ComposeCodeReviewRepositoryPolicy(parent, map[string]json.RawMessage{"agent_roster.orchestrator_choice": json.RawMessage(tt.choice)})
			require.NoError(t, err, "repository choice should use the same default as legacy organization settings")
			require.Equal(t, tt.want, config.AgentRoster.ReasoningEffort, "complete snapshot should carry an explicit effective effort")
			require.Equal(t, parent.AgentRoster.ReviewerReasoningEfforts, config.AgentRoster.ReviewerReasoningEfforts, "orchestrator choice must leave reviewer effort inherited")

			other, err := json.Marshal(codeReviewAgentChoice{AgentType: AgentTypeClaudeCode, ReasoningEffort: ReasoningEffortMedium})
			require.NoError(t, err, "encode a second reviewer with a saved explicit effort")
			config, err = ComposeCodeReviewRepositoryPolicy(parent, map[string]json.RawMessage{
				"agent_roster.reviewer_candidates": json.RawMessage("[" + tt.choice + "," + string(other) + "]"),
			})
			require.NoError(t, err, "reviewer choices should use the same default as the orchestrator")
			require.Equal(t, []ReasoningEffort{tt.want, ReasoningEffortMedium}, config.AgentRoster.ReviewerReasoningEfforts, "default only the unspecified reviewer effort")
			require.Equal(t, parent.AgentRoster.ReasoningEffort, config.AgentRoster.ReasoningEffort, "reviewer choices must not change the orchestrator's inherited effort")
		})
	}
}
