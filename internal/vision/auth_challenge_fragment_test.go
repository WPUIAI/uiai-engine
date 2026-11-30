package vision

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// Hash-fragment routes are client-side navigation, never OIDC redirects.
// A page at /#/login with no credential form must not park as oidc_redirect.
func TestAuthChallengeIgnoresHashFragmentLoginRoute(t *testing.T) {
	if os.Getenv("UIAI_AUTH_TESTS") == "" {
		t.Skip("browser auth-challenge test requires UIAI_AUTH_TESTS=1")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body><h1>hash-routed app</h1></body></html>`))
	}))
	defer server.Close()
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	sm := NewSessionManager(pool)
	sess, _, err := sm.Open(server.URL+"/#/login", 800, 600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer sm.Close(sess.ID)
	detected, err := sess.DetectAuthChallenge()
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if detected != nil {
		t.Fatalf("hash-fragment route parked as %q, want no challenge", detected.Class)
	}
	if sess.LeaseState() != LeaseActive {
		t.Fatalf("lease parked without a challenge: %s", sess.LeaseState())
	}
}
