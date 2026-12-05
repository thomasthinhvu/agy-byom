package router

import (
	"testing"
	"time"

	"agy-byom/internal/config"
	"agy-byom/internal/protocol"
)

func testConfig() config.Config {
	cfg := config.DefaultConfig()
	cfg.Providers = []config.ProviderConfig{
		{
			ID:      "minimax",
			Name:    "Minimax",
			Enabled: true,
			API:     "anthropic-messages",
			BaseURL: "https://api.minimax.example.com",
			APIKey:  config.NewSecret("sk-mm"),
			Models: []config.ModelConfig{{
				ID:            "MiniMax-M3.1-Flash",
				Alias:         "minimax-m3.1-flash",
				Enabled:       true,
				Inputs:        []string{"text"},
				SupportsTools: true,
			}},
		},
		{
			ID:      "qwen",
			Name:    "Qwen",
			Enabled: true,
			API:     "anthropic-messages",
			BaseURL: "https://api.qwen.example.com",
			APIKey:  config.NewSecret("sk-qw"),
			Models: []config.ModelConfig{{
				ID:            "qwen4-max",
				Alias:         "qwen4-max",
				Enabled:       true,
				Inputs:        []string{"text", "image", "video"},
				SupportsTools: true,
			}},
		},
	}
	config.AutoConfigureSmartRouting(&cfg)
	return cfg
}

func TestTierAndMultimodalAndBackgroundRouting(t *testing.T) {
	cfg := testConfig()
	guard := NewGuard(cfg.Guardrails)

	// 1. Flash tier -> MiniMax
	plan, err := Resolve(cfg, "flash", protocol.RequestSignals{}, guard)
	if err != nil {
		t.Fatalf("resolve flash: %v", err)
	}
	if plan.Primary.Ref != "minimax/MiniMax-M3.1-Flash" {
		t.Fatalf("expected minimax for flash, got %s", plan.Primary.Ref)
	}

	// 2. Pro tier -> Qwen
	plan, err = Resolve(cfg, "pro", protocol.RequestSignals{}, guard)
	if err != nil {
		t.Fatalf("resolve pro: %v", err)
	}
	if plan.Primary.Ref != "qwen/qwen4-max" {
		t.Fatalf("expected qwen for pro, got %s", plan.Primary.Ref)
	}

	// 3. Request targeting MiniMax with image -> auto-reroutes to Qwen
	plan, err = Resolve(cfg, "minimax-m3.1-flash", protocol.RequestSignals{HasImage: true}, guard)
	if err != nil {
		t.Fatalf("resolve multimodal: %v", err)
	}
	if plan.Primary.Ref != "qwen/qwen4-max" || plan.Primary.Reason != "multimodal-reroute" {
		t.Fatalf("expected multimodal reroute to qwen, got %s (%s)", plan.Primary.Ref, plan.Primary.Reason)
	}

	// 4. Background title generation targeting Pro -> guarded to MiniMax minimal effort
	plan, err = Resolve(cfg, "qwen4-max", protocol.RequestSignals{
		SystemPreview: "Generate a short title for this conversation",
	}, guard)
	if err != nil {
		t.Fatalf("resolve background: %v", err)
	}
	if plan.Primary.Ref != "minimax/MiniMax-M3.1-Flash" || plan.Primary.Reason != "background-guard" || plan.Primary.EffortOverride != "minimal" {
		t.Fatalf("expected background guard -> minimax minimal, got %+v", plan.Primary)
	}

	// 4b. A normal interactive turn on the user's chosen model must NOT be
	// rerouted by the background guard (keeps model choice + prompt cache).
	plan, err = Resolve(cfg, "qwen4-max", protocol.RequestSignals{
		SystemPreview:   "You are a helpful coding assistant.",
		LastUserPreview: "Please refactor this function and add tests.",
		HasTools:        true,
	}, guard)
	if err != nil {
		t.Fatalf("resolve interactive: %v", err)
	}
	if plan.Primary.Ref != "qwen/qwen4-max" || plan.Primary.Reason != "direct" {
		t.Fatalf("expected direct qwen route for interactive turn, got %s (%s)", plan.Primary.Ref, plan.Primary.Reason)
	}

	// 5. Circuit breaker open on minimax -> immediate failover to qwen
	for i := 0; i < cfg.Guardrails.BreakerFailureLimit; i++ {
		guard.RecordFailure("minimax", "503 upstream")
	}
	plan, err = Resolve(cfg, "minimax-m3.1-flash", protocol.RequestSignals{}, guard)
	if err != nil {
		t.Fatalf("resolve failover: %v", err)
	}
	if plan.Primary.Ref != "qwen/qwen4-max" || plan.Primary.Reason != "breaker-failover" {
		t.Fatalf("expected breaker failover to qwen, got %s (%s)", plan.Primary.Ref, plan.Primary.Reason)
	}
}

func TestTierStrictMatchAndHalfOpenSingleProbe(t *testing.T) {
	cfg := testConfig()
	guard := NewGuard(cfg.Guardrails)

	// Substring false-positive regression: "prometheus" must NOT match "pro" tier
	plan, err := Resolve(cfg, "prometheus", protocol.RequestSignals{}, guard)
	if err != nil {
		t.Fatalf("resolve prometheus: %v", err)
	}
	if plan.Primary.Reason != "default" {
		t.Fatalf("expected prometheus to fall back to default route, got reason=%s", plan.Primary.Reason)
	}

	// Half-open single-probe gate: after cooldown expires, only 1 concurrent probe is allowed
	b := guard.getOrCreate("minimax")
	b.consecutiveFailures = cfg.Guardrails.BreakerFailureLimit
	b.openUntil = time.Now().Add(-time.Millisecond)
	if !guard.AllowProvider("minimax") {
		t.Fatalf("expected first half-open probe to be allowed")
	}
	if guard.AllowProvider("minimax") {
		t.Fatalf("expected second concurrent half-open probe to be blocked until first completes")
	}
	guard.RecordSuccess("minimax")
	if !guard.AllowProvider("minimax") {
		t.Fatalf("expected provider allowed again after RecordSuccess")
	}
}

func TestResolveOrchestratorPlaceholder(t *testing.T) {
	cfg := testConfig()
	guard := NewGuard(cfg.Guardrails)

	cfg.Antigravity.UnlockOrchestrator = true
	plan, err := Resolve(cfg, "gemini-pro-orchestrator", protocol.RequestSignals{}, guard)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if plan.Primary.Reason != "orchestrator-placeholder" {
		t.Fatalf("expected orchestrator-placeholder route, got %q (%s)", plan.Primary.Reason, plan.Primary.Ref)
	}
	if plan.Primary.Ref != "minimax/MiniMax-M3.1-Flash" {
		t.Fatalf("expected first orchestrator-role BYOM model, got %s", plan.Primary.Ref)
	}

	// Disabled: the placeholder name must not take the placeholder route.
	cfg.Antigravity.UnlockOrchestrator = false
	plan, err = Resolve(cfg, "gemini-pro-orchestrator", protocol.RequestSignals{}, guard)
	if err == nil && plan.Primary.Reason == "orchestrator-placeholder" {
		t.Fatalf("placeholder route active while unlock disabled")
	}
}

type fakeMetrics struct {
	data map[string]ModelPerf
}

func (f fakeMetrics) ModelPerf(ref string) (ModelPerf, bool) {
	v, ok := f.data[ref]
	return v, ok
}

func TestContextWindowGuardAndVirtualSlotsAndTelemetryRanking(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Providers = []config.ProviderConfig{
		{
			ID: "small", Name: "Small", Enabled: true, API: "openai-compatible", BaseURL: "https://api.small.example.com", APIKey: config.NewSecret("sk-s"),
			Models: []config.ModelConfig{{ID: "small-128k", Alias: "small-128k", Enabled: true, ContextWindow: 128000, SupportsTools: true, Reasoning: true}},
		},
		{
			ID: "slow", Name: "Slow 1M", Enabled: true, API: "openai-responses", BaseURL: "https://api.slow.example.com", APIKey: config.NewSecret("sk-sl"),
			Models: []config.ModelConfig{{ID: "slow-1m", Alias: "slow-1m", Enabled: true, ContextWindow: 1048576, SupportsTools: true, Reasoning: true}},
		},
		{
			ID: "fast", Name: "Fast 1M", Enabled: true, API: "openai-responses", BaseURL: "https://api.fast.example.com", APIKey: config.NewSecret("sk-f"),
			Models: []config.ModelConfig{{ID: "fast-1m", Alias: "fast-1m", Enabled: true, ContextWindow: 1048576, SupportsTools: true, Reasoning: true}},
		},
	}
	cfg.Routing.DefaultModel = "small/small-128k"
	cfg.Routing.TierMap = map[string]string{"flash": "fast/fast-1m", "pro": "slow/slow-1m"}
	guard := NewGuard(cfg.Guardrails)

	// 1. Virtual slot byom-auto resolves to DefaultModel
	planAuto, err := Resolve(cfg, "byom-auto", protocol.RequestSignals{}, guard)
	if err != nil || planAuto.Primary.Ref != "small/small-128k" || planAuto.Primary.Reason != "virtual:auto" {
		t.Fatalf("unexpected byom-auto plan: %+v err=%v", planAuto.Primary, err)
	}

	// 2. Context-Window Guard: 200K tokens escalates away from 128K model to 1M model and filters 128K fallbacks
	metrics := fakeMetrics{data: map[string]ModelPerf{
		"slow/slow-1m": {Requests: 10, Errors: 4, AvgTTFTMs: 2500},
		"fast/fast-1m": {Requests: 10, Errors: 0, AvgTTFTMs: 350},
	}}
	planEsc, err := ResolveWithMetrics(cfg, "small-128k", protocol.RequestSignals{ApproxInputTokens: 200000, HasTools: true}, guard, metrics)
	if err != nil {
		t.Fatalf("ResolveWithMetrics error: %v", err)
	}
	if planEsc.Primary.Reason != "context-escalation" || planEsc.Primary.Model.ContextWindow < 230000 {
		t.Fatalf("expected context-escalation to 1M model, got %+v", planEsc.Primary)
	}
	for _, fb := range planEsc.Fallbacks {
		if fb.Ref == "small/small-128k" {
			t.Fatalf("expected 128K fallback filtered out for 200K prompt")
		}
	}

	// 3. Telemetry ranking puts fast/fast-1m ahead of slow/slow-1m in dynamic fallback pool
	cfg.Routing.FallbackOrder = nil
	planRank, err := ResolveWithMetrics(cfg, "small-128k", protocol.RequestSignals{}, guard, metrics)
	if err != nil || len(planRank.Fallbacks) < 2 {
		t.Fatalf("expected >=2 fallbacks, got %+v err=%v", planRank.Fallbacks, err)
	}
	if planRank.Fallbacks[0].Ref != "fast/fast-1m" {
		t.Fatalf("expected lower-error/faster fallback first, got %s", planRank.Fallbacks[0].Ref)
	}
}
