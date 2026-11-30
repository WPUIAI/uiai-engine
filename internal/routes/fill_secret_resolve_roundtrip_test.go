package routes

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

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
	MountSessionRoutes(router, &config.Config{}, manager)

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
