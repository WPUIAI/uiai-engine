package ai

// #348 offline-first startup. The engine must never block boot on the WP
// authority (wpuiai.com), must make zero authority calls when offline_first is
// set, and must degrade gracefully — env credentials plus a visible health
// status — when the authority is slow, dark, or erroring. Every test here runs
// without real network: each authority endpoint is an httptest server, and the
// "dark authority" case is a handler that simply never responds.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
)

func offlineFirstConfig(serverURL string) *config.Config {
	cfg := &config.Config{}
	cfg.WordPress.URL = serverURL
	cfg.WordPress.RESTNamespace = "v1"
	cfg.WordPress.CacheTTL = 300
	return cfg
}

// waitForAuthority polls until the provider reports the wanted state or the
// deadline expires, so tests never race the background bootstrap goroutine.
func waitForAuthority(t *testing.T, p *Provider, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p.getAuthorityState() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestOfflineFirstMakesZeroAuthorityCalls is the no-egress guarantee: with
// offline_first set, neither startup nor an explicit ensure/refresh may touch
// the network.
func TestOfflineFirstMakesZeroAuthorityCalls(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"default_provider":"openai","default_model":"gpt-x"}`))
	}))
	defer srv.Close()

	cfg := offlineFirstConfig(srv.URL)
	cfg.WordPress.OfflineFirst = true

	p := NewProvider(cfg)
	// Give a (wrongly) synchronous-or-background fetch time to land, if any.
	time.Sleep(50 * time.Millisecond)
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("offline_first: startup made %d authority calls, want 0", n)
	}
	if err := p.ensureKeysContext(context.Background()); err != nil {
		t.Fatalf("ensureKeysContext: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("offline_first: after ensureKeys made %d authority calls, want 0", n)
	}
	if st := p.getAuthorityState(); st != "skipped" {
		t.Fatalf("authority state = %q, want skipped", st)
	}
}

// TestOfflineFirstFallsBackToEnvCredentials proves offline_first still yields
// usable credentials: the env snapshot is loaded and the model projection is
// built from UIAI_DEFAULT_PROVIDER/MODEL, all with zero egress.
func TestOfflineFirstFallsBackToEnvCredentials(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-offline-test")
	t.Setenv("UIAI_DEFAULT_PROVIDER", "openai")
	t.Setenv("UIAI_DEFAULT_MODEL", "gpt-offline")

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := offlineFirstConfig(srv.URL)
	cfg.WordPress.OfflineFirst = true

	p := NewProvider(cfg)
	if err := p.ensureKeysContext(context.Background()); err != nil {
		t.Fatalf("ensureKeysContext: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("offline_first: made %d authority calls, want 0", n)
	}
	p.keysMu.RLock()
	gotKey := p.keys.OpenAI.value()
	p.keysMu.RUnlock()
	if gotKey != "sk-offline-test" {
		t.Fatalf("env key not loaded under offline_first: %q", gotKey)
	}
	models := p.AvailableModels()
	if len(models) != 1 || models[0].Provider != "openai" || models[0].ID != "gpt-offline" {
		t.Fatalf("expected env-fallback model openai/gpt-offline, got %+v", models)
	}
}

// TestNewProviderDoesNotBlockOnDarkAuthority is the core #348 regression: a
// blackholed authority must not delay engine boot. NewProvider returns
// immediately and the background fetch gives up within AuthorityBootstrapTimeout.
func TestNewProviderDoesNotBlockOnDarkAuthority(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	cfg := offlineFirstConfig(srv.URL) // offline_first deliberately NOT set
	start := time.Now()
	p := NewProvider(cfg)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("NewProvider blocked %v on a dark authority, want < 500ms", elapsed)
	}
	waitForAuthority(t, p, "unreachable", AuthorityBootstrapTimeout+3*time.Second)
	if st := p.getAuthorityState(); st != "unreachable" {
		t.Fatalf("authority state = %q, want unreachable after bootstrap timeout", st)
	}
}

// TestAuthorityStatusReflectsReachability covers the /health visibility: each
// authority outcome maps to a distinct state + last HTTP status, and only a
// reachable authority records a last_sync timestamp.
func TestAuthorityStatusReflectsReachability(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		body         string
		wantState    string
		wantLastCode int
	}{
		{"reachable", http.StatusOK, `{"default_provider":"openai","default_model":"gpt-x"}`, "reachable", http.StatusOK},
		{"degraded_non200", http.StatusServiceUnavailable, ``, "degraded", http.StatusServiceUnavailable},
		{"degraded_bad_json", http.StatusOK, `not-json`, "degraded", http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cfg := offlineFirstConfig(srv.URL)
			p := NewProvider(cfg)
			waitForAuthority(t, p, tc.wantState, 2*time.Second)
			if st := p.getAuthorityState(); st != tc.wantState {
				t.Fatalf("authority state = %q, want %q", st, tc.wantState)
			}
			as := p.AuthorityStatus()
			if got, _ := as["last_status"].(int); got != tc.wantLastCode {
				t.Fatalf("last_status = %v, want %d", as["last_status"], tc.wantLastCode)
			}
			if tc.wantState == "reachable" {
				if s, _ := as["last_sync"].(string); s == "" {
					t.Fatalf("reachable authority must report last_sync")
				}
			}
			if of, _ := as["offline_first"].(bool); of {
				t.Fatalf("offline_first should be false in this test")
			}
		})
	}
}