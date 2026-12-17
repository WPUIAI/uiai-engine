package privatectx

import (
	"testing"
	"time"
)

func TestClassifyTrustTiers(t *testing.T) {
	if got := Classify(ProfileAttributes{IsDemo: true, IsEphemeral: true}); got != TrustPublicDemo {
		t.Fatalf("demo should be public_demo, got %s", got)
	}
	if got := Classify(ProfileAttributes{IsEphemeral: true}); got != TrustPrivateEphemeral {
		t.Fatalf("isolated ephemeral should be private_ephemeral, got %s", got)
	}
	if got := Classify(ProfileAttributes{IsShared: true, IsEphemeral: true}); got != TrustShared {
		t.Fatalf("shared+ephemeral should be shared, got %s", got)
	}
	if got := Classify(ProfileAttributes{}); got != TrustShared {
		t.Fatalf("default should be shared, got %s", got)
	}
}

func TestEligibility(t *testing.T) {
	if !Eligible(TrustPrivateEphemeral) {
		t.Fatal("private_ephemeral must be eligible")
	}
	if Eligible(TrustShared) || Eligible(TrustPublicDemo) {
		t.Fatal("shared/public_demo must not be eligible")
	}
}

func TestAdmitProviderAuthFailClosed(t *testing.T) {
	a := NewAdmission(2, time.Minute)
	// Shared profile: fail closed.
	if _, err := a.AdmitProviderAuth(Reservation{ID: "x"}, TrustShared); err == nil {
		t.Fatal("shared profile admitted (should fail closed)")
	}
	// Public demo: ineligible.
	if _, err := a.AdmitProviderAuth(Reservation{ID: "x"}, TrustPublicDemo); err == nil {
		t.Fatal("public demo admitted (should be ineligible)")
	}
	// Private ephemeral: admitted.
	if _, err := a.AdmitProviderAuth(Reservation{ID: "ok"}, TrustPrivateEphemeral); err != nil {
		t.Fatalf("private ephemeral refused: %v", err)
	}
}

func TestAdmissionRespectsSlotCap(t *testing.T) {
	a := NewAdmission(2, 0)
	if _, err := a.Reserve(Reservation{ID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Reserve(Reservation{ID: "r2"}); err != nil {
		t.Fatal(err)
	}
	_, err := a.Reserve(Reservation{ID: "r3"})
	if err == nil {
		t.Fatal("third reservation accepted past cap")
	}
	st := a.Status()
	if st.Used != 2 || st.Free != 0 {
		t.Fatalf("bad status: %+v", st)
	}
	a.Release("r1")
	if _, err := a.Reserve(Reservation{ID: "r3"}); err != nil {
		t.Fatalf("reserve after release failed: %v", err)
	}
}

func TestAdmissionETAFreeWhenSlotAvailable(t *testing.T) {
	a := NewAdmission(2, 0)
	a.Reserve(Reservation{ID: "r1"})
	if eta := a.ETA(); eta != 0 {
		t.Fatalf("ETA should be 0 with a free slot, got %s", eta)
	}
}

func TestAdmissionETAWhenFull(t *testing.T) {
	base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	a := NewAdmission(1, 0)
	a.now = func() time.Time { return base }
	a.Reserve(Reservation{ID: "r1", ExpiresAt: base.Add(30 * time.Second)})
	eta := a.ETA()
	if eta != 30*time.Second {
		t.Fatalf("ETA should be 30s, got %s", eta)
	}
	// After expiry, the slot frees and ETA returns to 0.
	a.now = func() time.Time { return base.Add(31 * time.Second) }
	if eta := a.ETA(); eta != 0 {
		t.Fatalf("ETA should be 0 after expiry, got %s", eta)
	}
	if st := a.Status(); st.Used != 0 {
		t.Fatalf("expired reservation not swept: %+v", st)
	}
}

func TestAdmissionDisabled(t *testing.T) {
	a := NewAdmission(0, time.Minute)
	if _, err := a.Reserve(Reservation{ID: "x"}); err == nil {
		t.Fatal("reservation accepted on disabled admission")
	}
}

func TestAdmissionDuplicateIDRejected(t *testing.T) {
	a := NewAdmission(2, 0)
	a.Reserve(Reservation{ID: "dup"})
	if _, err := a.Reserve(Reservation{ID: "dup"}); err == nil {
		t.Fatal("duplicate reservation id accepted")
	}
}

func TestReservationBindsAuthorityContract(t *testing.T) {
	a := NewAdmission(1, 0)
	exp := time.Now().Add(5 * time.Minute)
	r, err := a.Reserve(Reservation{
		ID: "bound", Actor: "agent:focusa", Project: "p1", Node: "n1",
		OriginAllowlist: []string{"https://a.example"}, ExpiresAt: exp, MutationAuthority: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Actor != "agent:focusa" || r.Project != "p1" || r.Node != "n1" || !r.MutationAuthority {
		t.Fatalf("authority contract not bound: %+v", r)
	}
	if len(r.OriginAllowlist) != 1 || r.OriginAllowlist[0] != "https://a.example" {
		t.Fatalf("origin allowlist not bound: %+v", r)
	}
	if r.CreatedAt.IsZero() {
		t.Fatal("CreatedAt not stamped")
	}
}
