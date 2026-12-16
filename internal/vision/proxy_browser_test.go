package vision

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/identity"
	"github.com/WPUIAI/uiai-engine/internal/proxypool"
)

// lanTestSite binds the test server to 0.0.0.0 and returns its URL via a
// global-unicast IPv4 (not loopback, not link-local). Chrome's proxy stack
// hard-bypasses loopback, so a 127.0.0.1 site never reaches the proxy; a LAN
// address does. ok=false when no suitable address exists (routing assertions
// then skip; context/cookie separation is still verified).
func lanTestSite(t *testing.T) (string, bool) {
	t.Helper()
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	site := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><title>soak</title><body>governed</body></html>"))
	}))
	site.Listener.Close()
	site.Listener = ln
	site.Start()
	t.Cleanup(site.Close)
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return site.URL, false
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() || ipn.IP.To4() == nil {
			continue
		}
		port := ln.Addr().(*net.TCPAddr).Port
		return "http://" + ipn.IP.String() + ":" + itoa(port), true
	}
	return site.URL, false
}

// startTestProxy is a minimal HTTP forwarding proxy that records every
// request it forwards, standing in for a real egress node.
func startTestProxy(t *testing.T) (*httptest.Server, *sync.Mutex, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Host+r.URL.Path)
		mu.Unlock()
		resp, err := http.Get(r.URL.String())
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(px.Close)
	return px, &mu, &seen
}

func seenCopy(mu *sync.Mutex, seen *[]string) []string {
	mu.Lock()
	defer mu.Unlock()
	out := make([]string, len(*seen))
	copy(out, *seen)
	return out
}

// TestProxiedIdentitiesEgressSeparately (#339 acceptance): two identities
// bound to different pool endpoints open concurrent sessions through
// different browser contexts — different egress, different cookie jars —
// while the native pool stays proxy-free.
//
// Gated: UIAI_BROWSER_TESTS=1.
func TestProxiedIdentitiesEgressSeparately(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	siteURL, haveLAN := lanTestSite(t)
	pxA, muA, seenA := startTestProxy(t)
	pxB, muB, seenB := startTestProxy(t)

	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 4, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := NewSessionManagerWithPoolsOptions(pool, SessionLimits{MaxGlobal: 6, IdleTTL: time.Minute})
	defer manager.StopReconciler()

	pp, err := proxypool.New([]proxypool.Endpoint{
		{Server: pxA.URL, Label: "px-a", Region: "DE"},
		{Server: pxB.URL, Label: "px-b", Region: "NL"},
	}, proxypool.RotationRoundRobin)
	if err != nil {
		t.Fatal(err)
	}
	manager.SetProxyPool(pp)

	idA := &identity.Identity{ID: "egress-a", Seed: 11, FingerprintPreset: identity.PresetMacOS, ProxyBinding: "px-a"}
	idA.Derive()
	idB := &identity.Identity{ID: "egress-b", Seed: 22, FingerprintPreset: identity.PresetWindows, ProxyBinding: "px-b"}
	idB.Derive()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = ctx

	sessA, _, err := manager.OpenWithIdentity(siteURL, 1024, 768, DefaultHostScope(), idA)
	if err != nil {
		t.Fatalf("open A: %v", err)
	}
	defer manager.Close(sessA.ID)
	sessB, _, err := manager.OpenWithIdentity(siteURL, 1024, 768, DefaultHostScope(), idB)
	if err != nil {
		t.Fatalf("open B: %v", err)
	}
	defer manager.Close(sessB.ID)

	// Distinct egress: each proxy saw its session's navigation, no cross-leak.
	if haveLAN {
		aSaw := strings.Join(seenCopy(muA, seenA), "|")
		bSaw := strings.Join(seenCopy(muB, seenB), "|")
		siteHost := strings.TrimPrefix(siteURL, "http://")
		if !strings.Contains(aSaw, siteHost) {
			t.Errorf("proxy A never saw the navigation: %s", aSaw)
		}
		if !strings.Contains(bSaw, siteHost) {
			t.Errorf("proxy B never saw the navigation: %s", bSaw)
		}
	} else {
		t.Log("no global-unicast IPv4 available; skipping egress-routing assertion (loopback is proxy-bypassed by Chrome)")
	}

	// Distinct contexts: the two sessions report different browser context IDs.
	statsA := sessA.pool.(*proxiedSource).Stats()
	statsB := sessB.pool.(*proxiedSource).Stats()
	if statsA["browser_context_id"] == statsB["browser_context_id"] {
		t.Errorf("sessions share a browser context: %v", statsA["browser_context_id"])
	}
	if statsA["proxy_server"] != pxA.URL || statsB["proxy_server"] != pxB.URL {
		t.Errorf("proxy stats wrong: A=%v B=%v", statsA["proxy_server"], statsB["proxy_server"])
	}

	// Cookie isolation: a cookie set in A's context is invisible in B's.
	if _, err := sessA.page.Eval(`() => { document.cookie = "egress=only-a; path=/"; return 1; }`); err != nil {
		t.Fatalf("set cookie A: %v", err)
	}
	resB, err := sessB.page.Eval(`() => document.cookie`)
	if err != nil {
		t.Fatalf("read cookie B: %v", err)
	}
	if strings.Contains(resB.Value.Str(), "egress=only-a") {
		t.Errorf("cookie jar leaked across proxied contexts: %q", resB.Value.Str())
	}
	resA, err := sessA.page.Eval(`() => document.cookie`)
	if err != nil {
		t.Fatalf("read cookie A: %v", err)
	}
	if !strings.Contains(resA.Value.Str(), "egress=only-a") {
		t.Errorf("cookie missing in its own context: %q", resA.Value.Str())
	}
}

// TestProxiedIdentityUnboundBindingFailsClosed (#339): a binding that
// resolves to nothing is a hard error, not a silent direct egress.
func TestProxiedIdentityUnboundBindingFailsClosed(t *testing.T) {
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
	px, _, _ := startTestProxy(t)
	pp, err := proxypool.New([]proxypool.Endpoint{{Server: px.URL, Label: "only"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	manager.SetProxyPool(pp)

	id := &identity.Identity{ID: "bad-binding", Seed: 5, ProxyBinding: "nowhere"}
	id.Derive()
	if _, _, err := manager.OpenWithIdentity(site.URL, 800, 600, DefaultHostScope(), id); err == nil {
		t.Fatal("unresolvable binding opened a session silently")
	} else if !strings.Contains(err.Error(), "does not resolve") {
		t.Fatalf("wrong error: %v", err)
	}
}

// TestProxiedCoherenceBlockMode (#341): an identity whose locale/TZ is
// incoherent with the proxy egress region is refused when coherence_mode=block.
func TestProxiedCoherenceBlockMode(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	siteURL, haveLAN := lanTestSite(t)
	if !haveLAN {
		t.Skip("no global-unicast IPv4")
	}
	px, _, _ := startTestProxy(t)
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 2, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := NewSessionManagerWithPoolsOptions(pool, SessionLimits{MaxGlobal: 4, IdleTTL: time.Minute})
	defer manager.StopReconciler()
	pp, err := proxypool.NewWithPolicy([]proxypool.Endpoint{{Server: px.URL, Label: "us", Region: "US"}}, "", nil, "block")
	if err != nil {
		t.Fatal(err)
	}
	manager.SetProxyPool(pp)

	// German identity through a US proxy: incoherent.
	id := &identity.Identity{ID: "de-in-us", Seed: 7, FingerprintPreset: identity.PresetCustom, ProxyBinding: "us", Locale: "de-DE", Timezone: "Europe/Berlin"}
	if _, _, err := manager.OpenWithIdentity(siteURL, 800, 600, DefaultHostScope(), id); err == nil {
		t.Fatal("incoherent identity+proxy accepted in block mode")
	} else if !strings.Contains(err.Error(), "incoherent") {
		t.Fatalf("wrong error: %v", err)
	}

	// Coherent identity opens fine.
	ok := &identity.Identity{ID: "us-ok", Seed: 8, FingerprintPreset: identity.PresetCustom, ProxyBinding: "us", Locale: "en-US", Timezone: "America/New_York"}
	sess, _, err := manager.OpenWithIdentity(siteURL, 800, 600, DefaultHostScope(), ok)
	if err != nil {
		t.Fatalf("coherent identity refused: %v", err)
	}
	manager.Close(sess.ID)
}

// TestProxiedGuardrailDeniedTarget (#341): a target outside authorized_targets
// egresses directly — the proxy never sees its navigation.
func TestProxiedGuardrailDeniedTarget(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	allowed, haveLAN := lanTestSite(t)
	if !haveLAN {
		t.Skip("no global-unicast IPv4")
	}
	// A second 0.0.0.0 site on a different port, also LAN-reachable but NOT
	// in the allowlist.
	denied, _ := lanTestSite(t)
	allowedOrigin := strings.TrimSuffix(allowed, "/")

	px, mu, seen := startTestProxy(t)
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 3, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := NewSessionManagerWithPoolsOptions(pool, SessionLimits{MaxGlobal: 5, IdleTTL: time.Minute})
	defer manager.StopReconciler()
	pp, err := proxypool.NewWithPolicy([]proxypool.Endpoint{{Server: px.URL, Label: "p"}}, "", []string{allowedOrigin}, "warn")
	if err != nil {
		t.Fatal(err)
	}
	manager.SetProxyPool(pp)

	id := &identity.Identity{ID: "guarded", Seed: 9, ProxyBinding: "p"}
	id.Derive()

	// Authorized target: proxy sees it.
	sessA, _, err := manager.OpenWithIdentity(allowed, 800, 600, DefaultHostScope(), id)
	if err != nil {
		t.Fatalf("open allowed: %v", err)
	}
	manager.Close(sessA.ID)
	// Denied target: proxy must NOT see it (direct egress).
	sessB, _, err := manager.OpenWithIdentity(denied, 800, 600, DefaultHostScope(), id)
	if err != nil {
		t.Fatalf("open denied: %v", err)
	}
	manager.Close(sessB.ID)

	s := strings.Join(seenCopy(mu, seen), "|")
	allowedHost := strings.TrimPrefix(allowed, "http://")
	deniedHost := strings.TrimPrefix(denied, "http://")
	if !strings.Contains(s, allowedHost) {
		t.Errorf("authorized target did not egress through proxy: %s", s)
	}
	if strings.Contains(s, deniedHost) {
		t.Errorf("denied target egressed through proxy anyway: %s", s)
	}
}
