package vision

import (
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/go-rod/rod"
)

// ScopeKindExternal marks sessions registered through RegisterExternalPage
// (#335): pages the engine did not source from its own pool (e.g. the
// captcha solver's proxied browsers). They get their own scope so internal
// tooling never competes with agent scopes for per-scope capacity, while
// still counting against the global cap.
const ScopeKindExternal ScopeKind = "external"

// ExternalLease is the registration lease every externally-wrapped page must
// carry (#335). It answers, for governance and telemetry: who asked for this
// page, on whose behalf, for what purpose, from which origin, and until when.
// Zero fields are allowed except Purpose, which must name the consumer.
type ExternalLease struct {
	Actor      string    `json:"actor,omitempty"`
	Project    string    `json:"project,omitempty"`
	Continuity string    `json:"continuity,omitempty"`
	Owner      string    `json:"owner,omitempty"`
	Origin     string    `json:"origin,omitempty"`
	Purpose    string    `json:"purpose"`
	ExpiresAt  time.Time `json:"expires_at,omitempty"`
}

// Scope derives the typed scope for an externally-registered session:
// external:<purpose>, so per-scope caps isolate internal tooling from agent
// sessions while the global cap still applies.
func (l ExternalLease) Scope() ScopeRef {
	purpose := strings.TrimSpace(l.Purpose)
	if purpose == "" {
		purpose = "unattributed"
	}
	return ScopeRef{Kind: ScopeKindExternal, ID: purpose}
}

// Validate rejects leases without a purpose.
func (l ExternalLease) Validate() error {
	if strings.TrimSpace(l.Purpose) == "" {
		return fmt.Errorf("external page lease requires a purpose")
	}
	return nil
}

// RegisterExternalPage brings a raw rod.Page under full session governance
// (#335): registry, lease, idle TTL, lease expiry, reconciler visibility, and
// close receipts — identical to pool-opened sessions, except the page is
// destroyed (not returned to a pool) on close, because its browser belongs to
// the registrant.
//
// This is the governed replacement for the bare WrapPage path: every page the
// engine can see must exist in the store, so the reconciler's target diff has
// zero blind spots.
func (sm *SessionManager) RegisterExternalPage(page *rod.Page, targetURL string, width, height int, lease ExternalLease) (*Session, error) {
	if sm == nil {
		return nil, fmt.Errorf("nil session manager")
	}
	if page == nil {
		return nil, fmt.Errorf("nil page")
	}
	if err := lease.Validate(); err != nil {
		return nil, err
	}
	scope := lease.Scope()

	sm.mu.Lock()
	if len(sm.sessions) >= sm.limits.MaxGlobal {
		sm.mu.Unlock()
		return nil, fmt.Errorf("global max sessions reached (%d) — close one first", sm.limits.MaxGlobal)
	}
	if sm.countForScopeLocked(scope) >= sm.limits.MaxPerScope {
		sm.mu.Unlock()
		return nil, fmt.Errorf("max external sessions for scope %s reached (%d) — close one in that scope first (global %d/%d)", scope.String(), sm.limits.MaxPerScope, len(sm.sessions), sm.limits.MaxGlobal)
	}

	now := time.Now()
	sess := &Session{
		ID:           generateID(),
		URL:          targetURL,
		Title:        safePageTitle(page),
		Width:        width,
		Height:       height,
		CreatedAt:    now,
		LastUsed:     now,
		Scope:        scope,
		page:         page,
		external:     true,
		Lease:        &lease,
		refs:         make(map[string]SnapshotRef),
		boundSecrets: newBoundSecrets(),
		diagnostics:  newDiagnosticsRecorder(),
	}
	if lease.Actor != "" {
		sess.ActorRef = lease.Actor
	}
	sess.initDiagnostics()
	sm.sessions[sess.ID] = sess
	sm.mu.Unlock()

	log.Printf("[session] registered external page %s (scope=%s purpose=%s owner=%s)", sess.ID, scope.String(), lease.Purpose, lease.Owner)
	return sess, nil
}

// targetSources returns the pool plus every registered extra source, for
// reconciler enumeration (#335).
func (sm *SessionManager) targetSources() []TargetSource {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make([]TargetSource, 0, len(sm.extraSources)+1)
	if sm.pool != nil {
		if ts, ok := sm.pool.(TargetSource); ok {
			out = append(out, ts)
		}
	}
	out = append(out, sm.extraSources...)
	return out
}

// RegisterTargetSource attaches an additional browser target source (e.g. the
// captcha solver's proxied browsers) to the manager so the reconciler diffs
// its targets alongside the vision pool's (#335). Without this, pages outside
// the pool are invisible to leak detection.
func (sm *SessionManager) RegisterTargetSource(ts TargetSource) {
	if sm == nil || ts == nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for _, existing := range sm.extraSources {
		if sameTargetSource(existing, ts) {
			return
		}
	}
	sm.extraSources = append(sm.extraSources, ts)
}

func sameTargetSource(a, b TargetSource) bool {
	type ident interface{ TargetSourceID() string }
	ai, aok := a.(ident)
	bi, bok := b.(ident)
	if aok && bok {
		return ai.TargetSourceID() == bi.TargetSourceID()
	}
	return false
}

// leaseExpired reports whether an external session's lease has lapsed.
func (s *Session) leaseExpired(now time.Time) bool {
	return s.Lease != nil && !s.Lease.ExpiresAt.IsZero() && now.After(s.Lease.ExpiresAt)
}

// ExternalLeaseSnapshot exposes lease data for diagnostics/telemetry surfaces.
func (s *Session) ExternalLeaseSnapshot() map[string]any {
	if s.Lease == nil {
		return nil
	}
	l := s.Lease
	out := map[string]any{"purpose": l.Purpose}
	if l.Actor != "" {
		out["actor"] = l.Actor
	}
	if l.Owner != "" {
		out["owner"] = l.Owner
	}
	if l.Origin != "" {
		out["origin"] = l.Origin
	}
	if !l.ExpiresAt.IsZero() {
		out["expires_at"] = l.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return out
}

// OriginOf extracts the scheme://host[:port] origin from a URL ("" on parse
// failure) for lease attribution.
func OriginOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
