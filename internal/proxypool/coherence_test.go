package proxypool

import "testing"

func TestCheckCoherenceMatches(t *testing.T) {
	if w := CheckCoherence("de-DE", "Europe/Berlin", "DE"); len(w) != 0 {
		t.Fatalf("coherent DE identity flagged: %+v", w)
	}
	if w := CheckCoherence("en-US", "America/New_York", "US"); len(w) != 0 {
		t.Fatalf("coherent US identity flagged: %+v", w)
	}
	if w := CheckCoherence("ja-JP", "Asia/Tokyo", "JP"); len(w) != 0 {
		t.Fatalf("coherent JP identity flagged: %+v", w)
	}
}

func TestCheckCoherenceFlagsMismatch(t *testing.T) {
	// German identity through a US proxy: both TZ and locale mismatch.
	w := CheckCoherence("de-DE", "Europe/Berlin", "US")
	if len(w) != 2 {
		t.Fatalf("expected 2 warnings, got %d: %+v", len(w), w)
	}
	fields := map[string]bool{}
	for _, x := range w {
		fields[x.Field] = true
	}
	if !fields["timezone"] || !fields["locale"] {
		t.Fatalf("expected timezone+locale warnings, got %+v", w)
	}
}

func TestCheckCoherenceSingleFieldMismatch(t *testing.T) {
	// Correct TZ continent but wrong locale.
	w := CheckCoherence("fr-FR", "Europe/Berlin", "DE")
	if len(w) != 1 || w[0].Field != "locale" {
		t.Fatalf("expected only a locale warning, got %+v", w)
	}
}

func TestCheckCoherenceSkipsUnknownRegion(t *testing.T) {
	// Unknown region: never invent an expectation.
	if w := CheckCoherence("xx-XX", "Mars/Olympus", "ZZ"); len(w) != 0 {
		t.Fatalf("unknown region should skip, got %+v", w)
	}
	// Empty locale/TZ: nothing to check.
	if w := CheckCoherence("", "", "DE"); len(w) != 0 {
		t.Fatalf("empty fields should skip, got %+v", w)
	}
}

func TestTargetAuthorizedGuardrail(t *testing.T) {
	p, err := NewWithPolicy([]Endpoint{{Server: "socks5://h:1"}}, "", []string{"https://a.example", "https://b.example/x"}, "warn")
	if err != nil {
		t.Fatal(err)
	}
	if !p.TargetAuthorized("https://a.example/page") {
		t.Fatal("exact origin denied")
	}
	if !p.TargetAuthorized("https://b.example/x/y") {
		t.Fatal("path-prefix origin denied")
	}
	if p.TargetAuthorized("https://evil.example/") {
		t.Fatal("unauthorized origin accepted")
	}
	if p.TargetAuthorized("http://a.example/") {
		t.Fatal("scheme mismatch should deny (https allowlist vs http target)")
	}
	// Empty allowlist = allow-all.
	p2, _ := New([]Endpoint{{Server: "socks5://h:1"}}, "")
	if !p2.TargetAuthorized("https://anything.example/") {
		t.Fatal("empty allowlist should allow all")
	}
}

func TestCoherenceModeValidation(t *testing.T) {
	if _, err := NewWithPolicy([]Endpoint{{Server: "socks5://h:1"}}, "", nil, "carrier-pigeon"); err == nil {
		t.Fatal("unknown coherence mode accepted")
	}
	p, err := NewWithPolicy([]Endpoint{{Server: "socks5://h:1"}}, "", nil, "block")
	if err != nil {
		t.Fatal(err)
	}
	if p.CoherenceMode() != "block" {
		t.Fatalf("coherence mode not preserved: %q", p.CoherenceMode())
	}
}

func TestAssignStickyHoldsEvenUnderRoundRobin(t *testing.T) {
	p, err := New([]Endpoint{{Server: "socks5://a:1"}, {Server: "socks5://b:1"}, {Server: "socks5://c:1"}}, RotationRoundRobin)
	if err != nil {
		t.Fatal(err)
	}
	first, ok := p.AssignSticky("key-1")
	if !ok {
		t.Fatal("assign failed")
	}
	for i := 0; i < 5; i++ {
		ep, ok := p.AssignSticky("key-1")
		if !ok || ep.Server != first.Server {
			t.Fatalf("sticky not held: want %s got %s", first.Server, ep.Server)
		}
	}
}

func TestAssignStickyRebindsAfterEviction(t *testing.T) {
	p, err := New([]Endpoint{{Server: "socks5://a:1"}, {Server: "socks5://b:1"}}, RotationRoundRobin)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := p.AssignSticky("k")
	// Drive the bound endpoint past the failure threshold → evicted.
	for i := 0; i < FailureThreshold; i++ {
		p.MarkResult(first.Server, false, 0)
	}
	rebound, ok := p.AssignSticky("k")
	if !ok {
		t.Fatal("reassign failed")
	}
	if rebound.Server == first.Server {
		t.Fatal("evicted endpoint still sticky-bound")
	}
	// The new binding holds.
	again, _ := p.AssignSticky("k")
	if again.Server != rebound.Server {
		t.Fatalf("rebind not held: %s then %s", rebound.Server, again.Server)
	}
}
