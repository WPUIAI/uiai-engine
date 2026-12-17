package nettoolkit

import (
	"testing"
	"time"
)

func TestMatchPattern_PrefixAndGlob(t *testing.T) {
	cases := []struct {
		pattern, url string
		want         bool
	}{
		// Prefix form (no wildcards) — the authorized_targets convention.
		{"https://fonts.googleapis.com/", "https://fonts.googleapis.com/css2?family=X", true},
		{"https://fonts.googleapis.com/", "https://fonts.example.com/css", false},
		{"https://api.example.com", "https://api.example.com/v1/users", true},
		{"https://api.example.com", "https://api.example.org/v1", false},
		// Glob form.
		{"https://*.google-analytics.com/*", "https://www.google-analytics.com/collect", true},
		{"https://*.google-analytics.com/*", "https://www.google.com/collect", false},
		{"*/wp-json/*", "https://example.com/wp-json/wp/v2/posts", true},
		{"https://example.com/secret-?.txt", "https://example.com/secret-1.txt", true},
		{"https://example.com/secret-?.txt", "https://example.com/secret-12.txt", false},
		{"*", "anything", true},
		{"", "anything", false},
		// Case sensitivity.
		{"https://EXAMPLE.com/", "https://example.com/", false},
	}
	for _, c := range cases {
		if got := MatchPattern(c.pattern, c.url); got != c.want {
			t.Errorf("MatchPattern(%q, %q) = %v, want %v", c.pattern, c.url, got, c.want)
		}
	}
}

func TestGlobMatch_EdgeCases(t *testing.T) {
	// A trailing '*' must still match when the prefix is exact.
	if !globMatch("abc*", "abc") {
		t.Error("abc* should match abc")
	}
	// '*' in the middle with backtracking.
	if !globMatch("a*b", "ab") {
		t.Error("a*b should match ab (star matches empty)")
	}
	if !globMatch("a*b", "axxb") {
		t.Error("a*b should match axxb")
	}
	if globMatch("a*b", "axxc") {
		t.Error("a*b should not match axxc")
	}
	// '?' does not match empty.
	if globMatch("a?b", "ab") {
		t.Error("a?b should not match ab")
	}
	if !globMatch("a?b", "axb") {
		t.Error("a?b should match axb")
	}
	// Multiple stars.
	if !globMatch("*/foo/*/bar", "x/foo/y/bar") {
		t.Error("multi-star pattern should match")
	}
	// A literal '/foo/' must actually be present; 'x/fooy/bar' lacks it.
	if globMatch("*/foo/*/bar", "x/fooy/bar") {
		t.Error("multi-star pattern should not match when a literal segment is missing")
	}
}

func TestRouteRuleValidate(t *testing.T) {
	valid := []RouteRule{
		{Pattern: "https://x.com/", Action: ActionPassthrough},
		{Pattern: "https://x.com/", Action: ActionFulfill, Status: 200},
		{Pattern: "https://x.com/", Action: ActionAbort},
		{Pattern: "https://x.com/", Action: ActionModify},
	}
	for _, r := range valid {
		if err := r.Validate(); err != nil {
			t.Errorf("expected valid %+v, got %v", r, err)
		}
	}
	invalid := []RouteRule{
		{Pattern: "", Action: ActionPassthrough},
		{Pattern: "   ", Action: ActionPassthrough},
		{Pattern: "https://x.com/", Action: Action("bogus")},
		{Pattern: "https://x.com/", Action: ActionFulfill, Status: 0}, // status < 100
	}
	for _, r := range invalid {
		if err := r.Validate(); err == nil {
			t.Errorf("expected error for %+v", r)
		}
	}
}

func TestRuleSet_FirstMatchWins(t *testing.T) {
	rs, err := NewRuleSet([]RouteRule{
		{Pattern: "https://api.example.com/specific", Action: ActionFulfill, Status: 200, Body: "specific"},
		{Pattern: "https://api.example.com/", Action: ActionAbort},
	})
	if err != nil {
		t.Fatalf("NewRuleSet: %v", err)
	}
	r, ok := rs.Resolve("https://api.example.com/specific")
	if !ok || r.Action != ActionFulfill {
		t.Errorf("expected the specific rule to win, got %+v ok=%v", r, ok)
	}
	r, ok = rs.Resolve("https://api.example.com/other")
	if !ok || r.Action != ActionAbort {
		t.Errorf("expected the broad rule, got %+v ok=%v", r, ok)
	}
	if _, ok := rs.Resolve("https://other.com/"); ok {
		t.Error("expected no match for a non-matching URL")
	}
}

func TestNewRuleSet_RejectsWholeSetOnAnyInvalid(t *testing.T) {
	_, err := NewRuleSet([]RouteRule{
		{Pattern: "https://x.com/", Action: ActionPassthrough},
		{Pattern: "", Action: ActionPassthrough}, // invalid
	})
	if err == nil {
		t.Fatal("expected the whole set to be rejected")
	}
}

func TestGuard_Authorized(t *testing.T) {
	// Empty allowlist = fail open.
	open := Guard{}
	if !open.Authorized("https://anything.com/") {
		t.Error("empty guard should authorize everything")
	}
	g := Guard{Allowed: []string{"https://api.example.com/", "https://cdn.example.net/"}}
	if !g.Authorized("https://api.example.com/v1") {
		t.Error("listed prefix should be authorized")
	}
	if !g.Authorized("https://cdn.example.net/font.woff2") {
		t.Error("listed prefix should be authorized")
	}
	if g.Authorized("https://evil.com/") {
		t.Error("unlisted target should be denied")
	}
}

func TestAuditLog_Bounded(t *testing.T) {
	al := NewAuditLog(2)
	now := time.Now()
	al.Record("https://a.com/", "denied", now)
	al.Record("https://b.com/", "denied", now)
	al.Record("https://c.com/", "denied", now) // evicts a
	if al.Len() != 2 {
		t.Fatalf("expected 2 entries, got %d", al.Len())
	}
	entries := al.Entries()
	if entries[0].URL != "https://b.com/" || entries[1].URL != "https://c.com/" {
		t.Errorf("expected oldest (a) evicted, got %+v", entries)
	}
}

func TestJournal_BoundedAndReplay(t *testing.T) {
	j := NewJournal(2)
	now := time.Now()
	j.Record(JournalEntry{URL: "https://a.com/", Method: "GET", At: now})
	j.Record(JournalEntry{URL: "https://b.com/", Method: "POST", RequestBody: "csrf=OLD", At: now})
	j.Record(JournalEntry{URL: "https://c.com/", Method: "GET", At: now}) // evicts a
	if j.Len() != 2 {
		t.Fatalf("expected 2 entries, got %d", j.Len())
	}

	reqs := j.Replay()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 replay requests, got %d", len(reqs))
	}
	if reqs[0].URL != "https://b.com/" {
		t.Errorf("expected b first (a evicted), got %s", reqs[0].URL)
	}
}

func TestMutation_Apply(t *testing.T) {
	base := ReplayRequest{
		URL:     "https://api.example.com/login",
		Method:  "POST",
		Headers: map[string]string{"X-CSRF-Token": "OLD", "Content-Type": "application/json"},
		Body:    `{"csrf":"OLD","user":"bob"}`,
	}

	// Header set + body replacement.
	m := Mutation{
		SetHeaders:  map[string]string{"X-CSRF-Token": "NEW"},
		BodyReplace: &BodyReplacement{Old: "OLD", New: "NEW"},
	}
	got := m.Apply(base)
	if got.Headers["X-CSRF-Token"] != "NEW" {
		t.Errorf("header not mutated: %v", got.Headers)
	}
	if got.Headers["Content-Type"] != "application/json" {
		t.Errorf("unrelated header should be preserved: %v", got.Headers)
	}
	if got.Body != `{"csrf":"NEW","user":"bob"}` {
		t.Errorf("body not replaced: %s", got.Body)
	}
	// Base must be untouched.
	if base.Headers["X-CSRF-Token"] != "OLD" || base.Body != `{"csrf":"OLD","user":"bob"}` {
		t.Error("Apply must not mutate the receiver")
	}

	// Header removal.
	m2 := Mutation{RemoveHeaders: []string{"X-CSRF-Token"}}
	got2 := m2.Apply(base)
	if _, ok := got2.Headers["X-CSRF-Token"]; ok {
		t.Error("header should be removed")
	}
	if got2.Headers["Content-Type"] != "application/json" {
		t.Error("other headers should survive removal")
	}

	// Full body replacement.
	full := "replaced"
	m3 := Mutation{Body: &full}
	got3 := m3.Apply(base)
	if got3.Body != "replaced" {
		t.Errorf("full body replacement failed: %s", got3.Body)
	}
}

func TestJournal_ReplayWithMutation(t *testing.T) {
	j := NewJournal(10)
	j.Record(JournalEntry{
		URL:            "https://api.example.com/login",
		Method:         "POST",
		RequestHeaders: map[string]string{"X-CSRF-Token": "stale"},
		RequestBody:    `{"csrf":"stale"}`,
	})
	fresh := "fresh-token"
	reqs := j.Replay(Mutation{
		SetHeaders:  map[string]string{"X-CSRF-Token": fresh},
		BodyReplace: &BodyReplacement{Old: "stale", New: fresh},
	})
	if len(reqs) != 1 {
		t.Fatalf("expected 1 replay request, got %d", len(reqs))
	}
	if reqs[0].Headers["X-CSRF-Token"] != fresh {
		t.Errorf("replay header not mutated: %v", reqs[0].Headers)
	}
	if reqs[0].Body != `{"csrf":"fresh-token"}` {
		t.Errorf("replay body not mutated: %s", reqs[0].Body)
	}
}

func TestProbePlan_Validate(t *testing.T) {
	if err := (ProbePlan{URL: "https://x.com/", Count: 5, IntervalMS: 100}).Validate(); err != nil {
		t.Errorf("valid plan rejected: %v", err)
	}
	bad := []ProbePlan{
		{URL: "", Count: 5},
		{URL: "https://x.com/", Count: 0},
		{URL: "https://x.com/", Count: 1001},
		{URL: "https://x.com/", Count: 5, IntervalMS: -1},
	}
	for _, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("expected error for %+v", p)
		}
	}
}
