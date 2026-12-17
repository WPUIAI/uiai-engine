package vision

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	gsonvalue "github.com/ysmood/gson"

	"github.com/WPUIAI/uiai-engine/internal/nettoolkit"
)

// This file wires the dependency-free #330 nettoolkit core into a live session
// using CDP's Fetch domain. Design notes:
//
//   - Interception is enabled per session via rod's EachEvent, which turns on
//     the Fetch domain with no patterns (every request is paused at the request
//     stage). Guard + rule filtering then happen in the handler, so the rule set
//     can be reconfigured live without re-enabling the domain.
//   - The Fetch domain is separate from the Network domain that diagnostics
//     already owns; enabling Fetch here does not disturb diagnostics.
//   - Recording captures the request side of every exchange (plus the mocked
//     response when a rule fulfills). Replay re-issues those requests through
//     the page itself, so they inherit the session's cookies/auth — which is
//     what makes a mutated-CSRF login replay meaningfully rejected by the
//     server rather than by a missing session cookie.
//   - The bounded journal/audit rings live in nettoolkit; this layer only feeds
//     them and executes their pure-data outputs.

// InterceptConfig is the API/wire shape for turning on (or reconfiguring) a
// session's network interception.
type InterceptConfig struct {
	// Rules are applied first-match-wins; see nettoolkit.RouteRule.
	Rules []nettoolkit.RouteRule `json:"rules"`
	// Allowed is the authorized-targets allowlist. Empty = fail open.
	Allowed []string `json:"allowed"`
	// Record enables capturing exchanges into the replay journal.
	Record bool `json:"record"`
	// JournalMax overrides the journal ring size (0 = nettoolkit default).
	JournalMax int `json:"journal_max"`
}

// InterceptStatus is the read-only snapshot reported for a session.
type InterceptStatus struct {
	Enabled    bool `json:"enabled"`
	Rules      int  `json:"rules"`
	Allowed    int  `json:"allowed"`
	Record     bool `json:"record"`
	JournalLen int  `json:"journal_len"`
	AuditLen   int  `json:"audit_len"`
}

// ReplayResult is the outcome of re-issuing one recorded request.
type ReplayResult struct {
	URL    string `json:"url"`
	Method string `json:"method"`
	Status int    `json:"status"`
	Body   string `json:"body,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ProbeHit is one observation from a paced rate-limit probe.
type ProbeHit struct {
	N         int    `json:"n"`
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

// interceptController applies route rules and the authorized-targets guard to a
// session's traffic, records exchanges, and executes replays/probes through the
// page. All mutable state is guarded by mu; the Fetch handler reads a snapshot
// under the lock and then performs CDP I/O without holding it.
type interceptController struct {
	page *rod.Page

	mu        sync.Mutex
	enabled   bool
	replaying bool
	record    bool
	rules     *nettoolkit.RuleSet
	guard     *nettoolkit.Guard
	cancel    func()

	audit   *nettoolkit.AuditLog
	journal *nettoolkit.Journal
}

func newInterceptController(page *rod.Page) *interceptController {
	return &interceptController{
		page:    page,
		audit:   nettoolkit.NewAuditLog(0),
		journal: nettoolkit.NewJournal(0),
	}
}

// Enable turns on (or live-reconfigures) interception. The Fetch domain is
// turned on exactly once; later calls only swap the rule set / guard / record
// flag, which the running handler picks up on the next request.
func (c *interceptController) Enable(cfg InterceptConfig) error {
	rules, err := nettoolkit.NewRuleSet(cfg.Rules)
	if err != nil {
		return err
	}
	if cfg.JournalMax > 0 {
		c.journal = nettoolkit.NewJournal(cfg.JournalMax)
	}
	c.mu.Lock()
	c.rules = &rules
	c.guard = &nettoolkit.Guard{Allowed: cfg.Allowed}
	c.record = cfg.Record
	first := !c.enabled
	c.enabled = true
	c.mu.Unlock()
	if first {
		c.start()
	}
	return nil
}

// start turns on the Fetch domain and runs the event loop for the session's
// lifetime. It mirrors the diagnostics subscription: a WithCancel page scope
// whose cancel is invoked on session close, so the goroutine never leaks.
func (c *interceptController) start() {
	eventPage, cancel := c.page.WithCancel()
	c.cancel = cancel
	go eventPage.EachEvent(c.onRequestPaused)()
}

// Stop disables interception and tears down the event subscription.
func (c *interceptController) Stop() {
	c.mu.Lock()
	c.enabled = false
	cancel := c.cancel
	c.cancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// onRequestPaused is the Fetch.requestPaused handler. It runs on the event
// goroutine; CDP commands are issued against the base page (not the cancelable
// scope) so a concurrent Stop cannot race an in-flight fulfill/continue.
func (c *interceptController) onRequestPaused(evt *proto.FetchRequestPaused) {
	c.mu.Lock()
	enabled, record, replaying := c.enabled, c.record, c.replaying
	rules, guard := c.rules, c.guard
	c.mu.Unlock()

	if !enabled || rules == nil {
		c.continueRequest(evt.RequestID)
		return
	}

	url := evt.Request.URL

	// Guardrail first: an unauthorized target is denied (and audited) before any
	// rule gets a chance to fulfill it, so a mock can never leak a denied host.
	if guard != nil && !guard.Authorized(url) {
		c.audit.Record(url, "guard_denied", time.Now().UTC())
		if err := (proto.FetchFailRequest{
			RequestID:   evt.RequestID,
			ErrorReason: proto.NetworkErrorReasonBlockedByClient,
		}).Call(c.page); err != nil {
			log.Printf("[intercept] guard denial failed for %s: %v", url, err)
		}
		return
	}

	rule, matched := rules.Resolve(url)
	if !matched {
		c.continueRequest(evt.RequestID)
		if record && !replaying {
			c.journal.Record(journalEntryFor(evt, nil, 0, ""))
		}
		return
	}

	switch rule.Action {
	case nettoolkit.ActionFulfill:
		status := rule.Status
		if status == 0 {
			status = 200
		}
		req := proto.FetchFulfillRequest{
			RequestID:       evt.RequestID,
			ResponseCode:    status,
			ResponseHeaders: toFetchHeaders(rule.Headers),
			Body:            []byte(rule.Body),
		}
		if err := req.Call(c.page); err != nil {
			log.Printf("[intercept] fulfillRequest failed for %s: %v", url, err)
		}
		if record && !replaying {
			c.journal.Record(journalEntryFor(evt, rule.Headers, status, rule.Body))
		}
	case nettoolkit.ActionAbort:
		reason := proto.NetworkErrorReason(rule.ErrorReason)
		if reason == "" {
			reason = proto.NetworkErrorReasonBlockedByClient
		}
		if err := (proto.FetchFailRequest{RequestID: evt.RequestID, ErrorReason: reason}).Call(c.page); err != nil {
			log.Printf("[intercept] abort failed for %s: %v", url, err)
		}
		if record && !replaying {
			c.journal.Record(journalEntryFor(evt, nil, 0, ""))
		}
	case nettoolkit.ActionModify:
		headers := mergeRequestHeaders(evt.Request.Headers, rule.Headers, rule.RemoveHeaders)
		if err := (proto.FetchContinueRequest{RequestID: evt.RequestID, Headers: headers}).Call(c.page); err != nil {
			log.Printf("[intercept] modify failed for %s: %v", url, err)
		}
		if record && !replaying {
			c.journal.Record(journalEntryFor(evt, nil, 0, ""))
		}
	default: // ActionPassthrough
		c.continueRequest(evt.RequestID)
		if record && !replaying {
			c.journal.Record(journalEntryFor(evt, nil, 0, ""))
		}
	}
}

func (c *interceptController) continueRequest(id proto.FetchRequestID) {
	if err := (proto.FetchContinueRequest{RequestID: id}).Call(c.page); err != nil {
		log.Printf("[intercept] continueRequest failed: %v", err)
	}
}

// Status snapshots the controller for the API.
func (c *interceptController) Status() InterceptStatus {
	c.mu.Lock()
	st := InterceptStatus{
		Enabled: c.enabled,
		Record:  c.record,
	}
	if c.rules != nil {
		st.Rules = c.rules.Len()
	}
	if c.guard != nil {
		st.Allowed = len(c.guard.Allowed)
	}
	c.mu.Unlock()
	st.JournalLen = c.journal.Len()
	st.AuditLen = c.audit.Len()
	return st
}

// Journal returns the retained exchanges, oldest first.
func (c *interceptController) Journal() []nettoolkit.JournalEntry { return c.journal.Entries() }

// Audit returns the retained guard denials, oldest first.
func (c *interceptController) Audit() []nettoolkit.AuditEntry { return c.audit.Entries() }

// ClearJournal drops the recorded exchanges (e.g. before a fresh capture).
func (c *interceptController) ClearJournal() { c.journal.Clear() }

// Replay re-issues the journal's requests (each with the mutations applied in
// order) through the page, so they inherit the session's cookies/auth. Recording
// is suspended while replaying so the journal is not polluted with its own
// echoes.
func (c *interceptController) Replay(mutations ...nettoolkit.Mutation) []ReplayResult {
	requests := c.journal.Replay(mutations...)
	c.mu.Lock()
	c.replaying = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.replaying = false
		c.mu.Unlock()
	}()

	results := make([]ReplayResult, 0, len(requests))
	for _, rr := range requests {
		results = append(results, c.fetchViaPage(rr))
	}
	return results
}

// Probe executes a paced rate-limit probe through the page in a single eval, so
// the pacing clock is the renderer's (no CDP round-trip jitter between hits).
func (c *interceptController) Probe(plan nettoolkit.ProbePlan) ([]ProbeHit, error) {
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(map[string]interface{}{
		"url":      plan.URL,
		"count":    plan.Count,
		"interval": plan.IntervalMS,
	})
	if err != nil {
		return nil, err
	}
	res, err := c.page.Eval(`async (payloadJson) => {
		const plan = JSON.parse(payloadJson);
		const hits = [];
		for (let i = 0; i < plan.count; i++) {
			if (i > 0 && plan.interval > 0) {
				await new Promise(r => setTimeout(r, plan.interval));
			}
			const t0 = performance.now();
			try {
				const resp = await fetch(plan.url, {method: 'GET', cache: 'no-store'});
				await resp.text();
				hits.push({n: i + 1, status: resp.status, latency_ms: Math.round(performance.now() - t0)});
			} catch (e) {
				hits.push({n: i + 1, status: 0, latency_ms: Math.round(performance.now() - t0), error: String(e)});
			}
		}
		return JSON.stringify(hits);
	}`, string(payload))
	if err != nil {
		return nil, err
	}
	if res == nil || res.Type != proto.RuntimeRemoteObjectTypeString {
		return nil, fmt.Errorf("probe returned no result")
	}
	var hits []ProbeHit
	if err := json.Unmarshal([]byte(res.Value.Str()), &hits); err != nil {
		return nil, err
	}
	return hits, nil
}

// fetchViaPage re-issues one request via an in-page fetch (inherits cookies).
// The request is passed as a JSON string and parsed in JS so the argument
// crossing is unambiguous regardless of rod's arg marshaling.
func (c *interceptController) fetchViaPage(rr nettoolkit.ReplayRequest) ReplayResult {
	payload, err := json.Marshal(map[string]interface{}{
		"url":     rr.URL,
		"method":  rr.Method,
		"headers": rr.Headers,
		"body":    rr.Body,
	})
	if err != nil {
		return ReplayResult{URL: rr.URL, Method: rr.Method, Error: err.Error()}
	}
	res, err := c.page.Eval(`async (payloadJson) => {
		const req = JSON.parse(payloadJson);
		const init = {method: req.method || 'GET', cache: 'no-store'};
		if (req.headers) init.headers = req.headers;
		if (req.body && req.method !== 'GET' && req.method !== 'HEAD') init.body = req.body;
		try {
			const resp = await fetch(req.url, init);
			const text = await resp.text();
			return JSON.stringify({status: resp.status, body: text.slice(0, 16384)});
		} catch (e) {
			return JSON.stringify({error: String(e)});
		}
	}`, string(payload))
	if err != nil {
		return ReplayResult{URL: rr.URL, Method: rr.Method, Error: err.Error()}
	}
	if res == nil || res.Type != proto.RuntimeRemoteObjectTypeString {
		return ReplayResult{URL: rr.URL, Method: rr.Method, Error: "no result"}
	}
	var out struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal([]byte(res.Value.Str()), &out); err != nil {
		return ReplayResult{URL: rr.URL, Method: rr.Method, Error: err.Error()}
	}
	if out.Error != "" {
		return ReplayResult{URL: rr.URL, Method: rr.Method, Error: out.Error}
	}
	return ReplayResult{URL: rr.URL, Method: rr.Method, Status: out.Status, Body: out.Body}
}

// journalEntryFor builds a journal entry from a paused request, optionally
// filling in a mocked response.
func journalEntryFor(evt *proto.FetchRequestPaused, respHeaders map[string]string, status int, respBody string) nettoolkit.JournalEntry {
	return nettoolkit.JournalEntry{
		URL:             evt.Request.URL,
		Method:          evt.Request.Method,
		RequestHeaders:  networkHeadersToMap(evt.Request.Headers),
		RequestBody:     evt.Request.PostData,
		Status:          status,
		ResponseHeaders: respHeaders,
		ResponseBody:    respBody,
		At:              time.Now().UTC(),
	}
}

// networkHeadersToMap flattens CDP's NetworkHeaders (map[string]gson.JSON) into
// plain strings; repeated headers are comma-joined, matching fetch semantics.
func networkHeadersToMap(h proto.NetworkHeaders) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = gsonValueString(v)
	}
	return out
}

func gsonValueString(v gsonvalue.JSON) string {
	switch val := v.Val().(type) {
	case string:
		return val
	case []interface{}:
		parts := make([]string, 0, len(val))
		for _, p := range val {
			if s, ok := p.(string); ok {
				parts = append(parts, s)
			} else {
				parts = append(parts, fmt.Sprint(p))
			}
		}
		return strings.Join(parts, ", ")
	case nil:
		return ""
	default:
		return fmt.Sprint(val)
	}
}

// toFetchHeaders converts a header map into CDP's ordered header-entry list.
func toFetchHeaders(h map[string]string) []*proto.FetchHeaderEntry {
	if len(h) == 0 {
		return nil
	}
	out := make([]*proto.FetchHeaderEntry, 0, len(h))
	for k, v := range h {
		out = append(out, &proto.FetchHeaderEntry{Name: k, Value: v})
	}
	return out
}

// mergeRequestHeaders applies a modify rule's header overrides/removals on top
// of the request's original headers.
func mergeRequestHeaders(orig proto.NetworkHeaders, set map[string]string, remove []string) []*proto.FetchHeaderEntry {
	m := networkHeadersToMap(orig)
	if m == nil {
		m = make(map[string]string)
	}
	for k, v := range set {
		m[k] = v
	}
	for _, k := range remove {
		delete(m, k)
	}
	return toFetchHeaders(m)
}

// --- Session-facing API -----------------------------------------------------

// EnableInterception turns on (or reconfigures) this session's network
// interception (#330). It is safe to call repeatedly; the Fetch domain is
// enabled once and the rule set / guard / record flag update live.
func (s *Session) EnableInterception(cfg InterceptConfig) error {
	if s.page == nil {
		return fmt.Errorf("session %s has no page", s.ID)
	}
	s.mu.Lock()
	if s.intercept == nil {
		s.intercept = newInterceptController(s.page)
	}
	ic := s.intercept
	s.mu.Unlock()
	return ic.Enable(cfg)
}

// InterceptStatus reports this session's interception state.
func (s *Session) InterceptStatus() InterceptStatus {
	s.mu.Lock()
	ic := s.intercept
	s.mu.Unlock()
	if ic == nil {
		return InterceptStatus{}
	}
	return ic.Status()
}

// InterceptJournal returns the recorded exchanges, oldest first.
func (s *Session) InterceptJournal() []nettoolkit.JournalEntry {
	s.mu.Lock()
	ic := s.intercept
	s.mu.Unlock()
	if ic == nil {
		return nil
	}
	return ic.Journal()
}

// InterceptAudit returns the guard denials, oldest first.
func (s *Session) InterceptAudit() []nettoolkit.AuditEntry {
	s.mu.Lock()
	ic := s.intercept
	s.mu.Unlock()
	if ic == nil {
		return nil
	}
	return ic.Audit()
}

// ClearInterceptJournal drops the recorded exchanges.
func (s *Session) ClearInterceptJournal() {
	s.mu.Lock()
	ic := s.intercept
	s.mu.Unlock()
	if ic != nil {
		ic.ClearJournal()
	}
}

// ReplayIntercepted re-issues the journal's requests through the page with the
// given mutations applied in order.
func (s *Session) ReplayIntercepted(mutations []nettoolkit.Mutation) []ReplayResult {
	s.mu.Lock()
	ic := s.intercept
	s.mu.Unlock()
	if ic == nil {
		return nil
	}
	return ic.Replay(mutations...)
}

// ProbeRateLimit executes a paced probe against a URL through the page.
func (s *Session) ProbeRateLimit(plan nettoolkit.ProbePlan) ([]ProbeHit, error) {
	s.mu.Lock()
	ic := s.intercept
	s.mu.Unlock()
	if ic == nil {
		return nil, fmt.Errorf("interception is not enabled for session %s", s.ID)
	}
	return ic.Probe(plan)
}

// stopInterceptLocked tears down interception on session close. The caller must
// hold s.mu — mirroring the diagnosticsCancel / stopScreencastLocked close-path
// convention — so this variant does not re-acquire it (Go mutexes are not
// reentrant, and closeSession already holds sess.mu for its whole body).
func (s *Session) stopInterceptLocked() {
	ic := s.intercept
	s.intercept = nil
	if ic != nil {
		ic.Stop()
	}
}
