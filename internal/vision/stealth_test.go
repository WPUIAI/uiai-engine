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
	for _, want := range []string{"webdriver", "languages", "plugins", "window.chrome"} {
		if !strings.Contains(js, want) {
			t.Fatalf("stealth JS missing %q", want)
		}
	}
}

func TestPickUserAgentDisabled(t *testing.T) {
	if ua := (StealthOptions{PatchWebdriver: true}).PickUserAgent(); ua != "" {
		t.Fatalf("randomization off must return empty UA, got %q", ua)
	}
}
