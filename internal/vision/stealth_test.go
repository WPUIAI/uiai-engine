package vision

import (
	"strings"
	"testing"
)

func TestStealthFromYAMLOffWithoutOptIn(t *testing.T) {
	if st := StealthFromYAML(nil); st.Enabled() {
		t.Fatalf("nil map must leave pool stealth disabled, got %+v", st)
	}
	if st := StealthFromYAML(map[string]any{}); st.Enabled() {
		t.Fatalf("empty stealth map must leave pool stealth disabled, got %+v", st)
	}
	if st := StealthFromYAML(map[string]any{"patch_webdriver": true, "random_user_agent": true}); st.Enabled() {
		t.Fatalf("stealth without apply_to_sessions must not patch pool sessions, got %+v", st)
	}
	if st := (StealthFromYAML(map[string]any{"apply_to_sessions": true, "patch_webdriver": false})); st.Enabled() {
		t.Fatalf("explicit patch_webdriver=false must win, got %+v", st)
	}
}

func TestStealthFromYAMLOptIn(t *testing.T) {
	st := StealthFromYAML(map[string]any{"apply_to_sessions": true, "user_agents": []any{"UA-1", "UA-2"}})
	if !st.Enabled() || !st.RandomUserAgent {
		t.Fatalf("opt-in must enable patching and UA randomization, got %+v", st)
	}
	if len(st.UserAgents) != 2 || st.UserAgents[0] != "UA-1" {
		t.Fatalf("custom UA list not honored: %+v", st.UserAgents)
	}
	ua := st.PickUserAgent()
	if ua != "UA-1" && ua != "UA-2" {
		t.Fatalf("PickUserAgent out of list: %q", ua)
	}
}

func TestStealthEvalJS(t *testing.T) {
	if js := (StealthOptions{}).StealthEvalJS(); js != "" {
		t.Fatalf("disabled options must not emit JS, got %q", js)
	}
	js := (StealthOptions{PatchWebdriver: true}).StealthEvalJS()
	// #87 required surfaces: automation scrub, plugins/mimeTypes, chrome,
	// locale, permissions, WebGL, WebRTC, hardware/dimension, canvas noise.
	for _, want := range []string{
		"webdriver", "languages", "plugins", "mimeTypes", "window.chrome",
		"chrome.csi", "chrome.app", "Permissions", "language",
		"37445", "37446", "UNMASKED_VENDOR_WEBGL",
		"RTCPeerConnection", "hardwareConcurrency", "deviceMemory", "outerWidth",
		"getImageData", "toDataURL",
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("stealth JS missing surface %q", want)
		}
	}
	// Realistic plugins must not be bare numbers (a detectable headless tell).
	if strings.Contains(js, "get: () => [1,2,3,4,5]") {
		t.Fatalf("stealth JS still emits the bare-number plugins tell")
	}
}

func TestStealthIdentitySeedDeterministic(t *testing.T) {
	a := (StealthOptions{PatchWebdriver: true, IdentitySeed: 4242}).StealthEvalJS()
	b := (StealthOptions{PatchWebdriver: true, IdentitySeed: 4242}).StealthEvalJS()
	if a != b {
		t.Fatalf("same identity seed must produce identical JS")
	}
	if !strings.Contains(a, "4242") {
		t.Fatalf("identity seed not embedded in JS: %q", a[:80])
	}
	c := (StealthOptions{PatchWebdriver: true, IdentitySeed: 7777}).StealthEvalJS()
	if strings.Contains(c, "4242") {
		t.Fatalf("different identity seed must not reuse another seed")
	}
}

func TestStealthAppliesTo(t *testing.T) {
	// Disabled never applies.
	if (StealthOptions{}).AppliesTo("https://x.example") {
		t.Fatalf("disabled stealth must not apply")
	}
	// Empty allowlist (opt-in only) applies everywhere.
	if !(StealthOptions{PatchWebdriver: true}).AppliesTo("https://x.example") {
		t.Fatalf("empty allowlist must apply to all opted-in sessions")
	}
	st := StealthOptions{PatchWebdriver: true, AuthorizedTargets: []string{"https://vault.bitwarden.com", "https://github.com"}}
	if !st.AppliesTo("https://vault.bitwarden.com/some/path") {
		t.Fatalf("allowlisted origin must apply")
	}
	if st.AppliesTo("https://evil.example/") {
		t.Fatalf("non-allowlisted origin must NOT apply (guardrail)")
	}
}

func TestStealthAuthorizedTargetsFromYAML(t *testing.T) {
	st := StealthFromYAML(map[string]any{
		"apply_to_sessions":  true,
		"authorized_targets": []any{"https://github.com"},
		"identity_seed":      123,
	})
	if len(st.AuthorizedTargets) != 1 || st.AuthorizedTargets[0] != "https://github.com" {
		t.Fatalf("authorized_targets not parsed: %+v", st.AuthorizedTargets)
	}
	if st.IdentitySeed != 123 {
		t.Fatalf("identity_seed not parsed: %+v", st.IdentitySeed)
	}
}

func TestPickUserAgentDisabled(t *testing.T) {
	if ua := (StealthOptions{PatchWebdriver: true}).PickUserAgent(); ua != "" {
		t.Fatalf("randomization off must return empty UA, got %q", ua)
	}
}

// #351: stealth is the shipped default. The defaulting helper must inject
// apply_to_sessions:true when absent (including a nil map) and never mutate
// the caller's map or override an explicit value.
func TestStealthWithShippedDefaults(t *testing.T) {
	// nil and empty maps become stealth-on.
	for _, in := range []map[string]any{nil, {}} {
		got := StealthWithShippedDefaults(in)
		if v, _ := got["apply_to_sessions"].(bool); !v {
			t.Fatalf("nil/empty map must default apply_to_sessions to true, got %+v", got)
		}
		// And the shipped default actually enables pool stealth.
		if st := StealthFromYAML(got); !st.Enabled() {
			t.Fatalf("shipped default must enable pool stealth, got %+v", st)
		}
	}
	// A map with other settings but no apply_to_sessions keeps them and gains the default.
	in := map[string]any{"patch_webdriver": true, "timezone": "America/Los_Angeles"}
	got := StealthWithShippedDefaults(in)
	if v, _ := got["apply_to_sessions"].(bool); !v {
		t.Fatal("missing apply_to_sessions must default to true")
	}
	if got["timezone"] != "America/Los_Angeles" || got["patch_webdriver"] != true {
		t.Fatalf("existing stealth settings must be preserved: %+v", got)
	}
	if _, ok := in["apply_to_sessions"]; ok {
		t.Fatal("input map must not be mutated")
	}
	// An explicit value always wins (deterministic-mode opt-out).
	if explicit := StealthWithShippedDefaults(map[string]any{"apply_to_sessions": false}); explicit["apply_to_sessions"] != false {
		t.Fatal("explicit false opt-out must be preserved")
	}
	if st := StealthFromYAML(StealthWithShippedDefaults(map[string]any{"apply_to_sessions": false})); st.Enabled() {
		t.Fatal("apply_to_sessions:false must restore raw behavior")
	}
	if on := StealthWithShippedDefaults(map[string]any{"apply_to_sessions": true}); on["apply_to_sessions"] != true {
		t.Fatal("explicit true must be preserved")
	}
}
