package vision

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// defaultPoolUserAgents is the desktop UA pool used when random_user_agent is
// on and no explicit list is configured. Kept coherent with the client-hint
// major so the JS-visible UA, HTTP UA, and (best-effort) UA-CH all agree.
// #349: derived from the legacy default Chrome major so the version lives in
// one place; a live pool overrides this with the version detected from the
// launched browser (chromeMajorFromBrowser).
var defaultPoolUserAgents = DerivePoolUserAgents(defaultChromeMajor)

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

	// UserAgentsPinned is true when the operator explicitly configured
	// user_agents (#349). A pinned list always wins; when it is false the pool
	// derives the UA version from the live browser instead of the hardcoded
	// default, so a Chrome upgrade needs no code change.
	UserAgentsPinned bool

	// AuthorizedTargets is an origin-prefix allowlist. When non-empty, stealth
	// patching applies only to a page whose origin starts with one of these
	// prefixes; when empty, it applies to every opted-in session (the
	// deployment already gates opt-in via apply_to_sessions).
	AuthorizedTargets []string

	// IdentitySeed makes per-identity noise (canvas) deterministic within a
	// session identity and distinct across identities.
	IdentitySeed uint64

	// HardwareCores/MemoryGB are explicit values from a first-class identity
	// (#338). When > 0 they win over the seed-derived section-8 randomness,
	// so stealth reads the identity's machine spec instead of a preset.
	HardwareCores int
	MemoryGB      int

	// Timezone is an optional IANA zone reported to pages (Intl resolvedOptions
	// + Date.getTimezoneOffset) so the browser clock agrees with the identity's
	// geography (#346 90d). Empty keeps the host timezone. Invalid zones are
	// ignored at config parse time.
	Timezone string
}

func (s StealthOptions) Enabled() bool { return s.PatchWebdriver }

// AppliesTo reports whether stealth should patch a page at the given origin
// (e.g. "https://vault.bitwarden.com"). An empty allowlist applies to all.
func (s StealthOptions) AppliesTo(origin string) bool {
	if !s.Enabled() {
		return false
	}
	if len(s.AuthorizedTargets) == 0 {
		return true
	}
	for _, p := range s.AuthorizedTargets {
		if p != "" && strings.HasPrefix(origin, p) {
			return true
		}
	}
	return false
}

// StealthEvalJS returns the document-level anti-detection script applied via
// Page.EvalOnNewDocument. It implements the #87 stealth surfaces:
//
//   - automation-signal scrub (webdriver, chrome.csi/dcObj/runtime/app,
//     realistic plugins/mimeTypes, Permissions.query consistency)
//   - canvas noise (deterministic per-identity seeded perturbation)
//   - WebGL vendor/renderer spoof (ANGLE-consistent strings)
//   - locale/language bundle
//   - WebRTC leak prevention
//   - hardware/dimension coherence
//
// No JS template literals are used so the Go raw-string stays literal-safe.
func (s StealthOptions) StealthEvalJS() string {
	if !s.Enabled() {
		return ""
	}
	tzName, tzOffset := "", 0
	if s.Timezone != "" {
		if loc, err := time.LoadLocation(s.Timezone); err == nil {
			_, off := time.Now().In(loc).Zone()
			tzName, tzOffset = s.Timezone, -off/60
		}
	}
	js := strings.ReplaceAll(stealthEvalJSBody, "__STEALTH_SEED__", fmt.Sprintf("%d", s.IdentitySeed))
	js = strings.ReplaceAll(js, "__TZ_NAME__", tzName)
	js = strings.ReplaceAll(js, "__TZ_OFFSET__", fmt.Sprintf("%d", tzOffset))
	js = strings.ReplaceAll(js, "__HW_CORES__", fmt.Sprintf("%d", s.HardwareCores))
	js = strings.ReplaceAll(js, "__HW_MEM__", fmt.Sprintf("%d", s.MemoryGB))
	return js
}

const stealthEvalJSBody = `
(() => {
  const SEED = __STEALTH_SEED__;
  const safe = (fn) => { try { fn(); } catch (e) {} };
  // LCG deterministic PRNG seeded per-identity.
  let s = (SEED || 0x9E3779B9) >>> 0;
  const rnd = () => { s = (s * 1664525 + 1013904223) >>> 0; return s / 4294967296; };

  // 1. automation-signal scrub: navigator.webdriver
  safe(() => {
    try { delete Navigator.prototype.webdriver; } catch (e) {}
    Object.defineProperty(navigator, 'webdriver', { get: () => undefined });
  });

  // 2. chrome objects (runtime/app/csi/loadTimes)
  safe(() => {
    if (!window.chrome) window.chrome = {};
    window.chrome.runtime = window.chrome.runtime || {
      connect: function () {}, sendMessage: function () {},
      onMessage: { addListener: function () {}, removeListener: function () {} },
    };
    if (!window.chrome.app) window.chrome.app = {
      isInstalled: false,
      InstallState: { DISABLED: 'disabled', INSTALLED: 'installed', NOT_INSTALLED: 'not_installed' },
      RunningState: { CANNOT_RUN: 'cannot_run', READY_TO_RUN: 'ready_to_run', RUNNING: 'running' },
    };
    if (typeof window.chrome.csi !== 'function') window.chrome.csi = function () { return {}; };
    if (typeof window.chrome.loadTimes !== 'function') window.chrome.loadTimes = function () { return {}; };
    if (typeof window.chrome.appIsInstalled !== 'function') window.chrome.appIsInstalled = function () { return false; };
  });

  // 3. realistic plugins + mimeTypes (not bare numbers)
  safe(() => {
    const mkPlugin = (name, filename, desc, mime, suffix) => {
      const mt = { type: mime, suffixes: suffix, description: desc, enabledPlugin: null };
      const p = { name: name, filename: filename, description: desc, length: 1, 0: mt };
      p.item = function (i) { return this[i]; };
      p.namedItem = function (n) { return mt; };
      mt.enabledPlugin = p;
      return p;
    };
    const plugins = [
      mkPlugin('Chrome PDF Plugin', 'chrome_pdf.pdf', 'Portable Document Format', 'application/pdf', 'pdf'),
      mkPlugin('Chrome PDF Viewer', 'internal-pdf-viewer.pdf', 'Portable Document Format', 'application/pdf', 'pdf'),
      mkPlugin('Native Client', 'internal-nacl.clrn', 'Portable Document Format', 'application/x-nacl', 'nexe'),
    ];
    const mimes = [
      { type: 'application/pdf', suffixes: 'pdf', description: 'Portable Document Format' },
      { type: 'application/x-nacl', suffixes: 'nexe', description: 'Native Client Executable' },
    ];
    Object.defineProperty(navigator, 'plugins', { get: () => plugins });
    Object.defineProperty(navigator, 'mimeTypes', { get: () => mimes });
  });

  // 4. locale/language bundle
  safe(() => {
    Object.defineProperty(navigator, 'language', { get: () => 'en-US' });
    Object.defineProperty(navigator, 'userLanguage', { get: () => 'en-US' });
    Object.defineProperty(navigator, 'languages', { get: () => ['en-US', 'en'] });
  });

  // 5. Permissions.query consistency (notifications resolves to Notification.permission)
  safe(() => {
    if (window.Permissions && Permissions.prototype && Permissions.prototype.query) {
      const orig = Permissions.prototype.query;
      Permissions.prototype.query = function (params) {
        if (params && params.name === 'notifications' && window.Notification) {
          return Promise.resolve({ state: Notification.permission });
        }
        return orig.call(this, params);
      };
    }
  });

  // 6. WebGL vendor/renderer (ANGLE-consistent, no headless/llvmpipe)
  safe(() => {
    const patchGL = (proto) => {
      if (!proto || !proto.getParameter) return;
      const orig = proto.getParameter;
      proto.getParameter = function (p) {
        if (p === 37445) return 'Google Inc. (Intel)'; // UNMASKED_VENDOR_WEBGL
        if (p === 37446) return 'ANGLE (Intel, Intel(R) UHD Graphics 630 Direct3D11 vs_5_0 ps_5_0, D3D11)'; // UNMASKED_RENDERER_WEBGL
        return orig.call(this, p);
      };
    };
    patchGL(window.WebGLRenderingContext && WebGLRenderingContext.prototype);
    patchGL(window.WebGL2RenderingContext && WebGL2RenderingContext.prototype);
  });

  // 7. WebRTC: keep the real constructors (their absence is itself a bot
  // signal) and filter private-IP ICE candidates so local addresses do not
  // leak through the event stream (#346 90e).
  safe(() => {
    if (!window.RTCPeerConnection) return;
    const PRIV = /(?:^|\s)(127(?:\.\d{1,3}){3}|10(?:\.\d{1,3}){3}|192\.168(?:\.\d{1,3}){3}|172\.(?:1[6-9]|2\d|3[01])(?:\.\d{1,3}){3}|169\.254(?:\.\d{1,3}){3}|::1)(?:\s|$)/;
    const isPrivate = (ev) => {
      try {
        const c = ev && ev.candidate;
        return !!c && typeof c.candidate === 'string' && PRIV.test(c.candidate);
      } catch (e) { return false; }
    };
    const wrap = (fn) => typeof fn === 'function'
      ? function (ev) { if (!isPrivate(ev)) return fn.call(this, ev); }
      : fn;
    const pcProto = window.RTCPeerConnection.prototype;
    const origAdd = pcProto.addEventListener;
    pcProto.addEventListener = function (type, fn, opts) {
      if (type === 'icecandidate') fn = wrap(fn);
      return origAdd.call(this, type, fn, opts);
    };
    const desc = Object.getOwnPropertyDescriptor(pcProto, 'onicecandidate');
    if (desc && desc.set) {
      Object.defineProperty(pcProto, 'onicecandidate', {
        get: desc.get,
        set: function (fn) { desc.set.call(this, wrap(fn)); },
        configurable: true,
      });
    }
  });

  // 8. hardware + dimension coherence. Seeded per identity: the same identity
  // always reports the same machine, different identities differ — a single
  // hardcoded value across all identities is itself a fingerprint (#346 90e).
  safe(() => {
    const CORES = [4, 8, 8, 16, 16, 32];
    const MEMS = [4, 8, 8, 16, 16, 32];
    // Identity-explicit values (#338) win over seed derivation.
    const cores = __HW_CORES__ > 0 ? __HW_CORES__ : CORES[SEED % CORES.length];
    const mem = __HW_MEM__ > 0 ? __HW_MEM__ : MEMS[(SEED >>> 3) % MEMS.length];
    Object.defineProperty(navigator, 'hardwareConcurrency', { get: () => cores });
    Object.defineProperty(navigator, 'deviceMemory', { get: () => mem });
    Object.defineProperty(window, 'outerWidth', { get: () => window.innerWidth });
    Object.defineProperty(window, 'outerHeight', { get: () => window.innerHeight + 85 });
    Object.defineProperty(screen, 'colorDepth', { get: () => 24 });
  });

  // 9. canvas noise (deterministic per-identity seeded perturbation of raw pixels)
  safe(() => {
    const c2d = window.CanvasRenderingContext2D;
    if (c2d && c2d.prototype && c2d.prototype.getImageData) {
      const origGI = c2d.prototype.getImageData;
      c2d.prototype.getImageData = function () {
        const img = origGI.apply(this, arguments);
        const d = img.data;
        for (let i = 0; i < d.length; i += 28) {
          const r = rnd() < 0.5 ? -1 : 1;
          d[i] = Math.max(0, Math.min(255, d[i] + r));
        }
        return img;
      };
      const origTD = HTMLCanvasElement.prototype.toDataURL;
      HTMLCanvasElement.prototype.toDataURL = function (type) {
        try {
          const ctx = this.getContext('2d');
          if (ctx && this.width > 0 && this.height > 0) {
            const img = origGI.call(ctx, 0, 0, this.width, this.height);
            for (let i = 0; i < img.data.length; i += 28) {
              const r = rnd() < 0.5 ? -1 : 1;
              img.data[i] = Math.max(0, Math.min(255, img.data[i] + r));
            }
            ctx.putImageData(img, 0, 0);
            const out = origTD.call(this, type);
            const restore = origGI.call(ctx, 0, 0, this.width, this.height);
            return out; // canvas left with noise; callers that need pixels re-render
          }
          return origTD.call(this, type);
        } catch (e) { return origTD.call(this, type); }
      };
    }
  });

  // 10. timezone coherence (#346 90d): report the configured IANA zone and
  // its current UTC offset so Intl/Date agree with the identity's geography.
  // The host timezone alone is a strong mismatch signal against proxy geo.
  // Limitation: the offset is computed at page creation (DST shifts inside a
  // long session are not tracked); the zone name is exact.
  safe(() => {
    const TZ_NAME = '__TZ_NAME__';
    if (!TZ_NAME) return;
    const TZ_OFFSET = __TZ_OFFSET__;
    try {
      Date.prototype.getTimezoneOffset = function () { return TZ_OFFSET; };
    } catch (e) {}
    try {
      if (window.Intl && Intl.DateTimeFormat && Intl.DateTimeFormat.prototype.resolvedOptions) {
        const origRO = Intl.DateTimeFormat.prototype.resolvedOptions;
        Intl.DateTimeFormat.prototype.resolvedOptions = function () {
          const opts = origRO.call(this);
          try { opts.timeZone = TZ_NAME; } catch (e) {}
          return opts;
        };
      }
    } catch (e) {}
  });
})();
`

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

// uaMajorRE extracts the Chrome/Chromium major version from a UA string.
var uaMajorRE = regexp.MustCompile(`(?:Chrome|Chromium)/(\d+)`)

// UserAgentOverride builds a fully coherent CDP user-agent override: the UA
// string, Accept-Language, navigator.platform, and the Sec-CH-UA client hints
// (userAgentMetadata) all describe the same browser major and platform.
// Mismatch between these channels is a standard bot-detection signal (#346
// 90b): overriding only the UA string leaves Sec-CH-UA advertising the real
// browser. Unknown UA shapes override only the string — hints are never
// guessed.
func UserAgentOverride(ua string) *proto.NetworkSetUserAgentOverride {
	ov := &proto.NetworkSetUserAgentOverride{
		UserAgent:      ua,
		AcceptLanguage: "en-US,en",
	}
	major := ""
	if m := uaMajorRE.FindStringSubmatch(ua); m != nil {
		major = m[1]
	}
	platform := ""
	switch {
	case strings.Contains(ua, "Macintosh") || strings.Contains(ua, "Mac OS X"):
		platform = "macOS"
	case strings.Contains(ua, "Windows NT"):
		platform = "Windows"
	case strings.Contains(ua, "Android"):
		platform = "Android"
	case strings.Contains(ua, "X11") || strings.Contains(ua, "Linux"):
		platform = "Linux"
	}
	if major == "" || platform == "" {
		return ov
	}
	brands := []*proto.EmulationUserAgentBrandVersion{
		{Brand: "Not.A/Brand", Version: "8"},
		{Brand: "Chromium", Version: major},
		{Brand: "Google Chrome", Version: major},
	}
	fullList := []*proto.EmulationUserAgentBrandVersion{
		{Brand: "Not.A/Brand", Version: "8.0.0.0"},
		{Brand: "Chromium", Version: major + ".0.0.0"},
		{Brand: "Google Chrome", Version: major + ".0.0.0"},
	}
	ov.Platform = platform
	ov.UserAgentMetadata = &proto.EmulationUserAgentMetadata{
		Brands:          brands,
		FullVersionList: fullList,
		FullVersion:     major + ".0.0.0",
		Platform:        platform,
		Architecture:    "x86",
		Bitness:         "64",
		Mobile:          false,
	}
	return ov
}

// StealthWithShippedDefaults returns the effective captcha.stealth map for an
// agent browser. Per #351, stealth is the SHIPPED DEFAULT: apply_to_sessions
// defaults to true unless the operator set it explicitly. An explicit false is
// the deterministic-mode opt-out and is preserved untouched. The input map is
// never mutated; a nil/absent value yields {apply_to_sessions:true}.
func StealthWithShippedDefaults(m map[string]any) map[string]any {
	if _, ok := m["apply_to_sessions"].(bool); ok {
		return m
	}
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out["apply_to_sessions"] = true
	return out
}

// StealthFromYAML converts the captcha.stealth YAML map into pool-session
// options. It is a PURE converter: patching ordinary sessions requires an
// explicit apply_to_sessions: true (absent or nil maps leave pool pages
// untouched). Callers that want the shipped stealth-on default apply
// StealthWithShippedDefaults first.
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
	if v, ok := m["identity_seed"].(int); ok {
		st.IdentitySeed = uint64(v)
	} else if v, ok := m["identity_seed"].(float64); ok {
		st.IdentitySeed = uint64(v)
	}
	if v, ok := m["user_agents"].([]any); ok {
		st.UserAgents = nil
		for _, ua := range v {
			if s, ok := ua.(string); ok && s != "" {
				st.UserAgents = append(st.UserAgents, s)
			}
		}
		// #349: an explicit, non-empty user_agents list is a pin and is never
		// overridden by the derived browser version.
		st.UserAgentsPinned = len(st.UserAgents) > 0
	}
	if len(st.UserAgents) == 0 {
		st.UserAgents = defaultPoolUserAgents
	}
	if v, ok := m["timezone"].(string); ok {
		if tz := strings.TrimSpace(v); tz != "" {
			if _, err := time.LoadLocation(tz); err == nil {
				st.Timezone = tz
			}
		}
	}
	if v, ok := m["authorized_targets"].([]any); ok {
		for _, t := range v {
			if s, ok := t.(string); ok && s != "" {
				st.AuthorizedTargets = append(st.AuthorizedTargets, s)
			}
		}
	}
	return st
}
