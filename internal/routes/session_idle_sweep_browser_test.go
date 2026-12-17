package routes

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

func TestBrowserStoppedIdleSweepDoesNotRearm(t *testing.T) {
	if os.Getenv("UIAI_AUTH_TESTS") != "1" {
		t.Skip("set UIAI_AUTH_TESTS=1 for real Chromium")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>Session lease fixture</body></html>"))
	}))
	defer site.Close()
	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 2, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ttl := 250 * time.Millisecond
	sm := vision.NewSessionManagerWithPoolsOptions(pool, vision.SessionLimits{IdleTTL: ttl, DownloadsRoot: t.TempDir()})
	defer sm.CloseAll()
	first, _, err := sm.Open(site.URL, 640, 480)
	if err != nil {
		t.Fatal(err)
	}
	sm.StopIdleSweep()
	second, _, err := sm.Open(site.URL, 640, 480)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * ttl)
	router := chi.NewRouter()
	MountSessionRoutes(router, &config.Config{}, sm, nil)
	for _, id := range []string{first.ID, second.ID} {
		path := "/" + id + "/"
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			r := httptest.NewRecorder()
			router.ServeHTTP(r, httptest.NewRequest(method, path, nil))
			if r.Code != http.StatusOK {
				t.Fatalf("%s: status %d", method, r.Code)
			}
		}
	}
	if count := pool.Stats()["active_pages"]; count != 0 {
		t.Fatalf("explicit close left %v active pages", count)
	}
}

func TestBrowserIdleSweep100Cycles(t *testing.T) {
	if os.Getenv("UIAI_IDLE_SOAK") != "1" {
		t.Skip("set UIAI_IDLE_SOAK=1 for real Chromium soak")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>Session lease fixture</body></html>"))
	}))
	defer site.Close()
	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sm := vision.NewSessionManagerWithPoolsOptions(pool, vision.SessionLimits{IdleTTL: 350 * time.Millisecond, DownloadsRoot: t.TempDir()})
	defer sm.CloseAll()
	sm.StartReconciler(2 * time.Second)
	defer sm.StopReconciler()
	baseline := sm.ReconcileSnapshot()["pages_leaked_total"]
	router := chi.NewRouter()
	MountSessionRoutes(router, &config.Config{}, sm, nil)
	ts := httptest.NewServer(router)
	defer ts.Close()
	for i := 0; i < 100; i++ {
		sess, _, err := sm.Open(site.URL, 640, 480)
		if err != nil {
			t.Fatalf("cycle %d open: %v", i, err)
		}
		url := ts.URL + "/" + sess.ID + "/"
		status := func() int {
			r, e := ts.Client().Get(url)
			if e != nil {
				t.Fatal(e)
			}
			defer r.Body.Close()
			return r.StatusCode
		}
		if got := status(); got != http.StatusOK {
			t.Fatalf("cycle %d early status %d", i, got)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			got := status()
			if got == http.StatusNotFound && pool.Stats()["active_pages"] == 0 {
				break
			}
			if got != http.StatusOK && got != http.StatusNotFound {
				t.Fatalf("cycle %d status %d", i, got)
			}
			if time.Now().After(deadline) {
				t.Fatalf("cycle %d did not expire and release page", i)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if got := sm.ReconcileSnapshot()["pages_leaked_total"]; got != baseline {
		t.Fatalf("leak count grew from %v to %v", baseline, got)
	}
	t.Logf("100 cycles expired and freed pages; orphan counter stayed at %v", baseline)
}
