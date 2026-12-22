package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKiroUsageReportsCredits(t *testing.T) {
	dir := t.TempDir()
	oldPath := kiroAccountPath
	kiroAccountPath = filepath.Join(dir, "kiro-auth-token.json")
	t.Cleanup(func() {
		kiroAccountPath = oldPath
		clearKiroAuthCache()
	})
	saved := kiroSaved{AccessToken: "at", RefreshToken: "rt", ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		AuthMethod: "social", Provider: "Google", ProfileArn: "arn:aws:codewhisperer:us-east-1:1:profile/P"}
	b, _ := json.Marshal(saved)
	if err := os.WriteFile(kiroAccountPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	clearKiroAuthCache()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/Get-Usage-Limits") {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("profileArn") != saved.ProfileArn || q.Get("resourceType") != "CREDIT" || q.Get("isEmailRequired") != "true" {
			t.Errorf("usage query = %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"subscriptionInfo": map[string]string{"subscriptionTitle": "KIRO PRO"},
			"userInfo":         map[string]string{"email": "me@example.com"},
			"usageBreakdownList": []map[string]any{{
				"displayNamePlural":         "Credits",
				"resourceType":              "CREDIT",
				"currentUsageWithPrecision": 158.12,
				"usageLimitWithPrecision":   1000,
				"nextDateReset":             1.7987616e9,
			}},
			"nextDateReset": 1.7987616e9,
		})
	}))
	defer srv.Close()
	oldURL := kiroManagementURL
	kiroManagementURL = func(string) string { return srv.URL + "/" }
	t.Cleanup(func() { kiroManagementURL = oldURL })

	acct, err := KiroUsage(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "me@example.com" || acct.Plan != "Kiro Pro" || acct.Method != "Google" {
		t.Errorf("account = %+v", acct)
	}
	if acct.CreditsUsed != 158.12 || acct.CreditsLimit != 1000 || acct.Unit != "credits" {
		t.Errorf("credits = %+v", acct)
	}
	if want := time.Unix(1798761600, 0).UTC(); acct.ResetsAt == nil || !acct.ResetsAt.Equal(want) {
		t.Errorf("resets at = %v, want %s", acct.ResetsAt, want)
	}
}
