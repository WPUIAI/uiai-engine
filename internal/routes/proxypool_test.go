package routes

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/proxypool"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

func TestProxyPoolHealthEndpoint(t *testing.T) {
	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := vision.NewSessionManagerWithPoolsOptions(pool, vision.SessionLimits{MaxGlobal: 2, IdleTTL: time.Minute})
	defer manager.StopReconciler()

	pp, err := proxypool.NewWithPolicy([]proxypool.Endpoint{
		{Server: "socks5://10.0.0.1:1080", Label: "berlin", Region: "DE"},
		{Server: "socks5://10.0.0.2:1080", Label: "newark", Region: "US"},
	}, proxypool.RotationLeastUsed, []string{"https://a.example"}, "warn")
	if err != nil {
		t.Fatal(err)
	}
	manager.SetProxyPool(pp)

	router := chi.NewRouter()
	MountProxyPoolRoutes(router, manager)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("health status %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["configured"] != true {
		t.Fatalf("configured != true: %v", body)
	}
	if body["rotation"] != proxypool.RotationLeastUsed {
		t.Fatalf("rotation not surfaced: %v", body["rotation"])
	}
	if body["coherence_mode"] != "warn" {
		t.Fatalf("coherence_mode not surfaced: %v", body["coherence_mode"])
	}
	nodes, _ := body["nodes"].([]any)
	if len(nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(nodes))
	}
	// Each node must carry an exit-geo tag.
	first, _ := nodes[0].(map[string]any)
	if geo, ok := first["exit_geo"].(string); !ok || geo == "" {
		t.Fatalf("node missing exit_geo: %v", first)
	}
}

func TestProxyPoolHealthUnconfigured(t *testing.T) {
	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := vision.NewSessionManagerWithPoolsOptions(pool, vision.SessionLimits{MaxGlobal: 2, IdleTTL: time.Minute})
	defer manager.StopReconciler()
	// No SetProxyPool → unconfigured.

	router := chi.NewRouter()
	MountProxyPoolRoutes(router, manager)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("health status %d", rec.Code)
	}
	var body map[string]any
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["configured"] != false {
		t.Fatalf("expected configured=false, got %v", body)
	}
}

func TestProxyPoolEndpointsListing(t *testing.T) {
	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := vision.NewSessionManagerWithPoolsOptions(pool, vision.SessionLimits{MaxGlobal: 2, IdleTTL: time.Minute})
	defer manager.StopReconciler()
	pp, _ := proxypool.New([]proxypool.Endpoint{{Server: "socks5://h:1", Label: "l", Region: "DE"}}, "")
	manager.SetProxyPool(pp)

	router := chi.NewRouter()
	MountProxyPoolRoutes(router, manager)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var body map[string]any
	json.Unmarshal(rec.Body.Bytes(), &body)
	eps, _ := body["endpoints"].([]any)
	if len(eps) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(eps))
	}
}
