// Package proxypool is the shared egress-proxy pool (#339, part of the #88
// IP-rotation epic): a health-tracked set of proxy endpoints with rotation
// policies that the session layer consumes for per-identity proxy bindings.
// The captcha subsystem's IPPool semantics (health, eviction, cooldown) are
// generalized here so browser sessions and captcha solves can share one pool.
package proxypool

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Rotation policies.
const (
	RotationRoundRobin = "round_robin" // rotate through healthy endpoints
	RotationLeastUsed  = "least_used"  // fewest assignments wins (tie: round robin)
	RotationSticky     = "sticky"      // same caller key keeps the same endpoint
)

// FailureThreshold consecutive failures before an endpoint is evicted.
const FailureThreshold = 3

// EvictionCooldown how long an evicted endpoint stays out of rotation.
const EvictionCooldown = 5 * time.Minute

// Endpoint is one proxy egress.
type Endpoint struct {
	Server string `json:"server"` // "socks5://host:port" or "http://host:port"
	Label  string `json:"label,omitempty"`
	Region string `json:"region,omitempty"` // geo tag (#341 coherence validator)
}

// Health is the observability projection of one endpoint (#341).
type Health struct {
	Server       string        `json:"server"`
	Label        string        `json:"label,omitempty"`
	Region       string        `json:"region,omitempty"`
	Alive        bool          `json:"alive"`
	Failures     int           `json:"consecutive_failures"`
	Successes    int           `json:"successes"`
	Assignments  int           `json:"assignments"`
	LastLatency  time.Duration `json:"last_latency_ms"`
	LastFailure  time.Time     `json:"last_failure,omitempty"`
	EvictedUntil time.Time     `json:"evicted_until,omitempty"`
}

type state struct {
	failures   int
	successes  int
	assigned   int
	latency    time.Duration
	lastFail   time.Time
	evictUntil time.Time
}

// Pool is a concurrency-safe proxy endpoint pool.
type Pool struct {
	mu       sync.Mutex
	eps      []Endpoint
	byLabel  map[string]int
	byServer map[string]int
	health   map[string]*state
	rotation string
	rr       int
	sticky   map[string]string
	// authorizedTargets is the #341 guardrail allowlist: when non-empty,
	// proxy rotation applies only to session targets whose origin matches a
	// prefix. Empty = allow-all (historic behavior).
	authorizedTargets []string
	// coherenceMode: "warn" (default) logs/surfaces locale-vs-geo mismatches;
	// "block" makes OpenWithIdentity refuse an incoherent identity+proxy pair.
	coherenceMode string
	// defaultScope (#340): rotation scope applied to identities without an
	// explicit binding — "", "per_session", "per_identity", "per_request".
	// Empty = no automatic rotation (historict direct-egress behavior).
	defaultScope string
}

// New validates and constructs a pool. Empty endpoints are rejected; duplicate
// servers are collapsed.
func New(endpoints []Endpoint, rotation string) (*Pool, error) {
	return NewWithPolicy(endpoints, rotation, nil, "")
}

// NewWithPolicy constructs a pool with the #341 guardrail allowlist and
// coherence mode. authorizedTargets empty = allow-all; coherenceMode "" or
// "warn" = surface mismatches, "block" = refuse them.
func NewWithPolicy(endpoints []Endpoint, rotation string, authorizedTargets []string, coherenceMode string) (*Pool, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("proxy pool requires at least one endpoint")
	}
	switch rotation {
	case "", RotationRoundRobin:
		rotation = RotationRoundRobin
	case RotationLeastUsed, RotationSticky:
	default:
		return nil, fmt.Errorf("unknown rotation policy %q", rotation)
	}
	switch coherenceMode {
	case "", "warn":
		coherenceMode = "warn"
	case "block":
	default:
		return nil, fmt.Errorf("unknown coherence mode %q", coherenceMode)
	}
	p := &Pool{
		byLabel:           map[string]int{},
		byServer:          map[string]int{},
		health:            map[string]*state{},
		rotation:          rotation,
		sticky:            map[string]string{},
		authorizedTargets: authorizedTargets,
		coherenceMode:     coherenceMode,
	}
	for _, ep := range endpoints {
		ep.Server = strings.TrimSpace(ep.Server)
		if ep.Server == "" {
			return nil, fmt.Errorf("proxy endpoint requires a server")
		}
		if _, dup := p.byServer[ep.Server]; dup {
			continue
		}
		p.byServer[ep.Server] = len(p.eps)
		if ep.Label != "" {
			p.byLabel[ep.Label] = len(p.eps)
		}
		p.eps = append(p.eps, ep)
		p.health[ep.Server] = &state{}
	}
	if len(p.eps) == 0 {
		return nil, fmt.Errorf("proxy pool has no usable endpoints")
	}
	return p, nil
}

// Resolve maps an identity proxy binding to an endpoint: exact label, exact
// server, or a raw proxy URL (synthesized as an ad-hoc endpoint, not pooled).
// ok=false when nothing matches.
func (p *Pool) Resolve(binding string) (Endpoint, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	binding = strings.TrimSpace(binding)
	if i, ok := p.byLabel[binding]; ok {
		return p.eps[i], true
	}
	if i, ok := p.byServer[binding]; ok {
		return p.eps[i], true
	}
	if strings.Contains(binding, "://") {
		return Endpoint{Server: binding, Label: "ad-hoc"}, true
	}
	return Endpoint{}, false
}

// Assign picks an endpoint per the rotation policy. Caller key (session/
// identity id) makes sticky rotation deterministic. Dead (evicted) endpoints
// are skipped; when every endpoint is evicted the pool fails OPEN with the
// least-failed endpoint rather than refusing to open a session.
func (p *Pool) Assign(key string) (Endpoint, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.eps) == 0 {
		return Endpoint{}, fmt.Errorf("empty proxy pool")
	}
	if p.rotation == RotationSticky && key != "" {
		if srv, ok := p.sticky[key]; ok {
			if i, ok := p.byServer[srv]; ok {
				p.health[srv].assigned++
				return p.eps[i], nil
			}
		}
	}
	now := time.Now()
	// Prefer non-evicted endpoints.
	candidates := make([]int, 0, len(p.eps))
	for i := range p.eps {
		if now.Before(p.health[p.eps[i].Server].evictUntil) {
			continue
		}
		candidates = append(candidates, i)
	}
	failOpen := len(candidates) == 0
	if failOpen {
		for i := range p.eps {
			candidates = append(candidates, i)
		}
	}
	var chosen int
	switch p.rotation {
	case RotationLeastUsed:
		best := -1
		for _, i := range candidates {
			h := p.health[p.eps[i].Server]
			if best == -1 || h.assigned < p.health[p.eps[best].Server].assigned ||
				(h.assigned == p.health[p.eps[best].Server].assigned && i < best) {
				best = i
			}
		}
		chosen = best
	default: // round robin
		// Start from the current pointer and take the first candidate.
		for n := 0; n < len(candidates); n++ {
			cand := candidates[(p.rr+n)%len(candidates)]
			chosen = cand
			p.rr = (cand + 1) % len(p.eps)
			break
		}
	}
	ep := p.eps[chosen]
	p.health[ep.Server].assigned++
	if p.rotation == RotationSticky && key != "" {
		p.sticky[key] = ep.Server
	}
	return ep, nil
}

// MarkResult records an endpoint outcome: success resets the failure streak;
// FailureThreshold consecutive failures evict the endpoint for the cooldown.
func (p *Pool) MarkResult(server string, ok bool, latency time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, okk := p.health[server]
	if !okk {
		return
	}
	if ok {
		st.failures = 0
		st.successes++
		st.latency = latency
		st.evictUntil = time.Time{}
		return
	}
	st.failures++
	st.lastFail = time.Now()
	if st.failures >= FailureThreshold {
		st.evictUntil = time.Now().Add(EvictionCooldown)
	}
}

// HealthSnapshot returns per-endpoint observability (#341 proxy-pool health
// endpoint).
func (p *Pool) HealthSnapshot() []Health {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Health, 0, len(p.eps))
	now := time.Now()
	for _, ep := range p.eps {
		st := p.health[ep.Server]
		out = append(out, Health{
			Server:       ep.Server,
			Label:        ep.Label,
			Region:       ep.Region,
			Alive:        !now.Before(st.evictUntil),
			Failures:     st.failures,
			Successes:    st.successes,
			Assignments:  st.assigned,
			LastLatency:  st.latency,
			LastFailure:  st.lastFail,
			EvictedUntil: st.evictUntil,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Server < out[j].Server })
	return out
}

// Endpoints returns the configured endpoints (config surface / diagnostics).
func (p *Pool) Endpoints() []Endpoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Endpoint, len(p.eps))
	copy(out, p.eps)
	return out
}

// Rotation reports the active policy.
func (p *Pool) Rotation() string { return p.rotation }

// CoherenceMode reports the locale/TZ-vs-geo policy ("warn" or "block").
func (p *Pool) CoherenceMode() string { return p.coherenceMode }

// SetDefaultScope sets the rotation scope applied to identities without an
// explicit binding (#340). Empty disables automatic rotation.
func (p *Pool) SetDefaultScope(scope string) {
	switch scope {
	case "", "per_session", "per_identity", "per_request":
		p.mu.Lock()
		p.defaultScope = scope
		p.mu.Unlock()
	}
}

// DefaultScope reports the configured automatic-rotation scope.
func (p *Pool) DefaultScope() string { return p.defaultScope }

// AssignSticky returns the endpoint permanently bound to key, creating the
// binding on first use via the pool rotation strategy (skipping evicted
// endpoints). Unlike Assign under a non-sticky policy, the binding persists
// for the key's lifetime — this is the per-identity sticky rotation primitive
// (#340). Fails open to the least-failed endpoint when all are evicted.
func (p *Pool) AssignSticky(key string) (Endpoint, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.eps) == 0 {
		return Endpoint{}, false
	}
	now := time.Now()
	// Already bound and still alive? Honor the binding.
	if srv, ok := p.sticky[key]; ok {
		if i, ok := p.byServer[srv]; ok && !now.Before(p.health[srv].evictUntil) {
			return p.eps[i], true
		}
	}
	// First use (or the sticky target was evicted): pick a non-evicted
	// endpoint via the pool rotation strategy, then bind it to the key.
	candidates := make([]int, 0, len(p.eps))
	for i := range p.eps {
		if now.Before(p.health[p.eps[i].Server].evictUntil) {
			continue
		}
		candidates = append(candidates, i)
	}
	if len(candidates) == 0 { // fail open: least-failed across all endpoints
		for i := range p.eps {
			candidates = append(candidates, i)
		}
	}
	var chosen int
	if p.rotation == RotationLeastUsed {
		best := -1
		for _, i := range candidates {
			h := p.health[p.eps[i].Server]
			if best == -1 || h.assigned < p.health[p.eps[best].Server].assigned ||
				(h.assigned == p.health[p.eps[best].Server].assigned && i < best) {
				best = i
			}
		}
		chosen = best
	} else {
		for n := 0; n < len(candidates); n++ {
			cand := candidates[(p.rr+n)%len(candidates)]
			chosen = cand
			p.rr = (cand + 1) % len(p.eps)
			break
		}
	}
	ep := p.eps[chosen]
	p.sticky[key] = ep.Server
	p.health[ep.Server].assigned++
	return ep, true
}

// TargetAuthorized reports whether proxy rotation should apply to a session
// target at the given URL (#341 guardrail). An empty allowlist authorizes
// everything; otherwise the target URL must prefix-match an allowlist entry
// (the same matcher semantics as StealthOptions.AppliesTo, #87).
func (p *Pool) TargetAuthorized(url string) bool {
	p.mu.Lock()
	targets := p.authorizedTargets
	p.mu.Unlock()
	if len(targets) == 0 {
		return true
	}
	for _, t := range targets {
		if t != "" && strings.HasPrefix(url, strings.TrimSuffix(t, "/")) {
			return true
		}
	}
	return false
}
