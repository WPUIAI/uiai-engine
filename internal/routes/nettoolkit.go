package routes

import (
	"encoding/json"
	"net/http"

	"github.com/WPUIAI/uiai-engine/internal/nettoolkit"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

// mountSessionInterceptRoutes registers the #330 per-session network toolkit
// API: enable/configure interception, read the replay journal and the guard
// denial audit, replay recorded requests with mutations, and run a paced
// rate-limit probe. All routes are session-scoped.
func mountSessionInterceptRoutes(r chi.Router, sm *vision.SessionManager) {
	r.Get("/intercept", func(w http.ResponseWriter, req *http.Request) {
		sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "session not found"})
			return
		}
		writeJSON(w, 200, sess.InterceptStatus())
	})

	r.Post("/intercept", func(w http.ResponseWriter, req *http.Request) {
		sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "session not found"})
			return
		}
		var cfg vision.InterceptConfig
		if err := json.NewDecoder(req.Body).Decode(&cfg); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid intercept config: " + err.Error()})
			return
		}
		if err := sess.EnableInterception(cfg); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, sess.InterceptStatus())
	})

	r.Get("/intercept/journal", func(w http.ResponseWriter, req *http.Request) {
		sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "session not found"})
			return
		}
		writeJSON(w, 200, map[string]any{"entries": sess.InterceptJournal()})
	})

	r.Delete("/intercept/journal", func(w http.ResponseWriter, req *http.Request) {
		sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "session not found"})
			return
		}
		sess.ClearInterceptJournal()
		writeJSON(w, 200, map[string]string{"status": "cleared"})
	})

	r.Post("/intercept/replay", func(w http.ResponseWriter, req *http.Request) {
		sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "session not found"})
			return
		}
		var body struct {
			Mutations []nettoolkit.Mutation `json:"mutations"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		writeJSON(w, 200, map[string]any{"results": sess.ReplayIntercepted(body.Mutations)})
	})

	r.Post("/intercept/probe", func(w http.ResponseWriter, req *http.Request) {
		sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "session not found"})
			return
		}
		var plan nettoolkit.ProbePlan
		if err := json.NewDecoder(req.Body).Decode(&plan); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid probe plan: " + err.Error()})
			return
		}
		hits, err := sess.ProbeRateLimit(plan)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"hits": hits})
	})

	r.Get("/intercept/audit", func(w http.ResponseWriter, req *http.Request) {
		sess, ok := sm.Get(chi.URLParam(req, "sessionID"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "session not found"})
			return
		}
		writeJSON(w, 200, map[string]any{"entries": sess.InterceptAudit()})
	})
}
