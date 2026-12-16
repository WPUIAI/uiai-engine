package routes

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/privatectx"
	"github.com/go-chi/chi/v5"
)

// MountPrivateContextRoutes exposes the #333 provider-auth capacity model:
// private_context_slots status (used/free/ETA/reservations) and an admission
// endpoint that fails closed unless the context is a private_ephemeral trust
// class. Private-context capacity is deliberately separate from page_slots.
func MountPrivateContextRoutes(r chi.Router, adm *privatectx.Admission) {
	if adm == nil {
		return
	}

	r.Get("/status", func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, 200, adm.Status())
	})

	r.Post("/reserve", func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "read body", "code": "private_context_invalid"})
			return
		}
		var in struct {
			ID                string   `json:"id"`
			Actor             string   `json:"actor"`
			Project           string   `json:"project"`
			Node              string   `json:"node"`
			OriginAllowlist   []string `json:"origin_allowlist"`
			ExpiresAt         string   `json:"expires_at"`
			MutationAuthority bool     `json:"mutation_authority"`
			Trust             string   `json:"trust"` // trust class override; "" = private_ephemeral
		}
		if err := json.Unmarshal(body, &in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid JSON", "code": "private_context_invalid"})
			return
		}
		trust := privatectx.TrustClass(strings.TrimSpace(in.Trust))
		if trust == "" {
			trust = privatectx.TrustPrivateEphemeral
		}
		res := privatectx.Reservation{
			ID:                strings.TrimSpace(in.ID),
			Actor:             in.Actor,
			Project:           in.Project,
			Node:              in.Node,
			OriginAllowlist:   in.OriginAllowlist,
			MutationAuthority: in.MutationAuthority,
		}
		if in.ExpiresAt != "" {
			if t, err := time.Parse(time.RFC3339, in.ExpiresAt); err == nil {
				res.ExpiresAt = t
			}
		}
		stored, err := adm.AdmitProviderAuth(res, trust)
		if err != nil {
			writeJSON(w, 409, map[string]string{"error": err.Error(), "code": "private_context_admission_failed"})
			return
		}
		writeJSON(w, 201, stored)
	})

	r.Delete("/{id}", func(w http.ResponseWriter, req *http.Request) {
		adm.Release(chi.URLParam(req, "id"))
		writeJSON(w, 200, map[string]string{"status": "released"})
	})
}
