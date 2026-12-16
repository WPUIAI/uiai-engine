package vision

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/identity"
	"github.com/go-rod/rod"
)

// TestApplyIdentityYieldsDistinctCoherentPages (#338 acceptance): two
// identities produce non-correlated fingerprints (UA, hardware, timezone all
// follow the identity, not a shared preset), and the same identity re-applied
// reproduces its fingerprint exactly.
//
// Gated: UIAI_BROWSER_TESTS=1.
func TestApplyIdentityYieldsDistinctCoherentPages(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("set UIAI_BROWSER_TESTS=1")
	}
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 3, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	a := &identity.Identity{ID: "alpha", Seed: 101, FingerprintPreset: identity.PresetMacOS,
		Timezone: "America/Los_Angeles", Locale: "en-US"}
	b := &identity.Identity{ID: "beta", Seed: 202, FingerprintPreset: identity.PresetWindows,
		Timezone: "Europe/Berlin", Locale: "de-DE"}
	a.Derive()
	b.Derive()

	type fp struct {
		ua     string
		cores  float64
		mem    float64
		tzName string
		tzOff  float64
	}
	collect := func(t *testing.T, page *rod.Page) fp {
		t.Helper()
		// rod's Eval wraps as (expr).apply(...) — pass a function expression.
		res, err := page.Eval(`() => ({
			ua: navigator.userAgent,
			cores: navigator.hardwareConcurrency,
			mem: navigator.deviceMemory,
			tzName: Intl.DateTimeFormat().resolvedOptions().timeZone,
			tzOff: new Date().getTimezoneOffset(),
		})`)
		if err != nil {
			t.Fatalf("collect fingerprint: %v", err)
		}
		var out struct {
			UA     string  `json:"ua"`
			Cores  float64 `json:"cores"`
			Mem    float64 `json:"mem"`
			TZName string  `json:"tzName"`
			TZOff  float64 `json:"tzOff"`
		}
		if err := res.Value.Unmarshal(&out); err != nil {
			t.Fatalf("decode fingerprint: %v", err)
		}
		return fp{ua: out.UA, cores: out.Cores, mem: out.Mem, tzName: out.TZName, tzOff: out.TZOff}
	}

	pageA, err := pool.GetPage()
	if err != nil {
		t.Fatalf("pool page A: %v", err)
	}
	if err := ApplyIdentity(pageA, a, StealthOptions{}); err != nil {
		t.Fatalf("apply identity A: %v", err)
	}
	fpa := collect(t, pageA)

	pageB, err := pool.GetPage()
	if err != nil {
		t.Fatalf("pool page B: %v", err)
	}
	if err := ApplyIdentity(pageB, b, StealthOptions{}); err != nil {
		t.Fatalf("apply identity B: %v", err)
	}
	fpb := collect(t, pageB)

	// Non-correlation: the two identities must not report the same machine.
	if fpa.ua == fpb.ua {
		t.Errorf("identities share a user agent — not identity-driven: %q", fpa.ua)
	}
	if fpa.cores == fpb.cores && fpa.mem == fpb.mem {
		t.Errorf("identities share hardware (%v/%v) — preset not overridden", fpa.cores, fpa.mem)
	}
	// Coherence: each page reports ITS identity's values.
	if fpa.tzName != "America/Los_Angeles" {
		t.Errorf("identity A timezone not applied: %q", fpa.tzName)
	}
	if fpb.tzName != "Europe/Berlin" {
		t.Errorf("identity B timezone not applied: %q", fpb.tzName)
	}
	if fpa.tzOff == fpb.tzOff {
		t.Errorf("both identities report offset %v — TZ patch inert", fpa.tzOff)
	}

	// Determinism: re-applying identity A to a fresh page reproduces A.
	pageA2, err := pool.GetPage()
	if err != nil {
		t.Fatalf("pool page A2: %v", err)
	}
	if err := ApplyIdentity(pageA2, a, StealthOptions{}); err != nil {
		t.Fatalf("re-apply identity A: %v", err)
	}
	fpa2 := collect(t, pageA2)
	if fpa2.ua != fpa.ua || fpa2.cores != fpa.cores || fpa2.mem != fpa.mem || fpa2.tzName != fpa.tzName {
		t.Errorf("identity A not reproducible:\nfirst=%+v\nagain=%+v", fpa, fpa2)
	}
}

// TestOpenWithIdentityLoadsCookieJar (#338): a cookie-jar file bound to the
// identity is applied to the fresh session's page.
func TestOpenWithIdentityLoadsCookieJar(t *testing.T) {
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

	jar := filepath.Join(t.TempDir(), "jar.json")
	cookieJSON := `[{"name":"uiai_test","value":"jarred","path":"/"}]`
	if err := os.WriteFile(jar, []byte(cookieJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	id := &identity.Identity{ID: "jar-ident", Seed: 99, CookieJarFile: jar}
	id.Derive()

	sess, _, err := manager.OpenWithIdentity(site.URL, 1280, 800, DefaultHostScope(), id)
	if err != nil {
		t.Fatalf("OpenWithIdentity: %v", err)
	}
	defer manager.Close(sess.ID)

	res, err := sess.page.Eval(`() => document.cookie`)
	if err != nil {
		t.Fatalf("eval cookie: %v", err)
	}
	if !strings.Contains(res.Value.Str(), "uiai_test=jarred") {
		t.Errorf("cookie jar not applied: %q", res.Value.Str())
	}
}

// TestOpenWithIdentityAppliesIdentityThroughStore (#338): sessions opened
// with an identity carry it, and the live page reports the identity's values.
func TestOpenWithIdentityAppliesIdentityThroughStore(t *testing.T) {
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

	id := &identity.Identity{ID: "sess-ident", Seed: 555, FingerprintPreset: identity.PresetLinux,
		Timezone: "Asia/Tokyo"}
	id.Derive()

	sess, _, err := manager.OpenWithIdentity(site.URL, 1280, 800, DefaultHostScope(), id)
	if err != nil {
		t.Fatalf("OpenWithIdentity: %v", err)
	}
	defer manager.Close(sess.ID)
	if sess.Identity == nil || sess.Identity.ID != "sess-ident" {
		t.Fatalf("session does not carry identity: %+v", sess.Identity)
	}
	if sess.Identity.HardwareConcurrency == 0 {
		t.Fatal("identity not derived before application")
	}
	// The live page must report the identity's timezone (ApplyIdentity evals
	// the stealth patch immediately, not only on new documents).
	res, err := sess.page.Eval(`() => Intl.DateTimeFormat().resolvedOptions().timeZone`)
	if err != nil {
		t.Fatalf("eval tz: %v", err)
	}
	if res.Value.Str() != "Asia/Tokyo" {
		t.Errorf("session page timezone = %v, want Asia/Tokyo", res.Value.Str())
	}
}
