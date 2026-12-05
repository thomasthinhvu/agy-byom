package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"agy-byom/internal/auth"
	"agy-byom/internal/config"
	"agy-byom/internal/protocol"
	"agy-byom/internal/router"
	"agy-byom/internal/telemetry"
)

const anthropicVersion = "2023-06-01"

type telemetryMetricsAdapter struct {
	store *telemetry.Store
}

func (a telemetryMetricsAdapter) ModelPerf(modelRef string) (router.ModelPerf, bool) {
	if a.store == nil {
		return router.ModelPerf{}, false
	}
	reqs, errs, ttft, ok := a.store.ModelPerfSnapshot(modelRef)
	return router.ModelPerf{
		Requests:  reqs,
		Errors:    errs,
		AvgTTFTMs: ttft,
	}, ok
}

type keyUpstreamFailure struct {
	Status     int
	Body       []byte
	RetryAfter string
	Err        error
}

func (e *keyUpstreamFailure) Error() string { return e.Err.Error() }
func (e *keyUpstreamFailure) Unwrap() error { return e.Err }

func (s *Server) handleGeminiProxy(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// Model discovery: GET /v1beta/models or GET /models
	if r.Method == http.MethodGet && (path == "/v1beta/models" || path == "/models" || path == "/v1beta/models/" || path == "/models/") {
		s.handleListModels(w, r)
		return
	}

	if r.Method != http.MethodPost {
		writeGeminiError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	requestedModel, action, ok := parseGeminiActionPath(path)
	if !ok {
		writeGeminiError(w, http.StatusNotFound, "unsupported Gemini endpoint: "+path)
		return
	}

	// Support explicit variant effort encoded as "<model>@<effort>" (e.g. "qwen4-max@high")
	explicitEffort := ""
	if at := strings.LastIndex(requestedModel, "@"); at > 0 && at < len(requestedModel)-1 {
		explicitEffort = strings.ToLower(strings.TrimSpace(requestedModel[at+1:]))
		requestedModel = strings.TrimSpace(requestedModel[:at])
	}

	// Read bounded body (32MB max for multimodal image/video uploads)
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	var gReq protocol.GeminiRequest
	if err := json.Unmarshal(rawBody, &gReq); err != nil {
		writeGeminiError(w, http.StatusBadRequest, "invalid Gemini JSON request: "+err.Error())
		return
	}

	// Fast local token estimation for :countTokens
	if action == "countTokens" {
		sig := protocol.ExtractRequestSignals(&gReq)
		writeJSON(w, http.StatusOK, map[string]int{
			"totalTokens": sig.ApproxInputTokens,
		})
		return
	}

	release, err := s.guard.Acquire()
	if err != nil {
		writeGeminiError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	defer release()

	cfg := s.store.Get()
	sig := protocol.ExtractRequestSignals(&gReq)
	plan, err := router.ResolveWithMetrics(cfg, requestedModel, sig, s.guard, telemetryMetricsAdapter{s.telemetry})
	if err != nil {
		writeGeminiError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	// Apply explicit @effort from model picker unless background-guard already lowered it
	if explicitEffort != "" && plan.Primary.EffortOverride == "" {
		plan.Primary.EffortOverride = explicitEffort
	}

	isStream := action == "streamGenerateContent"
	wantSSE := strings.EqualFold(r.URL.Query().Get("alt"), "sse")
	if isStream && !wantSSE {
		// Default to SSE when Accept asks for event-stream
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			wantSSE = true
		}
	}

	targets := append([]router.ResolvedTarget{plan.Primary}, plan.Fallbacks...)
	reqID := newRequestID()
	start := time.Now()

	var lastErr error
	var lastStatus int

	for attemptIdx, target := range targets {
		fallbackUsed := attemptIdx > 0
		client := s.httpClient
		if attemptIdx < len(targets)-1 && s.fastFailClient != nil {
			// Use shorter header timeout when fallback candidates exist so stalled upstreams switch fast.
			client = s.fastFailClient
		}
		statusCode, ttftMs, usage, accountID, callErr := s.executeTargetWithKeyPool(r.Context(), w, cfg, &gReq, target, isStream, wantSSE, client)
		latencyMs := time.Since(start).Milliseconds()

		if callErr == nil {
			s.guard.RecordSuccess(target.Provider.ID)
			effort := resolveLoggedEffort(&gReq, target)
			s.telemetry.Record(telemetry.RequestEvent{
				ID:                reqID,
				Timestamp:         time.Now().UTC(),
				RequestedModel:    requestedModel,
				ProviderID:        target.Provider.ID,
				AccountID:         accountID,
				ModelID:           target.Model.ID,
				ModelRef:          target.Ref,
				RouteReason:       target.Reason,
				Effort:            effort,
				Stream:            isStream,
				FallbackUsed:      fallbackUsed,
				StatusCode:        statusCode,
				LatencyMs:         latencyMs,
				TTFTMs:            ttftMs,
				InputTokens:       usage.InputTokens,
				OutputTokens:      usage.OutputTokens,
				CacheReadTokens:   usage.CacheReadTokens,
				CacheCreateTokens: usage.CacheCreationToken,
				ContextWindow:     target.Model.ContextWindow,
			})
			return
		}

		// Redact any secrets before recording error
		safeErr := redactProviderSecrets(callErr.Error(), target.Provider)
		lastErr = errors.New(safeErr)
		lastStatus = statusCode

		if r.Context().Err() == nil && (statusCode == 0 || statusCode >= 500 || statusCode == http.StatusTooManyRequests ||
			(errors.Is(callErr, errStreamCommitted) && !errors.Is(callErr, context.Canceled))) {
			s.guard.RecordFailure(target.Provider.ID, sanitizeTelemetryError(statusCode, safeErr))
		} else {
			// Neutral terminal outcomes (non-retryable 4xx, client cancellation):
			// neither a provider failure nor a success. Still release any
			// half-open probe slot so the provider is not excluded forever.
			s.guard.RecordNeutral(target.Provider.ID)
		}

		recordedStatus := statusCode
		if recordedStatus == 0 {
			recordedStatus = http.StatusBadGateway
		}
		s.telemetry.Record(telemetry.RequestEvent{
			ID:             reqID,
			Timestamp:      time.Now().UTC(),
			RequestedModel: requestedModel,
			ProviderID:     target.Provider.ID,
			AccountID:      accountID,
			ModelID:        target.Model.ID,
			ModelRef:       target.Ref,
			RouteReason:    target.Reason,
			Stream:         isStream,
			FallbackUsed:   fallbackUsed,
			StatusCode:     recordedStatus,
			LatencyMs:      latencyMs,
			Error:          sanitizeTelemetryError(recordedStatus, safeErr),
		})

		// If headers were already committed to the client stream, we cannot retry/fallback.
		if errors.Is(callErr, errStreamCommitted) {
			return
		}
		// Only fallback on transient/upstream failures, not client 400 validation errors
		if statusCode >= 400 && statusCode < 500 && statusCode != http.StatusTooManyRequests && statusCode != http.StatusRequestTimeout {
			break
		}
	}

	if lastStatus < 400 {
		lastStatus = http.StatusBadGateway
	}
	msg := "all upstream targets failed"
	if lastErr != nil {
		msg = lastErr.Error()
	}
	writeGeminiError(w, lastStatus, msg)
}

var errStreamCommitted = errors.New("stream already committed to client")

func (s *Server) executeTargetWithKeyPool(
	ctx context.Context,
	w http.ResponseWriter,
	cfg config.Config,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
	client *http.Client,
) (int, int64, protocol.UsageSnapshot, string, error) {
	if client == nil {
		client = s.httpClient
	}
	keys := target.Provider.EffectiveKeys()
	if s.keyPool == nil || target.Provider.AuthType == "none" || target.Provider.AuthType == "chatgpt-oauth" || len(keys) == 0 {
		switch target.Provider.API {
		case "openai-compatible":
			st, ttft, u, err := s.executeOpenAITargetWithClient(ctx, w, cfg, gReq, target, isStream, wantSSE, client, "")
			return st, ttft, u, "", err
		case "openai-responses":
			return s.executeResponsesTargetWithClient(ctx, w, cfg, gReq, target, isStream, wantSSE, client, "")
		default:
			st, ttft, u, err := s.executeAnthropicTargetWithClient(ctx, w, cfg, gReq, target, isStream, wantSSE, client, "")
			return st, ttft, u, "", err
		}
	}

	excludeKeys := make(map[string]bool)
	var lastStatus int
	var lastErr error
	var lastKeyID string

	for attempt := 0; attempt < len(keys); attempt++ {
		sel, kerr := s.keyPool.SelectKey(target.Provider, excludeKeys)
		if kerr != nil {
			if len(excludeKeys) > 0 && lastErr != nil {
				return lastStatus, 0, protocol.UsageSnapshot{}, lastKeyID, lastErr
			}
			return http.StatusTooManyRequests, 0, protocol.UsageSnapshot{}, "", kerr
		}

		tCopy := target
		tCopy.Provider.APIKey = config.NewSecret(sel.APIKey)

		var statusCode int
		var ttftMs int64
		var usage protocol.UsageSnapshot
		var callErr error
		switch tCopy.Provider.API {
		case "openai-compatible":
			statusCode, ttftMs, usage, callErr = s.executeOpenAITargetWithClient(ctx, w, cfg, gReq, tCopy, isStream, wantSSE, client, sel.ID)
		case "openai-responses":
			statusCode, ttftMs, usage, _, callErr = s.executeResponsesTargetWithClient(ctx, w, cfg, gReq, tCopy, isStream, wantSSE, client, sel.ID)
		default:
			statusCode, ttftMs, usage, callErr = s.executeAnthropicTargetWithClient(ctx, w, cfg, gReq, tCopy, isStream, wantSSE, client, sel.ID)
		}

		if callErr == nil {
			s.keyPool.MarkSuccess(target.Provider.ID, sel.ID)
			return statusCode, ttftMs, usage, sel.ID, nil
		}
		if errors.Is(callErr, errStreamCommitted) || ctx.Err() != nil {
			return statusCode, ttftMs, usage, sel.ID, callErr
		}
		var kf *keyUpstreamFailure
		if errors.As(callErr, &kf) {
			if !s.keyPool.MarkFailure(target.Provider.ID, sel.ID, kf.Status, kf.Body, kf.RetryAfter) {
				return statusCode, ttftMs, usage, sel.ID, callErr
			}
		} else {
			return statusCode, ttftMs, usage, sel.ID, callErr
		}
		lastStatus, lastErr, lastKeyID = statusCode, callErr, sel.ID
		excludeKeys[sel.ID] = true
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("all API keys exhausted for provider %q", target.Provider.ID)
		lastStatus = http.StatusTooManyRequests
	}
	return lastStatus, 0, protocol.UsageSnapshot{}, lastKeyID, lastErr
}

func (s *Server) executeAnthropicTarget(
	ctx context.Context,
	w http.ResponseWriter,
	cfg config.Config,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
) (int, int64, protocol.UsageSnapshot, error) {
	return s.executeAnthropicTargetWithClient(ctx, w, cfg, gReq, target, isStream, wantSSE, s.httpClient, "")
}

func (s *Server) executeAnthropicTargetWithClient(
	ctx context.Context,
	w http.ResponseWriter,
	cfg config.Config,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
	client *http.Client,
	keyID string,
) (int, int64, protocol.UsageSnapshot, error) {
	if client == nil {
		client = s.httpClient
	}
	aReq, err := protocol.GeminiToAnthropic(gReq, protocol.TranslateOptions{
		Model:          target.Model,
		Stream:         isStream,
		EffortOverride: target.EffortOverride,
		PromptCache:    cfg.Routing.PromptCacheControl,
		SkipCache:      target.Reason == "background-guard",
	})
	if err != nil {
		return http.StatusBadRequest, 0, protocol.UsageSnapshot{}, err
	}

	payload, err := json.Marshal(aReq)
	if err != nil {
		return http.StatusInternalServerError, 0, protocol.UsageSnapshot{}, err
	}

	endpoint := buildAnthropicMessagesURL(target.Provider.BaseURL)
	reqStart := time.Now()

	retries := cfg.Guardrails.MaxRetries
	if retries < 0 || len(target.Provider.EffectiveKeys()) > 1 {
		retries = 0
	}

	var resp *http.Response
	var reqErr error

	for try := 0; ; try++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return http.StatusBadRequest, 0, protocol.UsageSnapshot{}, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("anthropic-version", anthropicVersion)
		if isStream {
			httpReq.Header.Set("Accept", "text/event-stream")
		}
		applyProviderAuth(httpReq, target.Provider)

		resp, reqErr = client.Do(httpReq)
		if (reqErr == nil && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests) || try >= retries {
			break
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			resp = nil
		}
		select {
		case <-ctx.Done():
			return http.StatusGatewayTimeout, 0, protocol.UsageSnapshot{}, ctx.Err()
		case <-time.After(time.Duration(250*(try+1)) * time.Millisecond):
		}
	}

	if reqErr != nil {
		return http.StatusBadGateway, 0, protocol.UsageSnapshot{}, &keyUpstreamFailure{
			Status: 0,
			Err:    fmt.Errorf("upstream network error (%s): %w", target.Provider.ID, reqErr),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		msg := strings.TrimSpace(string(errBody))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return resp.StatusCode, 0, protocol.UsageSnapshot{}, &keyUpstreamFailure{
			Status:     resp.StatusCode,
			Body:       errBody,
			RetryAfter: resp.Header.Get("Retry-After"),
			Err:        fmt.Errorf("upstream %s HTTP %d: %s", target.Provider.ID, resp.StatusCode, msg),
		}
	}
	if keyID != "" && s.keyPool != nil {
		s.keyPool.ObserveRateLimitHeaders(target.Provider.ID, keyID, resp.Header)
		w.Header().Set("X-BYOM-Key", keyID)
	}

	// Unary response
	if !isStream {
		ttft := time.Since(reqStart).Milliseconds()
		var aResp protocol.AnthropicResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&aResp); err != nil {
			return http.StatusBadGateway, ttft, protocol.UsageSnapshot{}, fmt.Errorf("decode upstream unary response: %w", err)
		}
		gResp, usage := protocol.AnthropicUnaryToGemini(&aResp, target.Ref)
		w.Header().Set("X-BYOM-Provider", target.Provider.ID)
		w.Header().Set("X-BYOM-Model", target.Model.ID)
		w.Header().Set("X-BYOM-Route", target.Reason)
		writeJSON(w, http.StatusOK, gResp)
		return http.StatusOK, ttft, usage, nil
	}

	// Streaming response
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-BYOM-Provider", target.Provider.ID)
	w.Header().Set("X-BYOM-Model", target.Model.ID)
	w.Header().Set("X-BYOM-Route", target.Reason)
	if wantSSE {
		w.Header().Set("Content-Type", "text/event-stream")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(http.StatusOK)

	var firstChunk bool
	var ttftMs int64
	var arrayStarted bool

	if !wantSSE {
		_, _ = io.WriteString(w, "[")
	}

	usage, streamErr := protocol.StreamAnthropicToGemini(resp.Body, target.Ref, func(chunk *protocol.GeminiResponse) error {
		if !firstChunk {
			firstChunk = true
			ttftMs = time.Since(reqStart).Milliseconds()
		}
		b, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if wantSSE {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return err
			}
		} else {
			if arrayStarted {
				if _, err := io.WriteString(w, ",\n"); err != nil {
					return err
				}
			}
			arrayStarted = true
			if _, err := w.Write(b); err != nil {
				return err
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	})

	if !wantSSE && streamErr == nil {
		_, _ = io.WriteString(w, "]")
		if flusher != nil {
			flusher.Flush()
		}
	}

	if streamErr != nil {
		return http.StatusOK, ttftMs, usage, fmt.Errorf("%w: %v", errStreamCommitted, streamErr)
	}
	return http.StatusOK, ttftMs, usage, nil
}

func (s *Server) handleListModels(w http.ResponseWriter, _ *http.Request) {
	cfg := s.store.Get()
	list := protocol.GeminiModelList{
		Models: make([]protocol.GeminiModelInfo, 0),
	}
	for _, p := range cfg.Providers {
		if !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			if !m.Enabled {
				continue
			}
			alias := m.Alias
			if alias == "" {
				alias = strings.ToLower(m.ID)
			}
			list.Models = append(list.Models, protocol.GeminiModelInfo{
				Name:                       "models/" + alias,
				DisplayName:                fmt.Sprintf("%s [%s]", m.Name, p.Name),
				Description:                fmt.Sprintf("BYOM via %s (%s) — inputs: %s", p.ID, p.API, strings.Join(m.Inputs, ",")),
				InputTokenLimit:            m.ContextWindow,
				OutputTokenLimit:           m.MaxTokens,
				SupportedGenerationMethods: []string{"generateContent", "streamGenerateContent", "countTokens"},
			})
		}
	}
	writeJSON(w, http.StatusOK, list)
}

func parseGeminiActionPath(path string) (model string, action string, ok bool) {
	// Support:
	//   /v1beta/models/<model>:<action>
	//   /v1/models/<model>:<action>
	//   /models/<model>:<action>
	//   /models/<prefix>/v1beta/models/<model>:<action>
	//   including model IDs containing "models/" (e.g. accounts/fireworks/models/deepseek-v3)
	p := strings.TrimPrefix(path, "/")
	var rest string
	switch {
	case strings.Contains(p, "v1beta/models/"):
		idx := strings.Index(p, "v1beta/models/")
		rest = p[idx+len("v1beta/models/"):]
	case strings.Contains(p, "v1/models/"):
		idx := strings.Index(p, "v1/models/")
		rest = p[idx+len("v1/models/"):]
	case strings.HasPrefix(p, "models/"):
		rest = strings.TrimPrefix(p, "models/")
	default:
		idx := strings.Index(p, "models/")
		if idx < 0 {
			return "", "", false
		}
		rest = p[idx+len("models/"):]
	}
	colon := strings.LastIndex(rest, ":")
	if colon <= 0 || colon == len(rest)-1 {
		return "", "", false
	}
	model = strings.TrimSpace(rest[:colon])
	action = strings.TrimSpace(rest[colon+1:])
	switch action {
	case "generateContent", "streamGenerateContent", "countTokens":
		return model, action, true
	default:
		return "", "", false
	}
}

func hasVersionedOrOpenAISuffix(baseURL string) bool {
	low := strings.ToLower(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	for _, suf := range []string{"/v1", "/v2", "/v3", "/v4", "/v1beta", "/v1beta/openai", "/openai"} {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	return false
}

func buildAnthropicMessagesURL(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(b, "/v1/messages") {
		return b
	}
	if strings.HasSuffix(b, "/v1") {
		return b + "/messages"
	}
	return b + "/v1/messages"
}

func buildOpenAIChatURL(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(b, "/chat/completions") {
		return b
	}
	if hasVersionedOrOpenAISuffix(b) {
		return b + "/chat/completions"
	}
	return b + "/v1/chat/completions"
}

func (s *Server) executeOpenAITarget(
	ctx context.Context,
	w http.ResponseWriter,
	cfg config.Config,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
) (int, int64, protocol.UsageSnapshot, error) {
	return s.executeOpenAITargetWithClient(ctx, w, cfg, gReq, target, isStream, wantSSE, s.httpClient, "")
}

func (s *Server) executeOpenAITargetWithClient(
	ctx context.Context,
	w http.ResponseWriter,
	cfg config.Config,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
	client *http.Client,
	keyID string,
) (int, int64, protocol.UsageSnapshot, error) {
	if client == nil {
		client = s.httpClient
	}
	oReq, err := protocol.GeminiToOpenAI(gReq, protocol.TranslateOptions{
		Model:          target.Model,
		Stream:         isStream,
		EffortOverride: target.EffortOverride,
	})
	if err != nil {
		return http.StatusBadRequest, 0, protocol.UsageSnapshot{}, err
	}
	payload, err := json.Marshal(oReq)
	if err != nil {
		return http.StatusInternalServerError, 0, protocol.UsageSnapshot{}, err
	}

	endpoint := buildOpenAIChatURL(target.Provider.BaseURL)
	reqStart := time.Now()
	retries := max(0, cfg.Guardrails.MaxRetries)
	if len(target.Provider.EffectiveKeys()) > 1 {
		retries = 0
	}

	var resp *http.Response
	var reqErr error
	for try := 0; ; try++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return http.StatusBadRequest, 0, protocol.UsageSnapshot{}, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if isStream {
			httpReq.Header.Set("Accept", "text/event-stream")
		}
		// OpenAI-compatible endpoints default to Bearer when AuthType is unset,
		// while preserving explicit apiKey (x-api-key) or none.
		p := target.Provider
		if p.AuthType == "" {
			p.AuthType = "bearer"
		}
		applyProviderAuth(httpReq, p)

		resp, reqErr = client.Do(httpReq)
		if (reqErr == nil && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests) || try >= retries {
			break
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			resp = nil
		}
		select {
		case <-ctx.Done():
			return http.StatusGatewayTimeout, 0, protocol.UsageSnapshot{}, ctx.Err()
		case <-time.After(time.Duration(250*(try+1)) * time.Millisecond):
		}
	}
	if reqErr != nil {
		return http.StatusBadGateway, 0, protocol.UsageSnapshot{}, &keyUpstreamFailure{
			Status: 0,
			Err:    fmt.Errorf("upstream network error (%s): %w", target.Provider.ID, reqErr),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		msg := strings.TrimSpace(string(errBody))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return resp.StatusCode, 0, protocol.UsageSnapshot{}, &keyUpstreamFailure{
			Status:     resp.StatusCode,
			Body:       errBody,
			RetryAfter: resp.Header.Get("Retry-After"),
			Err:        fmt.Errorf("upstream %s HTTP %d: %s", target.Provider.ID, resp.StatusCode, msg),
		}
	}
	if keyID != "" && s.keyPool != nil {
		s.keyPool.ObserveRateLimitHeaders(target.Provider.ID, keyID, resp.Header)
		w.Header().Set("X-BYOM-Key", keyID)
	}

	if !isStream {
		ttft := time.Since(reqStart).Milliseconds()
		var oResp protocol.OpenAIResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&oResp); err != nil {
			return http.StatusBadGateway, ttft, protocol.UsageSnapshot{}, fmt.Errorf("decode openai unary response: %w", err)
		}
		if err := protocol.ValidateOpenAIUnary(&oResp); err != nil {
			return http.StatusBadGateway, ttft, protocol.UsageSnapshot{}, err
		}
		gResp, usage := protocol.OpenAIUnaryToGemini(&oResp, target.Ref)
		w.Header().Set("X-BYOM-Provider", target.Provider.ID)
		w.Header().Set("X-BYOM-Model", target.Model.ID)
		w.Header().Set("X-BYOM-Route", target.Reason)
		writeJSON(w, http.StatusOK, gResp)
		return http.StatusOK, ttft, usage, nil
	}

	return s.writeGeminiStreamResponse(w, reqStart, wantSSE, target, func(emit func(*protocol.GeminiResponse) error) (protocol.UsageSnapshot, error) {
		return protocol.StreamOpenAIToGemini(resp.Body, target.Ref, emit)
	})
}

func buildOpenAIResponsesURL(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(b, "/responses") {
		return b
	}
	if hasVersionedOrOpenAISuffix(b) {
		return b + "/responses"
	}
	return b + "/v1/responses"
}

func isOfficialOpenAIBase(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, "api.openai.com")
}

func isMetaModelAPIBase(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, "api.meta.ai")
}

func supportsResponsesNativeFeatures(baseURL string) bool {
	return isOfficialOpenAIBase(baseURL) || isMetaModelAPIBase(baseURL)
}

func derivePromptCacheKey(providerID, modelID string) string {
	sum := sha256.Sum256([]byte(providerID + ":" + modelID))
	return "agy-byom-" + hex.EncodeToString(sum[:8])
}

func (s *Server) executeResponsesTarget(
	ctx context.Context,
	w http.ResponseWriter,
	cfg config.Config,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
) (int, int64, protocol.UsageSnapshot, string, error) {
	return s.executeResponsesTargetWithClient(ctx, w, cfg, gReq, target, isStream, wantSSE, s.httpClient, "")
}

func (s *Server) executeResponsesTargetWithClient(
	ctx context.Context,
	w http.ResponseWriter,
	cfg config.Config,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
	client *http.Client,
	keyID string,
) (int, int64, protocol.UsageSnapshot, string, error) {
	if client == nil {
		client = s.httpClient
	}
	if target.Provider.AuthType != "chatgpt-oauth" {
		status, ttft, usage, err := s.executeResponsesOnce(ctx, w, cfg, gReq, target, isStream, wantSSE, auth.TokenInfo{}, false, client, keyID)
		return status, ttft, usage, keyID, err
	}

	// ChatGPT subscription: rotate across the account pool. Per-account
	// cooldowns absorb 429/auth failures WITHOUT tripping the provider
	// breaker while another account can still serve the request.
	excludeIDs := make(map[string]bool)
	var lastStatus int
	var lastErr error
	for attempt := 0; attempt < 32; attempt++ {
		ti, terr := s.siwc.SelectPoolCandidate(ctx, target.Provider.AccountID, target.Model.ID, excludeIDs)
		if terr != nil {
			var pe *auth.PoolExhaustedError
			if errors.As(terr, &pe) && (lastStatus == http.StatusTooManyRequests || len(excludeIDs) == 0) {
				// All accounts cooling down: surface 429 + earliest reset.
				return http.StatusTooManyRequests, 0, protocol.UsageSnapshot{}, "", pe
			}
			if len(excludeIDs) > 0 && lastErr != nil {
				// Every candidate failed this request: surface the last real
				// upstream error (keeps single-account 401 semantics).
				return lastStatus, 0, protocol.UsageSnapshot{}, "", lastErr
			}
			if errors.As(terr, &pe) {
				return http.StatusTooManyRequests, 0, protocol.UsageSnapshot{}, "", pe
			}
			return http.StatusUnauthorized, 0, protocol.UsageSnapshot{}, "", terr
		}
		status, ttft, usage, err := s.executeResponsesOnce(ctx, w, cfg, gReq, target, isStream, wantSSE, ti, true, client, "")
		if err == nil {
			s.siwc.MarkAccountSuccess(ti.Account.ID, target.Model.ID)
			return status, ttft, usage, ti.Account.ID, nil
		}
		if errors.Is(err, errStreamCommitted) || ctx.Err() != nil {
			// Headers already sent (or client gone): no failover possible.
			return status, ttft, usage, ti.Account.ID, err
		}
		lastStatus, lastErr = status, err
		var af *accountUpstreamFailure
		if errors.As(err, &af) {
			shouldFailover, _ := s.siwc.MarkAccountFailed(ti.Account.ID, target.Model.ID, af.Status, af.Body, af.RetryAfter)
			if !shouldFailover {
				// Request-scoped error (bad payload): identical on every
				// account — do not penalize or rotate.
				return status, ttft, usage, ti.Account.ID, err
			}
		} else {
			// Local failure (translation, decode): not the account's fault.
			return status, ttft, usage, ti.Account.ID, err
		}
		excludeIDs[ti.Account.ID] = true
	}
	if lastErr == nil {
		lastErr = errors.New("ChatGPT account pool exhausted")
		lastStatus = http.StatusTooManyRequests
	}
	return lastStatus, 0, protocol.UsageSnapshot{}, "", lastErr
}

// accountUpstreamFailure carries the raw upstream error body so the pool can
// classify cooldowns (Codex usage_limit_reached resets, Retry-After, …).
type accountUpstreamFailure struct {
	Status     int
	Body       []byte
	RetryAfter string
	Err        error
}

func (e *accountUpstreamFailure) Error() string { return e.Err.Error() }
func (e *accountUpstreamFailure) Unwrap() error { return e.Err }

// executeResponsesOnce performs ONE upstream attempt for a resolved token.
// For subscription accounts ti is the selected pool account; for plain
// openai-responses providers ti is zero and isSIWC is false.
func (s *Server) executeResponsesOnce(
	ctx context.Context,
	w http.ResponseWriter,
	cfg config.Config,
	gReq *protocol.GeminiRequest,
	target router.ResolvedTarget,
	isStream bool,
	wantSSE bool,
	ti auth.TokenInfo,
	isSIWC bool,
	client *http.Client,
	keyID string,
) (int, int64, protocol.UsageSnapshot, error) {
	if client == nil {
		client = s.httpClient
	}
	allowMaxEffort := isMetaModelAPIBase(target.Provider.BaseURL)
	officialOpenAI := isSIWC || supportsResponsesNativeFeatures(target.Provider.BaseURL)

	prov := target.Provider
	// The account's auth mode decides both the request dialect (Codex
	// backend vs SIWC) and the endpoint.
	var siwcToken, codexAccountID string
	isCodex := false
	if isSIWC {
		isCodex = ti.AuthMode == auth.AuthModeCodex
		siwcToken = ti.AccessToken
		codexAccountID = ti.ChatGPTAccountID
	}

	// OpenAI's official /v1/responses endpoint streams reliably and returns
	// full usage + encrypted reasoning on response.completed.
	rReq, err := protocol.GeminiToResponses(gReq, protocol.ResponsesOptions{
		TranslateOptions: protocol.TranslateOptions{
			Model:          target.Model,
			Stream:         isStream,
			EffortOverride: target.EffortOverride,
			PromptCache:    cfg.Routing.PromptCacheControl,
			SkipCache:      target.Reason == "background-guard",
			PromptCacheKey: derivePromptCacheKey(target.Provider.ID, target.Model.ID),
		},
		OfficialOpenAI: officialOpenAI,
		Subscription:   isSIWC && !isCodex,
		CodexBackend:   isCodex,
		AllowMaxEffort: allowMaxEffort,
	})
	if err != nil {
		return http.StatusBadRequest, 0, protocol.UsageSnapshot{}, err
	}
	payload, err := json.Marshal(rReq)
	if err != nil {
		return http.StatusInternalServerError, 0, protocol.UsageSnapshot{}, err
	}

	endpoint := buildOpenAIResponsesURL(prov.BaseURL)
	if isSIWC {
		prov.AuthType = "bearer"
		prov.APIKey = config.NewSecret(siwcToken)
		if isCodex {
			endpoint = s.siwc.CodexResponsesURL()
		} else {
			// The resource URL embeds the version prefix already (…/v1).
			endpoint = strings.TrimRight(s.siwc.ResourceURL(), "/") + "/responses"
		}
	} else if prov.AuthType == "" {
		prov.AuthType = "bearer"
	}

	reqStart := time.Now()
	retries := max(0, cfg.Guardrails.MaxRetries)
	if isSIWC || len(target.Provider.EffectiveKeys()) > 1 {
		// Account/key rotation handles transient failures; retrying the same
		// rate-limited credential only burns quota.
		retries = 0
	}
	refreshedOn401 := false
	var resp *http.Response
	var reqErr error
	for try := 0; ; try++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return http.StatusBadRequest, 0, protocol.UsageSnapshot{}, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if isStream || isCodex {
			httpReq.Header.Set("Accept", "text/event-stream")
		}
		if isCodex {
			auth.ApplyCodexHeaders(httpReq, codexAccountID, derivePromptCacheKey(target.Provider.ID, target.Model.ID))
		}
		applyProviderAuth(httpReq, prov)

		resp, reqErr = client.Do(httpReq)
		// A subscription token can be revoked server-side before its stated
		// expiry: force one refresh-token exchange and retry a single time.
		if reqErr == nil && resp.StatusCode == http.StatusUnauthorized && isSIWC && !refreshedOn401 {
			refreshedOn401 = true
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			resp = nil
			rti, terr := s.siwc.RefreshTokenForAccount(ctx, ti.Account.ID, siwcToken)
			if terr != nil {
				if isSIWC {
					return http.StatusUnauthorized, 0, protocol.UsageSnapshot{}, &accountUpstreamFailure{Status: http.StatusUnauthorized, Err: terr}
				}
				return http.StatusUnauthorized, 0, protocol.UsageSnapshot{}, terr
			}
			siwcToken = rti.AccessToken
			codexAccountID = rti.ChatGPTAccountID
			prov.APIKey = config.NewSecret(siwcToken)
			try-- // the auth retry does not consume an upstream retry slot
			continue
		}
		if (reqErr == nil && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests) || try >= retries {
			break
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			resp = nil
		}
		select {
		case <-ctx.Done():
			return http.StatusGatewayTimeout, 0, protocol.UsageSnapshot{}, ctx.Err()
		case <-time.After(time.Duration(250*(try+1)) * time.Millisecond):
		}
	}
	if reqErr != nil {
		netErr := fmt.Errorf("upstream network error (%s): %w", target.Provider.ID, reqErr)
		if isSIWC {
			return http.StatusBadGateway, 0, protocol.UsageSnapshot{}, &accountUpstreamFailure{Status: 0, Err: netErr}
		}
		return http.StatusBadGateway, 0, protocol.UsageSnapshot{}, &keyUpstreamFailure{Status: 0, Err: netErr}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		if isSIWC {
			return resp.StatusCode, 0, protocol.UsageSnapshot{}, &accountUpstreamFailure{
				Status:     resp.StatusCode,
				Body:       errBody,
				RetryAfter: resp.Header.Get("Retry-After"),
				Err:        auth.FormatSIWCError(resp.StatusCode, errBody),
			}
		}
		msg := strings.TrimSpace(string(errBody))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return resp.StatusCode, 0, protocol.UsageSnapshot{}, &keyUpstreamFailure{
			Status:     resp.StatusCode,
			Body:       errBody,
			RetryAfter: resp.Header.Get("Retry-After"),
			Err:        fmt.Errorf("upstream %s HTTP %d: %s", target.Provider.ID, resp.StatusCode, msg),
		}
	}

	if isSIWC {
		w.Header().Set("X-BYOM-Account", ti.Account.ID)
	} else if keyID != "" && s.keyPool != nil {
		s.keyPool.ObserveRateLimitHeaders(target.Provider.ID, keyID, resp.Header)
		w.Header().Set("X-BYOM-Key", keyID)
	}

	if !isStream {
		ttft := time.Since(reqStart).Milliseconds()
		var rResp *protocol.ResponsesObject
		if isCodex {
			// The Codex backend always streams, even for unary callers.
			collected, cerr := protocol.CollectResponsesSSE(resp.Body)
			if cerr != nil {
				return http.StatusBadGateway, ttft, protocol.UsageSnapshot{}, fmt.Errorf("collect codex responses stream: %w", cerr)
			}
			rResp = collected
		} else {
			var obj protocol.ResponsesObject
			if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&obj); err != nil {
				return http.StatusBadGateway, ttft, protocol.UsageSnapshot{}, fmt.Errorf("decode responses unary payload: %w", err)
			}
			rResp = &obj
		}
		gResp, usage, cerr := protocol.ResponsesUnaryToGemini(rResp, target.Ref, officialOpenAI)
		if cerr != nil {
			return http.StatusBadGateway, ttft, usage, cerr
		}
		w.Header().Set("X-BYOM-Provider", target.Provider.ID)
		w.Header().Set("X-BYOM-Model", target.Model.ID)
		w.Header().Set("X-BYOM-Route", target.Reason)
		writeJSON(w, http.StatusOK, gResp)
		return http.StatusOK, ttft, usage, nil
	}

	return s.writeGeminiStreamResponse(w, reqStart, wantSSE, target, func(emit func(*protocol.GeminiResponse) error) (protocol.UsageSnapshot, error) {
		return protocol.StreamResponsesToGemini(resp.Body, target.Ref, officialOpenAI, emit)
	})
}

func (s *Server) writeGeminiStreamResponse(
	w http.ResponseWriter,
	reqStart time.Time,
	wantSSE bool,
	target router.ResolvedTarget,
	run func(emit func(*protocol.GeminiResponse) error) (protocol.UsageSnapshot, error),
) (int, int64, protocol.UsageSnapshot, error) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-BYOM-Provider", target.Provider.ID)
	w.Header().Set("X-BYOM-Model", target.Model.ID)
	w.Header().Set("X-BYOM-Route", target.Reason)
	if wantSSE {
		w.Header().Set("Content-Type", "text/event-stream")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(http.StatusOK)

	var firstChunk bool
	var ttftMs int64
	var arrayStarted bool
	if !wantSSE {
		_, _ = io.WriteString(w, "[")
	}
	usage, streamErr := run(func(chunk *protocol.GeminiResponse) error {
		if !firstChunk {
			firstChunk = true
			ttftMs = time.Since(reqStart).Milliseconds()
		}
		b, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if wantSSE {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return err
			}
		} else {
			if arrayStarted {
				if _, err := io.WriteString(w, ",\n"); err != nil {
					return err
				}
			}
			arrayStarted = true
			if _, err := w.Write(b); err != nil {
				return err
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	})
	if !wantSSE && streamErr == nil {
		_, _ = io.WriteString(w, "]")
		if flusher != nil {
			flusher.Flush()
		}
	}
	if streamErr != nil {
		return http.StatusOK, ttftMs, usage, fmt.Errorf("%w: %v", errStreamCommitted, streamErr)
	}
	return http.StatusOK, ttftMs, usage, nil
}

func applyProviderAuth(req *http.Request, p config.ProviderConfig) {
	// Apply custom headers first so explicit AuthType / APIKey cannot be silently overridden.
	for k, v := range p.CustomHeaders {
		tk := strings.TrimSpace(k)
		if tk == "" || strings.EqualFold(tk, "host") || strings.EqualFold(tk, "content-length") {
			continue
		}
		req.Header.Set(tk, v)
	}
	key := p.APIKey.Expose()
	if key != "" {
		switch p.AuthType {
		case "bearer":
			req.Header.Set("Authorization", "Bearer "+key)
		case "none":
			// no auth header
		default:
			req.Header.Set("x-api-key", key)
		}
	}
}

func redactProviderSecrets(input string, p config.ProviderConfig) string {
	secrets := make([]config.SecretString, 0, 1+len(p.Keys)+len(p.CustomHeaders))
	secrets = append(secrets, p.APIKey)
	for _, k := range p.Keys {
		if !k.APIKey.IsEmpty() {
			secrets = append(secrets, k.APIKey)
		}
	}
	for _, v := range p.CustomHeaders {
		if len(strings.TrimSpace(v)) >= 6 {
			secrets = append(secrets, config.NewSecret(v))
		}
	}
	return config.RedactText(input, secrets...)
}

// sanitizeTelemetryError strips echoed upstream request/JSON bodies before persisting
// errors to metrics.json so prompt or tool content never leaks into telemetry.
func sanitizeTelemetryError(statusCode int, safeErr string) string {
	if safeErr == "" {
		return ""
	}
	if strings.Contains(safeErr, "stream already committed") {
		return "stream interrupted mid-response"
	}
	if strings.Contains(safeErr, "upstream network error") {
		return "upstream network error"
	}
	if statusCode >= 400 {
		return fmt.Sprintf("upstream HTTP %d", statusCode)
	}
	if len(safeErr) > 120 {
		return safeErr[:120]
	}
	return safeErr
}

func writeGeminiError(w http.ResponseWriter, code int, msg string) {
	status := "INTERNAL"
	switch code {
	case http.StatusBadRequest:
		status = "INVALID_ARGUMENT"
	case http.StatusUnauthorized, http.StatusForbidden:
		status = "PERMISSION_DENIED"
	case http.StatusNotFound:
		status = "NOT_FOUND"
	case http.StatusTooManyRequests:
		status = "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		status = "UNAVAILABLE"
	}
	writeJSON(w, code, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
			"status":  status,
		},
	})
}

func newRequestID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "req_" + hex.EncodeToString(b[:])
}

func resolveLoggedEffort(gReq *protocol.GeminiRequest, target router.ResolvedTarget) string {
	if target.EffortOverride != "" {
		return target.EffortOverride
	}
	if gReq != nil && gReq.GenerationConfig != nil && gReq.GenerationConfig.ThinkingConfig != nil {
		if lvl := strings.ToLower(strings.TrimSpace(gReq.GenerationConfig.ThinkingConfig.ThinkingLevel)); lvl != "" {
			return lvl
		}
	}
	if target.Model.Thinking.DefaultLevel != "" {
		return target.Model.Thinking.DefaultLevel
	}
	return "high"
}
