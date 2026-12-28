package routes

import (
	"os"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/captcha"
	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/evidencepwa"
	"github.com/WPUIAI/uiai-engine/internal/focusapacket"
	"github.com/WPUIAI/uiai-engine/internal/observability"
	"github.com/WPUIAI/uiai-engine/internal/twofactor"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

// MountSessionRoutes registers the persistent browser session API.
//
// LLM Tool Design Principles:
//   - Every action returns a screenshot (visual feedback on every call)
//   - JSON in, JSON out (structured for function calling)
//   - Minimal required params, sensible defaults
//   - Session ID in URL path (clear resource identity)
//   - DOM info included so LLM can reason about interactive elements
//
// resolveWhisperURL returns the transcription provider endpoint. The
// UIAI_WHISPER_URL environment override lets each deployment point at the
// address its Whisper service actually binds (the config default is the
// CAPTCHA audio path's loopback address, which is not where every host's
// service listens).
func resolveWhisperURL(cfg *config.Config) string {
	if v := strings.TrimSpace(os.Getenv("UIAI_WHISPER_URL")); v != "" {
		return v
	}
	v, _ := cfg.Captcha.Recaptcha["whisper_url"].(string)
	return v
}

func MountSessionRoutes(r chi.Router, cfg *config.Config, sm *vision.SessionManager, solver ...*captcha.Solver) {
	if sm == nil {
		return
	}

	// List all sessions
	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		sessions := sm.List()
		out := make([]map[string]any, 0, len(sessions))
		for _, s := range sessions {
			out = append(out, sessionInfoPayload(s))
		}
		limits := sm.Limits()
		writeJSON(w, 200, map[string]any{"sessions": out, "count": len(out), "max": limits.MaxPerScope, "max_sessions": limits.MaxPerScope,
			"max_global": limits.MaxGlobal, "idle_ttl_minutes": int(limits.IdleTTL.Minutes())})
	})

	// Open a new session
	r.Post("/", func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			URL            string              `json:"url"`
			Width          int                 `json:"width"`
			Height         int                 `json:"height"`
			FocusaScope    *vision.FocusaScope `json:"focusa_scope"`
			WorkpointID    string              `json:"workpoint_id"`
			ContinuityID   string              `json:"continuity_id"`
			ProjectRoot    string              `json:"project_root"`
			EvidenceRef    string              `json:"evidence_ref"`
			ActorRef       string              `json:"actor_ref"`
			BrowserProfile string              `json:"browser_profile,omitempty"`
		}
		json.NewDecoder(req.Body).Decode(&body)

		if body.URL == "" {
			writeJSON(w, 400, map[string]string{"error": "url required"})
			return
		}

		var sess *vision.Session
		var snap *vision.SnapResult
		var err error
		if body.BrowserProfile != "" {
			source, rerr := sm.ResolveProfilePool(body.BrowserProfile)
			if rerr != nil {
				writeSessionError(w, http.StatusBadRequest, "profile_unavailable", rerr, nil)
				return
			}
			sess, snap, err = sm.OpenAttached(source, body.URL, body.Width, body.Height, vision.DefaultHostScope())
			if sess != nil {
				sess.ProfileID = body.BrowserProfile
			}
		} else {
			sess, snap, err = sm.Open(body.URL, body.Width, body.Height)
		}
		if err != nil {
			writeSessionError(w, 500, classifySessionError(err), err, sess)
			return
		}
		// Delivery recovery is bound to this newly created session only. This is
		// an identity hint, never a credential or authority grant.
		w.Header().Set("X-UIAI-Created-Session-ID", sess.ID)
		sess.BindWebMCPPrincipal(webMCPPrincipal(req))
		sess.SetActorRef(body.ActorRef)
		sess.SetFocusaScope(resolveFocusaScope(body.FocusaScope, body.WorkpointID, body.ContinuityID, body.ProjectRoot, body.EvidenceRef))
		challenge, _ := sess.DetectAuthChallenge()
		// #70: a detected captcha/turnstile challenge auto-invokes the solver
		// once (bounded by the solver's own budgets); a solved challenge clears
		// the auth-pending lease immediately through the in-process token.
		if len(solver) > 0 && solver[0] != nil && challenge != nil && challenge.Class == "captcha" {
			if resp := solver[0].SolveInSession(req.Context(), sess, captcha.SolveRequest{}); resp.Solved {
				_ = sess.ResolveAuthChallenge(challenge.ResumeToken)
			}
		}

		created := map[string]any{"session": sessionInfoPayload(sess)}
	if sess.ProfileID != "" {
		created["browser_profile"] = sess.ProfileID
	}
	if !writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusCreated, created) {
			// The caller never received a session id, so the session would
			// leak until TTL and hold a per-scope slot; close it now.
			if cleanupErr := sm.Close(sess.ID); cleanupErr != nil && !errors.Is(cleanupErr, vision.ErrSessionNotFound) {
				observability.Record(observability.ErrorEvent{Source: "browser_session", Class: "session_cleanup_failed", Status: 500, SessionID: sess.ID, Message: "New session cleanup failed after response publication failure", Context: map[string]any{"action": "open_cleanup"}})
			}
		}
	})

	// Session-scoped routes
	r.Route("/{sessionID}", func(r chi.Router) {
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
				if !ok || sess.LeaseState() != vision.LeaseAwaitingAuth || req.Method == http.MethodGet || req.Method == http.MethodDelete || strings.HasSuffix(req.URL.Path, "/auth/resolve") || strings.HasSuffix(req.URL.Path, "/auth/cancel") || strings.HasSuffix(req.URL.Path, "/captcha/solve") || strings.HasSuffix(req.URL.Path, "/fill_otp") || strings.HasSuffix(req.URL.Path, "/fill_secret") {
					next.ServeHTTP(w, req)
					return
				}
				// #372-adjacent: a captcha-class challenge page is a machine-solvable
				// context by design — the engine's own solver inspects and acts on it.
				// Admit the read-only + solving routes so agents can visually inspect
				// and attempt custom (non-standard-selector) challenges. credential_form
				// and other classes stay fully gated.
				if ch := sess.CurrentAuthChallenge(); ch != nil && ch.Class == "captcha" {
					p2 := req.URL.Path
					if strings.HasSuffix(p2, "/screenshot") || strings.HasSuffix(p2, "/read") || strings.HasSuffix(p2, "/snapshot") || strings.HasSuffix(p2, "/eval") || strings.HasSuffix(p2, "/eval_async") || strings.HasSuffix(p2, "/click") {
						next.ServeHTTP(w, req)
						return
					}
				}
				// Never expose a challenged session to another WebMCP caller.
				if strings.Contains(req.URL.Path, "/webmcp/") {
					if !sess.WebMCPPrincipalMatches(webMCPPrincipal(req)) {
						writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
						return
					}
					writeJSON(w, http.StatusConflict, authChallengePendingPayload(nil))
					return
				}
				writeJSON(w, http.StatusConflict, authChallengePendingPayload(map[string]any{"session": sessionInfoPayload(sess)}))
			})
		})

		mountSessionPaceRoutes(r, cfg, sm)
		mountSessionWebMCPRoutes(r, cfg, sm)

		// Get session info
		r.Get("/", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			writeJSON(w, 200, sessionInfoPayload(sess))
		})

		r.Post("/auth/resolve", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				ResumeToken string `json:"resume_token"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			if err := sess.ResolveAuthChallenge(body.ResumeToken); err != nil {
				writeJSON(w, http.StatusConflict, authChallengePendingPayload(map[string]any{"error": err.Error()}))
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"resolved": true, "session": sessionInfoPayload(sess)})
		})
		r.Post("/auth/cancel", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
				return
			}
			challenge := sess.CancelAuthChallenge()
			if challenge != nil {
				_ = sm.CloseCancelledAuth(sess.ID)
			}
			response := map[string]any{"cancelled": challenge != nil}
			if receipt, ok := sm.ClosedReceipt(sess.ID); ok {
				response["receipt"] = receipt
			}
			writeJSON(w, http.StatusOK, response)
		})

		// Close session — idempotent: closing an already-reaped/closed session
		// is a success (#45/#73 contract; operators must not need to distinguish).
		r.Delete("/", func(w http.ResponseWriter, req *http.Request) {
			id := chi.URLParam(req, "sessionID")
			err := sm.Close(id)
			if err != nil && !errors.Is(err, vision.ErrSessionNotFound) {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			if receipt, ok := sm.ClosedReceipt(id); ok {
				writeJSON(w, http.StatusOK, receipt)
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "already_closed", "id": id})
		})

		// Screenshot — instant re-snap of current state
		r.Post("/screenshot", func(w http.ResponseWriter, req *http.Request) {
			sessionID := chi.URLParam(req, "sessionID")
			sess, ok := sm.Get(sessionID)
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Format      string              `json:"format"`
				Quality     int                 `json:"quality"`
				FullPage    bool                `json:"fullPage"`
				Output      string              `json:"output"`
				FocusaScope *vision.FocusaScope `json:"focusa_scope"`
			}
			// #312: keep the wire contract strict and truthful — unknown fields
			// are rejected with a machine-readable reason instead of silently
			// ignored; an empty body keeps its default-capture meaning.
			dec := json.NewDecoder(req.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
				reason := "invalid_json"
				if strings.Contains(err.Error(), "unknown field") {
					reason = "unknown_field"
				}
				writeJSON(w, 400, map[string]string{"error": err.Error(), "reason_code": reason})
				return
			}
			if body.FocusaScope != nil {
				sess.SetFocusaScope(mergeFocusaScope(sess.FocusaScope, body.FocusaScope))
			}

			var snap *vision.SnapResult
			var err error
			if body.FullPage {
				snap, err = sess.ScreenshotFull(body.Format, body.Quality)
			} else {
				snap, err = sess.Screenshot(body.Format, body.Quality)
			}
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeScreenshotOutput(w, req, cfg, sess, snap, body.Output)
		})

		r.Get("/screenshot/artifacts/{name}", func(w http.ResponseWriter, req *http.Request) {
			writeJSON(w, http.StatusGone, map[string]any{
				"schema": "uiai.epwa_delivery_error.v1", "state": "unavailable",
				"error": map[string]any{"code": "legacy_raw_artifact_removed", "message": "raw session screenshot artifacts are unavailable; use the EPWA artifact_url and portable_url returned by the producing action", "retryable": false},
			})
		})

		// Navigate to new URL
		r.Post("/navigate", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				URL        string `json:"url"`
				AutoWaitMs int    `json:"auto_wait_ms"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.URL == "" {
				writeJSON(w, 400, map[string]string{"error": "url required"})
				return
			}

			snap, err := sess.Navigate(body.URL)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			_, _ = sess.DetectAuthChallenge()
			if err := applyAutoWait(sess, body.AutoWaitMs); err != nil {
				writeSessionError(w, 500, "auto_wait_failed", err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// #301 popups/tabs: list, close, and switch targets this session's
		// pages opened; foreign session targets are never attachable.
		r.Get("/popups", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"popups":             sess.Popups(),
				"current_target_id":  sess.CurrentTargetID(),
				"original_target_id": sess.OriginalTargetID(),
			})
		})

		r.Post("/popups/close", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				TargetID string `json:"target_id"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.TargetID == "" {
				writeJSON(w, 400, map[string]string{"error": "target_id required"})
				return
			}
			if err := sess.ClosePopup(body.TargetID); err != nil {
				writeSessionError(w, 400, classifySessionError(err), err, sess)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"closed":            body.TargetID,
				"popups":            sess.Popups(),
				"current_target_id": sess.CurrentTargetID(),
			})
		})

		// #294 understand: bounded frames plus transcript of the same media
		// in one call, sized for a vision model.
		r.Post("/media/understand", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector string `json:"selector"`
				URL      string `json:"url"`
				Count    int    `json:"count"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" && body.URL == "" {
				writeJSON(w, 400, map[string]string{"error": "selector or url is required"})
				return
			}
			result, err := sess.MediaUnderstand(body.Selector, body.URL, resolveWhisperURL(cfg), body.Count)
			if err != nil {
				writeSessionError(w, 400, classifySessionError(err), err, sess)
				return
			}
			writeJSON(w, http.StatusOK, result)
		})

		// #294 hear: transcribe a page media element or a direct media URL
		// through the configured Whisper endpoint (the CAPTCHA audio provider
		// reused, no new secret surface).
		r.Post("/media/transcript", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector string `json:"selector"`
				URL      string `json:"url"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" && body.URL == "" {
				writeJSON(w, 400, map[string]string{"error": "selector or url is required"})
				return
			}
			result, err := sess.MediaTranscript(body.Selector, body.URL, resolveWhisperURL(cfg))
			if err != nil {
				writeSessionError(w, 400, classifySessionError(err), err, sess)
				return
			}
			writeJSON(w, http.StatusOK, result)
		})

		// #294 watch: bounded frame sampling from a session <video> element.
		r.Post("/video/frames", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector string `json:"selector"`
				Count    int    `json:"count"`
				StartMs  int64  `json:"start_ms"`
				EndMs    int64  `json:"end_ms"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" {
				writeJSON(w, 400, map[string]string{"error": "selector is required"})
				return
			}
			frames, truncated, err := sess.SampleVideoFrames(body.Selector, body.Count, body.StartMs, body.EndMs)
			if err != nil {
				writeSessionError(w, 400, classifySessionError(err), err, sess)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"frames":    frames,
				"truncated": truncated,
				"count":     len(frames),
			})
		})

		// #301 upload: the agent supplies file bytes; the engine writes them
		// into the session's governed file area and sets them on the page's
		// file input.
		r.Post("/upload", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector      string `json:"selector"`
				Filename      string `json:"filename"`
				ContentBase64 string `json:"content_base64"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" || body.Filename == "" || body.ContentBase64 == "" {
				writeJSON(w, 400, map[string]string{"error": "selector, filename, and content_base64 are required"})
				return
			}
			snap, err := sess.UploadFile(body.Selector, body.Filename, body.ContentBase64)
			if err != nil {
				writeSessionError(w, 400, classifySessionError(err), err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// #301 downloads: list and fetch files that landed in the session's
		// governed download directory; bytes are served bounded.
		r.Get("/downloads", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"downloads": sess.Downloads(),
				"events":    sess.DownloadEvents(),
			})
		})

		r.Get("/downloads/{name}/text", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			text, err := sess.DownloadFileText(chi.URLParam(req, "name"))
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(text))
		})

		r.Get("/downloads/{name}", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			data, err := sess.DownloadFileBytes(chi.URLParam(req, "name"))
			if err != nil {
				writeJSON(w, 404, map[string]string{"error": err.Error()})
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(data)
		})

		r.Post("/popups/switch", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				TargetID string `json:"target_id"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.TargetID == "" {
				writeJSON(w, 400, map[string]string{"error": "target_id required"})
				return
			}
			snap, err := sess.SwitchToPopup(body.TargetID)
			if err != nil {
				writeSessionError(w, 400, classifySessionError(err), err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Scroll (relative)
		r.Post("/scroll", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				DeltaX int `json:"deltaX"`
				DeltaY int `json:"deltaY"`
				X      int `json:"x"` // absolute — if set, uses ScrollTo
				Y      int `json:"y"`
			}
			json.NewDecoder(req.Body).Decode(&body)

			var snap *vision.SnapResult
			var err error
			if body.X > 0 || body.Y > 0 {
				snap, err = sess.ScrollTo(body.X, body.Y)
			} else {
				if body.DeltaY == 0 {
					body.DeltaY = 600 // default: scroll one viewport
				}
				snap, err = sess.Scroll(body.DeltaX, body.DeltaY)
			}
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Click — accepts CSS selector or @ref from snapshot
		r.Post("/drag", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				X1    int `json:"x1"`
				Y1    int `json:"y1"`
				X2    int `json:"x2"`
				Y2    int `json:"y2"`
				Steps int `json:"steps"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.X1 < 0 || body.Y1 < 0 || body.X2 < 0 || body.Y2 < 0 {
				writeJSON(w, 400, map[string]string{"error": "x1,y1,x2,y2 (non-negative ints) required; steps optional"})
				return
			}
			if err := sess.MouseDragAt(body.X1, body.Y1, body.X2, body.Y2, body.Steps); err != nil {
				writeSessionError(w, 500, "drag_failed", err, sess, map[string]any{"action": "drag"})
				return
			}
			writeJSON(w, 200, map[string]any{"status": "dragged", "from": []int{body.X1, body.Y1}, "to": []int{body.X2, body.Y2}, "steps": body.Steps})
			})

		r.Post("/click", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector   string `json:"selector"`
				AutoWaitMs int    `json:"auto_wait_ms"`
				X          *int   `json:"x"`
				Y          *int   `json:"y"`
				Raw        bool   `json:"raw"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			// #303: selector OR x/y coordinates — canvas apps have no selectable
			// element at the point the agent needs to hit.
			if body.Selector == "" && (body.X == nil || body.Y == nil) {
				writeJSON(w, 400, map[string]string{"error": "selector (CSS or @ref) or x/y coordinates required"})
				return
			}
			if body.Selector == "" {
				if *body.X < 0 || *body.Y < 0 {
					writeJSON(w, 400, map[string]string{"error": "x/y must be non-negative viewport coordinates"})
					return
				}
				if body.Raw {
					if err := sess.MouseClickAt(*body.X, *body.Y); err != nil {
						writeSessionError(w, 500, "raw_click_failed", err, sess, map[string]any{"action": "click", "x": *body.X, "y": *body.Y, "raw": true})
						return
					}
					if err := applyAutoWait(sess, body.AutoWaitMs); err != nil {
						writeSessionError(w, 500, "auto_wait_failed", err, sess)
						return
					}
					snap, shotErr := sess.Screenshot("jpeg", 60)
					if shotErr != nil || snap == nil {
						writeJSON(w, http.StatusOK, map[string]any{"status": "raw_clicked", "x": *body.X, "y": *body.Y, "snapshot": "unavailable"})
						return
					}
					writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
					return
				}
				snap, target, err := sess.ClickAt(*body.X, *body.Y)
				if err != nil {
					writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "click", "x": *body.X, "y": *body.Y, "resolved_selector": target})
					return
				}
				if err := applyAutoWait(sess, body.AutoWaitMs); err != nil {
					writeSessionError(w, 500, "auto_wait_failed", err, sess)
					return
				}
				writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
				return
			}

			resolved, resolveErr := sess.ResolveSelector(body.Selector)
			if resolveErr != nil {
				writeSessionError(w, 404, "selector_not_found", resolveErr, sess, map[string]any{"action": "click", "selector": body.Selector})
				return
			}
			snap, err := sess.ClickContext(req.Context(), resolved)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "click", "selector": body.Selector, "resolved_selector": resolved})
				return
			}
			if err := applyAutoWait(sess, body.AutoWaitMs); err != nil {
				writeSessionError(w, 500, "auto_wait_failed", err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Hover — accepts CSS selector or @ref from snapshot
		r.Post("/hover", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector   string `json:"selector"`
				AutoWaitMs int    `json:"auto_wait_ms"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" {
				writeJSON(w, 400, map[string]string{"error": "selector required (CSS or @ref)"})
				return
			}

			resolved, resolveErr := sess.ResolveSelector(body.Selector)
			if resolveErr != nil {
				writeSessionError(w, 404, "selector_not_found", resolveErr, sess, map[string]any{"action": "hover", "selector": body.Selector})
				return
			}
			snap, err := sess.Hover(resolved)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "hover", "selector": body.Selector, "resolved_selector": resolved})
				return
			}
			if err := applyAutoWait(sess, body.AutoWaitMs); err != nil {
				writeSessionError(w, 500, "auto_wait_failed", err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Type into input — accepts CSS selector or @ref from snapshot
		r.Post("/type", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector   string `json:"selector"`
				Text       string `json:"text"`
				AutoWaitMs int    `json:"auto_wait_ms"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			// #303: empty text is legitimate — it clears the field.
			if body.Selector == "" {
				writeJSON(w, 400, map[string]string{"error": "selector (CSS or @ref) required; empty text clears the field"})
				return
			}
			originalSelector := body.Selector
			if resolved, resolveErr := sess.ResolveSelector(body.Selector); resolveErr == nil {
				body.Selector = resolved
			} else {
				writeSessionError(w, 404, "selector_not_found", resolveErr, sess, map[string]any{"action": "read", "selector": body.Selector})
				return
			}

			snap, err := sess.Type(body.Selector, body.Text)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "type", "selector": originalSelector, "resolved_selector": body.Selector})
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Eval JavaScript
		r.Post("/eval", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				JS string `json:"js"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.JS == "" {
				writeJSON(w, 400, map[string]string{"error": "js required"})
				return
			}

			jsResult, snap, err := sess.EvalContext(req.Context(), body.JS)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}

			if snap == nil {
				writeEPWAPublishError(w, http.StatusServiceUnavailable, "epwa_visual_unavailable", errors.New("eval visual result unavailable"), "", "", "retry:session-eval")
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, map[string]any{"result": jsResult})
		})

		// Eval bounded async JavaScript. Prefer browser actions/snapshot for long UI flows.
		r.Post("/eval_async", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				JS        string `json:"js"`
				TimeoutMs int    `json:"timeout_ms"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.JS == "" {
				writeJSON(w, 400, map[string]string{"error": "js required"})
				return
			}

			jsResult, snap, err := sess.EvalAsyncContext(req.Context(), body.JS, body.TimeoutMs)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "eval_async", "timeout_ms": body.TimeoutMs})
				return
			}
			if snap == nil {
				writeEPWAPublishError(w, http.StatusServiceUnavailable, "epwa_visual_unavailable", errors.New("async eval visual result unavailable"), "", "", "retry:session-eval-async")
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, map[string]any{"result": jsResult, "bounded_async": true})
		})

		// Resize viewport
		r.Post("/resize", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Width <= 0 || body.Height <= 0 {
				writeJSON(w, 400, map[string]string{"error": "width and height required"})
				return
			}

			snap, err := sess.Resize(body.Width, body.Height)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Inject CSS
		r.Post("/css", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				CSS string `json:"css"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.CSS == "" {
				writeJSON(w, 400, map[string]string{"error": "css required"})
				return
			}

			snap, err := sess.InjectCSS(body.CSS)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Fill — clear + type (more reliable for replacing values)
		r.Post("/fill", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector   string `json:"selector"`
				Text       string `json:"text"`
				AutoWaitMs int    `json:"auto_wait_ms"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			// #303: empty text clears the field through Fill's clear-then-input path.
			if body.Selector == "" {
				writeJSON(w, 400, map[string]string{"error": "selector (CSS or @ref) required; empty text clears the field"})
				return
			}
			resolved, resolveErr := sess.ResolveSelector(body.Selector)
			if resolveErr != nil {
				writeSessionError(w, 404, "selector_not_found", resolveErr, sess, map[string]any{"action": "fill", "selector": body.Selector})
				return
			}
			snap, err := sess.Fill(resolved, body.Text)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "fill", "selector": body.Selector, "resolved_selector": resolved})
				return
			}
			if err := applyAutoWait(sess, body.AutoWaitMs); err != nil {
				writeSessionError(w, 500, "auto_wait_failed", err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Storage-state export — GET /api/session/{sessionID}/storage/export
		// (#81): cookies + web storage as an opaque blob for login reuse.
		r.Get("/storage/export", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			state, err := sess.ExportStorageState()
			if err != nil {
				writeSessionError(w, 500, "storage_export_failed", err, sess, map[string]any{"action": "storage_export"})
				return
			}
			writeJSON(w, 200, map[string]any{"storage_state": state})
		})

		// Storage-state import — POST /api/session/{sessionID}/storage/import
		// (#81): apply a previously exported blob; authenticated state lands
		// without any secret re-entering model context.
		r.Post("/storage/import", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				StorageState *vision.StorageState `json:"storage_state"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.StorageState == nil {
				writeJSON(w, 400, map[string]string{"error": "storage_state required", "code": "storage_import_invalid"})
				return
			}
			if err := sess.ImportStorageState(body.StorageState); err != nil {
				writeSessionError(w, 400, "storage_import_failed", err, sess, map[string]any{"action": "storage_import", "schema": body.StorageState.Schema})
				return
			}
			writeJSON(w, 200, map[string]any{"imported": true, "schema": vision.StorageStateSchema, "session": sessionInfoPayload(sess)})
		})

		// Broker-bound credential fill — POST /api/session/{sessionID}/fill_secret
		// (#81): the value reaches the field through the normal fill path and is
		// then bound: every textual output channel (snapshot, read, eval,
		// diagnostics, errors) replaces its exact occurrences with [secret].
		// The response is metadata-only; the value is never echoed.
		r.Post("/fill_secret", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector string `json:"selector"`
				Value    string `json:"value"`
				Label    string `json:"label"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" || body.Value == "" {
				writeJSON(w, 400, map[string]string{"error": "selector and value are required", "code": "secret_fill_invalid"})
				return
			}
			resolvedSelector, resolveErr := sess.ResolveSelector(body.Selector)
			if resolveErr != nil {
				writeSessionError(w, 404, "selector_not_found", resolveErr, sess, map[string]any{"action": "fill_secret", "selector": body.Selector})
				return
			}
			// The snapshot is deliberately discarded: metadata-only response.
			if _, err := sess.Fill(resolvedSelector, body.Value); err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "fill_secret", "selector": body.Selector, "resolved_selector": resolvedSelector})
				return
			}
			sess.BindSecret(body.Value, body.Label)
			// In-band resolution: a successful bound-secret fill clears a pending
			// credential_form challenge; the vision layer emits the audit event.
			// Mirrors the fill_otp/otp_input and captcha auto-solve pattern:
			// server-side components resolve through the in-process token.
			// All other challenge classes still require the broker/human path.
			if challenge := sess.CurrentAuthChallenge(); challenge != nil && challenge.Class == "credential_form" {
				_ = sess.ResolveAuthChallenge(challenge.ResumeToken)
			}
			writeJSON(w, 200, map[string]any{
				"filled":    true,
				"label":     body.Label,
				"selector":  body.Selector,
				"bound":     true,
				"redaction": vision.BoundSecretMarker,
			})
		})

		// Fill-time OTP resolution — POST /api/session/{sessionID}/fill_otp
		// (#84): the code is resolved at the fill moment through the local
		// two-factor custody point, never pre-fetched, and never echoed in
		// any response, snapshot, error, or diagnostic channel.
		r.Post("/fill_otp", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector string `json:"selector"`
				Profile  string `json:"profile"`
				FloorS   int    `json:"floor_s"`
				Issuer   string `json:"issuer"`
				Name     string `json:"name"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" || body.Profile == "" {
				writeJSON(w, 400, map[string]string{"error": "selector and profile are required", "code": "otp_request_invalid"})
				return
			}
			svc := twofactor.New(cfg)
			resolve := func() (twofactor.Response, error) {
				return svc.Code(req.Context(), twofactor.Request{Profile: body.Profile, Issuer: body.Issuer, Name: body.Name})
			}
			resp, err := resolve()
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": "otp_unavailable: " + err.Error(), "code": "otp_unavailable"})
				return
			}
			floor := int64(5)
			if body.FloorS > 0 {
				floor = int64(body.FloorS)
			}
			if floor < 1 || floor > 30 {
				writeJSON(w, 400, map[string]string{"error": "floor_s must be between 1 and 30 seconds", "code": "otp_floor_invalid"})
				return
			}
			if resp.Period > 0 && floor >= int64(resp.Period) {
				writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("floor_s (%d) must be smaller than the code period (%d) or no window can satisfy it", floor, resp.Period), "code": "otp_floor_too_large"})
				return
			}
			attempts := 1
			// Expiry-aware wait: a code with less remaining validity than the
			// floor is never filled stale - the fill waits for the next period
			// window and re-resolves so the submitted code is as fresh as the
			// window allows (#84 forced-boundary requirement).
			if resp.ExpiresIn < floor && resp.Period > 0 {
				wait := time.Duration(resp.ExpiresIn+1) * time.Second
				if wait > time.Minute {
					wait = time.Minute
				}
				select {
				case <-time.After(wait):
				case <-req.Context().Done():
					writeJSON(w, 400, map[string]string{"error": "otp window wait cancelled", "code": "otp_wait_cancelled"})
					return
				}
				resp, err = resolve()
				if err != nil {
					writeJSON(w, 400, map[string]string{"error": "otp_unavailable: " + err.Error(), "code": "otp_unavailable"})
					return
				}
				attempts = 2
				if resp.ExpiresIn < floor {
					writeJSON(w, 400, map[string]string{"error": "otp code validity is still below the requested floor in a fresh window; refusing to fill a code that would expire before submit", "code": "otp_code_too_short_lived"})
					return
				}
			}
			resolvedSelector, resolveErr := sess.ResolveSelector(body.Selector)
			if resolveErr != nil {
				writeSessionError(w, 404, "selector_not_found", resolveErr, sess, map[string]any{"action": "fill_otp", "selector": body.Selector})
				return
			}
			// The snapshot is deliberately discarded: the response carries
			// metadata only so the resolved code never surfaces in a payload.
			if _, err := sess.Fill(resolvedSelector, resp.Code); err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "fill_otp", "selector": body.Selector, "resolved_selector": resolvedSelector})
				return
			}
			// The one-time code is bound as an injected secret (#81): later
			// readbacks of the field value surface [secret], never the code.
			sess.BindSecret(resp.Code, "otp")
			// In-band resolution: a successful fill clears a pending
			// otp_input challenge; the vision layer emits the audit event.
			if challenge := sess.CurrentAuthChallenge(); challenge != nil && challenge.Class == "otp_input" {
				_ = sess.ResolveAuthChallenge(challenge.ResumeToken)
			}
			writeJSON(w, 200, map[string]any{
				"filled":     true,
				"profile":    resp.Profile,
				"provider":   resp.Provider,
				"expires_in": resp.ExpiresIn,
				"period":     resp.Period,
				"digits":     resp.Digits,
				"attempts":   attempts,
			})
		})

		// Select — choose dropdown option by value or text
		r.Post("/select", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector   string   `json:"selector"`
				Values     []string `json:"values"`
				AutoWaitMs int      `json:"auto_wait_ms"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" || len(body.Values) == 0 {
				writeJSON(w, 400, map[string]string{"error": "selector and values required"})
				return
			}
			resolved, resolveErr := sess.ResolveSelector(body.Selector)
			if resolveErr != nil {
				writeSessionError(w, 404, "selector_not_found", resolveErr, sess, map[string]any{"action": "select", "selector": body.Selector})
				return
			}
			snap, err := sess.Select(resolved, body.Values)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "select", "selector": body.Selector, "resolved_selector": resolved, "values": body.Values})
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Press — keyboard key (Enter, Tab, Escape, ArrowDown, etc)
		r.Post("/press", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Key string `json:"key"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Key == "" {
				writeJSON(w, 400, map[string]string{"error": "key required (Enter, Tab, Escape, ArrowDown, etc)"})
				return
			}
			snap, err := sess.Press(body.Key)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Back — browser history back
		r.Post("/back", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			snap, err := sess.Back()
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Forward — browser history forward
		r.Post("/forward", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			snap, err := sess.Forward()
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Text — get text content of element (no screenshot)
		r.Post("/text", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector string `json:"selector"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if body.Selector == "" {
				writeJSON(w, 400, map[string]string{"error": "selector (CSS or @ref) required"})
				return
			}
			resolved, resolveErr := sess.ResolveSelector(body.Selector)
			if resolveErr != nil {
				writeSessionError(w, 404, "selector_not_found", resolveErr, sess, map[string]any{"action": "text", "selector": body.Selector})
				return
			}
			text, err := sess.TextContent(resolved)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess, map[string]any{"action": "text", "selector": body.Selector, "resolved_selector": resolved})
				return
			}
			writeJSON(w, 200, map[string]any{"text": text, "selector": body.Selector})
		})

		// GET is canonical for read-only HTTP consumers; POST remains a supported
		// compatibility transport for existing Pi/MCP/CLI clients. Both use one
		// read and evidence-delivery implementation.
		readHandler := func(w http.ResponseWriter, req *http.Request) {
			id := chi.URLParam(req, "sessionID")
			sess, ok := sm.Get(id)
			if !ok {
				if receipt, known := sm.ClosedReceipt(id); known {
					writeJSON(w, http.StatusGone, struct {
						Code  string `json:"code"`
						Error string `json:"error"`
						vision.SessionCloseReceipt
					}{"session_reaped", receipt.RetryHint, receipt})
					return
				}
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
				return
			}
			var body vision.ReadOptions
			if req.Method == http.MethodGet {
				q := req.URL.Query()
				body = vision.ReadOptions{Selector: q.Get("selector"), Format: q.Get("format"), Mode: q.Get("mode")}
				if value := q.Get("max_chars"); value != "" {
					parsed, err := strconv.Atoi(value)
					if err != nil {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid max_chars"})
						return
					}
					body.MaxChars = parsed
				}
				if value := q.Get("timeout_ms"); value != "" {
					parsed, err := strconv.Atoi(value)
					if err != nil {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid timeout_ms"})
						return
					}
					body.TimeoutMs = parsed
				}
				for key, target := range map[string]*bool{"include_links": &body.IncludeLinks, "include_images": &body.IncludeImages} {
					if value := q.Get(key); value != "" {
						parsed, err := strconv.ParseBool(value)
						if err != nil {
							writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid " + key})
							return
						}
						*target = parsed
					}
				}
			} else if err := json.NewDecoder(req.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid read options"})
				return
			}
			if body.Selector != "" {
				if resolved, resolveErr := sess.ResolveSelector(body.Selector); resolveErr == nil {
					body.Selector = resolved
				} else {
					writeSessionError(w, http.StatusNotFound, "selector_not_found", resolveErr, sess, map[string]any{"action": "read", "selector": body.Selector})
					return
				}
			}
			result, err := sess.ReadPage(body)
			if err != nil {
				writeSessionError(w, http.StatusInternalServerError, classifySessionError(err), err, sess, map[string]any{"action": "read", "selector": body.Selector})
				return
			}
			writeJSONArtifactEPWA(w, req, cfg, evidenceScopeFromSession(sess), sess.URL, "Browser source snapshot", "source_snapshot", result, http.StatusOK)
		}
		r.Get("/read", readHandler)
		r.Post("/read", readHandler)

		// Cookies — get/set/clear
		r.Post("/cookies", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body vision.CookieAction
			json.NewDecoder(req.Body).Decode(&body)
			if body.Action == "" {
				body.Action = "get"
			}
			result, err := sess.Cookies(body)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeJSON(w, 200, result)
		})

		// Auth — save/load authentication state (cookies + localStorage)
		r.Post("/auth/save", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			state, err := sess.SaveAuth()
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			w.Write(state)
		})

		r.Post("/auth/load", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var state json.RawMessage
			if err := json.NewDecoder(req.Body).Decode(&state); err != nil {
				writeJSON(w, 400, map[string]string{"error": "invalid JSON body"})
				return
			}
			report, err := sess.LoadAuth(state)
			if err != nil {
				if errors.Is(err, vision.ErrInvalidAuthState) {
					writeSessionError(w, http.StatusBadRequest, "invalid_auth_state", err, sess)
					return
				}
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			report["status"] = "loaded"
			writeJSON(w, 200, report)
		})

		// Snapshot — accessibility tree with @ref selectors
		// This is the primary way LLMs should discover page elements.
		// Returns a text tree + ref map. Use refs in click/type/hover: {"selector": "@e3"}
		r.Post("/snapshot", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body vision.SnapshotOptions
			json.NewDecoder(req.Body).Decode(&body)

			snap, err := sess.Snapshot(body)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}

			// Store refs in session so click/type/hover can resolve @e3
			sess.StoreRefs(snap.Refs)

			writeJSONArtifactEPWA(w, req, cfg, evidenceScopeFromSession(sess), sess.URL, "Browser accessibility snapshot", "dom_snapshot", snap, http.StatusOK)
		})

		// Also support GET for simple snapshot (interactive mode)
		r.Get("/snapshot", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}

			opts := vision.SnapshotOptions{Interactive: true, Compact: true}
			snap, err := sess.Snapshot(opts)
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}

			sess.StoreRefs(snap.Refs)
			writeJSONArtifactEPWA(w, req, cfg, evidenceScopeFromSession(sess), sess.URL, "Browser accessibility snapshot", "dom_snapshot", snap, http.StatusOK)
		})

		// Selector resolve — convert @ref, text=..., text/..., or role=...;name=... into a concrete CSS selector.
		r.Post("/selector/resolve", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector string `json:"selector"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			if strings.TrimSpace(body.Selector) == "" {
				writeJSON(w, 400, map[string]string{"error": "selector required"})
				return
			}
			resolved, err := sess.ResolveSelector(body.Selector)
			if err != nil {
				writeSessionError(w, 404, "selector_not_found", err, sess, map[string]any{"action": "selector_resolve", "selector": body.Selector})
				return
			}
			writeJSON(w, 200, map[string]string{"selector": body.Selector, "resolved_selector": resolved})
		})

		// Diagnostics — bounded console, exception, and network evidence (no screenshot)
		r.Get("/diagnostics", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			limit, _ := strconv.Atoi(req.URL.Query().Get("limit"))
			sinceSeq, _ := strconv.ParseUint(req.URL.Query().Get("since_seq"), 10, 64)
			level := req.URL.Query().Get("level")
			failedOnly := req.URL.Query().Get("failed_only") == "true" || req.URL.Query().Get("failed_only") == "1"
			diagnostics := sess.DiagnosticsWithOptions(vision.DiagnosticsOptions{
				Limit: limit, Level: level, FailedOnly: failedOnly, Category: req.URL.Query().Get("category"),
				SinceSeq: sinceSeq, Format: req.URL.Query().Get("format"),
			})
			writeJSONArtifactEPWA(w, req, cfg, evidenceScopeFromSession(sess), sess.URL, "Browser diagnostics bundle", "diagnostics_bundle", diagnostics, http.StatusOK)
		})

		// Diagnostics clear — reset session diagnostic buffers
		r.Post("/diagnostics/clear", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			sess.ClearDiagnostics()
			writeJSON(w, 200, map[string]string{"status": "cleared", "session_id": sess.ID})
		})

		// DOM info — structured page data for LLM reasoning (legacy, prefer /snapshot)
		r.Get("/dom", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}

			dom, err := sess.DOMInfo()
			if err != nil {
				writeSessionError(w, 500, classifySessionError(err), err, sess)
				return
			}
			writeJSONArtifactEPWA(w, req, cfg, evidenceScopeFromSession(sess), sess.URL, "Browser DOM snapshot", "dom_snapshot", dom, http.StatusOK)
		})

		// Wait for selector to appear
		r.Post("/wait", func(w http.ResponseWriter, req *http.Request) {
			sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "session not found"})
				return
			}
			var body struct {
				Selector  string `json:"selector"`
				Text      string `json:"text"`
				TimeoutMs int    `json:"timeout_ms"`
			}
			json.NewDecoder(req.Body).Decode(&body)
			// #303: wait conditions are selector OR text, not selector only.
			if body.Selector == "" && strings.TrimSpace(body.Text) == "" {
				writeJSON(w, 400, map[string]string{"error": "selector or text required"})
				return
			}
			if body.Selector == "" {
				snap, err := sess.WaitForText(body.Text, body.TimeoutMs)
				if err != nil {
					writeSessionError(w, 408, "timeout", err, sess)
					return
				}
				writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
				return
			}

			snap, err := sess.WaitFor(body.Selector, body.TimeoutMs)
			if err != nil {
				writeSessionError(w, 408, "timeout", err, sess)
				return
			}
			writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, nil)
		})

		// Captcha solver — POST /api/session/{sessionID}/captcha/solve
		if len(solver) > 0 && solver[0] != nil {
			MountSessionCaptchaRoute(r, solver[0], sm)
		}
	})
}

func authChallengePendingPayload(extra map[string]any) map[string]any {
	out := map[string]any{
		"state":     vision.LeaseAwaitingAuth,
		"code":      "auth_challenge_pending",
		"next_mode": browserModePrivateAuth,
		"suggested_next_action": "Complete authentication only through an approved private human or broker path, then call browser_auth_resolve with this session_id and its private one-use resume_token. " +
			"If the challenge is declined, stale, wrong, or cannot be completed, call browser_auth_cancel to close the session. Re-observe after a successful resolve.",
		"next_tools": []string{"browser_auth_resolve", "browser_auth_cancel"},
	}
	for key, value := range extra {
		out[key] = value
	}
	return out
}

func sessionInfoPayload(sess *vision.Session) map[string]any {
	out := map[string]any{
		"id":          sess.ID,
		"url":         focusapacket.SanitizeURL(sess.URL),
		"title":       sess.Title,
		"width":       sess.Width,
		"height":      sess.Height,
		"created_at":  sess.CreatedAt,
		"last_used":   sess.LastUsed,
		"nav_count":   sess.NavCount,
		"snap_count":  sess.SnapCount,
		"actor_ref":   sess.ActorRef,
		"lease_state": sess.LeaseState(),
	}
	if challenge := sess.CurrentAuthChallenge(); challenge != nil {
		out["auth_challenge"] = challenge
	}
	if sess.FocusaScope != nil {
		out["focusa_scope"] = sess.FocusaScope
	}
	return out
}

func resolveFocusaScope(scope *vision.FocusaScope, workpointID, continuityID, projectRoot, evidenceRef string) *vision.FocusaScope {
	if scope != nil {
		return scope
	}
	if workpointID == "" && continuityID == "" && projectRoot == "" && evidenceRef == "" {
		return nil
	}
	return &vision.FocusaScope{WorkpointID: workpointID, ContinuityID: continuityID, ProjectRoot: projectRoot, EvidenceRef: evidenceRef}
}

func mergeFocusaScope(current, incoming *vision.FocusaScope) *vision.FocusaScope {
	if incoming == nil {
		return current
	}
	if current == nil {
		return incoming
	}
	merged := *current
	if incoming.WorkpointID != "" {
		merged.WorkpointID = incoming.WorkpointID
	}
	if incoming.ContinuityID != "" {
		merged.ContinuityID = incoming.ContinuityID
	}
	if incoming.ProjectRoot != "" {
		merged.ProjectRoot = incoming.ProjectRoot
	}
	if incoming.EvidenceRef != "" {
		merged.EvidenceRef = incoming.EvidenceRef
	}
	if incoming.ProjectRef != "" {
		merged.ProjectRef = incoming.ProjectRef
	}
	if incoming.WorkstreamRef != "" {
		merged.WorkstreamRef = incoming.WorkstreamRef
	}
	if incoming.WorksetRef != "" {
		merged.WorksetRef = incoming.WorksetRef
	}
	if incoming.CallGraphRef != "" {
		merged.CallGraphRef = incoming.CallGraphRef
	}
	if incoming.WorkpointRef != "" {
		merged.WorkpointRef = incoming.WorkpointRef
	}
	if incoming.WorkItemRef != "" {
		merged.WorkItemRef = incoming.WorkItemRef
	}
	if incoming.ContinuityRef != "" {
		merged.ContinuityRef = incoming.ContinuityRef
	}
	if incoming.WorkItems != nil {
		merged.WorkItems = append([]evidencepwa.WorkItemProjection(nil), incoming.WorkItems...)
	}
	return &merged
}

func writeSessionError(w http.ResponseWriter, status int, class string, err error, sess *vision.Session, context ...map[string]any) {
	// Caller-input failures are 4xx, not 500: retry/alert logic must not treat
	// a bad selector/key or a full session scope as an engine outage (#226).
	switch class {
	case "operation_cancelled":
		status = http.StatusRequestTimeout
	case "pending_side_effect_unknown":
		status = http.StatusConflict
	case "browser_launch_failed":
		// #292: the browser process is unavailable, not the caller's input;
		// 503 names the dependency while error_class carries the cause.
		status = http.StatusServiceUnavailable
	case "selector_not_found":
		if status >= 500 {
			status = http.StatusNotFound
		}
	case "unknown_key", "url_not_allowed":
		if status >= 500 {
			status = http.StatusBadRequest
		}
	case "session_capacity":
		if status >= 500 {
			status = http.StatusTooManyRequests
		}
	}
	details := map[string]any{}
	var actionError *vision.SessionActionError
	if errors.As(err, &actionError) {
		details["action_phase"] = actionError.Phase
		details["cause_class"] = actionError.CauseClass()
		details["side_effects_may_have_occurred"] = actionError.EffectsPossible
		details["retry_requires_reobservation"] = actionError.EffectsPossible
	}
	for _, ctx := range context {
		for k, v := range ctx {
			details[k] = v
		}
	}
	var diag *vision.DiagnosticsSnapshot
	if sess != nil {
		d := sess.Diagnostics(20, "all", false)
		diag = &d
		details["session_id"] = diag.SessionID
		details["actor_ref"] = diag.ActorRef
		details["url"] = diag.URL
		details["title"] = diag.Title
		if diag.FocusaScope != nil {
			details["focusa_scope"] = diag.FocusaScope
		}
		details["diagnostics_summary"] = diag.Summary
		if len(diag.FailedRequests) > 0 {
			details["failed_requests"] = diag.FailedRequests
		}
		if len(diag.Console) > 0 {
			details["console"] = diag.Console
		}
		if len(diag.Exceptions) > 0 {
			details["exceptions"] = diag.Exceptions
		}
	}
	event := observability.ErrorEvent{
		Source:              "browser_session",
		ActorRef:            diagActorRef(sess),
		Class:               class,
		Status:              status,
		Message:             err.Error(),
		SuggestedNextAction: suggestedNextSessionAction(class),
	}
	if diag != nil {
		event.SessionID = diag.SessionID
		event.URL = diag.URL
		event.Context = map[string]any{
			"title":             diag.Title,
			"console_errors":    diag.Summary.ConsoleErrors,
			"console_warnings":  diag.Summary.ConsoleWarnings,
			"exceptions":        diag.Summary.Exceptions,
			"failed_requests":   diag.Summary.FailedRequests,
			"diagnostics_seq":   diag.Seq,
			"focusa_workpoint":  "",
			"focusa_continuity": "",
		}
		if diag.FocusaScope != nil {
			event.Context["focusa_workpoint"] = diag.FocusaScope.WorkpointID
			event.Context["focusa_continuity"] = diag.FocusaScope.ContinuityID
		}
	}
	event = observability.Record(event)
	resp := observability.NewErrorEnvelope(event, err.Error(), details)
	writeJSON(w, status, resp)
}

func diagActorRef(sess *vision.Session) string {
	if sess == nil {
		return ""
	}
	return sess.ActorRef
}

func applyAutoWait(sess *vision.Session, timeoutMs int) error {
	if timeoutMs <= 0 {
		return nil
	}
	return sess.AutoWait(timeoutMs)
}

func suggestedNextSessionAction(class string) string {
	switch class {
	case "operation_cancelled":
		return "Respect cancellation; inspect pending effects before any newly authorized retry."
	case "pending_side_effect_unknown":
		return "Read diagnostics and take a fresh snapshot; verify whether the action already occurred before retrying, and never automatically repeat it."
	case "selector_not_found":
		return "Call /api/session/{id}/snapshot or /diagnostics, then retry using a current @ref or more specific selector."
	case "timeout", "navigation_failed":
		return "Read diagnostics for console/network failures; retry once if transient, otherwise fix the page/navigation target."
	case "browser_launch_failed":
		return "Retry once after a short backoff; if it persists, check /api/browser/health (fail_count, current_capacity) before reopening — the browser process failed to become ready, not the page."
	case "page_unavailable":
		return "Close the stale session and open a new session before retrying the action."
	case "url_not_allowed":
		return "Use an http:// or https:// URL allowed by the engine URL safety policy; private/internal URLs require allow_private_urls."
	case "screenshot_failed":
		return "Retry screenshot once, then reopen the session if the page target is unavailable."
	case "eval_failed":
		return "Read browser_diagnostics console/exceptions, keep browser_eval_async bounded, and split long UI work into snapshot plus direct actions."
	default:
		return "Inspect error_class, diagnostics_summary, console, exceptions, and failed_requests before retrying."
	}
}

func classifySessionError(err error) string {
	if err == nil {
		return "unknown"
	}
	if errors.Is(err, context.Canceled) {
		return "operation_cancelled"
	}
	var actionError *vision.SessionActionError
	classificationError := err
	if errors.As(err, &actionError) {
		if actionError.EffectsPossible {
			return "pending_side_effect_unknown"
		}
		if actionError.Cause != nil {
			classificationError = actionError.Cause
		}
	}
	msg := strings.ToLower(classificationError.Error())
	switch {
	// #292: pool launch/queue failures are dependency conditions, not page
	// work; classify them before the generic timeout bucket so callers get
	// the distinguishing cause (browser_launch_failed / session_capacity).
	case errors.Is(err, vision.ErrLaunchTimeout), errors.Is(err, vision.ErrQueueFull), errors.Is(err, vision.ErrQueueTimeout):
		if errors.Is(err, vision.ErrLaunchTimeout) {
			return "browser_launch_failed"
		}
		return "session_capacity"
	// #293: navigation completed; only the capture failed. Classify by the
	// typed sentinel before the message buckets — the wrapped text mentions
	// navigation and would otherwise be mislabeled navigation_failed.
	case errors.Is(err, vision.ErrPageCaptureFailed):
		return "page_capture_failed"
	case strings.Contains(msg, "launch"):
		return "browser_launch_failed"
	case strings.Contains(msg, "queue full") || strings.Contains(msg, "queue timeout"):
		return "session_capacity"
	case strings.Contains(msg, "selector") || strings.Contains(msg, "element"):
		return "selector_not_found"
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") || strings.Contains(msg, "timed out"):
		return "timeout"
	case strings.Contains(msg, "unknown key"):
		return "unknown_key"
	case strings.Contains(msg, "max sessions"):
		return "session_capacity"
	case strings.Contains(msg, "url scheme not allowed") || strings.Contains(msg, "url not allowed"):
		return "url_not_allowed"
	case strings.Contains(msg, "navigation") || strings.Contains(msg, "navigate"):
		return "navigation_failed"
	case strings.Contains(msg, "screenshot"):
		return "screenshot_failed"
	case strings.Contains(msg, "click"):
		return "click_failed"
	case strings.Contains(msg, "eval") || strings.Contains(msg, "javascript"):
		return "eval_failed"
	case strings.Contains(msg, "closed") || strings.Contains(msg, "crash") || strings.Contains(msg, "target"):
		return "page_unavailable"
	default:
		return "action_failed"
	}
}

func writeScreenshotOutput(w http.ResponseWriter, req *http.Request, cfg *config.Config, sess *vision.Session, snap *vision.SnapResult, output string) {
	mode := strings.ToLower(strings.TrimSpace(output))
	if mode != "" && mode != "json" && mode != "file" && mode != "url" && mode != "epwa" {
		writeJSON(w, 400, map[string]string{"error": "output must be epwa, json, file, or url"})
		return
	}
	extra := map[string]any{"output": "epwa"}
	if mode != "" && mode != "epwa" {
		extra["requested_output"] = mode
		extra["raw_output_posture"] = "withheld_by_mandatory_epwa_delivery"
	}
	writeSessionSnapshot(w, req, cfg, sess, snap, http.StatusOK, extra)
}
