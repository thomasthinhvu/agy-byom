package server

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"agy-byom/internal/config"
	"agy-byom/internal/telemetry"
)

func newBrowserGuardServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	store, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	srv := New(store, telemetry.NewStore(filepath.Join(dir, "data")))
	// Local stub CloudCode upstream: guard tests must never reach Google.
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(mock.Close)
	srv.cloudCode.overrideURL = mock.URL
	return srv
}

// Shared browser-origin policy matrix, exercised on wire-proxy, catch-all
// CloudCode and admin routes. Host defaults to 127.0.0.1:24180.
func TestBrowserGuardPolicy(t *testing.T) {
	cases := []struct {
		name         string
		host         string
		origin       string
		secFetchSite string
		wantBlocked  bool
	}{
		{"non-browser client", "", "", "", false},
		{"cross-origin https", "", "https://evil.example", "", true},
		{"cross-site fetch metadata without origin", "", "", "cross-site", true},
		{"other localhost port origin", "", "http://localhost:8080", "", true},
		{"same-site other port", "", "http://localhost:3000", "same-site", true},
		{"same-origin", "", "http://127.0.0.1:24180", "", false},
		{"same-origin with same-origin fetch metadata", "", "http://127.0.0.1:24180", "same-origin", false},
		{"same-origin uppercase scheme overrides cross-site label", "", "HTTP://127.0.0.1:24180", "cross-site", false},
		{"null origin", "", "null", "", true},
		{"vscode-file origin", "", "vscode-file://vscode-app", "", false},
		{"vscode-webview origin", "", "vscode-webview://abc123", "", false},
		{"chrome-extension origin", "", "chrome-extension://abcdefg", "", true},
		{"moz-extension origin", "", "moz-extension://abcdefg", "", true},
		{"fetch metadata none", "", "", "none", false},
		{"fetch metadata same-origin without origin", "", "", "same-origin", false},
		{"https origin on plain http", "", "https://127.0.0.1:24180", "", true},
		{"cross-origin localhost scheme-relative host", "", "http://127.0.0.1:9999", "", true},
		{"safari-web-extension origin", "", "safari-web-extension://x", "", true},
		{"file origin", "", "file://", "", true},
		{"app origin", "", "app://x", "", true},
		{"rebound same-origin Host", "rebind.example:24180", "http://rebind.example:24180", "same-origin", true},
		{"rebound Host with fetch metadata only", "rebind.example:24180", "", "same-origin", true},
		{"localhost same-origin", "localhost:24180", "http://localhost:24180", "same-origin", false},
		{"ipv6 loopback same-origin", "[::1]:24180", "http://[::1]:24180", "same-origin", false},
	}

	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"proxy POST", http.MethodPost, "/v1beta/models/some-model:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{"proxy GET models", http.MethodGet, "/v1beta/models", ""},
		{"cloudcode POST", http.MethodPost, "/v1internal:fetchAvailableModels", `{}`},
		{"admin GET", http.MethodGet, "/api/v1/overview", ""},
	}
	for _, route := range routes {
		for _, tc := range cases {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				srv := newBrowserGuardServer(t)
				var body *strings.Reader
				if route.body != "" {
					body = strings.NewReader(route.body)
				} else {
					body = strings.NewReader("")
				}
				req := httptest.NewRequest(route.method, route.path, body)
				req.Host = "127.0.0.1:24180"
				if tc.host != "" {
					req.Host = tc.host
				}
				if route.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				if tc.origin != "" {
					req.Header.Set("Origin", tc.origin)
				}
				if tc.secFetchSite != "" {
					req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
				}
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				if tc.wantBlocked && rec.Code != http.StatusForbidden {
					t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
				}
				if !tc.wantBlocked && rec.Code == http.StatusForbidden {
					t.Fatalf("expected pass-through, got 403: %s", rec.Body.String())
				}
				if rec.Header().Get("Access-Control-Allow-Origin") != "" && strings.HasPrefix(route.path, "/v1beta/") {
					t.Fatalf("proxy routes must not set CORS headers")
				}
			})
		}
	}
}

func TestBrowserGuardSameOriginTLS(t *testing.T) {
	srv := newBrowserGuardServer(t)

	// https Origin matching Host is same-origin only over TLS.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	req.Host = "127.0.0.1:24180"
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://127.0.0.1:24180")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("same-origin TLS Origin rejected: %s", rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://127.0.0.1:24180" {
		t.Fatalf("expected ACAO echo for same-origin TLS Origin, got %q", got)
	}

	// http Origin while the request arrived over TLS is still same-origin by
	// definition (scheme http is always accepted against Host).
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	req2.Host = "localhost:24180"
	req2.TLS = &tls.ConnectionState{}
	req2.Header.Set("Origin", "http://localhost:24180")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code == http.StatusForbidden {
		t.Fatalf("same-origin http Origin rejected on TLS request: %s", rec2.Body.String())
	}
}

// DNS rebinding: the page controls Host, so a same-origin Origin/Host pair on
// a non-loopback Host must be rejected on every guarded route, even with a
// Sec-Fetch-Site: same-origin label.
func TestBrowserGuardDNSRebinding(t *testing.T) {
	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"proxy", http.MethodGet, "/v1beta/models", ""},
		{"cloudcode catch-all", http.MethodPost, "/v1internal:fetchAvailableModels", `{}`},
		{"admin", http.MethodGet, "/api/v1/overview", ""},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			srv := newBrowserGuardServer(t)
			req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
			req.Host = "rebind.example:24180"
			req.Header.Set("Origin", "http://rebind.example:24180")
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			if route.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for rebound Host, got %d: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "non-loopback Host") {
				t.Fatalf("expected non-loopback Host reason, got: %s", rec.Body.String())
			}
		})
	}
}

// Non-browser clients (no Origin, no Sec-Fetch-Site) keep skipping the Host
// check on proxy and CloudCode routes: IDE traffic may carry a googleapis.com
// Host via the local TLS cert / cloud_code_endpoint.
func TestBrowserGuardNonBrowserHostSkipsCheck(t *testing.T) {
	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"proxy", http.MethodGet, "/v1beta/models", ""},
		{"cloudcode catch-all", http.MethodPost, "/v1internal:fetchAvailableModels", `{}`},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			srv := newBrowserGuardServer(t)
			req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
			req.Host = "daily-cloudcode-pa.googleapis.com"
			if route.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code == http.StatusForbidden {
				t.Fatalf("non-browser googleapis Host must pass, got 403: %s", rec.Body.String())
			}
		})
	}
}

func TestBrowserGuardProxyOptions(t *testing.T) {
	srv := newBrowserGuardServer(t)

	// OPTIONS preflight from a rejected origin gets 403 and no CORS headers.
	req := httptest.NewRequest(http.MethodOptions, "/v1beta/models/x:generateContent", nil)
	req.Host = "127.0.0.1:24180"
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on rejected preflight, got %d", rec.Code)
	}
	for _, h := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers"} {
		if rec.Header().Get(h) != "" {
			t.Fatalf("proxy preflight must not set %s", h)
		}
	}

	// No Host check on proxy routes: a non-loopback Host without browser
	// headers still passes (IDE clients may present a googleapis.com Host).
	req2 := httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	req2.Host = "generativelanguage.googleapis.com"
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected non-browser googleapis Host to pass, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestBrowserGuardCatchAllRoutes(t *testing.T) {
	srv := newBrowserGuardServer(t)
	for _, path := range []string{"/v1internal:fetchAvailableModels", "/v1alpha:fetchConfig"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Host = "127.0.0.1:24180"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on browser cross-origin %s, got %d", path, rec.Code)
		}
	}

	// gRPC branch guarded too (application/grpc content type).
	req := httptest.NewRequest(http.MethodPost, "/google.internal.cloud.code.v1internal.VoiceService/StreamVoice", strings.NewReader(""))
	req.Host = "127.0.0.1:24180"
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on browser cross-origin gRPC path, got %d", rec.Code)
	}

	// The static root JSON stays reachable from browsers (no credentials).
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Host = "127.0.0.1:24180"
	req2.Header.Set("Origin", "https://evil.example")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected root JSON to stay public, got %d", rec2.Code)
	}
}

func TestAdminContentTypeGate(t *testing.T) {
	cases := []struct {
		name        string
		method      string
		body        string
		contentType string
		wantStatus  int
	}{
		{"POST body without content type", http.MethodPost, `{}`, "", http.StatusUnsupportedMediaType},
		{"POST body text/plain", http.MethodPost, `{}`, "text/plain", http.StatusUnsupportedMediaType},
		{"POST body multipart", http.MethodPost, `--x`, "multipart/form-data; boundary=x", http.StatusUnsupportedMediaType},
		{"POST json", http.MethodPost, `{}`, "application/json", http.StatusOK},
		{"POST json with charset", http.MethodPost, `{}`, "application/json; charset=utf-8", http.StatusOK},
		{"DELETE without body or content type", http.MethodDelete, "", "", http.StatusOK},
		{"POST empty body without content type", http.MethodPost, "", "", http.StatusOK},
		{"POST empty body with text/plain", http.MethodPost, "", "text/plain", http.StatusUnsupportedMediaType},
		{"PUT body without content type", http.MethodPut, `{}`, "", http.StatusUnsupportedMediaType},
		{"PATCH body without content type", http.MethodPatch, `{}`, "", http.StatusUnsupportedMediaType},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newBrowserGuardServer(t)
			// Exercise the guard itself so route-level method restrictions
			// (e.g. POST-only endpoints) do not mask the Content-Type gate.
			handler := srv.protectAdminAPI(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			})
			req := httptest.NewRequest(tc.method, "/api/v1/metrics/reset", strings.NewReader(tc.body))
			req.Host = "127.0.0.1:24180"
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("expected %d, got %d: %s", tc.wantStatus, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAdminChunkedBodyRequiresJSONContentType(t *testing.T) {
	srv := newBrowserGuardServer(t)
	// Transfer-Encoding: chunked with unknown length must still require JSON.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/metrics/reset", strings.NewReader(`{}`))
	req.Host = "127.0.0.1:24180"
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for chunked body without Content-Type, got %d", rec.Code)
	}
}

func TestAdminACAOOnlyForSameOrigin(t *testing.T) {
	cases := []struct {
		name     string
		origin   string
		wantACAO string
	}{
		{"same-origin", "http://127.0.0.1:24180", "http://127.0.0.1:24180"},
		{"no origin", "", ""},
		{"vscode-file", "vscode-file://vscode-app", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newBrowserGuardServer(t)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
			req.Host = "127.0.0.1:24180"
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code == http.StatusForbidden {
				t.Fatalf("unexpected 403: %s", rec.Body.String())
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != tc.wantACAO {
				t.Fatalf("ACAO = %q, want %q", got, tc.wantACAO)
			}
		})
	}

	// The old bypass (other localhost port) is now rejected outright.
	srv := newBrowserGuardServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	req.Host = "127.0.0.1:24180"
	req.Header.Set("Origin", "http://localhost:8080")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for other-port localhost Origin, got %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("rejected request must not echo ACAO, got %q", got)
	}
}
