package vision

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// PrivateAuthBoundary is a caller-independent, externally approved work-surface
// binding. Routes must validate the approval and authenticated caller first.
// It is not a Focusa grant and must never be represented as one.
type PrivateAuthBoundary struct {
	SessionID      string
	ActorRef       string
	Origin         string
	LoginPath      string
	ChallengeClass string
	ChallengeAt    time.Time
	InputSelectors []string
	SubmitSelector string
}

// PrivateAuthResult is deliberately metadata-only. Submitted is not a claim
// that a provider authenticated the account. Attempted fences uncertain clicks.
type PrivateAuthResult struct {
	Attempted      bool   `json:"attempted"`
	Submitted      bool   `json:"submitted"`
	LeaseState     string `json:"lease_state"`
	ChallengeClass string `json:"challenge_class,omitempty"`
}

var ErrPrivateAuthBoundary = errors.New("private authentication boundary mismatch")
var ErrPrivateAuthForm = errors.New("private authentication form is not approved or its values are not bound")

func (s *Session) privateAuthResult(result PrivateAuthResult) PrivateAuthResult {
	result.LeaseState = s.LeaseState()
	if next := s.CurrentAuthChallenge(); next != nil {
		result.ChallengeClass = next.Class
	}
	return result
}

// SubmitPrivateAuth is the private broker actuator, not a general click or
// eval escape hatch. It only submits the exact approved auth form after proving
// that every required value was already injected through the bound-secret path.
// revalidate must reload current approval/revocation immediately before input.
func (s *Session) SubmitPrivateAuth(caller context.Context, bound PrivateAuthBoundary, revalidate func() error) (PrivateAuthResult, error) {
	result := PrivateAuthResult{}
	if revalidate == nil {
		return result, ErrPrivateAuthBoundary
	}
	s.mu.Lock()
	challenge := s.authChallenge
	if s.page == nil || s.ID != bound.SessionID || s.ActorRef != bound.ActorRef || challenge == nil ||
		challenge.Class != bound.ChallengeClass || !challenge.DetectedAt.Equal(bound.ChallengeAt) ||
		(challenge.Class != "credential_form" && challenge.Class != "otp_input") {
		s.mu.Unlock()
		return s.privateAuthResult(result), ErrPrivateAuthBoundary
	}
	page := s.page
	ctx, cancel := sessionActionContext(page.GetContext(), caller, sessionInputTimeout)
	defer cancel()
	// Values returned by this constant probe stay inside the native owner; they
	// are checked against its secret registry and never enter a response/error.
	probe, err := page.Context(ctx).Eval(`(selectors, submitSelector) => {
	 const fields=selectors.map(x=>document.querySelector(x));
	 const button=document.querySelector(submitSelector);
	 const visible=e=>!!e&&e.checkVisibility({checkOpacity:true,checkVisibilityCSS:true});
	 const form=fields[0]?.form;
	 let valid=!!form&&!!button&&button.form===form&&button.type==='submit'&&!button.disabled&&visible(button);
	 valid=valid&&fields.every(e=>visible(e)&&e.tagName==='INPUT'&&e.form===form&&!!e.value);
	 valid=valid&&(!form.target||form.target==='_self')&&new URL(form.action||location.href,location.href).origin===location.origin;
	 // A different visible field (card, bank, registration, etc.) invalidates
	 // this narrow login actuator; a caller cannot use an auth label to submit it.
	 valid=valid&&[...form?.elements||[]].every(e=>!visible(e)||e.tagName!=='INPUT'||fields.includes(e)||['hidden','checkbox','submit','button'].includes(e.type));
	 const captcha=[...document.querySelectorAll('iframe[src*="recaptcha"],iframe[src*="hcaptcha"],.cf-turnstile')].some(visible);
	 return JSON.stringify({origin:location.origin,path:location.pathname,valid:valid&&!captcha,
	   values:fields.map(e=>e?.value||''),password:fields.some(e=>e?.type==='password')});
	}`, bound.InputSelectors, bound.SubmitSelector)
	if err != nil {
		s.mu.Unlock()
		return s.privateAuthResult(result), ErrPrivateAuthForm
	}
	var proof struct {
		Origin   string   `json:"origin"`
		Path     string   `json:"path"`
		Valid    bool     `json:"valid"`
		Values   []string `json:"values"`
		Password bool     `json:"password"`
	}
	if json.Unmarshal([]byte(probe.Value.Str()), &proof) != nil || proof.Origin != bound.Origin || proof.Path != bound.LoginPath || !proof.Valid ||
		len(proof.Values) != len(bound.InputSelectors) || (bound.ChallengeClass == "credential_form" && !proof.Password) {
		s.mu.Unlock()
		return s.privateAuthResult(result), ErrPrivateAuthForm
	}
	for _, value := range proof.Values {
		if !s.boundSecrets.contains(value) {
			s.mu.Unlock()
			return s.privateAuthResult(result), ErrPrivateAuthForm
		}
	}
	if err = revalidate(); err != nil {
		s.mu.Unlock()
		return s.privateAuthResult(result), err
	}
	button, err := page.Context(ctx).Element(bound.SubmitSelector)
	if err != nil {
		s.mu.Unlock()
		return s.privateAuthResult(result), ErrPrivateAuthForm
	}
	if _, err = page.Context(ctx).Activate(); err != nil {
		s.mu.Unlock()
		return s.privateAuthResult(result), ErrPrivateAuthForm
	}
	// Revalidate the live bound element, then use the engine's native input path.
	// DOM click() loses trusted user activation and can leave real sign-in forms
	// inert even when its JavaScript call returns successfully.
	_, err = button.Context(ctx).Eval(`function(origin,path,selectors,values) {
	 if(location.origin!==origin||location.pathname!==path||this.ownerDocument!==document||!this.isConnected||this.type!=='submit'||this.disabled)throw new Error('auth target changed');
	 const fields=selectors.map(x=>document.querySelector(x));
	 if(!this.form||fields.some((e,i)=>!e||e.form!==this.form||e.value!==values[i]||!e.checkVisibility({checkOpacity:true,checkVisibilityCSS:true})))throw new Error('auth form changed');
	 if(new URL(this.form.action||location.href,location.href).origin!==origin)throw new Error('auth action changed');
	 return true;
	}`, bound.Origin, bound.LoginPath, bound.InputSelectors, proof.Values)
	if err != nil {
		s.mu.Unlock()
		return s.privateAuthResult(result), ErrPrivateAuthForm
	}
	if err = revalidate(); err != nil {
		s.mu.Unlock()
		return s.privateAuthResult(result), err
	}
	result.Attempted = true // Set before input: a timeout cannot become replay permission.
	err = button.Context(ctx).Click(proto.InputMouseButtonLeft, 1)
	if err == nil {
		result.Submitted = true
	}
	s.mu.Unlock()
	if err != nil {
		return s.privateAuthResult(result), errors.New("private authentication submission outcome is uncertain")
	}
	select {
	case <-ctx.Done():
		return s.privateAuthResult(result), errors.New("private authentication settlement is uncertain")
	case <-time.After(400 * time.Millisecond):
	}
	return s.ReconcilePrivateAuth(ctx, bound, result, revalidate)
}

// ReconcilePrivateAuth observes a previously attempted private submit; it never
// clicks again. Native challenge tokens remain in-process. New OTP/CAPTCHA/
// WebAuthn/SCA challenges stay pending, and provider login success is not inferred.
func (s *Session) ReconcilePrivateAuth(ctx context.Context, bound PrivateAuthBoundary, result PrivateAuthResult, revalidate func() error) (PrivateAuthResult, error) {
	if !result.Attempted || revalidate == nil {
		return s.privateAuthResult(result), ErrPrivateAuthBoundary
	}
	if err := revalidate(); err != nil {
		return s.privateAuthResult(result), err
	}
	old := s.CurrentAuthChallenge()
	if old == nil {
		return s.privateAuthResult(result), nil
	}
	if old.Class != "credential_form" && old.Class != "otp_input" && old.Class != "oidc_redirect" {
		return s.privateAuthResult(result), nil
	}
	origin, err := s.CurrentOriginContext(ctx)
	if err != nil || origin != bound.Origin {
		return s.privateAuthResult(result), ErrPrivateAuthBoundary
	}
	next, err := s.DetectAuthChallengeContext(ctx)
	if err != nil {
		return s.privateAuthResult(result), errors.New("private authentication observation failed")
	}
	if next == nil {
		if err := revalidate(); err != nil {
			return s.privateAuthResult(result), err
		}
		// This only clears the native pause after a broker-owned attempt and a
		// fresh no-challenge observation. It does not assert account authentication.
		if err := s.ResolveAuthChallenge(old.ResumeToken); err != nil {
			return s.privateAuthResult(result), ErrPrivateAuthBoundary
		}
	}
	return s.privateAuthResult(result), nil
}

// ValidatePrivateAuthOrigin rejects credentials, paths, fragments and queries in
// an origin. Loopback HTTP is available only to explicitly private-URL-enabled
// deployments (including isolated browser fixtures), never the default service.
func ValidatePrivateAuthOrigin(origin string, allowPrivate bool) bool {
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || strings.ToLower(u.Host) != u.Host {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return allowPrivate && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")
}
