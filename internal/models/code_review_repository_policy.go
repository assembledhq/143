package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

type CodeReviewRepositoryPolicyRevision struct {
	OrganizationVersion int `json:"organization_version"`
	RepositoryVersion   int `json:"repository_version"`
}

type CodeReviewRepositoryPolicy struct {
	RepositoryID           uuid.UUID                             `json:"repository_id"`
	Config                 CodeReviewPolicyConfig                `json:"config"`
	OrganizationConfig     CodeReviewPolicyConfig                `json:"organization_config"`
	OverriddenKeys         []string                              `json:"overridden_keys"`
	Revision               CodeReviewRepositoryPolicyRevision    `json:"revision"`
	EffectivePolicyID      *uuid.UUID                            `json:"effective_policy_id"`
	EffectivePolicyVersion *int                                  `json:"effective_policy_version"`
	Capabilities           map[string]bool                       `json:"capabilities"`
	EditPolicyID           *uuid.UUID                            `json:"-"`
	EditChangeKind         *CodeReviewRepositoryPolicyChangeKind `json:"-"`
	ChangedKeys            []string                              `json:"-"`
}

// CodeReviewRepositoryPolicyRevisionChange identifies the child revision
// committed by an organization policy edit. It contains only audit metadata.
type CodeReviewRepositoryPolicyRevisionChange struct {
	RepositoryID     uuid.UUID `json:"repository_id"`
	PreviousPolicyID uuid.UUID `json:"previous_policy_id"`
	PolicyID         uuid.UUID `json:"policy_id"`
	Version          int       `json:"version"`
	ChangedKeys      []string  `json:"changed_keys"`
}

type CodeReviewRepositoryPolicyEdit struct {
	ExpectedRevision CodeReviewRepositoryPolicyRevision
	Set              map[string]json.RawMessage
	Inherit          []string
	Reset            bool
	RestorePolicyID  *uuid.UUID
}

type CodeReviewRepositoryPolicyChangeKind string

const (
	CodeReviewRepositoryPolicyEditKind CodeReviewRepositoryPolicyChangeKind = "edit"
	CodeReviewRepositoryPolicyRestore  CodeReviewRepositoryPolicyChangeKind = "restore"
	CodeReviewRepositoryPolicyReset    CodeReviewRepositoryPolicyChangeKind = "reset"
	CodeReviewRepositoryPolicyOrgEdit  CodeReviewRepositoryPolicyChangeKind = "organization_update"
)

func (k CodeReviewRepositoryPolicyChangeKind) Validate() error {
	switch k {
	case CodeReviewRepositoryPolicyEditKind, CodeReviewRepositoryPolicyRestore, CodeReviewRepositoryPolicyReset, CodeReviewRepositoryPolicyOrgEdit:
		return nil
	default:
		return fmt.Errorf("invalid repository policy change kind %q", k)
	}
}

type codeReviewAgentChoice struct {
	AgentType       AgentType       `json:"agent_type"`
	Model           *string         `json:"model"`
	ReasoningEffort ReasoningEffort `json:"reasoning_effort"`
}

func (c codeReviewAgentChoice) effectiveReasoningEffort() ReasoningEffort {
	if c.ReasoningEffort == "" {
		return ReasoningEffortHigh
	}
	return c.ReasoningEffort
}

type repositoryPolicySetting struct {
	get func(CodeReviewPolicyConfig) any
	set func(*CodeReviewPolicyConfig, json.RawMessage) error
}

func repositorySetting[T any](get func(CodeReviewPolicyConfig) T, set func(*CodeReviewPolicyConfig, T) error) repositoryPolicySetting {
	return repositoryPolicySetting{
		get: func(c CodeReviewPolicyConfig) any { return get(c) },
		set: func(c *CodeReviewPolicyConfig, raw json.RawMessage) error {
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return fmt.Errorf("a value is required")
			}
			if !utf8.Valid(raw) {
				return fmt.Errorf("policy values must contain valid UTF-8")
			}
			var v T
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&v); err != nil {
				return err
			}
			if err := decoder.Decode(new(any)); err != io.EOF {
				return fmt.Errorf("expected a single JSON value")
			}
			if bytes.Contains(raw, []byte(`\u`)) && policyJSONContainsUnpairedSurrogate(raw) {
				return fmt.Errorf("policy values must not contain unpaired Unicode surrogate escapes")
			}
			if bytes.Contains(raw, []byte(`\u0000`)) {
				// A typed decode can hide an earlier value when object members
				// repeat. Check the original strings before retaining raw JSONB.
				tokens := json.NewDecoder(bytes.NewReader(raw))
				tokens.UseNumber()
				for {
					token, err := tokens.Token()
					if err == io.EOF {
						break
					}
					if err != nil {
						return err
					}
					if value, ok := token.(string); ok && strings.ContainsRune(value, 0) {
						return fmt.Errorf("policy values must not contain NUL characters")
					}
				}
			}
			return set(c, v)
		},
	}
}

// raw has already passed JSON syntax validation. Go's JSON decoder accepts
// unpaired surrogates by substituting U+FFFD, which hides an invalid JSONB input.
func policyJSONContainsUnpairedSurrogate(raw []byte) bool {
	needLow := false
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			if needLow {
				return true
			}
			continue
		}
		i++
		if raw[i] != 'u' {
			if needLow {
				return true
			}
			continue
		}
		// Surrogates are U+D800 through U+DFFF. The last two hex digits
		// don't affect whether an escape is high or low.
		first, second := raw[i+1]|0x20, raw[i+2]|0x20
		isLow := first == 'd' && second >= 'c' && second <= 'f'
		if needLow != isLow {
			return true
		}
		needLow = first == 'd' && (second == '8' || second == '9' || second == 'a' || second == 'b')
		i += 4
	}
	return needLow
}

func repositoryField[T any](field func(*CodeReviewPolicyConfig) *T) repositoryPolicySetting {
	return repositorySetting(
		func(c CodeReviewPolicyConfig) T { return *field(&c) },
		func(c *CodeReviewPolicyConfig, value T) error { *field(c) = value; return nil },
	)
}

func repositoryStringList(field func(*CodeReviewPolicyConfig) *[]string) repositoryPolicySetting {
	return repositorySetting(
		func(c CodeReviewPolicyConfig) []*string {
			values := *field(&c)
			items := make([]*string, len(values))
			for i := range values {
				items[i] = &values[i]
			}
			return items
		},
		func(c *CodeReviewPolicyConfig, values []*string) error {
			settings := make([]string, len(values))
			for i, value := range values {
				if value == nil || strings.ContainsRune(*value, 0) {
					return fmt.Errorf("list entries must be strings without null characters")
				}
				settings[i] = *value
			}
			*field(c) = settings
			return nil
		},
	)
}

var repositoryPolicySettings = map[string]repositoryPolicySetting{
	"agent_roster.reviewer_candidates": repositorySetting(repositoryReviewerCandidates, setRepositoryReviewerCandidates),
	"agent_roster.orchestrator_choice": repositorySetting(
		func(c CodeReviewPolicyConfig) codeReviewAgentChoice {
			return codeReviewAgentChoice{c.AgentRoster.Orchestrator, c.AgentRoster.OrchestratorModel, c.AgentRoster.ReasoningEffort}
		},
		func(c *CodeReviewPolicyConfig, choice codeReviewAgentChoice) error {
			if choice.Model != nil && strings.TrimSpace(*choice.Model) == "" {
				return fmt.Errorf("orchestrator model must be non-empty or null")
			}
			c.AgentRoster.Orchestrator = choice.AgentType
			c.AgentRoster.OrchestratorModel = choice.Model
			c.AgentRoster.ReasoningEffort = choice.effectiveReasoningEffort()
			return nil
		},
	),
	"enabled":                   repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.Enabled }),
	"approval_mode":             repositoryField(func(c *CodeReviewPolicyConfig) *CodeReviewApprovalMode { return &c.ApprovalMode }),
	"review_instructions":       repositoryField(func(c *CodeReviewPolicyConfig) *string { return &c.ReviewInstructions }),
	"automated_approval_policy": repositoryField(func(c *CodeReviewPolicyConfig) *string { return &c.AutomatedApprovalPolicy }),
	"inline_comment_limit":      repositoryField(func(c *CodeReviewPolicyConfig) *int { return &c.InlineCommentLimit }),
	"description_policy.requirements": repositoryField(func(c *CodeReviewPolicyConfig) *[]CodeReviewDescriptionRequirement {
		return &c.DescriptionPolicy.Requirements
	}),
	"risk_policy.max_files_changed":                   repositoryField(func(c *CodeReviewPolicyConfig) *int { return &c.RiskPolicy.MaxFilesChanged }),
	"risk_policy.max_additions":                       repositoryField(func(c *CodeReviewPolicyConfig) *int { return &c.RiskPolicy.MaxAdditions }),
	"risk_policy.max_deletions":                       repositoryField(func(c *CodeReviewPolicyConfig) *int { return &c.RiskPolicy.MaxDeletions }),
	"risk_policy.semantic_dedupe_cooldown_seconds":    repositoryField(func(c *CodeReviewPolicyConfig) *int { return &c.RiskPolicy.SemanticDedupeCooldownSeconds }),
	"risk_policy.stop_after_deterministic_failure":    repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.RiskPolicy.StopAfterDeterministicFailure }),
	"risk_policy.require_passing_checks":              repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.RiskPolicy.RequirePassingChecks }),
	"risk_policy.exclude_sensitive_paths":             repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.RiskPolicy.ExcludeSensitivePaths }),
	"risk_policy.require_up_to_date":                  repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.RiskPolicy.RequireUpToDate }),
	"risk_policy.allow_forks":                         repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.RiskPolicy.AllowForks }),
	"risk_policy.allow_size_limit_override":           repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.RiskPolicy.AllowSizeLimitOverride }),
	"risk_policy.sensitive_paths":                     repositoryStringList(func(c *CodeReviewPolicyConfig) *[]string { return &c.RiskPolicy.SensitivePaths }),
	"risk_policy.allowed_path_patterns":               repositoryStringList(func(c *CodeReviewPolicyConfig) *[]string { return &c.RiskPolicy.AllowedPathPatterns }),
	"risk_policy.blocked_path_patterns":               repositoryStringList(func(c *CodeReviewPolicyConfig) *[]string { return &c.RiskPolicy.BlockedPathPatterns }),
	"risk_policy.eligible_authors":                    repositoryStringList(func(c *CodeReviewPolicyConfig) *[]string { return &c.RiskPolicy.EligibleAuthors }),
	"risk_policy.eligible_author_teams":               repositoryStringList(func(c *CodeReviewPolicyConfig) *[]string { return &c.RiskPolicy.EligibleAuthorTeams }),
	"risk_policy.required_checks":                     repositoryStringList(func(c *CodeReviewPolicyConfig) *[]string { return &c.RiskPolicy.RequiredChecks }),
	"agent_roster.reviewer_count":                     repositoryField(func(c *CodeReviewPolicyConfig) *int { return &c.AgentRoster.ReviewerCount }),
	"agent_roster.disagreement_blocks":                repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.AgentRoster.DisagreementBlocks }),
	"agent_roster.require_reviewer_quorum":            repositoryField(func(c *CodeReviewPolicyConfig) *int { return &c.AgentRoster.RequireReviewerQuorum }),
	"agent_roster.timeout_seconds":                    repositoryField(func(c *CodeReviewPolicyConfig) *int { return &c.AgentRoster.TimeoutSeconds }),
	"continuation_policy.enabled":                     repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.ContinuationPolicy.Enabled }),
	"continuation_policy.automatic_evidence_rechecks": repositoryField(func(c *CodeReviewPolicyConfig) *bool { return &c.ContinuationPolicy.AutomaticEvidenceRechecks }),
	"scheduling_policy.automatic_re_review": repositorySetting(
		func(c CodeReviewPolicyConfig) bool { return *c.SchedulingPolicy.AutomaticReReview },
		func(c *CodeReviewPolicyConfig, value bool) error {
			c.SchedulingPolicy.AutomaticReReview = &value
			return nil
		},
	),
	"scheduling_policy.quiet_period_seconds": repositorySetting(
		func(c CodeReviewPolicyConfig) int { return *c.SchedulingPolicy.QuietPeriodSeconds },
		func(c *CodeReviewPolicyConfig, value int) error {
			c.SchedulingPolicy.QuietPeriodSeconds = &value
			return nil
		},
	),
	"scheduling_policy.minimum_interval_seconds": repositorySetting(
		func(c CodeReviewPolicyConfig) int { return *c.SchedulingPolicy.MinimumIntervalSeconds },
		func(c *CodeReviewPolicyConfig, value int) error {
			c.SchedulingPolicy.MinimumIntervalSeconds = &value
			return nil
		},
	),
}

func repositoryReviewerCandidates(c CodeReviewPolicyConfig) []codeReviewAgentChoice {
	roster := c.AgentRoster
	candidates := make([]codeReviewAgentChoice, len(roster.Reviewers))
	for i, agentType := range roster.Reviewers {
		candidates[i] = codeReviewAgentChoice{AgentType: agentType, ReasoningEffort: roster.ReviewerReasoningEffort(i)}
		if i < len(roster.ReviewerModels) {
			candidates[i].Model = &roster.ReviewerModels[i]
		}
	}
	return candidates
}

func setRepositoryReviewerCandidates(c *CodeReviewPolicyConfig, choices []codeReviewAgentChoice) error {
	var models []string
	roster := &c.AgentRoster
	roster.Reviewers = make([]AgentType, len(choices))
	roster.ReviewerReasoningEfforts = make([]ReasoningEffort, len(choices))
	for i, choice := range choices {
		roster.Reviewers[i] = choice.AgentType
		roster.ReviewerReasoningEfforts[i] = choice.effectiveReasoningEffort()
		if choice.Model != nil {
			models = append(models, *choice.Model)
		}
	}
	if len(models) != 0 && len(models) != len(choices) {
		return fmt.Errorf("reviewer candidates must all specify a model or all use null")
	}
	roster.ReviewerModels = models
	return nil
}

// CompleteCodeReviewRepositoryPolicyConfig fills historically optional policy
// values before comparing or editing repository policy settings.
func CompleteCodeReviewRepositoryPolicyConfig(c CodeReviewPolicyConfig) CodeReviewPolicyConfig {
	scheduling := c.SchedulingPolicy.Effective()
	c.SchedulingPolicy = &CodeReviewSchedulingPolicy{
		AutomaticReReview:      &scheduling.AutomaticReReview,
		QuietPeriodSeconds:     &scheduling.QuietPeriodSeconds,
		MinimumIntervalSeconds: &scheduling.MinimumIntervalSeconds,
	}
	continuation := c.ContinuationPolicy.Effective()
	c.ContinuationPolicy = &continuation
	c.AgentRoster.ReviewerCount = c.AgentRoster.EffectiveReviewerCount()
	efforts := make([]ReasoningEffort, len(c.AgentRoster.Reviewers))
	for i := range efforts {
		efforts[i] = c.AgentRoster.ReviewerReasoningEffort(i)
	}
	c.AgentRoster.ReviewerReasoningEfforts = efforts
	c.RiskPolicy.completeRepositorySnapshot = true
	for _, list := range []*[]string{
		&c.RiskPolicy.SensitivePaths, &c.RiskPolicy.AllowedPathPatterns, &c.RiskPolicy.BlockedPathPatterns,
		&c.RiskPolicy.EligibleAuthors, &c.RiskPolicy.EligibleAuthorTeams, &c.RiskPolicy.RequiredChecks,
	} {
		if *list == nil {
			*list = []string{}
		}
	}
	return c
}

// CodeReviewRepositoryPolicyValues returns canonical values for history diffs.
func CodeReviewRepositoryPolicyValues(config CodeReviewPolicyConfig) (map[string]json.RawMessage, error) {
	config = CompleteCodeReviewRepositoryPolicyConfig(config)
	values := make(map[string]json.RawMessage, len(repositoryPolicySettings))
	for key, setting := range repositoryPolicySettings {
		value := setting.get(config)
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("encode repository policy field %s: %w", key, err)
		}
		values[key] = raw
	}
	return values, nil
}

func ComposeCodeReviewRepositoryPolicy(orgConfig CodeReviewPolicyConfig, overrides map[string]json.RawMessage) (CodeReviewPolicyConfig, error) {
	return composeCodeReviewRepositoryPolicy(orgConfig, overrides, CodeReviewPolicyConfig.Validate)
}

// ComposeCodeReviewRepositoryPolicyForOrganizationEdit reports every
// independently invalid setting to the administrator editing the parent.
func ComposeCodeReviewRepositoryPolicyForOrganizationEdit(orgConfig CodeReviewPolicyConfig, overrides map[string]json.RawMessage) (CodeReviewPolicyConfig, error) {
	return composeCodeReviewRepositoryPolicy(orgConfig, overrides, func(config CodeReviewPolicyConfig) error {
		var issues []error
		seen := make(map[string]bool)
		config.validateFields(func(err error) bool {
			var validation *CodeReviewPolicyValidationError
			if errors.As(err, &validation) {
				field := validation.Field
				if validation.path != "" {
					field = validation.path
					err = codeReviewPolicyFieldError(field, validation.Message)
				}
				if seen[field] {
					return true
				}
				seen[field] = true
			}
			issues = append(issues, err)
			return true
		})
		return errors.Join(issues...)
	})
}

func composeCodeReviewRepositoryPolicy(orgConfig CodeReviewPolicyConfig, overrides map[string]json.RawMessage, validate func(CodeReviewPolicyConfig) error) (CodeReviewPolicyConfig, error) {
	config := CompleteCodeReviewRepositoryPolicyConfig(orgConfig)
	for _, key := range slices.Sorted(maps.Keys(overrides)) {
		setting, ok := repositoryPolicySettings[key]
		if !ok {
			return CodeReviewPolicyConfig{}, codeReviewPolicyFieldError(key, "unknown repository policy field")
		}
		if err := setting.set(&config, overrides[key]); err != nil {
			return CodeReviewPolicyConfig{}, codeReviewPolicyFieldError(key, err.Error())
		}
	}
	if len(config.DescriptionPolicy.Requirements) == 0 {
		return CodeReviewPolicyConfig{}, codeReviewPolicyFieldError("description_policy.requirements", "at least one description requirement is required")
	}
	if _, pinned := overrides["agent_roster.reviewer_count"]; pinned && config.AgentRoster.ReviewerCount == 0 {
		return CodeReviewPolicyConfig{}, codeReviewPolicyFieldError("agent_roster.reviewer_count", "reviewer count must be positive")
	}
	if err := validate(config); err != nil {
		var validation *CodeReviewPolicyValidationError
		if errors.As(err, &validation) && validation.path != "" {
			return CodeReviewPolicyConfig{}, codeReviewPolicyFieldError(validation.path, validation.Message)
		}
		return CodeReviewPolicyConfig{}, err
	}
	config.completeRepositorySnapshot = true
	return config, nil
}

func IsCodeReviewRepositoryPolicyKey(key string) bool {
	_, ok := repositoryPolicySettings[key]
	return ok
}
