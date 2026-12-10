package routes

import (
	"encoding/json"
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

func validPrivateGrant() privateAuthGrant {
	now := time.Now().UTC()
	return privateAuthGrant{ID: "fixture-grant", Revision: 1, AuthorityKind: "operator_approval", ApprovalRef: "synthetic-owner-approval", ScopeRef: "fixture-only",
		ClientID: "local-server-key", ActorRef: "fixture-operator", SessionID: "owned-session", Origin: "https://accounts.example.test", LoginPath: "/login",
		ChallengeClass: "credential_form", ChallengeAt: now, InputSelectors: []string{"#email", "#password"}, SubmitSelector: "button[type=submit]",
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(5 * time.Minute)}
}

func writePrivateGrants(t *testing.T, path string, grants ...privateAuthGrant) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"schema": "uiai.private_auth_operator_approvals.v1", "grants": grants})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateAuthGrantAdmission(t *testing.T) {
	cfg := &config.Config{}
	for _, tc := range []struct {
		name   string
		mutate func(*privateAuthGrant)
	}{
		{"revoked", func(g *privateAuthGrant) { g.Revoked = true }},
		{"expired", func(g *privateAuthGrant) { g.ExpiresAt = time.Now().Add(-time.Second) }},
		{"future", func(g *privateAuthGrant) { g.IssuedAt = time.Now().Add(time.Minute) }},
		{"unbounded", func(g *privateAuthGrant) { g.ExpiresAt = g.IssuedAt.Add(2 * time.Hour) }},
		{"missing-approval", func(g *privateAuthGrant) { g.ApprovalRef = "" }},
		{"fake-focusa-authority", func(g *privateAuthGrant) { g.AuthorityKind = "focusa" }},
		{"missing-session", func(g *privateAuthGrant) { g.SessionID = "" }},
		{"missing-actor", func(g *privateAuthGrant) { g.ActorRef = "" }},
		{"missing-scope", func(g *privateAuthGrant) { g.ScopeRef = "" }},
		{"http", func(g *privateAuthGrant) { g.Origin = "http://accounts.example.test" }},
		{"origin-userinfo", func(g *privateAuthGrant) { g.Origin = "https://user@accounts.example.test" }},
		{"origin-path", func(g *privateAuthGrant) { g.Origin += "/login" }},
		{"origin-query", func(g *privateAuthGrant) { g.Origin += "?token=x" }},
		{"path-query", func(g *privateAuthGrant) { g.LoginPath += "?redirect=x" }},
		{"path-traversal", func(g *privateAuthGrant) { g.LoginPath = "/../bank" }},
		{"payment-sca", func(g *privateAuthGrant) { g.ChallengeClass = "payment_sca" }},
		{"captcha", func(g *privateAuthGrant) { g.ChallengeClass = "captcha" }},
		{"no-fields", func(g *privateAuthGrant) { g.InputSelectors = nil }},
		{"no-submit", func(g *privateAuthGrant) { g.SubmitSelector = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := validPrivateGrant()
			tc.mutate(&g)
			if validatePrivateAuthGrant(g, cfg, time.Now()) == nil {
				t.Fatal("invalid approval admitted")
			}
		})
	}
	if validatePrivateAuthGrant(validPrivateGrant(), cfg, time.Now()) != nil {
		t.Fatal("valid exact approval denied")
	}
}

func TestPrivateAuthApprovalFileTrust(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("native Unix ownership contract")
	}
	path := filepath.Join(t.TempDir(), "approvals.json")
	g := validPrivateGrant()
	cfg := &config.Config{}
	cfg.PrivateAuth.Enabled = true
	cfg.PrivateAuth.ApprovalsFile = path
	writePrivateGrants(t, path, g)
	_, digest, err := readPrivateAuthGrant(cfg, g.ID, time.Now())
	if err != nil || digest == "" {
		t.Fatal("protected valid approval unreadable")
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err = readPrivateAuthGrant(cfg, g.ID, time.Now()); err == nil {
		t.Fatal("world-readable approval accepted")
	}
	os.Chmod(path, 0600)
	writePrivateGrants(t, path, g, g)
	if _, _, err = readPrivateAuthGrant(cfg, g.ID, time.Now()); err == nil {
		t.Fatal("duplicate approval ids accepted")
	}
	writePrivateGrants(t, path, g)
	link := filepath.Join(t.TempDir(), "linked.json")
	if err = os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	cfg.PrivateAuth.ApprovalsFile = link
	if _, _, err = readPrivateAuthGrant(cfg, g.ID, time.Now()); err == nil {
		t.Fatal("symlink approval accepted")
	}
	cfg.PrivateAuth.ApprovalsFile = path
	g.Revoked = true
	writePrivateGrants(t, path, g)
	if _, _, err = readPrivateAuthGrant(cfg, g.ID, time.Now()); err == nil {
		t.Fatal("revocation not observed on fresh read")
	}
}

func TestPrivateAuthRouteRequiresOperatorAndExactExternalApproval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approvals.json")
	g := validPrivateGrant()
	writePrivateGrants(t, path, g)
	cfg := &config.Config{}
	cfg.PrivateAuth.Enabled = true
	cfg.PrivateAuth.ApprovalsFile = path
	manager := vision.NewSessionManager(nil)
	defer manager.CloseAll()
	router := chi.NewRouter()
	router.Route("/{sessionID}", func(r chi.Router) { mountPrivateAuthRoute(r, cfg, manager) })
	for _, tc := range []struct {
		name, client, session, origin, body string
		status                              int
	}{
		{"anonymous", "", "owned-session", "", `{"grant_ref":"fixture-grant","operation":"submit"}`, 401},
		{"wrong-actor-client", "another-operator", "owned-session", "", `{"grant_ref":"fixture-grant","operation":"submit"}`, 403},
		{"wrong-session", "local-server-key", "foreign-session", "", `{"grant_ref":"fixture-grant","operation":"submit"}`, 403},
		{"browser-csrf", "local-server-key", "owned-session", "https://accounts.example.test", `{"grant_ref":"fixture-grant","operation":"submit"}`, 401},
		{"self-asserted-authority", "local-server-key", "owned-session", "", `{"grant_ref":"fixture-grant","operation":"submit","approved":true}`, 400},
		{"arbitrary-action", "local-server-key", "owned-session", "", `{"grant_ref":"fixture-grant","operation":"eval"}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/"+tc.session+"/auth/private", strings.NewReader(tc.body))
			if tc.client != "" {
				req = req.WithContext(auth.ContextWithIdentity(req.Context(), &auth.Identity{ClientID: tc.client}))
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status=%d expected=%d body=%s", w.Code, tc.status, w.Body.String())
			}
		})
	}
	cfg.PrivateAuth.Enabled = false
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/owned-session/auth/private", strings.NewReader(`{}`)))
	if w.Code != 403 {
		t.Fatal("disabled broker not fail closed")
	}
}
