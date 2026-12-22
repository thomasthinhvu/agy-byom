package auth

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"agy-byom/internal/config"
)

func testMultiKeyProvider(strategy string) config.ProviderConfig {
	return config.ProviderConfig{
		ID:          "meta-muse",
		Name:        "Meta AI / Muse",
		Enabled:     true,
		API:         "openai-responses",
		BaseURL:     "https://api.meta.ai/v1",
		AuthType:    "bearer",
		KeyStrategy: strategy,
		Keys: []config.KeyEntry{
			{ID: "k1", Label: "Key 1", APIKey: config.NewSecret("LLM_1"), Enabled: true, Priority: 1},
			{ID: "k2", Label: "Key 2", APIKey: config.NewSecret("LLM_2"), Enabled: true, Priority: 2},
		},
	}
}

func TestKeyPoolStrategiesAndRotation(t *testing.T) {
	kp := NewKeyPool()
	now := time.Unix(1700000000, 0)
	kp.now = func() time.Time { return now }

	// Fill-first keeps picking k1 while healthy
	pFill := testMultiKeyProvider(KeyStrategyFillFirst)
	sel1, err := kp.SelectKey(pFill, nil)
	if err != nil || sel1.ID != "k1" {
		t.Fatalf("expected k1, got %+v err=%v", sel1, err)
	}
	kp.MarkSuccess("meta-muse", "k1")

	// Mark k1 429 -> rotates immediately to k2
	if !kp.MarkFailure("meta-muse", "k1", http.StatusTooManyRequests, nil, "30") {
		t.Fatal("expected 429 to trigger rotation")
	}
	sel2, err := kp.SelectKey(pFill, nil)
	if err != nil || sel2.ID != "k2" {
		t.Fatalf("expected rotation to k2, got %+v err=%v", sel2, err)
	}

	// Mark k2 401 -> pool exhausted with earliest reset
	if !kp.MarkFailure("meta-muse", "k2", http.StatusUnauthorized, nil, "") {
		t.Fatal("expected 401 to trigger rotation")
	}
	_, err = kp.SelectKey(pFill, nil)
	var ex *KeyPoolExhaustedError
	if !errors.As(err, &ex) || ex.Total != 2 {
		t.Fatalf("expected KeyPoolExhaustedError, got %v", err)
	}

	// ResetCooldown restores k1
	kp.ResetCooldown("meta-muse", "k1")
	sel3, err := kp.SelectKey(pFill, nil)
	if err != nil || sel3.ID != "k1" {
		t.Fatalf("expected k1 after reset, got %+v err=%v", sel3, err)
	}

	// Round-robin alternates between keys
	kpRR := NewKeyPool()
	pRR := testMultiKeyProvider(KeyStrategyRoundRobin)
	a, _ := kpRR.SelectKey(pRR, nil)
	b, _ := kpRR.SelectKey(pRR, nil)
	if a.ID == b.ID {
		t.Fatalf("expected round-robin to alternate keys, got %q twice", a.ID)
	}
}

func TestKeyPoolProactiveHeadersAndDailyCap(t *testing.T) {
	kp := NewKeyPool()
	now := time.Unix(1700000000, 0)
	kp.now = func() time.Time { return now }

	p := testMultiKeyProvider(KeyStrategyFillFirst)
	p.DailyRequestCap = 2

	k1, err := kp.SelectKey(p, nil)
	if err != nil || k1.ID != "k1" {
		t.Fatalf("expected k1, got %+v err=%v", k1, err)
	}
	// Proactive rate limit pause when remaining=0
	hdr := http.Header{}
	hdr.Set("x-ratelimit-remaining-requests", "0")
	hdr.Set("x-ratelimit-reset-requests", "15s")
	kp.ObserveRateLimitHeaders("meta-muse", "k1", hdr)

	k2, err := kp.SelectKey(p, nil)
	if err != nil || k2.ID != "k2" {
		t.Fatalf("expected proactive switch to k2, got %+v err=%v", k2, err)
	}

	// 3rd request hits DailyRequestCap=2
	if _, err := kp.SelectKey(p, nil); err == nil {
		t.Fatal("expected daily request cap error")
	}
}
