package routes

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/privatectx"
	"github.com/go-chi/chi/v5"
)

func TestPrivateContextStatusEndpoint(t *testing.T) {
	adm := privatectx.NewAdmission(2, time.Minute)
	router := chi.NewRouter()
	MountPrivateContextRoutes(router, adm)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/status", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var st privatectx.Status
	json.Unmarshal(rec.Body.Bytes(), &st)
	if st.MaxSlots != 2 || st.Used != 0 || st.Free != 2 {
		t.Fatalf("bad status: %+v", st)
	}
}

func TestPrivateContextReserveAndFailClosed(t *testing.T) {
	adm := privatectx.NewAdmission(1, time.Minute)
	router := chi.NewRouter()
	MountPrivateContextRoutes(router, adm)

	// Reserve one (private_ephemeral default).
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("POST", "/reserve",
		strings.NewReader(`{"id":"c1","actor":"agent:focusa","project":"p","node":"n","mutation_authority":true}`)))
	if rec.Code != 201 {
		t.Fatalf("reserve status %d: %s", rec.Code, rec.Body.String())
	}

	// Second reserve fails closed (pool full).
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, httptest.NewRequest("POST", "/reserve",
		strings.NewReader(`{"id":"c2"}`)))
	if rec2.Code != 409 {
		t.Fatalf("expected 409 when full, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// Shared trust class fails closed even with a free slot.
	adm2 := privatectx.NewAdmission(2, time.Minute)
	router2 := chi.NewRouter()
	MountPrivateContextRoutes(router2, adm2)
	rec3 := httptest.NewRecorder()
	router2.ServeHTTP(rec3, httptest.NewRequest("POST", "/reserve",
		strings.NewReader(`{"id":"c3","trust":"shared"}`)))
	if rec3.Code != 409 {
		t.Fatalf("expected 409 for shared trust, got %d: %s", rec3.Code, rec3.Body.String())
	}
}

func TestPrivateContextRelease(t *testing.T) {
	adm := privatectx.NewAdmission(1, time.Minute)
	router := chi.NewRouter()
	MountPrivateContextRoutes(router, adm)
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/reserve",
		strings.NewReader(`{"id":"rel"}`)))
	if adm.Status().Used != 1 {
		t.Fatal("reserve did not register")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("DELETE", "/rel", nil))
	if rec.Code != 200 {
		t.Fatalf("release status %d", rec.Code)
	}
	if adm.Status().Used != 0 {
		t.Fatalf("release did not free the slot: %+v", adm.Status())
	}
}
