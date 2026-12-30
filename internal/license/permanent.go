package license

// Independent signed offline reader for Focusa Spec 172 permanent local rights.
//
// The UIAI Engine reads the same on-disk authority state the released Focusa
// CLI persists at `<config_dir>/authority-lease.json` (schema
// focusa.authority_state.v1) and verifies it independently:
//
//   - the root-signed authority key set envelope (focusa.authority_key_set.v1,
//     Ed25519 over "FOCUSA-AUTHORITY-KEY-SET-V1\0" || payload bytes);
//   - the lease envelope (focusa.authority_lease.v1, Ed25519 over
//     "FOCUSA-AUTHORITY-LEASE-V1\0" || payload bytes) signed by an active
//     key-set key valid at issuance time;
//   - the exact signed-payload commitment:
//     key_set.permanent_grant_digest == "sha256:<hex(sha256(lease payload))>";
//   - Spec 172 permanent grant shape: one operator seat, no node_limit,
//     non-empty subject/node ids, features["focusa.local.permanent.v1"].
//
// A verified permanent grant yields indefinite local entitlements with no
// online cache dependency, no renewal, and no re-validation requirement.
// Hosted/child credentials are NOT granted here: local_resource included,
// hosted_resource excluded (Rust LicenseTypeGrant::uiai_operator_v1).
//
// All verification is fail-closed: any missing, malformed, or mismatched input
// yields an error and no entitlements.

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	envelopeSchema = "focusa.signed_envelope.v1"
	keySetSchema   = "focusa.authority_key_set.v1"
	leaseSchema    = "focusa.authority_lease.v1"
	stateSchema    = "focusa.authority_state.v1"

	// Signature domain separators — byte-identical to the Rust authority
	// contract so a UIAI-verified envelope is exactly a Focusa-verified one.
	keySetDomain = "FOCUSA-AUTHORITY-KEY-SET-V1\x00"
	leaseDomain  = "FOCUSA-AUTHORITY-LEASE-V1\x00"

	permanentRightFeature = "focusa.local.permanent.v1"
	authorityStateFile    = "authority-lease.json"

	// Production trust root(s) the released Focusa binaries embed. Public keys
	// only; the engine never holds private authority material. Overridable via
	// UIAI_AUTHORITY_ROOT_KEYS_JSON (same {"key_id":"base64 pubkey"} shape as
	// the Focusa release workflow's FOCUSA_AUTHORITY_ROOT_KEYS_JSON) for
	// rotation without a source change.
	defaultProductionRootsJSON = `{"authority-root-20260907-0055c689":"7W08wghjGI84FO00giUqfAVU8Iw4BEkTM7HfePzQNuo="}`
)

// signedEnvelope mirrors focusa.signed_envelope.v1 exactly.
type signedEnvelope struct {
	Schema       string `json:"schema"`
	SignerKeyID  string `json:"signer_key_id"`
	PayloadB64   string `json:"payload_b64"`
	SignatureB64 string `json:"signature_b64"`
}

type authorityKey struct {
	KeyID        string     `json:"key_id"`
	PublicKeyB64 string     `json:"public_key_b64"`
	Status       string     `json:"status"`
	NotBefore    *time.Time `json:"not_before,omitempty"`
	NotAfter     *time.Time `json:"not_after,omitempty"`
}

type authorityKeySet struct {
	Schema               string         `json:"schema"`
	Sequence             uint64         `json:"sequence"`
	IssuedAt             time.Time      `json:"issued_at"`
	ExpiresAt            time.Time      `json:"expires_at"`
	Keys                 []authorityKey `json:"keys"`
	PermanentGrantDigest *string        `json:"permanent_grant_digest,omitempty"`
}

type authorityLease struct {
	Schema         string            `json:"schema"`
	LeaseID        string            `json:"lease_id"`
	Product        string            `json:"product"`
	ProductCode    string            `json:"product_code,omitempty"`
	Posture        string            `json:"posture,omitempty"`
	SubjectID      string            `json:"subject_id"`
	NodeID         string            `json:"node_id"`
	Sequence       uint64            `json:"sequence"`
	IssuedAt       time.Time         `json:"issued_at"`
	NotBefore      time.Time         `json:"not_before"`
	ExpiresAt      time.Time         `json:"expires_at"`
	AuthorityKeyID string            `json:"authority_key_id"`
	Status         string            `json:"status"`
	Features       map[string]bool   `json:"features"`
	Limits         map[string]uint64 `json:"limits"`
}

// persistedAuthorityState mirrors focusa.authority_state.v1 exactly.
type persistedAuthorityState struct {
	Schema          string         `json:"schema"`
	KeySet          signedEnvelope `json:"key_set"`
	Lease           signedEnvelope `json:"lease"`
	KeySetSequence  uint64         `json:"key_set_sequence"`
	LastValidatedAt time.Time      `json:"last_validated_at"`
	RefreshAfter    *time.Time     `json:"refresh_after,omitempty"`
}

// PermanentGrant is a fully verified Spec 172 permanent local right plus the
// Entitlements it grants. It is safe to cache for the process lifetime: a
// permanent right has no expiry, no grace window, and no online refresh path.
type PermanentGrant struct {
	Entitlements
	AccountUUID string
	NodeID      string
	LeaseID     string
	// PermanentFeatures is the signed, filtered permanent software feature set
	// from the lease payload (audit/provenance; Entitlements.Features holds the
	// derived engine feature keys).
	PermanentFeatures map[string]bool
}

// PermanentGrantError is the fail-closed verification error taxonomy.
type PermanentGrantError struct {
	Reason string
	Msg    string
}

func (e *PermanentGrantError) Error() string { return e.Msg }

func permErr(reason, format string, args ...any) *PermanentGrantError {
	return &PermanentGrantError{Reason: reason, Msg: fmt.Sprintf(format, args...)}
}

// TrustRoots returns the effective authority trust roots. The embedded
// production default is used unless UIAI_AUTHORITY_ROOT_KEYS_JSON is set.
func TrustRoots() (map[string]ed25519.PublicKey, error) {
	raw := os.Getenv("UIAI_AUTHORITY_ROOT_KEYS_JSON")
	if raw == "" {
		raw = defaultProductionRootsJSON
	}
	var pairs map[string]string
	if err := json.Unmarshal([]byte(raw), &pairs); err != nil {
		return nil, permErr("invalid_roots", "authority roots are not valid JSON: %v", err)
	}
	roots := make(map[string]ed25519.PublicKey, len(pairs))
	for id, b64 := range pairs {
		keyBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(keyBytes) != ed25519.PublicKeySize {
			return nil, permErr("invalid_root", "authority root %s is not a valid Ed25519 public key", id)
		}
		roots[id] = ed25519.PublicKey(keyBytes)
	}
	if len(roots) == 0 {
		return nil, permErr("invalid_roots", "authority root set is empty")
	}
	return roots, nil
}

// PermanentStatePaths returns the candidate authority-lease.json locations:
// UIAI_AUTHORITY_STATE_PATH override first, then the Focusa config-dir default
// ($HOME/.config/focusa) and the KH-style system install root.
func PermanentStatePaths() []string {
	if p := os.Getenv("UIAI_AUTHORITY_STATE_PATH"); p != "" {
		return []string{p}
	}
	paths := []string{}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, filepath.Join(home, ".config", "focusa", authorityStateFile))
	}
	return append(paths, filepath.Join("/usr/local/lib/focusa", authorityStateFile))
}

// ReadPermanentGrant loads and fully verifies the authority state at path.
// now is injected for deterministic tests.
func ReadPermanentGrant(path string, now time.Time) (*PermanentGrant, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, permErr("state_unreadable", "authority state %s cannot be read: %v", path, err)
	}
	identityRaw, err := os.ReadFile(filepath.Join(filepath.Dir(path), "node-identity.json"))
	if err != nil {
		return nil, permErr("node_identity_unreadable", "local node identity cannot be read: %v", err)
	}
	var local struct {
		Schema  string `json:"schema"`
		Product string `json:"product"`
		NodeID  string `json:"node_id"`
	}
	if err := json.Unmarshal(identityRaw, &local); err != nil || local.Schema != "focusa.node_identity.v1" {
		return nil, permErr("invalid_node_identity", "local node identity is invalid")
	}
	return verifyPermanentGrant(raw, now, local.Product, local.NodeID)
}

// verifyPermanentGrant verifies the signed lease against the local identity.
func verifyPermanentGrant(raw []byte, now time.Time, localProduct, localNodeID string) (*PermanentGrant, error) {
	var state persistedAuthorityState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, permErr("invalid_state", "authority state is not valid JSON: %v", err)
	}
	if state.Schema != stateSchema {
		return nil, permErr("unsupported_state", "unsupported authority state schema %q", state.Schema)
	}

	roots, err := TrustRoots()
	if err != nil {
		return nil, err
	}

	// Stage 1: root-signed key set envelope.
	keySetBytes, keySet, err := verifyAndParseKeySet(&state.KeySet, roots)
	if err != nil {
		return nil, err
	}
	_ = keySetBytes

	// Stage 2: lease envelope signed by a key-set key, checked at issuance time.
	leaseBytes, lease, signerKey, err := verifyAndParseLease(&state.Lease, keySet)
	if err != nil {
		return nil, err
	}

	// Stage 3: permanent grant invariants (mirrors Rust authority.rs).
	if lease.Features[permanentRightFeature] != true {
		return nil, permErr("not_permanent", "lease does not carry %s", permanentRightFeature)
	}
	if keySet.PermanentGrantDigest == nil {
		return nil, permErr("missing_digest", "trusted key set lacks a permanent grant digest")
	}
	digest := "sha256:" + hex.EncodeToString(func() []byte { sum := sha256.Sum256(leaseBytes); return sum[:] }())
	if *keySet.PermanentGrantDigest != digest {
		return nil, permErr("digest_mismatch",
			"permanent grant digest mismatch: key set %q vs computed %q",
			*keySet.PermanentGrantDigest, digest)
	}
	if !lifetimeUIAIOperatorGrant(lease.Product, lease.ProductCode, lease.Posture) {
		return nil, permErr("wrong_grant_shape",
			"product/code/posture %q/%q/%q is not a UIAI lifetime operator grant",
			lease.Product, lease.ProductCode, lease.Posture)
	}
	if lease.SubjectID == "" || lease.NodeID == "" {
		return nil, permErr("missing_subject", "permanent lease requires subject and node ids")
	}
	// Match Focusa's node identity format, including its legacy node- prefix.
	// UUID parsing validates the value; it does not broaden equality.
	localNode := strings.TrimPrefix(localNodeID, "node-")
	if _, err := uuid.Parse(localNode); err != nil || localProduct != lease.Product || localNode != strings.TrimPrefix(lease.NodeID, "node-") {
		return nil, permErr("wrong_node", "permanent lease does not match the local product and node identity")
	}
	if lease.Limits["operator_seats"] != 1 || len(lease.Limits) > 1 {
		return nil, permErr("wrong_limits", "permanent lease must carry exactly one operator seat")
	}
	if _, hasNodeLimit := lease.Limits["node_limit"]; hasNodeLimit {
		return nil, permErr("node_cap", "permanent lease must not carry a node_limit")
	}
	if strings.EqualFold(lease.Status, "revoked") {
		return nil, permErr("revoked", "revoked lease cannot grant permanent rights")
	}
	// Issuance-time key validity: the signature must have been made while the
	// delegated key and its key set were valid. After verification, permanence
	// means no expiry is enforced for local use.
	if lease.IssuedAt.Before(keySet.IssuedAt) || lease.IssuedAt.After(keySet.ExpiresAt) {
		return nil, permErr("issued_outside_keyset", "lease issued outside key-set validity")
	}
	if signerKey.NotBefore != nil && lease.IssuedAt.Before(*signerKey.NotBefore) {
		return nil, permErr("issued_before_key", "lease issued before signing key validity")
	}
	if signerKey.NotAfter != nil && lease.IssuedAt.After(*signerKey.NotAfter) {
		return nil, permErr("issued_after_key", "lease issued after signing key validity")
	}
	if lease.IssuedAt.After(now) || lease.NotBefore.After(now) {
		return nil, permErr("issued_in_future", "lease issued or effective in the future")
	}

	// Stage 4: derive engine entitlements from the verified permanent grant.
	permanentFeatures := filterPermanentFeatures(lease.Features)
	if !permanentFeatures["base_uiai"] && !permanentFeatures["uiai.engine.core"] {
		return nil, permErr("missing_uiai_feature", "permanent lease does not include any UIAI software feature")
	}

	return &PermanentGrant{
		Entitlements: Entitlements{
			Mode:          "licensed",
			Tier:          "operator",
			CommercialUse: true,
			Features:      tierFeatures("operator"),
			Product:       "uiai-engine",
		},
		AccountUUID:       lease.SubjectID,
		NodeID:            lease.NodeID,
		LeaseID:           lease.LeaseID,
		PermanentFeatures: permanentFeatures,
	}, nil
}

// The shared bundle is issued to Focusa and explicitly carries the UIAI right.
// Standalone grants must still name UIAI. Exact codes and postures are required.
func lifetimeUIAIOperatorGrant(product, code, posture string) bool {
	switch {
	case product == "uiai-engine" && code == "uiai_operator_lifetime_v1" && posture == "paid":
		return true
	case (product == "focusa" || product == "uiai-engine") && code == "focusa_uiai_operator_bundle_lifetime_v1" && posture == "bundle":
		return true
	}
	return false
}

// permanentSoftwareFeature mirrors Rust authority::permanent_software_feature
// for the identifiers relevant to UIAI local software claims.
func permanentSoftwareFeature(name string) bool {
	switch name {
	case permanentRightFeature,
		"base_focusa", "base_uiai", "agent_runtime", "mission_canvas",
		"automation", "team_remote", "release_proof", "premium_updates",
		"focusa.install.channel.stable", "uiai.engine.core":
		return true
	}
	return false
}

func filterPermanentFeatures(features map[string]bool) map[string]bool {
	out := make(map[string]bool, len(features))
	for name, enabled := range features {
		if enabled && permanentSoftwareFeature(name) {
			out[name] = true
		}
	}
	return out
}

func verifyAndParseKeySet(env *signedEnvelope, roots map[string]ed25519.PublicKey) ([]byte, *authorityKeySet, error) {
	if env.Schema != envelopeSchema {
		return nil, nil, permErr("unsupported_envelope", "unsupported envelope schema %q", env.Schema)
	}
	root, ok := roots[env.SignerKeyID]
	if !ok {
		return nil, nil, permErr("unknown_root", "key set signer %q is not a trusted root", env.SignerKeyID)
	}
	payload, sig, err := decodeEnvelope(env)
	if err != nil {
		return nil, nil, err
	}
	if !ed25519.Verify(root, append([]byte(keySetDomain), payload...), sig) {
		return nil, nil, permErr("bad_signature", "key set signature verification failed")
	}
	var keySet authorityKeySet
	if err := json.Unmarshal(payload, &keySet); err != nil {
		return nil, nil, permErr("invalid_keyset", "key set payload is not valid JSON: %v", err)
	}
	if keySet.Schema != keySetSchema {
		return nil, nil, permErr("unsupported_keyset", "unsupported key set schema %q", keySet.Schema)
	}
	return payload, &keySet, nil
}

func verifyAndParseLease(env *signedEnvelope, keySet *authorityKeySet) ([]byte, *authorityLease, *authorityKey, error) {
	if env.Schema != envelopeSchema {
		return nil, nil, nil, permErr("unsupported_envelope", "unsupported envelope schema %q", env.Schema)
	}
	var signerKey *authorityKey
	for i := range keySet.Keys {
		if keySet.Keys[i].KeyID == env.SignerKeyID {
			signerKey = &keySet.Keys[i]
			break
		}
	}
	if signerKey == nil {
		return nil, nil, nil, permErr("unknown_signing_key", "lease signer %q is not in the key set", env.SignerKeyID)
	}
	if !strings.EqualFold(signerKey.Status, "active") {
		return nil, nil, nil, permErr("signing_key_not_active", "signing key %q is %q", env.SignerKeyID, signerKey.Status)
	}
	keyBytes, err := base64.StdEncoding.DecodeString(signerKey.PublicKeyB64)
	if err != nil || len(keyBytes) != ed25519.PublicKeySize {
		return nil, nil, nil, permErr("invalid_signing_key", "signing key %q is not a valid Ed25519 public key", env.SignerKeyID)
	}
	payload, sig, err := decodeEnvelope(env)
	if err != nil {
		return nil, nil, nil, err
	}
	if !ed25519.Verify(ed25519.PublicKey(keyBytes), append([]byte(leaseDomain), payload...), sig) {
		return nil, nil, nil, permErr("bad_signature", "lease signature verification failed")
	}
	var lease authorityLease
	if err := json.Unmarshal(payload, &lease); err != nil {
		return nil, nil, nil, permErr("invalid_lease", "lease payload is not valid JSON: %v", err)
	}
	if lease.Schema != leaseSchema {
		return nil, nil, nil, permErr("unsupported_lease", "unsupported lease schema %q", lease.Schema)
	}
	if lease.AuthorityKeyID != env.SignerKeyID {
		return nil, nil, nil, permErr("key_id_mismatch", "lease authority_key_id does not match the envelope signer")
	}
	return payload, &lease, signerKey, nil
}

func decodeEnvelope(env *signedEnvelope) (payload, signature []byte, err error) {
	payload, err = base64.StdEncoding.DecodeString(env.PayloadB64)
	if err != nil {
		return nil, nil, permErr("invalid_base64", "envelope payload is not valid base64")
	}
	signature, err = base64.StdEncoding.DecodeString(env.SignatureB64)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return nil, nil, permErr("invalid_signature", "envelope signature is not a valid Ed25519 signature")
	}
	return payload, signature, nil
}

// ---- process-lifetime offline cache ---------------------------------------
//
// A verified permanent grant is cached for the process lifetime: it has no
// expiry and no online refresh path, so re-reading the file on every request
// would add nothing but I/O. Re-verification of a REPLACED file (e.g. the
// Focusa CLI rotating to a new lease) happens on engine restart, matching the
// Rust PersistedAuthorityState lock_replacement serialization: the CLI is the
// only writer and always writes atomically.

var (
	permanentOnce     sync.Once
	permanentGrant    *PermanentGrant
	permanentGrantErr error
)

// LoadPermanentGrant reads, verifies, and caches the permanent local right from
// the first existing candidate state path. It returns (nil, nil) when no
// state file exists — absence of a permanent right is not an error, it just
// means the engine falls back to the normal identity/license path.
func LoadPermanentGrant() (*PermanentGrant, error) {
	permanentOnce.Do(func() {
		for _, path := range PermanentStatePaths() {
			if _, err := os.Stat(path); err != nil {
				continue
			}
			permanentGrant, permanentGrantErr = ReadPermanentGrant(path, time.Now())
			return
		}
	})
	return permanentGrant, permanentGrantErr
}
