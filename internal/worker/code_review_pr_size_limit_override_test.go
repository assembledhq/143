package worker

import (
	"encoding/json"
	"testing"

	"github.com/assembledhq/143/internal/models"
	codereviewsvc "github.com/assembledhq/143/internal/services/codereview"
	ghservice "github.com/assembledhq/143/internal/services/github"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCodeReviewRecheckPRSizeLimitOverride(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		enabled    bool
		allowed    bool
		jobHead    string
		expected   *codereviewsvc.ReviewRequestContext
		overridden []models.CodeReviewRiskReason
	}{
		{
			name: "ordinary recheck does not inherit a one-review override", allowed: true, jobHead: "new-head",
			expected: &codereviewsvc.ReviewRequestContext{Body: "Updated evidence", UseReviewHistory: true},
		},
		{
			name: "PR preference applies to the current retargeted comparison", enabled: true, allowed: true, jobHead: "new-head",
			expected:   &codereviewsvc.ReviewRequestContext{Body: "Updated evidence", UseReviewHistory: true, PRSizeLimitOverride: true, OverrideSizeLimits: true, OverrideSizeLimitsHeadSHA: "new-head", OverrideSizeLimitsBaseSHA: "new-base", OverrideSizeLimitsBaseRef: "release"},
			overridden: []models.CodeReviewRiskReason{{Code: models.CodeReviewRiskReasonAdditionsLimitExceeded, Actual: 101, Limit: 100}},
		},
		{
			name: "organization policy still denies the override", enabled: true, jobHead: "new-head",
			expected: &codereviewsvc.ReviewRequestContext{Body: "Updated evidence", UseReviewHistory: true, PRSizeLimitOverride: true, OverrideSizeLimits: true, OverrideSizeLimitsHeadSHA: "new-head", OverrideSizeLimitsBaseSHA: "new-base", OverrideSizeLimitsBaseRef: "release"},
		},
		{
			name: "persistent preference does not authorize a stale attempt", enabled: true, allowed: true, jobHead: "old-head",
			expected: &codereviewsvc.ReviewRequestContext{Body: "Updated evidence", UseReviewHistory: true, PRSizeLimitOverride: true, OverrideSizeLimits: true, OverrideSizeLimitsHeadSHA: "new-head", OverrideSizeLimitsBaseSHA: "new-base", OverrideSizeLimitsBaseRef: "release"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			capture := codereviewsvc.AssessmentInputCaptureResult{
				Manifest: codereviewsvc.ReviewInputManifest{Request: codereviewsvc.ReviewRequestInput{SubstantiveText: "Updated evidence", UseReviewHistory: true, PRSizeLimitOverride: tt.enabled}},
				Snapshot: ghservice.CodeReviewPullRequestSnapshot{HeadSHA: "new-head", BaseSHA: "new-base", BaseRef: "release"},
			}
			request := codeReviewRecheckRequestContext(capture)
			require.Equal(t, tt.expected, request, "rechecks must bind only the captured PR preference to the current comparison")
			policy := models.DefaultCodeReviewPolicyConfig()
			policy.RiskPolicy.MaxAdditions = 100
			policy.RiskPolicy.AllowSizeLimitOverride = tt.allowed
			base := "new-base"
			job := runCodeReviewPayload{HeadSHA: tt.jobHead, RequestContext: request}
			risk := codeReviewStableDeterministicRisk(policy, job, models.PullRequest{BaseSHA: &base}, nil, []codereviewsvc.PullRequestFile{{Filename: "feature.go", Additions: 101}}, true)
			require.Equal(t, tt.overridden, risk.OverriddenSizeLimits, "only an allowed current-comparison override should waive size limits")
		})
	}
}

func TestCodeReviewOverrideOutcomesRecordActualUse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		additions int
		expected  []models.CodeReviewRiskReason
	}{
		{name: "enabled but within limits", additions: 1},
		{name: "size limit actually waived", additions: 101, expected: []models.CodeReviewRiskReason{{Code: models.CodeReviewRiskReasonAdditionsLimitExceeded, Actual: 101, Limit: 100}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			policy := models.DefaultCodeReviewPolicyConfig()
			policy.RiskPolicy.AllowSizeLimitOverride = true
			policy.RiskPolicy.MaxAdditions = 100
			risk := models.EvaluateCodeReviewRisk(policy, models.CodeReviewRiskInput{Additions: tt.additions, DescriptionPassed: true, OverrideSizeLimits: true})
			decision := models.EvaluateCodeReviewDecision(policy, risk)
			baseline := uuid.New()
			encoded, err := codeReviewRecheckOutcome(codeReviewRecheckValidation{}, baseline, models.CodeReviewRecheckDispatch{}, decision)
			require.NoError(t, err, "recheck outcome should encode the applied override")
			var outcome codeReviewRecheckStructuredOutcome
			require.NoError(t, json.Unmarshal(encoded, &outcome), "recheck override audit must remain structured")
			require.Equal(t, codeReviewRecheckStructuredOutcome{SourceAssessmentID: baseline, SizeLimitOverrideApplied: len(tt.expected) > 0, OverriddenSizeLimits: tt.expected}, outcome, "recheck audit must distinguish enabled preference from actual waived limits")
			fullJSON, err := fullAssessmentOutcome(nil, decision, true)
			require.NoError(t, err, "full-review outcome should encode the same applied override")
			var full fullAssessmentStructuredOutcome
			require.NoError(t, json.Unmarshal(fullJSON, &full), "full-review override audit must remain structured")
			require.Equal(t, fullAssessmentStructuredOutcome{DescriptionAssessments: []codeReviewDescriptionAssessment{}, RiskReasons: decision.RiskReasonDetails, CoverageComplete: true, SizeLimitOverrideApplied: len(tt.expected) > 0, OverriddenSizeLimits: tt.expected}, full, "full-review audit must preserve exactly the waived limits")
		})
	}
}
