package routes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

// #360: session enumeration must expose age/idle seconds, a derived
// active/idle state, and whether the session holds a vision-pool slot, so
// operators can spot leaks and pool-exhaustion candidates. The historical
// singular route (GET /api/session) and the new plural collection route
// (GET /api/sessions) share this payload.
func TestSessionEnumerationExposesSlotAndState(t *testing.T) {
	if os.Getenv("UIAI_AUTH_TESTS") == "" {
		t.Skip("set UIAI_AUTH_TESTS=1 for browser-backed session enumeration")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><title>Enumeration fixture</title>`)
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

	payload := sessionListPayload(manager)
	if payload["count"] != 1 {
		t.Fatalf("expected 1 enumerated session, got %v", payload["count"])
	}
	entries, _ := payload["sessions"].([]map[string]any)
	if len(entries) != 1 {
		t.Fatalf("expected 1 session entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry["id"] != session.ID {
		t.Fatalf("enumerated id %v != %v", entry["id"], session.ID)
	}
	if held, _ := entry["holds_vision_slot"].(bool); !held {
		t.Fatalf("open session should hold a vision slot, got %v", entry["holds_vision_slot"])
	}
	if state, _ := entry["state"].(string); state != "active" {
		t.Fatalf("freshly opened session should be active, got %v", entry["state"])
	}
	age, _ := entry["age_seconds"].(int)
	idle, _ := entry["idle_seconds"].(int)
	if age < 0 || idle < 0 {
		t.Fatalf("age/idle must be non-negative: age=%v idle=%v", age, idle)
	}

	// The historical singular route must surface the same enumeration.
	cfg := &config.Config{Storage: config.StorageConfig{DataDir: t.TempDir()}}
	router := chi.NewRouter()
	router.Route("/api/session", func(r chi.Router) { MountSessionRoutes(r, cfg, manager, nil) })
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/api/session/", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /api/session/ = %d", rec.Code)
	}
	var viaHTTP map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &viaHTTP); err != nil {
		t.Fatal(err)
	}
	if viaHTTP["count"] != float64(1) {
		t.Fatalf("GET /api/session/ count = %v", viaHTTP["count"])
	}
}
