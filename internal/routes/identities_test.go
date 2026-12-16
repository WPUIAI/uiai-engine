package routes

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/WPUIAI/uiai-engine/internal/identity"
	"github.com/go-chi/chi/v5"
)

func identityTestStore(t *testing.T) *identity.Store {
	t.Helper()
	store, err := identity.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestIdentityCRUDRoutes(t *testing.T) {
	store := identityTestStore(t)
	r := chi.NewRouter()
	r.Route("/api/identities", func(r chi.Router) { MountIdentityRoutes(r, store) })

	// Create (bare identity object).
	body := `{"id":"traveler","seed":4242,"fingerprint_preset":"macos","timezone":"Europe/Berlin","locale":"de-DE"}`
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identities/", bytes.NewBufferString(body)))
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Identity map[string]any `json:"identity"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Identity["id"] != "traveler" || created.Identity["fingerprint_preset"] != "macos" {
		t.Fatalf("created identity wrong: %v", created.Identity)
	}
	if created.Identity["user_agent"] == nil || created.Identity["user_agent"] == "" {
		t.Fatal("created identity missing derived UA")
	}

	// List.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/identities/", nil))
	if rec.Code != 200 {
		t.Fatalf("list: %d", rec.Code)
	}
	var listed struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listed)
	if listed.Count != 1 {
		t.Fatalf("list count = %d, want 1", listed.Count)
	}

	// Detail.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/identities/traveler", nil))
	if rec.Code != 200 {
		t.Fatalf("detail: %d", rec.Code)
	}

	// Export.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/identities/traveler/export", nil))
	if rec.Code != 200 {
		t.Fatalf("export: %d", rec.Code)
	}
	exported := rec.Body.Bytes()
	if !bytes.Contains(exported, []byte(`"kind": "uiai.identity"`)) {
		t.Fatalf("export missing envelope kind: %s", exported)
	}

	// Import the export under a new id (round trip through the API).
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identities/", bytes.NewReader(exported)))
	if rec.Code != 201 {
		t.Fatalf("reimport: %d %s", rec.Code, rec.Body.String())
	}

	// Delete.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/identities/traveler", nil))
	if rec.Code != 200 {
		t.Fatalf("delete: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/identities/traveler", nil))
	if rec.Code != 404 {
		t.Fatalf("detail after delete: %d", rec.Code)
	}
}

func TestIdentityImportRejectsGarbage(t *testing.T) {
	store := identityTestStore(t)
	r := chi.NewRouter()
	r.Route("/api/identities", func(r chi.Router) { MountIdentityRoutes(r, store) })

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identities/", bytes.NewBufferString(`{"id":"x"}`)))
	if rec.Code != 400 {
		t.Fatalf("zero-seed identity accepted: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identities/", bytes.NewBufferString(`not json`)))
	if rec.Code != 400 {
		t.Fatalf("garbage accepted: %d", rec.Code)
	}
}
