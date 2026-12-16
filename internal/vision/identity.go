package vision

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/identity"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// LoadIdentityState applies the identity's persisted cookie jar and/or
// storage state (#338) to a freshly opened session. StorageStateFile wins
// when both are set; CookieJarFile accepts either a full storage-state
// export or a bare cookie array. Missing/unreadable files are the caller's
// decision (OpenWithIdentity treats them as non-fatal: the identity still
// presents its fingerprint).
func LoadIdentityState(sess *Session, id *identity.Identity) error {
	if sess == nil || id == nil {
		return nil
	}
	if id.StorageStateFile != "" {
		data, err := os.ReadFile(id.StorageStateFile)
		if err != nil {
			return fmt.Errorf("identity storage state %q: %w", id.StorageStateFile, err)
		}
		var state StorageState
		if err := json.Unmarshal(data, &state); err != nil {
			return fmt.Errorf("identity storage state %q: %w", id.StorageStateFile, err)
		}
		if state.Schema != StorageStateSchema {
			state.Schema = StorageStateSchema // tolerate exports missing the stamp
		}
		if state.Origin == "" {
			state.Origin = sess.URL
		}
		return sess.ImportStorageState(&state)
	}
	if id.CookieJarFile != "" {
		data, err := os.ReadFile(id.CookieJarFile)
		if err != nil {
			return fmt.Errorf("identity cookie jar %q: %w", id.CookieJarFile, err)
		}
		var state StorageState
		if trimmed := strings.TrimSpace(string(data)); strings.HasPrefix(trimmed, "[") {
			var cookies []StorageCookie
			if err := json.Unmarshal(data, &cookies); err != nil {
				return fmt.Errorf("identity cookie jar %q: %w", id.CookieJarFile, err)
			}
			state = StorageState{Schema: StorageStateSchema, Origin: sess.URL, Cookies: cookies}
		} else {
			if err := json.Unmarshal(data, &state); err != nil {
				return fmt.Errorf("identity cookie jar %q: %w", id.CookieJarFile, err)
			}
			if state.Schema != StorageStateSchema {
				state.Schema = StorageStateSchema
			}
			if state.Origin == "" {
				state.Origin = sess.URL
			}
		}
		return sess.ImportStorageState(&state)
	}
	return nil
}

// ApplyIdentity patches a live page with a first-class identity (#338):
// coherent UA + client hints, locale, timezone, and the identity's explicit
// hardware spec — the stealth layer reads the identity instead of hardcoded
// presets. The pool-level stealth (if any) stays as the base; identity values
// override it.
//
// Application order matters: the UA override must precede navigation so the
// first request already carries the identity's headers; the stealth JS is
// registered for new documents AND evaluated immediately for the current one.
func ApplyIdentity(page *rod.Page, id *identity.Identity, base StealthOptions) error {
	if page == nil {
		return fmt.Errorf("nil page")
	}
	if id == nil {
		return fmt.Errorf("nil identity")
	}
	ua := id.UAFor(0)

	ctx := page.Context(context.Background()).Timeout(5 * time.Second)
	if ua != "" {
		if err := ctx.SetUserAgent(UserAgentOverride(ua)); err != nil {
			return fmt.Errorf("identity user agent: %w", err)
		}
	}
	if id.Locale != "" {
		loc := proto.EmulationSetLocaleOverride{Locale: id.Locale}
		if err := loc.Call(page); err != nil {
			return fmt.Errorf("identity locale: %w", err)
		}
	}

	st := base
	st.PatchWebdriver = true // an identity always wants the automation scrub
	st.RandomUserAgent = false
	st.UserAgents = nil // pinned UA above; never randomize over it
	if id.Timezone != "" {
		st.Timezone = id.Timezone
	}
	st.IdentitySeed = uint64(id.Seed)
	st.HardwareCores = id.HardwareConcurrency
	st.MemoryGB = id.DeviceMemoryGB

	js := st.StealthEvalJS()
	// #341/#87 guardrail: the automation scrub applies only to authorized
	// targets. The identity fingerprint (UA/locale/TZ/hardware) above always
	// applies — only the stealth JS is gated by the allowlist.
	if js != "" && len(base.AuthorizedTargets) > 0 {
		if origin := pageOrigin(page); origin != "" && !st.AppliesTo(origin) {
			js = ""
		}
	}
	if js != "" {
		// Register for future documents: CDP evaluates the IIFE expression.
		if _, err := ctx.EvalOnNewDocument(js); err != nil {
			return fmt.Errorf("identity stealth (new document): %w", err)
		}
		// Patch the CURRENT document too. rod's Eval wraps expressions as
		// "(expr).apply(this, arguments)", so the IIFE form cannot be passed
		// directly — unwrap the body and re-wrap as a function expression
		// (same trick Session.EvalContext uses for user JS).
		const openTok, closeTok = "(() => {", "})()"
		i := strings.Index(js, openTok)
		j := strings.LastIndex(js, closeTok)
		if i >= 0 && j > i {
			immediate := "() => {" + js[i+len(openTok):j] + "}"
			if _, err := ctx.Eval(immediate); err != nil {
				return fmt.Errorf("identity stealth (current document): %w", err)
			}
		}
	}
	return nil
}

// pageOrigin best-effort reads the page's current origin for allowlist
// gating. about:blank and failed reads yield "" (callers fail open).
func pageOrigin(page *rod.Page) string {
	if page == nil {
		return ""
	}
	res, err := page.Context(context.Background()).Timeout(2 * time.Second).Eval(`() => location.origin`)
	if err != nil {
		return ""
	}
	s := res.Value.Str()
	if s == "null" || s == "" {
		return ""
	}
	return s
}

// IdentityStealthOptions converts a first-class identity into the StealthOptions
// the pool would use, for callers that apply identity at page-creation time.
func IdentityStealthOptions(id *identity.Identity, base StealthOptions) StealthOptions {
	st := base
	if id == nil {
		return st
	}
	st.PatchWebdriver = true
	st.RandomUserAgent = false
	st.UserAgents = []string{id.UAFor(0)}
	if id.Timezone != "" {
		st.Timezone = id.Timezone
	}
	st.IdentitySeed = uint64(id.Seed)
	st.HardwareCores = id.HardwareConcurrency
	st.MemoryGB = id.DeviceMemoryGB
	return st
}
