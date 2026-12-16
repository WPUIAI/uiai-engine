package routes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

// TestInterceptHTTPSurface exercises the #330 per-session network toolkit over
// HTTP: enable interception with a mock rule, verify the journal captures the
// fulfilled request, run a paced probe, replay the journal, and confirm a guard
// denial is surfaced through the audit endpoint.
//
// Gated: UIAI_AUTH_TESTS=1 (browser-backed session routes).
func TestInterceptHTTPSurface(t *testing.T) {
	if os.Getenv("UIAI_AUTH_TESTS") == "" {
		t.Skip("set UIAI_AUTH_TESTS=1 for browser-backed intercept HTTP surface")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head>
			<link rel="stylesheet" href="https://cdn.example.test/fonts.css">
			</head><body>intercept fixture</body></html>`))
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
		t.Fatal(err)
	}

	router := chi.NewRouter()
	cfg := &config.Config{Storage: config.StorageConfig{DataDir: t.TempDir()}}
	router.Route("/api/session", func(r chi.Router) { MountSessionRoutes(r, cfg, manager, nil) })
	base := "/api/session/" + session.ID

	do := func(method, path, body string) *httptest.ResponseRecorder {
		var req *http.Request
		if body == "" {
			req = httptest.NewRequest(method, path, nil)
		} else {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Enable interception with a mock rule + recording.
	rec := do("POST", base+"/intercept", `{"rules":[{"pattern":"https://cdn.example.test/fonts.css","action":"fulfill","status":200,"headers":{"Content-Type":"text/css"},"body":"body{--mock:1}"}],"record":true}`)
	if rec.Code != 200 {
		t.Fatalf("enable intercept: %d %s", rec.Code, rec.Body.String())
	}
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st["enabled"] != true {
		t.Fatalf("intercept not enabled: %v", st)
	}

	// Re-navigate so the CDN request is issued under active interception.
	rec = do("POST", base+"/navigate", `{"url":"`+site.URL+`"}`)
	if rec.Code != 200 && rec.Code != 202 {
		t.Fatalf("navigate: %d %s", rec.Code, rec.Body.String())
	}

	// The fulfilled CDN request must be journaled.
	rec = do("GET", base+"/intercept/journal", "")
	var journal struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &journal); err != nil {
		t.Fatal(err)
	}
	var foundCDN bool
	for _, e := range journal.Entries {
		if strings.Contains(fmt.Sprint(e["url"]), "cdn.example.test/fonts.css") {
			foundCDN = true
		}
	}
	if !foundCDN {
		t.Fatalf("fulfilled CDN request not journaled: %v", journal.Entries)
	}

	// A paced probe must return one hit per requested count.
	rec = do("POST", base+"/intercept/probe", `{"url":"`+site.URL+`","count":2,"interval_ms":5}`)
	if rec.Code != 200 {
		t.Fatalf("probe: %d %s", rec.Code, rec.Body.String())
	}
	var probe struct {
		Hits []map[string]any `json:"hits"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &probe); err != nil {
		t.Fatal(err)
	}
	if len(probe.Hits) != 2 {
		t.Fatalf("probe hits = %d, want 2", len(probe.Hits))
	}

	// Replay must re-issue the journal and surface a result per request.
	rec = do("POST", base+"/intercept/replay", `{"mutations":[]}`)
	if rec.Code != 200 {
		t.Fatalf("replay: %d %s", rec.Code, rec.Body.String())
	}
	var replay struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &replay); err != nil {
		t.Fatal(err)
	}
	if len(replay.Results) == 0 {
		t.Fatal("replay produced no results")
	}

	// Re-enable with a strict allowlist (no rules) so the CDN origin is denied,
	// then trigger a disallowed fetch and confirm the audit endpoint reports it.
	rec = do("POST", base+"/intercept", `{"allowed":["`+site.URL+`"]}`)
	if rec.Code != 200 {
		t.Fatalf("re-enable intercept: %d %s", rec.Code, rec.Body.String())
	}
	do("POST", base+"/eval_async", `{"js":"await fetch('https://cdn.example.test/x.css').catch(() => {}); return 'ok';"}`)

	rec = do("GET", base+"/intercept/audit", "")
	var audit struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &audit); err != nil {
		t.Fatal(err)
	}
	var foundDenial bool
	for _, e := range audit.Entries {
		if strings.Contains(fmt.Sprint(e["url"]), "cdn.example.test/x.css") && e["reason"] == "guard_denied" {
			foundDenial = true
		}
	}
	if !foundDenial {
		t.Fatalf("guard denial not surfaced via audit: %v", audit.Entries)
	}
}
