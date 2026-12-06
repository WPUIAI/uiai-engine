package vision

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// Real-browser proof that the pool applies (or does not apply) the stealth
// fingerprint patch based on the apply_to_sessions opt-in.
func TestPoolStealthFingerprintPatch(t *testing.T) {
	if os.Getenv("UIAI_AUTH_TESTS") == "" {
		t.Skip("requires UIAI_AUTH_TESTS=1")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<!doctype html><html><body><p>stealth fixture</p></body></html>"))
	}))
	defer server.Close()

	cases := []struct {
		name         string
		stealth      StealthOptions
		wantNoDriver bool
		wantUA       string
	}{
		{"stealth-off", StealthOptions{}, false, ""},
		{"stealth-on", StealthOptions{PatchWebdriver: true, RandomUserAgent: true, UserAgents: []string{"StealthFixtureUA/1.0"}}, true, "StealthFixtureUA/1.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true, Stealth: tc.stealth})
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
				webdriver: navigator.webdriver,
				ua: navigator.userAgent,
				langs: navigator.languages
			})`)
			if err != nil {
				t.Fatalf("eval: %v", err)
			}
			var out struct {
				Webdriver any      `json:"webdriver"`
				UA        string   `json:"ua"`
				Langs     []string `json:"langs"`
			}
			if err := json.Unmarshal([]byte(raw), &out); err != nil {
				t.Fatalf("decode %q: %v", raw, err)
			}
			if tc.wantNoDriver {
				if out.Webdriver != nil {
					t.Fatalf("stealth-on: navigator.webdriver should be undefined, got %v", out.Webdriver)
				}
				if out.UA != tc.wantUA {
					t.Fatalf("stealth-on: UA not overridden, got %q (raw=%q)", out.UA, raw)
				}
				if len(out.Langs) != 2 || !strings.HasPrefix(out.Langs[0], "en-US") {
					t.Fatalf("stealth-on: languages not patched, got %v", out.Langs)
				}
			} else {
				if strings.Contains(out.UA, "StealthFixtureUA") {
					t.Fatalf("stealth-off: fixture UA must not be present, got %q", out.UA)
				}
				if out.UA == "" {
					t.Fatalf("stealth-off: default UA should be present (raw=%q)", raw)
				}
			}
		})
	}
}
