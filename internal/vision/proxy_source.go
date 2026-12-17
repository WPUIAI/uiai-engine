package vision

import (
	"fmt"
	"sync"

	"github.com/WPUIAI/uiai-engine/internal/proxypool"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// browserSource is the narrow surface proxiedSource needs from its backing
// pool: the live Chromium, on top of which it creates per-proxy browser
// contexts (#339). *Pool implements it; MultiPool does not, and proxy-bound
// identities surface a clear error instead of silently ignoring the binding.
type browserSource interface {
	Browser() (*rod.Browser, error)
}

// proxiedSource is a PoolSource backed by a dedicated CDP BrowserContext with
// a fixed proxy endpoint (#339, part of the #88 IP-rotation epic): pages
// created through it egress through that proxy and share an isolated
// cookie/storage jar per endpoint. Two identities bound to different
// endpoints get different exit IPs AND different cookie jars — the
// building block for concurrent multi-identity browsing.
//
// The native pool's reconciler coverage is unchanged: TargetGetTargets is
// browser-wide, so the pool source already enumerates (and can orphan-close)
// proxied targets.
type proxiedSource struct {
	pool     PoolSource
	browser  *rod.Browser
	ctxID    proto.BrowserBrowserContextID
	endpoint proxypool.Endpoint

	mu     sync.Mutex
	live   int
	closed bool
}

// newProxiedSource launches (if needed) and creates one browser context for
// the endpoint. The context persists for the manager's lifetime; sessions
// come and go inside it.
func newProxiedSource(pool PoolSource, ep proxypool.Endpoint) (*proxiedSource, error) {
	bs, ok := pool.(browserSource)
	if !ok {
		return nil, fmt.Errorf("proxy bindings require a single-pool backend (got %T)", pool)
	}
	browser, err := bs.Browser()
	if err != nil {
		return nil, fmt.Errorf("proxy %s: launch browser: %w", ep.Server, err)
	}
	res, err := proto.TargetCreateBrowserContext{
		ProxyServer: ep.Server,
	}.Call(browser)
	if err != nil {
		return nil, fmt.Errorf("proxy %s: create browser context: %w", ep.Server, err)
	}
	return &proxiedSource{pool: pool, browser: browser, ctxID: res.BrowserContextID, endpoint: ep}, nil
}

// Endpoint reports the proxy this source egresses through.
func (s *proxiedSource) Endpoint() proxypool.Endpoint { return s.endpoint }

// ContextID reports the CDP browser context backing this source.
func (s *proxiedSource) ContextID() string { return string(s.ctxID) }

func (s *proxiedSource) GetPage() (*rod.Page, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, fmt.Errorf("proxied source %s disposed", s.endpoint.Server)
	}
	s.live++
	s.mu.Unlock()
	// NOTE: do NOT use s.browser.Page() here. rod's Browser.Page force-
	// overwrites req.BrowserContextID with b.BrowserContextID (empty for the
	// root browser), which silently drops the proxied context and lands the
	// page in the default, proxy-less context. Calling TargetCreateTarget
	// directly honors the context, then PageFromTarget attaches to it.
	res, err := proto.TargetCreateTarget{
		BrowserContextID: s.ctxID,
		URL:              "about:blank",
	}.Call(s.browser)
	if err != nil {
		s.mu.Lock()
		s.live--
		s.mu.Unlock()
		return nil, fmt.Errorf("proxied page (%s): %w", s.endpoint.Server, err)
	}
	page, err := s.browser.PageFromTarget(res.TargetID)
	if err != nil {
		_, _ = proto.TargetCloseTarget{TargetID: res.TargetID}.Call(s.browser)
		s.mu.Lock()
		s.live--
		s.mu.Unlock()
		return nil, fmt.Errorf("attach proxied page (%s): %w", s.endpoint.Server, err)
	}
	return page, nil
}

// GetPageSession aliases GetPage for proxiedSource (#352): proxied pages are
// tracked by this source's own live counter, not the native pool's lease
// watchdog, so there is no session/operation lease distinction to make.
func (s *proxiedSource) GetPageSession() (*rod.Page, error) { return s.GetPage() }

// ReleasePage closes the page: proxied pages never return to the native pool
// (their context, cookies, and proxy affinity belong to this source alone).
func (s *proxiedSource) ReleasePage(page *rod.Page) {
	if page != nil {
		_ = page.Close()
	}
	s.mu.Lock()
	if s.live > 0 {
		s.live--
	}
	s.mu.Unlock()
}

func (s *proxiedSource) ValidateNavigationURL(url string) error {
	return s.pool.ValidateNavigationURL(url)
}
func (s *proxiedSource) IsBrowserAlive() bool { return s.pool.IsBrowserAlive() }
func (s *proxiedSource) MarkFailure()         { s.pool.MarkFailure() }
func (s *proxiedSource) Reset()               { s.pool.Reset() }

func (s *proxiedSource) Screenshot(opts ScreenshotOpts) (*ScreenshotResult, error) {
	return s.pool.Screenshot(opts)
}

func (s *proxiedSource) Stats() map[string]any {
	s.mu.Lock()
	live := s.live
	s.mu.Unlock()
	out := s.pool.Stats()
	out["proxy_server"] = s.endpoint.Server
	out["proxy_label"] = s.endpoint.Label
	out["browser_context_id"] = string(s.ctxID)
	out["proxied_live_pages"] = live
	return out
}

// Close disposes the browser context (not the browser — other sources keep
// using it).
func (s *proxiedSource) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	_ = proto.TargetDisposeBrowserContext{BrowserContextID: s.ctxID}.Call(s.browser)
}
