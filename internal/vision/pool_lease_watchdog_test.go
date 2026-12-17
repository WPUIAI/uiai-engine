package vision

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod"
)

// TestPoolStatsLeaseObservability is Chrome-free: it verifies the #352 lease
// observability surface (oldest operation lease age, session-page count, task
// ceiling, reclaim counter) without launching a browser. Stats never touches the
// page pointers used as map keys, so zero-value pages are safe here.
func TestPoolStatsLeaseObservability(t *testing.T) {
	p := &Pool{
		maxPages:     2,
		taskMaxAge:   90 * time.Second,
		checkedOut:   make(map[*rod.Page]pageLease),
		watchdogDone: make(chan struct{}),
	}
	p.checkedOut[&rod.Page{}] = pageLease{since: time.Now().Add(-5 * time.Second), session: false}
	p.checkedOut[&rod.Page{}] = pageLease{since: time.Now(), session: true}
	atomic.StoreInt64(&p.watchdogReclaims, 3)

	stats := p.Stats()
	if got := stats["oldest_operation_lease_ms"]; got.(int64) < 5000 {
		t.Fatalf("oldest_operation_lease_ms=%v want >=5000", got)
	}
	if got := stats["session_pages"]; got != 1 {
		t.Fatalf("session_pages=%v want 1", got)
	}
	if got := stats["task_max_age_ms"]; got != int64(90000) {
		t.Fatalf("task_max_age_ms=%v want 90000", got)
	}
	if got := stats["watchdog_reclaims"]; got != int64(3) {
		t.Fatalf("watchdog_reclaims=%v want 3", got)
	}
}

// TestLeaseWatchdogReclaimsStuckOperationLeases verifies the core #352 fix: an
// operation lease that outlives taskMaxAge is reclaimed (slot + counters
// released) so a hung task can no longer pin every pool slot forever.
func TestLeaseWatchdogReclaimsStuckOperationLeases(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 2, AllowPrivateURLs: true, TaskMaxAge: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// Saturate both slots with operation leases (GetPage).
	if _, err := pool.GetPage(); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.GetPage(); err != nil {
		t.Fatal(err)
	}
	if pool.active != 2 {
		t.Fatalf("active=%d want 2", pool.active)
	}

	// Backdate both operation leases past taskMaxAge (deterministic, no sleeps).
	pool.mu.Lock()
	past := time.Now().Add(-2 * time.Hour)
	for pg := range pool.checkedOut {
		pool.checkedOut[pg] = pageLease{since: past, session: false}
	}
	pool.mu.Unlock()

	if reclaimed := pool.reclaimStuckLeases(); reclaimed != 2 {
		t.Fatalf("reclaimed=%d want 2", reclaimed)
	}
	if pool.active != 0 {
		t.Fatalf("active after reclaim=%d want 0", pool.active)
	}
	pool.mu.Lock()
	remaining := len(pool.checkedOut)
	pool.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("checkedOut len=%d want 0", remaining)
	}
	if got := atomic.LoadInt64(&pool.watchdogReclaims); got != 2 {
		t.Fatalf("watchdogReclaims=%d want 2", got)
	}

	// The freed slot must be immediately reusable (pool no longer pinned).
	page, err := pool.GetPage()
	if err != nil {
		t.Fatalf("fresh GetPage after reclaim failed (pool still pinned?): %v", err)
	}
	pool.ReleasePage(page)
}

// TestLeaseWatchdogProtectsSessionLeases verifies sessions are exempt from the
// watchdog and that a late release of a reclaimed page is a safe no-op (no
// double-decrement, no panic).
func TestLeaseWatchdogProtectsSessionLeases(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 2, AllowPrivateURLs: true, TaskMaxAge: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	sessPage, err := pool.GetPageSession()
	if err != nil {
		t.Fatal(err)
	}
	// Backdate the session lease; it must survive the watchdog regardless of age.
	pool.mu.Lock()
	pool.checkedOut[sessPage] = pageLease{since: time.Now().Add(-2 * time.Hour), session: true}
	pool.mu.Unlock()

	if reclaimed := pool.reclaimStuckLeases(); reclaimed != 0 {
		t.Fatalf("session lease reclaimed=%d want 0 (sessions are exempt)", reclaimed)
	}
	if pool.active != 1 {
		t.Fatalf("active=%d want 1 (session lease retained)", pool.active)
	}

	// Normal release, then a duplicate release: the second must be a safe no-op.
	pool.ReleasePage(sessPage)
	if pool.active != 0 {
		t.Fatalf("active after release=%d want 0", pool.active)
	}
	pool.ReleasePage(sessPage) // already released/reclaimed — must not panic or go negative
	if pool.active != 0 {
		t.Fatalf("active after double-release=%d want 0", pool.active)
	}
}