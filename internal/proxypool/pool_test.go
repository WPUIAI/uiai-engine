package proxypool

import (
	"sync"
	"testing"
	"time"
)

func testPool(t *testing.T, rotation string) *Pool {
	t.Helper()
	p, err := New([]Endpoint{
		{Server: "socks5://10.0.0.1:1080", Label: "berlin", Region: "DE"},
		{Server: "socks5://10.0.0.2:1080", Label: "amsterdam", Region: "NL"},
		{Server: "socks5://10.0.0.3:1080", Label: "newark", Region: "US"},
	}, rotation)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRoundRobinRotatesAndSkipsEvicted(t *testing.T) {
	p := testPool(t, RotationRoundRobin)
	seen := map[string]int{}
	for i := 0; i < 9; i++ {
		ep, err := p.Assign("")
		if err != nil {
			t.Fatal(err)
		}
		seen[ep.Server]++
	}
	if len(seen) != 3 {
		t.Fatalf("round robin did not use all endpoints: %v", seen)
	}
	// Evict one endpoint via the failure threshold; it must stop appearing.
	p.MarkResult("socks5://10.0.0.1:1080", false, 0)
	p.MarkResult("socks5://10.0.0.1:1080", false, 0)
	p.MarkResult("socks5://10.0.0.1:1080", false, 0)
	for i := 0; i < 6; i++ {
		ep, _ := p.Assign("")
		if ep.Server == "socks5://10.0.0.1:1080" {
			t.Fatal("evicted endpoint still assigned")
		}
	}
	// Success clears eviction.
	p.MarkResult("socks5://10.0.0.1:1080", true, 12*time.Millisecond)
	snap := p.HealthSnapshot()
	for _, h := range snap {
		if h.Server == "socks5://10.0.0.1:1080" && !h.Alive {
			t.Fatal("endpoint still marked dead after success")
		}
	}
}

func TestLeastUsedBalances(t *testing.T) {
	p := testPool(t, RotationLeastUsed)
	counts := map[string]int{}
	for i := 0; i < 30; i++ {
		ep, err := p.Assign("")
		if err != nil {
			t.Fatal(err)
		}
		counts[ep.Server]++
	}
	for srv, n := range counts {
		if n < 8 || n > 12 {
			t.Fatalf("least_used unbalanced (%s=%d): %v", srv, n, counts)
		}
	}
}

func TestStickyKeepsCallerOnOneEndpoint(t *testing.T) {
	p := testPool(t, RotationSticky)
	first, err := p.Assign("session-1")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		again, _ := p.Assign("session-1")
		if again.Server != first.Server {
			t.Fatalf("sticky rotated %s -> %s", first.Server, again.Server)
		}
	}
	other, _ := p.Assign("session-2")
	if other.Server == first.Server {
		t.Fatal("sticky gave every caller the same endpoint")
	}
}

func TestResolveBindingForms(t *testing.T) {
	p := testPool(t, RotationRoundRobin)
	if ep, ok := p.Resolve("berlin"); !ok || ep.Region != "DE" {
		t.Fatalf("label resolve failed: %+v %v", ep, ok)
	}
	if ep, ok := p.Resolve("socks5://10.0.0.2:1080"); !ok || ep.Label != "amsterdam" {
		t.Fatalf("server resolve failed: %+v %v", ep, ok)
	}
	if ep, ok := p.Resolve("http://random.proxy:3128"); !ok || ep.Label != "ad-hoc" {
		t.Fatalf("raw URL resolve failed: %+v %v", ep, ok)
	}
	if _, ok := p.Resolve("not-a-proxy"); ok {
		t.Fatal("garbage binding resolved")
	}
}

func TestFailOpenWhenAllEvicted(t *testing.T) {
	p := testPool(t, RotationRoundRobin)
	for i := 0; i < FailureThreshold; i++ {
		for _, srv := range []string{"socks5://10.0.0.1:1080", "socks5://10.0.0.2:1080", "socks5://10.0.0.3:1080"} {
			p.MarkResult(srv, false, 0)
		}
	}
	ep, err := p.Assign("")
	if err != nil {
		t.Fatalf("pool refused to fail open: %v", err)
	}
	if ep.Server == "" {
		t.Fatal("fail-open assigned empty endpoint")
	}
}

func TestNewRejectsBadInput(t *testing.T) {
	if _, err := New(nil, ""); err == nil {
		t.Fatal("empty pool accepted")
	}
	if _, err := New([]Endpoint{{Server: "  "}}, ""); err == nil {
		t.Fatal("blank server accepted")
	}
	if _, err := New([]Endpoint{{Server: "socks5://h:1"}}, "carrier-pigeon"); err == nil {
		t.Fatal("unknown rotation accepted")
	}
}

func TestConcurrentAssignIsSafe(t *testing.T) {
	p := testPool(t, RotationRoundRobin)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if _, err := p.Assign(""); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
}
