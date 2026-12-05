package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sampleProviders() []ProviderConfig {
	return []ProviderConfig{
		{
			ID:       "minimax",
			Name:     "Minimax",
			Enabled:  true,
			API:      "anthropic-messages",
			BaseURL:  "https://api.minimax.example.com",
			AuthType: "apiKey",
			APIKey:   NewSecret("sk-test-minimax-secret-123456"),
			Source:   "manual",
			Models: []ModelConfig{
				{
					ID:        "MiniMax-M3.1-Flash",
					Alias:     "minimax-m3.1-flash",
					Name:      "MiniMax M3.1 Flash",
					Enabled:   true,
					Inputs:    []string{"text"},
					Reasoning: true,
					Thinking: ThinkingConfig{
						Mode:         "anthropic-adaptive",
						Efforts:      []string{"minimal", "low", "medium", "high", "xhigh", "max"},
						DefaultLevel: "high",
					},
					ContextWindow: 1000000,
					MaxTokens:     512000,
					SupportsTools: true,
				},
			},
		},
		{
			ID:       "qwen",
			Name:     "Qwen",
			Enabled:  true,
			API:      "anthropic-messages",
			BaseURL:  "https://api.qwen.example.com",
			AuthType: "apiKey",
			APIKey:   NewSecret("sk-test-qwen-secret-987654"),
			Source:   "manual",
			Models: []ModelConfig{
				{
					ID:        "qwen4-max",
					Alias:     "qwen4-max",
					Name:      "Qwen 4 Max",
					Enabled:   true,
					Inputs:    []string{"text", "image", "video"},
					Reasoning: true,
					Thinking: ThinkingConfig{
						Mode:         "anthropic-adaptive",
						Efforts:      []string{"low", "high", "xhigh"},
						DefaultLevel: "high",
					},
					ContextWindow: 1000000,
					MaxTokens:     393216,
					SupportsTools: true,
				},
			},
		},
	}
}

func TestAutoConfigureSmartRouting(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Providers = sampleProviders()
	AutoConfigureSmartRouting(&cfg)
	if cfg.Routing.TierMap["flash"] != "minimax/MiniMax-M3.1-Flash" {
		t.Fatalf("expected flash tier -> minimax, got %q", cfg.Routing.TierMap["flash"])
	}
	if cfg.Routing.TierMap["pro"] != "qwen/qwen4-max" {
		t.Fatalf("expected pro tier -> qwen, got %q", cfg.Routing.TierMap["pro"])
	}
	if cfg.Routing.MultimodalModel != "qwen/qwen4-max" {
		t.Fatalf("expected multimodal -> qwen, got %q", cfg.Routing.MultimodalModel)
	}
	if cfg.Routing.BackgroundModel != "minimax/MiniMax-M3.1-Flash" {
		t.Fatalf("expected background -> minimax, got %q", cfg.Routing.BackgroundModel)
	}
}

func TestSecretRedactionAndVaultRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	store, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	cfg := store.Get()
	cfg.Providers = sampleProviders()
	AutoConfigureSmartRouting(&cfg)
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Verify standard JSON marshaling never leaks raw secrets
	publicJSON, err := json.Marshal(store.Get())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(publicJSON), "sk-test-minimax-secret-123456") {
		t.Fatalf("raw secret leaked in public JSON: %s", string(publicJSON))
	}

	// Verify UpdateFromAPI preserves stored secret when UI sends masked placeholder
	incoming := store.Get()
	incoming.Providers[0].APIKey = NewSecret(incoming.Providers[0].APIKey.Masked())
	updated, err := store.UpdateFromAPI(incoming)
	if err != nil {
		t.Fatalf("UpdateFromAPI: %v", err)
	}
	if updated.Providers[0].APIKey.Expose() != "sk-test-minimax-secret-123456" {
		t.Fatalf("secret was lost during masked UI update")
	}

	// Verify file permissions are 0600 on Unix (Windows has no POSIX mode bits;
	// vault protection there relies on the user-profile ACL).
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
	}
}

func TestSSRFValidation(t *testing.T) {
	if err := ValidateUpstreamURL("https://api.minimax.example.com", false); err != nil {
		t.Fatalf("expected valid https url: %v", err)
	}
	if err := ValidateUpstreamURL("http://127.0.0.1:8080", false); err != nil {
		t.Fatalf("expected valid localhost url: %v", err)
	}
	if err := ValidateUpstreamURL("http://192.168.1.50:8080", false); err == nil {
		t.Fatalf("expected LAN http url to be rejected when allowInsecureLan=false")
	}
	if err := ValidateUpstreamURL("http://192.168.1.50:8080", true); err != nil {
		t.Fatalf("expected LAN http url allowed when opt-in enabled: %v", err)
	}
	if err := ValidateUpstreamURL("https://169.254.169.254/latest/meta-data", true); err == nil {
		t.Fatalf("expected metadata endpoint to be blocked")
	}
	if err := ValidateListenHost("0.0.0.0"); err == nil {
		t.Fatalf("expected 0.0.0.0 bind to be rejected")
	}
}

func TestStoreLoadValidatesAndCustomHeadersMasked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	// Hand-edited 0.0.0.0 host must be rejected on Store.Load()
	badJSON := `{"schemaVersion":1,"server":{"host":"0.0.0.0","port":24180}}`
	if err := os.WriteFile(path, []byte(badJSON), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := NewStore(path); err == nil {
		t.Fatalf("expected NewStore to reject hand-edited 0.0.0.0 host")
	}

	// CustomHeaders masked on JSON marshal and preserved across UpdateFromAPI
	path2 := filepath.Join(dir, "config2.json")
	store, err := NewStore(path2)
	if err != nil {
		t.Fatalf("NewStore2: %v", err)
	}
	cfg := store.Get()
	cfg.Providers = []ProviderConfig{{
		ID:            "p1",
		Name:          "P1",
		Enabled:       true,
		API:           "anthropic-messages",
		BaseURL:       "https://api.minimax.example.com",
		AuthType:      "apiKey",
		APIKey:        NewSecret("sk-real-secret-9999"),
		CustomHeaders: map[string]string{"X-Gateway": "gw-secret-value-8888"},
		Models:        []ModelConfig{{ID: "m1", Alias: "m1", Enabled: true}},
	}}
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	pub, _ := json.Marshal(store.Get())
	if strings.Contains(string(pub), "gw-secret-value-8888") {
		t.Fatalf("CustomHeaders raw value leaked in public JSON: %s", string(pub))
	}

	incoming := store.Get()
	incoming.Providers[0].APIKey = NewSecret(incoming.Providers[0].APIKey.Masked())
	incoming.Providers[0].CustomHeaders["X-Gateway"] = NewSecret("gw-secret-value-8888").Masked()
	updated, err := store.UpdateFromAPI(incoming)
	if err != nil {
		t.Fatalf("UpdateFromAPI: %v", err)
	}
	if updated.Providers[0].CustomHeaders["X-Gateway"] != "gw-secret-value-8888" {
		t.Fatalf("expected CustomHeaders secret preserved, got %q", updated.Providers[0].CustomHeaders["X-Gateway"])
	}

	// New provider cannot persist masked placeholder as key
	incoming.Providers = append(incoming.Providers, ProviderConfig{
		ID:       "p2",
		Enabled:  true,
		BaseURL:  "https://api.minimax.example.com",
		AuthType: "apiKey",
		APIKey:   NewSecret("sk-a••••9f2e"),
		Models:   []ModelConfig{{ID: "m2", Alias: "m2", Enabled: true}},
	})
	if _, err := store.UpdateFromAPI(incoming); err == nil {
		t.Fatalf("expected masked placeholder for new provider to be rejected")
	}

	// Generic provider API dialect aliases must normalize cleanly
	if got := NormalizeAPIType("openai-completions"); got != "openai-compatible" {
		t.Fatalf("expected openai-completions -> openai-compatible, got %q", got)
	}
	if got := NormalizeAPIType("responses"); got != "openai-responses" {
		t.Fatalf("expected responses -> openai-responses, got %q", got)
	}
	if got := NormalizeAPIType("anthropic"); got != "anthropic-messages" {
		t.Fatalf("expected anthropic -> anthropic-messages, got %q", got)
	}
}

func TestLegacySourceAndTagSanitizedOnLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	legacyJSON := `{
  "schemaVersion": 1,
  "server": {"host": "127.0.0.1", "port": 24180},
  "providers": [
    {
      "id": "minimax",
      "name": "Minimax",
      "enabled": true,
      "api": "anthropic-messages",
      "baseUrl": "https://api.minimax.example.com",
      "auth": "apiKey",
      "apiKey": "sk-legacy-secret-123456",
      "source": "omp",
      "models": [
        {
          "id": "MiniMax-M3.1-Flash",
          "alias": "minimax-m3.1-flash",
          "name": "MiniMax M3.1 Flash",
          "enabled": true,
          "tags": ["omp", "unlimited", "fast"]
        },
        {
          "id": "MiniMax-Only-Legacy-Tag",
          "alias": "minimax-only-legacy-tag",
          "name": "MiniMax Only Legacy Tag",
          "enabled": true,
          "tags": ["OMP"]
        }
      ]
    },
    {
      "id": "ollama",
      "name": "Ollama",
      "enabled": true,
      "api": "openai-compatible",
      "baseUrl": "http://127.0.0.1:11434/v1",
      "auth": "none",
      "source": "local",
      "models": [
        {
          "id": "llama3.3",
          "alias": "llama3.3",
          "name": "Llama 3.3",
          "enabled": true,
          "tags": ["local"]
        }
      ]
    }
  ]
}`
	if err := os.WriteFile(path, []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	store, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := store.Get()
	if len(cfg.Providers) != 2 {
		t.Fatalf("expected 2 providers preserved, got %d", len(cfg.Providers))
	}

	mm := cfg.Providers[0]
	if mm.Source != "manual" {
		t.Fatalf("expected legacy source converted to manual, got %q", mm.Source)
	}
	if mm.APIKey.Expose() != "sk-legacy-secret-123456" {
		t.Fatalf("expected API key preserved verbatim")
	}
	if len(mm.Models) != 2 {
		t.Fatalf("expected 2 models preserved, got %d", len(mm.Models))
	}
	if got := strings.Join(mm.Models[0].Tags, ","); got != "unlimited,fast" {
		t.Fatalf("expected legacy tag stripped from model 0, got %v", mm.Models[0].Tags)
	}
	if len(mm.Models[1].Tags) != 0 {
		t.Fatalf("expected model 1 tags empty after stripping legacy tag, got %v", mm.Models[1].Tags)
	}

	local := cfg.Providers[1]
	if local.Source != "local" {
		t.Fatalf("expected local source untouched, got %q", local.Source)
	}
	if got := strings.Join(local.Models[0].Tags, ","); got != "local" {
		t.Fatalf("expected local tag untouched, got %v", local.Models[0].Tags)
	}

	// Saving persists the cleaned metadata while preserving secrets.
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	savedRaw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(strings.ToLower(string(savedRaw)), `"omp"`) {
		t.Fatalf("legacy source or tag persisted to disk:\n%s", string(savedRaw))
	}
	if !strings.Contains(string(savedRaw), "sk-legacy-secret-123456") {
		t.Fatalf("API key lost on save")
	}
}

func TestMultiKeyPoolPersistenceAndCompliance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	store, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := store.Get()
	cfg.Providers = []ProviderConfig{{
		ID:          "meta-muse",
		Name:        "Meta AI / Muse",
		Enabled:     true,
		API:         "openai-responses",
		BaseURL:     "https://api.meta.ai/v1",
		AuthType:    "bearer",
		KeyStrategy: "round-robin",
		Keys: []KeyEntry{
			{ID: "k2", Label: "Backup", APIKey: NewSecret("LLM_backup_secret_2222"), Enabled: true, Priority: 2},
			{ID: "k1", Label: "Primary", APIKey: NewSecret("LLM_primary_secret_1111"), Enabled: true, Priority: 1},
		},
		Models: []ModelConfig{{ID: "muse-spark-1.3", Alias: "muse-spark-1.3", Enabled: true}},
	}}
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save multi-key: %v", err)
	}

	eff := store.Get().Providers[0].EffectiveKeys()
	if len(eff) != 2 || eff[0].ID != "k1" || eff[1].ID != "k2" {
		t.Fatalf("unexpected EffectiveKeys order: %+v", eff)
	}

	pub, _ := json.Marshal(store.Get())
	if strings.Contains(string(pub), "LLM_primary_secret_1111") || strings.Contains(string(pub), "LLM_backup_secret_2222") {
		t.Fatalf("pool secrets leaked in JSON: %s", string(pub))
	}

	// UpdateFromAPI preserves masked pool secrets
	incoming := store.Get()
	incoming.Providers[0].Keys[0].APIKey = NewSecret(incoming.Providers[0].Keys[0].APIKey.Masked())
	incoming.Providers[0].Keys[1].APIKey = NewSecret(incoming.Providers[0].Keys[1].APIKey.Masked())
	updated, err := store.UpdateFromAPI(incoming)
	if err != nil {
		t.Fatalf("UpdateFromAPI: %v", err)
	}
	if updated.Providers[0].Keys[0].APIKey.Expose() != "LLM_backup_secret_2222" {
		t.Fatalf("pool key k2 lost during masked update")
	}

	// Compliance report checks
	off := false
	updated.Antigravity.CloudCodeProxy = &off
	rep := EvaluateCompliance(updated, 0)
	if rep.Level != "strict" || !rep.StrictGoogleMode {
		t.Fatalf("expected strict compliance, got %+v", rep)
	}
	repCaution := EvaluateCompliance(updated, 2)
	if repCaution.Level != "caution" || !repCaution.ChatGPTMultiAccount {
		t.Fatalf("expected caution for multi-account ChatGPT OAuth, got %+v", repCaution)
	}
}
