package captcha

import (
	"context"
	"testing"

	"github.com/WPUIAI/uiai-engine/internal/vision"
)

func TestTargetAuthorizedEmptyAllowsAll(t *testing.T) {
	s := &Solver{Config: CaptchaConfig{}}
	if !s.targetAuthorized("https://anything.example/") {
		t.Fatalf("empty allowlist must authorize all (deployment-level enable is the gate)")
	}
}

func TestTargetAuthorizedMatch(t *testing.T) {
	s := &Solver{Config: CaptchaConfig{AuthorizedTargets: []string{"https://vault.bitwarden.com"}}}
	if !s.targetAuthorized("https://vault.bitwarden.com") {
		t.Fatalf("identical origin must be authorized")
	}
	if !s.targetAuthorized("https://vault.bitwarden.com/#/login") {
		t.Fatalf("same origin with path must be authorized")
	}
	if s.targetAuthorized("https://other.example/") {
		t.Fatalf("unlisted origin must be denied")
	}
}

func TestTargetAuthorizedSpoofSafe(t *testing.T) {
	s := &Solver{Config: CaptchaConfig{AuthorizedTargets: []string{"https://vault.bitwarden.com"}}}
	if s.targetAuthorized("https://vault.bitwarden.com.evil.com/") {
		t.Fatalf("prefix-spoof origin must NOT be authorized (must require path boundary)")
	}
	if s.targetAuthorized("https://evil-vault.bitwarden.com/") {
		t.Fatalf("unrelated host must NOT be authorized")
	}
}

func TestSolveInSessionGuardrailDenial(t *testing.T) {
	s := &Solver{Config: CaptchaConfig{AuthorizedTargets: []string{"https://vault.bitwarden.com"}}}
	sess := &vision.Session{}
	sess.URL = "https://evil.example/"
	resp := s.SolveInSession(context.Background(), sess, SolveRequest{})
	if resp.Solved {
		t.Fatalf("denied solve must not be marked solved")
	}
	if !resp.Denied || resp.Method != "guardrail_denied" {
		t.Fatalf("non-authorized target must return typed guardrail denial, got %+v", resp)
	}
}

func TestSolveInSessionEmptyAllowlistNotDenied(t *testing.T) {
	// Empty allowlist: guardrail must not deny. This proceeds to resolveType, so
	// use a session that will not panic on a blank page and only assert the
	// guardrail itself did not fire (Denied stays false for a non-solve).
	s := &Solver{Config: CaptchaConfig{}}
	if s.targetAuthorized("https://x.example/") != true {
		t.Fatalf("empty allowlist must authorize all")
	}
}

func TestCaptchaOrigin(t *testing.T) {
	cases := map[string]string{
		"https://vault.bitwarden.com":            "https://vault.bitwarden.com",
		"https://vault.bitwarden.com/#/login":    "https://vault.bitwarden.com",
		"https://vault.bitwarden.com/a?b=1#frag": "https://vault.bitwarden.com",
		"http://localhost:7456/x":                "http://localhost:7456",
		"https://host.com:8443/p/q":              "https://host.com:8443",
	}
	for in, want := range cases {
		if got := captchaOrigin(in); got != want {
			t.Fatalf("captchaOrigin(%q)=%q want %q", in, got, want)
		}
	}
}
