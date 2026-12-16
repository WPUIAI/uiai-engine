package vision

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/WPUIAI/uiai-engine/internal/nettoolkit"
)

// interceptEvalString runs a JS expression on the session's page and returns
// its string result. Tests live in-package, so the unexported page is reachable;
// using rod directly avoids the snapshot/sanitize overhead of Session.Eval.
func interceptEvalString(t *testing.T, sess *Session, js string) string {
	t.Helper()
	res, err := sess.page.Eval(js)
	if err != nil {
		t.Fatalf("eval %q: %v", js, err)
	}
	return res.Value.Str()
}

// TestInterceptFulfillsMockedCDNBrowser (#330 acceptance 1): a third-party font
// CDN is mocked with a fulfill rule, so the render is deterministic (the mocked
// CSS applies exactly) and the fulfilled exchange is journaled.
//
// Gated: UIAI_BROWSER_TESTS=1.
func TestInterceptFulfillsMockedCDNBrowser(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head>
			<link rel="stylesheet" href="https://cdn.example.test/fonts.css">
			</head><body><div id="marker" class="mock-marker">x</div></body></html>`))
	}))
	defer site.Close()

	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sm := NewSessionManager(pool)
	sess, _, err := sm.Open(site.URL, 800, 600)
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close(sess.ID)

	err = sess.EnableInterception(InterceptConfig{
		Rules: []nettoolkit.RouteRule{{
			Pattern: "https://cdn.example.test/fonts.css",
			Action:  nettoolkit.ActionFulfill,
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/css"},
			Body:    ".mock-marker { color: rgb(1, 2, 3); }",
		}},
		Record: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Re-navigate so the CDN request is issued under active interception.
	if _, err := sess.Navigate(site.URL); err != nil {
		t.Fatal(err)
	}

	color := interceptEvalString(t, sess, `() => getComputedStyle(document.getElementById('marker')).color`)
	if color != "rgb(1, 2, 3)" {
		t.Fatalf("mocked CDN CSS not applied deterministically; marker color = %q", color)
	}

	found := false
	for _, e := range sess.InterceptJournal() {
		if strings.Contains(e.URL, "cdn.example.test/fonts.css") && e.Status == 200 {
			found = true
		}
	}
	if !found {
		t.Fatal("fulfilled CDN request missing from replay journal")
	}
}

// TestInterceptGuardDeniesAndAuditsBrowser (#330 acceptance 3): a target that is
// not on the authorized-targets allowlist is denied at the guard and the denial
// is recorded in the audit log.
//
// Gated: UIAI_BROWSER_TESTS=1.
func TestInterceptGuardDeniesAndAuditsBrowser(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><body>guard fixture</body></html>`))
	}))
	defer site.Close()

	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sm := NewSessionManager(pool)
	sess, _, err := sm.Open(site.URL, 800, 600)
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close(sess.ID)

	// Allow only the test site; the CDN origin is not authorized.
	err = sess.EnableInterception(InterceptConfig{Allowed: []string{site.URL}})
	if err != nil {
		t.Fatal(err)
	}

	// A fetch to a non-allowlisted origin is denied (the fetch rejects, which we
	// swallow) and the denial must land in the audit log.
	_, _, err = sess.EvalAsync(`await fetch('https://cdn.example.test/x.css').catch(() => {});`, 5000)
	if err != nil {
		t.Fatal(err)
	}

	var denied bool
	for _, e := range sess.InterceptAudit() {
		if strings.Contains(e.URL, "cdn.example.test/x.css") && e.Reason == "guard_denied" {
			denied = true
		}
	}
	if !denied {
		t.Fatalf("guard denial for CDN origin not audited; audit = %+v", sess.InterceptAudit())
	}

	// The allowlisted origin itself must still be reachable (guard fails only on
	// non-matches, not on everything).
	status := interceptEvalString(t, sess, `async () => { const r = await fetch('/'); return String(r.status); }`)
	if status != "200" {
		t.Fatalf("allowlisted origin unexpectedly blocked; fetch('/') = %q", status)
	}
}

// TestInterceptReplayMutatedCSRFRejectedBrowser (#330 acceptance 2): a login
// flow is recorded, then replayed through the page with a mutated CSRF token.
// The server rejects the mutated replay, and the replay envelope surfaces the
// rejection — proving replay inherits the session and mutations take effect.
//
// Gated: UIAI_BROWSER_TESTS=1.
func TestInterceptReplayMutatedCSRFRejectedBrowser(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" && r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			if string(body) == "csrf=good-token" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			} else {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"ok":false,"error":"csrf"}`))
			}
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><body>login</body></html>`))
	}))
	defer site.Close()

	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sm := NewSessionManager(pool)
	sess, _, err := sm.Open(site.URL, 800, 600)
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close(sess.ID)

	// Enable recording after the initial document load so the journal holds only
	// the login POST we are about to make.
	err = sess.EnableInterception(InterceptConfig{Record: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = sess.EvalAsync(`
		await fetch('/login', {
			method: 'POST',
			headers: {'Content-Type': 'application/x-www-form-urlencoded'},
			body: 'csrf=good-token'
		});
	`, 5000)
	if err != nil {
		t.Fatal(err)
	}

	findLogin := func(results []ReplayResult) (ReplayResult, bool) {
		for _, r := range results {
			if r.Method == http.MethodPost && strings.Contains(r.URL, "/login") {
				return r, true
			}
		}
		return ReplayResult{}, false
	}

	// Baseline replay (no mutation): the recorded good-token must be accepted.
	base, ok := findLogin(sess.ReplayIntercepted(nil))
	if !ok {
		t.Fatal("login request not present in replay journal")
	}
	if base.Status != http.StatusOK {
		t.Fatalf("baseline replay should be accepted, got status %d (err=%q)", base.Status, base.Error)
	}

	// Mutated replay: swap the CSRF token; the server must reject it.
	mut := nettoolkit.Mutation{BodyReplace: &nettoolkit.BodyReplacement{Old: "good-token", New: "bad-token"}}
	got, ok := findLogin(sess.ReplayIntercepted([]nettoolkit.Mutation{mut}))
	if !ok {
		t.Fatal("login request not present in mutated replay")
	}
	if got.Status != http.StatusForbidden {
		t.Fatalf("mutated-CSRF replay should be rejected (403), got status %d (err=%q)", got.Status, got.Error)
	}
}
