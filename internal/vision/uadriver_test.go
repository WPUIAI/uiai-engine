package vision

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// #349: UA construction from a version string must track the live browser major
// across platforms, and the parser must handle the product strings Chrome and
// CDP actually emit.
func TestParseChromeMajor(t *testing.T) {
	cases := map[string]int{
		"Google Chrome 156.0.7734.75":  156,
		"HeadlessChrome/156.0.7734.75": 156,
		"Chromium 156.0.7734.75":       156,
		"156.0.7734.75":                156,
		"Chrome/157":                   157,
		"157.0.1":                      157,
		"":                             0,
		"no version here":              0,
	}
	for in, want := range cases {
		if got := ParseChromeMajor(in); got != want {
			t.Errorf("ParseChromeMajor(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestDerivePoolUserAgentsTracksVersion(t *testing.T) {
	// A derived list must carry the given major on all three platforms and fall
	// back to the legacy default for a non-positive version.
	for _, major := range []int{120, 156, 999} {
		ual := DerivePoolUserAgents(major)
		if len(ual) != 3 {
			t.Fatalf("version %d: want 3 platform UAs, got %d", major, len(ual))
		}
		platforms := []string{"Macintosh", "Windows NT", "Linux"}
		for i, ua := range ual {
			if !strings.Contains(ua, "Chrome/"+strconv.Itoa(major)+".0.0.0") {
				t.Errorf("version %d: UA %d missing major: %q", major, i, ua)
			}
			if !strings.Contains(ua, platforms[i]) {
				t.Errorf("version %d: UA %d missing platform %q: %q", major, i, platforms[i], ua)
			}
		}
	}
	// Non-positive version falls back to the legacy default (155).
	fb := DerivePoolUserAgents(0)
	if !strings.Contains(fb[0], "Chrome/155.0.0.0") {
		t.Errorf("version 0 must fall back to 155, got %q", fb[0])
	}
	// The shipped default pool must equal the derived-at-155 list (single source).
	if len(defaultPoolUserAgents) != len(DerivePoolUserAgents(defaultChromeMajor)) {
		t.Fatal("defaultPoolUserAgents must match DerivePoolUserAgents(defaultChromeMajor)")
	}
	for i := range defaultPoolUserAgents {
		if defaultPoolUserAgents[i] != DerivePoolUserAgents(defaultChromeMajor)[i] {
			t.Errorf("default UA %d diverges from derived", i)
		}
	}
}

// #349 acceptance: a live session must advertise the launched browser's major
// version (navigator.userAgent + userAgentData.brands), derived at launch with
// no hardcoded version.
func TestPoolDerivesUserAgentFromLiveBrowser(t *testing.T) {
	if !browserTestsEnabled() {
		t.Skip("requires UIAI_BROWSER_TESTS=1")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<!doctype html><html><body>ua fixture</body></html>"))
	}))
	defer server.Close()
	// Mirror StealthFromYAML's default fill: default UA list, NOT pinned, so the
	// pool must derive the version from the live browser.
	stealth := StealthOptions{PatchWebdriver: true, RandomUserAgent: true, UserAgents: defaultPoolUserAgents}
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true, Stealth: stealth})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sm := NewSessionManager(pool)
	sess, _, err := sm.Open(server.URL, 800, 600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	raw, _, err := sess.Eval(`return JSON.stringify({
		ua: navigator.userAgent,
		brands: (navigator.userAgentData && navigator.userAgentData.brands || []).map(b => b.brand + "/" + b.version)
	})`)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	var out struct {
		UA     string   `json:"ua"`
		Brands []string `json:"brands"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	src, major := pool.UserAgentDiagnostics()
	if src != string(userAgentSourceDerived) || major <= 0 {
		t.Fatalf("UA source = %q major = %d, want derived and major > 0", src, major)
	}
	if !strings.Contains(out.UA, "Chrome/"+strconv.Itoa(major)+".") {
		t.Errorf("navigator.userAgent %q does not carry derived major %d", out.UA, major)
	}
	found := false
	for _, b := range out.Brands {
		if strings.HasPrefix(b, "Google Chrome/") || strings.HasPrefix(b, "Chromium/") {
			if !strings.Contains(b, "/"+strconv.Itoa(major)) {
				t.Errorf("brand %q does not carry derived major %d", b, major)
			}
			found = true
		}
	}
	if !found {
		t.Errorf("no Chrome brand in userAgentData.brands: %v", out.Brands)
	}
}
