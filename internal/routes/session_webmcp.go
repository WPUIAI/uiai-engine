package routes

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/WPUIAI/uiai-engine/internal/auth"
	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/secrettext"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

var webMCPProcessKey = rand.Text()

// Bind only the authenticated transport principal, never a caller-supplied
// actor_ref or tool description. Two local tokens may share one ClientID.
// The keyed tag is process-private, never serialized in a session or receipt.
func webMCPPrincipal(req *http.Request) [32]byte {
	id := auth.FromContext(req.Context())
	if id == nil {
		// Retain the existing anonymous loopback tool posture, but do not
		// downgrade a failed authentication attempt to that local principal.
		host, _, err := net.SplitHostPort(req.RemoteAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return [32]byte{}
		}
		for _, key := range []string{"Authorization", "X-API-Key", "X-License-Key", "X-Extension-Token", "X-Webhook-Secret"} {
			if req.Header.Get(key) != "" {
				return [32]byte{}
			}
		}
	}
	mac := hmac.New(sha256.New, []byte(webMCPProcessKey))
	_ = json.NewEncoder(mac).Encode(id)
	return [32]byte(mac.Sum(nil))
}

func mountSessionWebMCPRoutes(r chi.Router, cfg *config.Config, sm *vision.SessionManager) {
	protection := http.NewCrossOriginProtection()
	for _, operation := range []string{"status", "discover", "invoke", "verify"} {
		r.Post("/webmcp/"+operation, func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if protection.Check(req) != nil {
				webMCPDenied(w, http.StatusForbidden, "webmcp_cross_origin_request")
				return
			}
			sess, ok := sm.GetScoped(chi.URLParam(req, "sessionID"), vision.DefaultHostScope())
			if !ok || !sess.WebMCPPrincipalMatches(webMCPPrincipal(req)) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
				return
			}
			body, code := decodeWebMCPRequest(http.MaxBytesReader(w, req.Body, 64<<10), operation)
			if code != "" {
				status := http.StatusBadRequest
				if code == "webmcp_confirmation_required" {
					status = http.StatusForbidden
				}
				webMCPDenied(w, status, code)
				return
			}
			result, snap, err := sess.WebMCPContext(req.Context(), body)
			if err != nil {
				webMCPFailure(w, sess, err)
				return
			}
			writeWebMCPResult(w, req, cfg, sess, operation, result, snap)
		})
	}
}

// No payload, tool name, or browser exception is included in a rejection.
func webMCPDenied(w http.ResponseWriter, status int, class string) {
	writeJSON(w, status, map[string]any{"error": class, "error_class": class, "retryable": false})
}

func webMCPFailure(w http.ResponseWriter, sess *vision.Session, err error) {
	var failure *vision.SessionActionError
	if errors.As(err, &failure) && failure.EffectsPossible {
		writeSessionError(w, http.StatusConflict, "pending_side_effect_unknown", failure, sess)
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		webMCPDenied(w, http.StatusRequestTimeout, "operation_cancelled")
		return
	}
	webMCPDenied(w, http.StatusConflict, "webmcp_rejected")
}

func writeWebMCPResult(w http.ResponseWriter, req *http.Request, cfg *config.Config, sess *vision.Session, operation string, result map[string]any, snap *vision.SnapResult) {
	invoke := operation == "invoke"
	extra := map[string]any{"result": result, "untrusted": true, "requires_verification": invoke}
	if snap != nil && publishAndWriteSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, extra) == nil {
		return
	}
	if invoke {
		webMCPFailure(w, sess, &vision.SessionActionError{Operation: "webmcp", Phase: "publication", EffectsPossible: true})
		return
	}
	webMCPDenied(w, http.StatusServiceUnavailable, "webmcp_evidence_unavailable")
}

// Require exactly the operation's fields. Confirmation is explicit caller
// intent, never a substitute for authentication or live document checks.
func decodeWebMCPRequest(r io.Reader, operation string) (vision.WebMCPRequest, string) {
	body := vision.WebMCPRequest{Operation: operation}
	const invalid = "invalid_webmcp_request"
	raw, err := io.ReadAll(r)
	if err != nil || !utf8.Valid(raw) || !json.Valid(raw) || !validWebMCPValue(json.NewDecoder(bytes.NewReader(raw)), 0) {
		return body, invalid
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return body, invalid
	}
	if operation == "status" || operation == "discover" || operation == "verify" {
		if len(fields) == 0 {
			return body, ""
		}
		query := fields["query"]
		if (operation != "discover" && operation != "verify") || len(fields) != 1 || len(query) == 0 || query[0] != '"' ||
			json.Unmarshal(query, &body.Query) != nil || utf8.RuneCountInString(body.Query) > 128 ||
			strings.IndexFunc(body.Query, unicode.IsControl) >= 0 {
			return body, invalid
		}
		return body, ""
	}
	if operation != "invoke" {
		return body, invalid
	}
	if string(fields["confirmed"]) != "true" {
		return body, "webmcp_confirmation_required"
	}
	body.Input = fields["input"]
	if len(fields) != 4 || len(body.Input) == 0 || body.Input[0] != '{' || len(body.Input) > 16384 ||
		json.Unmarshal(fields["origin"], &body.Origin) != nil || json.Unmarshal(fields["tool_ref"], &body.ToolRef) != nil ||
		strings.TrimSpace(body.ToolRef) == "" || len(body.ToolRef) > 256 {
		return body, invalid
	}
	origin, err := url.Parse(body.Origin)
	if err != nil || origin.Hostname() == "" || (origin.Scheme != "http" && origin.Scheme != "https") || body.Origin != origin.Scheme+"://"+origin.Host {
		return body, invalid
	}
	return body, ""
}

// Duplicate keys can change what was confirmed or validated. Check before
// decoding maps loses that information. Credentials belong in the broker,
// never in an origin tool's arguments.
func validWebMCPValue(dec *json.Decoder, depth int) bool {
	if depth > 32 {
		return false
	}
	value, err := dec.Token()
	if err != nil {
		return false
	}
	if str, ok := value.(string); ok {
		return secrettext.Text(str) == str
	}
	if value != json.Delim('{') && value != json.Delim('[') {
		return true
	}
	seen := make(map[string]bool)
	for dec.More() {
		if value == json.Delim('{') {
			key, err := dec.Token()
			name, ok := key.(string)
			if !ok || err != nil || seen[name] || secrettext.SensitiveField(name) {
				return false
			}
			seen[name] = true
		}
		if !validWebMCPValue(dec, depth+1) {
			return false
		}
	}
	_, err = dec.Token()
	return err == nil
}
