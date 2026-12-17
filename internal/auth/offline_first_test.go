package auth

// #348 offline_first: with the flag set the auth layer must make ZERO outbound
// authority calls. A cached identity is still served (even past TTL); an
// uncached credential fails fast with a clear "skipped" reason rather than
// blocking on a dead network.

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
)

func offlineFirstAuthServer(t *testing.T, hits *int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"valid":true,"client_id":"client-1","license_id":7,"tier":"team"}`))
	}))
}

// TestOfflineFirstAuthMakesZeroAuthorityCalls: uncached credentials under
// offline_first must not touch the network; they fail with a clear skip error.
func TestOfflineFirstAuthMakesZeroAuthorityCalls(t *testing.T) {
	var hits int32
	srv := offlineFirstAuthServer(t, &hits)
	defer srv.Close()

	cfg := &config.Config{WordPress: config.WordPressConfig{
		URL:           srv.URL,
		RESTNamespace: "wpui-test/v1",
		CacheTTL:      300,
		OfflineFirst:  true,
	}}
	a := New(cfg)

	req, _ := http.NewRequest("GET", "http://example.test/api/captcha/status", nil)
	req.Header.Set("X-API-Key", "wp-key-1")
	if _, err := a.Authenticate(req); err == nil {
		t.Fatalf("expected offline_first skip error for uncached API key, got nil")
	}
	reqL, _ := http.NewRequest("GET", "http://example.test/api/critique", nil)
	reqL.Header.Set("X-License-Key", "lic-key-1")
	if _, err := a.Authenticate(reqL); err == nil {
		t.Fatalf("expected offline_first skip error for uncached license, got nil")
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("offline_first auth made %d authority calls, want 0", n)
	}
}

// TestOfflineFirstAuthServesStaleCachedIdentity: an expired cache entry must
// still be served under offline_first, with zero additional authority calls.
func TestOfflineFirstAuthServesStaleCachedIdentity(t *testing.T) {
	var hits int32
	srv := offlineFirstAuthServer(t, &hits)
	defer srv.Close()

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

	// Expire the entry, then flip to offline_first.
	a.cache.Store("api:wp-key-1", &cachedResult{id, nil, time.Now().Add(-time.Second)})
	a.cfg.WordPress.OfflineFirst = true
	before := atomic.LoadInt32(&hits)

	req2, _ := http.NewRequest("GET", "http://example.test/api/captcha/status", nil)
	req2.Header.Set("X-API-Key", "wp-key-1")
	id2, err := a.Authenticate(req2)
	if err != nil {
		t.Fatalf("offline_first should serve the stale cached identity, got error: %v", err)
	}
	if id2 == nil || id2.ClientID != "client-1" {
		t.Fatalf("unexpected identity: %#v", id2)
	}
	if after := atomic.LoadInt32(&hits); after != before {
		t.Fatalf("offline_first made %d extra authority calls, want 0", after-before)
	}
}