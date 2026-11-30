package controlplane

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestConfigFromEnv(t *testing.T) {
	base := map[string]string{"BUNNY_DATABASE_URL": "http://db:8080", "ADMIN_PASSWORD": "long-enough"}
	cfg, err := ConfigFromEnv(func(k string) string { return base[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8443" || !cfg.ACMEEnabled || cfg.ACMEInsecureTLS || cfg.AdminHostname != "" {
		t.Errorf("defaults = %+v", cfg)
	}
	env := map[string]string{"BUNNY_DATABASE_URL": "http://db:8080", "ADMIN_PASSWORD": "long-enough", "ADMIN_HOSTNAME": " Admin.Example.com "}
	if cfg, err := ConfigFromEnv(func(k string) string { return env[k] }); err != nil || cfg.AdminHostname != "admin.example.com" {
		t.Errorf("ADMIN_HOSTNAME: %q, %v", cfg.AdminHostname, err)
	}
	for key, bad := range map[string]string{
		"ADMIN_PASSWORD": "short", "ACME_ENABLED": "maybe", "BUNNY_DATABASE_URL": "",
		"ADMIN_HOSTNAME": "https://admin.example.com",
	} {
		env := map[string]string{"BUNNY_DATABASE_URL": "http://db:8080", "ADMIN_PASSWORD": "long-enough", key: bad}
		if _, err := ConfigFromEnv(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s=%q accepted", key, bad)
		}
	}
}

func TestGateAnswers503UntilOpen(t *testing.T) {
	var g gate
	for path, wantType := range map[string]string{"/": "text/plain", "/healthz": "text/plain", "/api/v1/zones": "application/json"} {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusServiceUnavailable || !strings.HasPrefix(rec.Header().Get("Content-Type"), wantType) {
			t.Errorf("%s before open: %d %s", path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	g.open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusTeapot {
		t.Errorf("after open: %d", rec.Code)
	}
}

// Without a database Run keeps serving 503 and stops cleanly; a port that
// cannot be bound fails at once.
func TestRunWithoutDatabase(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	// Nothing listens on port 1, so the database never answers.
	cfg := Config{ListenAddr: addr, DatabaseURL: "http://127.0.0.1:1", AdminPassword: "long-enough"}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, log) }()

	// The 503 is already served over TLS, with the in-memory certificate.
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	var res *http.Response
	for range 50 {
		if res, err = client.Get("https://" + addr + "/healthz"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("/healthz without a database = %d, want 503", res.StatusCode)
	}
	if leaf := res.TLS.PeerCertificates[0]; leaf.Subject.CommonName != selfSignedName || leaf.VerifyHostname("127.0.0.1") != nil {
		t.Errorf("served certificate: %s %v %v", leaf.Subject, leaf.DNSNames, leaf.IPAddresses)
	}
	if res.TLS.Version < tls.VersionTLS12 {
		t.Errorf("TLS version %x", res.TLS.Version)
	}

	// There is no plain-HTTP mode.
	if res, err := http.Get("http://" + addr + "/healthz"); err == nil {
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("plain HTTP: status %d, want 400 (the TLS server's answer to plain HTTP)", res.StatusCode)
		}
	}

	if err := Run(context.Background(), cfg, log); err == nil {
		t.Error("a second Run on the same address should fail to listen")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v after cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}
