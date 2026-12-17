package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
)

// TestAPIKeyStaleIdentityServedWhenAuthorityUnreachable verifies the
// offline/self-hosted resilience path: once an API key has validated
// successfully, an unreachable WP authority must not lock callers out —
// the last known-good identity is served past the cache TTL.
func TestAPIKeyStaleIdentityServedWhenAuthorityUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"valid":true,"client_id":"client-1","license_id":7,"tier":"team"}`))
	}))
	cfg := &config.Config{WordPress: config.WordPressConfig{
		URL:           srv.URL,
		RESTNamespace: "wpui-test/v1",
		CacheTTL:      300,
	}}
	a := New(cfg)

	req, _ := http.NewRequest("GET", "http://example.test/api/captcha/status", nil)
	req.Header.Set("X-API-Key", "wp-key-1")
	id, err := a.Authenticate(req)
	if err != nil {
		t.Fatalf("baseline validation failed: %v", err)
	}
	if id == nil || id.ClientID != "client-1" {
		t.Fatalf("unexpected baseline identity: %#v", id)
	}

	// Expire the cache entry, then take the authority offline (closed port →
	// immediate connection refused, i.e. a transport-level failure).
	a.cache.Store("api:wp-key-1", &cachedResult{id, nil, time.Now().Add(-time.Second)})
	srvURL := srv.URL
	srv.Close()

	// Point the same authenticator at the dead server.
	a.cfg.WordPress.URL = srvURL

	req2, _ := http.NewRequest("GET", "http://example.test/api/captcha/status", nil)
	req2.Header.Set("X-API-Key", "wp-key-1")
	id2, err := a.Authenticate(req2)
	if err != nil {
		t.Fatalf("expected stale identity fallback when authority unreachable, got error: %v", err)
	}
	if id2 == nil || id2.ClientID != "client-1" || id2.Tier != "team" {
		t.Fatalf("unexpected stale identity: %#v", id2)
	}
}

// TestLicenseStaleIdentityServedWhenAuthorityUnreachable is the symmetric
// guard for license keys.
func TestLicenseStaleIdentityServedWhenAuthorityUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"valid":true,"license_id":42,"tier":"commercial"}`))
	}))
	cfg := &config.Config{WordPress: config.WordPressConfig{
		URL:           srv.URL,
		RESTNamespace: "wpui-test/v1",
		CacheTTL:      300,
	}}
	a := New(cfg)

	req, _ := http.NewRequest("GET", "http://example.test/api/critique", nil)
	req.Header.Set("X-License-Key", "lic-key-1")
	id, err := a.Authenticate(req)
	if err != nil {
		t.Fatalf("baseline license validation failed: %v", err)
	}

	a.cache.Store("lic:lic-key-1", &cachedResult{id, nil, time.Now().Add(-time.Second)})
	srv.Close()
	a.cfg.WordPress.URL = srv.URL

	req2, _ := http.NewRequest("GET", "http://example.test/api/critique", nil)
	req2.Header.Set("X-License-Key", "lic-key-1")
	id2, err := a.Authenticate(req2)
	if err != nil {
		t.Fatalf("expected stale license fallback when authority unreachable, got error: %v", err)
	}
	if id2 == nil || id2.Tier != "commercial" {
		t.Fatalf("unexpected stale license identity: %#v", id2)
	}
}

// TestAPIKeyUnreachableWithoutCacheStillFails guards the other side: with
// nothing cached, an unreachable authority must still produce an error rather
// than fabricating trust.
func TestAPIKeyUnreachableWithoutCacheStillFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	cfg := &config.Config{WordPress: config.WordPressConfig{
		URL:           srv.URL,
		RESTNamespace: "wpui-test/v1",
		CacheTTL:      300,
	}}
	a := New(cfg)
	srv.Close() // dead port

	req, _ := http.NewRequest("GET", "http://example.test/api/captcha/status", nil)
	req.Header.Set("X-API-Key", "never-seen-key")
	if _, err := a.Authenticate(req); err == nil {
		t.Fatal("expected error when authority unreachable and nothing cached")
	}
}
