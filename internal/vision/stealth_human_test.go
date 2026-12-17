package vision

import (
	"strings"
	"testing"
)

// TestUserAgentOverrideCoherence verifies that the CDP user-agent override
// keeps every detection channel in agreement (#346 90b): UA string, platform,
// and Sec-CH-UA client-hint metadata must describe the same browser major.
func TestUserAgentOverrideCoherence(t *testing.T) {
	cases := []struct {
		ua       string
		platform string
		major    string
	}{
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36", "macOS", "155"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36", "Windows", "155"},
		{"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36", "Linux", "155"},
	}
	for _, c := range cases {
		ov := UserAgentOverride(c.ua)
		if ov.UserAgent != c.ua {
			t.Fatalf("UA string not preserved")
		}
		if ov.AcceptLanguage == "" {
			t.Fatalf("accept-language must be set alongside the UA")
		}
		if ov.Platform != c.platform {
			t.Fatalf("platform mismatch: got %q want %q", ov.Platform, c.platform)
		}
		md := ov.UserAgentMetadata
		if md == nil {
			t.Fatalf("user agent metadata missing for known UA shape")
		}
		if md.Platform != c.platform {
			t.Fatalf("metadata platform mismatch: %q", md.Platform)
		}
		if md.FullVersion != c.major+".0.0.0" {
			t.Fatalf("metadata full version mismatch: %q", md.FullVersion)
		}
		foundChrome := false
		for _, b := range md.Brands {
			if b.Brand == "Google Chrome" && b.Version == c.major {
				foundChrome = true
			}
		}
		if !foundChrome {
			t.Fatalf("client hints must advertise Chrome %s", c.major)
		}
	}
}

// TestUserAgentOverrideUnknownShapeNeverGuesses guards the fail-safe side:
// an unrecognized UA string overrides only the string, never fabricates hints.
func TestUserAgentOverrideUnknownShapeNeverGuesses(t *testing.T) {
	ov := UserAgentOverride("SomeCustomBrowser/1.0")
	if ov.UserAgentMetadata != nil {
		t.Fatal("unknown UA shape must not produce client hints")
	}
	if ov.Platform != "" {
		t.Fatal("unknown UA shape must not fabricate a platform")
	}
}

// TestStealthEvalJSPreservesRTCAndFiltersPrivateCandidates verifies the
// WebRTC fix (#346 90e): constructors stay (their absence is a detector) and
// private-IP candidates are filtered from the event stream.
func TestStealthEvalJSPreservesRTCAndFiltersPrivateCandidates(t *testing.T) {
	opts := StealthOptions{PatchWebdriver: true}
	js := opts.StealthEvalJS()
	if strings.Contains(js, "delete window.RTCPeerConnection") {
		t.Fatal("stealth must not delete RTCPeerConnection — absence is itself a bot signal")
	}
	if !strings.Contains(js, "RTCPeerConnection.prototype") || !strings.Contains(js, "icecandidate") {
		t.Fatal("stealth must wrap icecandidate event delivery")
	}
	// The filter is a regex; check its distinctive fragments rather than
	// literal dotted strings.
	for _, priv := range []string{"127(?:", "10(?:", "192\\.168(?:", "172\\.(?:", "169\\.254(?:", "::1"} {
		if !strings.Contains(js, priv) {
			t.Fatalf("private candidate filter missing %s", priv)
		}
	}
}

// TestStealthEvalJSTimezonePatch verifies the timezone coherence patch
// (#346 90d): configured zones are reported; unset zones leave the host TZ.
func TestStealthEvalJSTimezonePatch(t *testing.T) {
	opts := StealthOptions{PatchWebdriver: true, Timezone: "America/Los_Angeles"}
	js := opts.StealthEvalJS()
	if !strings.Contains(js, "America/Los_Angeles") {
		t.Fatal("configured timezone must appear in the patch")
	}
	if !strings.Contains(js, "getTimezoneOffset") || !strings.Contains(js, "resolvedOptions") {
		t.Fatal("timezone patch must cover Date and Intl")
	}
	plain := StealthOptions{PatchWebdriver: true}
	if strings.Contains(plain.StealthEvalJS(), "America/Los_Angeles") {
		t.Fatal("timezone patch must be inert when unset")
	}
	// Invalid zones are ignored rather than injected raw.
	bad := StealthOptions{PatchWebdriver: true, Timezone: "Not/AZone"}
	if strings.Contains(bad.StealthEvalJS(), "Not/AZone") {
		t.Fatal("invalid timezone must not be injected")
	}
}

// TestStealthEvalJSHardwareIsSeeded verifies hardware coherence is derived
// from the identity seed rather than hardcoded (#346 90e).
func TestStealthEvalJSHardwareIsSeeded(t *testing.T) {
	a := StealthOptions{PatchWebdriver: true, IdentitySeed: 1}.StealthEvalJS()
	b := StealthOptions{PatchWebdriver: true, IdentitySeed: 99}.StealthEvalJS()
	if !strings.Contains(a, "hardwareConcurrency") || !strings.Contains(a, "CORES[SEED") {
		t.Fatal("hardware values must derive from the identity seed")
	}
	if strings.Contains(a, "get: () => 8") {
		t.Fatal("hardcoded hardware values must be gone")
	}
	_ = b
}

// TestPaceConfigMotionProfiles verifies the new motion-profile fields of the
// pace config (#346 90c): valid values enable the humanized helpers, invalid
// ones are rejected, and instant mode still refuses them.
func TestPaceConfigMotionProfiles(t *testing.T) {
	seed := int64(7)
	p, err := newSessionPacer(PaceConfig{Mode: "human", Seed: &seed, PointerProfile: "humanized", ScrollingProfile: "humanized", NavigationProfile: "humanized"})
	if err != nil {
		t.Fatalf("valid humanized profiles rejected: %v", err)
	}
	if !p.pointerHumanized() || !p.scrollHumanized() || !p.navigationHumanized() {
		t.Fatal("humanized profiles not recognized")
	}
	d := p.navigationDelay()
	if d < 300*1e6 || d > 1500*1e6 {
		t.Fatalf("navigation delay out of 300..1500ms clamp: %v", d)
	}
	for _, bad := range []PaceConfig{
		{Mode: "human", PointerProfile: "teleport"},
		{Mode: "human", ScrollingProfile: "smooth-ish"},
		{Mode: "human", NavigationProfile: "warp"},
		{Mode: "instant", NavigationProfile: "humanized"},
	} {
		if _, err := newSessionPacer(bad); err == nil {
			t.Fatalf("invalid pace profile accepted: %+v", bad)
		}
	}
	// Zero-value pace (no profiles) stays fully backward compatible.
	plain, err := newSessionPacer(PaceConfig{Mode: "human"})
	if err != nil {
		t.Fatalf("plain human pace rejected: %v", err)
	}
	if plain.pointerHumanized() || plain.scrollHumanized() || plain.navigationHumanized() {
		t.Fatal("unset motion profiles must stay direct")
	}
	var nilPacer *sessionPacer
	if nilPacer.pointerHumanized() || nilPacer.scrollHumanized() || nilPacer.navigationHumanized() {
		t.Fatal("nil pacer must report direct for every motion profile")
	}
}
