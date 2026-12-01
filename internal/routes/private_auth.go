package routes

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/auth"
	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// privateAuthGrant is an operator-provisioned native execution permit, not a
// caller-asserted approval and not an implementation of Focusa CRED grants.
// Exact permits live in a protected host file; no endpoint mints them.
type privateAuthGrant struct {
	ID             string    `json:"id"`
	Revision       int       `json:"revision"`
	AuthorityKind  string    `json:"authority_kind"`
	ApprovalRef    string    `json:"approval_ref"`
	ScopeRef       string    `json:"scope_ref"`
	ClientID       string    `json:"client_id"`
	ActorRef       string    `json:"actor_ref"`
	SessionID      string    `json:"session_id"`
	Origin         string    `json:"origin"`
	LoginPath      string    `json:"login_path"`
	ChallengeClass string    `json:"challenge_class"`
	ChallengeAt    time.Time `json:"challenge_at"`
	InputSelectors []string  `json:"input_selectors"`
	SubmitSelector string    `json:"submit_selector"`
	IssuedAt       time.Time `json:"issued_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	Revoked        bool      `json:"revoked"`
}

func (g privateAuthGrant) boundary() vision.PrivateAuthBoundary {
	return vision.PrivateAuthBoundary{SessionID: g.SessionID, ActorRef: g.ActorRef, Origin: g.Origin, LoginPath: g.LoginPath,
		ChallengeClass: g.ChallengeClass, ChallengeAt: g.ChallengeAt, InputSelectors: g.InputSelectors, SubmitSelector: g.SubmitSelector}
}

var errPrivateAuthApproval = errors.New("private authentication approval is missing, expired, revoked or mismatched")

func validatePrivateAuthGrant(g privateAuthGrant, cfg *config.Config, now time.Time) error {
	if g.ID == "" || g.Revision < 1 || g.AuthorityKind != "operator_approval" || g.ApprovalRef == "" || g.ScopeRef == "" ||
		g.ClientID == "" || g.ActorRef == "" || g.SessionID == "" || g.Revoked || g.ChallengeAt.IsZero() ||
		g.IssuedAt.IsZero() || g.ExpiresAt.IsZero() || now.Before(g.IssuedAt) || !now.Before(g.ExpiresAt) ||
		g.ExpiresAt.Sub(g.IssuedAt) > time.Hour || g.ExpiresAt.Before(g.IssuedAt) ||
		(g.ChallengeClass != "credential_form" && g.ChallengeClass != "otp_input") ||
		!vision.ValidatePrivateAuthOrigin(g.Origin, cfg.Vision.AllowPrivateURLs) ||
		!strings.HasPrefix(g.LoginPath, "/") || strings.ContainsAny(g.LoginPath, "?#\\") || strings.Contains(g.LoginPath, "..") ||
		g.SubmitSelector == "" || len(g.SubmitSelector) > 512 || len(g.InputSelectors) < 1 || len(g.InputSelectors) > 4 {
		return errPrivateAuthApproval
	}
	for _, selector := range g.InputSelectors {
		if selector == "" || len(selector) > 512 {
			return errPrivateAuthApproval
		}
	}
	return nil
}

func readPrivateAuthGrant(cfg *config.Config, id string, now time.Time) (privateAuthGrant, string, error) {
	var none privateAuthGrant
	if !cfg.PrivateAuth.Enabled || cfg.PrivateAuth.ApprovalsFile == "" || id == "" {
		return none, "", errPrivateAuthApproval
	}
	path := cfg.PrivateAuth.ApprovalsFile
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm()&0077 != 0 || !privateAuthFileOwned(before) {
		return none, "", errPrivateAuthApproval
	}
	f, err := os.Open(path) // path is trusted operator config, never request input.
	if err != nil {
		return none, "", errPrivateAuthApproval
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) || opened.Mode().Perm()&0077 != 0 || !privateAuthFileOwned(opened) {
		return none, "", errPrivateAuthApproval
	}
	var file struct {
		Schema string             `json:"schema"`
		Grants []privateAuthGrant `json:"grants"`
	}
	raw, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(raw) > 65536 {
		return none, "", errPrivateAuthApproval
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&file) != nil || file.Schema != "uiai.private_auth_operator_approvals.v1" || len(file.Grants) > 64 || decoder.Decode(new(any)) != io.EOF {
		return none, "", errPrivateAuthApproval
	}
	found := 0
	var grant privateAuthGrant
	for _, g := range file.Grants {
		if g.ID == id {
			grant = g
			found++
		}
	}
	if found != 1 || validatePrivateAuthGrant(grant, cfg, now) != nil {
		return none, "", errPrivateAuthApproval
	}
	canonical, _ := json.Marshal(grant)
	digest := sha256.Sum256(canonical)
	return grant, hex.EncodeToString(digest[:]), nil
}

type privateAuthAttempt struct {
	Fingerprint string
	ReceiptID   string
	InProgress  bool
	Result      vision.PrivateAuthResult
	Error       bool
}

// mountPrivateAuthRoute does not weaken ordinary auth-paused actions. It adds a
// separate authenticated, externally permitted native broker actuator. Browser
// origins cannot call it, even if an operator has enabled the feature.
func mountPrivateAuthRoute(r chi.Router, cfg *config.Config, manager *vision.SessionManager) {
	var mu sync.Mutex
	attempts := map[string]*privateAuthAttempt{}
	r.Post("/auth/private", func(w http.ResponseWriter, req *http.Request) {
		fail := func(status int, code string) { writeJSON(w, status, map[string]any{"error": code, "canonical": false}) }
		if !cfg.PrivateAuth.Enabled {
			fail(http.StatusForbidden, "private_auth_disabled")
			return
		}
		identity := auth.FromContext(req.Context())
		if identity == nil || identity.ClientID == "" || req.Header.Get("Origin") != "" {
			fail(http.StatusUnauthorized, "private_auth_operator_required")
			return
		}
		var body struct {
			GrantRef  string `json:"grant_ref"`
			Operation string `json:"operation"`
		}
		raw, readErr := io.ReadAll(io.LimitReader(req.Body, 4097))
		if readErr != nil || len(raw) > 4096 {
			fail(http.StatusBadRequest, "private_auth_invalid_request")
			return
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF || (body.Operation != "submit" && body.Operation != "reconcile") {
			fail(http.StatusBadRequest, "private_auth_invalid_request")
			return
		}
		grant, fingerprint, err := readPrivateAuthGrant(cfg, body.GrantRef, time.Now())
		if err != nil || grant.ClientID != identity.ClientID || grant.SessionID != chi.URLParam(req, "sessionID") {
			fail(http.StatusForbidden, "private_auth_approval_denied")
			return
		}
		session, ok := manager.Get(grant.SessionID)
		if !ok {
			fail(http.StatusNotFound, "session_not_found")
			return
		}
		revalidate := func() error {
			current, digest, err := readPrivateAuthGrant(cfg, body.GrantRef, time.Now())
			if err != nil || digest != fingerprint || current.ClientID != identity.ClientID {
				return errPrivateAuthApproval
			}
			return nil
		}
		mu.Lock()
		attempt := attempts[grant.ID]
		if attempt != nil && (attempt.Fingerprint != fingerprint || attempt.InProgress) {
			mu.Unlock()
			fail(http.StatusConflict, "private_auth_replay_or_in_progress")
			return
		}
		if body.Operation == "submit" && attempt != nil {
			mu.Unlock()
			fail(http.StatusConflict, "private_auth_already_attempted_reconcile_only")
			return
		}
		if body.Operation == "reconcile" && (attempt == nil || !attempt.Result.Attempted) {
			mu.Unlock()
			fail(http.StatusConflict, "private_auth_no_attempt_to_reconcile")
			return
		}
		if attempt == nil {
			if len(attempts) >= 512 {
				mu.Unlock()
				fail(http.StatusServiceUnavailable, "private_auth_attempt_capacity")
				return
			}
			attempt = &privateAuthAttempt{Fingerprint: fingerprint, ReceiptID: uuid.NewString()}
			attempts[grant.ID] = attempt
		}
		attempt.InProgress = true
		previous := attempt.Result
		mu.Unlock()
		var result vision.PrivateAuthResult
		if body.Operation == "submit" {
			result, err = session.SubmitPrivateAuth(req.Context(), grant.boundary(), revalidate)
		} else {
			result, err = session.ReconcilePrivateAuth(req.Context(), grant.boundary(), previous, revalidate)
		}
		mu.Lock()
		attempt.Result = result
		attempt.Error = err != nil
		attempt.InProgress = false
		mu.Unlock()
		status := http.StatusOK
		state := "observed"
		if err != nil {
			status = http.StatusConflict
			state = "blocked"
			if result.Attempted {
				state = "uncertain"
			}
		}
		// A provider result, account authentication or financial outcome is never
		// asserted from a click/absence of a challenge. The consumer must read back.
		writeJSON(w, status, map[string]any{"schema": "uiai.private_auth_use_receipt.v1", "canonical": false,
			"receipt_id": attempt.ReceiptID, "approval_ref": grant.ApprovalRef, "scope_ref": grant.ScopeRef,
			"grant_ref": grant.ID, "grant_revision": grant.Revision, "session_id": grant.SessionID,
			"origin": grant.Origin, "operation": body.Operation, "status": state, "result": result,
			"authenticated_account_verified": false, "secret_values_returned": false, "retry_submission_allowed": false})
	})
}
