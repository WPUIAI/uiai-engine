package vision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

// IdleTimeout is how long Chrome sits idle before being killed to free memory.
const IdleTimeout = 5 * time.Minute

// Queue constants
const (
	MaxQueueDepth = 20               // max waiting requests before 429
	QueueWaitMax  = 30 * time.Second // max time in queue before 408
)

// WarmPageCount is how many blank pages to pre-create when Chrome launches.
// These are ready to navigate immediately, eliminating page creation latency (~50ms each).
const WarmPageCount = 1

// pageLease records when a pool page was checked out and whether the checkout
// is a long-lived session (exempt from the #352 stuck-task watchdog).
type pageLease struct {
	since   time.Time
	session bool
}

type Pool struct {
	mu sync.Mutex
	// launchMu serializes browser launches and keeps them OFF p.mu so a
	// wedged launch can never hold the pool mutex hostage (Spec: engine must
	// never deadlock the session API — fixed 2026-08-23).
	launchMu sync.Mutex
	browser  *rod.Browser
	launcher *launcher.Launcher
	pages    chan *rod.Page
	maxPages int
	created  int
	// Health tracking
	lastSuccess  time.Time
	failCount    int
	browserPID   int
	rssSampleKB  int64
	rssSamplePID int
	rssSampleAt  time.Time
	// Lazy launch: Chrome starts on first request, auto-kills after IdleTimeout
	idleTimer *time.Timer
	keepAlive bool
	// Stealth anti-detection applied to every pooled page (zero = off).
	stealth StealthOptions
	// #349: live-browser UA derivation. derivedUAs replaces the default UA list
	// when the operator has not pinned user_agents; browserMajor/userAgentSrc
	// feed diagnostics. Guarded by p.mu (written on launch/restart only).
	browserMajor int
	derivedUAs   []string
	userAgentSrc userAgentSource
	active       int // number of pages currently checked out
	// #352: per-page lease tracking so a hung operation can be reclaimed by the
	// watchdog instead of pinning a pool slot forever. Session leases are exempt
	// (the SessionManager owns their lifecycle); operation leases older than
	// taskMaxAge are closed and their slot released.
	checkedOut       map[*rod.Page]pageLease // guarded by p.mu
	taskMaxAge       time.Duration
	watchdogInterval time.Duration
	watchdogDone     chan struct{}
	watchdogStop     sync.Once
	watchdogReclaims int64 // atomic: total leases reclaimed by the watchdog
	// Launch settings resolved once per pool from config/env.
	launchSettings poolLaunchSettings
	// Screenshot cache: avoids redundant Chrome renders
	cache *screenshotCache
	// Request queue: graceful degradation under load
	queued           int64 // atomic: requests currently waiting for a page
	queueMax         int
	queueDone        int64   // total requests served from queue (waited > 0s)
	queueDrop        int64   // total requests rejected (queue full or timeout)
	queueWaitTotalMs int64   // cumulative time spent waiting for pooled pages
	queueWaitMaxMs   int64   // max observed queue wait in milliseconds
	interQueued      int64   // C-010-12 interactive waiters
	queueWaitSamples []int64 // bounded tail for p95/p99 metrics, protected by mu
	// SSRF: when true, block private/internal IPs in screenshot URLs.
	// Commercial deployments may set false to allow localhost screenshots.
	blockPrivateURLs bool
	// Periodic browser recycle to prevent Chrome memory bloat
	screenshotCount int64 // atomic: total screenshots taken since last Chrome restart
}

const (
	// RecycleAfter: restart Chrome after this many screenshots to prevent memory bloat.
	// Chrome's renderer process leaks memory over time (~1-5MB per page navigation).
	RecycleAfter = 200
)

// DefaultTaskMaxAge bounds a single operation's hold on a pool page (#352).
// Legitimate operations are bounded by their own timeouts (navigate 18s,
// screenshot 30s default), so an operation lease held this long is almost
// certainly hung and its slot can be reclaimed safely.
const DefaultTaskMaxAge = 90 * time.Second

type ScreenshotOpts struct {
	URL      string
	Width    int
	Height   int
	FullPage bool
	Format   string // "png" or "jpeg"
	Quality  int    // JPEG quality 0-100
	WaitFor  string // CSS selector to wait for
	Delay    int    // ms to wait after load
	Cookies  string // "name=value; name2=value2" — set before navigation
	Timeout  int    // overall timeout in seconds (default: 30)
	NoCache  bool   // skip cache, always take fresh screenshot
}

type ScreenshotResult struct {
	Data      []byte
	Width     int
	Height    int
	Format    string
	Duration  time.Duration
	DOMReport string // lightweight DOM summary for Coach
}

// PoolConfig controls pool behavior. Zero values use safe defaults.
type PoolConfig struct {
	MaxPages         int
	AllowPrivateURLs bool   // when true, disables SSRF private-IP blocking (for local dev/staging)
	KeepAlive        bool   // C-010-06: never idle-shutdown; prelaunch for warm first-action
	WebMCP           *bool  // nil enables managed native page tools; false explicitly disables them
	Headless         *bool  // nil preserves the existing headless default
	WindowSize       string // optional actual Chromium window dimensions, WIDTH,HEIGHT
	Locale           string // optional Chromium UI locale
	// Timezone is an optional IANA zone exported as TZ to the browser process,
	// so Date/Intl agree with the identity's geography (#346 90d). Empty keeps
	// the host timezone.
	Timezone string
	// Stealth, when enabled, patches every pooled page with the
	// anti-detection fingerprint so sign-in/challenge pages see a
	// non-automation environment. Zero value = plain pool behavior.
	Stealth StealthOptions
	// TaskMaxAge bounds how long one operation may hold a pool page (#352). A
	// hung operation (network/CDP call that never returns) has its lease
	// reclaimed after this long so the slot is not pinned forever. Session-held
	// pages are exempt. Zero/negative uses DefaultTaskMaxAge.
	TaskMaxAge time.Duration
}

func NewPool(maxPages int) (*Pool, error) {
	return NewPoolWithConfig(PoolConfig{MaxPages: maxPages})
}

func NewPoolWithConfig(cfg PoolConfig) (*Pool, error) {
	if cfg.MaxPages <= 0 {
		cfg.MaxPages = 2
	}
	// C-010-06: env default so ops can enable fleet warmth without code changes.
	if os.Getenv("UIAI_VISION_KEEPALIVE") == "1" {
		cfg.KeepAlive = true
	}

	settings, err := resolvePoolLaunchSettings(cfg)
	if err != nil {
		return nil, err
	}
	taskMaxAge := cfg.TaskMaxAge
	if taskMaxAge <= 0 {
		taskMaxAge = DefaultTaskMaxAge
	}
	p := &Pool{
		launchSettings:   settings,
		keepAlive:        cfg.KeepAlive,
		pages:            make(chan *rod.Page, cfg.MaxPages),
		maxPages:         cfg.MaxPages,
		lastSuccess:      time.Now(),
		cache:            newScreenshotCache(DefaultCacheTTL, DefaultCacheMaxSize),
		queueMax:         MaxQueueDepth,
		blockPrivateURLs: !cfg.AllowPrivateURLs,
		stealth:          cfg.Stealth,
		checkedOut:       make(map[*rod.Page]pageLease),
		taskMaxAge:       taskMaxAge,
		watchdogInterval: 10 * time.Second,
		watchdogDone:     make(chan struct{}),
	}
	// #352: reclaim operation leases that outlive taskMaxAge so a hung task
	// cannot pin every pool slot forever (the reported "all sessions 503" state).
	go p.runLeaseWatchdog()

	// Lazy launch: Chrome is NOT started here. It starts on first getPage().
	// This saves ~411MB of RAM when no screenshots are being requested.
	ssrfStatus := "ON"
	if cfg.AllowPrivateURLs {
		ssrfStatus = "OFF (private URLs allowed)"
	}
	log.Printf("[vision] Pool initialized: max=%d pages, cache=50MB/5min, SSRF protection=%s (Chrome starts on first request)", p.maxPages, ssrfStatus)
	p.StartPressureRecycler(45 * time.Second) // C-010-11

	// C-010-06 warm fleet: launch immediately so first action is warm.
	// Single-flight via launchMu so prelaunch never races on-demand launches (#99).
	if cfg.KeepAlive {
		go func() {
			p.launchMu.Lock()
			defer p.launchMu.Unlock()
			p.mu.Lock()
			alive := p.browser != nil && p.isBrowserAlive()
			p.mu.Unlock()
			if alive {
				return
			}
			if err := p.launchBrowser(); err != nil {
				log.Printf("[vision] keepalive prelaunch failed: %v", err)
			}
		}()
	}
	return p, nil
}

// launchBrowser starts (or restarts) the Chrome process.
func (p *Pool) launchBrowser() error {
	// Clean up old browser if any
	if p.browser != nil {
		p.browser.Close()
	}
	if p.launcher != nil {
		p.launcher.Cleanup()
	}

	// Drain any old pages from the channel
	for {
		select {
		case pg := <-p.pages:
			_ = closePoolPage(pg)
		default:
			goto drained
		}
	}
drained:
	p.created = 0

	// Re-discover the installed browser on each launch, not once at build time.
	// An explicit operator selection must never silently fall back to a different build.
	chromePath := p.launchSettings.browserBin
	if chromePath == "" {
		for _, candidate := range []string{"google-chrome-stable", "google-chrome", "chromium", "chromium-browser"} {
			if path, err := exec.LookPath(candidate); err == nil {
				chromePath = path
				break
			}
		}
	}

	// Each launch owns a private profile: PID-only names collide when one
	// engine uses MultiPool, and Chromium's SingletonLock silently removes
	// the second pool's capacity through acquisition failover.
	// Only the profile belongs in systemd's runtime directory. Rod starts
	// a helper from the normal temporary directory, and /run may be noexec.
	profileDir, err := os.MkdirTemp(os.Getenv("RUNTIME_DIRECTORY"), fmt.Sprintf("uiai-engine-chromium-%d-", os.Getpid()))
	if err != nil {
		return fmt.Errorf("create private browser profile: %w", err)
	}
	l := p.launchSettings.apply(launcher.New()).
		UserDataDir(profileDir).
		// Flags NOT in Rod defaults — add explicitly
		Set("disable-gpu").
		Set("no-sandbox").
		// Web security STAYS ENABLED (#320/#152): Chromium with web security
		// disabled stamps `Origin: null` on every cross-origin request and skips
		// CORS, which is exactly what makes domain-allowlisted provider SDKs
		// (Stytch, OIDC providers, Google OAuth) reject engine sessions as
		// opaque origins. Engine pages keep normal browser origin semantics;
		// page-initiated cross-origin calls now carry the page's real Origin.
		Set("disable-extensions").
		Set("disable-translate").
		Set("mute-audio").
		Set("safebrowsing-disable-auto-update").
		// Memory reduction: kill unnecessary Chrome services
		Set("disable-component-update").
		Set("disable-domain-reliability").
		Set("disable-crash-reporter").
		// === JET FUEL: Speed optimizations ===
		Set("disable-background-networking").               // no background fetches
		Set("disable-default-apps").                        // don't load default apps
		Set("disable-sync").                                // no account sync
		Set("disable-backgrounding-occluded-windows").      // render even when "hidden"
		Set("disable-renderer-backgrounding").              // never throttle renderers
		Set("disable-ipc-flooding-protection").             // allow rapid IPC (we control the pages)
		Set("disable-hang-monitor").                        // no hang detection overhead
		Set("disable-prompt-on-repost").                    // no repost dialog
		Set("disable-client-side-phishing-detection").      // no phishing checks
		Set("metrics-recording-only").                      // metrics without upload
		Set("no-first-run").                                // skip first-run experience
		Set("enable-features", "NetworkServiceInProcess2"). // network service in main process (fewer context switches)
		// Block analytics/tracking at DNS level — zero network overhead
		Set("host-resolver-rules",
			"MAP www.google-analytics.com 0.0.0.0, "+
				"MAP google-analytics.com 0.0.0.0, "+
				"MAP www.googletagmanager.com 0.0.0.0, "+
				"MAP googletagmanager.com 0.0.0.0, "+
				"MAP connect.facebook.net 0.0.0.0, "+
				"MAP static.hotjar.com 0.0.0.0, "+
				"MAP us.posthog.com 0.0.0.0, "+
				"MAP app.posthog.com 0.0.0.0, "+
				"MAP clarity.ms 0.0.0.0, "+
				"MAP pagead2.googlesyndication.com 0.0.0.0, "+
				"MAP www.googleadservices.com 0.0.0.0").
		// Note: --js-flags=--max-old-space-size was tested but causes Chrome to
		// spin at 100% CPU during initialization. Removed in favor of feature disabling.
		// Append to Rod's default disable-features (site-per-process,TranslateUI)
		Append("disable-features",
			"OnDeviceModel",               // kills on_device_model.mojom process (~31MB)
			"ChromeMLService",             // ML service not needed for screenshots
			"OptimizationHints",           // network hints not needed in headless
			"MediaRouter",                 // cast/media router useless in headless
			"Translate",                   // translation service
			"ChromePasswordManager",       // password manager
			"PaintHolding",                // delays first paint — JET FUEL: faster first render
			"BackForwardCache",            // no BFCache overhead for screenshot pages
			"AutofillServerCommunication", // no autofill network calls
			"CalculateNativeWinOcclusion", // Linux: skip Windows occlusion calc
		)

	if chromePath != "" {
		l = l.Bin(chromePath)
		log.Printf("[vision] Using system browser: %s", chromePath)
	}

	launchErr := make(chan error, 1)
	var browser *rod.Browser
	var pid int
	go func() {
		u, err := l.Launch()
		if err != nil {
			launchErr <- fmt.Errorf("failed to launch browser: %w", err)
			return
		}
		browser = rod.New().ControlURL(u)
		if err := browser.Connect(); err != nil {
			launchErr <- fmt.Errorf("failed to connect browser: %w", err)
			return
		}
		launchErr <- nil
	}()

	select {
	case err := <-launchErr:
		if err != nil {
			l.Cleanup()
			return err
		}
	case <-time.After(LaunchTimeout):
		// Kill the half-launched browser so nothing leaks (2026-08-23 fix).
		pid = l.PID()
		// #292: a wedged launch must leave one journal line naming the cause,
		// the managed PID, and the private profile dir so an operator can
		// correlate the typed browser_launch_failed refusal with real state.
		log.Printf("[vision] browser launch timed out after %s (pid=%d, profile_dir=%s); killing half-launched browser", LaunchTimeout, pid, profileDir)
		if pid > 0 {
			killManagedProcess(pid)
		}
		l.Cleanup()
		return ErrLaunchTimeout
	}

	browser.IgnoreCertErrors(true)

	p.browser = browser
	p.launcher = l
	p.browserPID = l.PID()
	p.failCount = 0

	// #349: derive the stealth UA from the browser we actually launched (unless
	// the operator pinned user_agents). Runs before pre-warm so warm pages carry
	// the derived UA; restartBrowser re-runs launchBrowser, refreshing on restart.
	p.refreshDerivedUserAgent(browser)

	// Pre-warm pages so first requests don't pay page-creation cost.
	// Bounded per-page: a hung CDP must not stall the launch path again.
	warmCount := WarmPageCount
	if warmCount > p.maxPages {
		warmCount = p.maxPages
	}
	for i := 0; i < warmCount; i++ {
		warmDone := make(chan *rod.Page, 1)
		go func() {
			page, err := newPoolPage(browser, p.stealthForNewPage())
			if err != nil {
				warmDone <- nil
				return
			}
			warmDone <- page
		}()
		var page *rod.Page
		select {
		case page = <-warmDone:
		case <-time.After(10 * time.Second):
			log.Printf("[vision] Pre-warm page %d timed out; skipping remaining warm pages", i)
			page = nil
		}
		if page == nil {
			log.Printf("[vision] Pre-warm page %d failed", i)
			break
		}
		p.mu.Lock()
		p.pages <- page
		p.created++
		p.mu.Unlock()
	}

	log.Printf("[vision] Browser launched: PID=%d, max=%d pages, pre-warmed=%d", p.browserPID, p.maxPages, warmCount)
	return nil
}

// isBrowserAlive checks if the Chrome process is still running.

// tryLockWithin polls mu.TryLock until deadline — keeps health responsive (#96).
func (p *Pool) tryLockWithin(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if p.mu.TryLock() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func (p *Pool) isBrowserAlive() bool {
	return managedProcessAlive(p.browserPID)
}

// IsBrowserAlive reports whether this pool's browser process is running.
// Exported for MultiPool fan-out health checks (AFB-style capacity reporting).
func (p *Pool) IsBrowserAlive() bool {
	return p.isBrowserAlive()
}

// MarkFailure records one browser-level failure in this pool's restart
// heuristics. Queue-full/queue-timeout are NOT failures and must not be
// reported here (see screenshot error handling).
func (p *Pool) MarkFailure() {
	p.mu.Lock()
	p.failCount++
	fc := p.failCount
	p.mu.Unlock()
	if fc >= 3 {
		go func() {
			if err := p.restartBrowserSafe(); err != nil {
				log.Printf("[vision] MarkFailure auto-restart failed: %v", err)
			}
		}()
	}
}

// Reset clears this pool's failure counters (e.g. after a verified-healthy
// launch or an operator-forced recovery).
func (p *Pool) Reset() {
	p.mu.Lock()
	p.failCount = 0
	p.mu.Unlock()
}

// PageTargets enumerates live page-type targets straight from Chrome.
func (p *Pool) PageTargets() []PageTargetInfo {
	p.launchMu.Lock()
	b := p.browser
	p.launchMu.Unlock()
	if b == nil {
		return nil
	}
	res, err := proto.TargetGetTargets{}.Call(b)
	if err != nil {
		return nil
	}
	out := make([]PageTargetInfo, 0, len(res.TargetInfos))
	for _, t := range res.TargetInfos {
		if t.Type != "page" {
			continue
		}
		out = append(out, PageTargetInfo{ID: string(t.TargetID), URL: t.URL})
	}
	return out
}

// CloseTarget force-closes a target by ID (reconciler orphan cleanup).
func (p *Pool) CloseTarget(targetID string) error {
	p.launchMu.Lock()
	b := p.browser
	p.launchMu.Unlock()
	if b == nil {
		return fmt.Errorf("browser not running")
	}
	_, err := proto.TargetCloseTarget{TargetID: proto.TargetTargetID(targetID)}.Call(b)
	return err
}

// restartBrowser kills the old browser and launches a fresh one.
func (p *Pool) restartBrowser() error {
	log.Printf("[vision] Restarting browser (old PID=%d, fails=%d)", p.browserPID, p.failCount)

	// Kill any orphan chrome processes from this launcher
	if p.browserPID > 0 {
		killManagedProcess(p.browserPID)
		time.Sleep(500 * time.Millisecond)
	}

	// Drain pooled pages — they belonged to the killed process and are dead.
	// Serving them post-restart caused instant aborts (leak class #45).
	p.mu.Lock()
	drained := 0
	for {
		select {
		case dead := <-p.pages:
			_ = closePoolPage(dead)
			p.created--
			drained++
			continue
		default:
		}
		break
	}
	if drained > 0 {
		log.Printf("[vision] restart drained %d dead pooled page(s)", drained)
	}
	p.mu.Unlock()

	return p.launchBrowser()
}

// restartBrowserSafe serializes restarts without holding p.mu. restartBrowser
// drains the page channel under p.mu, so callers must never invoke it while
// holding that mutex.
func (p *Pool) restartBrowserSafe() error {
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	return p.restartBrowser()
}

// LaunchTimeout bounds browser launch + CDP connect + pre-warm. Without it a
// wedged chromium startup holds the pool forever (2026-08-23 outage).
//
// #292: the launch budget MUST stay strictly under the /api/session route
// deadline (routes.WithDeadline(45s)). At 45s the wedged launch consumed the
// whole route budget, so callers got a bare deadline_exceeded 503 with no
// cause; at 35s the pool returns ErrLaunchTimeout in time for the route to
// answer with a typed browser_launch_failed refusal, and the 10s headroom
// still covers response publication.
const LaunchTimeout = 35 * time.Second

// ErrLaunchTimeout is returned when the browser did not become ready in time.
var ErrLaunchTimeout = fmt.Errorf("browser launch timed out after %s", LaunchTimeout)

// ErrQueueFull is returned when the request queue is at capacity.
var ErrQueueFull = fmt.Errorf("queue full")

// ErrQueueTimeout is returned when a request waited too long in the queue.
var ErrQueueTimeout = fmt.Errorf("queue timeout")

func (p *Pool) getPage() (*rod.Page, error) { return p.getPagePrio(true, false) }

// getPagePrio acquires a page. interactive=true gives queue priority; session=true
// marks the lease long-lived so the #352 watchdog never reclaims it (the
// SessionManager releases it on Close).
func (p *Pool) getPagePrio(interactive, session bool) (*rod.Page, error) {
	p.mu.Lock()

	// Cancel idle timer — browser is being used
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	needLaunch := p.browser == nil || !p.isBrowserAlive()
	p.mu.Unlock()

	// Lazy launch: start Chrome on first request. Runs WITHOUT p.mu so a
	// wedged launch can never block other callers (2026-08-23 fix).
	if needLaunch {
		log.Printf("[vision] Launching Chrome on-demand")
		p.launchMu.Lock()
		// Double-check: another goroutine may have launched while we waited.
		p.mu.Lock()
		still := p.browser == nil || !p.isBrowserAlive()
		p.mu.Unlock()
		if still {
			if err := p.launchBrowser(); err != nil {
				p.launchMu.Unlock()
				return nil, fmt.Errorf("on-demand launch failed: %w", err)
			}
		}
		p.launchMu.Unlock()
	}

	// Try to get from pool (non-blocking)
	select {
	case page := <-p.pages:
		// Quick health check — if browser is alive, trust the page.
		// Full Eval check (2s timeout) is too expensive for hot path.
		if p.isBrowserAlive() {
			p.mu.Lock()
			p.active++
			p.checkedOut[page] = pageLease{since: time.Now(), session: session}
			p.mu.Unlock()
			return page, nil
		}
		// Browser died — discard page
		log.Printf("[vision] Browser dead, discarding pooled page")
		_ = closePoolPage(page)
		p.mu.Lock()
		p.created--
		p.mu.Unlock()
		// Fall through to restart + create new
	default:
	}

	// Check browser health before creating page. A restart drains the page
	// channel under p.mu, so it must happen before the capacity lock below.
	if !p.isBrowserAlive() {
		log.Printf("[vision] Browser dead, restarting")
		if err := p.restartBrowserSafe(); err != nil {
			return nil, fmt.Errorf("browser restart failed: %w", err)
		}
	}

	p.mu.Lock()
	if p.created < p.maxPages {
		page, err := newPoolPage(p.browser, p.stealthForNewPageLocked())
		if err != nil {
			// Browser connection might be dead
			if strings.Contains(err.Error(), "closed") || strings.Contains(err.Error(), "EOF") {
				log.Printf("[vision] Browser connection lost, restarting")
				p.mu.Unlock()
				if restartErr := p.restartBrowserSafe(); restartErr != nil {
					return nil, fmt.Errorf("browser restart failed: %w", restartErr)
				}
				return p.getPagePrio(interactive, session)
			} else {
				p.mu.Unlock()
				return nil, err
			}
		}
		p.created++
		p.active++
		p.checkedOut[page] = pageLease{since: time.Now(), session: session}
		p.mu.Unlock()
		return page, nil
	}

	// Pool full — check queue depth before waiting
	depth := atomic.LoadInt64(&p.queued)
	if int(depth) >= p.queueMax {
		p.mu.Unlock()
		atomic.AddInt64(&p.queueDrop, 1)
		return nil, ErrQueueFull
	}
	p.mu.Unlock()

	if interactive {
		atomic.AddInt64(&p.interQueued, 1)
		defer atomic.AddInt64(&p.interQueued, -1)
	}

	// Enter queue — priority-aware wait (C-010-12)
	queueStarted := time.Now()
	atomic.AddInt64(&p.queued, 1)
	log.Printf("[vision] queued request (prio=%s depth=%d active=%d max=%d)", prioName(interactive), depth+1, p.active, p.maxPages)

	for {
		waitedMs := time.Since(queueStarted).Milliseconds()
		if !interactive && batchShouldYield(atomic.LoadInt64(&p.interQueued), waitedMs) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		select {
		case page := <-p.pages:
			waitMs := time.Since(queueStarted).Milliseconds()
			atomic.AddInt64(&p.queueWaitTotalMs, waitMs)
			for {
				old := atomic.LoadInt64(&p.queueWaitMaxMs)
				if waitMs <= old || atomic.CompareAndSwapInt64(&p.queueWaitMaxMs, old, waitMs) {
					break
				}
			}
			atomic.AddInt64(&p.queued, -1)
			atomic.AddInt64(&p.queueDone, 1)
			p.mu.Lock()
			p.recordQueueWaitSampleLocked(waitMs)
			p.active++
			p.checkedOut[page] = pageLease{since: time.Now(), session: session}
			p.mu.Unlock()
			return page, nil
		case <-time.After(QueueWaitMax):
			atomic.AddInt64(&p.queued, -1)
			atomic.AddInt64(&p.queueDrop, 1)
			return nil, ErrQueueTimeout
		}
	}
}

func prioName(interactive bool) string {
	if interactive {
		return "interactive"
	}
	return "batch"
}

// GetPage returns a page from the pool (exported for interactive routes)
func (p *Pool) GetPage() (*rod.Page, error) {
	return p.getPagePrio(true, false)
}

// GetPageSession acquires a page for a long-lived session (#352). The lease is
// exempt from the stuck-task watchdog because the SessionManager owns the page's
// lifecycle and releases it on Close.
func (p *Pool) GetPageSession() (*rod.Page, error) {
	return p.getPagePrio(true, true)
}

// GetPageBatch returns a page at batch priority: it defers to queued
// interactive callers until the starvation window elapses (C-010-12).
func (p *Pool) GetPageBatch() (*rod.Page, error) {
	return p.getPagePrio(false, false)
}

// BatchStarvationMs bounds how long batch defers to interactive waiters.
var BatchStarvationMs int64 = 5000

// batchShouldYield decides whether a batch waiter defers this tick.
func batchShouldYield(interQueued, elapsedMs int64) bool {
	return interQueued > 0 && elapsedMs < BatchStarvationMs
}

// ReleasePage returns a page to the pool (exported for interactive routes)
func (p *Pool) ReleasePage(page *rod.Page) {
	p.releasePage(page)
}

// StealthConfig exposes the pool's stealth options (#338) so the session
// layer can apply per-identity stealth on top of the pool baseline.
func (p *Pool) StealthConfig() StealthOptions { return p.stealth }

// userAgentsPinned reports whether the pool's UA list is authoritative and must
// NOT be rewritten by live-browser derivation (#349). A list counts as pinned
// when UserAgentsPinned is set (the config path sets this for an explicit
// user_agents list) OR when the list is non-empty and differs from the shipped
// default fill — options built directly (tests, programmatic callers) can set
// UserAgents without the flag, so a non-default list is treated as an
// intentional pin and never overwritten. The empty list is not pinned (the pool
// may derive into it), and the shipped default fill is deliberately not pinned
// so derivation can rewrite its Chrome major to match the live browser.
// p.stealth is immutable after construction, so this reads it without a lock.
func (p *Pool) userAgentsPinned() bool {
	if p.stealth.UserAgentsPinned {
		return true
	}
	uas := p.stealth.UserAgents
	if len(uas) == 0 {
		return false
	}
	if len(uas) != len(defaultPoolUserAgents) {
		return true
	}
	for i := range uas {
		if uas[i] != defaultPoolUserAgents[i] {
			return true
		}
	}
	return false
}

// refreshDerivedUserAgent detects the launched browser's Chrome major over CDP
// and, when the operator has not pinned user_agents, records a UA list derived
// from that version (#349). It runs on every (re)launch, so a Chrome major
// upgrade is picked up with no code change. The CDP probe runs off p.mu; only
// the small state assignment is locked. p.stealth is immutable after pool
// construction, so the early reads need no lock.
func (p *Pool) refreshDerivedUserAgent(browser *rod.Browser) {
	if !p.stealth.Enabled() {
		p.mu.Lock()
		p.browserMajor, p.derivedUAs, p.userAgentSrc = 0, nil, userAgentSourceUnknown
		p.mu.Unlock()
		return
	}
	// A pinned or operator-customized UA list wins over derivation (#349); see
	// userAgentsPinned for the exact rule. The shipped default fill is not
	// pinned, so derivation still rewrites it.
	if p.userAgentsPinned() {
		p.mu.Lock()
		p.browserMajor, p.derivedUAs, p.userAgentSrc = 0, nil, userAgentSourcePinned
		p.mu.Unlock()
		return
	}
	if !p.stealth.RandomUserAgent {
		p.mu.Lock()
		p.browserMajor, p.derivedUAs, p.userAgentSrc = 0, nil, userAgentSourceDefault
		p.mu.Unlock()
		return
	}
	major, err := chromeMajorFromBrowser(browser)
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil || major <= 0 {
		log.Printf("[vision] #349: browser version probe failed (%v); keeping legacy UA defaults", err)
		p.browserMajor, p.derivedUAs, p.userAgentSrc = 0, nil, userAgentSourceDefault
		return
	}
	p.browserMajor = major
	p.derivedUAs = DerivePoolUserAgents(major)
	p.userAgentSrc = userAgentSourceDerived
	log.Printf("[vision] #349: derived user-agent major %d from live browser", major)
}

// stealthForNewPage returns the stealth options for a newly created pool page,
// substituting the browser-version-derived UA list when present (#349). It
// returns a copy, so callers never observe a torn p.stealth write.
func (p *Pool) stealthForNewPage() StealthOptions {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stealthForNewPageLocked()
}

// stealthForNewPageLocked is stealthForNewPage for callers that already hold
// p.mu. Go mutexes are not reentrant, so the on-demand page path in getPagePrio
// (which holds p.mu across newPoolPage) must use this variant or it deadlocks.
func (p *Pool) stealthForNewPageLocked() StealthOptions {
	st := p.stealth
	if len(p.derivedUAs) > 0 {
		st.UserAgents = p.derivedUAs
	}
	return st
}

// UserAgentDiagnostics reports the effective pool user-agent source and the
// detected Chrome major (#349), for the diagnostics surface.
func (p *Pool) UserAgentDiagnostics() (source string, major int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return string(p.userAgentSrc), p.browserMajor
}

// Browser returns the running Chromium, launching it on demand (#339: the
// session layer builds per-proxy browser contexts on top of the same
// browser). Single-flight via launchMu, matching the keepalive prelaunch.
func (p *Pool) Browser() (*rod.Browser, error) {
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	p.mu.Lock()
	alive := p.browser != nil && p.isBrowserAlive()
	b := p.browser
	p.mu.Unlock()
	if alive {
		return b, nil
	}
	if err := p.launchBrowser(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	b = p.browser
	p.mu.Unlock()
	if b == nil {
		return nil, fmt.Errorf("browser unavailable after launch")
	}
	return b, nil
}

func (p *Pool) releasePage(page *rod.Page) {
	if page == nil {
		return
	}
	// #352: idempotency guard. If the lease watchdog already reclaimed this page
	// (closed it, decremented active/created, dropped the lease), a late release
	// from the still-hung operation must not double-decrement or republish a page
	// the watchdog already closed.
	p.mu.Lock()
	_, tracked := p.checkedOut[page]
	if tracked {
		delete(p.checkedOut, page)
	}
	p.mu.Unlock()
	if !tracked {
		log.Printf("[vision] releasePage: lease already reclaimed by watchdog; skipping")
		return
	}
	// about:blank never clears browser cookies or prior-origin storage. Dispose
	// the entire partition before allowing this capacity slot to be reused.
	if err := closePoolPage(page); err != nil {
		log.Printf("[vision] isolated page disposal failed: %v", err)
		p.mu.Lock()
		p.created--
		p.active--
		p.scheduleIdleShutdown()
		p.mu.Unlock()
		return
	}
	p.mu.Lock()
	browser := p.browser
	p.mu.Unlock()
	replacement, err := newPoolPage(browser, p.stealthForNewPage())
	if err != nil {
		log.Printf("[vision] isolated page replenishment failed: %v", err)
		p.mu.Lock()
		p.created--
		p.active--
		p.scheduleIdleShutdown()
		p.mu.Unlock()
		return
	}
	discard := false
	p.mu.Lock()
	p.active--
	if browser != p.browser {
		// A concurrent browser restart cannot republish a page from the old one.
		p.created--
		discard = true
	} else {
		select {
		case p.pages <- replacement:
		default:
			p.created--
			discard = true
		}
	}
	p.scheduleIdleShutdown()
	p.mu.Unlock()
	if discard {
		if err := closePoolPage(replacement); err != nil {
			log.Printf("[vision] discarded pool page cleanup failed: %v", err)
		}
	}
}

// runLeaseWatchdog periodically reclaims operation leases that outlived
// taskMaxAge (#352). Session leases are never reclaimed here. It runs for the
// pool's lifetime and stops when Close() closes watchdogDone.
func (p *Pool) runLeaseWatchdog() {
	ticker := time.NewTicker(p.watchdogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.watchdogDone:
			return
		case <-ticker.C:
			p.reclaimStuckLeases()
		}
	}
}

// reclaimStuckLeases closes and releases operation leases held longer than
// taskMaxAge, freeing pool slots a hung operation would otherwise pin forever
// (#352). Returns the number of leases reclaimed.
func (p *Pool) reclaimStuckLeases() int {
	now := time.Now()
	type stuckLease struct {
		page *rod.Page
		held time.Duration
	}
	var stuck []stuckLease
	p.mu.Lock()
	for page, lease := range p.checkedOut {
		if lease.session {
			continue // SessionManager owns session pages; never watchdog-reclaim them.
		}
		if held := now.Sub(lease.since); held >= p.taskMaxAge {
			stuck = append(stuck, stuckLease{page: page, held: held})
			delete(p.checkedOut, page)
			p.active--
			p.created--
		}
	}
	p.scheduleIdleShutdown()
	p.mu.Unlock()
	for _, s := range stuck {
		if err := closePoolPage(s.page); err != nil {
			log.Printf("[vision] watchdog page disposal failed: %v", err)
		}
		log.Printf("[vision] watchdog reclaimed stuck operation lease (held %s >= max %s); slot released", s.held, p.taskMaxAge)
	}
	if len(stuck) > 0 {
		atomic.AddInt64(&p.watchdogReclaims, int64(len(stuck)))
	}
	return len(stuck)
}

// scheduleIdleShutdown starts or resets the idle timer.
// Must be called with p.mu held.
func (p *Pool) scheduleIdleShutdown() {
	if p.keepAlive { // C-010-06: warm fleet keeps browsers alive
		return
	}
	if p.active > 0 || p.browser == nil {
		return
	}
	if p.idleTimer != nil {
		p.idleTimer.Stop()
	}
	p.idleTimer = time.AfterFunc(IdleTimeout, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.active > 0 || p.browser == nil {
			return
		}
		log.Printf("[vision] Chrome idle for %v, shutting down to free memory (PID=%d)", IdleTimeout, p.browserPID)
		// Drain pages
		for {
			select {
			case pg := <-p.pages:
				_ = closePoolPage(pg)
			default:
				goto drained
			}
		}
	drained:
		p.browser.Close()
		if p.launcher != nil {
			p.launcher.Cleanup()
		}
		p.browser = nil
		p.launcher = nil
		p.created = 0
		p.browserPID = 0
	})
}

func (p *Pool) Screenshot(opts ScreenshotOpts) (*ScreenshotResult, error) {
	// Check cache first (unless NoCache is set or Delay > 0 means caller wants fresh)
	if !opts.NoCache && opts.Delay == 0 {
		key := cacheKey(opts)
		if cached := p.cache.get(key); cached != nil {
			log.Printf("[vision] cache hit for %s (saved Chrome render)", redactURL(opts.URL))
			return cached, nil
		}
	}

	// Overall deadline for the entire operation (default 15s, capped at 60s)
	timeout := time.Duration(opts.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	type result struct {
		res *ScreenshotResult
		err error
	}
	ch := make(chan result, 1)

	// timedOut is set when the outer select hits ctx.Done().
	// The orphaned goroutine checks this to force-close its page.
	var timedOut int32

	go func() {
		res, err := p.screenshotInner(ctx, opts)
		ch <- result{res, err}

		// If the outer caller already timed out, the page was released
		// inside screenshotInner's defer — but we force-reclaim just in case
		// the goroutine was stuck and the page is leaked.
		if atomic.LoadInt32(&timedOut) == 1 {
			log.Printf("[vision] orphaned goroutine finished for %s after caller timed out", redactURL(opts.URL))
		}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			// Queue errors are not browser failures — don't count them
			if !errors.Is(r.err, ErrQueueFull) && !errors.Is(r.err, ErrQueueTimeout) {
				p.mu.Lock()
				p.failCount++
				fc := p.failCount
				p.mu.Unlock()

				// Auto-restart browser after 3 consecutive failures
				if fc >= 3 {
					log.Printf("[vision] %d consecutive failures, restarting browser", fc)
					if err := p.restartBrowserSafe(); err != nil {
						log.Printf("[vision] failure recovery restart failed: %v", err)
					}
				}
			}
			return nil, r.err
		}

		count := atomic.AddInt64(&p.screenshotCount, 1)

		p.mu.Lock()
		p.lastSuccess = time.Now()
		p.failCount = 0
		p.mu.Unlock()

		// Periodic Chrome recycle to prevent memory bloat
		if count > 0 && count%RecycleAfter == 0 {
			log.Printf("[vision] %d screenshots taken, scheduling Chrome recycle", count)
			go func() {
				// Wait for active pages to drain
				for i := 0; i < 30; i++ {
					p.mu.Lock()
					active := p.active
					p.mu.Unlock()
					if active == 0 {
						break
					}
					time.Sleep(time.Second)
				}
				p.mu.Lock()
				zero := p.active == 0
				p.mu.Unlock()
				if zero {
					log.Printf("[vision] Recycling Chrome (screenshot count=%d)", count)
					if err := p.restartBrowserSafe(); err != nil {
						log.Printf("[vision] screenshot-count recycle failed: %v", err)
					}
				}
			}()
		}

		// Store in cache (skip if caller used delay — result is time-sensitive)
		if !opts.NoCache && r.res != nil {
			p.cache.put(cacheKey(opts), r.res)
		}
		return r.res, nil

	case <-ctx.Done():
		// Timeout — the goroutine may still hold a page.
		atomic.StoreInt32(&timedOut, 1)

		p.mu.Lock()
		p.failCount++
		fc := p.failCount
		p.mu.Unlock()

		// Restart aggressively — a timed-out screenshot likely means Chrome
		// renderer is stuck. Don't make the next customer wait 15s too.
		if fc >= 1 {
			log.Printf("[vision] Timeout + %d failures, restarting browser", fc)
			if err := p.restartBrowserSafe(); err != nil {
				log.Printf("[vision] timeout recovery restart failed: %v", err)
			}
		}
		return nil, fmt.Errorf("screenshot timed out after %s for %s", timeout, opts.URL)
	}
}

// containsAny checks if s contains any of the substrings.

// isDangerousScheme blocks non-HTTP schemes unconditionally (file://, ftp://, data://, etc).
func isDangerousScheme(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return true
	}
	return parsed.Scheme != "http" && parsed.Scheme != "https" && parsed.Scheme != ""
}

// isPrivateURL checks if a URL points to a private/internal IP.
func isPrivateURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return true
	}
	host := parsed.Hostname()
	for _, prefix := range []string{
		"127.", "10.", "192.168.", "172.16.", "172.17.", "172.18.", "172.19.",
		"172.20.", "172.21.", "172.22.", "172.23.", "172.24.", "172.25.",
		"172.26.", "172.27.", "172.28.", "172.29.", "172.30.", "172.31.",
		"0.", "169.254.", "::1", "fc", "fd", "fe80:",
	} {
		if strings.HasPrefix(host, prefix) {
			return true
		}
	}
	return host == "localhost" || host == ""
}

// ValidateNavigationURL enforces the same URL safety policy for persistent
// sessions as one-shot screenshots: HTTP/S only, with private/internal hosts
// blocked unless allow_private_urls is enabled.
func (p *Pool) ValidateNavigationURL(rawURL string) error {
	if isDangerousScheme(rawURL) {
		return fmt.Errorf("URL scheme not allowed: only http:// and https:// are supported")
	}
	if p.blockPrivateURLs && isPrivateURL(rawURL) {
		return fmt.Errorf("URL not allowed: private/internal addresses blocked (set allow_private_urls to enable)")
	}
	return nil
}

func (p *Pool) screenshotInner(ctx context.Context, opts ScreenshotOpts) (*ScreenshotResult, error) {
	start := time.Now()

	if err := p.ValidateNavigationURL(opts.URL); err != nil {
		return nil, err
	}

	page, err := p.getPage()
	if err != nil {
		return nil, fmt.Errorf("failed to get page: %w", err)
	}
	defer p.releasePage(page)

	// Bind page to our context — all Rod operations will cancel when ctx expires.
	// This prevents orphaned goroutines holding pages when Screenshot() times out.
	page = page.Context(ctx)

	// Set viewport
	width := opts.Width
	if width <= 0 {
		width = 1280
	}
	height := opts.Height
	if height <= 0 {
		height = 800
	}

	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width: width, Height: height, DeviceScaleFactor: 1,
	}); err != nil {
		return nil, fmt.Errorf("set viewport failed: %w", err)
	}

	// Set cookies before navigation (for authenticated screenshots)
	if opts.Cookies != "" {
		parsed, _ := url.Parse(opts.URL)
		domain := parsed.Hostname()
		for _, c := range strings.Split(opts.Cookies, ";") {
			c = strings.TrimSpace(c)
			parts := strings.SplitN(c, "=", 2)
			if len(parts) == 2 {
				page.MustSetCookies(&proto.NetworkCookieParam{
					Name:   strings.TrimSpace(parts[0]),
					Value:  strings.TrimSpace(parts[1]),
					Domain: domain,
					Path:   "/",
				})
			}
		}
	}

	// Check context before navigation
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Cap navigation + DOM stable timeout to remaining context budget
	navTimeout := 15 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline) - 5*time.Second // reserve 5s for screenshot
		if remaining < navTimeout && remaining > 0 {
			navTimeout = remaining
		}
	}

	// Navigate with timeout — use DOMContentLoaded, NOT full load.
	t0 := time.Now()
	navErr := page.Timeout(navTimeout).Navigate(opts.URL)
	navDur := time.Since(t0)
	if navErr != nil {
		return nil, fmt.Errorf("navigation failed: %w", navErr)
	}

	// Freeze animations/transitions before waiting for DOM stability.
	// This prevents CSS animations from causing perpetual DOM instability.
	page.Eval(`() => {
		const s = document.createElement('style');
		s.id = '__rod_freeze';
		s.textContent = '*, *::before, *::after { animation-duration: 0s !important; transition-duration: 0s !important; animation-delay: 0s !important; transition-delay: 0s !important; }';
		document.head.appendChild(s);
	}`)

	// Wait for DOM stability — faster now that animations are frozen
	stableTimeout := navTimeout / 3
	if stableTimeout < 1*time.Second {
		stableTimeout = 1 * time.Second
	}
	if stableTimeout > 3*time.Second {
		stableTimeout = 3 * time.Second
	}
	t1 := time.Now()
	waitErr := page.Timeout(stableTimeout).WaitDOMStable(100*time.Millisecond, 0.2)
	domDur := time.Since(t1)

	// Remove freeze style before screenshot (so hover states etc work)
	page.Eval(`() => { const f = document.getElementById('__rod_freeze'); if (f) f.remove(); }`)

	if waitErr != nil {
		log.Printf("[vision] WaitDOMStable timeout for %s after %s (continuing)", redactURL(opts.URL), domDur.Round(time.Millisecond))
	}
	log.Printf("[vision] %s: nav=%s dom=%s", redactURL(opts.URL), navDur.Round(time.Millisecond), domDur.Round(time.Millisecond))

	// Wait for specific selector
	if opts.WaitFor != "" {
		if _, err := page.Timeout(5 * time.Second).Element(opts.WaitFor); err != nil {
			log.Printf("[vision] WaitFor '%s' timeout: %v (continuing)", opts.WaitFor, err)
		}
	}

	// Additional delay for AJAX content
	if opts.Delay > 0 {
		// Check context periodically during delay
		remaining := time.Duration(opts.Delay) * time.Millisecond
		step := 500 * time.Millisecond
		for remaining > 0 {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			sleep := step
			if remaining < step {
				sleep = remaining
			}
			time.Sleep(sleep)
			remaining -= sleep
		}
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Take screenshot
	format := proto.PageCaptureScreenshotFormatPng
	if opts.Format == "jpeg" || opts.Format == "jpg" {
		format = proto.PageCaptureScreenshotFormatJpeg
	}

	quality := opts.Quality
	if quality <= 0 {
		// Default quality 60 for JPEG — imperceptible difference for AI vision
		// but ~27% smaller transfers vs 80, ~44% smaller vs 85.
		// Callers can override to 80-90 if pixel-perfect comparison needed.
		if format == proto.PageCaptureScreenshotFormatJpeg {
			quality = 60
		} else {
			quality = 85 // PNG quality is lossless, this is compression level
		}
	}

	var data []byte
	if opts.FullPage {
		data, err = page.Screenshot(true, &proto.PageCaptureScreenshot{
			Format:  format,
			Quality: gson(quality),
		})
	} else {
		data, err = page.Screenshot(false, &proto.PageCaptureScreenshot{
			Format:  format,
			Quality: gson(quality),
		})
	}
	if err != nil {
		return nil, fmt.Errorf("screenshot failed: %w", err)
	}

	// Extract DOM summary — fast path: skip if context is nearly expired
	domReport := ""
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
		domReport = extractDOMReport(page)
	}

	return &ScreenshotResult{
		Data:      data,
		Width:     width,
		Height:    height,
		Format:    string(format),
		Duration:  time.Since(start),
		DOMReport: domReport,
	}, nil
}

func extractDOMReport(page *rod.Page) string {
	domJS := `() => {
		const h = document.querySelectorAll('h1,h2,h3');
		const headings = Array.from(h).slice(0,20).map(e => e.tagName + ': ' + e.textContent.trim().substring(0,80));
		const imgs = document.querySelectorAll('img');
		const imgCount = imgs.length;
		const missingAlt = Array.from(imgs).filter(i => !i.alt || i.alt === '').length;
		const links = document.querySelectorAll('a[href]');
		const buttons = document.querySelectorAll('.wp-block-button,.wp-block-buttons a,button');
		const sections = document.querySelectorAll('.wp-block-group,.wp-block-cover,.wp-block-columns');
		return JSON.stringify({
			title: document.title,
			headings: headings,
			images: {total: imgCount, missing_alt: missingAlt},
			links: links.length,
			buttons: buttons.length,
			sections: sections.length,
			viewport: {width: window.innerWidth, height: window.innerHeight, scrollHeight: document.body.scrollHeight}
		});
	}`

	result, err := page.Timeout(3 * time.Second).Eval(domJS)
	if err != nil {
		log.Printf("[vision] DOM eval error: %v", err)
		return ""
	}
	if result == nil {
		return ""
	}

	s := result.Value.Str()
	if s != "" {
		return s
	}

	b, err := json.Marshal(result.Value)
	if err == nil && len(b) > 4 {
		return string(b)
	}
	return ""
}

func (p *Pool) Close() {
	p.watchdogStop.Do(func() { close(p.watchdogDone) })
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	if p.browser != nil {
		p.browser.Close()
		p.browser = nil
	}
	if p.launcher != nil {
		p.launcher.Cleanup()
		p.launcher = nil
	}
	log.Printf("[vision] Pool closed")
}

func (p *Pool) recordQueueWaitSampleLocked(waitMs int64) {
	const maxQueueWaitSamples = 512
	p.queueWaitSamples = append(p.queueWaitSamples, waitMs)
	if len(p.queueWaitSamples) > maxQueueWaitSamples {
		copy(p.queueWaitSamples, p.queueWaitSamples[len(p.queueWaitSamples)-maxQueueWaitSamples:])
		p.queueWaitSamples = p.queueWaitSamples[:maxQueueWaitSamples]
	}
}

func percentileInt64(values []int64, pct float64) int64 {
	if len(values) == 0 {
		return 0
	}
	copyValues := append([]int64(nil), values...)
	sort.Slice(copyValues, func(i, j int) bool { return copyValues[i] < copyValues[j] })
	idx := int(math.Ceil(float64(len(copyValues))*pct)) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(copyValues) {
		idx = len(copyValues) - 1
	}
	return copyValues[idx]
}

func (p *Pool) Stats() map[string]any {
	// #96 F1: never block health on a wedged pool — bounded try-lock window.
	if !p.tryLockWithin(400 * time.Millisecond) {
		return map[string]any{
			"degraded":     true,
			"reason":       "stats_lock_timeout",
			"rss_pressure": map[string]any{"measurement": "unavailable", "protection_active": false},
			"max_pages":    p.maxPages,
			"active_pages": p.active,
			"fail_count":   p.failCount,
		}
	}
	defer p.mu.Unlock()

	browserState := "idle-off"
	if p.browser != nil {
		if p.isBrowserAlive() {
			browserState = "running"
		} else {
			browserState = "dead"
		}
	}

	queueServed := atomic.LoadInt64(&p.queueDone)
	queueAvgWaitMs := int64(0)
	if queueServed > 0 {
		queueAvgWaitMs = atomic.LoadInt64(&p.queueWaitTotalMs) / queueServed
	}
	queueP95WaitMs := percentileInt64(p.queueWaitSamples, 0.95)
	queueP99WaitMs := percentileInt64(p.queueWaitSamples, 0.99)

	// #349: the effective UA list is the derived one when present, else the
	// configured/default list.
	effectiveUAs := p.stealth.UserAgents
	if len(p.derivedUAs) > 0 {
		effectiveUAs = p.derivedUAs
	}
	// #349: report "unknown" rather than the zero value before first launch.
	uaSource := string(p.userAgentSrc)
	if uaSource == "" {
		uaSource = string(userAgentSourceUnknown)
	}

	// #352: lease observability — oldest operation lease age + session count so a
	// saturated/pinned pool is diagnosable without a restart.
	oldestOpLeaseMs := int64(0)
	sessionPages := 0
	for _, lease := range p.checkedOut {
		if lease.session {
			sessionPages++
			continue
		}
		if ms := time.Since(lease.since).Milliseconds(); ms > oldestOpLeaseMs {
			oldestOpLeaseMs = ms
		}
	}

	stats := map[string]any{
		"max_pages":        p.maxPages,
		"webmcp_requested": p.launchSettings.webMCP,
		"headless":         !p.launchSettings.headed,
		"window_size":      p.launchSettings.windowSize,
		"locale":           p.launchSettings.locale,
		"created_pages":    p.created,
		"available_pages":  len(p.pages),
		"active_pages":     p.active,
		"browser_pid":      p.browserPID,
		"browser_alive":    p.browser != nil && p.isBrowserAlive(),
		"browser_state":    browserState,
		"last_success":     p.lastSuccess.Format(time.RFC3339),
		"fail_count":       p.failCount,
		"screenshot_count": atomic.LoadInt64(&p.screenshotCount),
		"recycle_every":    RecycleAfter,
		// #352: lease watchdog observability.
		"oldest_operation_lease_ms": oldestOpLeaseMs,
		"session_pages":             sessionPages,
		"watchdog_reclaims":         atomic.LoadInt64(&p.watchdogReclaims),
		"task_max_age_ms":           p.taskMaxAge.Milliseconds(),
		"rss_pressure":              p.rssPressureSnapshotLocked(),
		"queue": map[string]any{
			"depth":         atomic.LoadInt64(&p.queued),
			"max":           p.queueMax,
			"served":        queueServed,
			"rejected":      atomic.LoadInt64(&p.queueDrop),
			"avg_wait_ms":   queueAvgWaitMs,
			"p95_wait_ms":   queueP95WaitMs,
			"p99_wait_ms":   queueP99WaitMs,
			"max_wait_ms":   atomic.LoadInt64(&p.queueWaitMaxMs),
			"total_wait_ms": atomic.LoadInt64(&p.queueWaitTotalMs),
		},
		// #349: effective user-agent source + list for diagnostics.
		"user_agent": map[string]any{
			"source":       uaSource,
			"chrome_major": p.browserMajor,
			"derived":      len(p.derivedUAs) > 0,
			"user_agents":  effectiveUAs,
		},
	}
	if p.cache != nil {
		stats["cache"] = p.cache.stats()
	}
	return stats
}

func gson(v int) *int {
	return &v
}
