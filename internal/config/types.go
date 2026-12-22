package config

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	DefaultListenHost = "127.0.0.1"
	DefaultListenPort = 24180
	CurrentSchemaVer  = 1
)

type Config struct {
	SchemaVersion int               `json:"schemaVersion"`
	Server        ServerConfig      `json:"server"`
	Providers     []ProviderConfig  `json:"providers"`
	Routing       RoutingConfig     `json:"routing"`
	Guardrails    GuardrailConfig   `json:"guardrails"`
	Antigravity   AntigravityConfig `json:"antigravity"`
	Update        UpdateConfig      `json:"update"`
	UpdatedAt     time.Time         `json:"updatedAt,omitempty"`
}

type ServerConfig struct {
	Host              string `json:"host"`
	Port              int    `json:"port"`
	ProxyURL          string `json:"proxyUrl,omitempty"`         // Optional outbound proxy URL (http, https, socks5, socks5h)
	AllowInsecureLAN  bool   `json:"allowInsecureLan,omitempty"` // Explicit opt-in for http:// LAN upstreams
	ReadTimeoutSec    int    `json:"readTimeoutSec"`
	WriteTimeoutSec   int    `json:"writeTimeoutSec"`
	UpstreamTimeout   int    `json:"upstreamTimeoutSec"`
	FastFailHeaderSec int    `json:"fastFailHeaderSec,omitempty"` // Shorter header timeout when fallback exists
	LogPrompts        bool   `json:"logPrompts"`                  // Always false by default for privacy
}

// KeyEntry represents one credential inside a provider's multi-key pool.
type KeyEntry struct {
	ID       string       `json:"id"`
	Label    string       `json:"label,omitempty"`
	APIKey   SecretString `json:"apiKey"`
	Enabled  bool         `json:"enabled"`
	Priority int          `json:"priority,omitempty"` // Lower runs first in fill-first strategy
}

// MarshalJSON redacts any password in ProxyURL so API responses never expose
// proxy credentials while preserving the readable proxy endpoint.
func (s ServerConfig) MarshalJSON() ([]byte, error) {
	type serverAlias ServerConfig
	out := serverAlias(s)
	out.ProxyURL = MaskProxyURL(s.ProxyURL)
	return json.Marshal(out)
}

type ProviderConfig struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Enabled         bool              `json:"enabled"`
	API             string            `json:"api"`                   // "anthropic-messages", "openai-compatible", or "openai-responses"
	BaseURL         string            `json:"baseUrl"`               // e.g., https://api.example.com
	AuthType        string            `json:"auth"`                  // "apiKey", "bearer", "none", or "chatgpt-oauth"
	APIKey          SecretString      `json:"apiKey"`                // Redacted on standard MarshalJSON
	Keys            []KeyEntry        `json:"keys,omitempty"`        // Optional multi-key pool for failover/rotation
	KeyStrategy     string            `json:"keyStrategy,omitempty"` // "fill-first" (default), "round-robin", "least-errors"
	DailyRequestCap int               `json:"dailyRequestCap,omitempty"`
	FastMode        bool              `json:"fastMode,omitempty"`
	AccountID       string            `json:"accountId,omitempty"` // Linked OAuth account ID (for chatgpt-oauth)
	CustomHeaders   map[string]string `json:"customHeaders,omitempty"`
	Source          string            `json:"source,omitempty"` // "manual", "local", or "chatgpt"
	Models          []ModelConfig     `json:"models"`
}

// EffectiveKeys returns enabled, non-empty credentials ordered by Priority.
// Falls back to the legacy single APIKey field when Keys is empty.
func (p ProviderConfig) EffectiveKeys() []KeyEntry {
	var out []KeyEntry
	for i, k := range p.Keys {
		if !k.Enabled || k.APIKey.IsEmpty() {
			continue
		}
		kc := k
		if strings.TrimSpace(kc.ID) == "" {
			kc.ID = fmt.Sprintf("key-%d", i+1)
		}
		if kc.Label == "" {
			kc.Label = kc.ID
		}
		out = append(out, kc)
	}
	if len(out) > 1 {
		sort.SliceStable(out, func(i, j int) bool {
			pi, pj := out[i].Priority, out[j].Priority
			if pi <= 0 {
				pi = 1000
			}
			if pj <= 0 {
				pj = 1000
			}
			return pi < pj
		})
	}
	if len(out) == 0 && !p.APIKey.IsEmpty() {
		return []KeyEntry{{
			ID:       "default",
			Label:    "Primary",
			APIKey:   p.APIKey,
			Enabled:  true,
			Priority: 1,
		}}
	}
	return out
}

// MarshalJSON redacts CustomHeaders values alongside SecretString APIKey so
// public API/JSON responses never disclose bearer tokens or custom auth headers.
func (p ProviderConfig) MarshalJSON() ([]byte, error) {
	type providerAlias ProviderConfig
	out := providerAlias(p)
	if len(p.CustomHeaders) > 0 {
		masked := make(map[string]string, len(p.CustomHeaders))
		for k, v := range p.CustomHeaders {
			if strings.TrimSpace(v) != "" {
				masked[k] = NewSecret(v).Masked()
			} else {
				masked[k] = v
			}
		}
		out.CustomHeaders = masked
	}
	return json.Marshal(out)
}

// NormalizeAPIType maps common provider API dialect aliases to the canonical
// values accepted by ValidateConfig ("anthropic-messages", "openai-compatible", or "openai-responses").
func NormalizeAPIType(api string) string {
	switch strings.ToLower(strings.TrimSpace(api)) {
	case "", "anthropic", "anthropic-messages":
		return "anthropic-messages"
	case "openai", "openai-compatible", "openai-completions", "chat-completions":
		return "openai-compatible"
	case "openai-responses", "responses":
		return "openai-responses"
	case "kiro", "kiro-subscription", "codewhisperer":
		return "kiro"
	default:
		return strings.TrimSpace(api)
	}
}

type ThinkingConfig struct {
	Mode         string   `json:"mode"`         // "anthropic-adaptive", "enabled", "off"
	Efforts      []string `json:"efforts"`      // e.g., ["minimal","low","medium","high","xhigh","max"]
	DefaultLevel string   `json:"defaultLevel"` // e.g., "high"
	BudgetTokens int      `json:"budgetTokens,omitempty"`
}

type ModelPricingConfig struct {
	InputPerM       float64 `json:"inputPerM"`
	OutputPerM      float64 `json:"outputPerM"`
	CacheReadPerM   float64 `json:"cacheReadPerM"`
	CacheCreatePerM float64 `json:"cacheCreatePerM,omitempty"`
}

type ModelConfig struct {
	ID                string              `json:"id"`    // Upstream model ID, e.g., "MiniMax-M3.1-Flash"
	Alias             string              `json:"alias"` // Short alias exposed to Antigravity, e.g., "minimax-m3.1-flash"
	Name              string              `json:"name"`  // Human-readable name
	Enabled           bool                `json:"enabled"`
	Hidden            bool                `json:"hidden,omitempty"` // Keep routable (fallbackOrder/tierMap/subagentRoutes) but omit from the Antigravity catalog and settings.json
	Inputs            []string            `json:"inputs"`           // ["text"], ["text","image","video"]
	Reasoning         bool                `json:"reasoning"`
	Thinking          ThinkingConfig      `json:"thinking"`
	ContextWindow     int                 `json:"contextWindow"`
	MaxTokens         int                 `json:"maxTokens"`
	DefaultMaxOut     int                 `json:"defaultMaxOut"` // Safe default max_tokens when client omits it
	SupportsTools     bool                `json:"supportsTools"`
	Roles             []string            `json:"roles,omitempty"`    // Optional: ["orchestrator","executor"]; empty allows both
	Priority          int                 `json:"priority,omitempty"` // Lower = preferred for tie-break
	Tags              []string            `json:"tags,omitempty"`     // e.g., ["unlimited", "fast"]
	PreserveReasoning bool                `json:"preserveReasoning,omitempty"`
	CompactionEffort  string              `json:"compactionEffort,omitempty"`
	SystemPrompt      string              `json:"systemPrompt,omitempty"`
	Pricing           *ModelPricingConfig `json:"pricing,omitempty"`
}

// AllowsRole reports whether the model is permitted in the given Orchestrator
// role ("orchestrator" or "executor"). When Roles is empty, both are allowed.
func (m ModelConfig) AllowsRole(role string) bool {
	if len(m.Roles) == 0 {
		return true
	}
	for _, r := range m.Roles {
		if strings.EqualFold(strings.TrimSpace(r), role) {
			return true
		}
	}
	return false
}

func (m ModelConfig) SupportsMedia(kind string) bool {
	for _, in := range m.Inputs {
		if in == kind {
			return true
		}
	}
	return false
}

type SubagentRouteConfig struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type RoutingConfig struct {
	DefaultModel           string                         `json:"defaultModel"` // "provider/model" or alias
	TierMap                map[string]string              `json:"tierMap"`      // flash, flash_lite, pro -> "provider/model"
	SubagentRoutes         map[string]SubagentRouteConfig `json:"subagentRoutes,omitempty"`
	SubagentRoutingEnabled *bool                          `json:"subagentRoutingEnabled,omitempty"`
	BackgroundGuard        bool                           `json:"backgroundGuard"`  // Detect title/compact/btw -> route to fast model + low effort
	BackgroundModel        string                         `json:"backgroundModel"`  // e.g., "minimax/MiniMax-M3.1-Flash"
	BackgroundEffort       string                         `json:"backgroundEffort"` // e.g., "minimal"
	CompactionEffort       string                         `json:"compactionEffort,omitempty"`
	MultimodalAutoRoute    bool                           `json:"multimodalAutoRoute"` // Auto-route image/video requests to multimodal model
	MultimodalModel        string                         `json:"multimodalModel"`     // e.g., "qwen/qwen4-max"
	FallbackEnabled        bool                           `json:"fallbackEnabled"`
	FallbackOrder          []string                       `json:"fallbackOrder"`                // Ordered list of "provider/model"
	FallbackOnStatuses     []string                       `json:"fallbackOnStatuses,omitempty"` // Extra upstream statuses that continue to the next fallback: "400".."599", "4xx", "5xx", "any". Empty keeps transport errors, 5xx, 429, 408 and context-budget overflow
	PromptCacheControl     bool                           `json:"promptCacheControl"`           // Inject Anthropic ephemeral cache_control breakpoints
}

type GuardrailConfig struct {
	MaxRequestsPerMinute int `json:"maxRequestsPerMinute"` // Anti-runaway-loop protection per minute
	MaxConcurrent        int `json:"maxConcurrent"`        // Concurrent upstream requests cap
	BreakerFailureLimit  int `json:"breakerFailureLimit"`  // Consecutive 5xx/network failures before tripping breaker
	BreakerCooldownSec   int `json:"breakerCooldownSec"`   // Cooldown duration before half-open probe
	MaxRetries           int `json:"maxRetries"`           // Transient retry count (5xx/429)
}

type AntigravityConfig struct {
	SettingsPath    string `json:"settingsPath"`              // Default: ~/.gemini/antigravity-cli/settings.json
	IDESettingsPath string `json:"ideSettingsPath,omitempty"` // Antigravity IDE user settings.json (auto-detected when empty)
	// HubSettingsPath is the settings.json read by the `agy --hub` process the
	// Antigravity IDE 2.9+ extension spawns (app_data_dir=antigravity).
	// Default: ~/.gemini/antigravity/settings.json.
	HubSettingsPath   string `json:"hubSettingsPath,omitempty"`
	ExposeTierAliases bool   `json:"exposeTierAliases"` // Also register byom-fast / byom-pro smart aliases
	ModelPrefix       string `json:"modelPrefix"`       // Prefix in Antigravity model picker, e.g., "byom/"
	// UnlockOrchestrator injects Antigravity's tier-gated "Orchestrator" mode
	// selector (gemini-pro-orchestrator) into the model catalog so accounts
	// whose catalog lacks it (e.g., free tiers) can use Orchestrator/Executor
	// with BYOM models. Opt-in; off by default. When on, BYOM models also lead
	// the orchestrator/executor role lists so they become the silent defaults.
	UnlockOrchestrator bool `json:"unlockOrchestrator"`
	// VSCodeExtension extends the desktop env hook to Visual Studio Code
	// (stable + Insiders) so the google.google-antigravity extension's
	// `agy --hub` reaches the gateway. Opt-in: VS Code exposes the variables to
	// its whole Extension Host, not only the Antigravity extension.
	VSCodeExtension bool `json:"vscodeExtension,omitempty"`
	// ExtraOrchestrators appends native model IDs (e.g. "gemini-4-hydrogen")
	// to Antigravity's orchestrator-model-roles orchestrators allowlist.
	ExtraOrchestrators []string `json:"extraOrchestrators,omitempty"`
	// CloudCodeProxy controls whether Antigravity's Cloud Code endpoint
	// (jetski.cloudCodeUrl / CLOUD_CODE_URL / AICODE_ENDPOINT_URL) is routed
	// via the local gateway. Set to false for strict Google compliance.
	CloudCodeProxy    *bool    `json:"cloudCodeProxy,omitempty"`
	SyncedModels      []string `json:"syncedModels,omitempty"`
	EnableContextTrim bool     `json:"enableContextTrim,omitempty"`
}

// ShouldProxyCloudCode reports whether Cloud Code endpoint routing is enabled.
// Defaults to true when CloudCodeProxy is nil for backwards compatibility.
func (a AntigravityConfig) ShouldProxyCloudCode() bool {
	if a.CloudCodeProxy == nil {
		return true
	}
	return *a.CloudCodeProxy
}

// ComplianceReport summarizes alignment with Google Antigravity and third-party ToS.
type ComplianceReport struct {
	Level                     string   `json:"level"` // "strict" | "standard" | "caution"
	StrictGoogleMode          bool     `json:"strictGoogleMode"`
	CloudCodeProxyEnabled     bool     `json:"cloudCodeProxyEnabled"`
	UnlockOrchestratorEnabled bool     `json:"unlockOrchestratorEnabled"`
	ChatGPTOAuthActive        bool     `json:"chatgptOAuthActive"`
	ChatGPTMultiAccount       bool     `json:"chatgptMultiAccount"`
	LoopbackOnly              bool     `json:"loopbackOnly"`
	HTTPSUpstreamsOnly        bool     `json:"httpsUpstreamsOnly"`
	Warnings                  []string `json:"warnings,omitempty"`
}

// EvaluateCompliance audits current configuration and connected OAuth account count.
func EvaluateCompliance(cfg Config, enabledChatGPTAccounts int) ComplianceReport {
	cloudCodeProxy := cfg.Antigravity.ShouldProxyCloudCode()
	unlockOrch := cfg.Antigravity.UnlockOrchestrator
	strictGoogle := !cloudCodeProxy && !unlockOrch

	chatGPTProviderEnabled := false
	httpsOnly := true
	for _, p := range cfg.Providers {
		if !p.Enabled {
			continue
		}
		if p.AuthType == "chatgpt-oauth" {
			chatGPTProviderEnabled = true
		}
		lowerURL := strings.ToLower(strings.TrimSpace(p.BaseURL))
		if strings.HasPrefix(lowerURL, "http://") &&
			!strings.HasPrefix(lowerURL, "http://127.0.0.1") &&
			!strings.HasPrefix(lowerURL, "http://localhost") &&
			!strings.HasPrefix(lowerURL, "http://[::1]") {
			httpsOnly = false
		}
	}

	chatGPTActive := chatGPTProviderEnabled || enabledChatGPTAccounts > 0
	chatGPTMulti := enabledChatGPTAccounts > 1
	loopbackOnly := ValidateListenHost(cfg.Server.Host) == nil

	var warnings []string
	if cloudCodeProxy {
		warnings = append(warnings, "Cloud Code proxy (jetski.cloudCodeUrl / CLOUD_CODE_URL) is enabled; enable Strict Google Compliance in More -> Advanced to route all Google traffic directly.")
	}
	if unlockOrch {
		warnings = append(warnings, "unlockOrchestrator modifies tier-gated catalog flags from Cloud Code responses.")
	}
	if chatGPTMulti {
		warnings = append(warnings, "Multiple ChatGPT OAuth accounts enabled for rotation; OpenAI Terms of Service may restrict rotating consumer OAuth subscriptions—prefer official API keys.")
	} else if chatGPTActive {
		warnings = append(warnings, "ChatGPT consumer OAuth is active; official API keys (Google AI Studio, Meta Muse, Groq, OpenRouter, Anthropic) carry lower account restriction risk.")
	}
	if !httpsOnly {
		warnings = append(warnings, "One or more non-loopback providers use unencrypted http:// (allowInsecureLan).")
	}

	level := "standard"
	if chatGPTMulti || unlockOrch || !loopbackOnly || !httpsOnly {
		level = "caution"
	} else if strictGoogle && !chatGPTActive {
		level = "strict"
	}

	return ComplianceReport{
		Level:                     level,
		StrictGoogleMode:          strictGoogle,
		CloudCodeProxyEnabled:     cloudCodeProxy,
		UnlockOrchestratorEnabled: unlockOrch,
		ChatGPTOAuthActive:        chatGPTActive,
		ChatGPTMultiAccount:       chatGPTMulti,
		LoopbackOnly:              loopbackOnly,
		HTTPSUpstreamsOnly:        httpsOnly,
		Warnings:                  warnings,
	}
}

const (
	DefaultUpdateMode               = "notify"
	DefaultUpdateCheckIntervalHours = 6
	MinUpdateCheckIntervalHours     = 1
	MaxUpdateCheckIntervalHours     = 168
)

type UpdateConfig struct {
	Mode               string `json:"mode"`
	CheckIntervalHours int    `json:"checkIntervalHours"`
}

// IsSubagentEffortSupported reports whether a normalized subagent effort can be applied.
func IsSubagentEffortSupported(effort string) bool {
	switch effort {
	case "", "off", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		return true
	default:
		return false
	}
}

func boolPtr(value bool) *bool { return &value }

func (r RoutingConfig) SubagentRoutingActive() bool {
	return r.SubagentRoutingEnabled == nil || *r.SubagentRoutingEnabled
}

func DefaultConfig() Config {
	return Config{
		SchemaVersion: CurrentSchemaVer,
		Server: ServerConfig{
			Host:              DefaultListenHost,
			Port:              DefaultListenPort,
			AllowInsecureLAN:  false,
			ReadTimeoutSec:    60,
			WriteTimeoutSec:   600,
			UpstreamTimeout:   300,
			FastFailHeaderSec: 20,
			LogPrompts:        false,
		},
		Providers: []ProviderConfig{},
		Routing: RoutingConfig{
			SubagentRoutingEnabled: boolPtr(true),
			TierMap: map[string]string{
				"flash":      "",
				"flash_lite": "",
				"pro":        "",
			},
			SubagentRoutes:      map[string]SubagentRouteConfig{},
			BackgroundGuard:     true,
			BackgroundEffort:    "minimal",
			MultimodalAutoRoute: true,
			FallbackEnabled:     true,
			FallbackOrder:       []string{},
			PromptCacheControl:  true,
		},
		Guardrails: GuardrailConfig{
			MaxRequestsPerMinute: 120,
			MaxConcurrent:        12,
			BreakerFailureLimit:  5,
			BreakerCooldownSec:   30,
			MaxRetries:           1,
		},
		Antigravity: AntigravityConfig{
			ExposeTierAliases: false,
			ModelPrefix:       "",
		},
		Update: UpdateConfig{
			Mode:               DefaultUpdateMode,
			CheckIntervalHours: DefaultUpdateCheckIntervalHours,
		},
	}
}

// AutoConfigureSmartRouting picks sensible tier, background, multimodal, and
// fallback routes based on the available enabled models.
func AutoConfigureSmartRouting(cfg *Config) {
	var fastRef, proRef, multiRef string
	var allRefs []string

	for _, p := range cfg.Providers {
		if !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			if !m.Enabled {
				continue
			}
			ref := p.ID + "/" + m.ID
			allRefs = append(allRefs, ref)
			lower := strings.ToLower(m.ID + " " + m.Name)

			if m.SupportsMedia("image") || m.SupportsMedia("video") {
				if multiRef == "" {
					multiRef = ref
				}
			}
			isFast := strings.Contains(lower, "flash") || strings.Contains(lower, "lite") || strings.Contains(lower, "fast") || strings.Contains(lower, "haiku")
			isPro := !isFast && (strings.Contains(lower, "-max") || strings.Contains(lower, " max") || strings.Contains(lower, "pro") || strings.Contains(lower, "opus") || strings.Contains(lower, "sonnet"))
			if isFast {
				if fastRef == "" {
					fastRef = ref
				}
			}
			if isPro {
				if proRef == "" {
					proRef = ref
				}
			}
		}
	}

	if len(allRefs) == 0 {
		return
	}
	if fastRef == "" {
		fastRef = allRefs[0]
	}
	if proRef == "" {
		if len(allRefs) > 1 {
			proRef = allRefs[1]
		} else {
			proRef = allRefs[0]
		}
	}
	if multiRef == "" {
		multiRef = proRef
	}

	if cfg.Routing.TierMap == nil {
		cfg.Routing.TierMap = map[string]string{}
	}
	if cfg.Routing.DefaultModel == "" {
		cfg.Routing.DefaultModel = fastRef
	}
	if cfg.Routing.TierMap["flash"] == "" {
		cfg.Routing.TierMap["flash"] = fastRef
	}
	if cfg.Routing.TierMap["flash_lite"] == "" {
		cfg.Routing.TierMap["flash_lite"] = fastRef
	}
	if cfg.Routing.TierMap["pro"] == "" {
		cfg.Routing.TierMap["pro"] = proRef
	}
	if cfg.Routing.BackgroundModel == "" {
		cfg.Routing.BackgroundModel = fastRef
	}
	if cfg.Routing.BackgroundEffort == "" {
		cfg.Routing.BackgroundEffort = "minimal"
	}
	if cfg.Routing.MultimodalModel == "" {
		cfg.Routing.MultimodalModel = multiRef
	}
	if len(cfg.Routing.FallbackOrder) == 0 {
		cfg.Routing.FallbackOrder = allRefs
	}
}
