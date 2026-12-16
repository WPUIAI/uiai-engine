// Package privatectx implements the #333 provider-auth capacity model:
// provider-authenticated browser capacity is admitted in ISOLATED contexts
// (trust class private_ephemeral), never in raw pages or shared profiles.
//
// It exposes private_context_slots separately from the vision pool's page
// slots, with reservation/ETA, and binds each reservation to an exact
// actor/project/node/origin-allowlist/expiry/mutation-authority contract.
//
// The package is dependency-free (stdlib only), like internal/identity and
// internal/proxypool: it is a canonical source other packages import one-way.
package privatectx

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// TrustClass is the provider-credential trust tier of a browser context.
type TrustClass string

const (
	// TrustPublicDemo marks public os.focusa.dev / demo profiles. They are
	// NEVER eligible for provider credentials (residue is public by design).
	TrustPublicDemo TrustClass = "public_demo"
	// TrustShared marks a shared (non-isolated) profile. Provider auth FAILS
	// CLOSED here: the credential could leak to every other session on it.
	TrustShared TrustClass = "shared"
	// TrustPrivateEphemeral marks an isolated, ephemeral context — the only
	// tier eligible to hold provider credentials.
	TrustPrivateEphemeral TrustClass = "private_ephemeral"
)

// Eligible reports whether a trust class may hold provider credentials. Only
// private_ephemeral qualifies; shared fails closed and public/demo is
// ineligible (#333).
func Eligible(tc TrustClass) bool { return tc == TrustPrivateEphemeral }

// ProfileAttributes is the minimal, dependency-free view of a browser profile
// used to classify its trust tier. Callers map their own profile type onto it.
type ProfileAttributes struct {
	Name        string
	IsDemo      bool // public os.focusa.dev / demo profile
	IsShared    bool // shared, non-isolated profile
	IsEphemeral bool // isolated ephemeral context
}

// Classify maps profile attributes to a trust tier. Demo wins (public by
// design); an isolated non-shared ephemeral context is private_ephemeral;
// everything else is shared (the conservative default).
func Classify(a ProfileAttributes) TrustClass {
	if a.IsDemo {
		return TrustPublicDemo
	}
	if a.IsEphemeral && !a.IsShared {
		return TrustPrivateEphemeral
	}
	return TrustShared
}

// Reservation binds one private-context slot to an exact authority contract.
type Reservation struct {
	ID                string    `json:"id"`
	Actor             string    `json:"actor,omitempty"`
	Project           string    `json:"project,omitempty"`
	Node              string    `json:"node,omitempty"`
	OriginAllowlist   []string  `json:"origin_allowlist,omitempty"`
	ExpiresAt         time.Time `json:"expires_at,omitempty"`
	MutationAuthority bool      `json:"mutation_authority"`
	CreatedAt         time.Time `json:"created_at"`
}

// Status is the observable state of the private-context admission controller.
type Status struct {
	MaxSlots     int           `json:"max_slots"`
	Used         int           `json:"used"`
	Free         int           `json:"free"`
	ETASeconds   float64       `json:"eta_seconds"` // 0 = a slot is free now
	Reservations []Reservation `json:"reservations"`
}

// Admission is a concurrency-safe private_context_slots controller. It is
// deliberately separate from the vision pool's page_slots: provider-auth
// capacity is its own bounded resource.
type Admission struct {
	mu         sync.Mutex
	max        int
	reserved   map[string]*Reservation
	defaultTTL time.Duration
	now        func() time.Time // injectable for tests
}

// NewAdmission constructs an admission controller. max <= 0 disables private
// contexts entirely (every reservation fails closed). defaultTTL bounds a
// reservation when the caller does not set an explicit expiry.
func NewAdmission(max int, defaultTTL time.Duration) *Admission {
	return &Admission{
		max:        max,
		reserved:   map[string]*Reservation{},
		defaultTTL: defaultTTL,
		now:        time.Now,
	}
}

// Reserve admits a private context, binding it to the reservation contract.
// It fails closed when the pool is full (the error carries the ETA) or when
// private contexts are disabled. Expired reservations are swept first.
func (a *Admission) Reserve(r Reservation) (*Reservation, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepExpiredLocked()
	if a.max <= 0 {
		return nil, fmt.Errorf("private contexts are disabled (private_context_slots=0)")
	}
	if r.ID == "" {
		return nil, fmt.Errorf("reservation requires an id")
	}
	if len(a.reserved) >= a.max {
		return nil, fmt.Errorf("private_context_slots exhausted (%d/%d): eta %s",
			len(a.reserved), a.max, a.etaLocked().Round(time.Second))
	}
	if _, dup := a.reserved[r.ID]; dup {
		return nil, fmt.Errorf("reservation %q already exists", r.ID)
	}
	now := a.now()
	r.CreatedAt = now
	if r.ExpiresAt.IsZero() {
		if a.defaultTTL > 0 {
			r.ExpiresAt = now.Add(a.defaultTTL)
		}
	}
	stored := r
	a.reserved[r.ID] = &stored
	out := stored
	return &out, nil
}

// Release frees a reservation by id. Releasing an unknown id is a no-op.
func (a *Admission) Release(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.reserved, id)
}

// ETA reports how long until a slot frees: 0 when a slot is available now,
// otherwise the duration until the earliest-expiring reservation expires.
func (a *Admission) ETA() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepExpiredLocked()
	return a.etaLocked()
}

func (a *Admission) etaLocked() time.Duration {
	if a.max <= 0 || len(a.reserved) < a.max {
		return 0
	}
	now := a.now()
	var earliest time.Time
	for _, r := range a.reserved {
		if r.ExpiresAt.IsZero() {
			return 0 // a non-expiring reservation exists but pool is full: no ETA
		}
		if earliest.IsZero() || r.ExpiresAt.Before(earliest) {
			earliest = r.ExpiresAt
		}
	}
	if earliest.IsZero() {
		return 0
	}
	if d := earliest.Sub(now); d > 0 {
		return d
	}
	return 0
}

// Status snapshots the controller for the health/observability endpoint.
func (a *Admission) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepExpiredLocked()
	out := Status{
		MaxSlots:   a.max,
		Used:       len(a.reserved),
		Free:       a.max - len(a.reserved),
		ETASeconds: a.etaLocked().Seconds(),
	}
	if out.Free < 0 {
		out.Free = 0
	}
	for _, r := range a.reserved {
		out.Reservations = append(out.Reservations, *r)
	}
	sort.Slice(out.Reservations, func(i, j int) bool {
		return out.Reservations[i].ID < out.Reservations[j].ID
	})
	return out
}

// AdmitProviderAuth is the #333 fail-closed gate: provider credentials are
// admitted only in a private_ephemeral context, and only when a slot is free.
func (a *Admission) AdmitProviderAuth(r Reservation, trust TrustClass) (*Reservation, error) {
	if !Eligible(trust) {
		return nil, fmt.Errorf("provider auth requires a private_ephemeral context (got %q): shared profiles fail closed, public/demo profiles are ineligible", trust)
	}
	return a.Reserve(r)
}

func (a *Admission) sweepExpiredLocked() {
	now := a.now()
	for id, r := range a.reserved {
		if !r.ExpiresAt.IsZero() && r.ExpiresAt.Before(now) {
			delete(a.reserved, id)
		}
	}
}
