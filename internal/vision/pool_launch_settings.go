package vision

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-rod/rod/lib/launcher"
)

// poolLaunchSettings is immutable after construction and does not affect
// per-session viewport, storage isolation, or remote owner-browser settings.
type poolLaunchSettings struct {
	webMCP     bool
	browserBin string
	headed     bool
	windowSize string
	locale     string
	timezone   string
}

func resolvePoolLaunchSettings(cfg PoolConfig) (poolLaunchSettings, error) {
	s := poolLaunchSettings{locale: strings.TrimSpace(cfg.Locale), webMCP: cfg.WebMCP == nil || *cfg.WebMCP, timezone: strings.TrimSpace(cfg.Timezone)}
	// Operator-only path: qualify a newer binary side-by-side without switching a shared installation.
	if path := os.Getenv("UIAI_VISION_BROWSER_BIN"); path != "" {
		if !filepath.IsAbs(path) {
			return s, fmt.Errorf("UIAI_VISION_BROWSER_BIN requires an absolute path")
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return s, fmt.Errorf("UIAI_VISION_BROWSER_BIN is not a regular file")
		}
		s.browserBin = path
	}
	if cfg.Headless != nil {
		s.headed = !*cfg.Headless
	}
	if raw := strings.TrimSpace(cfg.WindowSize); raw != "" {
		parts := strings.Split(raw, ",")
		if len(parts) != 2 {
			return s, fmt.Errorf("vision.window_size must be WIDTH,HEIGHT")
		}
		w, e1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		h, e2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if e1 != nil || e2 != nil || w < 1 || h < 1 || w > 16384 || h > 16384 {
			return s, fmt.Errorf("vision.window_size dimensions must be integers between 1 and 16384")
		}
		s.windowSize = fmt.Sprintf("%d,%d", w, h)
	}
	for _, c := range s.locale {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return s, fmt.Errorf("vision.locale must be a locale tag")
		}
	}
	if s.timezone != "" {
		if _, err := time.LoadLocation(s.timezone); err != nil {
			return s, fmt.Errorf("vision.timezone must be an IANA zone name")
		}
	}
	return s, nil
}

func (s poolLaunchSettings) apply(l *launcher.Launcher) *launcher.Launcher {
	l = l.Headless(!s.headed)
	// Request only the native APIs. Do not expose testing interfaces or enable
	// unrelated experiments. Each document is still probed before use.
	if s.webMCP {
		l = l.Append("enable-blink-features", "WebMCP", "WebMCPFormAssociatedCustomElements")
	} else {
		l = l.Append("disable-blink-features", "WebMCP")
	}
	if s.windowSize != "" {
		l = l.Set("window-size", s.windowSize)
	}
	if s.locale != "" {
		l = l.Set("lang", s.locale)
	}
	if s.timezone != "" {
		// TZ governs Date/Intl inside the browser process; Env replaces the
		// whole environment, so the host environment must be carried along.
		l = l.Env(append(os.Environ(), "TZ="+s.timezone)...)
	}
	return l
}
