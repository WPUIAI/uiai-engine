package vision

import (
	"crypto/rand"
	"math/big"
)

// defaultPoolUserAgents is the desktop UA pool used when random_user_agent is
// on and no explicit list is configured.
var defaultPoolUserAgents = []string{
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36",
	"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36",
}

// StealthOptions controls anti-detection hardening applied to engine browser
// pages. It is the single source of truth for the fingerprint patch so the
// ordinary session pool and the proxied captcha solver patch identically.
//
// A zero value means stealth is OFF (plain pool behavior, unchanged for
// existing deployments).
type StealthOptions struct {
	PatchWebdriver  bool
	RandomUserAgent bool
	UserAgents      []string
}

func (s StealthOptions) Enabled() bool { return s.PatchWebdriver }

// StealthEvalJS returns the document-level anti-detection script applied via
// Page.EvalOnNewDocument. It hides the automation fingerprint that challenge
// widgets (Cloudflare Turnstile, reCAPTCHA) probe at page load.
func (s StealthOptions) StealthEvalJS() string {
	if !s.Enabled() {
		return ""
	}
	return `
		Object.defineProperty(navigator, 'webdriver', {get: () => undefined});
		Object.defineProperty(navigator, 'languages', {get: () => ['en-US', 'en']});
		Object.defineProperty(navigator, 'plugins', {get: () => [1,2,3,4,5]});
		window.chrome = {runtime: {}, loadTimes: function(){}, csi: function(){}};
		delete navigator.__proto__.webdriver;
	`
}

// PickUserAgent returns a random desktop UA from the configured list (or ""
// when randomization is off). Uses crypto/rand so the fingerprint is not
// predictable.
func (s StealthOptions) PickUserAgent() string {
	if !s.RandomUserAgent || len(s.UserAgents) == 0 {
		return ""
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(s.UserAgents))))
	if err != nil {
		return s.UserAgents[0]
	}
	return s.UserAgents[int(n.Int64())]
}

// StealthFromYAML converts the captcha.stealth YAML map into pool-session
// options. Patching ordinary sessions is an explicit opt-in: the stealth map
// must set apply_to_sessions: true. Absent or nil maps leave pool pages
// untouched.
func StealthFromYAML(m map[string]any) StealthOptions {
	if m == nil {
		return StealthOptions{}
	}
	apply, _ := m["apply_to_sessions"].(bool)
	if !apply {
		return StealthOptions{}
	}
	st := StealthOptions{PatchWebdriver: true, RandomUserAgent: true}
	if v, ok := m["patch_webdriver"].(bool); ok {
		st.PatchWebdriver = v
	}
	if v, ok := m["random_user_agent"].(bool); ok {
		st.RandomUserAgent = v
	}
	if v, ok := m["user_agents"].([]any); ok {
		st.UserAgents = nil
		for _, ua := range v {
			if s, ok := ua.(string); ok && s != "" {
				st.UserAgents = append(st.UserAgents, s)
			}
		}
	}
	if len(st.UserAgents) == 0 {
		st.UserAgents = defaultPoolUserAgents
	}
	return st
}
