package browserprofile

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/launcher/flags"
	"github.com/go-rod/rod/lib/proto"
)

const trackerResolverRules = "MAP www.google-analytics.com 0.0.0.0, " +
	"MAP google-analytics.com 0.0.0.0, " +
	"MAP www.googletagmanager.com 0.0.0.0, " +
	"MAP googletagmanager.com 0.0.0.0, " +
	"MAP connect.facebook.net 0.0.0.0, " +
	"MAP static.hotjar.com 0.0.0.0, " +
	"MAP us.posthog.com 0.0.0.0, " +
	"MAP app.posthog.com 0.0.0.0, " +
	"MAP clarity.ms 0.0.0.0"

// Runtime is a launched browser process bound to one resolved profile.
type Runtime struct {
	Profile  ResolvedProfile
	Browser  *rod.Browser
	Launcher *launcher.Launcher
	PID      int

	// sessionBrowser is a per-session browser context used for profiles whose
	// storage contract is ephemeral. It keeps cookies, cache, and local storage
	// isolated even when the runtime is connected to a shared browser process.
	sessionBrowser *rod.Browser
}

// Launch starts a Chromium-compatible runtime for the resolved profile.
// Camoufox can be connected through driver_endpoint; native Camoufox process
// management is implemented by its adapter without changing this contract.
func Launch(ctx context.Context, profile ResolvedProfile) (*Runtime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if profile.Engine == EngineCamoufox && profile.Launch.DriverEndpoint != "" {
		browser := rod.New().ControlURL(profile.Launch.DriverEndpoint)
		if err := browser.Connect(); err != nil {
			return nil, fmt.Errorf("connect camoufox driver: %w", err)
		}
		return &Runtime{Profile: profile, Browser: browser}, nil
	}
	if profile.Engine == EngineCamoufox {
		return nil, fmt.Errorf("camoufox profile %q requires driver_endpoint for the current Go adapter", profile.ID)
	}

	l, err := BuildChromiumLauncher(profile)
	if err != nil {
		return nil, err
	}
	u, err := l.Launch()
	if err != nil {
		return nil, fmt.Errorf("launch browser profile %q: %w", profile.ID, err)
	}
	browser := rod.New().ControlURL(u)
	if err := browser.Connect(); err != nil {
		l.Kill()
		cleanupProfileLauncher(l, profile.Launch.UserDataDir != "")
		return nil, fmt.Errorf("connect browser profile %q: %w", profile.ID, err)
	}
	if boolValue(profile.Launch.IgnoreCertErrors, false) {
		browser.IgnoreCertErrors(true)
	}
	return &Runtime{Profile: profile, Browser: browser, Launcher: l, PID: l.PID()}, nil
}

// BuildChromiumLauncher converts a resolved profile into Rod launcher settings.
func BuildChromiumLauncher(profile ResolvedProfile) (*launcher.Launcher, error) {
	if profile.Engine == EngineCamoufox {
		return nil, fmt.Errorf("camoufox is not a Chromium launcher")
	}

	l := launcher.New().Headless(boolValue(profile.Headless, true))
	// Identity timezone (#346 90d): export TZ to the browser process so
	// Date/Intl agree with the profile's geography. Env replaces the whole
	// environment, so the host environment is carried along. Invalid zones are
	// ignored (the host timezone applies).
	if tz := strings.TrimSpace(profile.Identity.Timezone); tz != "" {
		if _, err := time.LoadLocation(tz); err == nil {
			l = l.Env(append(os.Environ(), "TZ="+tz)...)
		}
	}
	if boolValue(profile.Launch.DisableGPU, true) {
		l = l.Set("disable-gpu")
	}
	if boolValue(profile.Launch.NoSandbox, true) {
		l = l.Set("no-sandbox")
	}
	if boolValue(profile.Launch.DisableExtensions, true) {
		l = l.Set("disable-extensions")
	}
	if boolValue(profile.Launch.DisableWebSecurity, false) {
		l = l.Set("disable-web-security")
	}
	if profile.Identity.DisableAutomationControlled {
		l = l.Set("disable-blink-features", "AutomationControlled")
	}
	if profile.Identity.Locale != "" {
		l = l.Set("lang", profile.Identity.Locale)
	}
	if ua := selectedUserAgent(profile); ua != "" {
		l = l.Set("user-agent", ua)
	}
	if profile.Network.ProxyServer != "" {
		l = l.Set("proxy-server", profile.Network.ProxyServer)
	}
	if profile.Launch.UserDataDir != "" {
		dir, err := canonicalProfileDir(profile.Launch.UserDataDir)
		if err != nil {
			return nil, err
		}
		l = l.UserDataDir(dir)
	}
	if boolValue(profile.Launch.BlockTrackers, false) {
		l = l.Set("host-resolver-rules", trackerResolverRules)
	}

	l = l.Set("no-first-run").
		Set("disable-component-update").
		Set("disable-domain-reliability").
		Set("disable-crash-reporter")

	for _, raw := range profile.Launch.ExtraArgs {
		key, value := splitArg(raw)
		if key == "" {
			continue
		}
		if key == string(flags.UserDataDir) {
			return nil, fmt.Errorf("configure user_data_dir through launch.user_data_dir, not extra_args")
		}
		flag := flags.Flag(key)
		if value == "" {
			l = l.Set(flag)
		} else {
			l = l.Set(flag, value)
		}
	}

	bin := profile.Launch.ExecutablePath
	if bin == "" && profile.Engine == EngineSystemChromium {
		bin = FindSystemChromium()
	}
	if bin != "" {
		l = l.Bin(bin)
	}
	return l, nil
}

// OpenPage creates a page, installs the identity bundle before navigation,
// and navigates to targetURL.
func (r *Runtime) OpenPage(ctx context.Context, targetURL string) (*rod.Page, error) {
	if r == nil || r.Browser == nil {
		return nil, fmt.Errorf("browser runtime is not connected")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	browser := r.Browser
	if profileUsesEphemeralContext(r.Profile) {
		isolated, err := r.Browser.Incognito()
		if err != nil {
			return nil, fmt.Errorf("create isolated browser context: %w", err)
		}
		r.sessionBrowser = isolated
		browser = isolated
	}

	page, err := browser.Page(proto.TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		if r.sessionBrowser != nil {
			_ = r.sessionBrowser.Close()
			r.sessionBrowser = nil
		}
		return nil, fmt.Errorf("create page: %w", err)
	}
	viewport := r.Profile.Identity.Viewport
	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width:             viewport.Width,
		Height:            viewport.Height,
		DeviceScaleFactor: viewport.DeviceScaleFactor,
	}); err != nil {
		page.Close()
		return nil, fmt.Errorf("set viewport: %w", err)
	}
	if err := ApplyPageIdentity(page, r.Profile); err != nil {
		page.Close()
		return nil, err
	}
	if err := page.Timeout(30 * time.Second).Navigate(targetURL); err != nil {
		page.Close()
		return nil, fmt.Errorf("navigate: %w", err)
	}
	return page, nil
}

// ApplyPageIdentity installs document-start patches and UA overrides.
func ApplyPageIdentity(page *rod.Page, profile ResolvedProfile) (err error) {
	if page == nil {
		return fmt.Errorf("nil page")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("apply browser profile %q: %v", profile.ID, recovered)
		}
	}()

	ua := selectedUserAgent(profile)
	if ua != "" {
		page.MustSetUserAgent(&proto.NetworkSetUserAgentOverride{
			UserAgent:      ua,
			AcceptLanguage: strings.Join(profile.Identity.Languages, ","),
			Platform:       profile.Identity.Platform,
		})
	}

	script, buildErr := identityScript(profile)
	if buildErr != nil {
		return buildErr
	}
	if script != "" {
		page.MustEvalOnNewDocument(script)
	}
	return nil
}

func identityScript(profile ResolvedProfile) (string, error) {
	id := profile.Identity
	patch := map[string]any{
		"webdriver":            id.PatchWebDriver,
		"chrome":               id.PatchChromeObject,
		"plugins":              id.PatchPlugins,
		"languages_patch":      id.PatchLanguages,
		"languages":            id.Languages,
		"hardware_concurrency": id.HardwareConcurrency,
		"device_memory":        id.DeviceMemoryGB,
		"webgl_vendor":         id.WebGLVendor,
		"webgl_renderer":       id.WebGLRenderer,
		"bundle_seed":          profile.Digest,
	}
	b, err := json.Marshal(patch)
	if err != nil {
		return "", fmt.Errorf("marshal identity patch: %w", err)
	}
	if !id.PatchWebDriver && !id.PatchChromeObject && !id.PatchPlugins && !id.PatchLanguages && id.HardwareConcurrency == 0 && id.DeviceMemoryGB == 0 && id.WebGLVendor == "" && id.WebGLRenderer == "" {
		return "", nil
	}
	return fmt.Sprintf(`(() => {
  const cfg = %s;
  const define = (obj, key, value) => {
    try { Object.defineProperty(obj, key, { get: () => value, configurable: true }); } catch (_) {}
  };
  if (cfg.webdriver) {
    define(Navigator.prototype, 'webdriver', undefined);
    try { delete navigator.__proto__.webdriver; } catch (_) {}
  }
  if (cfg.languages_patch && Array.isArray(cfg.languages) && cfg.languages.length) {
    define(Navigator.prototype, 'languages', cfg.languages);
    define(Navigator.prototype, 'language', cfg.languages[0]);
  }
  if (cfg.plugins) {
    const plugins = [{name:'Chrome PDF Plugin'}, {name:'Chrome PDF Viewer'}, {name:'Native Client'}];
    define(Navigator.prototype, 'plugins', plugins);
  }
  if (cfg.chrome && !window.chrome) {
    Object.defineProperty(window, 'chrome', { value: { runtime: {}, loadTimes(){}, csi(){} }, configurable: true });
  }
  if (cfg.hardware_concurrency) define(Navigator.prototype, 'hardwareConcurrency', cfg.hardware_concurrency);
  if (cfg.device_memory) define(Navigator.prototype, 'deviceMemory', cfg.device_memory);
  if (cfg.webgl_vendor || cfg.webgl_renderer) {
    const original = WebGLRenderingContext.prototype.getParameter;
    WebGLRenderingContext.prototype.getParameter = function(parameter) {
      if (parameter === 37445 && cfg.webgl_vendor) return cfg.webgl_vendor;
      if (parameter === 37446 && cfg.webgl_renderer) return cfg.webgl_renderer;
      return original.call(this, parameter);
    };
    if (typeof WebGL2RenderingContext !== 'undefined') {
      const original2 = WebGL2RenderingContext.prototype.getParameter;
      WebGL2RenderingContext.prototype.getParameter = function(parameter) {
        if (parameter === 37445 && cfg.webgl_vendor) return cfg.webgl_vendor;
        if (parameter === 37446 && cfg.webgl_renderer) return cfg.webgl_renderer;
        return original2.call(this, parameter);
      };
    }
  }
})();`, string(b)), nil
}

func (r *Runtime) Close() {
	if r == nil {
		return
	}
	if r.sessionBrowser != nil {
		_ = r.sessionBrowser.Close()
		r.sessionBrowser = nil
	}
	if r.Browser != nil {
		if err := r.Browser.Close(); err != nil && r.Launcher != nil {
			r.Launcher.Kill()
		}
	}
	if r.Launcher != nil {
		cleanupProfileLauncher(r.Launcher, r.Profile.Launch.UserDataDir != "")
	}
}

// Rod v0.116.2 Cleanup waits for process exit and then removes its current
// UserDataDir flag. Keep operator-configured storage, but still wait for exit
// before releasing the manager's exclusive directory reservation.
func cleanupProfileLauncher(l *launcher.Launcher, retain bool) {
	if retain {
		l.Delete(flags.UserDataDir)
	}
	l.Cleanup()
}

func profileUsesEphemeralContext(profile ResolvedProfile) bool {
	storage := profile.Storage
	return storage.CookieMode == "ephemeral" ||
		storage.CacheMode == "ephemeral" ||
		storage.LocalStorageMode == "ephemeral"
}

// FindSystemChromium returns the first installed Chromium-compatible binary.
func FindSystemChromium() string {
	for _, candidate := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/usr/lib64/chromium-browser/chromium-browser",
		"/usr/lib/chromium-browser/chromium-browser",
		"/usr/bin/google-chrome-stable",
		"/usr/bin/google-chrome",
		"/usr/bin/chromium",
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func selectedUserAgent(profile ResolvedProfile) string {
	id := profile.Identity
	if id.RandomUserAgent && len(id.UserAgents) > 0 {
		return id.UserAgents[secureIndex(len(id.UserAgents))]
	}
	return id.UserAgent
}

func secureIndex(length int) int {
	if length <= 1 {
		return 0
	}
	var b [8]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return int(time.Now().UnixNano() % int64(length))
	}
	return int(binary.LittleEndian.Uint64(b[:]) % uint64(length))
}

func splitArg(raw string) (string, string) {
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "--"))
	if raw == "" {
		return "", ""
	}
	parts := strings.SplitN(raw, "=", 2)
	if len(parts) == 1 {
		return parts[0], ""
	}
	return parts[0], parts[1]
}

func boolValue(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func expandPath(path string) (string, error) {
	var missing string
	path = os.Expand(path, func(key string) string {
		value, ok := os.LookupEnv(key)
		if !ok || value == "" {
			missing = key
		}
		return value
	})
	if missing != "" {
		return "", fmt.Errorf("user data directory environment variable %q is unset or empty", missing)
	}
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("user data directory is empty")
	}
	if path[0] != '~' {
		return path, nil
	}
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return "", fmt.Errorf("unsupported user data directory home syntax")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~/")), nil
}

// canonicalProfileDir makes equivalent paths share the same in-process lock,
// including existing symlinked parents of a not-yet-created profile.
func canonicalProfileDir(path string) (string, error) {
	expanded, err := expandPath(path)
	if err != nil {
		return "", err
	}
	absolute, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("resolve user data directory: %w", err)
	}
	return resolveProfilePath(absolute)
}

func resolveProfilePath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("resolve user data directory: %w", err)
	}
	// A dangling symlink is not a new directory and must not get a different lock.
	if _, statErr := os.Lstat(path); statErr == nil {
		return "", fmt.Errorf("user data directory contains an unresolved symlink: %w", err)
	} else if !os.IsNotExist(statErr) {
		return "", fmt.Errorf("inspect user data directory: %w", statErr)
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", fmt.Errorf("resolve user data directory: %w", err)
	}
	resolvedParent, err := resolveProfilePath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(path)), nil
}
