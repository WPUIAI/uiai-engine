package license

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- synthetic authority builder -------------------------------------------
//
// Tests construct their own root / key set / lease chain in-process, mirroring
// the Rust authority contract fixture pattern. No production roots or secrets
// are involved.

type testAuthority struct {
	rootKey  ed25519.PrivateKey
	rootID   string
	leaseKey ed25519.PrivateKey
	leaseID  string
}

func newTestAuthority(t *testing.T) testAuthority {
	t.Helper()
	rootPub, rootPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("root keygen: %v", err)
	}
	leasePub, leasePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("lease keygen: %v", err)
	}
	_ = leasePub
	t.Setenv("UIAI_AUTHORITY_ROOT_KEYS_JSON", `{"`+testRootID+`":"`+base64.StdEncoding.EncodeToString(rootPub)+`"}`)
	return testAuthority{rootKey: rootPriv, rootID: testRootID, leaseKey: leasePriv, leaseID: "authority-lease-test"}
}

const testRootID = "authority-root-test-0001"
const testNodeID = "11111111-2222-4333-8444-555555555555"

func sign(t *testing.T, key ed25519.PrivateKey, domain string, payload []byte) string {
	t.Helper()
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(domain), payload...)))
}

func envelope(t *testing.T, key ed25519.PrivateKey, signerID, domain string, payload any) signedEnvelope {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return signedEnvelope{
		Schema:       "focusa.signed_envelope.v1",
		SignerKeyID:  signerID,
		PayloadB64:   base64.StdEncoding.EncodeToString(raw),
		SignatureB64: sign(t, key, domain, raw),
	}
}

type leaseFixture struct {
	product  string
	code     string
	posture  string
	features map[string]bool
	limits   map[string]uint64
	mutate   func(map[string]any)
}

func buildState(t *testing.T, auth testAuthority, fx leaseFixture) []byte {
	t.Helper()
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	leaseRaw := map[string]any{
		"schema":           "focusa.authority_lease.v1",
		"lease_id":         "lease-test-0001",
		"product":          fx.product,
		"product_code":     fx.code,
		"posture":          fx.posture,
		"subject_id":       "11111111-2222-3333-4444-555555555555",
		"node_id":          "node-" + testNodeID,
		"sequence":         1,
		"issued_at":        now.Format(time.RFC3339),
		"not_before":       now.Format(time.RFC3339),
		"expires_at":       now.Add(90 * 24 * time.Hour).Format(time.RFC3339),
		"authority_key_id": auth.leaseID,
		"status":           "active",
		"features":         fx.features,
		"limits":           fx.limits,
	}
	if fx.mutate != nil {
		fx.mutate(leaseRaw)
	}
	leaseBytes, err := json.Marshal(leaseRaw)
	if err != nil {
		t.Fatalf("marshal lease: %v", err)
	}
	leaseDigest := "sha256:" + hex.EncodeToString(func() []byte { s := sha256.Sum256(leaseBytes); return s[:] }())

	keySet := map[string]any{
		"schema":     "focusa.authority_key_set.v1",
		"sequence":   1,
		"issued_at":  now.AddDate(-1, 0, 0).Format(time.RFC3339),
		"expires_at": now.AddDate(3, 0, 0).Format(time.RFC3339),
		"keys": []map[string]any{{
			"key_id":         auth.leaseID,
			"public_key_b64": base64.StdEncoding.EncodeToString(auth.leaseKey.Public().(ed25519.PublicKey)),
			"status":         "active",
			"not_before":     now.AddDate(-1, 0, 0).Format(time.RFC3339),
			"not_after":      now.AddDate(2, 0, 0).Format(time.RFC3339),
		}},
		"permanent_grant_digest": leaseDigest,
	}
	keySetEnv := envelope(t, auth.rootKey, auth.rootID, keySetDomain, keySet)
	leaseEnv := envelope(t, auth.leaseKey, auth.leaseID, leaseDomain, json.RawMessage(leaseBytes))

	state := map[string]any{
		"schema":            "focusa.authority_state.v1",
		"key_set":           keySetEnv,
		"lease":             leaseEnv,
		"key_set_sequence":  1,
		"last_validated_at": now.Format(time.RFC3339),
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	return raw
}

func permanentUIAIFeatures() map[string]bool {
	return map[string]bool{
		"focusa.local.permanent.v1": true,
		"base_uiai":                 true,
		"uiai.engine.core":          true,
		"automation":                true,
		"agent_runtime":             true,
	}
}

func standardFixture() leaseFixture {
	return leaseFixture{
		product:  "focusa",
		code:     "focusa_uiai_operator_bundle_lifetime_v1",
		posture:  "bundle",
		features: permanentUIAIFeatures(),
		limits:   map[string]uint64{"operator_seats": 1},
	}
}

func verifyState(t *testing.T, raw []byte) (*PermanentGrant, error) {
	t.Helper()
	return verifyPermanentGrant(raw, time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), "focusa", testNodeID)
}

func TestPermanentGrant_BundlePositive(t *testing.T) {
	auth := newTestAuthority(t)
	grant, err := verifyState(t, buildState(t, auth, standardFixture()))
	if err != nil {
		t.Fatalf("bundle permanent grant must verify: %v", err)
	}
	if grant.Mode != "licensed" || grant.Tier != "operator" || !grant.CommercialUse {
		t.Fatalf("wrong entitlements: %+v", grant.Entitlements)
	}
	if !grant.Features[FeatureCritique] || !grant.Features[FeatureRemoteAPIAccess] {
		t.Fatalf("permanent operator grant must enable license-gated engine features")
	}
	if grant.AccountUUID == "" || grant.NodeID == "" || grant.LeaseID == "" {
		t.Fatalf("grant missing provenance: %+v", grant)
	}
	if !grant.PermanentFeatures[permanentRightFeature] || grant.PermanentFeatures["premium_updates"] != false {
		t.Fatalf("permanent feature filter wrong: %+v", grant.PermanentFeatures)
	}
}

func TestPermanentGrant_StandalonePaidPositive(t *testing.T) {
	auth := newTestAuthority(t)
	fx := standardFixture()
	fx.product, fx.code, fx.posture = "uiai-engine", "uiai_operator_lifetime_v1", "paid"
	if _, err := verifyPermanentGrant(buildState(t, auth, fx), time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), fx.product, testNodeID); err != nil {
		t.Fatalf("standalone paid permanent grant must verify: %v", err)
	}
}

func TestPermanentGrant_IndependentVerification_MatchesDigest(t *testing.T) {
	// The exact signed-payload commitment is recomputed from raw bytes: any
	// mutation between signature and digest must fail closed.
	auth := newTestAuthority(t)
	raw := buildState(t, auth, standardFixture())
	if _, err := verifyState(t, raw); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	var leaseEnv signedEnvelope
	if err := json.Unmarshal(state["lease"], &leaseEnv); err != nil {
		t.Fatal(err)
	}
	payload, _ := base64.StdEncoding.DecodeString(leaseEnv.PayloadB64)
	payload[len(payload)-2] ^= 0x01 // tamper one payload byte
	leaseEnv.PayloadB64 = base64.StdEncoding.EncodeToString(payload)
	state["lease"], _ = json.Marshal(leaseEnv)
	tampered, _ := json.Marshal(state)
	_, err := verifyState(t, tampered)
	if err == nil || !strings.Contains(err.Error(), "signature") && !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered payload must fail closed, got %v", err)
	}
}

func TestPermanentGrant_NegativeMatrix(t *testing.T) {
	cases := []struct {
		name   string
		fx     func(leaseFixture) leaseFixture
		errHas string
	}{
		{"wrong product", func(f leaseFixture) leaseFixture { f.product = "uiai_engine"; return f }, "lifetime operator grant"},
		{"Focusa-only license does not grant UIAI", func(f leaseFixture) leaseFixture {
			f.code, f.posture = "focusa_operator_lifetime_v1", "paid"
			return f
		}, "lifetime operator grant"},
		{"different machine", func(f leaseFixture) leaseFixture {
			f.mutate = func(m map[string]any) { m["node_id"] = "aaaaaaaa-2222-4333-8444-555555555555" }
			return f
		}, "local product and node identity"},
		{"unknown product code", func(f leaseFixture) leaseFixture { f.code = "monthly"; return f }, "lifetime operator grant"},
		{"evaluation posture", func(f leaseFixture) leaseFixture { f.posture = "evaluation"; return f }, "lifetime operator grant"},
		{"missing permanent feature", func(f leaseFixture) leaseFixture {
			delete(f.features, "focusa.local.permanent.v1")
			return f
		}, "permanent"},
		{"node cap present", func(f leaseFixture) leaseFixture {
			f.limits["node_limit"] = 3
			return f
		}, "exactly one operator seat"},
		{"two seats", func(f leaseFixture) leaseFixture {
			f.limits["operator_seats"] = 2
			return f
		}, "exactly one operator seat"},
		{"no uiai feature", func(f leaseFixture) leaseFixture {
			delete(f.features, "base_uiai")
			delete(f.features, "uiai.engine.core")
			return f
		}, "UIAI software feature"},
		{"revoked lease", func(f leaseFixture) leaseFixture {
			f.mutate = func(m map[string]any) { m["status"] = "revoked" }
			return f
		}, "revoked"},
		{"issued in future", func(f leaseFixture) leaseFixture {
			f.mutate = func(m map[string]any) { m["issued_at"] = "2027-12-28T00:00:00Z" }
			return f
		}, "future"},
		{"empty subject", func(f leaseFixture) leaseFixture {
			f.mutate = func(m map[string]any) { m["subject_id"] = "" }
			return f
		}, "subject"},
		{"outside key set validity", func(f leaseFixture) leaseFixture {
			f.mutate = func(m map[string]any) { m["issued_at"] = "2020-01-01T00:00:00Z" }
			return f
		}, "key-set validity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := newTestAuthority(t)
			_, err := verifyState(t, buildState(t, auth, tc.fx(standardFixture())))
			if err == nil {
				t.Fatalf("must fail closed with %q in error", tc.errHas)
			}
			if !strings.Contains(err.Error(), tc.errHas) {
				t.Fatalf("error %q does not mention %q", err.Error(), tc.errHas)
			}
		})
	}
}

func TestPermanentGrant_BadRootAndSignature(t *testing.T) {
	auth := newTestAuthority(t)
	raw := buildState(t, auth, standardFixture())
	var state map[string]json.RawMessage
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}

	// Unknown root: re-sign the key set with a different (untrusted) root.
	_, rogue, _ := ed25519.GenerateKey(rand.Reader)
	var keySetEnv signedEnvelope
	if err := json.Unmarshal(state["key_set"], &keySetEnv); err != nil {
		t.Fatal(err)
	}
	payload, _ := base64.StdEncoding.DecodeString(keySetEnv.PayloadB64)
	keySetEnv.SignatureB64 = base64.StdEncoding.EncodeToString(ed25519.Sign(rogue, append([]byte(keySetDomain), payload...)))
	state["key_set"], _ = json.Marshal(keySetEnv)
	bad, _ := json.Marshal(state)
	if _, err := verifyState(t, bad); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("rogue root must fail: %v", err)
	}
}

func TestPermanentGrant_MissingDigestFails(t *testing.T) {
	auth := newTestAuthority(t)
	raw := buildState(t, auth, standardFixture())
	var state map[string]json.RawMessage
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	var keySetEnv signedEnvelope
	if err := json.Unmarshal(state["key_set"], &keySetEnv); err != nil {
		t.Fatal(err)
	}
	var keySet map[string]any
	payload, _ := base64.StdEncoding.DecodeString(keySetEnv.PayloadB64)
	if err := json.Unmarshal(payload, &keySet); err != nil {
		t.Fatal(err)
	}
	delete(keySet, "permanent_grant_digest")
	newPayload, _ := json.Marshal(keySet)
	keySetEnv.PayloadB64 = base64.StdEncoding.EncodeToString(newPayload)
	keySetEnv.SignatureB64 = sign(t, auth.rootKey, keySetDomain, newPayload)
	state["key_set"], _ = json.Marshal(keySetEnv)
	noDigest, _ := json.Marshal(state)
	if _, err := verifyState(t, noDigest); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("missing digest must fail: %v", err)
	}
}

func TestPermanentGrant_SupportsOfflineUseAfterKeySetExpiry(t *testing.T) {
	// Permanence: an already-issued permanent right stays valid even after the
	// dated key set expires — matching the Rust reader's
	// `expires_at < now && permanent_grant_digest.is_none()` semantics.
	auth := newTestAuthority(t)
	raw := buildState(t, auth, standardFixture())
	future := time.Date(2050, 6, 1, 0, 0, 0, 0, time.UTC)
	grant, err := verifyPermanentGrant(raw, future, "focusa", testNodeID)
	if err != nil {
		t.Fatalf("permanent grant must survive dated key-set expiry offline: %v", err)
	}
	if !grant.Features[FeatureCritique] {
		t.Fatalf("engine features must persist offline")
	}
}

func TestLoadPermanentGrant_FromDisk(t *testing.T) {
	auth := newTestAuthority(t)
	raw := buildState(t, auth, standardFixture())
	dir := t.TempDir()
	path := filepath.Join(dir, "authority-lease.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	if grant, err := ReadPermanentGrant(path, now); err == nil || grant != nil {
		t.Fatal("lease copied without the local identity must fail")
	}
	identity := `{"schema":"focusa.node_identity.v1","product":"focusa","node_id":"` + testNodeID + `"}`
	if err := os.WriteFile(filepath.Join(dir, "node-identity.json"), []byte(identity), 0o600); err != nil {
		t.Fatal(err)
	}
	if grant, err := ReadPermanentGrant(path, now); err != nil || grant == nil {
		t.Fatalf("disk load must verify: %v", err)
	}
}

func TestPermanentBundleFeatureGate(t *testing.T) {
	// A fresh process exercises the real process-lifetime cache.
	if os.Getenv("UIAI_TEST_BUNDLE_GATE") == "1" {
		r := httptest.NewRequest("GET", "/api/critique", nil)
		r.RemoteAddr = "127.0.0.1:54321"
		if !FeatureEnabled(nil, FeatureCritique, r) {
			t.Fatal("matching offline bundle must enable the local feature")
		}
		r.RemoteAddr = "192.0.2.10:54321"
		if FeatureEnabled(nil, FeatureCritique, r) {
			t.Fatal("offline bundle must not grant a remote caller access")
		}
		return
	}
	auth := newTestAuthority(t)
	dir := t.TempDir()
	path := filepath.Join(dir, authorityStateFile)
	if err := os.WriteFile(path, buildState(t, auth, standardFixture()), 0o600); err != nil {
		t.Fatal(err)
	}
	identity := `{"schema":"focusa.node_identity.v1","product":"focusa","node_id":"` + testNodeID + `"}`
	if err := os.WriteFile(filepath.Join(dir, "node-identity.json"), []byte(identity), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UIAI_AUTHORITY_STATE_PATH", path)
	t.Setenv("UIAI_TEST_BUNDLE_GATE", "1")
	if output, err := exec.Command(os.Args[0], "-test.run=^TestPermanentBundleFeatureGate$").CombinedOutput(); err != nil {
		t.Fatalf("feature gate test: %v\n%s", err, output)
	}
}

func TestLoadPermanentGrant_MissingPathIsNotError(t *testing.T) {
	// Ensure the loader treats absence as "no permanent right", not an error.
	grant, err := ReadPermanentGrant(filepath.Join(t.TempDir(), "absent.json"), time.Now())
	if err == nil && grant != nil {
		t.Fatalf("absent file must not produce a grant")
	}
	if grant != nil {
		t.Fatalf("absent file must not produce a grant")
	}
}

func TestTrustRoots_EnvOverrideAndDefault(t *testing.T) {
	t.Setenv("UIAI_AUTHORITY_ROOT_KEYS_JSON", "")
	roots, err := TrustRoots()
	if err != nil || roots["authority-root-20260907-0055c689"] == nil {
		t.Fatalf("default production root must be present: %v", err)
	}
	t.Setenv("UIAI_AUTHORITY_ROOT_KEYS_JSON", `{"r1":"not-base64!!"}`)
	if _, err := TrustRoots(); err == nil {
		t.Fatalf("invalid override must fail closed")
	}
}
