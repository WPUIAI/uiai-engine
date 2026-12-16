// Package nettoolkit is the dependency-free core of the #330 network toolkit:
// per-session route rules, an authorized-target guard with audited denials, a
// HAR-like request journal with mutation-aware replay, and a paced rate-limit
// prober plan.
//
// It imports only the standard library so the vision (CDP) layer and any future
// HTTP layer share one canonical implementation, matching the convention set by
// internal/identity, internal/proxypool, and internal/privatectx. All types are
// pure data + logic; performing I/O is the caller's job.
package nettoolkit

import (
	"fmt"
	"strings"
	"time"
)

// Action is what the engine should do with a request that matched a rule.
type Action string

const (
	// ActionFulfill answers the request from the rule itself (fixed status,
	// body, headers) without touching the network. This is the "mock a CDN"
	// path that makes renders deterministic.
	ActionFulfill Action = "fulfill"
	// ActionAbort fails the request outright (net::ERR_*).
	ActionAbort Action = "abort"
	// ActionPassthrough continues the request unchanged.
	ActionPassthrough Action = "passthrough"
	// ActionModify continues the request with mutated headers/body.
	ActionModify Action = "modify"
)

// Valid reports whether a is one of the four supported actions.
func (a Action) Valid() bool {
	switch a {
	case ActionFulfill, ActionAbort, ActionPassthrough, ActionModify:
		return true
	}
	return false
}

// RouteRule maps a URL pattern to an Action. At most one rule matches a given
// request: RuleSet.Resolve returns the first match in declaration order.
type RouteRule struct {
	// Pattern is matched against the full request URL. A pattern containing
	// '*' or '?' is treated as a glob ('*' = any run, '?' = any single char);
	// a pattern without wildcards is treated as a URL prefix. Both forms mirror
	// the CDP Fetch.requestPaused pattern semantics closely enough to be
	// portable, and the prefix form matches the authorized_targets convention.
	Pattern string `json:"pattern"`
	// Action selects fulfill / abort / passthrough / modify.
	Action Action `json:"action"`
	// Status is the HTTP status for ActionFulfill (default 200).
	Status int `json:"status,omitempty"`
	// Body is the raw response body for ActionFulfill.
	Body string `json:"body,omitempty"`
	// Headers are response headers for ActionFulfill, or request-header
	// overrides for ActionModify.
	Headers map[string]string `json:"headers,omitempty"`
	// RemoveHeaders names request headers to drop for ActionModify.
	RemoveHeaders []string `json:"remove_headers,omitempty"`
	// ErrorReason is the net::ERR_* reason for ActionAbort (default
	// "BlockedByClient", matching how an ad-blocker denies a request).
	ErrorReason string `json:"error_reason,omitempty"`
}

// Validate checks the rule for internal consistency. It is intentionally strict
// so a malformed rule is rejected at configuration time, not mid-intercept.
func (r RouteRule) Validate() error {
	if strings.TrimSpace(r.Pattern) == "" {
		return fmt.Errorf("nettoolkit: route rule requires a non-empty pattern")
	}
	if !r.Action.Valid() {
		return fmt.Errorf("nettoolkit: route rule %q has unknown action %q", r.Pattern, r.Action)
	}
	if r.Action == ActionFulfill && r.Status < 100 {
		return fmt.Errorf("nettoolkit: fulfill rule %q requires a status >= 100", r.Pattern)
	}
	return nil
}

// Match reports whether url is matched by the rule's pattern.
func (r RouteRule) Match(url string) bool { return MatchPattern(r.Pattern, url) }

// MatchPattern matches url against pattern. A pattern with glob metacharacters
// ('*' or '?') is matched as a glob; otherwise it is matched as a URL prefix
// (the authorized_targets convention). Matching is case-sensitive, as URLs are.
func MatchPattern(pattern, url string) bool {
	if pattern == "" {
		return false
	}
	if strings.ContainsAny(pattern, "*?") {
		return globMatch(pattern, url)
	}
	return strings.HasPrefix(url, pattern)
}

// globMatch is a backtracking wildcard matcher supporting '*' (zero or more of
// any character) and '?' (exactly one). It is iterative with a single backtrack
// point, so it is linear in the common case and never allocates.
func globMatch(pattern, s string) bool {
	var p, si int
	star, mark := -1, 0 // star == -1 means "no '*' seen yet"
	n, m := len(pattern), len(s)
	for si < m {
		if p < n && pattern[p] == '?' {
			// '?' matches exactly one character.
			p++
			si++
			continue
		}
		if p < n && pattern[p] == '*' {
			// '*' matches zero or more; remember where we could backtrack to.
			star = p
			mark = si
			p++
			continue
		}
		if p < n && pattern[p] == s[si] {
			p++
			si++
			continue
		}
		if star != -1 {
			// Mismatch after a '*': backtrack and let the '*' consume one more.
			p = star + 1
			mark++
			si = mark
			continue
		}
		return false
	}
	// Tail: any remaining pattern chars must all be '*'.
	for p < n && pattern[p] == '*' {
		p++
	}
	return p == n
}

// RuleSet is an ordered collection of route rules. The first matching rule
// wins, so more-specific rules must be declared before broader ones.
type RuleSet struct {
	rules []RouteRule
}

// NewRuleSet validates and returns a RuleSet. It rejects the whole set if any
// rule is invalid, so a partial application can never take effect.
func NewRuleSet(rules []RouteRule) (RuleSet, error) {
	rs := RuleSet{rules: make([]RouteRule, 0, len(rules))}
	for _, r := range rules {
		if err := r.Validate(); err != nil {
			return RuleSet{}, err
		}
		rs.rules = append(rs.rules, r)
	}
	return rs, nil
}

// Resolve returns the first rule whose pattern matches url, or nil for
// passthrough. The second return is false when no rule matches.
func (rs RuleSet) Resolve(url string) (RouteRule, bool) {
	for _, r := range rs.rules {
		if r.Match(url) {
			return r, true
		}
	}
	return RouteRule{}, false
}

// Len reports the number of rules in the set.
func (rs RuleSet) Len() int { return len(rs.rules) }

// Guard is the engine-level authorized-targets allowlist (#330 reuses the
// #87/#89 authorized_targets primitive). When Allowed is empty every target is
// authorized (fail-open, matching StealthOptions semantics); otherwise a
// request URL must carry an Allowed prefix to proceed.
type Guard struct {
	Allowed []string
}

// Authorized reports whether url is permitted by the guard.
func (g Guard) Authorized(url string) bool {
	if len(g.Allowed) == 0 {
		return true
	}
	for _, p := range g.Allowed {
		if p != "" && MatchPattern(p, url) {
			return true
		}
	}
	return false
}

// AuditEntry records one guard denial for the violation audit trail.
type AuditEntry struct {
	URL    string    `json:"url"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// AuditLog is a bounded ring of guard denials. It is not safe for concurrent
// use by itself; the intercept handler serializes access.
type AuditLog struct {
	entries []AuditEntry
	max     int
}

// NewAuditLog returns a log retaining at most max entries (max <= 0 → 256).
func NewAuditLog(max int) *AuditLog {
	if max <= 0 {
		max = 256
	}
	return &AuditLog{max: max}
}

// Record appends a denial, evicting the oldest entry when full.
func (al *AuditLog) Record(url, reason string, at time.Time) {
	if al == nil {
		return
	}
	al.entries = append(al.entries, AuditEntry{URL: url, Reason: reason, At: at})
	if len(al.entries) > al.max {
		al.entries = al.entries[len(al.entries)-al.max:]
	}
}

// Entries returns the retained denials, oldest first.
func (al *AuditLog) Entries() []AuditEntry {
	if al == nil {
		return nil
	}
	out := make([]AuditEntry, len(al.entries))
	copy(out, al.entries)
	return out
}

// Len reports the number of retained entries.
func (al *AuditLog) Len() int {
	if al == nil {
		return 0
	}
	return len(al.entries)
}
