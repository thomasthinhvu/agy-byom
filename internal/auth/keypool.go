package auth

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"agy-byom/internal/config"
)

const (
	KeyStrategyFillFirst   = "fill-first"
	KeyStrategyRoundRobin  = "round-robin"
	KeyStrategyLeastErrors = "least-errors"

	keyInvalidCooldown        = 30 * time.Minute
	keyQuotaExhaustedCooldown = 60 * time.Minute
	keyTransientCooldown      = 15 * time.Second
	keyProactiveMinCooldown   = 2 * time.Second
	keyProactiveMaxCooldown   = 5 * time.Minute
	keyProactiveDefault       = 10 * time.Second
)

// SelectedKey is a single active credential chosen from a provider's key pool.
type SelectedKey struct {
	ID     string
	Label  string
	APIKey string
}

// KeyStatus is the secret-free runtime status of a key in a provider's pool.
type KeyStatus struct {
	ProviderID     string `json:"providerId"`
	KeyID          string `json:"keyId"`
	Label          string `json:"label"`
	Status         string `json:"status"` // "active" | "cooldown" | "invalid" | "quota_exhausted"
	CooldownUntil  int64  `json:"cooldownUntil,omitempty"`
	CooldownReason string `json:"cooldownReason,omitempty"`
	LastErrorCode  int    `json:"lastErrorCode,omitempty"`
	RequestCount   int64  `json:"requestCount"`
	ErrorCount     int64  `json:"errorCount"`
}

// KeyPoolExhaustedError reports that every configured key for a provider is cooling down.
type KeyPoolExhaustedError struct {
	ProviderID      string
	Total           int
	EarliestResetAt int64
	LastError       string
	LastStatus      int
}

func (e *KeyPoolExhaustedError) Error() string {
	msg := fmt.Sprintf("all %d API key(s) for provider %q are temporarily cooling down", e.Total, e.ProviderID)
	if e.EarliestResetAt > 0 {
		msg += "; earliest reset in " + FormatResetDuration(e.EarliestResetAt-time.Now().UnixMilli())
	}
	if e.LastError != "" {
		msg += " (" + e.LastError + ")"
	}
	return msg
}

type keyRuntimeState struct {
	Status         string
	CooldownUntil  int64
	CooldownReason string
	LastErrorCode  int
	BackoffLevel   int
	LastUsedAt     int64
	LastUsedOrder  uint64
	RequestCount   int64
	ErrorCount     int64
}

type dailyCounter struct {
	Day   string
	Count int
}

// KeyPool manages per-provider API key rotation, rate-limit cooldowns, and daily caps.
type KeyPool struct {
	mu          sync.Mutex
	states      map[string]map[string]*keyRuntimeState // providerID -> keyID -> state
	dailyCounts map[string]dailyCounter                // providerID -> UTC day count
	useSeq      uint64
	now         func() time.Time
}

// NewKeyPool creates an in-memory KeyPool.
func NewKeyPool() *KeyPool {
	return &KeyPool{
		states:      make(map[string]map[string]*keyRuntimeState),
		dailyCounts: make(map[string]dailyCounter),
		now:         time.Now,
	}
}

func (kp *KeyPool) stateLocked(providerID, keyID string) *keyRuntimeState {
	pm, ok := kp.states[providerID]
	if !ok {
		pm = make(map[string]*keyRuntimeState)
		kp.states[providerID] = pm
	}
	st, ok := pm[keyID]
	if !ok {
		st = &keyRuntimeState{Status: "active"}
		pm[keyID] = st
	}
	return st
}

func (kp *KeyPool) pruneCooldownLocked(st *keyRuntimeState, nowMs int64) {
	if st.CooldownUntil > 0 && st.CooldownUntil <= nowMs {
		st.CooldownUntil = 0
		st.CooldownReason = ""
		st.LastErrorCode = 0
		st.Status = "active"
	}
}

// SelectKey picks the best available API key for provider p according to p.KeyStrategy.
func (kp *KeyPool) SelectKey(p config.ProviderConfig, exclude map[string]bool) (SelectedKey, error) {
	keys := p.EffectiveKeys()
	if len(keys) == 0 {
		return SelectedKey{}, fmt.Errorf("provider %q: no enabled API keys configured", p.ID)
	}

	kp.mu.Lock()
	defer kp.mu.Unlock()

	now := kp.now()
	nowMs := now.UnixMilli()

	// Enforce per-provider daily request cap on initial attempt (exclude empty).
	if p.DailyRequestCap > 0 && len(exclude) == 0 {
		today := now.UTC().Format("2006-01-02")
		dc := kp.dailyCounts[p.ID]
		if dc.Day != today {
			dc = dailyCounter{Day: today, Count: 0}
		}
		if dc.Count >= p.DailyRequestCap {
			return SelectedKey{}, fmt.Errorf("provider %q: daily request cap (%d) reached", p.ID, p.DailyRequestCap)
		}
	}

	var eligible []config.KeyEntry
	var earliestReset int64
	var lastErr string
	var lastStatus int

	for _, k := range keys {
		st := kp.stateLocked(p.ID, k.ID)
		kp.pruneCooldownLocked(st, nowMs)
		if st.CooldownUntil > nowMs {
			if earliestReset == 0 || st.CooldownUntil < earliestReset {
				earliestReset = st.CooldownUntil
				lastErr = st.CooldownReason
				lastStatus = st.LastErrorCode
			}
			continue
		}
		if exclude != nil && exclude[k.ID] {
			continue
		}
		eligible = append(eligible, k)
	}

	if len(eligible) == 0 {
		if earliestReset > nowMs {
			return SelectedKey{}, &KeyPoolExhaustedError{
				ProviderID:      p.ID,
				Total:           len(keys),
				EarliestResetAt: earliestReset,
				LastError:       lastErr,
				LastStatus:      lastStatus,
			}
		}
		return SelectedKey{}, fmt.Errorf("provider %q: all %d enabled API key(s) failed for this request", p.ID, len(keys))
	}

	strategy := strings.ToLower(strings.TrimSpace(p.KeyStrategy))
	chosenIdx := 0

	switch strategy {
	case KeyStrategyRoundRobin:
		for i := 1; i < len(eligible); i++ {
			sa := kp.stateLocked(p.ID, eligible[i].ID)
			sb := kp.stateLocked(p.ID, eligible[chosenIdx].ID)
			if sa.LastUsedAt < sb.LastUsedAt || (sa.LastUsedAt == sb.LastUsedAt && sa.LastUsedOrder < sb.LastUsedOrder) {
				chosenIdx = i
			}
		}
	case KeyStrategyLeastErrors:
		errRatio := func(st *keyRuntimeState) float64 {
			total := st.RequestCount + st.ErrorCount
			if total == 0 {
				return 0
			}
			return float64(st.ErrorCount) / float64(total)
		}
		for i := 1; i < len(eligible); i++ {
			sa := kp.stateLocked(p.ID, eligible[i].ID)
			sb := kp.stateLocked(p.ID, eligible[chosenIdx].ID)
			ra, rb := errRatio(sa), errRatio(sb)
			if ra < rb || (ra == rb && sa.LastUsedOrder < sb.LastUsedOrder) {
				chosenIdx = i
			}
		}
	default:
		// fill-first: EffectiveKeys() is already stably sorted by Priority.
		chosenIdx = 0
	}

	chosen := eligible[chosenIdx]
	kp.useSeq++
	st := kp.stateLocked(p.ID, chosen.ID)
	st.LastUsedAt = nowMs
	st.LastUsedOrder = kp.useSeq

	if p.DailyRequestCap > 0 && len(exclude) == 0 {
		today := now.UTC().Format("2006-01-02")
		dc := kp.dailyCounts[p.ID]
		if dc.Day != today {
			dc = dailyCounter{Day: today, Count: 0}
		}
		dc.Count++
		kp.dailyCounts[p.ID] = dc
	}

	return SelectedKey{
		ID:     chosen.ID,
		Label:  chosen.Label,
		APIKey: chosen.APIKey.Expose(),
	}, nil
}

// MarkSuccess clears any cooldown/backoff for the key and increments its request counter.
func (kp *KeyPool) MarkSuccess(providerID, keyID string) {
	kp.mu.Lock()
	defer kp.mu.Unlock()
	st := kp.stateLocked(providerID, keyID)
	st.RequestCount++
	st.CooldownUntil = 0
	st.CooldownReason = ""
	st.LastErrorCode = 0
	st.BackoffLevel = 0
	st.Status = "active"
}

// MarkFailure classifies an upstream failure for one key and reports whether the
// caller should rotate to another key in the same provider pool.
func (kp *KeyPool) MarkFailure(providerID, keyID string, statusCode int, body []byte, retryAfter string) bool {
	kp.mu.Lock()
	defer kp.mu.Unlock()

	now := kp.now()
	st := kp.stateLocked(providerID, keyID)
	st.ErrorCount++
	st.LastErrorCode = statusCode

	lowerBody := strings.ToLower(string(body))
	isQuotaBody := strings.Contains(lowerBody, "insufficient_quota") ||
		strings.Contains(lowerBody, "credit balance") ||
		strings.Contains(lowerBody, "billing")

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		st.Status = "invalid"
		st.CooldownReason = fmt.Sprintf("auth failed (%d)", statusCode)
		st.CooldownUntil = now.Add(keyInvalidCooldown).UnixMilli()
		return true

	case statusCode == http.StatusPaymentRequired || isQuotaBody:
		st.Status = "quota_exhausted"
		st.CooldownReason = fmt.Sprintf("quota exhausted (%d)", statusCode)
		st.CooldownUntil = now.Add(keyQuotaExhaustedCooldown).UnixMilli()
		return true

	case statusCode == http.StatusTooManyRequests:
		d := parseRetryAfter(retryAfter, now)
		if d <= 0 {
			lvl := st.BackoffLevel
			if lvl > 8 {
				lvl = 8
			}
			d = (5 * time.Second) << uint(lvl)
			// Deterministic jitter to spread simultaneous retries
			d += time.Duration(st.BackoffLevel%3) * 500 * time.Millisecond
		}
		if d < 5*time.Second {
			d = 5 * time.Second
		}
		if d > MaxRateLimitCooldown {
			d = MaxRateLimitCooldown
		}
		if st.BackoffLevel < 8 {
			st.BackoffLevel++
		}
		st.Status = "cooldown"
		st.CooldownReason = "rate limited (429)"
		st.CooldownUntil = now.Add(d).UnixMilli()
		return true

	case statusCode == 0 || statusCode >= 500:
		st.Status = "cooldown"
		st.CooldownReason = fmt.Sprintf("upstream error (%d)", statusCode)
		st.CooldownUntil = now.Add(keyTransientCooldown).UnixMilli()
		return true

	default:
		// Request-scoped 4xx (400, 404, 422): do not penalize or rotate key.
		return false
	}
}

// ObserveRateLimitHeaders checks remaining-request headers and sets a proactive
// soft cooldown when a key hits 0 remaining requests so the next turn rotates cleanly.
func (kp *KeyPool) ObserveRateLimitHeaders(providerID, keyID string, hdr http.Header) {
	if hdr == nil {
		return
	}
	remStr := strings.TrimSpace(hdr.Get("x-ratelimit-remaining-requests"))
	if remStr == "" {
		remStr = strings.TrimSpace(hdr.Get("anthropic-ratelimit-requests-remaining"))
	}
	if remStr == "" {
		return
	}
	rem, err := strconv.Atoi(remStr)
	if err != nil || rem > 0 {
		return
	}

	kp.mu.Lock()
	defer kp.mu.Unlock()
	now := kp.now()
	d := parseRateLimitReset(hdr, now)
	if d <= 0 {
		d = keyProactiveDefault
	}
	if d < keyProactiveMinCooldown {
		d = keyProactiveMinCooldown
	}
	if d > keyProactiveMaxCooldown {
		d = keyProactiveMaxCooldown
	}
	st := kp.stateLocked(providerID, keyID)
	st.Status = "cooldown"
	st.CooldownReason = "proactive rate-limit pause (0 remaining)"
	st.CooldownUntil = now.Add(d).UnixMilli()
}

func parseRateLimitReset(hdr http.Header, now time.Time) time.Duration {
	if ra := parseRetryAfter(hdr.Get("Retry-After"), now); ra > 0 {
		return ra
	}
	for _, k := range []string{"x-ratelimit-reset-requests", "anthropic-ratelimit-requests-reset"} {
		val := strings.TrimSpace(hdr.Get(k))
		if val == "" {
			continue
		}
		if d, err := time.ParseDuration(val); err == nil && d > 0 {
			return d
		}
		if sec, err := strconv.ParseInt(val, 10, 64); err == nil && sec > 0 {
			return time.Duration(sec) * time.Second
		}
		if ts, err := time.Parse(time.RFC3339, val); err == nil {
			if d := ts.Sub(now); d > 0 {
				return d
			}
		}
	}
	return 0
}

// ResetCooldown clears runtime locks/errors for one key, all keys of a provider, or all providers.
func (kp *KeyPool) ResetCooldown(providerID, keyID string) {
	kp.mu.Lock()
	defer kp.mu.Unlock()
	for pid, keys := range kp.states {
		if providerID != "" && pid != providerID {
			continue
		}
		for kid, st := range keys {
			if keyID != "" && kid != keyID {
				continue
			}
			st.CooldownUntil = 0
			st.CooldownReason = ""
			st.LastErrorCode = 0
			st.BackoffLevel = 0
			st.Status = "active"
		}
	}
}

// Snapshot returns secret-free status entries for every configured effective key.
func (kp *KeyPool) Snapshot(providers []config.ProviderConfig) []KeyStatus {
	kp.mu.Lock()
	defer kp.mu.Unlock()
	nowMs := kp.now().UnixMilli()
	var out []KeyStatus
	for _, p := range providers {
		for _, k := range p.EffectiveKeys() {
			st := kp.stateLocked(p.ID, k.ID)
			kp.pruneCooldownLocked(st, nowMs)
			out = append(out, KeyStatus{
				ProviderID:     p.ID,
				KeyID:          k.ID,
				Label:          k.Label,
				Status:         st.Status,
				CooldownUntil:  st.CooldownUntil,
				CooldownReason: st.CooldownReason,
				LastErrorCode:  st.LastErrorCode,
				RequestCount:   st.RequestCount,
				ErrorCount:     st.ErrorCount,
			})
		}
	}
	return out
}
