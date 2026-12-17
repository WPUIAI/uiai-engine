package routes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/vision"
)

// fakeEscalator is a SearchBrowserEscalator stub for testing runSearch's
// escalation wiring without launching a browser.
type fakeEscalator struct {
	results      []searchResult
	ok           bool
	err          error
	calls        int
	lastProvider string
	lastQuery    string
}

func (f *fakeEscalator) EscalateSearch(_ context.Context, provider, query string, _ int) ([]searchResult, bool, error) {
	f.calls++
	f.lastProvider = provider
	f.lastQuery = query
	if f.err != nil {
		return nil, false, f.err
	}
	return f.results, f.ok, nil
}

// challengeServer returns 202 for every request: DDG's challenge signal, which
// searchDDG turns into an upstreamSearchError{setupReason: provider_challenge}.
func challengeServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
}

func escalationCfg(serverURL string) *config.Config {
	return &config.Config{Search: config.SearchConfig{
		Providers: map[string]config.SearchProviderConfig{"ddg": {APIURL: serverURL}},
	}}
}

func runSearchEscalation(cfg *config.Config, runtime *SearchRuntime, query, provider string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	req = req.WithContext(context.WithValue(req.Context(), searchBreakersKey{}, runtime))
	rec := httptest.NewRecorder()
	runSearch(rec, req, cfg, searchRequest{Query: query, Provider: provider, Limit: 5})
	return rec
}

func TestSearchEscalatesChallengeToBrowser(t *testing.T) {
	server := challengeServer()
	defer server.Close()
	runtime := NewSearchRuntime()
	fake := &fakeEscalator{
		results: []searchResult{{Title: "Browser Result", URL: "https://browser.test/x", Source: "DuckDuckGo", Description: "via browser"}},
		ok:      true,
	}
	runtime.SetBrowserEscalator(fake)

	rec := runSearchEscalation(escalationCfg(server.URL), runtime, "escalate-unit-alpha", "ddg")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after escalation, got %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["path"] != "browser_escalated" {
		t.Errorf("path = %v, want browser_escalated", body["path"])
	}
	if results, _ := body["results"].([]any); len(results) != 1 {
		t.Fatalf("results = %v, want exactly the 1 escalated result", body["results"])
	}
	if fake.calls != 1 || fake.lastProvider != "ddg" || fake.lastQuery != "escalate-unit-alpha" {
		t.Errorf("escalator invoked wrong: calls=%d provider=%q query=%q", fake.calls, fake.lastProvider, fake.lastQuery)
	}
}

func TestSearchChallengeFallsThroughWhenEscalationDeclined(t *testing.T) {
	server := challengeServer()
	defer server.Close()
	runtime := NewSearchRuntime()
	runtime.SetBrowserEscalator(&fakeEscalator{ok: false}) // browser could not beat the challenge

	rec := runSearchEscalation(escalationCfg(server.URL), runtime, "escalate-unit-beta", "ddg")
	if rec.Code == http.StatusOK {
		t.Fatalf("expected a challenge error, got 200: %s", rec.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["path"] == "browser_escalated" {
		t.Error("a declined escalation must not report the browser_escalated path")
	}
}

func TestSearchWithoutEscalatorKeepsChallengeError(t *testing.T) {
	server := challengeServer()
	defer server.Close()
	runtime := NewSearchRuntime() // no escalator wired (vision disabled / pre-#357)

	rec := runSearchEscalation(escalationCfg(server.URL), runtime, "escalate-unit-gamma", "ddg")
	if rec.Code == http.StatusOK {
		t.Fatalf("expected a challenge error with no escalator, got 200: %s", rec.Body.String())
	}
}

func TestNewBrowserEscalatorNilPoolIsNil(t *testing.T) {
	if NewBrowserEscalator(nil, &config.Config{}) != nil {
		t.Fatal("NewBrowserEscalator(nil) must yield a nil escalator")
	}
}

// TestBrowserEscalatorRealBrowserRendersAndParses exercises the real
// browserEscalator (pool → navigate → page.HTML → parseDDGResults) end to end.
// Gated behind UIAI_BROWSER_TESTS because it launches Chrome.
func TestBrowserEscalatorRealBrowserRendersAndParses(t *testing.T) {
	if os.Getenv("UIAI_BROWSER_TESTS") == "" {
		t.Skip("set UIAI_BROWSER_TESTS=1 to run the real-browser escalation test")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(ddgFixtureHTML))
	}))
	defer server.Close()

	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()

	esc := NewBrowserEscalator(pool, escalationCfg(server.URL))
	results, ok, err := esc.EscalateSearch(context.Background(), "ddg", "fixture", 10)
	if err != nil {
		t.Fatalf("escalate: %v", err)
	}
	if !ok || len(results) == 0 {
		t.Fatalf("expected browser-rendered DDG results, ok=%v n=%d", ok, len(results))
	}
}

func TestSearchRuntimeTelemetryCounters(t *testing.T) {
	rt := NewSearchRuntime()
	if got := rt.providerTelemetry("ddg"); got.ChallengeCount != 0 || got.EscalationCount != 0 {
		t.Fatalf("fresh telemetry = %+v, want zeros", got)
	}
	rt.recordChallenge("ddg")
	rt.recordChallenge("ddg")
	rt.recordEscalation("ddg")
	if got := rt.providerTelemetry("ddg"); got.ChallengeCount != 2 || got.EscalationCount != 1 {
		t.Fatalf("telemetry = %+v, want challenges=2 escalations=1", got)
	}
	var nilRT *SearchRuntime
	nilRT.recordChallenge("ddg")
	nilRT.recordEscalation("ddg")
	if got := nilRT.providerTelemetry("ddg"); got.ChallengeCount != 0 || got.EscalationCount != 0 {
		t.Fatalf("nil-runtime telemetry = %+v, want zeros", got)
	}
}

func TestSearchEscalationRecordsTelemetry(t *testing.T) {
	server := challengeServer()
	defer server.Close()
	rt := NewSearchRuntime()
	rt.SetBrowserEscalator(&fakeEscalator{
		results: []searchResult{{Title: "Browser Result", URL: "https://browser.test/x"}},
		ok:      true,
	})
	rec := runSearchEscalation(escalationCfg(server.URL), rt, "escalate-telemetry-delta", "ddg")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got := rt.providerTelemetry("ddg")
	if got.ChallengeCount != 1 {
		t.Errorf("challenge_count = %d, want 1", got.ChallengeCount)
	}
	if got.EscalationCount != 1 {
		t.Errorf("escalation_count = %d, want 1", got.EscalationCount)
	}
}

func TestSearchProviderInventorySurfacesChallengeTelemetry(t *testing.T) {
	rt := NewSearchRuntime()
	rt.recordChallenge("ddg")
	rt.recordEscalation("ddg")
	cfg := &config.Config{Search: config.SearchConfig{Providers: map[string]config.SearchProviderConfig{
		"ddg": {APIURL: "https://html.duckduckgo.com/html/"},
	}}}
	inv := buildSearchProviderInventory(cfg, rt)
	for _, entry := range inv.providers {
		if entry["id"] != "ddg" {
			continue
		}
		if entry["challenge_count"] != 1 || entry["escalation_count"] != 1 {
			t.Fatalf("inventory telemetry = challenge:%v escalation:%v, want 1/1", entry["challenge_count"], entry["escalation_count"])
		}
		return
	}
	t.Fatal("ddg missing from inventory")
}
