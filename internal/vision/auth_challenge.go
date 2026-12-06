package vision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/events"
	"github.com/google/uuid"
)

const (
	LeaseActive       = "ACTIVE"
	LeaseAwaitingAuth = "AWAITING_AUTH"
)

type AuthChallenge struct {
	Class     string `json:"class"`
	URLHint   string `json:"url_hint,omitempty"`
	SessionID string `json:"session_id"`
	ActorRef  string `json:"actor,omitempty"`
	// ResumeToken remains process-private until a dedicated private broker path is admitted.
	// General session, event, diagnostic, and tool payloads must never encode it.
	ResumeToken string    `json:"-"`
	DetectedAt  time.Time `json:"detected_at"`
}

func (s *Session) LeaseState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authChallenge != nil {
		return LeaseAwaitingAuth
	}
	return LeaseActive
}

func (s *Session) CurrentAuthChallenge() *AuthChallenge {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authChallenge == nil {
		return nil
	}
	copy := *s.authChallenge
	return &copy
}

// DetectAuthChallenge inspects only page metadata and visible challenge markers.
// It never reads credentials or challenge values.
func (s *Session) DetectAuthChallenge() (*AuthChallenge, error) {
	return s.DetectAuthChallengeContext(context.Background())
}

func (s *Session) DetectAuthChallengeContext(caller context.Context) (*AuthChallenge, error) {
	if err := caller.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	page := s.page
	s.mu.Unlock()
	if page == nil {
		return nil, fmt.Errorf("session page unavailable")
	}
	ctx, cancel := sessionActionContext(page.GetContext(), caller, sessionInputTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result, err := page.Context(ctx).Eval(`() => {
		const url = location.href || '';
		const routePath = (location.pathname || '') + (location.search || '');
		// Route matching uses path+query only: hash fragments are client-side
		// routes (#/login), never OIDC redirects. Testing the full href
		// parked every hash-routed login page as oidc_redirect with no
		// possible autonomous release.
		const text = (document.body?.innerText || '').toLowerCase();
		// Native rendered-visibility checks cover hidden/transparent ancestors and all matches.
		// Unsupported visibility inspection throws, preserving fail-closed action admission.
		const has = selector => Array.from(document.querySelectorAll(selector)).some(el =>
			el.checkVisibility({checkOpacity: true, checkVisibilityCSS: true}));
		let cls = '';
		if (has('[data-sitekey], [name*="captcha" i], [id*="captcha" i], [id*="turnstile" i], .cf-turnstile, iframe[src*="recaptcha" i]') || text.includes('just a moment') || text.includes('verifying you are human')) cls = 'captcha';
		else if (has('input[type="password"]')) cls = 'credential_form';
		else if ((window.__uiaiWebAuthnAttempts || []).length > 0 || document.querySelector('iframe[src*="webauthn" i], iframe[src*="fido" i]') !== null || text.includes('webauthn') || text.includes('security key') || text.includes('passkey')) cls = 'webauthn';
		else if (has('input[autocomplete="one-time-code"], input[name*="otp" i], input[id*="otp" i], input[name*="2fa" i], input[id*="2fa" i], input[name*="totp" i], input[id*="totp" i]')) cls = 'otp_input';
		else if (text.includes('this browser or app may not be secure') || (text.includes('may not be secure') && text.includes('try using a different browser'))) cls = 'provider_browser_rejected';
		else if (text.includes('3-d secure') || text.includes('3ds') || text.includes('strong customer authentication')) cls = 'payment_sca';
		// A bare login path is not an OAuth signal (e.g. a username-first login).
		else if (/[?&/](oauth|authorize|authorization)([/?=&]|$)/i.test(routePath)) cls = 'oidc_redirect';
		return JSON.stringify({class: cls, url_hint: url.split('#')[0].split('?')[0]});
	}`)
	if err != nil {
		return nil, err
	}
	var detected struct {
		Class   string `json:"class"`
		URLHint string `json:"url_hint"`
	}
	if err := json.Unmarshal([]byte(result.Value.Str()), &detected); err != nil {
		return nil, err
	}
	if strings.TrimSpace(detected.Class) == "" {
		return nil, nil
	}
	return s.raiseAuthChallenge(detected.Class, detected.URLHint), nil
}

func (s *Session) raiseAuthChallenge(class, urlHint string) *AuthChallenge {
	urlHint = redactURL(urlHint)
	s.mu.Lock()
	if s.authChallenge != nil && s.authChallenge.Class == class {
		challenge := *s.authChallenge
		s.mu.Unlock()
		return &challenge
	}
	challenge := &AuthChallenge{Class: class, URLHint: urlHint, SessionID: s.ID, ActorRef: s.ActorRef, ResumeToken: "resume_" + uuid.NewString(), DetectedAt: time.Now().UTC()}
	s.authChallenge = challenge
	if s.timer != nil {
		s.timer.Stop()
	}
	actor := s.ActorRef
	copy := *challenge
	s.mu.Unlock()
	events.Emit("auth_challenge_required", map[string]any{"session_id": s.ID, "actor": actor}, nil, map[string]any{
		"type": "auth_challenge_required", "class": class, "url_hint": urlHint, "session_id": s.ID, "actor": actor,
	})
	return &copy
}

func (s *Session) ResolveAuthChallenge(resumeToken string) error {
	s.mu.Lock()
	if s.authChallenge == nil {
		s.mu.Unlock()
		return nil
	}
	if resumeToken == "" || resumeToken != s.authChallenge.ResumeToken {
		s.mu.Unlock()
		return fmt.Errorf("invalid auth challenge resume token")
	}
	challenge := *s.authChallenge
	s.authChallenge = nil
	s.LastUsed = time.Now()
	if s.timer != nil {
		s.timer.Reset(SessionTTL)
	}
	actor := s.ActorRef
	s.mu.Unlock()
	events.Emit("auth_challenge_resolved", map[string]any{"session_id": s.ID, "actor": actor}, nil, map[string]any{"type": "auth_challenge_resolved", "class": challenge.Class, "session_id": s.ID, "actor": actor})
	return nil
}

func (s *Session) CancelAuthChallenge() *AuthChallenge {
	s.mu.Lock()
	if s.authChallenge == nil {
		s.mu.Unlock()
		return nil
	}
	challenge := *s.authChallenge
	s.authChallenge = nil
	actor := s.ActorRef
	s.mu.Unlock()
	events.Emit("auth_challenge_aborted", map[string]any{"session_id": s.ID, "actor": actor}, nil, map[string]any{"type": "auth_challenge_aborted", "class": challenge.Class, "session_id": s.ID, "actor": actor})
	return &challenge
}
