package routes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/auth"
	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

func TestPrivateAuthBrokerBrowser(t *testing.T) {
	if os.Getenv("UIAI_AUTH_TESTS") == "" {
		t.Skip("set UIAI_AUTH_TESTS=1 for isolated native browser auth fixtures")
	}
	for _, transition := range []string{"complete", "otp", "captcha", "webauthn", "payment-sca", "unbound", "foreign-action"} {
		t.Run(transition, func(t *testing.T) {
			content := `<h1>Fixture account</h1>`
			nextPath := "/dashboard"
			switch transition {
			case "otp":
				content = `<form><input autocomplete="one-time-code" id="otp"><button type="submit">Continue</button></form>`
				nextPath = "/verify"
			case "captcha":
				content = `<div class="cf-turnstile">Verification</div>`
				nextPath = "/verify"
			case "webauthn":
				content = `<p>Security key required</p>`
				nextPath = "/verify"
			case "payment-sca":
				content = `<p>3-D Secure verification</p>`
				nextPath = "/verify"
			}
			action := "/login"
			if transition == "foreign-action" {
				action = "https://foreign.example.test/login"
			}
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprintf(w, `<!doctype html><title>Private fixture</title><form action=%q><input id="email" type="email"><input id="password" type="password"><button type="submit">Sign in</button></form><script>window.submitCount=0;document.querySelector('button').addEventListener('click',e=>{if(!e.isTrusted||!navigator.userActivation.isActive)e.preventDefault()});document.querySelector('form').addEventListener('submit',e=>{e.preventDefault();window.submitCount++;document.body.innerHTML=%q;history.replaceState({},'',%q)})</script>`, action, content, nextPath)
			}))
			defer site.Close()
			pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			manager := vision.NewSessionManager(pool)
			defer manager.CloseAll()
			session, _, err := manager.Open(site.URL+"/login", 640, 480)
			if err != nil {
				t.Fatal(err)
			}
			session.SetActorRef("fixture-operator")
			challenge, err := session.DetectAuthChallenge()
			if err != nil || challenge == nil {
				t.Fatalf("missing challenge: %v", err)
			}
			path := filepath.Join(t.TempDir(), "approvals.json")
			grant := validPrivateGrant()
			grant.SessionID = session.ID
			grant.Origin = site.URL
			grant.ChallengeAt = challenge.DetectedAt
			writePrivateGrants(t, path, grant)
			cfg := &config.Config{}
			cfg.Vision.AllowPrivateURLs = true
			cfg.PrivateAuth.Enabled = true
			cfg.PrivateAuth.ApprovalsFile = path
			isolateEvidencePublicationStorage(t, cfg)
			router := chi.NewRouter()
			router.Route("/api/session", func(r chi.Router) { MountSessionRoutes(r, cfg, manager) })
			call := func(path, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/api/session/"+session.ID+path, strings.NewReader(body))
				req = req.WithContext(auth.ContextWithIdentity(req.Context(), &auth.Identity{ClientID: "local-server-key"}))
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				return w
			}
			for selector, value := range map[string]string{"#email": "fixture@example.test", "#password": "synthetic-private-password"} {
				if transition == "unbound" {
					if _, err = session.Fill(selector, value); err != nil {
						t.Fatal(err)
					}
					continue
				}
				body, _ := json.Marshal(map[string]string{"selector": selector, "value": value, "label": "synthetic-secret"})
				w := call("/fill_secret", string(body))
				if w.Code != 200 {
					t.Fatalf("private fill=%d %.150s", w.Code, w.Body.String())
				}
			}
			// Existing ordinary actions remain paused even after successful secret fill.
			if w := call("/click", `{"selector":"button[type=submit]"}`); w.Code != 409 {
				t.Fatal("ordinary control escaped pending gate")
			}
			w := call("/auth/private", `{"grant_ref":"fixture-grant","operation":"submit"}`)
			if transition == "unbound" || transition == "foreign-action" {
				if w.Code != 409 {
					t.Fatalf("unsafe form submitted: %d %s", w.Code, w.Body.String())
				}
				if session.LeaseState() != vision.LeaseAwaitingAuth {
					t.Fatal("unsafe form cleared auth gate")
				}
				return
			}
			if w.Code != 200 {
				t.Fatalf("broker=%d %s", w.Code, w.Body.String())
			}
			for _, secret := range []string{"synthetic-private-password", "fixture@example.test", challenge.ResumeToken} {
				if strings.Contains(w.Body.String(), secret) {
					t.Fatal("private receipt leaked a bound value or native token")
				}
			}
			if transition == "complete" {
				if session.LeaseState() != vision.LeaseActive {
					t.Fatal("completed private transition stayed paused")
				}
			} else {
				if session.LeaseState() != vision.LeaseAwaitingAuth {
					t.Fatal("new challenge was silently cleared")
				}
			}
			// A repeat call is fenced, and reconciliation never clicks again.
			if again := call("/auth/private", `{"grant_ref":"fixture-grant","operation":"submit"}`); again.Code != 409 {
				t.Fatal("submit replay admitted")
			}
			if observed := call("/auth/private", `{"grant_ref":"fixture-grant","operation":"reconcile"}`); observed.Code != 200 {
				t.Fatalf("reconcile=%d %s", observed.Code, observed.Body.String())
			}
			count, _, err := session.Eval(`return window.submitCount`)
			if err != nil || count != "1" {
				t.Fatalf("expected exactly one submit, got %q (%v)", count, err)
			}
			// Ensure expiry is reread, not an admission-time cached permission.
			grant.ExpiresAt = time.Now().Add(-time.Second)
			writePrivateGrants(t, path, grant)
			if expired := call("/auth/private", `{"grant_ref":"fixture-grant","operation":"reconcile"}`); expired.Code != 403 {
				t.Fatal("expired approval remained usable")
			}
		})
	}
}
