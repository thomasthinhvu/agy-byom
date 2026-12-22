package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestKiroAPIKeyAuthAndModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("X-Amz-Target") == "AmazonCodeWhispererService.GetProfile":
			writeJSONTest(w, map[string]any{"profile": map[string]string{"arn": "arn:aws:codewhisperer:us-east-1:1:profile/ABC"}})
		case strings.HasSuffix(r.URL.Path, "/List-Available-Models"):
			if r.URL.Query().Get("profileArn") != "arn:aws:codewhisperer:us-east-1:1:profile/ABC" {
				t.Errorf("profileArn missing from models query: %s", r.URL.RawQuery)
			}
			writeJSONTest(w, map[string]any{
				"models": []map[string]any{
					{"modelId": "claude-sonnet-4.5", "modelName": "Claude Sonnet 4.5", "supportedInputTypes": []string{"TEXT", "IMAGE"},
						"tokenLimits": map[string]int{"maxInputTokens": 200000, "maxOutputTokens": 64000}},
					{"modelId": "auto", "modelName": "Auto", "supportedInputTypes": []string{"TEXT"}},
				},
				"defaultModel": map[string]string{"modelId": "auto"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oldURL := kiroManagementURL
	kiroManagementURL = func(string) string { return srv.URL + "/" }
	defer func() { kiroManagementURL = oldURL }()

	a, err := KiroAuthFor(context.Background(), "ksk_test_key", false)
	if err != nil {
		t.Fatal(err)
	}
	if a.TokenType != "API_KEY" || a.Profile == "" || a.Region != "us-east-1" {
		t.Fatalf("auth = %+v", a)
	}
	models, err := KiroModels(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "auto" {
		t.Fatalf("models = %+v", models)
	}
	if models[1].Context != 200000 {
		t.Fatalf("model limits = %+v", models[1])
	}
}

func TestKiroSocialRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["refreshToken"] != "old-refresh" {
			t.Errorf("refreshToken = %q", in["refreshToken"])
		}
		writeJSONTest(w, map[string]any{"accessToken": "new-access", "refreshToken": "new-refresh", "expiresIn": 3600})
	}))
	defer srv.Close()
	oldURL := kiroRefreshURL
	kiroRefreshURL = func(string) string { return srv.URL }
	defer func() { kiroRefreshURL = oldURL }()

	c, err := refreshKiro(context.Background(), kiroCred{method: "social", refresh: "old-refresh", region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	if c.access != "new-access" || c.refresh != "new-refresh" || !c.fresh() || time.Until(c.expires) < 30*time.Minute {
		t.Fatalf("refreshed = %+v", c)
	}
}

func TestKiroRegion(t *testing.T) {
	for _, tc := range []struct{ profile, signedIn, want string }{
		{"arn:aws:codewhisperer:eu-central-1:1:profile/x", "us-east-1", "eu-central-1"},
		{"", "eu-west-1", "eu-central-1"},
		{"", "ap-southeast-1", "us-east-1"},
		{"arn:aws:codewhisperer:us-west-2:1:profile/x", "", "us-west-2"},
	} {
		if got := kiroRegion(tc.profile, tc.signedIn); got != tc.want {
			t.Fatalf("kiroRegion(%q,%q) = %q, want %q", tc.profile, tc.signedIn, got, tc.want)
		}
	}
}

func writeJSONTest(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
