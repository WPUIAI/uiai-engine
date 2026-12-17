package vision

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

// ─── Unit tests (no browser): lease semantics, source registration, multi-source reconciliation ───

type fakeTargetSource struct {
	mu      sync.Mutex
	id      string
	targets []PageTargetInfo
	closed  []string
}

func (f *fakeTargetSource) TargetSourceID() string { return f.id }
func (f *fakeTargetSource) PageTargets() []PageTargetInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]PageTargetInfo, len(f.targets))
	copy(out, f.targets)
	return out
}
func (f *fakeTargetSource) CloseTarget(targetID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, targetID)
	return nil
}

func TestExternalLeaseValidationAndScope(t *testing.T) {
	l := ExternalLease{Purpose: "captcha-solve", Owner: "captcha", Actor: "captcha-solver", Origin: "https://example.com"}
	if err := l.Validate(); err != nil {
		t.Fatalf("valid lease rejected: %v", err)
	}
	if got := l.Scope().String(); got != "external:captcha-solve" {
		t.Fatalf("scope = %q, want external:captcha-solve", got)
	}
	empty := ExternalLease{}
	if err := empty.Validate(); err == nil {
		t.Fatal("lease without purpose accepted")
	}
	if got := empty.Scope().String(); got != "external:unattributed" {
		t.Fatalf("empty-purpose scope = %q", got)
	}
}

func TestOriginOfExtractsOriginOnly(t *testing.T) {
	cases := map[string]string{
		"https://example.com/a/b?c=d": "https://example.com",
		"http://127.0.0.1:8090/x":     "http://127.0.0.1:8090",
		"not a url":                   "",
		"":                            "",
	}
	for in, want := range cases {
		if got := OriginOf(in); got != want {
			t.Fatalf("OriginOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRegisterTargetSourceDeduplicates(t *testing.T) {
	sm := &SessionManager{sessions: map[string]*Session{}, limits: SessionLimits{}}
	src := &fakeTargetSource{id: "fake-1"}
	sm.RegisterTargetSource(src)
	sm.RegisterTargetSource(src) // same id → no duplicate
	if n := len(sm.extraSources); n != 1 {
		t.Fatalf("extraSources = %d, want 1 (dedup by TargetSourceID)", n)
	}
	other := &fakeTargetSource{id: "fake-2"}
	sm.RegisterTargetSource(other)
	if n := len(sm.extraSources); n != 2 {
		t.Fatalf("extraSources = %d, want 2", n)
	}
}

func TestReconcilerClosesOrphansFromExtraSources(t *testing.T) {
	// Manager with NO pool: only the extra source exists. Every non-blank
	// target it reports is an orphan and must be closed (#335 zero blind spots).
	sm := &SessionManager{sessions: map[string]*Session{}, limits: SessionLimits{}}
	src := &fakeTargetSource{id: "fake-only", targets: []PageTargetInfo{
		{ID: "T1", URL: "https://orphan.example/"},
		{ID: "T2", URL: ""}, // blank pool page → spared
	}}
	sm.RegisterTargetSource(src)
	sm.reconciler = &Reconciler{sm: sm, interval: time.Hour, stopCh: make(chan struct{})}
	sm.reconciler.ReconcileOnce()

	if len(src.closed) != 1 || src.closed[0] != "T1" {
		t.Fatalf("closed = %v, want [T1] (blank spared, orphan closed)", src.closed)
	}
	if got, _ := sm.ReconcileSnapshot()["pages_leaked_total"].(uint64); got != 1 {
		t.Fatalf("leak counter = %v, want 1", sm.ReconcileSnapshot()["pages_leaked_total"])
	}
}

func TestLeaseExpiry(t *testing.T) {
	s := &Session{Lease: &ExternalLease{Purpose: "x", ExpiresAt: time.Now().Add(-time.Second)}}
	if !s.leaseExpired(time.Now()) {
		t.Fatal("lapsed lease not detected")
	}
	s2 := &Session{Lease: &ExternalLease{Purpose: "x"}}
	if s2.leaseExpired(time.Now()) {
		t.Fatal("zero expiry treated as expired")
	}
	s3 := &Session{}
	if s3.leaseExpired(time.Now()) {
		t.Fatal("nil lease treated as expired")
	}
}

// ─── Browser tests: governed registration, caps, destroy-on-close ───

func browserTestsEnabled() bool { return os.Getenv("UIAI_BROWSER_TESTS") == "1" }

func newTestSite(t *testing.T) *httptest.Server {
	t.Helper()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><title>soak</title><body>governed</body></html>"))
	}))
	t.Cleanup(site.Close)
	return site
}

func TestRegisterExternalPageGovernedBrowser(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	site := newTestSite(t)
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 2, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := NewSessionManagerWithPoolsOptions(pool, SessionLimits{MaxGlobal: 4, IdleTTL: time.Minute})
	defer manager.StopReconciler()

	page, err := pool.GetPage()
	if err != nil {
		t.Fatal(err)
	}
	if err := page.Navigate(site.URL); err != nil {
		t.Fatal(err)
	}
	sess, err := manager.RegisterExternalPage(page, site.URL, 800, 600, ExternalLease{
		Actor: "captcha-solver", Owner: "captcha", Purpose: "captcha-solve", Origin: OriginOf(site.URL),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(sess.ID)

	if sess.Scope.String() != "external:captcha-solve" {
		t.Fatalf("scope = %q", sess.Scope.String())
	}
	if sess.Lease == nil || sess.Lease.Purpose != "captcha-solve" {
		t.Fatal("lease not attached")
	}
	if len(manager.List()) != 1 {
		t.Fatalf("registered session not in store: %d", len(manager.List()))
	}
	snap := manager.List()[0].ExternalLeaseSnapshot()
	if snap == nil || snap["owner"] != "captcha" {
		t.Fatalf("lease snapshot missing: %#v", snap)
	}

	// Closing destroys the page target outright (it never came from the pool).
	if err := manager.Close(sess.ID); err != nil {
		t.Fatal(err)
	}
	if len(manager.List()) != 0 {
		t.Fatal("session still registered after close")
	}
	for _, tgt := range pool.PageTargets() {
		if tgt.URL == site.URL {
			t.Fatal("external page target survived close — not destroyed")
		}
	}
}

func TestExternalPagesRespectGlobalCapBrowser(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	site := newTestSite(t)
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 2, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := NewSessionManagerWithPoolsOptions(pool, SessionLimits{MaxGlobal: 1, IdleTTL: time.Minute})
	defer manager.StopReconciler()

	var ids []string
	for i := 0; i < 2; i++ {
		page, err := pool.GetPage()
		if err != nil {
			t.Fatal(err)
		}
		if err := page.Navigate(site.URL); err != nil {
			t.Fatal(err)
		}
		sess, err := manager.RegisterExternalPage(page, site.URL, 800, 600, ExternalLease{Purpose: "captcha-solve"})
		if i == 1 && err == nil {
			t.Fatal("second external registration accepted past MaxGlobal=1")
		}
		if i == 0 {
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, sess.ID)
		}
	}
	for _, id := range ids {
		_ = manager.Close(id)
	}
}
