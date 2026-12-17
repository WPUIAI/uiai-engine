package vision

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/WPUIAI/uiai-engine/internal/secrettext"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/events"
	"github.com/WPUIAI/uiai-engine/internal/evidencepwa"
	"github.com/WPUIAI/uiai-engine/internal/focusapacket"
	"github.com/WPUIAI/uiai-engine/internal/identity"
	"github.com/WPUIAI/uiai-engine/internal/proxypool"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// MaxSessions is the maximum number of concurrent browser sessions.
// Each session holds a Chrome page (~50-100MB).
const MaxSessions = 4

// SessionTTL is how long an idle session stays alive before auto-cleanup.
const SessionTTL = 10 * time.Minute

const (
	sessionOpenAttempts = 2
	elementRetryBudget  = 5 * time.Second
	elementRetryStep    = 175 * time.Millisecond
)

// Session is a persistent browser page with identity.
// Unlike the transactional pool (navigate → snap → forget), a session keeps
// the page alive between calls — enabling instant re-screenshots, scrolling,
// clicking, CSS injection, and JS evaluation without re-navigating.
// FocusaScope is opaque evidence-binding metadata carried by one browser session.
// It is never used to authorize browser actions; complete bindings are preserved so
// the evidence delivery owner can validate the capture later.
type FocusaScope struct {
	WorkpointID   string                           `json:"workpoint_id,omitempty"`
	WorkpointRef  string                           `json:"workpoint_ref,omitempty"`
	ContinuityID  string                           `json:"continuity_id,omitempty"`
	ContinuityRef string                           `json:"continuity_ref,omitempty"`
	ProjectRoot   string                           `json:"project_root,omitempty"`
	WorkstreamKey string                           `json:"workstream_key,omitempty"`
	EvidenceRef   string                           `json:"evidence_ref,omitempty"`
	ProjectRef    string                           `json:"project_ref,omitempty"`
	WorkstreamRef string                           `json:"workstream_ref,omitempty"`
	WorksetRef    string                           `json:"workset_ref,omitempty"`
	CallGraphRef  string                           `json:"callgraph_ref,omitempty"`
	WorkItemRef   string                           `json:"work_item_ref,omitempty"`
	WorkItems     []evidencepwa.WorkItemProjection `json:"work_items,omitempty"`
}

func (s *FocusaScope) DerivedWorkstreamKey() string {
	if s == nil {
		return ""
	}
	if s.WorkstreamKey != "" {
		return s.WorkstreamKey
	}
	if s.ProjectRoot != "" && s.ContinuityID != "" {
		root := s.ProjectRoot
		for len(root) > 1 && root[len(root)-1] == '/' {
			root = root[:len(root)-1]
		}
		return root + "::" + s.ContinuityID
	}
	return ""
}

func (s *FocusaScope) ValidWorkstreamKey() bool {
	if s == nil {
		return true
	}
	derived := s.DerivedWorkstreamKey()
	if s.WorkstreamKey != "" && derived != s.WorkstreamKey {
		return false
	}
	if s.WorkstreamKey != "" && s.WorkstreamKey != derived {
		return false
	}
	return true
}

// Spec104ScopeRef is the typed scope key for UIAI Engine (Spec 104 §6.1, §7.2).
// Kind "project" => ID is project_root; Kind "host" => ID is host identifier.
type ScopeKind string

const (
	ScopeKindProject ScopeKind = "project"
	ScopeKindHost    ScopeKind = "host"
)

type ScopeRef struct {
	Kind ScopeKind `json:"kind"`
	ID   string    `json:"id"`
}

func (s ScopeRef) String() string { return string(s.Kind) + ":" + s.ID }
func DefaultHostScope() ScopeRef  { return ScopeRef{Kind: ScopeKindHost, ID: "loopback"} }

type Session struct {
	ID            string       `json:"id"`
	ActorRef      string       `json:"actor_ref,omitempty"`
	URL           string       `json:"url"`
	Title         string       `json:"title"`
	Width         int          `json:"width"`
	Height        int          `json:"height"`
	CreatedAt     time.Time    `json:"created_at"`
	LastUsed      time.Time    `json:"last_used"`
	NavCount      int          `json:"nav_count"`
	SnapCount     int          `json:"snap_count"`
	ReadCount     int          `json:"read_count"`
	SnapshotCount int          `json:"snapshot_count"`
	Scope         ScopeRef     `json:"scope"`
	FocusaScope   *FocusaScope `json:"focusa_scope,omitempty"`
	// Lease is set for externally-registered pages (#335): the attribution
	// (actor/owner/origin/purpose/expiry) under which the page entered the
	// store. Nil for pool-opened sessions.
	Lease *ExternalLease `json:"lease,omitempty"`
	// Identity is the first-class browser identity this session presents
	// (#338): UA/locale/timezone/hardware/proxy bindings. Nil = engine
	// defaults.
	Identity *identity.Identity `json:"identity,omitempty"`

	external          bool // #335: registered via RegisterExternalPage; close destroys the page
	page              *rod.Page
	pool              PoolSource
	idleTTL           time.Duration
	mu                sync.Mutex
	refs              map[string]SnapshotRef   // @ref → CSS selector, populated by Snapshot()
	webMCPRefs        map[string]webMCPBinding // single-use refs for the last native discovery
	webMCPPrincipal   [32]byte                 // immutable caller binding for HTTP WebMCP access
	boundSecrets      *boundSecrets            // #81 injected values never surfaced verbatim
	diagnostics       *diagnosticsRecorder
	diagnosticsCancel func()
	// intercept is the #330 per-session network toolkit (route rules, guard,
	// journal/replay, prober). Nil until EnableInterception is first called.
	intercept     *interceptController
	authChallenge *AuthChallenge
	pacer         *sessionPacer
	screencast    *screencastHub
	// #301 popups/tabs: targets this session's pages opened, tracked so the
	// agent can list, switch, and close them without ever attaching to a
	// foreign session's targets.
	popups           []PopupTarget
	originalTargetID string
	// #301 downloads: governed per-session download directory and the
	// bounded download event ring.
	downloadsDir   string
	downloadEvents []DownloadEvent
}

// SessionManager manages persistent browser sessions.
// Spec 104: authority-bearing singleton eliminated — sessions are indexed by (scope, id) and MaxSessions is enforced per-scope with a global cap.
type SessionManager struct {
	mu       sync.RWMutex
	sessions map[string]*Session // id → Session (Scope inside)
	pool     PoolSource
	// extraSources are additional browser target sources (e.g. captcha
	// proxied browsers, #335) the reconciler diffs alongside the pool.
	extraSources []TargetSource
	// #339: shared egress proxy pool for per-identity proxy bindings, plus
	// the cached per-endpoint browser-context sources built on it.
	proxies        *proxypool.Pool
	proxiedSources map[string]*proxiedSource // endpoint server → source
	// #340: last egress endpoint assigned per identity, for typed rotation
	// envelope change detection (guarded by mu).
	identityEgress    map[string]proxypool.Endpoint
	reconciler        *Reconciler
	idleSweepRunning  bool                     // guarded by mu
	idleSweepStop     chan struct{}            // guarded by mu
	idleSweepDone     chan struct{}            // guarded by mu
	idleSweepDisabled bool                     // guarded by mu
	targetTransitions sync.RWMutex             // prevents orphan checks during target admission or release
	closedReceipts    [256]SessionCloseReceipt // bounded to the most recent closes
	closedReceiptNext int
	// #303: lifetime and caps are operator config, not compile-time destiny;
	// defaults preserve the historic contract (MaxSessions, globalMaxSessions,
	// SessionTTL).
	limits SessionLimits
}

const globalMaxSessions = 16 // default hard global cap across all scopes

// SessionLimits carries the operator-configurable session policy (#303).
type SessionLimits struct {
	IdleTTL     time.Duration
	MaxPerScope int
	MaxGlobal   int
	// DownloadsRoot is the governed root for session download directories;
	// empty falls back to the OS temp dir under uiai-session-downloads.
	DownloadsRoot string
}

func (l SessionLimits) normalized() SessionLimits {
	out := l
	if out.IdleTTL <= 0 {
		out.IdleTTL = SessionTTL
	}
	if out.MaxPerScope <= 0 {
		out.MaxPerScope = MaxSessions
	}
	if out.MaxGlobal <= 0 {
		out.MaxGlobal = globalMaxSessions
	}
	return out
}

// Limits reports the effective session policy for health and API surfaces.
func (sm *SessionManager) Limits() SessionLimits { return sm.limits }

// NewSessionManagerWithPoolsOptions creates a manager with operator-set
// session limits; zero values keep the defaults.
func NewSessionManagerWithPoolsOptions(pool PoolSource, limits SessionLimits) *SessionManager {
	return &SessionManager{
		sessions: make(map[string]*Session),
		pool:     pool,
		limits:   limits.normalized(),
	}
}

func (sm *SessionManager) countForScopeLocked(scope ScopeRef) int {
	n := 0
	for _, s := range sm.sessions {
		if s.Scope == scope {
			n++
		}
	}
	return n
}

// NewSessionManager creates a session manager backed by a single vision pool.
func NewSessionManager(pool *Pool) *SessionManager {
	return NewSessionManagerWithPoolsOptions(pool, SessionLimits{})
}

// NewSessionManagerWithPools creates a session manager backed by a slice of independent pools.
// Pages are sourced from the pool whose GetPage() returns a page; this requires each
// Pool's *rod.Page to be tracked alongside the Session by extending PoolSource (already
// done via the implementation methods).
func NewSessionManagerWithPools(pool PoolSource) *SessionManager {
	return NewSessionManagerWithPoolsOptions(pool, SessionLimits{})
}

// WrapPage creates a Session from a raw rod.Page, without a pool or manager.
//
// Deprecated (#335): this is the ungoverned path — the session exists outside
// the store's lease, reconciler, and telemetry. Production code should use
// SessionManager.RegisterExternalPage, which wraps the same way and registers
// the lease. WrapPage remains for tests and for callers that deliberately
// want a detached session.
func WrapPage(page *rod.Page, url string, width, height int) *Session {
	now := time.Now()
	title := safePageTitle(page)
	sess := &Session{
		ID:           generateID(),
		URL:          url,
		Title:        title,
		Width:        width,
		Height:       height,
		CreatedAt:    now,
		LastUsed:     now,
		page:         page,
		refs:         make(map[string]SnapshotRef),
		boundSecrets: newBoundSecrets(),
		diagnostics:  newDiagnosticsRecorder(),
	}
	sess.initDiagnostics()
	return sess
}

// generateID creates a short unique session ID.
func generateID() string {
	b := make([]byte, 6)
	if _, err := cryptorand.Read(b); err != nil {
		return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%06x", time.Now().UnixNano()))[:6])
	}
	s := base64.RawURLEncoding.EncodeToString(b)
	if len(s) > 8 {
		s = s[:8]
	}
	return s
}

func (s *Session) SetActorRef(actorRef string) {
	actorRef = strings.TrimSpace(actorRef)
	if len(actorRef) > 160 {
		actorRef = actorRef[:160]
	}
	s.ActorRef = actorRef
}

func (s *Session) SetFocusaScope(scope *FocusaScope) {
	if scope == nil || (scope.WorkpointID == "" && scope.ContinuityID == "" && scope.ProjectRoot == "" && scope.WorkstreamKey == "" && scope.EvidenceRef == "" && scope.ProjectRef == "" && scope.WorkstreamRef == "" && scope.WorksetRef == "" && scope.CallGraphRef == "" && scope.WorkItemRef == "" && len(scope.WorkItems) == 0) {
		s.FocusaScope = nil
		return
	}
	if scope.WorkstreamKey == "" && scope.ProjectRoot != "" && scope.ContinuityID != "" {
		scope.WorkstreamKey = scope.DerivedWorkstreamKey()
	}
	s.FocusaScope = scope
}

func (s *Session) WorkstreamKey() string {
	if s.FocusaScope == nil {
		return ""
	}
	return s.FocusaScope.DerivedWorkstreamKey()
}

// Open creates a new session with the default host scope (backwards compat).
// New code should use OpenScoped with an explicit ScopeRef per Spec 104 §6.1.
func (sm *SessionManager) Open(url string, width, height int) (*Session, *SnapResult, error) {
	return sm.OpenScoped(url, width, height, DefaultHostScope())
}

// OpenWithIdentity opens a session presenting a first-class identity (#338):
// after the standard open sequence, the identity's UA/client hints, locale,
// timezone, and hardware spec are applied to the page (see ApplyIdentity).
// The initial navigation already completed under engine defaults; every
// subsequent navigation and the live document both present the identity.
func (sm *SessionManager) OpenWithIdentity(url string, width, height int, scope ScopeRef, id *identity.Identity) (*Session, *SnapResult, error) {
	if id == nil {
		return sm.OpenScoped(url, width, height, scope)
	}
	// #339/#340: egress selection. A proxy binding is a manual pin; otherwise
	// the rotation scope (identity field, else pool default) picks an endpoint
	// via the pool. Without a pool the session uses the native pool (direct).
	var source PoolSource = sm.pool
	var ep proxypool.Endpoint
	rotationPolicy := "direct"
	if strings.TrimSpace(id.ProxyBinding) != "" && sm.proxies == nil {
		return nil, nil, fmt.Errorf("identity %q binds proxy %q but no proxy pool is configured", id.ID, strings.TrimSpace(id.ProxyBinding))
	}
	if sm.proxies != nil {
		// #341 guardrail: rotation applies only to authorized targets. An
		// unauthorized target egresses directly (no proxy) and is audited.
		if !sm.proxies.TargetAuthorized(url) {
			events.Emit("proxy.rotation_denied",
				map[string]any{"identity": id.ID},
				[]string{"session", "proxy"},
				map[string]any{"identity": id.ID, "binding": strings.TrimSpace(id.ProxyBinding), "url": url, "reason": "target origin not in authorized_targets"})
			log.Printf("[session] proxy skipped for %s (not an authorized target)", focusapacket.SanitizeURL(url))
		} else {
			resolved, policy, ok, rerr := sm.resolveEgress(id, url)
			if rerr != nil {
				return nil, nil, rerr
			}
			rotationPolicy = policy
			if ok {
				// #341 coherence: locale/TZ vs proxy egress geo.
				if warns := proxypool.CheckCoherence(id.Locale, id.Timezone, resolved.Region); len(warns) > 0 {
					if sm.proxies.CoherenceMode() == "block" {
						return nil, nil, fmt.Errorf("identity %q is incoherent with proxy %s: %s", id.ID, resolved.Server, warns[0].Message)
					}
					msgs := make([]string, 0, len(warns))
					for _, w := range warns {
						msgs = append(msgs, w.Message)
						log.Printf("[session] coherence warning (%s): %s", id.ID, w.Message)
					}
					events.Emit("proxy.coherence_warning",
						map[string]any{"identity": id.ID, "proxy": resolved.Server},
						[]string{"session", "proxy"},
						map[string]any{"identity": id.ID, "proxy": resolved.Server, "region": resolved.Region, "warnings": msgs})
				}
				ep = resolved
				src, err := sm.proxiedSourceFor(ep)
				if err != nil {
					return nil, nil, err
				}
				source = src
			}
		}
	}
	sess, snap, err := sm.openOnceWithSource(source, url, width, height, scope)
	if err != nil {
		if ep.Server != "" {
			sm.proxies.MarkResult(ep.Server, false, 0)
		}
		return nil, nil, err
	}
	if err := ApplyIdentity(sess.page, id, sm.baseStealth()); err != nil {
		sm.Close(sess.ID)
		return nil, nil, fmt.Errorf("apply identity %q: %w", id.ID, err)
	}
	// Persisted cookies/storage (#338): non-fatal — a missing jar must not
	// brick the session, the fingerprint still applies.
	if err := LoadIdentityState(sess, id); err != nil {
		log.Printf("[session] %s identity state: %v", sess.ID, err)
	}
	sess.Identity = id
	if ep.Server != "" {
		sm.proxies.MarkResult(ep.Server, true, 0)
		// #340 typed rotation envelope: the agent is told the session's egress
		// (and whether the identity's endpoint flipped), so a mid-session IP
		// change can trigger re-auth without lost ops (cursor-resumable stream).
		sm.mu.Lock()
		if sm.identityEgress == nil {
			sm.identityEgress = map[string]proxypool.Endpoint{}
		}
		prev, hadPrev := sm.identityEgress[id.ID]
		rotated := hadPrev && prev.Server != ep.Server
		sm.identityEgress[id.ID] = ep
		sm.mu.Unlock()
		prevServer := ""
		if hadPrev {
			prevServer = prev.Server
		}
		events.Emit("proxy.rotated",
			map[string]any{"session": sess.ID, "identity": id.ID},
			[]string{"session", "proxy"},
			map[string]any{
				"session_id":      sess.ID,
				"identity":        id.ID,
				"server":          ep.Server,
				"label":           ep.Label,
				"region":          ep.Region,
				"policy":          rotationPolicy,
				"rotated":         rotated,
				"previous_server": prevServer,
			})
		log.Printf("[session] %s presenting identity %s (seed=%d preset=%s proxy=%s policy=%s rotated=%v)", sess.ID, id.ID, id.Seed, id.FingerprintPreset, ep.Server, rotationPolicy, rotated)
	} else {
		log.Printf("[session] %s presenting identity %s (seed=%d preset=%s)", sess.ID, id.ID, id.Seed, id.FingerprintPreset)
	}
	return sess, snap, nil
}

// resolveEgress picks the egress endpoint for an identity under the active
// rotation scope (#340): a non-empty binding is a manual pin; otherwise the
// identity's ProxyRotation (else the pool default scope) decides. Returns the
// endpoint, the effective policy label, whether an endpoint was resolved, and
// any hard error.
func (sm *SessionManager) resolveEgress(id *identity.Identity, url string) (proxypool.Endpoint, string, bool, error) {
	if binding := strings.TrimSpace(id.ProxyBinding); binding != "" {
		resolved, ok := sm.proxies.Resolve(binding)
		if !ok {
			return proxypool.Endpoint{}, "manual", false, fmt.Errorf("identity %q proxy binding %q does not resolve (expected label, server, or proxy URL)", id.ID, binding)
		}
		return resolved, "manual", true, nil
	}
	scope := strings.TrimSpace(id.ProxyRotation)
	if scope == "" {
		scope = sm.proxies.DefaultScope()
	}
	if scope == "" {
		return proxypool.Endpoint{}, "direct", false, nil // no rotation configured
	}
	switch scope {
	case "per_identity":
		ep, ok := sm.proxies.AssignSticky("identity:" + id.ID)
		return ep, scope, ok, nil
	case "per_session", "per_request":
		// A session binds to one browser context, so per-request rotation
		// degrades to per-open assignment; both rotate across sessions.
		ep, err := sm.proxies.Assign("")
		if err != nil {
			return proxypool.Endpoint{}, scope, false, err
		}
		return ep, scope, true, nil
	default:
		return proxypool.Endpoint{}, scope, false, fmt.Errorf("unknown rotation scope %q", scope)
	}
}

// SetProxyPool attaches the shared egress proxy pool (#339) consumed by
// per-identity proxy bindings.
func (sm *SessionManager) SetProxyPool(pp *proxypool.Pool) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	sm.proxies = pp
	sm.mu.Unlock()
}

// ProxyPool reports the attached pool (nil when unconfigured).
func (sm *SessionManager) ProxyPool() *proxypool.Pool {
	if sm == nil {
		return nil
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.proxies
}

// proxiedSourceFor returns the cached browser-context source for an endpoint,
// creating it once per server. Concurrent creators collapse to the first.
func (sm *SessionManager) proxiedSourceFor(ep proxypool.Endpoint) (*proxiedSource, error) {
	sm.mu.RLock()
	if src, ok := sm.proxiedSources[ep.Server]; ok {
		sm.mu.RUnlock()
		return src, nil
	}
	sm.mu.RUnlock()
	src, err := newProxiedSource(sm.pool, ep)
	if err != nil {
		return nil, err
	}
	sm.mu.Lock()
	if existing, ok := sm.proxiedSources[ep.Server]; ok {
		sm.mu.Unlock()
		src.Close() // lost the race: keep the first source
		return existing, nil
	}
	if sm.proxiedSources == nil {
		sm.proxiedSources = map[string]*proxiedSource{}
	}
	sm.proxiedSources[ep.Server] = src
	sm.mu.Unlock()
	return src, nil
}

// baseStealth returns the pool's configured stealth options, when the pool
// exposes them, so identity application can layer on top instead of replacing.
func (sm *SessionManager) baseStealth() StealthOptions {
	if sm == nil || sm.pool == nil {
		return StealthOptions{}
	}
	if ts, ok := sm.pool.(interface{ StealthConfig() StealthOptions }); ok {
		return ts.StealthConfig()
	}
	return StealthOptions{}
}

// OpenScoped creates a session under an explicit typed scope (Spec 104 §7.2).
// MaxSessions is enforced per-scope (4) plus a global cap (16); pool-full errors include scope.
func (sm *SessionManager) OpenScoped(url string, width, height int, scope ScopeRef) (*Session, *SnapResult, error) {
	if err := sm.pool.ValidateNavigationURL(url); err != nil {
		return nil, nil, err
	}

	sm.mu.Lock()
	perScope := sm.countForScopeLocked(scope)
	if perScope >= sm.limits.MaxPerScope {
		sm.mu.Unlock()
		return nil, nil, fmt.Errorf("max sessions for scope %s reached (%d) — close one in that scope first (global %d/%d)", scope.String(), sm.limits.MaxPerScope, len(sm.sessions), sm.limits.MaxGlobal)
	}
	if len(sm.sessions) >= sm.limits.MaxGlobal {
		sm.mu.Unlock()
		return nil, nil, fmt.Errorf("global max sessions reached (%d) — close one first", sm.limits.MaxGlobal)
	}
	sm.mu.Unlock()

	if width <= 0 {
		width = 1280
	}
	if height <= 0 {
		height = 800
	}

	var lastErr error
	for attempt := 1; attempt <= sessionOpenAttempts; attempt++ {
		sess, snap, err := sm.openOnceScoped(url, width, height, scope)
		if err == nil {
			if attempt > 1 {
				log.Printf("[session] open recovered on attempt %d → %s", attempt, focusapacket.SanitizeURL(url))
			}
			return sess, snap, nil
		}
		lastErr = err
		if attempt < sessionOpenAttempts {
			time.Sleep(time.Duration(attempt) * 250 * time.Millisecond)
		}
	}
	return nil, nil, fmt.Errorf("session open failed after %d attempts: %w", sessionOpenAttempts, lastErr)
}

func (sm *SessionManager) openOnce(url string, width, height int) (*Session, *SnapResult, error) {
	return sm.openOnceScoped(url, width, height, DefaultHostScope())
}

// OpenAttached (#143) opens a session inside an operator-owned, already-
// running browser (CDP attach). The attached source supplies the page; the
// session registers into the same manager map, so every existing route
// (screenshot, snapshot, click, fill, diagnostics, FPV share) operates on it
// and the shared per-scope/global caps apply unchanged.
func (sm *SessionManager) OpenAttached(source PoolSource, url string, width, height int, scope ScopeRef) (*Session, *SnapResult, error) {
	if source == nil {
		return nil, nil, fmt.Errorf("attach source required")
	}
	if err := source.ValidateNavigationURL(url); err != nil {
		return nil, nil, err
	}

	sm.mu.Lock()
	if sm.countForScopeLocked(scope) >= sm.limits.MaxPerScope {
		sm.mu.Unlock()
		return nil, nil, fmt.Errorf("max sessions for scope %s reached (%d) — close one in that scope first (global %d/%d)", scope.String(), sm.limits.MaxPerScope, len(sm.sessions), sm.limits.MaxGlobal)
	}
	if len(sm.sessions) >= sm.limits.MaxGlobal {
		sm.mu.Unlock()
		return nil, nil, fmt.Errorf("global max sessions reached (%d) — close one first", sm.limits.MaxGlobal)
	}
	sm.mu.Unlock()

	if width <= 0 {
		width = 1280
	}
	if height <= 0 {
		height = 800
	}
	return sm.openOnceWithSource(source, url, width, height, scope)
}

func (sm *SessionManager) openOnceScoped(url string, width, height int, scope ScopeRef) (*Session, *SnapResult, error) {
	return sm.openOnceWithSource(sm.pool, url, width, height, scope)
}

// openOnceWithSource is the shared session-open sequence for any PoolSource
// — the native pool or an attached operator browser (#143). The source owns
// page acquisition and release; sessions keep full lifecycle (TTL, caps,
// diagnostics) regardless of origin.
func (sm *SessionManager) openOnceWithSource(source PoolSource, url string, width, height int, scope ScopeRef) (*Session, *SnapResult, error) {
	// Default the viewport like every other open path; without this an identity
	// session opened without explicit dimensions lands on 0x0 and its screenshot
	// evidence fails to assemble (zero-width/height).
	if width <= 0 {
		width = 1280
	}
	if height <= 0 {
		height = 800
	}
	// #335: keep the target-transition window SHORT — admit the target and
	// register the session under the lock, then navigate OUTSIDE it. The old
	// shape held the RLock across the whole navigation (up to 18s), so the
	// reconciler's non-blocking TryLock was starved indefinitely under
	// continuous load: no diff-and-heal pass could ever complete while opens
	// were running — exactly when leaks happen.
	sm.targetTransitions.RLock()
	// #352: a session holds its page for its whole lifetime, so acquire a session
	// lease the pool's stuck-operation watchdog will never reclaim (it is released
	// on Close). Operations keep using GetPage and remain watchdog-bounded.
	page, err := source.GetPageSession()
	if err != nil {
		sm.targetTransitions.RUnlock()
		return nil, nil, fmt.Errorf("failed to get page: %w", err)
	}

	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{Width: width, Height: height, DeviceScaleFactor: 1}); err != nil {
		source.ReleasePage(page)
		sm.targetTransitions.RUnlock()
		return nil, nil, fmt.Errorf("viewport failed: %w", err)
	}

	now := time.Now()
	sess := &Session{ID: generateID(), URL: url, Width: width, Height: height, CreatedAt: now, LastUsed: now, Scope: scope, page: page, pool: source, refs: make(map[string]SnapshotRef), boundSecrets: newBoundSecrets(), diagnostics: newDiagnosticsRecorder()}
	sess.initDiagnostics()
	sess.initPopupsListener()
	sess.initDownloads(sm.limits.DownloadsRoot)
	sess.initWebAuthnObserver()
	// Register BEFORE navigating: the session owns its target from this
	// point, so the reconciler never sees the pre-navigation target as an
	// orphan, and the transition lock is released without waiting on I/O.
	sm.mu.Lock()
	sm.sessions[sess.ID] = sess
	if !sm.idleSweepRunning && !sm.idleSweepDisabled {
		sm.idleSweepRunning = true
		sm.idleSweepStop = make(chan struct{})
		sm.idleSweepDone = make(chan struct{})
		go sm.sweepIdleSessions(sm.idleSweepStop, sm.idleSweepDone)
	}
	sm.mu.Unlock()
	sm.targetTransitions.RUnlock()

	if err := page.Timeout(18 * time.Second).Navigate(url); err != nil {
		if sess.diagnosticsCancel != nil {
			sess.diagnosticsCancel()
		}
		sm.Close(sess.ID)
		return nil, nil, fmt.Errorf("navigation failed: %w", err)
	}

	settleAfterNavigation(page, url)
	sess.Title = safePageTitle(page)
	sess.NavCount = 1
	// Apply the configured idle TTL only AFTER the open window (navigate +
	// settle) completes. Setting it at creation exposes the session to its idle
	// TTL mid-open: the post-navigation settle sleep alone can match a short
	// IdleTTL, and the sweep would expire the session before its first screenshot
	// (s.page == nil → "session closed"). Until now idleTimeout() falls back to
	// SessionTTL, so an actively-opening session is never idle-reaped.
	sess.idleTTL = sm.limits.IdleTTL

	snap, err := sess.Screenshot("jpeg", 80)
	if err != nil {
		sm.Close(sess.ID)
		return nil, nil, fmt.Errorf("initial screenshot failed: %w", err)
	}
	log.Printf("[session] opened %s → %s (%dx%d)", sess.ID, focusapacket.SanitizeURL(url), width, height)
	return sess, snap, nil
}

func retryElement(page *rod.Page, selector string) (*rod.Element, error) {
	// #301 iframes: frame-qualified selectors ("frame:<idx>::<sel>") resolve
	// inside same-origin iframe documents through the frame-aware lookup.
	if strings.HasPrefix(selector, "frame:") {
		return retryFrameElement(page, selector)
	}
	deadline := time.Now().Add(elementRetryBudget)
	var lastErr error
	for attempt := 1; ; attempt++ {
		el, err := page.Timeout(elementRetryStep).Element(selector)
		if err == nil {
			return el, nil
		}
		lastErr = err
		if time.Now().Add(elementRetryStep).After(deadline) {
			break
		}
		backoff := time.Duration(attempt) * 75 * time.Millisecond
		if backoff > 300*time.Millisecond {
			backoff = 300 * time.Millisecond
		}
		time.Sleep(backoff)
	}
	return nil, fmt.Errorf("element not found after %s: %s (%w)", elementRetryBudget.Round(time.Millisecond), selector, lastErr)
}

// settleAfterNavigation waits for the page's load event plus a short fixed
// settle. It deliberately does NOT use rod's WaitDOMStable: that helper
// polls DOMSnapshot.captureSnapshot every interval with LCS diffing, and on
// continuously-mutating pages (Docusaurus doc pages with docsearch/scroll
// mutations) the full polling budget wedges the renderer main thread —
// evaluate hangs forever and PageCaptureScreenshot fails with
// {-32603 Internal error } (#293, reproduced 3/3 standalone). The load event
// wait is a single CDP event evaluation and cannot busy-loop the renderer.
func settleAfterNavigation(page *rod.Page, url string) {
	if err := page.Timeout(8 * time.Second).WaitLoad(); err != nil {
		log.Printf("[vision] navigate %s: load event did not arrive within budget: %v", focusapacket.SanitizeURL(url), err)
	}
	// Fixed post-load settle for hydration ripples; bounded and poll-free.
	time.Sleep(250 * time.Millisecond)
}

// ErrPageCaptureFailed reports that navigation COMPLETED but the page target
// failed to render/capture (#293: degraded engine browsers fail CDP
// PageCaptureScreenshot with internal errors while the target still serves
// navigation; a failed capture must never be reported as if the navigation
// had no effect).
var ErrPageCaptureFailed = errors.New("page capture failed")

// captureFailureAfterNavigation wraps a post-navigation capture failure with
// the completed navigation, its sanitized URL, and the stage timing.
func captureFailureAfterNavigation(url string, start time.Time, err error) error {
	return fmt.Errorf("%w after %s: navigation to %s completed, but the page target failed to capture: %w",
		ErrPageCaptureFailed, time.Since(start).Round(time.Millisecond), focusapacket.SanitizeURL(url), err)
}

// captureAfterNavigation performs the post-navigation capture with the shared
// snapshot bound. On failure it strikes the pool's browser degradation
// counter (three strikes recycle the browser) and returns the typed
// #293 capture error. Caller must hold s.mu.
func (s *Session) captureAfterNavigation(url string, start time.Time) ([]byte, error) {
	ctx, cancel := context.WithTimeout(s.page.GetContext(), sessionSnapshotTimeout)
	defer cancel()
	data, err := s.page.Context(ctx).Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  proto.PageCaptureScreenshotFormatJpeg,
		Quality: gson(60),
	})
	if err != nil {
		s.pool.MarkFailure()
		return nil, captureFailureAfterNavigation(url, start, err)
	}
	return data, nil
}

func retryNavigate(page *rod.Page, url string) error {
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		err := page.Timeout(15 * time.Second).Navigate(url)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt < 2 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	return fmt.Errorf("navigation failed after 2 attempts: %w", lastErr)
}

// Get returns a session by ID (scope-agnostic, backwards compat).
func (sm *SessionManager) Get(id string) (*Session, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	s, ok := sm.sessions[id]
	return s, ok
}

// GetScoped returns a session only if scope matches (Spec 104 §7.2).
func (sm *SessionManager) GetScoped(id string, scope ScopeRef) (*Session, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	s, ok := sm.sessions[id]
	if !ok || s.Scope != scope {
		return nil, false
	}
	return s, true
}

// CountForScope returns live session count for a given scope.
// CountAll returns the total number of live sessions across scopes (#96 F2).
func (sm *SessionManager) CountAll() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return len(sm.sessions)
}

func (sm *SessionManager) CountForScope(scope ScopeRef) int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.countForScopeLocked(scope)
}

// Close destroys a session and returns its page to the pool.
// ErrSessionNotFound is returned when no live session matches the id.
var ErrSessionNotFound = fmt.Errorf("session not found")

func (sm *SessionManager) expireSession(id string) {
	// Recheck the lease under the same lock as activity/auth changes before detaching it.
	sm.closeSession(id, true, "idle_timeout")
}

func (sm *SessionManager) Close(id string) error {
	return sm.closeSession(id, false, "closed_by_request")
}

func (sm *SessionManager) closeSession(id string, idleOnly bool, reason string) error {
	sm.targetTransitions.RLock()
	defer sm.targetTransitions.RUnlock()
	sm.mu.RLock()
	sess, ok := sm.sessions[id]
	sm.mu.RUnlock()
	if !ok {
		return ErrSessionNotFound
	}

	// Never wait for a session action while holding the manager lock.
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sm.mu.Lock()
	if sm.sessions[id] != sess {
		sm.mu.Unlock()
		return ErrSessionNotFound
	}
	idleTTL := sess.idleTimeout()
	if idleOnly && sess.leaseExpired(time.Now()) {
		// #335: external leases with an absolute expiry lapse on schedule,
		// independent of idle activity.
		idleOnly = false
	} else if idleOnly && (sess.authChallenge != nil || time.Since(sess.LastUsed) < idleTTL) {
		sm.mu.Unlock()
		return nil
	}
	delete(sm.sessions, id)
	sm.closedReceipts[sm.closedReceiptNext] = SessionCloseReceipt{
		ID: id, Status: "closed", Reason: reason, Reaped: true, ReapedAt: time.Now().UTC(),
		Evidence: "removed_from_session_registry", RetryHint: "Open a new browser session and observe the page before continuing.",
	}
	sm.closedReceiptNext = (sm.closedReceiptNext + 1) % len(sm.closedReceipts)
	sm.mu.Unlock()
	if idleOnly {
		log.Printf("[session] %s expired after %s idle", id, idleTTL)
	} else if reason == "idle_timeout" && sess.leaseExpired(time.Now()) {
		log.Printf("[session] %s external lease expired (%s)", id, sess.Lease.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if sess.diagnosticsCancel != nil {
		sess.diagnosticsCancel()
		sess.diagnosticsCancel = nil
	}
	sess.stopInterceptLocked()

	sess.stopScreencastLocked()
	sess.clearDownloadsLocked()
	if sess.page != nil {
		if sess.external {
			// #335: externally-registered pages own their browser target —
			// destroy it outright rather than returning it to a pool it never
			// came from.
			_ = sess.page.Close()
		} else {
			sm.pool.ReleasePage(sess.page)
		}
		sess.page = nil
	}
	log.Printf("[session] closed %s (navs=%d, snaps=%d, age=%s)", id, sess.NavCount, sess.SnapCount, time.Since(sess.CreatedAt).Round(time.Second))
	return nil
}

// List returns all active sessions (includes Scope per-spec).
func (sm *SessionManager) List() []*Session {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make([]*Session, 0, len(sm.sessions))
	for _, s := range sm.sessions {
		out = append(out, s)
	}
	return out
}

// ListScoped returns sessions for a single typed scope.
func (sm *SessionManager) ListScoped(scope ScopeRef) []*Session {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := []*Session{}
	for _, s := range sm.sessions {
		if s.Scope == scope {
			out = append(out, s)
		}
	}
	return out
}

// CloseAll destroys all sessions.
func (sm *SessionManager) CloseAll() {
	sm.mu.Lock()
	ids := make([]string, 0, len(sm.sessions))
	for id := range sm.sessions {
		ids = append(ids, id)
	}
	sm.mu.Unlock()
	for _, id := range ids {
		sm.Close(id)
	}
}

// ═══════════════════════════════════════════════════════
// Session actions — all instant (no navigation)
// ═══════════════════════════════════════════════════════

// SnapResult is the response from any session action that returns an image.
type SnapResult struct {
	Screenshot string         `json:"screenshot"` // base64
	Width      int            `json:"width"`
	Height     int            `json:"height"`
	Format     string         `json:"format"`
	Size       int            `json:"size"`
	URL        string         `json:"url"`
	Title      string         `json:"title"`
	Duration   int64          `json:"duration_ms"`
	DOM        map[string]any `json:"dom,omitempty"`
}

// PageTargetID returns the CDP target id of the session's page, or "" when
// unknown this pass. Used by the Reconciler; never false-positives on busy.
func (s *Session) PageTargetID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return ""
	}
	return string(s.page.TargetID)
}

// HoldsPoolSlot reports whether this session currently occupies a live browser
// page (#360). Pool-opened and externally-registered sessions alike hold a page
// while alive; this is the "is it occupying a browser slot" signal operators
// need when diagnosing pool exhaustion (#352) and stale-session leaks.
func (s *Session) HoldsPoolSlot() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.page != nil
}

func (s *Session) touch() {
	s.LastUsed = time.Now()
	s.SnapCount++
}

func (s *Session) idleTimeout() time.Duration {
	if s.idleTTL > 0 {
		return s.idleTTL
	}
	return SessionTTL
}

// Screenshot takes an instant screenshot of the current page state.
// No navigation — just snap what's there.
func (s *Session) Screenshot(format string, quality int) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	f := proto.PageCaptureScreenshotFormatJpeg
	if format == "png" {
		f = proto.PageCaptureScreenshotFormatPng
	}
	if quality <= 0 {
		quality = 60
	}

	data, err := s.page.Timeout(12*time.Second).Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  f,
		Quality: gson(quality),
	})
	if err != nil {
		return nil, fmt.Errorf("screenshot failed: %w", err)
	}

	s.Title = safePageTitle(s.page)
	s.URL = safeEvalStr(s.page, `() => window.location.href`)
	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     string(f),
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// ScreenshotFull takes a full-page screenshot.
func (s *Session) ScreenshotFull(format string, quality int) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	f := proto.PageCaptureScreenshotFormatJpeg
	if format == "png" {
		f = proto.PageCaptureScreenshotFormatPng
	}
	if quality <= 0 {
		quality = 60
	}

	data, err := s.page.Screenshot(true, &proto.PageCaptureScreenshot{
		Format:  f,
		Quality: gson(quality),
	})
	if err != nil {
		return nil, fmt.Errorf("fullpage screenshot failed: %w", err)
	}

	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     -1, // full page, dynamic height
		Format:     string(f),
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// Scroll scrolls the page by deltaX, deltaY pixels.
func (s *Session) Scroll(deltaX, deltaY int) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	if s.pacer != nil {
		ctx, cancel := context.WithTimeout(s.page.GetContext(), sessionInputTimeout)
		defer cancel()
		if err := s.waitPaceLocked(ctx, "scroll"); err != nil {
			return nil, err
		}
	}
	scrollOnce := func(dx, dy int) {
		s.page.Eval(fmt.Sprintf(`() => { window.scrollBy(%d, %d); return JSON.stringify({x: window.scrollX, y: window.scrollY}); }`, dx, dy))
	}
	if s.pacer != nil && s.pacer.scrollHumanized() {
		// Eased incremental scrolling (#346 90c): humans do not teleport the
		// scrollbar. Bigger first steps, smaller later ones, jittered pauses.
		absDy := deltaY
		if absDy < 0 {
			absDy = -absDy
		}
		steps := 1
		if absDy > 200 {
			steps = 4 + absDy/400
			if steps > 10 {
				steps = 10
			}
		}
		remX, remY := deltaX, deltaY
		for i := 0; i < steps; i++ {
			left := steps - i
			shareX, shareY := remX/left, remY/left
			if i == steps-1 {
				shareX, shareY = remX, remY
			}
			scrollOnce(shareX, shareY)
			remX -= shareX
			remY -= shareY
			if i < steps-1 {
				time.Sleep(15*time.Millisecond + time.Duration(s.pacer.random.Intn(30))*time.Millisecond)
			}
		}
	} else {
		scrollOnce(deltaX, deltaY)
	}
	time.Sleep(100 * time.Millisecond) // let repaint happen

	data, err := s.page.Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  proto.PageCaptureScreenshotFormatJpeg,
		Quality: gson(60),
	})
	if err != nil {
		return nil, err
	}

	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     "jpeg",
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// ScrollTo scrolls to absolute position.
func (s *Session) ScrollTo(x, y int) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	js := fmt.Sprintf(`() => { window.scrollTo(%d, %d); }`, x, y)
	s.page.Eval(js)
	time.Sleep(100 * time.Millisecond)

	data, err := s.page.Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  proto.PageCaptureScreenshotFormatJpeg,
		Quality: gson(60),
	})
	if err != nil {
		return nil, err
	}

	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     "jpeg",
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// SelectorAt returns a best-effort selector for the element at viewport coordinates.
func (s *Session) SelectorAt(x, y int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return "", fmt.Errorf("session closed")
	}
	js := fmt.Sprintf(`() => {
		const el = document.elementFromPoint(%d, %d);
		if (!el) return "";
		if (el.id) return "#" + CSS.escape(el.id);
		const attr = ["data-testid","data-test","aria-label","name","role"].find(a => el.getAttribute(a));
		if (attr) return el.tagName.toLowerCase() + "[" + attr + "=" + JSON.stringify(el.getAttribute(attr)) + "]";
		const text = (el.innerText || el.textContent || "").trim().replace(/\s+/g, " ").slice(0, 60);
		if (text) return "text=" + text;
		let path = el.tagName.toLowerCase();
		let n = el;
		while (n.parentElement && n.parentElement !== document.body && path.length < 120) {
			const parent = n.parentElement;
			const idx = Array.from(parent.children).indexOf(n) + 1;
			path = parent.tagName.toLowerCase() + " > " + path + ":nth-child(" + idx + ")";
			n = parent;
		}
		return path;
	}`, x, y)
	res, err := s.page.Eval(js)
	if err != nil {
		return "", err
	}
	return res.Value.Str(), nil
}

// ClickAt clicks the element at viewport coordinates and returns a screenshot after.
func (s *Session) ClickAt(x, y int) (*SnapResult, string, error) {
	selector, err := s.SelectorAt(x, y)
	if err != nil {
		return nil, "", err
	}
	if selector == "" {
		return nil, "", fmt.Errorf("no element at %d,%d", x, y)
	}
	snap, err := s.Click(selector)
	return snap, selector, err
}

// Click clicks a CSS-selected element and returns a screenshot after.
func (s *Session) Click(selector string) (*SnapResult, error) {
	return s.ClickContext(context.Background(), selector)
}

// ClickContext preserves explicit caller cancellation and never automatically
// retries an action whose dispatch or observation may already have effects.
func (s *Session) ClickContext(caller context.Context, selector string) (*SnapResult, error) {
	fail := func(phase string, cause error, effects bool) error {
		return &SessionActionError{Operation: "click", Phase: phase, Cause: cause, EffectsPossible: effects}
	}
	if err := caller.Err(); err != nil {
		return nil, fail("before_dispatch", err, false)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}
	if err := caller.Err(); err != nil {
		return nil, fail("before_dispatch", err, false)
	}
	start := time.Now()
	ctx, cancel := sessionActionContext(s.page.GetContext(), caller, sessionInputTimeout)
	defer cancel()
	page := s.page.Context(ctx)
	if err := s.waitPaceLocked(ctx, "click"); err != nil {
		return nil, fail("pace", err, false)
	}
	// Native input preserves user activation; DOM click() silently loses it.
	if _, aerr := page.Activate(); aerr != nil {
		return nil, fail("focus", aerr, false)
	}
	// #301 iframes: frame-qualified elements report frame-relative geometry,
	// so a rod element click lands at untranslated coordinates. Dispatch
	// native input at the page-absolute center instead; the compositor hit
	// test routes the press to the rendered element inside the frame.
	if isFrameSelector(selector) {
		if cerr := s.frameClickLocked(page, selector); cerr != nil {
			return nil, fail("dispatch", cerr, true)
		}
	} else {
		element, err := actionElement(page, selector)
		if err != nil {
			return nil, fail("locate", err, false)
		}
		// Humanized pacing (#346 90c): approach the target along a jittered
		// path instead of teleporting the cursor. element.Click still lands on
		// the true center; the micro-correction reads as a human adjustment.
		if s.pacer != nil && s.pacer.pointerHumanized() {
			if pt, perr := element.WaitInteractable(); perr == nil && pt != nil {
				jx := (s.pacer.random.Float64() - 0.5) * 6
				jy := (s.pacer.random.Float64() - 0.5) * 6
				steps := 4 + s.pacer.random.Intn(7)
				target := proto.Point{X: pt.X + jx, Y: pt.Y + jy}
				if merr := page.Mouse.MoveLinear(target, steps); merr == nil {
					_ = waitSessionDelay(ctx, 30*time.Millisecond+time.Duration(s.pacer.random.Intn(60))*time.Millisecond)
				}
			}
		}
		if err = element.Click(proto.InputMouseButtonLeft, 1); err != nil {
			return nil, fail("dispatch", err, true)
		}
	}
	if err := waitSessionDelay(ctx, 300*time.Millisecond); err != nil {
		return nil, fail("settle", err, true)
	}
	settleErr := page.Timeout(2*time.Second).WaitDOMStable(100*time.Millisecond, 0.2)
	// An ongoing animation can exhaust the settle window; still capture a fresh
	// bounded observation unless the action expired or another protocol error arose.
	if settleErr != nil && !errors.Is(settleErr, context.DeadlineExceeded) {
		return nil, fail("settle", settleErr, true)
	}
	if err := ctx.Err(); err != nil {
		return nil, fail("settle", err, true)
	}
	s.URL = safeEvalStr(page, `() => window.location.href`)
	s.Title = safePageTitle(page)
	if err := ctx.Err(); err != nil {
		return nil, fail("observe", err, true)
	}
	snapshot, err := s.snapWithPage(page, start)
	if err != nil {
		return nil, fail("snapshot", err, true)
	}
	return snapshot, nil
}

// Hover hovers over a CSS-selected element.
func (s *Session) Hover(selector string) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	el, err := retryElement(s.page, selector)
	if err != nil {
		return nil, fmt.Errorf("element not found: %s", selector)
	}

	if err := el.Timeout(3 * time.Second).Hover(); err != nil {
		return nil, fmt.Errorf("hover failed: %w", err)
	}
	time.Sleep(200 * time.Millisecond)

	data, err := s.page.Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  proto.PageCaptureScreenshotFormatJpeg,
		Quality: gson(60),
	})
	if err != nil {
		return nil, err
	}

	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     "jpeg",
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// Type types text into a CSS-selected input element.
func (s *Session) Type(selector, text string) (*SnapResult, error) {
	return s.typeContext(context.Background(), selector, text, false)
}

func (s *Session) TypeContext(caller context.Context, selector, text string) (*SnapResult, error) {
	return s.typeContext(caller, selector, text, true)
}

func (s *Session) typeContext(caller context.Context, selector, text string, boundedSnapshot bool) (*SnapResult, error) {
	if err := caller.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}
	start := time.Now()
	ctx, cancel := sessionActionContext(s.page.GetContext(), caller, sessionInputTimeout)
	defer cancel()
	if err := caller.Err(); err != nil {
		return nil, err
	}
	if err := s.waitPaceLocked(ctx, "type"); err != nil {
		return nil, fmt.Errorf("type pace failed: %w", err)
	}
	el, err := inputElement(s.page.Context(ctx), selector)
	if err != nil {
		return nil, fmt.Errorf("type locate failed: %w", err)
	}
	if err := el.SelectAllText(); err != nil {
		return nil, fmt.Errorf("type selection failed: %w", err)
	}
	if s.pacer != nil {
		if err := s.pacedInputLocked(ctx, el, text); err != nil {
			return nil, fmt.Errorf("type input failed: %w", err)
		}
	} else if err := el.Timeout(3 * time.Second).Input(text); err != nil {
		return nil, fmt.Errorf("type input failed: %w", err)
	}
	if boundedSnapshot || s.pacer != nil {
		if err := waitSessionDelay(ctx, 100*time.Millisecond); err != nil {
			return nil, err
		}
	} else {
		time.Sleep(100 * time.Millisecond)
	}
	if boundedSnapshot || s.pacer != nil {
		return s.snapWithPage(s.page.Context(ctx), start)
	}
	return s.snap(start)
}

// Navigate goes to a new URL within the same session.
func (s *Session) Navigate(url string) (*SnapResult, error) {
	if err := s.pool.ValidateNavigationURL(url); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	// Humanized pacing (#346 90c): a considered pause before navigating.
	if s.pacer != nil && s.pacer.navigationHumanized() {
		ctx, cancel := context.WithTimeout(s.page.GetContext(), sessionInputTimeout)
		if err := s.waitPaceDelayLocked(ctx, s.pacer.navigationDelay(), false); err != nil {
			cancel()
			return nil, err
		}
		cancel()
	}

	if err := retryNavigate(s.page, url); err != nil {
		return nil, err
	}

	settleAfterNavigation(s.page, url)

	s.URL = url
	s.Title = safePageTitle(s.page)
	s.NavCount++

	data, err := s.captureAfterNavigation(url, start)
	if err != nil {
		return nil, err
	}

	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     "jpeg",
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// Resize changes the viewport and returns a screenshot.
func (s *Session) Resize(width, height int) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	if err := s.page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width: width, Height: height, DeviceScaleFactor: 1,
	}); err != nil {
		return nil, err
	}
	s.Width = width
	s.Height = height

	time.Sleep(200 * time.Millisecond) // let responsive CSS reflow

	data, err := s.page.Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  proto.PageCaptureScreenshotFormatJpeg,
		Quality: gson(60),
	})
	if err != nil {
		return nil, err
	}

	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     "jpeg",
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// InjectCSS injects or replaces CSS and returns a screenshot.
func (s *Session) InjectCSS(css string) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	js := `(css) => {
		const old = document.getElementById('llm-injected-css');
		if (old) old.remove();
		const s = document.createElement('style');
		s.textContent = css;
		s.id = 'llm-injected-css';
		document.head.appendChild(s);
		return 'ok';
	}`
	s.page.Eval(js, css)
	time.Sleep(100 * time.Millisecond)

	data, err := s.page.Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  proto.PageCaptureScreenshotFormatJpeg,
		Quality: gson(60),
	})
	if err != nil {
		return nil, err
	}

	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     "jpeg",
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// DOMInfo returns structured DOM information about the current page.
func (s *Session) DOMInfo() (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	js := `() => JSON.stringify({
		url: location.href,
		title: document.title,
		scroll: { x: scrollX, y: scrollY, maxY: document.body.scrollHeight - innerHeight },
		viewport: { width: innerWidth, height: innerHeight, scrollHeight: document.body.scrollHeight },
		headings: Array.from(document.querySelectorAll('h1,h2,h3')).slice(0,15).map(e => ({tag: e.tagName, text: e.textContent.trim().substring(0,100)})),
		links: document.querySelectorAll('a[href]').length,
		buttons: document.querySelectorAll('button,[role=button]').length,
		images: { total: document.images.length, broken: Array.from(document.images).filter(i => !i.complete || !i.naturalWidth).length },
		forms: document.forms.length,
		inputs: document.querySelectorAll('input,textarea,select').length,
		interactive: Array.from(document.querySelectorAll('button,[role=button],a[href],input,select,textarea,[tabindex]')).slice(0,30).map(e => ({
			tag: e.tagName.toLowerCase(),
			type: e.type || '',
			name: e.name || '',
			aria_label: e.getAttribute('aria-label') || '',
			text: (e.textContent || e.value || e.placeholder || e.alt || '').trim().substring(0,60),
			selector: e.id ? '#'+e.id : (e.className ? e.tagName.toLowerCase()+'.'+e.className.split(' ')[0] : e.tagName.toLowerCase()),
			visible: e.offsetParent !== null
		}))
	})`

	result, err := s.page.Eval(js)
	if err != nil {
		return nil, err
	}

	var dom map[string]any
	if err := json.Unmarshal([]byte(result.Value.Str()), &dom); err != nil {
		return nil, err
	}
	dom = sanitizeBrowserValue(dom).(map[string]any)

	s.touch()
	return dom, nil
}

// ReadOptions controls bounded page text extraction for agent web surfing.
type ReadOptions struct {
	Selector      string `json:"selector,omitempty"`
	MaxChars      int    `json:"max_chars,omitempty"`
	IncludeLinks  bool   `json:"include_links,omitempty"`
	Format        string `json:"format,omitempty"`
	Mode          string `json:"mode,omitempty"`
	IncludeImages bool   `json:"include_images,omitempty"`
	// TimeoutMs bounds this read's DOM evaluation. Default 5000, maximum 30000
	// (#300): a slow page must be readable instead of discarding a whole
	// research flow for one slow read.
	TimeoutMs int `json:"timeout_ms,omitempty"`
}

// PageReadResult is a compact, screenshot-free page reading payload.
type PageReadResult struct {
	Schema      string              `json:"schema,omitempty"`
	URL         string              `json:"url"`
	Title       string              `json:"title"`
	Description string              `json:"description,omitempty"`
	Selector    string              `json:"selector,omitempty"`
	Format      string              `json:"format,omitempty"`
	Mode        string              `json:"mode,omitempty"`
	Text        string              `json:"text"`
	Chars       int                 `json:"chars"`
	Truncated   bool                `json:"truncated"`
	Headings    []map[string]any    `json:"headings,omitempty"`
	Links       []map[string]any    `json:"links,omitempty"`
	Metadata    map[string]any      `json:"metadata,omitempty"`
	Focusa      *ReadFocusaMetadata `json:"focusa,omitempty"`
}

type ReadFocusaMetadata struct {
	TargetRef         string   `json:"target_ref"`
	EvidenceRef       string   `json:"evidence_ref"`
	PreferredTool     string   `json:"preferred_tool"`
	Summary           string   `json:"summary"`
	NextTools         []string `json:"next_tools"`
	FocusaScopeStatus string   `json:"focusa_scope_status"`
}

// ReadDeadlineMS returns the bounded read timeout in milliseconds: default
// 5000, clamped to [1000, 30000] (#300). Invalid values fall back to the
// default so a caller cannot disable or blow up the read budget.
func ReadDeadlineMS(opts ReadOptions) int {
	if opts.TimeoutMs <= 0 {
		return 5000
	}
	if opts.TimeoutMs < 1000 {
		return 1000
	}
	if opts.TimeoutMs > 30000 {
		return 30000
	}
	return opts.TimeoutMs
}

// ReadPage extracts bounded, readable page text without taking a screenshot.
func (s *Session) ReadPage(opts ReadOptions) (*PageReadResult, error) {
	return s.ReadPageContext(context.Background(), opts)
}

// ReadPageContext preserves caller cancellation through the canonical reader,
// without changing the shared page lifetime or bypassing redaction.
func (s *Session) ReadPageContext(caller context.Context, opts ReadOptions) (*PageReadResult, error) {
	if err := caller.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	if opts.MaxChars <= 0 {
		opts.MaxChars = 8000
	}
	if opts.MaxChars > 30000 {
		opts.MaxChars = 30000
	}
	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "markdown" {
		return nil, fmt.Errorf("unsupported_read_format: %s", opts.Format)
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "main_content"
	}

	selectorJSON, _ := json.Marshal(opts.Selector)
	formatJSON, _ := json.Marshal(format)
	modeJSON, _ := json.Marshal(mode)
	includeImagesJSON, _ := json.Marshal(opts.IncludeImages)
	js := fmt.Sprintf(`() => {
		const selector = %s;
		const format = %s;
		const mode = %s;
		const includeImages = %s;
		const root = selector ? document.querySelector(selector) : (mode === 'full' ? (document.body || document.documentElement) : (document.querySelector('main, article, [role="main"]') || document.body || document.documentElement));
		if (!root) return JSON.stringify({ error: 'selector_not_found', selector });
		const hidden = (el) => {
			const style = window.getComputedStyle(el);
			return style.display === 'none' || style.visibility === 'hidden' || el.getAttribute('aria-hidden') === 'true';
		};
		const spaces = (s) => (s || '').replace(/[ \t\n]+/g, ' ');
		const clean = (s) => spaces(s).trim();
		const tick = String.fromCharCode(96);
		const escapeMarkdown = (s) => s.replace(/\\/g, '\\\\').replace(new RegExp('([*_\\x60~\\[\\]#])', 'g'), '\\$1');
		const esc = (s) => escapeMarkdown(clean(s));
		const clone = root.cloneNode(true);
		clone.querySelectorAll('script,style,noscript,svg,canvas,iframe,template').forEach(e => e.remove());
		if (mode !== 'full') clone.querySelectorAll('nav,footer,header,aside').forEach(e => e.remove());
		clone.querySelectorAll('[hidden],[aria-hidden="true"]').forEach(e => e.remove());
		const mdNode = (node, depth = 0) => {
			if (!node) return '';
			if (node.nodeType === Node.TEXT_NODE) return escapeMarkdown(spaces(node.textContent));
			if (node.nodeType !== Node.ELEMENT_NODE || hidden(node)) return '';
			const tag = node.tagName.toLowerCase();
			const kids = () => Array.from(node.childNodes).map(n => mdNode(n, depth)).join('').replace(/[ \t]+\n/g, '\n').trim();
			if (/^h[1-6]$/.test(tag)) return '\n\n' + '#'.repeat(Number(tag[1])) + ' ' + esc(node.innerText || node.textContent) + '\n\n';
			if (tag === 'p') return '\n\n' + kids() + '\n\n';
			if (tag === 'br') return '\n';
			if (tag === 'strong' || tag === 'b') return '**' + kids() + '**';
			if (tag === 'em' || tag === 'i') return '*' + kids() + '*';
			if (tag === 'code') return tick + clean(node.textContent).replaceAll(tick, '\\' + tick) + tick;
			if (tag === 'pre') return '\n\n' + tick + tick + tick + '\n' + (node.textContent || '').trim() + '\n' + tick + tick + tick + '\n\n';
			if (tag === 'blockquote') return '\n\n' + (node.innerText || '').split('\n').map(l => '> ' + esc(l)).join('\n') + '\n\n';
			if (tag === 'a') { const label = kids() || esc(node.href); return node.href ? '[' + label + '](' + node.href + ')' : label; }
			if (tag === 'img') { if (!includeImages) return ''; const alt = esc(node.getAttribute('alt') || 'image'); const src = node.currentSrc || node.src || ''; return src ? '![' + alt + '](' + src + ')' : alt; }
			if (tag === 'li') return '\n' + '  '.repeat(depth) + '- ' + Array.from(node.childNodes).map(n => mdNode(n, depth + 1)).join('').trim();
			if (tag === 'ul' || tag === 'ol') return '\n' + Array.from(node.children).map(n => mdNode(n, depth)).join('') + '\n';
			if (tag === 'tr') return Array.from(node.children).map(c => clean(c.innerText || c.textContent)).join(' | ') + '\n';
			if (tag === 'table') return '\n\n' + Array.from(node.querySelectorAll('tr')).map(r => mdNode(r, depth)).join('').trim() + '\n\n';
			return Array.from(node.childNodes).map(n => mdNode(n, depth)).join('\n').replace(/\n{3,}/g, '\n\n').trim();
		};
		// Detached clones do not consistently implement innerText. Preserve text
		// node boundaries so adjacent labels/tokens cannot concatenate and evade
		// redaction (for example, two neighboring Bearer-token paragraphs).
		const textWalker = document.createTreeWalker(clone, NodeFilter.SHOW_TEXT);
		const textParts = [];
		while (textWalker.nextNode()) textParts.push(textWalker.currentNode.textContent || '');
		const plainText = textParts.join(' ').replace(/[ \t]+/g, ' ').replace(/\n{3,}/g, '\n\n').trim();
		const markdown = mdNode(clone).replace(/[ \t]+\n/g, '\n').replace(/\n{3,}/g, '\n\n').trim();
		const text = format === 'markdown' ? markdown : plainText;
		const headings = Array.from(root.querySelectorAll('h1,h2,h3')).filter(e => !hidden(e)).slice(0, 20).map(e => ({ level: e.tagName.toLowerCase(), text: (e.innerText || e.textContent || '').trim().substring(0, 160) })).filter(h => h.text);
		const links = Array.from(root.querySelectorAll('a[href]')).filter(e => !hidden(e)).slice(0, 40).map(e => ({ text: (e.innerText || e.textContent || '').trim().substring(0, 120), href: e.href })).filter(l => l.href);
		const description = document.querySelector('meta[name="description"], meta[property="og:description"]')?.content || '';
		const canonical = document.querySelector('link[rel="canonical"]')?.href || location.href;
		const siteName = document.querySelector('meta[property="og:site_name"]')?.content || location.hostname;
		return JSON.stringify({ url: location.href, canonical_url: canonical, site_name: siteName, title: document.title, description, selector, format, mode, text, headings, links });
	}`, string(selectorJSON), string(formatJSON), string(modeJSON), string(includeImagesJSON))

	if err := caller.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := sessionActionContext(s.page.GetContext(), caller, time.Duration(ReadDeadlineMS(opts))*time.Millisecond)
	defer cancel()
	result, err := s.page.Context(ctx).Eval(js)
	if caller.Err() != nil {
		return nil, caller.Err()
	}
	if err != nil {
		return nil, err
	}

	var raw struct {
		Error        string           `json:"error"`
		URL          string           `json:"url"`
		Title        string           `json:"title"`
		Description  string           `json:"description"`
		Selector     string           `json:"selector"`
		Format       string           `json:"format"`
		Mode         string           `json:"mode"`
		CanonicalURL string           `json:"canonical_url"`
		SiteName     string           `json:"site_name"`
		Text         string           `json:"text"`
		Headings     []map[string]any `json:"headings"`
		Links        []map[string]any `json:"links"`
	}
	if err := json.Unmarshal([]byte(result.Value.Str()), &raw); err != nil {
		return nil, err
	}
	if raw.Error != "" {
		return nil, fmt.Errorf("%s: %s", raw.Error, opts.Selector)
	}

	// Bound injected values are replaced first (#81): an injected secret that
	// does not look secret-shaped still never surfaces verbatim.
	// The reader already holds the session mutex; call the lock-free scrub.
	raw.Text = s.boundSecrets.scrub(raw.Text)
	raw.Title = s.boundSecrets.scrub(raw.Title)
	raw.Description = s.boundSecrets.scrub(raw.Description)
	raw.SiteName = s.boundSecrets.scrub(raw.SiteName)
	// Redact before truncation so a character budget cannot split a credential
	// pattern and accidentally disclose its prefix. Keep page reads independent
	// of the shorter diagnostics-preview budget.
	var redaction secrettext.Summary
	_, redaction = secrettext.Redact(raw.Text)
	// Infer aliases from the original fields as well as the safe rendering.
	// URL query credentials must be removed before their replacement can consume
	// Markdown delimiters; retaining originals preserves cross-field inference.
	fields := []string{raw.Text, raw.Title, raw.Description, raw.SiteName}
	originalCount := len(fields)
	for i := 0; i < originalCount; i++ {
		fields = append(fields, sanitizeBrowserContent(fields[i]))
	}
	projection := make([]any, len(fields))
	for i, field := range fields {
		projection[i] = field
	}
	clean := redactPageFields(map[string]any{"title": raw.Title, "fields": projection})
	fragments := clean["fields"].([]any)[originalCount:]
	raw.Text, raw.Title, raw.Description, raw.SiteName = fragments[0].(string), fragments[1].(string), fragments[2].(string), fragments[3].(string)
	raw.Text = sanitizeBrowserContent(raw.Text)
	raw.URL = focusapacket.SanitizeURL(raw.URL)
	raw.Title = sanitizeBrowserContent(raw.Title)
	raw.Description = sanitizeBrowserContent(raw.Description)
	raw.CanonicalURL = focusapacket.SanitizeURL(raw.CanonicalURL)
	raw.SiteName = sanitizeBrowserContent(raw.SiteName)
	for _, heading := range raw.Headings {
		for k, v := range heading {
			heading[k] = sanitizeBrowserValue(v)
		}
	}
	for _, link := range raw.Links {
		for k, v := range link {
			link[k] = sanitizeBrowserValue(v)
		}
	}
	text := strings.TrimSpace(raw.Text)
	truncated := false
	chars := 0
	// The public budget counts Unicode code points, not UTF-8 bytes. Stop at
	// the first excess rune without allocating a copy of an unbounded page.
	for index := range text {
		if chars == opts.MaxChars {
			text = text[:index]
			truncated = true
			break
		}
		chars++
	}

	s.Title = raw.Title
	s.ReadCount++
	readSeq := s.ReadCount
	out := &PageReadResult{
		Schema:      "uiai.browser_read.v2",
		URL:         raw.URL,
		Title:       raw.Title,
		Description: raw.Description,
		Selector:    raw.Selector,
		Format:      format,
		Mode:        mode,
		Text:        text,
		Chars:       chars,
		Truncated:   truncated,
		Headings:    raw.Headings,
		Metadata: map[string]any{
			"redaction":     redaction,
			"source_type":   "webpage",
			"canonical_url": raw.CanonicalURL,
			"site_name":     raw.SiteName,
			"captured_at":   time.Now().UTC().Format(time.RFC3339),
		},
		Focusa: buildReadFocusaMetadata(s.ID, readSeq, raw.URL, raw.Title, raw.Selector, chars, truncated, format, s.FocusaScope),
	}
	if opts.IncludeLinks {
		out.Links = raw.Links
	}

	s.touch()
	return out, nil
}

func buildReadFocusaMetadata(sessionID string, readSeq int, pageURL, title, selector string, chars int, truncated bool, format string, scope *FocusaScope) *ReadFocusaMetadata {
	if readSeq <= 0 {
		readSeq = 1
	}
	targetRef := "browser:" + focusapacket.SanitizeURL(pageURL)
	if pageURL == "" {
		targetRef = "browser:session=" + focusapacket.Truncate(sessionID, 80)
	}
	format = strings.ToLower(strings.TrimSpace(format))
	label := "Read"
	if format == "markdown" {
		label = "Read Markdown"
	}
	summary := fmt.Sprintf("%s %d chars from %s", label, chars, focusapacket.Truncate(safePageLabel(title, pageURL, sessionID), 160))
	if selector != "" {
		summary += " selector=" + focusapacket.Truncate(selector, 80)
	}
	if truncated {
		summary += " (truncated)"
	}
	return &ReadFocusaMetadata{
		TargetRef:         targetRef,
		EvidenceRef:       fmt.Sprintf("uiai-browser:session=%s:read:%d", focusapacket.Truncate(sessionID, 80), readSeq),
		PreferredTool:     "focusa_evidence_capture",
		Summary:           focusapacket.Truncate(summary, focusapacket.MaxCaptureSummaryChars),
		NextTools:         []string{"focusa_evidence_capture", "focusa_active_object_resolve", "focusa_predict_record"},
		FocusaScopeStatus: readFocusaScopeStatus(scope),
	}
}

func readFocusaScopeStatus(scope *FocusaScope) string {
	if scope == nil {
		return string(focusapacket.ScopeMissing)
	}
	if scope.ProjectRoot != "" && scope.ContinuityID != "" {
		return string(focusapacket.ScopePresent)
	}
	return string(focusapacket.ScopePartial)
}

// WaitForText waits until the page body contains the given text, then
// screenshots (#303: wait conditions beyond CSS selectors).
func (s *Session) WaitForText(text string, timeoutMs int) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("wait text required")
	}
	start := time.Now()
	if timeoutMs <= 0 {
		timeoutMs = 5000
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		found, err := s.page.Eval(`(t) => !!document.body && document.body.innerText.indexOf(t) !== -1`, text)
		if err == nil && found.Value.Bool() {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("wait timeout: text %q not found within %dms", text, timeoutMs)
		}
		time.Sleep(200 * time.Millisecond)
	}

	data, err := s.page.Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  proto.PageCaptureScreenshotFormatJpeg,
		Quality: gson(60),
	})
	if err != nil {
		return nil, err
	}
	s.touch()
	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     "jpeg",
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// WaitFor waits for a CSS selector to appear, then screenshots.
func (s *Session) WaitFor(selector string, timeoutMs int) (*SnapResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return nil, fmt.Errorf("session closed")
	}

	start := time.Now()

	if timeoutMs <= 0 {
		timeoutMs = 5000
	}

	_, err := s.page.Timeout(time.Duration(timeoutMs) * time.Millisecond).Element(selector)
	if err != nil {
		return nil, fmt.Errorf("wait timeout: %s not found within %dms", selector, timeoutMs)
	}

	data, err := s.page.Screenshot(false, &proto.PageCaptureScreenshot{
		Format:  proto.PageCaptureScreenshotFormatJpeg,
		Quality: gson(60),
	})
	if err != nil {
		return nil, err
	}

	s.touch()

	return &SnapResult{
		Screenshot: base64.StdEncoding.EncodeToString(data),
		Width:      s.Width,
		Height:     s.Height,
		Format:     "jpeg",
		Size:       len(data),
		URL:        s.URL,
		Title:      s.Title,
		Duration:   time.Since(start).Milliseconds(),
	}, nil
}

// ═══════════════════════════════════════════════════════
// Helpers
// ═══════════════════════════════════════════════════════

func safeEvalStr(page *rod.Page, js string) string {
	result, err := page.Timeout(2 * time.Second).Eval(js)
	if err != nil || result == nil {
		return ""
	}
	s := result.Value.Str()
	if s == "" {
		raw, _ := result.Value.MarshalJSON()
		return strings.Trim(string(raw), `"`)
	}
	return s
}

// ── Intent-layer page ops (C-010-01) ────────────────────────────────────────

// TextIntent returns visible text for a selector (intent verb support).
func (s *Session) TextIntent(selector string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return "", fmt.Errorf("session closed")
	}
	el, err := retryElement(s.page, selector)
	if err != nil {
		return "", fmt.Errorf("element not found: %s", selector)
	}
	val, err := el.Text()
	if err != nil {
		return "", err
	}
	_, values := safePageProjection(s.page, val)
	return values[0], nil
}

// InputIntent types a value into a selector (values are never logged).
func (s *Session) InputIntent(selector, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return fmt.Errorf("session closed")
	}
	el, err := retryElement(s.page, selector)
	if err != nil {
		return fmt.Errorf("element not found: %s", selector)
	}
	if err := el.Input(value); err != nil {
		return fmt.Errorf("input failed: %w", err)
	}
	s.touch()
	return nil
}

// PressKeyIntent presses a keyboard key (intent verb support).
func (s *Session) PressKeyIntent(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil {
		return fmt.Errorf("session closed")
	}
	if err := rod.Try(func() {
		s.page.MustElement("body").MustFocus()
		s.page.Keyboard.MustType(input.Enter)
	}); err != nil {
		return fmt.Errorf("press failed: %w", err)
	}
	s.touch()
	return nil
}

func selectorOrBody(key string) string { return "body" }
