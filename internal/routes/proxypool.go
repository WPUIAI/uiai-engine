package routes

import (
	"net/http"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

// evictedUntilJSON renders an eviction deadline as RFC3339 UTC, or nil when
// the node is not evicted.
func evictedUntilJSON(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

// MountProxyPoolRoutes exposes the shared egress proxy pool (#339/#341):
// per-node health (alive/latency/exit-geo), the active rotation policy, the
// coherence mode, and the configured endpoints. Dead-node eviction status is
// surfaced per node so operators can see why an egress is out of rotation.
func MountProxyPoolRoutes(r chi.Router, sm *vision.SessionManager) {
	r.Get("/health", func(w http.ResponseWriter, req *http.Request) {
		pp := sm.ProxyPool()
		if pp == nil {
			writeJSON(w, 200, map[string]any{
				"configured": false,
				"message":    "no egress proxy pool configured; sessions egress directly",
			})
			return
		}
		snapshot := pp.HealthSnapshot()
		nodes := make([]map[string]any, 0, len(snapshot))
		aliveCount := 0
		for _, h := range snapshot {
			if h.Alive {
				aliveCount++
			}
			nodes = append(nodes, map[string]any{
				"server":               h.Server,
				"label":                h.Label,
				"exit_geo":             h.Region, // country-level geo tag (self-hosted, keyless)
				"alive":                h.Alive,
				"consecutive_failures": h.Failures,
				"successes":            h.Successes,
				"assignments":          h.Assignments,
				"last_latency_ms":      h.LastLatency.Milliseconds(),
				"evicted_until":        evictedUntilJSON(h.EvictedUntil),
			})
		}
		writeJSON(w, 200, map[string]any{
			"configured":     true,
			"rotation":       pp.Rotation(),
			"default_scope":  pp.DefaultScope(),
			"coherence_mode": pp.CoherenceMode(),
			"endpoint_count": len(snapshot),
			"alive_count":    aliveCount,
			"nodes":          nodes,
		})
	})

	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		pp := sm.ProxyPool()
		if pp == nil {
			writeJSON(w, 200, map[string]any{"configured": false, "endpoints": []any{}})
			return
		}
		eps := pp.Endpoints()
		out := make([]map[string]any, 0, len(eps))
		for _, ep := range eps {
			out = append(out, map[string]any{"server": ep.Server, "label": ep.Label, "region": ep.Region})
		}
		writeJSON(w, 200, map[string]any{"configured": true, "rotation": pp.Rotation(), "endpoints": out})
	})
}
