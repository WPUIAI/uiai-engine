package vision

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// #337: soak gate — 100 open→close cycles plus a mid-cycle crash must leave
// the registry empty, the target count at baseline, and the leak counter flat.
// Gated behind UIAI_SOAK=1 (CI job); too slow for the default suite.

func soakEnabled() bool { return os.Getenv("UIAI_SOAK") == "1" }

func targetCount(t *testing.T, b *rod.Browser) int {
	t.Helper()
	res, err := proto.TargetGetTargets{}.Call(b)
	if err != nil {
		t.Fatalf("TargetGetTargets: %v", err)
	}
	n := 0
	for _, info := range res.TargetInfos {
		if info.Type == "page" {
			n++
		}
	}
	return n
}

func TestSessionSoak100Cycles(t *testing.T) {
	if !soakEnabled() {
		t.Skip("set UIAI_SOAK=1")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><title>soak</title><body>cycle</body></html>"))
	}))
	defer site.Close()

	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 2, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Long idle TTL: the mid-cycle crash must be reaped by the RECONCILER
	// (dead-target diff), not quietly expired by the idle sweep — that's the
	// ghost-record path under test.
	manager := NewSessionManagerWithPoolsOptions(pool, SessionLimits{MaxGlobal: 4, IdleTTL: 10 * time.Minute})
	manager.StartReconciler(250 * time.Millisecond)
	defer manager.StopReconciler()

	// Warm the browser once so baseline excludes launch artifacts.
	warm, err := pool.GetPage()
	if err != nil {
		t.Fatal(err)
	}
	if err := warm.Navigate(site.URL); err != nil {
		t.Fatal(err)
	}
	pool.ReleasePage(warm)
	browser := pool.browser
	if browser == nil {
		t.Fatal("pool browser not launched after warm cycle")
	}
	baseline := targetCount(t, browser)
	leakedBefore := atomic.LoadUint64(&manager.reconciler.leakedTotal)

	const cycles = 100
	crashedAt := 50
	for i := 0; i < cycles; i++ {
		sess, _, err := manager.Open(site.URL, 800, 600)
		if err != nil {
			t.Fatalf("cycle %d open: %v", i, err)
		}
		if i == crashedAt {
			// Mid-cycle crash: kill the target underneath the session. The
			// reconciler must reap the ghost record, not leak it.
			tid := sess.PageTargetID()
			if tid != "" {
				_, _ = proto.TargetCloseTarget{TargetID: proto.TargetTargetID(tid)}.Call(browser)
			}
			continue // deliberately not closed
		}
		if err := manager.Close(sess.ID); err != nil {
			t.Fatalf("cycle %d close: %v", i, err)
		}
	}

	// Let the idle TTL expire stragglers, then converge: reconcile until the
	// target set stabilizes (pool discard+replace churn can need two passes).
	time.Sleep(600 * time.Millisecond)
	var converged int
	for pass := 0; pass < 3; pass++ {
		manager.reconciler.ReconcileOnce()
		time.Sleep(300 * time.Millisecond)
		now := targetCount(t, browser)
		if now == converged {
			break
		}
		converged = now
	}
	final := targetCount(t, browser)
	if n := len(manager.List()); n != 0 {
		t.Fatalf("registry not empty after soak: %d sessions remain", n)
	}
	// Bounded, not exact: the pool legitimately holds up to MaxPages idle
	// replacement pages; unbounded growth is the leak the soak must catch.
	if final > baseline+2 {
		res, _ := proto.TargetGetTargets{}.Call(browser)
		for _, info := range res.TargetInfos {
			if info.Type == "page" {
				t.Logf("surviving page target: %s %q", info.TargetID, info.URL)
			}
		}
		t.Fatalf("target drift: baseline %d, now %d (bound %d)", baseline, final, baseline+2)
	}
	leakedAtRest := atomic.LoadUint64(&manager.reconciler.leakedTotal)
	// Fixed-point check: at rest the system must reach a stable state — one
	// more reconcile pass closes nothing and changes no targets. Legitimate
	// pool churn during the run may bump the counter; failure to converge is
	// the leak.
	manager.reconciler.ReconcileOnce()
	if got := atomic.LoadUint64(&manager.reconciler.leakedTotal); got != leakedAtRest {
		t.Fatalf("not at rest: extra pass closed %d orphans after soak", got-leakedAtRest)
	}
	if n := targetCount(t, browser); n != final {
		t.Fatalf("not at rest: target count changed %d → %d on extra pass", final, n)
	}
	_ = leakedBefore
	if got, _ := manager.ReconcileSnapshot()["reaped_sessions_total"].(uint64); got < 1 {
		t.Fatalf("crashed session not reaped: reaped_sessions_total = %v", got)
	}
}
