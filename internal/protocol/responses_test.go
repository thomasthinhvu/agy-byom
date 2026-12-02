package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agy-byom/internal/config"
)

func TestGeminiToResponsesAndSubscriptionMode(t *testing.T) {
	req := &GeminiRequest{
		SystemInstruction: &GeminiContent{
			Parts: []GeminiPart{{Text: "Be concise."}},
		},
		Tools: []GeminiTool{{
			FunctionDeclarations: []GeminiFunctionDeclaration{{
				Name:        "read_file",
				Description: "Reads a file",
				Parameters: map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"paths": map[string]any{
							"type":     "ARRAY",
							"minItems": "1",
							"items":    map[string]any{"type": "STRING"},
						},
					},
				},
			}},
		}},
		Contents: []GeminiContent{{
			Role:  "user",
			Parts: []GeminiPart{{Text: "Read go.mod"}},
		}},
	}

	opts := ResponsesOptions{
		TranslateOptions: TranslateOptions{
			Model: config.ModelConfig{
				ID:            "gpt-5.4",
				Reasoning:     true,
				SupportsTools: true,
				MaxTokens:     32768,
				DefaultMaxOut: 16384,
				Thinking:      config.ThinkingConfig{DefaultLevel: "high"},
			},
			Stream:         true,
			PromptCache:    true,
			PromptCacheKey: "agy-byom-cache-1",
		},
		OfficialOpenAI: true,
		Subscription:   true,
	}

	out, err := GeminiToResponses(req, opts)
	if err != nil {
		t.Fatalf("GeminiToResponses: %v", err)
	}
	if out.Instructions != "" {
		t.Fatalf("expected empty instructions in subscription mode, got %q", out.Instructions)
	}
	if out.MaxOutputTokens != 0 {
		t.Fatalf("expected omitted max_output_tokens in subscription mode, got %d", out.MaxOutputTokens)
	}
	if out.PromptCacheKey != "agy-byom-cache-1" {
		t.Fatalf("expected prompt_cache_key preserved, got %q", out.PromptCacheKey)
	}
	if out.Reasoning == nil || out.Reasoning.Effort != "high" {
		t.Fatalf("expected reasoning effort high, got %+v", out.Reasoning)
	}
	firstMsg, ok := out.Input[0].(ResponsesInputMessage)
	if !ok || firstMsg.Role != "developer" || firstMsg.Content != "Be concise." {
		t.Fatalf("expected leading developer message, got %+v", out.Input[0])
	}
	if len(out.Tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(out.Tools))
	}
	props := out.Tools[0].Parameters["properties"].(map[string]any)
	paths := props["paths"].(map[string]any)
	if minItems, ok := paths["minItems"].(int64); !ok || minItems != 1 {
		t.Fatalf("expected minItems normalized to int64(1), got %T(%v)", paths["minItems"], paths["minItems"])
	}
}

func TestStreamResponsesToGeminiWithReasoningReplay(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		`data: {"type":"response.reasoning_summary_text.delta","delta":"Checking file"}`,
		`data: {"type":"response.output_text.delta","delta":"Let me read it."}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"enc_abc"},{"type":"function_call","call_id":"call_9","name":"read_file","arguments":"{\"path\":\"go.mod\"}"}],"usage":{"input_tokens":1000,"output_tokens":120,"input_tokens_details":{"cached_tokens":800},"output_tokens_details":{"reasoning_tokens":50}}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	var chunks []*GeminiResponse
	usage, err := StreamResponsesToGemini(strings.NewReader(sse), "openai/gpt-5.4", true, func(c *GeminiResponse) error {
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamResponsesToGemini: %v", err)
	}
	if usage.InputTokens != 200 || usage.CacheReadTokens != 800 || usage.OutputTokens != 120 || usage.ThoughtTokens != 50 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	var foundSig string
	var foundTool string
	for _, ch := range chunks {
		for _, cand := range ch.Candidates {
			if cand.Content == nil {
				continue
			}
			for _, p := range cand.Content.Parts {
				if p.FunctionCall != nil {
					foundTool = p.FunctionCall.Name
					foundSig = p.ThoughtSignature
				}
			}
		}
	}
	if foundTool != "read_file" {
		t.Fatalf("expected tool read_file, got %q", foundTool)
	}
	if foundSig != PlaceholderThoughtSignature {
		t.Fatalf("expected placeholder thought signature, got %q", foundSig)
	}
	replayReq := &GeminiRequest{Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "continue"}}}, {Role: "model", Parts: []GeminiPart{{FunctionCall: &GeminiFunctionCall{ID: "call_9", Name: "read_file", Args: map[string]any{"path": "go.mod"}}}}}, {Role: "user", Parts: []GeminiPart{{FunctionResponse: &GeminiFunctionResponse{ID: "call_9", Name: "read_file", Response: map[string]any{"output": "ok"}}}}}}}
	replayed, err := GeminiToResponses(replayReq, ResponsesOptions{TranslateOptions: TranslateOptions{Model: config.ModelConfig{ID: "gpt-5.4", SupportsTools: true}}})
	if err != nil {
		t.Fatal(err)
	}
	rawReplay, _ := json.Marshal(replayed.Input)
	if !strings.Contains(string(rawReplay), "enc_abc") || !strings.Contains(string(rawReplay), "call_9") {
		t.Fatalf("cached replay did not restore encrypted reasoning/call id: %s", rawReplay)
	}
}

func TestResponsesDedupesReplayedMessageAndSanitizesOrphans(t *testing.T) {
	replaySig := encodeResponsesReplaySig(
		json.RawMessage(`{"type":"function_call","call_id":"call_ok","name":"read_file","arguments":"{\"path\":\"a.go\"}"}`),
		[]json.RawMessage{
			json.RawMessage(`{"type":"reasoning","id":"rs_1","encrypted_content":"enc_1"}`),
			json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking file..."}]}`),
		},
	)
	req := &GeminiRequest{
		Contents: []GeminiContent{
			{Role: "user", Parts: []GeminiPart{{Text: "Inspect a.go"}}},
			{Role: "model", Parts: []GeminiPart{
				{Text: "Checking file..."},
				{ThoughtSignature: replaySig, FunctionCall: &GeminiFunctionCall{ID: "call_ok", Name: "read_file", Args: map[string]any{"path": "a.go"}}},
				// Orphan tool call (no matching FunctionResponse)
				{FunctionCall: &GeminiFunctionCall{ID: "call_orphan", Name: "run_cmd", Args: map[string]any{}}},
			}},
			{Role: "user", Parts: []GeminiPart{
				{FunctionResponse: &GeminiFunctionResponse{ID: "call_ok", Name: "read_file", Response: map[string]any{"output": "package a"}}},
				{FunctionResponse: &GeminiFunctionResponse{ID: "call_ghost", Name: "ghost", Response: map[string]any{"output": "nope"}}},
			}},
		},
	}
	out, err := GeminiToResponses(req, ResponsesOptions{
		TranslateOptions: TranslateOptions{Model: config.ModelConfig{ID: "gpt-5.4", SupportsTools: true}},
		OfficialOpenAI:   true,
	})
	if err != nil {
		t.Fatalf("GeminiToResponses: %v", err)
	}
	raw, _ := json.Marshal(out.Input)
	s := string(raw)
	if strings.Count(s, "Checking file...") != 1 {
		t.Fatalf("expected assistant message once (not duplicated), got input: %s", s)
	}
	if strings.Contains(s, "call_orphan") || strings.Contains(s, "call_ghost") {
		t.Fatalf("expected orphan tool calls/outputs stripped, got input: %s", s)
	}
	if !strings.Contains(s, "call_ok") {
		t.Fatalf("expected valid call_ok preserved, got input: %s", s)
	}

	// Verify incomplete max_output_tokens preserves generated text
	incResp, _, err := ResponsesUnaryToGemini(&ResponsesObject{
		ID:                "resp_inc",
		Status:            "incomplete",
		IncompleteDetails: &ResponsesIncompleteInfo{Reason: "max_output_tokens"},
		Output: []json.RawMessage{
			json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Partial answer"}]}`),
		},
	}, "openai/gpt-5.4", true)
	if err != nil {
		t.Fatalf("incomplete max_output_tokens should not error: %v", err)
	}
	if incResp.Candidates[0].FinishReason != "MAX_TOKENS" {
		t.Fatalf("expected MAX_TOKENS, got %q", incResp.Candidates[0].FinishReason)
	}
	if len(incResp.Candidates[0].Content.Parts) != 1 || incResp.Candidates[0].Content.Parts[0].Text != "Partial answer" {
		t.Fatalf("expected partial text preserved, got %+v", incResp.Candidates[0].Content.Parts)
	}
}

func TestResponsesReplayCacheEligibility(t *testing.T) {
	cases := []struct {
		name     string
		official bool
		prefix   []json.RawMessage
		want     bool
	}{
		{name: "nonofficial", official: false, prefix: []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"secret"}`)}},
		{name: "empty prefix", official: true},
		{name: "empty encrypted content", official: true, prefix: []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":""}`)}},
		{name: "valid official encrypted reasoning", official: true, prefix: []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"secret"}`)}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewReplayCache(16, 1<<20, time.Hour)
			output := append([]json.RawMessage(nil), tc.prefix...)
			output = append(output, json.RawMessage(`{"type":"function_call","call_id":"call_cache_test","name":"tool","arguments":"{}"}`))
			resp := &ResponsesObject{Status: "completed", Output: output}
			if _, _, err := extractResponsesCompletedParts(resp, tc.official, false, cache); err != nil {
				t.Fatal(err)
			}
			_, ok := cache.lookupResponses("call_cache_test", "tool", map[string]any{})
			if ok != tc.want {
				t.Fatalf("cache hit=%v, want %v", ok, tc.want)
			}
		})
	}
}

func TestResponsesAllowMaxEffort(t *testing.T) {
	req := &GeminiRequest{
		Contents: []GeminiContent{{Role: "user", Parts: []GeminiPart{{Text: "hi"}}}},
	}
	model := config.ModelConfig{
		ID:        "muse-spark-1.3",
		Reasoning: true,
		Thinking:  config.ThinkingConfig{Mode: "anthropic-adaptive", DefaultLevel: "max"},
	}

	openAIOut, err := GeminiToResponses(req, ResponsesOptions{
		TranslateOptions: TranslateOptions{Model: model},
		OfficialOpenAI:   true,
	})
	if err != nil {
		t.Fatalf("GeminiToResponses(openai) error: %v", err)
	}
	if openAIOut.Reasoning == nil || openAIOut.Reasoning.Effort != "xhigh" {
		t.Fatalf("expected OpenAI max effort clamped to xhigh, got %+v", openAIOut.Reasoning)
	}

	metaOut, err := GeminiToResponses(req, ResponsesOptions{
		TranslateOptions: TranslateOptions{Model: model, PromptCache: true, PromptCacheKey: "meta-key"},
		OfficialOpenAI:   true,
		AllowMaxEffort:   true,
	})
	if err != nil {
		t.Fatalf("GeminiToResponses(meta) error: %v", err)
	}
	if metaOut.Reasoning == nil || metaOut.Reasoning.Effort != "max" {
		t.Fatalf("expected Meta max effort preserved, got %+v", metaOut.Reasoning)
	}
	if len(metaOut.Include) != 1 || metaOut.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("expected reasoning.encrypted_content included, got %v", metaOut.Include)
	}
}
