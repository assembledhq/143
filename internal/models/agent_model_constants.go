package models

import (
	"fmt"
	"sort"
	"strings"
)

// Amp uses agent "modes" (not models) to select model + system prompt + tools.
// Values map directly to amp's --mode flag.
const (
	AmpModeSmart = "smart"
	AmpModeDeep  = "deep"
	AmpModeLarge = "large"
	AmpModeRush  = "rush"
)

var AvailableAmpModes = []string{AmpModeSmart, AmpModeDeep, AmpModeLarge, AmpModeRush}

// Pi accepts provider/model patterns. Curated short list; users with niche needs
// can override per-session via PI_MODEL_CUSTOM in agent_config. Opus 4.8 is
// listed first because it's the current top model and doubles as the hardcoded
// default in piStreamingConfig.BuildCmd when no PI_MODEL is set.
const (
	PiModelClaudeOpus48   = "anthropic/claude-opus-4-8"
	PiModelClaudeOpus47   = "anthropic/claude-opus-4-7"
	PiModelClaudeSonnet46 = "anthropic/claude-sonnet-4-6"
	PiModelClaudeHaiku45  = "anthropic/claude-haiku-4-5"
	PiModelGPT54          = "openai/gpt-5.4"
	PiModelGemini25Pro    = "google/gemini-2.5-pro"
)

var AvailablePiModels = []string{
	PiModelClaudeOpus48,
	PiModelClaudeOpus47,
	PiModelClaudeSonnet46,
	PiModelClaudeHaiku45,
	PiModelGPT54,
	PiModelGemini25Pro,
}

const (
	ClaudeCodeModelFable52  = "claude-fable-5-2"
	ClaudeCodeModelFable51  = "claude-fable-5-1"
	ClaudeCodeModelFable5   = "claude-fable-5"
	ClaudeCodeModelOpus55   = "claude-opus-5-5"
	ClaudeCodeModelOpus5    = "claude-opus-5"
	ClaudeCodeModelOpus48   = "claude-opus-4-8"
	ClaudeCodeModelOpus47   = "claude-opus-4-7"
	ClaudeCodeModelOpus46   = "claude-opus-4-6"
	ClaudeCodeModelSonnet55 = "claude-sonnet-5-5"
	ClaudeCodeModelSonnet46 = "claude-sonnet-4-6"
	ClaudeCodeModelSonnet45 = "claude-sonnet-4-5"
	ClaudeCodeModelHaiku55  = "claude-haiku-5-5"
	ClaudeCodeModelHaiku45  = "claude-haiku-4-5"
)

const DefaultClaudeCodeModel = ClaudeCodeModelOpus5

// AvailableClaudeCodeModels accepts explicit IDs for API and subscription auth;
// actual access depends on the credential, provider, region and CLI version.
var AvailableClaudeCodeModels = []string{ClaudeCodeModelFable52, ClaudeCodeModelFable51, ClaudeCodeModelFable5, ClaudeCodeModelOpus55, ClaudeCodeModelOpus5, ClaudeCodeModelOpus48, ClaudeCodeModelOpus47, ClaudeCodeModelOpus46, ClaudeCodeModelSonnet55, ClaudeCodeModelSonnet46, ClaudeCodeModelSonnet45, ClaudeCodeModelHaiku55, ClaudeCodeModelHaiku45}

const (
	CodexModelGPT62Astra      = "gpt-6.2-astra"
	CodexModelGPT62AstraFast  = "gpt-6.2-astra-fast"
	CodexModelGPT62Sol        = "gpt-6.2-sol"
	CodexModelGPT62SolFast    = "gpt-6.2-sol-fast"
	CodexModelGPT6Astra       = "gpt-6-astra"
	CodexModelGPT61Sol        = "gpt-6.1-sol"
	CodexModelGPT61SolFast    = "gpt-6.1-sol-fast"
	CodexModelGPT61Terra      = "gpt-6.1-terra"
	CodexModelGPT61TerraFast  = "gpt-6.1-terra-fast"
	CodexModelGPT6Sol         = "gpt-6-sol"
	CodexModelGPT6Luna        = "gpt-6-luna"
	CodexModelGPT56Sol        = "gpt-5.6-sol"
	CodexModelGPT56SolFast    = "gpt-5.6-sol-fast"
	CodexModelGPT56Terra      = "gpt-5.6-terra"
	CodexModelGPT56TerraFast  = "gpt-5.6-terra-fast"
	CodexModelGPT56Luna       = "gpt-5.6-luna"
	CodexModelGPT56LunaFast   = "gpt-5.6-luna-fast"
	CodexModelGPT55           = "gpt-5.5"
	CodexModelGPT55Fast       = "gpt-5.5-fast"
	CodexModelGPT54           = "gpt-5.4"
	CodexModelGPT54Fast       = "gpt-5.4-fast"
	CodexModelGPT54Mini       = "gpt-5.4-mini"
	CodexModelGPT53Codex      = "gpt-5.3-codex"
	CodexModelGPT52Codex      = "gpt-5.2-codex"
	CodexModelGPT5Codex       = "gpt-5-codex"
	CodexModelGPT53CodexSpark = "gpt-5.3-codex-spark"
)

const DefaultCodexModel = CodexModelGPT56Sol

// AvailableCodexModels retains historical IDs so saved settings validate and route to Codex.
// GPT-5.5 and GPT-5.4/mini retired with ChatGPT sign-in but remain API models;
// Spark retired entirely. This shared list does not establish account access.
// See https://learn.chatgpt.com/docs/models for current auth-specific availability.
var AvailableCodexModels = []string{
	CodexModelGPT6Astra,
	CodexModelGPT62Astra,
	CodexModelGPT62AstraFast,
	CodexModelGPT62Sol,
	CodexModelGPT62SolFast,
	CodexModelGPT61Sol,
	CodexModelGPT61SolFast,
	CodexModelGPT61Terra,
	CodexModelGPT61TerraFast,
	CodexModelGPT6Sol,
	CodexModelGPT6Luna,
	CodexModelGPT56Sol,
	CodexModelGPT56SolFast,
	CodexModelGPT56Terra,
	CodexModelGPT56TerraFast,
	CodexModelGPT56Luna,
	CodexModelGPT56LunaFast,
	CodexModelGPT55,
	CodexModelGPT55Fast,
	CodexModelGPT54,
	CodexModelGPT54Fast,
	CodexModelGPT54Mini,
	CodexModelGPT53Codex,
	CodexModelGPT52Codex,
	CodexModelGPT5Codex,
	CodexModelGPT53CodexSpark,
}

// DefaultCodingAgentModelDefaults and DefaultCodingAgentReasoningDefaults are
// the organization-level coding-agent defaults applied to sessions when neither
// the request, the member, nor the org picked something else. They are the one
// source of truth: ParseOrgSettings back-fills absent org settings from them,
// DefaultNewOrganizationSettings seeds new orgs from them, and the frontend
// mirrors them in src/lib/org-coding-agent-defaults.ts so the admin UI shows the
// value that will actually run. Only agents with a curated model list belong
// here — amp/pi/opencode have no platform-wide default.
var DefaultCodingAgentModelDefaults = map[AgentType]string{
	AgentTypeCodex:      DefaultCodexModel,
	AgentTypeClaudeCode: DefaultClaudeCodeModel,
}

var DefaultCodingAgentReasoningDefaults = map[AgentType]ReasoningEffort{
	AgentTypeCodex:      ReasoningEffortHigh,
	AgentTypeClaudeCode: ReasoningEffortMax,
}

const (
	OpenCodeModelGPT54Mini                 = "openai/gpt-5.4-mini"
	OpenCodeModelGPT53CodexSpark           = "openai/gpt-5.3-codex-spark"
	OpenCodeModelClaudeHaiku45             = "anthropic/claude-haiku-4-5"
	OpenCodeModelGemini35Flash             = "opencode/gemini-3.5-flash"
	OpenCodeModelOpenRouterGemini35Flash   = "openrouter/google/gemini-3.5-flash"
	OpenCodeModelGemini3Flash              = "google/gemini-3-flash"
	OpenCodeModelMiniMaxM27                = "opencode/minimax-m2.7"
	OpenCodeModelOpenRouterMiniMaxM27      = "openrouter/minimax/minimax-m2.7"
	OpenCodeModelMiniMaxM25                = "opencode/minimax-m2.5"
	OpenCodeModelOpenRouterMiniMaxM25      = "openrouter/minimax/minimax-m2.5"
	OpenCodeModelDeepSeekV4Flash           = "opencode/deepseek-v4-flash"
	OpenCodeModelOpenRouterDeepSeekV4Flash = "openrouter/deepseek/deepseek-v4-flash"
	OpenCodeModelDeepSeekV4Pro             = "opencode/deepseek-v4-pro"
	OpenCodeModelOpenRouterDeepSeekV4Pro   = "openrouter/deepseek/deepseek-v4-pro"
	OpenCodeModelGLM52                     = "opencode/glm-5.2"
	OpenCodeModelOpenRouterGLM52           = "openrouter/z-ai/glm-5.2"
	OpenCodeModelGLM51                     = "opencode/glm-5.1"
	OpenCodeModelOpenRouterGLM51           = "openrouter/z-ai/glm-5.1"
	OpenCodeModelKimiK25                   = "opencode/kimi-k2.5"
	OpenCodeModelOpenRouterKimiK25         = "openrouter/moonshotai/kimi-k2.5"
	OpenCodeModelGPT54                     = "openai/gpt-5.4"
	OpenCodeModelClaudeSonnet46            = "anthropic/claude-sonnet-4-6"
	OpenCodeModelGemini31Pro               = "opencode/gemini-3.1-pro"
	OpenCodeModelOpenRouterGemini31Pro     = "openrouter/google/gemini-3.1-pro-preview"
	OpenCodeModelKimiK26                   = "opencode/kimi-k2.6"
	OpenCodeModelOpenRouterKimiK26         = "openrouter/moonshotai/kimi-k2.6"
	OpenCodeModelGPT52                     = "opencode/gpt-5.2"
	OpenCodeModelOpenRouterGPT52           = "openrouter/openai/gpt-5.2"
	OpenCodeModelGPT55                     = "opencode/gpt-5.5"
	OpenCodeModelOpenRouterGPT55           = "openrouter/openai/gpt-5.5"
	OpenCodeModelGPT55Pro                  = "opencode/gpt-5.5-pro"
	OpenCodeModelOpenRouterGPT55Pro        = "openrouter/openai/gpt-5.5-pro"
	OpenCodeModelClaudeOpus48              = "anthropic/claude-opus-4-8"
	OpenCodeModelClaudeOpus47              = "anthropic/claude-opus-4-7"
	OpenCodeModelClaudeOpus46              = "anthropic/claude-opus-4-6"
)

var AvailableOpenCodeModels = []string{
	OpenCodeModelGLM52,
	OpenCodeModelOpenRouterGLM52,
	OpenCodeModelGLM51,
	OpenCodeModelOpenRouterGLM51,
	OpenCodeModelGPT55Pro,
	OpenCodeModelOpenRouterGPT55Pro,
	OpenCodeModelGPT55,
	OpenCodeModelOpenRouterGPT55,
	OpenCodeModelGPT54,
	OpenCodeModelGPT54Mini,
	OpenCodeModelGPT53CodexSpark,
	OpenCodeModelGPT52,
	OpenCodeModelOpenRouterGPT52,
	OpenCodeModelClaudeOpus48,
	OpenCodeModelClaudeOpus47,
	OpenCodeModelClaudeOpus46,
	OpenCodeModelClaudeSonnet46,
	OpenCodeModelClaudeHaiku45,
	OpenCodeModelGemini35Flash,
	OpenCodeModelOpenRouterGemini35Flash,
	OpenCodeModelGemini31Pro,
	OpenCodeModelOpenRouterGemini31Pro,
	OpenCodeModelGemini3Flash,
	OpenCodeModelMiniMaxM27,
	OpenCodeModelOpenRouterMiniMaxM27,
	OpenCodeModelMiniMaxM25,
	OpenCodeModelOpenRouterMiniMaxM25,
	OpenCodeModelDeepSeekV4Flash,
	OpenCodeModelOpenRouterDeepSeekV4Flash,
	OpenCodeModelDeepSeekV4Pro,
	OpenCodeModelOpenRouterDeepSeekV4Pro,
	OpenCodeModelKimiK26,
	OpenCodeModelOpenRouterKimiK26,
	OpenCodeModelKimiK25,
	OpenCodeModelOpenRouterKimiK25,
}

// CodexRuntimeSpec is the resolved execution spec for a Codex model alias.
type CodexRuntimeSpec struct {
	// Model is the base model ID that Codex CLI accepts.
	Model string
	// PriorityTier indicates whether the priority service tier should be requested.
	PriorityTier bool
}

// CodexRuntimeModel translates 143's selectable fast aliases into the base
// model ID Codex CLI accepts plus a priority-service-tier flag.
func CodexRuntimeModel(model string) CodexRuntimeSpec {
	switch model {
	case CodexModelGPT62AstraFast:
		return CodexRuntimeSpec{Model: CodexModelGPT62Astra, PriorityTier: true}
	case CodexModelGPT62SolFast:
		return CodexRuntimeSpec{Model: CodexModelGPT62Sol, PriorityTier: true}
	case CodexModelGPT61SolFast:
		return CodexRuntimeSpec{Model: CodexModelGPT61Sol, PriorityTier: true}
	case CodexModelGPT61TerraFast:
		return CodexRuntimeSpec{Model: CodexModelGPT61Terra, PriorityTier: true}
	case CodexModelGPT56SolFast:
		return CodexRuntimeSpec{Model: CodexModelGPT56Sol, PriorityTier: true}
	case CodexModelGPT56TerraFast:
		return CodexRuntimeSpec{Model: CodexModelGPT56Terra, PriorityTier: true}
	case CodexModelGPT56LunaFast:
		return CodexRuntimeSpec{Model: CodexModelGPT56Luna, PriorityTier: true}
	case CodexModelGPT55Fast:
		return CodexRuntimeSpec{Model: CodexModelGPT55, PriorityTier: true}
	case CodexModelGPT54Fast:
		return CodexRuntimeSpec{Model: CodexModelGPT54, PriorityTier: true}
	default:
		return CodexRuntimeSpec{Model: model}
	}
}

// AgentTypeForModel returns the AgentType whose curated model list contains
// the given model. OpenCode's curated provider/model IDs are checked before
// Pi's flexible provider/model registry so explicit OpenCode options route to
// OpenCode; only after every curated list misses do we fall back to AgentTypePi
// for unknown "provider/model"-shaped strings. Returns an empty AgentType when
// no agent owns the model.
//
// Mirrors the frontend agentTypeForModel helper in lib/agents.ts so PM and
// session pickers route through the same agent-resolution rules.
func AgentTypeForModel(model string) AgentType {
	if model == "" {
		return ""
	}
	for _, m := range AvailableCodexModels {
		if m == model {
			return AgentTypeCodex
		}
	}
	for _, m := range AvailableClaudeCodeModels {
		if m == model {
			return AgentTypeClaudeCode
		}
	}
	for _, m := range AvailableAmpModes {
		if m == model {
			return AgentTypeAmp
		}
	}
	for _, m := range AvailableOpenCodeModels {
		if m == model {
			return AgentTypeOpenCode
		}
	}
	if IsKnownOpenCodePhysicalModel(model) {
		return AgentTypeOpenCode
	}
	// OpenCode logical model ids (e.g. "glm-5.2") route to OpenCode. Checked
	// after the curated physical lists so bare names a first-party agent owns
	// (e.g. "gpt-5.5" → Codex, "claude-fable-5" → Claude Code) keep their
	// existing owner; only ids no other agent claims fall through to here.
	if IsOpenCodeLogicalModel(model) {
		return AgentTypeOpenCode
	}
	for _, m := range AvailablePiModels {
		if m == model {
			return AgentTypePi
		}
	}
	if strings.Contains(model, "/") {
		return AgentTypePi
	}
	return ""
}

func IsSupportedClaudeCodeModel(model string) bool {
	for _, supportedModel := range AvailableClaudeCodeModels {
		if model == supportedModel {
			return true
		}
	}
	return false
}

func IsSupportedCodexModel(model string) bool {
	for _, supportedModel := range AvailableCodexModels {
		if model == supportedModel {
			return true
		}
	}
	return false
}

func IsSupportedAmpMode(mode string) bool {
	for _, supported := range AvailableAmpModes {
		if mode == supported {
			return true
		}
	}
	return false
}

// IsSupportedPiModel reports whether a model is in the curated AvailablePiModels
// list. It is strict — use it to drive UI dropdowns and to validate settings
// writes. Pi itself accepts many more "provider/model" patterns; the permissive
// paths live at the call sites (ValidateSettingsModels skips this check when
// PI_MODEL_CUSTOM is set; ValidateModelForAgentType accepts any value matching
// the "provider/model" shape for per-session overrides).
func IsSupportedPiModel(model string) bool {
	for _, supportedModel := range AvailablePiModels {
		if model == supportedModel {
			return true
		}
	}
	return false
}

func IsSupportedOpenCodeModel(model string) bool {
	if IsKnownOpenCodePhysicalModel(model) {
		return true
	}
	for _, supportedModel := range AvailableOpenCodeModels {
		if model == supportedModel {
			return true
		}
	}
	return false
}

// AllowedAgentConfigKeys lists the env-var keys that may be set in
// settings.agent_config[<agent>] for agents whose non-secret defaults are
// propagated directly into the sandbox env (Amp, Pi). Bounds the blast radius
// of an org admin smuggling arbitrary vars (PATH, LD_PRELOAD, NODE_OPTIONS,
// …) into the container by way of agent_config.
//
// Scoped to Amp, Pi, and OpenCode today — those are the only agent types whose
// agent_config the orchestrator injects (see applyAgentConfigOverrides).
// Other agents pull credentials from the encrypted credential store, so
// unknown agent_config keys for them are stored-but-ignored rather than
// security-relevant. Add an agent here when that changes.
var AllowedAgentConfigKeys = map[AgentType]map[string]struct{}{
	AgentTypeAmp: {
		"AMP_MODE": {},
	},
	AgentTypePi: {
		"PI_MODEL":        {},
		"PI_MODEL_CUSTOM": {},
	},
	AgentTypeOpenCode: {
		"OPENCODE_MODEL":        {},
		"OPENCODE_MODEL_CUSTOM": {},
	},
}

// sortedKeys returns the keys of a string-set in lexicographic order so the
// "allowed: [...]" hint in validation errors is stable across runs.
func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ValidateModelForAgentType checks whether the given model is valid for the given agent type.
func ValidateModelForAgentType(agentType AgentType, model string) error {
	switch agentType {
	case AgentTypeCodex:
		if !IsSupportedCodexModel(model) {
			return fmt.Errorf("model must be one of: %v", AvailableCodexModels)
		}
	case AgentTypeClaudeCode:
		if !IsSupportedClaudeCodeModel(model) {
			return fmt.Errorf("model must be one of: %v", AvailableClaudeCodeModels)
		}
	case AgentTypeAmp:
		if !IsSupportedAmpMode(model) {
			return fmt.Errorf("amp mode must be one of: %v", AvailableAmpModes)
		}
	case AgentTypePi:
		// Pi proxies to many providers and accepts arbitrary "provider/model"
		// patterns. The curated AvailablePiModels list drives UI dropdowns, but
		// callers (session/project creation) may pass any value matching the
		// "provider/model" shape — this mirrors the PI_MODEL_CUSTOM bypass in
		// ValidateSettingsModels while still catching obvious typos (e.g.
		// "claude-sonnet-4-6" missing its provider prefix).
		if model == "" {
			return fmt.Errorf("model must be non-empty for agent type %s", AgentTypePi)
		}
		if !strings.Contains(model, "/") {
			return fmt.Errorf("pi model %q must be in the form \"provider/model\" (e.g. %s)", model, PiModelClaudeOpus48)
		}
	case AgentTypeOpenCode:
		if model == "" {
			return fmt.Errorf("model must be non-empty for agent type %s", AgentTypeOpenCode)
		}
		// A logical model id (e.g. "glm-5.2") auto-routes at launch; a
		// "provider/model" id pins an explicit transport (curated or custom slug).
		if !IsOpenCodeLogicalModel(model) && !strings.Contains(model, "/") {
			return fmt.Errorf("opencode model %q must be a known model id (e.g. %s) or a \"provider/model\" override", model, DefaultOpenCodeModel)
		}
	default:
		return fmt.Errorf("unknown agent type: %s", agentType)
	}
	return nil
}

// ModelEnvVarForAgentType returns the environment variable name used to set the model
// for the given agent type.
func ModelEnvVarForAgentType(agentType AgentType) string {
	switch agentType {
	case AgentTypeCodex:
		return "OPENAI_MODEL"
	case AgentTypeClaudeCode:
		return "ANTHROPIC_MODEL"
	case AgentTypeAmp:
		return "AMP_MODE"
	case AgentTypePi:
		return "PI_MODEL"
	case AgentTypeOpenCode:
		return "OPENCODE_MODEL"
	default:
		return ""
	}
}

// ModelName is a user-facing model identifier (e.g., "claude-sonnet-4-5", "gpt-4o").
// The LLM registry maps these to provider-specific model IDs.
type ModelName string

// DefaultLLMModel is the server-side default when no LLM_MODEL env var or
// org setting is configured. Keep in sync with DEFAULT_LLM_MODEL in
// frontend/src/lib/model-constants.ts.
const DefaultLLMModel = "gpt-5.4-mini"

// AvailableLLMModels lists all models supported by the general-purpose LLM system.
// Keep in sync with frontend/src/lib/model-constants.ts (LLM_MODELS_BY_PROVIDER).
// Models are listed most-capable → least-capable within each provider family.
var AvailableLLMModels = []string{
	"claude-opus-4-8",
	"claude-opus-4-7",
	"claude-sonnet-4-6",
	"claude-haiku-4-5",
	"gpt-5.4",
	"gpt-5.4-mini",
	"gpt-5.4-nano",
	"gemini-3.1-pro",
	"gemini-3-flash",
	"gemini-2.5-pro",
	"gemini-2.5-flash",
	// OpenRouter-exclusive open-weight models. Listed here so the backend
	// validator accepts them as llm_model values even though no native provider
	// hosts them.
	"qwen3-235b-a22b",
	"qwen3-32b",
}

// LLMModelsByProvider returns general-purpose LLM models grouped by provider.
// This is the canonical source of truth; the frontend fetches this via the
// GET /api/v1/settings/llm-models endpoint.
func LLMModelsByProvider() map[string][]string {
	return map[string][]string{
		"anthropic": {"claude-opus-4-8", "claude-opus-4-7", "claude-sonnet-4-6", "claude-haiku-4-5"},
		"openai":    {"gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano"},
		"gemini":    {"gemini-3.1-pro", "gemini-3-flash", "gemini-2.5-pro", "gemini-2.5-flash"},
		"openrouter": {
			"claude-opus-4-8", "claude-opus-4-7", "claude-sonnet-4-6", "claude-haiku-4-5",
			"gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano",
			"gemini-3.1-pro", "gemini-3-flash", "gemini-2.5-pro", "gemini-2.5-flash",
			// OpenRouter-exclusive Qwen models.
			"qwen3-235b-a22b", "qwen3-32b",
		},
	}
}

func IsSupportedLLMModel(model string) bool {
	for _, m := range AvailableLLMModels {
		if model == m {
			return true
		}
	}
	return false
}

// PlatformDefaultAllowedLLMModels lists, per provider, the models that an org
// may select while leaning on 143's platform-default API key (the keys 143
// ships from .env). Models outside this list require the org to bring its
// own API key. The cap is a cost guard: 143 pays for calls made via the
// default key, so heavier models are gated behind "bring your own key."
//
// Providers absent from this map are not capped on platform default.
// Keep in sync with PLATFORM_DEFAULT_ALLOWED_MODELS in
// frontend/src/lib/model-constants.ts.
var PlatformDefaultAllowedLLMModels = map[string][]string{
	"openai": {"gpt-5.4-mini", "gpt-5.4-nano"},
}

// ValidateLLMModelAccess rejects the model when a configured platform-default
// provider can serve it but caps the platform tier.
//
// `orgConfigured` and `platformAvailable` are sets of provider names (e.g.
// "openai", "anthropic") indicating, respectively, which providers the org
// has its own credential for and which providers have a platform-default key.
//
// Today app-level LLM calls are served by platform clients built from server
// env, not per-org credentials. `orgConfigured` is therefore intentionally not
// an unlock path here; it remains in the signature to keep callers explicit
// about the state they may have loaded and to make a future runtime change a
// focused update.
//
// Returns nil if platform providers can serve the model under the access rules.
// Returns an error when the model is supported but no configured runtime key path
// can currently serve it.
func ValidateLLMModelAccess(model string, _ map[string]bool, platformAvailable map[string]bool) error {
	if model == "" {
		return nil
	}

	byProvider := LLMModelsByProvider()
	cappedProvider := ""
	for provider, available := range platformAvailable {
		if !available || !providerHostsLLMModel(byProvider, provider, model) {
			continue
		}
		if allowed, ok := PlatformDefaultAllowedLLMModels[provider]; ok {
			for _, m := range allowed {
				if m == model {
					return nil
				}
			}
			cappedProvider = provider
			continue
		}
		return nil
	}
	if cappedProvider != "" {
		return fmt.Errorf("model %q requires a platform provider that allows it — 143's default %s key is capped at lower-cost models", model, cappedProvider)
	}
	for provider, models := range byProvider {
		for _, availableModel := range models {
			if availableModel == model {
				return fmt.Errorf("model %q requires a configured %s key", model, provider)
			}
		}
	}
	return fmt.Errorf("model %q is not supported", model)
}

func providerHostsLLMModel(byProvider map[string][]string, provider, model string) bool {
	for _, m := range byProvider[provider] {
		if m == model {
			return true
		}
	}
	return false
}

func ValidateSettingsModels(settings OrgSettings) error {
	if settings.MaxConcurrentRuns != 0 && (settings.MaxConcurrentRuns < MinMaxConcurrentRuns || settings.MaxConcurrentRuns > MaxMaxConcurrentRuns) {
		return fmt.Errorf("max_concurrent_runs must be between %d and %d", MinMaxConcurrentRuns, MaxMaxConcurrentRuns)
	}
	if settings.PreviewMaxPreviewsPerUser != 0 && (settings.PreviewMaxPreviewsPerUser < MinPreviewMaxPreviewsPerUser || settings.PreviewMaxPreviewsPerUser > MaxPreviewMaxPreviewsPerUser) {
		return fmt.Errorf("preview_max_previews_per_user must be between %d and %d", MinPreviewMaxPreviewsPerUser, MaxPreviewMaxPreviewsPerUser)
	}
	if settings.SandboxLifecycle.CompletedSessionRetentionMinutes != 0 &&
		(settings.SandboxLifecycle.CompletedSessionRetentionMinutes < MinCompletedSessionRetentionMinutes ||
			settings.SandboxLifecycle.CompletedSessionRetentionMinutes > MaxCompletedSessionRetentionMinutes) {
		return fmt.Errorf("sandbox_lifecycle.completed_session_retention_minutes must be between %d and %d", MinCompletedSessionRetentionMinutes, MaxCompletedSessionRetentionMinutes)
	}
	if settings.SandboxLifecycle.IdlePreviewTTLMinutes != 0 &&
		(settings.SandboxLifecycle.IdlePreviewTTLMinutes < MinIdlePreviewTTLMinutes ||
			settings.SandboxLifecycle.IdlePreviewTTLMinutes > MaxIdlePreviewTTLMinutes) {
		return fmt.Errorf("sandbox_lifecycle.idle_preview_ttl_minutes must be between %d and %d", MinIdlePreviewTTLMinutes, MaxIdlePreviewTTLMinutes)
	}
	if err := settings.SandboxNetwork.Validate(); err != nil {
		return fmt.Errorf("sandbox_network.%w", err)
	}
	if err := settings.SandboxResources.AgentDefaultTier.Validate(); err != nil {
		return fmt.Errorf("sandbox_resources.agent_default_tier: %w", err)
	}
	if err := settings.SandboxResources.PreviewDefaultTier.Validate(); err != nil {
		return fmt.Errorf("sandbox_resources.preview_default_tier: %w", err)
	}
	if err := settings.SandboxResources.PreviewMaxTier.Validate(); err != nil {
		return fmt.Errorf("sandbox_resources.preview_max_tier: %w", err)
	}
	if settings.SandboxResources.PreviewMaxCPUMillis != 0 &&
		(settings.SandboxResources.PreviewMaxCPUMillis < MinPreviewMaxCPUMillis ||
			settings.SandboxResources.PreviewMaxCPUMillis > MaxPreviewMaxCPUMillis) {
		return fmt.Errorf("sandbox_resources.preview_max_cpu_millis must be between %d and %d", MinPreviewMaxCPUMillis, MaxPreviewMaxCPUMillis)
	}
	if settings.SandboxResources.PreviewMaxMemoryMiB != 0 &&
		(settings.SandboxResources.PreviewMaxMemoryMiB < MinPreviewMaxMemoryMiB ||
			settings.SandboxResources.PreviewMaxMemoryMiB > MaxPreviewMaxMemoryMiB) {
		return fmt.Errorf("sandbox_resources.preview_max_memory_mib must be between %d and %d", MinPreviewMaxMemoryMiB, MaxPreviewMaxMemoryMiB)
	}
	if settings.SandboxResources.PreviewMaxEphemeralDiskMiB != 0 &&
		(settings.SandboxResources.PreviewMaxEphemeralDiskMiB < MinPreviewMaxEphemeralDiskMiB ||
			settings.SandboxResources.PreviewMaxEphemeralDiskMiB > MaxPreviewMaxEphemeralDiskMiB) {
		return fmt.Errorf("sandbox_resources.preview_max_ephemeral_disk_mib must be between %d and %d", MinPreviewMaxEphemeralDiskMiB, MaxPreviewMaxEphemeralDiskMiB)
	}
	if settings.LLMModel != "" && !IsSupportedLLMModel(settings.LLMModel) {
		return fmt.Errorf("llm_model must be one of: %v", AvailableLLMModels)
	}
	if err := settings.LLMReasoningEffort.Validate(); err != nil {
		return err
	}
	// The agent key is validated before the empty-value skip: an empty value is a
	// legitimate "no default" opt-out, but the key it hangs off still has to name
	// a real agent so typos don't accumulate as dead settings.
	for agentType, model := range settings.CodingAgentModelDefaults {
		if err := agentType.Validate(); err != nil {
			return fmt.Errorf("coding_agent_model_defaults.%s: %w", agentType, err)
		}
		if model == "" {
			continue
		}
		if err := ValidateModelForAgentType(agentType, model); err != nil {
			return fmt.Errorf("coding_agent_model_defaults.%s: %w", agentType, err)
		}
	}
	for agentType, effort := range settings.CodingAgentReasoningDefaults {
		if err := agentType.Validate(); err != nil {
			return fmt.Errorf("coding_agent_reasoning_defaults.%s: %w", agentType, err)
		}
		if effort == "" {
			continue
		}
		if !agentType.SupportsReasoningEffortLevel(effort) {
			return fmt.Errorf("coding_agent_reasoning_defaults.%s: reasoning effort %q is not supported", agentType, effort)
		}
	}
	for agentTypeStr, envVars := range settings.AgentConfig {
		agentType := AgentType(agentTypeStr)
		if allowed, gated := AllowedAgentConfigKeys[agentType]; gated {
			for key := range envVars {
				if _, ok := allowed[key]; !ok {
					return fmt.Errorf("agent_config.%s.%s is not an allowed key (allowed: %v)", agentTypeStr, key, sortedKeys(allowed))
				}
			}
		}
		switch agentType {
		case AgentTypeCodex:
			model := envVars["OPENAI_MODEL"]
			if model != "" && !IsSupportedCodexModel(model) {
				return fmt.Errorf("agent_config.codex.OPENAI_MODEL must be one of: %v", AvailableCodexModels)
			}
		case AgentTypeClaudeCode:
			model := envVars["ANTHROPIC_MODEL"]
			if model != "" && !IsSupportedClaudeCodeModel(model) {
				return fmt.Errorf("agent_config.claude_code.ANTHROPIC_MODEL must be one of: %v", AvailableClaudeCodeModels)
			}
		case AgentTypeAmp:
			mode := envVars["AMP_MODE"]
			if mode != "" && !IsSupportedAmpMode(mode) {
				return fmt.Errorf("agent_config.amp.AMP_MODE must be one of: %v", AvailableAmpModes)
			}
		case AgentTypePi:
			// Skip enum validation when PI_MODEL_CUSTOM is set; user is opting into Pi's full model catalog.
			if envVars["PI_MODEL_CUSTOM"] != "" {
				continue
			}
			model := envVars["PI_MODEL"]
			if model != "" && !IsSupportedPiModel(model) {
				return fmt.Errorf("agent_config.pi.PI_MODEL must be one of: %v (or set PI_MODEL_CUSTOM)", AvailablePiModels)
			}
		case AgentTypeOpenCode:
			if custom := envVars["OPENCODE_MODEL_CUSTOM"]; custom != "" {
				if !strings.Contains(custom, "/") {
					return fmt.Errorf("agent_config.opencode.OPENCODE_MODEL_CUSTOM must be in the form \"provider/model\"")
				}
				continue
			}
			model := envVars["OPENCODE_MODEL"]
			// Accept a logical model id (auto-routed) or a curated physical id
			// (pinned transport); OPENCODE_MODEL_CUSTOM is the escape hatch for
			// uncurated "provider/model" slugs.
			if model != "" && !IsOpenCodeLogicalModel(model) && !IsSupportedOpenCodeModel(model) {
				return fmt.Errorf("agent_config.opencode.OPENCODE_MODEL must be a known model id (e.g. %s) or set OPENCODE_MODEL_CUSTOM", DefaultOpenCodeModel)
			}
		}
	}

	return nil
}
