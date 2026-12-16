package routes

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/identity"
	"github.com/go-chi/chi/v5"
)

// newIdentitySeed returns a positive random seed for identities created
// without an explicit one. The seed is persisted (and exported), so an
// auto-seeded identity stays reproducible like a pinned one.
func newIdentitySeed() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().UnixNano()
	}
	seed := int64(binary.BigEndian.Uint64(b[:]) >> 1) // keep positive
	if seed == 0 {
		seed = 1
	}
	return seed
}

// MountIdentityRoutes exposes the first-class identity store (#338): CRUD,
// export/import (the #81-style restart-survival path), and per-identity
// detail. Identities are the reusable fingerprint/locale/timezone/proxy
// bundles sessions present via POST /api/session {"identity": "<name>"}.
func MountIdentityRoutes(r chi.Router, store *identity.Store) {
	if store == nil {
		return
	}

	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		list := store.List()
		out := make([]map[string]any, 0, len(list))
		for _, id := range list {
			out = append(out, identitySummary(id))
		}
		writeJSON(w, 200, map[string]any{"identities": out, "count": len(out)})
	})

	r.Post("/", func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "read body", "code": "identity_import_invalid"})
			return
		}
		// Two shapes: an exported envelope ({"version":1,"kind":"uiai.identity",...})
		// or a bare identity object. Both are accepted so exports can be piped
		// straight back in.
		var id *identity.Identity
		if trimmed := strings.TrimSpace(string(body)); strings.HasPrefix(trimmed, "{") && strings.Contains(trimmed, `"kind"`) {
			id, err = identity.Import(body)
		} else {
			var bare identity.Identity
			if jerr := json.Unmarshal(body, &bare); jerr != nil {
				writeJSON(w, 400, map[string]string{"error": "invalid identity JSON", "code": "identity_import_invalid"})
				return
			}
			id = &bare
			id.Derive()
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error(), "code": "identity_import_invalid"})
			return
		}
		// #338 ergonomics: generate a seed when the caller did not provide one;
		// the seed is persisted, so determinism is preserved.
		if id.Seed == 0 {
			id.Seed = newIdentitySeed()
		}
		if err := id.Validate(); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error(), "code": "identity_invalid"})
			return
		}
		if err := store.Save(id); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error(), "code": "identity_save_failed"})
			return
		}
		writeJSON(w, 201, map[string]any{"identity": identitySummary(id)})
	})

	r.Route("/{identityID}", func(r chi.Router) {
		r.Get("/", func(w http.ResponseWriter, req *http.Request) {
			id, ok := store.Get(chi.URLParam(req, "identityID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "identity not found", "code": "identity_not_found"})
				return
			}
			writeJSON(w, 200, map[string]any{"identity": id})
		})

		r.Get("/export", func(w http.ResponseWriter, req *http.Request) {
			id, ok := store.Get(chi.URLParam(req, "identityID"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "identity not found", "code": "identity_not_found"})
				return
			}
			data, err := id.Export()
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error(), "code": "identity_export_failed"})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", id.ID+".identity.json"))
			_, _ = w.Write(data)
		})

		r.Put("/", func(w http.ResponseWriter, req *http.Request) {
			name := chi.URLParam(req, "identityID")
			body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": "read body", "code": "identity_import_invalid"})
				return
			}
			var id identity.Identity
			if err := json.Unmarshal(body, &id); err != nil {
				writeJSON(w, 400, map[string]string{"error": "invalid identity JSON", "code": "identity_import_invalid"})
				return
			}
			id.ID = name // path name wins; identities are addressed by it
			id.Derive()
			if err := store.Save(&id); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error(), "code": "identity_save_failed"})
				return
			}
			writeJSON(w, 200, map[string]any{"identity": identitySummary(&id)})
		})

		r.Delete("/", func(w http.ResponseWriter, req *http.Request) {
			name := chi.URLParam(req, "identityID")
			if _, ok := store.Get(name); !ok {
				writeJSON(w, 404, map[string]string{"error": "identity not found", "code": "identity_not_found"})
				return
			}
			if err := store.Delete(name); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error(), "code": "identity_delete_failed"})
				return
			}
			writeJSON(w, 200, map[string]any{"deleted": name})
		})
	})
}

func identitySummary(id *identity.Identity) map[string]any {
	return map[string]any{
		"id":                   id.ID,
		"seed":                 id.Seed,
		"fingerprint_preset":   id.FingerprintPreset,
		"platform":             id.Platform(),
		"locale":               id.Locale,
		"languages":            id.Languages,
		"timezone":             id.Timezone,
		"hardware_concurrency": id.HardwareConcurrency,
		"device_memory_gb":     id.DeviceMemoryGB,
		"user_agent":           id.UAFor(0),
		"proxy_binding":        id.ProxyBinding,
		"created_at":           id.CreatedAt,
	}
}
