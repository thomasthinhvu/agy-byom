package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agy-byom/internal/config"
	"agy-byom/internal/protocol"
	"agy-byom/internal/router"
	"agy-byom/internal/telemetry"
)

const breakerProbeTestModel = "probe-model"

const breakerProbeBody = `{"contents":[{"role":"user","parts":[{"text":"ping"}]}]}`

// newBreakerProbeServer spins up a gateway with a single provider backed by the
// given upstream handler, with the provider's circuit breaker already tripped
// open and its cooldown expired — so the next routed request becomes the single
// half-open probe (probing=true inside the guard). Handlers that wait on
// r.Context().Done() must also select on release, which is closed at cleanup:
// the gateway's upstream transport does not watch ctx while awaiting response
// headers, so only closing the connection unblocks such handlers.
func newBreakerProbeServer(t *testing.T, upstream func(w http.ResponseWriter, r *http.Request, release <-chan struct{})) *Server {
	t.Helper()
	release := make(chan struct{})
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream(w, r, release)
	}))
	t.Cleanup(func() {
		close(release)
		mock.Close()
	})

	dir := t.TempDir()
	store, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := store.Get()
	cfg.Providers = []config.ProviderConfig{{
		ID:       "probe-prov",
		Name:     "Probe Provider",
		Enabled:  true,
		API:      "anthropic-messages",
		BaseURL:  mock.URL,
		AuthType: "apiKey",
		APIKey:   config.NewSecret("sk-breaker-test"),
		Models: []config.ModelConfig{{
			ID:            breakerProbeTestModel,
			Alias:         breakerProbeTestModel,
			Name:          "Probe Model",
			Enabled:       true,
			Inputs:        []string{"text"},
			SupportsTools: true,
			ContextWindow: 100000,
			MaxTokens:     4096,
		}},
	}}
	cfg.Routing.FallbackEnabled = false
	cfg.Guardrails.MaxRetries = 0
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	srv := New(store, telemetry.NewStore(filepath.Join(dir, "data")))

	// Trip the breaker, then expire the cooldown so the next AllowProvider
	// grants the single half-open probe.
	for i := 0; i < cfg.Guardrails.BreakerFailureLimit; i++ {
		srv.guard.RecordFailure("probe-prov", "503 upstream")
	}
	if h := srv.guard.Snapshot([]string{"probe-prov"})[0]; h.State != router.BreakerOpen {
		t.Fatalf("expected breaker open before test, got %s", h.State)
	}
	srv.guard.SetCooldownElapsedForTest("probe-prov")
	return srv
}

func postGeminiGenerate(t *testing.T, srv *Server, ctx context.Context, action string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/"+breakerProbeTestModel+":"+action, strings.NewReader(breakerProbeBody))
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// Regression for H1: a half-open probe that ends in a non-retryable 4xx must
// release the probe slot (RecordNeutral) instead of leaving probing=true
// forever and excluding the provider from routing until restart.
func TestHalfOpenProbeReleasedAfter4xx(t *testing.T) {
	srv := newBreakerProbeServer(t, func(w http.ResponseWriter, _ *http.Request, _ <-chan struct{}) {
		http.Error(w, `{"error":"invalid request"}`, http.StatusBadRequest)
	})

	rec := postGeminiGenerate(t, srv, context.Background(), "generateContent")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 passthrough, got %d: %s", rec.Code, rec.Body.String())
	}

	// Neutral outcome: failure count unchanged, breaker still half-open.
	h := srv.guard.Snapshot([]string{"probe-prov"})[0]
	if h.State != router.BreakerHalfOpen {
		t.Fatalf("expected breaker half-open after neutral 4xx probe, got %s", h.State)
	}
	if want := srv.store.Get().Guardrails.BreakerFailureLimit; h.ConsecutiveFailures != want {
		t.Fatalf("4xx probe must not change failure count: want %d, got %d", want, h.ConsecutiveFailures)
	}
	// Probe slot released: provider can be probed again instead of stuck.
	if !srv.guard.AllowProvider("probe-prov") {
		t.Fatalf("provider stuck excluded after 4xx probe: probing flag never released")
	}
	srv.guard.RecordSuccess("probe-prov") // finish the probe we just granted

	// Provider is fully back in routing after a successful follow-up probe.
	plan, err := router.Resolve(srv.store.Get(), breakerProbeTestModel, protocol.RequestSignals{}, srv.guard)
	if err != nil {
		t.Fatalf("resolve after probe release: %v", err)
	}
	if plan.Primary.Provider.ID != "probe-prov" {
		t.Fatalf("expected provider back in routing, got %s", plan.Primary.Provider.ID)
	}
	if h := srv.guard.Snapshot([]string{"probe-prov"})[0]; h.State != router.BreakerClosed {
		t.Fatalf("expected breaker closed after successful probe, got %s", h.State)
	}
}

// Regression for H1: a half-open probe aborted by client cancellation before
// response headers must release the probe slot without counting a failure.
func TestHalfOpenProbeReleasedAfterClientCancel(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := newBreakerProbeServer(t, func(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release // hold until the client cancels and the test releases us
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 1)
	go func() {
		_ = postGeminiGenerate(t, srv, ctx, "generateContent")
		done <- struct{}{}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("upstream never received the probe request")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("handler did not return after client cancel")
	}

	if want := srv.store.Get().Guardrails.BreakerFailureLimit; srv.guard.Snapshot([]string{"probe-prov"})[0].ConsecutiveFailures != want {
		t.Fatalf("client cancel must not count as provider failure")
	}
	if !srv.guard.AllowProvider("probe-prov") {
		t.Fatalf("provider stuck excluded after cancelled probe: probing flag never released")
	}
}

// Regression for H1 on the Anthropic streaming path: headers are committed to
// the client, then the client disconnects mid-stream (errStreamCommitted +
// context.Canceled). The probe slot must still be released.
func TestHalfOpenProbeReleasedAfterStreamClientCancel(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := newBreakerProbeServer(t, func(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":1}}}\n\n")
		// Second event carries a text delta: the gateway only writes to the
		// client on content chunks, so this guarantees the stream is committed
		// to the client before we cancel.
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
		w.(http.Flusher).Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		ts.URL+"/v1beta/models/"+breakerProbeTestModel+":streamGenerateContent?alt=sse",
		strings.NewReader(breakerProbeBody))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	// Read until the first content chunk arrives so the stream is committed.
	if _, err := io.ReadFull(resp.Body, make([]byte, 32)); err != nil {
		t.Fatalf("read first stream bytes: %v", err)
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("upstream never started streaming")
	}
	cancel()
	_ = resp.Body.Close()

	deadline := time.Now().Add(5 * time.Second)
	for !srv.guard.AllowProvider("probe-prov") {
		if time.Now().After(deadline) {
			t.Fatalf("provider stuck excluded after mid-stream client cancel")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
