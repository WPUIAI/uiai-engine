package nettoolkit

import (
	"fmt"
	"strings"
	"time"
)

// JournalEntry is one recorded request/response exchange in the HAR-like
// journal. It captures everything needed to re-issue the request during replay
// (method, URL, request headers, request body) plus the observed response.
type JournalEntry struct {
	URL             string            `json:"url"`
	Method          string            `json:"method"`
	RequestHeaders  map[string]string `json:"request_headers,omitempty"`
	RequestBody     string            `json:"request_body,omitempty"`
	Status          int               `json:"status,omitempty"`
	ResponseHeaders map[string]string `json:"response_headers,omitempty"`
	ResponseBody    string            `json:"response_body,omitempty"`
	At              time.Time         `json:"at"`
}

// Journal is a bounded, ordered collection of JournalEntry values. Recording is
// FIFO; when the cap is exceeded the oldest entries are evicted so a long soak
// cannot grow the journal without bound.
type Journal struct {
	entries []JournalEntry
	max     int
}

// NewJournal returns a journal retaining at most max entries (max <= 0 → 512).
func NewJournal(max int) *Journal {
	if max <= 0 {
		max = 512
	}
	return &Journal{max: max}
}

// Record appends an entry, evicting the oldest when full.
func (j *Journal) Record(e JournalEntry) {
	if j == nil {
		return
	}
	j.entries = append(j.entries, e)
	if len(j.entries) > j.max {
		j.entries = j.entries[len(j.entries)-j.max:]
	}
}

// Entries returns the retained entries, oldest first.
func (j *Journal) Entries() []JournalEntry {
	if j == nil {
		return nil
	}
	out := make([]JournalEntry, len(j.entries))
	copy(out, j.entries)
	return out
}

// Len reports the number of retained entries.
func (j *Journal) Len() int {
	if j == nil {
		return 0
	}
	return len(j.entries)
}

// Clear drops all retained entries.
func (j *Journal) Clear() {
	if j == nil {
		return
	}
	j.entries = nil
}

// ReplayRequest is a transport-agnostic request the caller should re-issue.
// The vision layer executes these through the page (so they inherit the
// session's cookies/auth); a future HTTP layer could execute them directly.
type ReplayRequest struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
}

func (r ReplayRequest) clone() ReplayRequest {
	out := r
	if r.Headers != nil {
		out.Headers = make(map[string]string, len(r.Headers))
		for k, v := range r.Headers {
			out.Headers[k] = v
		}
	}
	return out
}

// BodyReplacement is an old→new substring substitution applied to a request
// body during replay (e.g. swapping a stale CSRF token for a fresh one).
type BodyReplacement struct {
	Old string `json:"old"`
	New string `json:"new"`
}

// Mutation describes how to alter a recorded request before re-issuing it.
// All fields are optional; an empty Mutation is a faithful re-issue. Header
// names are matched case-sensitively against the recorded headers.
type Mutation struct {
	SetHeaders    map[string]string `json:"set_headers,omitempty"`
	RemoveHeaders []string          `json:"remove_headers,omitempty"`
	Body          *string           `json:"body,omitempty"`
	BodyReplace   *BodyReplacement  `json:"body_replace,omitempty"`
}

// Apply returns a copy of req with the mutation applied. It never mutates the
// receiver, so one Mutation can be reused across many requests.
func (m Mutation) Apply(req ReplayRequest) ReplayRequest {
	out := req.clone()
	if out.Headers == nil && (len(m.SetHeaders) > 0 || len(m.RemoveHeaders) > 0) {
		out.Headers = make(map[string]string, len(m.SetHeaders))
	}
	for k, v := range m.SetHeaders {
		out.Headers[k] = v
	}
	for _, k := range m.RemoveHeaders {
		delete(out.Headers, k)
	}
	if m.Body != nil {
		out.Body = *m.Body
	}
	if m.BodyReplace != nil && m.BodyReplace.Old != "" {
		out.Body = strings.ReplaceAll(out.Body, m.BodyReplace.Old, m.BodyReplace.New)
	}
	return out
}

// Replay converts the journal into the list of requests to re-issue, applying
// each mutation in order. The journal itself is left unchanged.
func (j *Journal) Replay(mutations ...Mutation) []ReplayRequest {
	if j == nil {
		return nil
	}
	out := make([]ReplayRequest, 0, len(j.entries))
	for _, e := range j.entries {
		req := ReplayRequest{URL: e.URL, Method: e.Method, Headers: cloneStringMap(e.RequestHeaders), Body: e.RequestBody}
		for _, m := range mutations {
			req = m.Apply(req)
		}
		out = append(out, req)
	}
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ProbePlan describes a paced rate-limit probe: issue Count requests to URL,
// IntervalMS apart, and observe the status timeline to find the throttling
// threshold. Executing the plan is the caller's job (the vision layer paces it
// through the page); the plan itself is pure data.
type ProbePlan struct {
	URL        string `json:"url"`
	Count      int    `json:"count"`
	IntervalMS int    `json:"interval_ms"`
}

// Validate checks the plan for sane bounds so a probe cannot spin unbounded.
func (p ProbePlan) Validate() error {
	if strings.TrimSpace(p.URL) == "" {
		return fmt.Errorf("nettoolkit: probe plan requires a URL")
	}
	if p.Count <= 0 {
		return fmt.Errorf("nettoolkit: probe plan requires count > 0")
	}
	if p.Count > 1000 {
		return fmt.Errorf("nettoolkit: probe plan count %d exceeds the 1000-request ceiling", p.Count)
	}
	if p.IntervalMS < 0 {
		return fmt.Errorf("nettoolkit: probe plan interval_ms must be >= 0")
	}
	return nil
}
