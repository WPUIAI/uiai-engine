package routes

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sync"
	"time"
)

func retryableSearchStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || (status >= 500 && status < 600)
}

const searchBreakerThreshold = 2
const searchBreakerBaseDelay = 30 * time.Second
const searchBreakerMaxDelay = 5 * time.Minute

type searchBreakersKey struct{}
type searchCircuit struct {
	failures, opens int
	until           time.Time
	probe           bool
	generation      uint64
}
type searchAttempt struct {
	generation uint64
	probe      bool
}

// SearchRuntime belongs to one engine/search router, not a tenant-global map.
// Only supported provider ids enter this bounded, value-free transient state.
type SearchRuntime struct {
	quotaSequences    map[string]uint64
	quotaObservations map[string]searchQuotaObservation
	ddgNextRequest    time.Time
	mu                sync.Mutex
	now               func() time.Time
	circuits          map[string]searchCircuit
	telemetry         map[string]*searchProviderTelemetry // #357 piece 4 challenge/escalation counts
	// escalator is the #357 browser-escalation glue. It is set once at server
	// startup (before any request is served) and read-only thereafter, so it
	// needs no lock. A nil value means vision is unavailable and challenges stay
	// hard errors.
	escalator SearchBrowserEscalator
}
type searchCircuitStatus struct {
	State               string `json:"state"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	RetryAfterSeconds   int    `json:"retry_after_seconds"`
	ProbeInFlight       bool   `json:"probe_in_flight"`
}
type searchCircuitOpenError struct{ retryAfter int }

func (*searchCircuitOpenError) Error() string { return "search provider circuit is cooling down" }

// searchProviderTelemetry counts real per-provider challenge events and the
// browser escalations that resolved them (#357 piece 4). Cumulative since engine
// start; surfaced in the provider inventory so operators and agents can see which
// providers are running hot and whether escalation is carrying the load.
type searchProviderTelemetry struct {
	ChallengeCount  int `json:"challenge_count"`
	EscalationCount int `json:"escalation_count"`
}

func newSearchBreakers(now func() time.Time) *SearchRuntime {
	return &SearchRuntime{now: now, circuits: make(map[string]searchCircuit), telemetry: make(map[string]*searchProviderTelemetry)}
}

// SetBrowserEscalator wires the #357 browser-escalation glue. It is intended to
// be called once at server startup, before requests are served; the field is
// read-only thereafter, so no locking is required. Passing nil disables
// escalation (challenges remain hard errors).
func (b *SearchRuntime) SetBrowserEscalator(e SearchBrowserEscalator) {
	if b == nil {
		return
	}
	b.escalator = e
}
func searchBreakersFor(req *http.Request) *SearchRuntime {
	b, _ := req.Context().Value(searchBreakersKey{}).(*SearchRuntime)
	return b
}
func (b *SearchRuntime) acquire(id string) (searchAttempt, int) {
	if b == nil {
		return searchAttempt{}, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.circuits[id]
	now := b.now()
	if s.until.After(now) {
		return searchAttempt{}, int(math.Ceil(s.until.Sub(now).Seconds()))
	}
	if s.probe {
		return searchAttempt{}, 1
	}
	attempt := searchAttempt{generation: s.generation}
	if !s.until.IsZero() {
		s.probe = true
		attempt.probe = true
		b.circuits[id] = s
	}
	return attempt, 0
}
func (b *SearchRuntime) complete(id string, attempt searchAttempt, err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.circuits[id]
	if s.generation != attempt.generation {
		return
	} // An older response cannot reopen/clear a newer circuit.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if attempt.probe {
			s.probe = false
			b.circuits[id] = s
		}
		return
	}
	var upstream *upstreamSearchError
	retryAfter := ""
	if errors.As(err, &upstream) {
		if !retryableSearchStatus(upstream.status) {
			b.circuits[id] = searchCircuit{generation: s.generation + 1}
			return
		}
		retryAfter = upstream.retryAfter
	} else if err == nil {
		b.circuits[id] = searchCircuit{generation: s.generation + 1}
		return
	} else if !attempt.probe {
		return
	}
	// A failed recovery probe also backs off on value-free transport/read errors;
	// cancellation above never consumes this recovery opportunity.
	s.failures = min(searchBreakerThreshold, s.failures+1)
	if s.failures >= searchBreakerThreshold || attempt.probe {
		s.opens = min(s.opens+1, 5)
		delay := min(searchBreakerBaseDelay*time.Duration(1<<uint(s.opens-1)), searchBreakerMaxDelay)
		now := b.now()
		s.until = now.Add(delay)
		if seconds, e := time.ParseDuration(retryAfter + "s"); e == nil && seconds > 0 {
			if floor := now.Add(seconds); floor.After(s.until) {
				s.until = floor
			}
		} else if date, e := http.ParseTime(retryAfter); e == nil && date.After(s.until) {
			s.until = date
		}
		s.probe = false
		s.generation++
	}
	b.circuits[id] = s
}
func (b *SearchRuntime) status(id string) searchCircuitStatus {
	if b == nil {
		return searchCircuitStatus{State: "closed"}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.circuits[id]
	now := b.now()
	status := searchCircuitStatus{State: "closed", ConsecutiveFailures: s.failures, ProbeInFlight: s.probe}
	if s.until.After(now) {
		status.State = "open"
		status.RetryAfterSeconds = int(math.Ceil(s.until.Sub(now).Seconds()))
	} else if !s.until.IsZero() {
		status.State = "half_open"
		if s.probe {
			status.RetryAfterSeconds = 1
		}
	}
	return status
}

// recordChallenge counts one real provider challenge (#357 piece 4). Cached
// challenge hits do not call this, so the count tracks provider round-trips that
// were actually challenged, not negative-cache replays.
func (b *SearchRuntime) recordChallenge(id string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.telemetryLocked(id).ChallengeCount++
}

// recordEscalation counts one browser escalation that resolved a challenge
// (#357 piece 4).
func (b *SearchRuntime) recordEscalation(id string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.telemetryLocked(id).EscalationCount++
}

// telemetryLocked returns the telemetry entry for id, creating it if needed.
// The caller must hold b.mu.
func (b *SearchRuntime) telemetryLocked(id string) *searchProviderTelemetry {
	if b.telemetry == nil {
		b.telemetry = make(map[string]*searchProviderTelemetry)
	}
	t := b.telemetry[id]
	if t == nil {
		t = &searchProviderTelemetry{}
		b.telemetry[id] = t
	}
	return t
}

// providerTelemetry returns a copy of the telemetry for id (zero if none).
func (b *SearchRuntime) providerTelemetry(id string) searchProviderTelemetry {
	if b == nil {
		return searchProviderTelemetry{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if t, ok := b.telemetry[id]; ok {
		return *t
	}
	return searchProviderTelemetry{}
}

// NewSearchRuntime is shared only by one engine's search and health routes.
func NewSearchRuntime() *SearchRuntime { return newSearchBreakers(time.Now) }
func firstSearchRuntime(states ...*SearchRuntime) *SearchRuntime {
	if len(states) > 0 {
		return states[0]
	}
	return nil
}
