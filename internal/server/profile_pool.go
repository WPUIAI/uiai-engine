package server

// profile_pool.go adapts configured browser-profiles to the vision
// PoolSource interface so ordinary /api/session sessions can ride
// profile-scoped runtimes — most importantly named_proxy profiles with
// embedded credentials (residential rotating egress, engine #366).
//
// Design contract (long-term stability):
//   - One browser runtime per profile, shared by that profile's sessions
//     (pages come and go; the runtime idles out when unused).
//   - Session pool accepts only direct/operator_route/named_proxy routes;
//     local_ip_pool profiles stay on the /api/browser API (captcha pool
//     owns their concurrency + health semantics).
//   - Navigation URL validation delegates to the engine's main pool, so the
//     SSRF policy is identical for direct and profile-backed sessions.
//   - Idle runtime shutdown: when the last page releases, a 5-minute timer
//     closes the browser; any new GetPage cancels it and relaunches lazily.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/browserprofile"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

const profileIdleShutdown = 5 * time.Minute

type profilePoolSource struct {
	engine   *Engine
	manager  *browserprofile.Manager
	name     string
	mu       sync.Mutex
	handle   browserprofile.RuntimeHandle
	pages    int
	idleStop chan struct{}
	pid      int
}

func (p *profilePoolSource) GetPage() (*rod.Page, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancelIdleShutdownLocked()
	if p.handle == nil {
		profile, err := p.manager.Registry().Resolve(p.name)
		if err != nil {
			return nil, fmt.Errorf("resolve profile %q: %w", p.name, err)
		}
		switch profile.Network.Route {
		case "", "direct", "operator_route", "named_proxy", "tailscale_exit":
			// session-safe routes
		default:
			return nil, fmt.Errorf("profile %q route %q not available for agent sessions", p.name, profile.Network.Route)
		}
		h, err := browserprofile.Launch(context.Background(), profile)
		if err != nil {
			return nil, fmt.Errorf("launch profile %q: %w", p.name, err)
		}
		p.handle = h
		p.pid = h.RuntimePID()
	}
	page, err := p.handle.OpenPage(context.Background(), "about:blank")
	if err != nil {
		p.failClosedLocked()
		return nil, fmt.Errorf("open page in profile %q: %w", p.name, err)
	}
	p.pages++
	return page, nil
}

func (p *profilePoolSource) ReleasePage(pg *rod.Page) {
	if pg != nil {
		_ = pg.Close()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pages > 0 {
		p.pages--
	}
	if p.pages == 0 && p.handle != nil {
		p.startIdleShutdownLocked()
	}
}

// PageTargets enumerates live page targets in this profile's browser so the
// vision reconciler can see profile-backed sessions as alive (TargetSource).
func (p *profilePoolSource) PageTargets() []vision.PageTargetInfo {
	p.mu.Lock()
	h := p.handle
	p.mu.Unlock()
	rt, ok := h.(*browserprofile.Runtime)
	if !ok || rt == nil || rt.Browser == nil {
		return nil
	}
	res, err := proto.TargetGetTargets{}.Call(rt.Browser)
	if err != nil {
		return nil
	}
	out := make([]vision.PageTargetInfo, 0, len(res.TargetInfos))
	for _, t := range res.TargetInfos {
		if t.Type != "page" {
			continue
		}
		out = append(out, vision.PageTargetInfo{ID: string(t.TargetID), URL: t.URL})
	}
	return out
}

// CloseTarget force-closes a target by ID in this profile's browser
// (TargetSource; reserved for reconciler use).
func (p *profilePoolSource) CloseTarget(targetID string) error {
	p.mu.Lock()
	h := p.handle
	p.mu.Unlock()
	rt, ok := h.(*browserprofile.Runtime)
	if !ok || rt == nil || rt.Browser == nil {
		return fmt.Errorf("profile browser not running")
	}
	_, err := proto.TargetCloseTarget{TargetID: proto.TargetTargetID(targetID)}.Call(rt.Browser)
	return err
}

func (p *profilePoolSource) failClosedLocked() {
	if p.handle != nil {
		p.handle.Close()
		p.handle = nil
		p.pid = 0
	}
}

func (p *profilePoolSource) startIdleShutdownLocked() {
	if p.idleStop != nil {
		return
	}
	stop := make(chan struct{})
	p.idleStop = stop
	go func() {
		t := time.NewTimer(profileIdleShutdown)
		defer t.Stop()
		select {
		case <-stop:
		case <-t.C:
			p.mu.Lock()
			if p.pages == 0 && p.handle != nil && p.idleStop == stop {
				p.handle.Close()
				p.handle = nil
				p.pid = 0
			}
			p.idleStop = nil
			p.mu.Unlock()
		}
	}()
}

func (p *profilePoolSource) cancelIdleShutdownLocked() {
	if p.idleStop != nil {
		close(p.idleStop)
		p.idleStop = nil
	}
}

func (p *profilePoolSource) ValidateNavigationURL(rawURL string) error {
	return p.engine.vision.ValidateNavigationURL(rawURL)
}

func (p *profilePoolSource) IsBrowserAlive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.handle != nil
}

// MarkFailure tears the runtime down so the next GetPage relaunches fresh.
func (p *profilePoolSource) MarkFailure() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failClosedLocked()
}

func (p *profilePoolSource) Reset() {}

func (p *profilePoolSource) Screenshot(opts vision.ScreenshotOpts) (*vision.ScreenshotResult, error) {
	// One-shot screenshots keep the direct route (pooled, cached).
	return p.engine.vision.Screenshot(opts)
}

func (p *profilePoolSource) Stats() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{
		"profile":      p.name,
		"runtime_pid":  p.pid,
		"active_pages": p.pages,
		"alive":        p.handle != nil,
	}
}

func (p *profilePoolSource) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancelIdleShutdownLocked()
	p.failClosedLocked()
}

// profilePoolRegistry owns one adapter per profile name and installs the
// vision resolver on the engine.
type profilePoolRegistry struct {
	mu     sync.Mutex
	pools  map[string]*profilePoolSource
	engine *Engine
}

func newProfilePoolRegistry(engine *Engine) *profilePoolRegistry {
	return &profilePoolRegistry{engine: engine, pools: map[string]*profilePoolSource{}}
}

func (r *profilePoolRegistry) resolverFor(manager *browserprofile.Manager) vision.ProfilePoolResolver {
	return func(name string) (vision.PoolSource, error) {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("profile name required")
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if _, err := manager.Registry().Resolve(name); err != nil {
			return nil, err // unknown profile fails fast with the registry's error
		}
		if p, ok := r.pools[name]; ok {
			return p, nil
		}
		p := &profilePoolSource{engine: r.engine, manager: manager, name: name}
		r.pools[name] = p
		return p, nil
	}
}

func (r *profilePoolRegistry) CloseAll() {
	r.mu.Lock()
	pools := make([]*profilePoolSource, 0, len(r.pools))
	for _, p := range r.pools {
		pools = append(pools, p)
	}
	r.mu.Unlock()
	for _, p := range pools {
		p.Close()
	}
}
