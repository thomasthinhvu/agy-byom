package router

import (
	"fmt"
	"sort"
	"strings"

	"agy-byom/internal/config"
	"agy-byom/internal/protocol"
)

// ModelPerf carries lightweight runtime performance metrics for smart routing.
type ModelPerf struct {
	Requests  int64
	Errors    int64
	AvgTTFTMs int64
}

// MetricsLookup provides optional telemetry stats to rank fallback candidates.
type MetricsLookup interface {
	ModelPerf(modelRef string) (ModelPerf, bool)
}

type ResolvedTarget struct {
	Provider       config.ProviderConfig
	Model          config.ModelConfig
	Ref            string // "provider/model"
	Reason         string // "direct", "tier:flash", "background-guard", "multimodal-reroute", "default", "fallback"
	EffortOverride string
}

type Plan struct {
	Primary   ResolvedTarget
	Fallbacks []ResolvedTarget
}

// Resolve computes the primary target and ordered fallback chain for an incoming
// Gemini request based on requested model ID, tier map, background guard,
// multimodal requirements, and live circuit-breaker health.
func Resolve(cfg config.Config, requestedModel string, sig protocol.RequestSignals, guard *Guard) (Plan, error) {
	return ResolveWithMetrics(cfg, requestedModel, sig, guard, nil)
}

// ResolveWithMetrics computes the routing plan using optional live telemetry
// metrics, context-window guard, and virtual hot-swap slots.
func ResolveWithMetrics(cfg config.Config, requestedModel string, sig protocol.RequestSignals, guard *Guard, metrics MetricsLookup) (Plan, error) {
	reqClean := cleanRequestedModel(requestedModel, cfg.Antigravity.ModelPrefix)

	// Build catalog index
	catalog := buildCatalog(cfg)
	if len(catalog) == 0 {
		return Plan{}, fmt.Errorf("no enabled providers or models configured")
	}

	var primary *ResolvedTarget

	// 1. Background request guard (e.g., conversation title, /compact, /btw)
	if cfg.Routing.BackgroundGuard && isBackgroundUtilityRequest(reqClean, sig) {
		if target, ok := lookupTarget(catalog, cfg.Routing.BackgroundModel); ok {
			t := target
			t.Reason = "background-guard"
			t.EffortOverride = cfg.Routing.BackgroundEffort
			if t.EffortOverride == "" {
				t.EffortOverride = "minimal"
			}
			primary = &t
		}
	}

	// 1b. Virtual hot-swap slots (byom-auto, byom-fast, byom-reasoning)
	if primary == nil {
		if vt, ok := resolveVirtualSlot(cfg, catalog, reqClean); ok {
			primary = &vt
		}
	}

	// 2. Direct lookup by ref, alias, or model ID
	if primary == nil && reqClean != "" {
		if target, ok := lookupTarget(catalog, reqClean); ok {
			t := target
			t.Reason = "direct"
			primary = &t
		}
	}

	// 2b. Orchestrator placeholder: Antigravity's tier-gated "Orchestrator" picker
	// row (gemini-pro-orchestrator / gemini-pro-coordinator) is injected into the
	// catalog by agy-byom so the mode works on any tier. Route it to the first
	// enabled orchestrator-role BYOM model; planner/executor pins override this.
	if primary == nil && cfg.Antigravity.UnlockOrchestrator && isOrchestratorPlaceholder(reqClean) {
		for _, p := range cfg.Providers {
			if !p.Enabled {
				continue
			}
			for _, m := range p.Models {
				if !m.Enabled || !m.AllowsRole("orchestrator") {
					continue
				}
				if target, ok := lookupTarget(catalog, p.ID+"/"+m.ID); ok {
					t := target
					t.Reason = "orchestrator-placeholder"
					if m.Reasoning && t.EffortOverride == "" {
						t.EffortOverride = "high"
					}
					primary = &t
					break
				}
			}
			if primary != nil {
				break
			}
		}
	}

	// 3. Tier routing (flash / flash_lite / pro / smart aliases)
	if primary == nil {
		if tierKey := detectTierKey(reqClean); tierKey != "" {
			if mapped := cfg.Routing.TierMap[tierKey]; mapped != "" {
				if target, ok := lookupTarget(catalog, mapped); ok {
					t := target
					t.Reason = "tier:" + tierKey
					primary = &t
				}
			}
		}
	}

	// 4. Default route
	if primary == nil {
		if target, ok := lookupTarget(catalog, cfg.Routing.DefaultModel); ok {
			t := target
			t.Reason = "default"
			primary = &t
		} else {
			// Fallback to first enabled model in catalog
			for _, p := range cfg.Providers {
				if !p.Enabled {
					continue
				}
				for _, m := range p.Models {
					if m.Enabled {
						t := ResolvedTarget{
							Provider: p,
							Model:    m,
							Ref:      p.ID + "/" + m.ID,
							Reason:   "default",
						}
						primary = &t
						break
					}
				}
				if primary != nil {
					break
				}
			}
		}
	}

	if primary == nil {
		return Plan{}, fmt.Errorf("could not resolve target model for %q", requestedModel)
	}

	// 5. Multimodal auto-routing: if request has image/video and primary lacks it,
	// transparently reroute to the configured multimodal model (e.g., qwen4-max).
	needsImage := sig.HasImage && !primary.Model.SupportsMedia("image")
	needsVideo := sig.HasVideo && !primary.Model.SupportsMedia("video")
	if cfg.Routing.MultimodalAutoRoute && (needsImage || needsVideo) {
		if mm, ok := lookupTarget(catalog, cfg.Routing.MultimodalModel); ok {
			if (!sig.HasImage || mm.Model.SupportsMedia("image")) && (!sig.HasVideo || mm.Model.SupportsMedia("video")) {
				mm.Reason = "multimodal-reroute"
				primary = &mm
			}
		}
	}

	// 5b. Context-window guard: reserve ~15% headroom for output tokens; if the
	// chosen model's ContextWindow is smaller than requiredCtx, escalate to a
	// compatible larger-context model (e.g., 1M Muse Spark or Gemini Pro).
	requiredCtx := 0
	if sig.ApproxInputTokens > 0 {
		requiredCtx = int(float64(sig.ApproxInputTokens) * 1.15)
	}
	if requiredCtx > 0 && primary.Model.ContextWindow > 0 && primary.Model.ContextWindow < requiredCtx {
		if esc, ok := findLargerContextTarget(cfg, sig, *primary, requiredCtx, guard); ok {
			primary = &esc
		}
	}

	// 6. Build fallback list
	var fallbacks []ResolvedTarget
	if cfg.Routing.FallbackEnabled {
		seen := map[string]bool{primary.Ref: true}
		var ctxFilteredOut []ResolvedTarget
		for _, ref := range cfg.Routing.FallbackOrder {
			if target, ok := lookupTarget(catalog, ref); ok && !seen[target.Ref] {
				if sig.HasVideo && !target.Model.SupportsMedia("video") {
					continue
				}
				if sig.HasImage && !target.Model.SupportsMedia("image") {
					continue
				}
				seen[target.Ref] = true
				target.Reason = "fallback"
				if requiredCtx > 0 && target.Model.ContextWindow > 0 && target.Model.ContextWindow < requiredCtx {
					ctxFilteredOut = append(ctxFilteredOut, target)
					continue
				}
				fallbacks = append(fallbacks, target)
			}
		}
		// Add any remaining enabled models not already in fallback order, ranked by
		// breaker health, capability match, priority, and live telemetry performance.
		var dynamicPool []ResolvedTarget
		for _, p := range cfg.Providers {
			if !p.Enabled {
				continue
			}
			for _, m := range p.Models {
				if !m.Enabled {
					continue
				}
				ref := p.ID + "/" + m.ID
				if seen[ref] {
					continue
				}
				if sig.HasVideo && !m.SupportsMedia("video") {
					continue
				}
				if sig.HasImage && !m.SupportsMedia("image") {
					continue
				}
				seen[ref] = true
				cand := ResolvedTarget{
					Provider: p,
					Model:    m,
					Ref:      ref,
					Reason:   "fallback",
				}
				if requiredCtx > 0 && m.ContextWindow > 0 && m.ContextWindow < requiredCtx {
					ctxFilteredOut = append(ctxFilteredOut, cand)
					continue
				}
				dynamicPool = append(dynamicPool, cand)
			}
		}
		if len(dynamicPool) > 1 {
			sortFallbackCandidates(dynamicPool, *primary, guard, metrics)
		}
		fallbacks = append(fallbacks, dynamicPool...)
		if len(fallbacks) == 0 && len(ctxFilteredOut) > 0 {
			sort.SliceStable(ctxFilteredOut, func(i, j int) bool {
				return ctxFilteredOut[i].Model.ContextWindow > ctxFilteredOut[j].Model.ContextWindow
			})
			fallbacks = append(fallbacks, ctxFilteredOut...)
		}
	}

	// If primary provider's circuit breaker is currently open and a healthy fallback exists,
	// promote the first healthy fallback immediately to avoid wasting latency.
	if guard != nil && !guard.AllowProvider(primary.Provider.ID) && len(fallbacks) > 0 {
		for i, fb := range fallbacks {
			if guard.AllowProvider(fb.Provider.ID) {
				oldPrimary := *primary
				fb.Reason = "breaker-failover"
				primary = &fb
				fallbacks = append(fallbacks[:i], fallbacks[i+1:]...)
				fallbacks = append(fallbacks, oldPrimary)
				break
			}
		}
	}

	return Plan{
		Primary:   *primary,
		Fallbacks: fallbacks,
	}, nil
}

func buildCatalog(cfg config.Config) map[string]ResolvedTarget {
	out := make(map[string]ResolvedTarget)
	for _, p := range cfg.Providers {
		if !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			if !m.Enabled {
				continue
			}
			ref := p.ID + "/" + m.ID
			t := ResolvedTarget{
				Provider: p,
				Model:    m,
				Ref:      ref,
			}
			out[strings.ToLower(ref)] = t
			out[strings.ToLower(m.ID)] = t
			if m.Alias != "" {
				out[strings.ToLower(m.Alias)] = t
			}
		}
	}
	return out
}

func lookupTarget(catalog map[string]ResolvedTarget, key string) (ResolvedTarget, bool) {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return ResolvedTarget{}, false
	}
	t, ok := catalog[k]
	return t, ok
}

func cleanRequestedModel(raw, prefix string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "models/")
	if prefix != "" {
		s = strings.TrimPrefix(s, prefix)
	}
	return strings.TrimSpace(s)
}

func detectTierKey(req string) string {
	l := strings.ToLower(strings.TrimSpace(req))
	switch {
	case l == "flash_lite" || l == "flash-lite" || l == "byom-lite" ||
		strings.HasPrefix(l, "gemini-") && (strings.Contains(l, "flash-lite") || strings.Contains(l, "flash_lite")):
		return "flash_lite"
	case l == "flash" || l == "byom-fast" || l == "fast" ||
		strings.HasPrefix(l, "gemini-") && strings.Contains(l, "flash"):
		return "flash"
	case l == "pro" || l == "byom-pro" || l == "deep" || l == "max" ||
		(strings.HasPrefix(l, "gemini-") && (strings.Contains(l, "-pro") || strings.Contains(l, "neon") || strings.Contains(l, "carbon") || strings.Contains(l, "argon"))):
		return "pro"
	default:
		return ""
	}
}

// isOrchestratorPlaceholder reports whether req is Antigravity's special
// Orchestrator/coordinator mode selector rather than a real model.
func isOrchestratorPlaceholder(req string) bool {
	l := strings.ToLower(strings.TrimSpace(req))
	return l == "gemini-pro-coordinator" || l == "gemini-pro-orchestrator" ||
		strings.HasPrefix(l, "gemini-pro-orchestrator-")
}

// isBackgroundUtilityRequest detects lightweight non-interactive agent utility
// calls (conversation title generation, /compact summaries, /btw side-queries).
// Only the flash_lite tier is treated as background unconditionally; for any
// other model the request must be small AND match a utility hint, so real
// interactive turns on the user's chosen model are never rerouted or stripped
// of prompt-cache breakpoints by accident.
func isBackgroundUtilityRequest(reqModel string, sig protocol.RequestSignals) bool {
	l := strings.ToLower(reqModel)
	if l == "flash_lite" || strings.Contains(l, "flash-lite") || strings.Contains(l, "flash_lite") {
		return true
	}
	if sig.HasImage || sig.HasVideo || sig.HasTools || sig.ApproxInputTokens > 4000 {
		return false
	}
	sys := strings.ToLower(sig.SystemPreview)
	user := strings.ToLower(sig.LastUserPreview)
	combined := sys + "\n" + user

	utilityHints := []string{
		"generate a short title",
		"generate a concise title",
		"conversation title",
		"summarize the conversation",
		"compact summary",
		"title for this chat",
		"3-5 words title",
	}
	for _, hint := range utilityHints {
		if strings.Contains(sys, hint) || (sig.ApproxInputTokens <= 1500 && strings.Contains(combined, hint)) {
			return true
		}
	}
	return false
}

func resolveVirtualSlot(cfg config.Config, catalog map[string]ResolvedTarget, reqClean string) (ResolvedTarget, bool) {
	switch strings.ToLower(strings.TrimSpace(reqClean)) {
	case "byom-auto":
		if t, ok := lookupTarget(catalog, cfg.Routing.DefaultModel); ok {
			t.Reason = "virtual:auto"
			return t, true
		}
	case "byom-fast":
		if t, ok := lookupTarget(catalog, cfg.Routing.TierMap["flash"]); ok {
			t.Reason = "virtual:fast"
			return t, true
		}
		if t, ok := lookupTarget(catalog, cfg.Routing.BackgroundModel); ok {
			t.Reason = "virtual:fast"
			return t, true
		}
	case "byom-reasoning":
		if t, ok := lookupTarget(catalog, cfg.Routing.TierMap["pro"]); ok {
			t.Reason = "virtual:reasoning"
			return t, true
		}
		for _, p := range cfg.Providers {
			if !p.Enabled {
				continue
			}
			for _, m := range p.Models {
				if m.Enabled && m.Reasoning {
					if t, ok := lookupTarget(catalog, p.ID+"/"+m.ID); ok {
						t.Reason = "virtual:reasoning"
						return t, true
					}
				}
			}
		}
	}
	return ResolvedTarget{}, false
}

func findLargerContextTarget(cfg config.Config, sig protocol.RequestSignals, primary ResolvedTarget, requiredCtx int, guard *Guard) (ResolvedTarget, bool) {
	var candidates []ResolvedTarget
	for _, p := range cfg.Providers {
		if !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			if !m.Enabled || m.ContextWindow < requiredCtx {
				continue
			}
			if sig.HasImage && !m.SupportsMedia("image") {
				continue
			}
			if sig.HasVideo && !m.SupportsMedia("video") {
				continue
			}
			if sig.HasTools && !m.SupportsTools {
				continue
			}
			candidates = append(candidates, ResolvedTarget{
				Provider: p,
				Model:    m,
				Ref:      p.ID + "/" + m.ID,
				Reason:   "context-escalation",
			})
		}
	}
	if len(candidates) == 0 {
		return ResolvedTarget{}, false
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if guard != nil {
			ha, hb := guard.AllowProvider(a.Provider.ID), guard.AllowProvider(b.Provider.ID)
			if ha != hb {
				return ha
			}
		}
		if a.Model.Reasoning != b.Model.Reasoning {
			return a.Model.Reasoning == primary.Model.Reasoning
		}
		if a.Model.ContextWindow != b.Model.ContextWindow {
			return a.Model.ContextWindow > b.Model.ContextWindow
		}
		return effModelPriority(a.Model.Priority) < effModelPriority(b.Model.Priority)
	})
	return candidates[0], true
}

func effModelPriority(p int) int {
	if p <= 0 {
		return 100
	}
	return p
}

func sortFallbackCandidates(cands []ResolvedTarget, primary ResolvedTarget, guard *Guard, metrics MetricsLookup) {
	type perfCache struct {
		ok      bool
		errRate float64
		ttft    int64
	}
	perfFor := func(ref string) perfCache {
		if metrics == nil {
			return perfCache{}
		}
		p, ok := metrics.ModelPerf(ref)
		if !ok || p.Requests < 3 {
			return perfCache{}
		}
		return perfCache{
			ok:      true,
			errRate: float64(p.Errors) / float64(p.Requests),
			ttft:    p.AvgTTFTMs,
		}
	}

	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if guard != nil {
			ha, hb := guard.AllowProvider(a.Provider.ID), guard.AllowProvider(b.Provider.ID)
			if ha != hb {
				return ha
			}
		}
		aMatch := a.Model.SupportsTools == primary.Model.SupportsTools && a.Model.Reasoning == primary.Model.Reasoning
		bMatch := b.Model.SupportsTools == primary.Model.SupportsTools && b.Model.Reasoning == primary.Model.Reasoning
		if aMatch != bMatch {
			return aMatch
		}
		pa, pb := effModelPriority(a.Model.Priority), effModelPriority(b.Model.Priority)
		if pa != pb {
			return pa < pb
		}
		ma, mb := perfFor(a.Ref), perfFor(b.Ref)
		if ma.ok && mb.ok {
			if ma.errRate != mb.errRate {
				return ma.errRate < mb.errRate
			}
			if ma.ttft > 0 && mb.ttft > 0 && ma.ttft != mb.ttft {
				return ma.ttft < mb.ttft
			}
		}
		return false
	})
}
