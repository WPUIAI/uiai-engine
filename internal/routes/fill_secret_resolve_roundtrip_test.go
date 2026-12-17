package routes

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

// fill_secret in-band resolution: a detected credential_form enters the
// pending lease; the broker-bound secret fill (metadata-only, value bound
// and redacted) clears the lease through the in-process token so the
// subsequent submit action proceeds. Mirrors the fill_otp/otp_input and
// captcha auto-solve in-band pattern. Other challenge classes are untouched.
func TestFillSecretResolvesCredentialFormBrowser(t *testing.T) {
	if os.Getenv("UIAI_AUTH_TESTS") == "" {
		t.Skip("set UIAI_AUTH_TESTS=1 for fill_secret round-trip browser")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html><body><form action="/login"><input id="pw" type="password"></form></body></html>`))
	}))
	defer site.Close()
	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := vision.NewSessionManager(pool)
	defer manager.CloseAll()

	session, _, err := manager.Open(site.URL, 640, 480)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	challenge, err := session.DetectAuthChallenge()
	if err != nil || challenge == nil || challenge.Class != "credential_form" {
		t.Fatalf("login wall not detected: %v %v", err, challenge)
	}

	router := chi.NewRouter()
	MountSessionRoutes(router, &config.Config{}, manager, nil)

	filled := httptest.NewRecorder()
	router.ServeHTTP(filled, httptest.NewRequest("POST", "/"+session.ID+"/fill_secret",
		strings.NewReader(`{"selector":"#pw","value":"s3cr3t-test-value","label":"test"}`)))
	if filled.Code != http.StatusOK || !strings.Contains(filled.Body.String(), `"filled":true`) {
		t.Fatalf("fill_secret did not succeed: status=%d body=%.200s", filled.Code, filled.Body.String())
	}
	if strings.Contains(filled.Body.String(), "s3cr3t-test-value") {
		t.Fatal("fill_secret response echoed the secret value")
	}
	if session.LeaseState() != vision.LeaseActive || session.CurrentAuthChallenge() != nil {
		t.Fatalf("lease not restored after bound-secret fill: %s %v", session.LeaseState(), session.CurrentAuthChallenge())
	}

	// Ops (e.g. the form submit) resume immediately after resolution.
	after := httptest.NewRecorder()
	router.ServeHTTP(after, httptest.NewRequest("POST", "/"+session.ID+"/eval", strings.NewReader(`{"js":"return 1;"}`)))
	if after.Code == http.StatusConflict || strings.Contains(after.Body.String(), "auth_challenge_pending") {
		t.Fatalf("ops still blocked after bound-secret fill: status=%d body=%.200s", after.Code, after.Body.String())
	}
}

// Exercise real Chromium and the HTTP resume route, not a manually invoked timer.
func TestBrowserIdleExpiryAfterAuthResume(t *testing.T) {
	if os.Getenv("UIAI_AUTH_TESTS") == "" {
		t.Skip("set UIAI_AUTH_TESTS=1 for Chromium regression")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><form action="/login"><input type="password"></form></body></html>`))
	}))
	defer site.Close()
	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	const ttl = 2 * time.Second
	manager := vision.NewSessionManagerWithPoolsOptions(pool, vision.SessionLimits{IdleTTL: ttl, DownloadsRoot: t.TempDir()})
	defer manager.CloseAll()
	sess, _, err := manager.Open(site.URL, 640, 480)
	if err != nil {
		t.Fatal(err)
	}
	challenge, err := sess.DetectAuthChallenge()
	if err != nil || challenge == nil || challenge.Class != "credential_form" {
		t.Fatalf("fixture challenge missing: %v", err)
	}
	router := chi.NewRouter()
	MountSessionRoutes(router, &config.Config{}, manager, nil)
	path := "/" + sess.ID
	payload, err := json.Marshal(map[string]string{"resume_token": challenge.ResumeToken})
	if err != nil {
		t.Fatal(err)
	}
	resolved := httptest.NewRecorder()
	started := time.Now()
	router.ServeHTTP(resolved, httptest.NewRequest(http.MethodPost, path+"/auth/resolve", bytes.NewReader(payload)))
	if resolved.Code != http.StatusOK {
		t.Fatalf("resume status %d", resolved.Code)
	}
	status := func() int {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path+"/", nil))
		return response.Code
	}
	time.Sleep(time.Until(started.Add(ttl * 3 / 4)))
	if got := status(); got != http.StatusOK {
		t.Fatalf("before deadline: status %d", got)
	}
	deadline := started.Add(ttl + time.Second)
	for time.Now().Before(deadline) {
		if got := status(); got == http.StatusNotFound {
			if elapsed := time.Since(started); elapsed < ttl {
				t.Fatalf("expired early: %s", elapsed)
			}
			t.Logf("resumed session expired after %s (configured %s)", time.Since(started).Round(time.Millisecond), ttl)
			for releaseDeadline := time.Now().Add(2 * time.Second); time.Now().Before(releaseDeadline); {
				if pool.Stats()["active_pages"] == 0 {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatal("expired session did not release its browser page")
		} else if got != http.StatusOK {
			t.Fatalf("unexpected status %d", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("resumed browser session stayed open past configured timeout")
}
