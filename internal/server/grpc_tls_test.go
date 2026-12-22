package server

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agy-byom/internal/config"
	"agy-byom/internal/telemetry"
)

func TestDualListenerPlainHTTPAndFullDuplexTLSGRPC(t *testing.T) {
	// Mock HTTP/2 gRPC upstream (simulates Cloud Code voice-rap StreamVoice)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2 upstream request, got HTTP/%d.%d", r.ProtoMajor, r.ProtoMinor)
		}
		if r.Header.Get("Content-Type") != "application/grpc" {
			t.Errorf("expected application/grpc content-type, got %q", r.Header.Get("Content-Type"))
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Add("Trailer", "Grpc-Status")
		w.Header().Add("Trailer", "Grpc-Message")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}

		// Read first frame BEFORE request body closes (verifies full-duplex streaming).
		buf := make([]byte, 64)
		n, err := r.Body.Read(buf)
		if err != nil && err != io.EOF {
			t.Errorf("read first request frame: %v", err)
			return
		}
		_, _ = w.Write([]byte("echo:" + string(buf[:n])))
		if flusher != nil {
			flusher.Flush()
		}

		// Wait for client half-close.
		rest, _ := io.ReadAll(r.Body)
		if len(rest) > 0 {
			_, _ = w.Write([]byte("+" + string(rest)))
			if flusher != nil {
				flusher.Flush()
			}
		}

		w.Header().Set("Grpc-Status", "0")
		w.Header().Set("Grpc-Message", "ok")
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	dir := t.TempDir()
	fakeSysCA := filepath.Join(dir, "sys-ca.pem")
	if err := os.WriteFile(fakeSysCA, []byte("# sys\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", fakeSysCA)

	store, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	srv := New(store, telemetry.NewStore(filepath.Join(dir, "data")))
	srv.cloudCode.dailyURL = upstream.URL
	srv.cloudCode.prodURL = upstream.URL
	// Trust mock upstream's self-signed TLS cert on srv.httpClient.
	if tr, ok := srv.httpClient.Transport.(*http.Transport); ok {
		tr.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig
	}

	tlsCfg, certPaths, err := LoadDualTLSConfig(dir)
	if err != nil {
		t.Fatalf("LoadDualTLSConfig: %v", err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dualLn := WrapDualListener(rawLn, tlsCfg)
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = httpSrv.Serve(dualLn) }()
	defer httpSrv.Close()

	addr := rawLn.Addr().String()

	// 1. Plain HTTP works on the exact same port.
	plainResp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("plain HTTP GET /healthz: %v", err)
	}
	plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on plain HTTP, got %d", plainResp.StatusCode)
	}

	// 2. HTTP/2 TLS gRPC bidi stream works on the exact same port using local CA bundle.
	caPEM, err := os.ReadFile(certPaths.CACert)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)

	h2Client := &http.Client{
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				NextProtos: []string{"h2"},
			},
		},
	}

	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, "https://"+addr+"/google.internal.cloud.code.v1internal.VoiceService/StreamVoice", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")

	go func() {
		_, _ = pw.Write([]byte("chunk1"))
	}()

	resp, err := h2Client.Do(req)
	if err != nil {
		t.Fatalf("HTTP/2 TLS gRPC request: %v", err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("expected HTTP/2 response, got HTTP/%d.%d", resp.ProtoMajor, resp.ProtoMinor)
	}

	// Read echo of chunk1 BEFORE closing pw (proves bidirectional streaming!).
	first := make([]byte, 32)
	n, err := resp.Body.Read(first)
	if err != nil && err != io.EOF {
		t.Fatalf("read first streamed response chunk: %v", err)
	}
	if !strings.Contains(string(first[:n]), "echo:chunk1") {
		t.Fatalf("expected echo:chunk1 while request still open, got %q", string(first[:n]))
	}

	_, _ = pw.Write([]byte("chunk2"))
	_ = pw.Close()

	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read remaining response: %v", err)
	}
	if !strings.Contains(string(first[:n])+string(rest), "+chunk2") {
		t.Fatalf("expected +chunk2 in response, got %q", string(first[:n])+string(rest))
	}
	if got := resp.Trailer.Get("Grpc-Status"); got != "0" {
		t.Fatalf("expected Grpc-Status=0 trailer, got %q", got)
	}
	if got := resp.Trailer.Get("Grpc-Message"); got != "ok" {
		t.Fatalf("expected Grpc-Message=ok trailer, got %q", got)
	}
}
