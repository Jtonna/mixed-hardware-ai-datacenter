package api

import (
	"encoding/json"
	"net/http"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
)

// handleCacheEvict is POST /api/cache/evict: drop a profile's model file
// from the page cache of machines. No profile this version runs names a model
// file (a script's files are the script's), so it only refuses, as it always
// did for such a profile: 400 for a bad body, 404 for an unknown profile,
// else 400.
func (s *Server) handleCacheEvict(w http.ResponseWriter, r *http.Request) {
	var req bench.CacheEvictRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Model == "" {
		proxy.WriteError(w, http.StatusBadRequest, "body must be JSON with a \"model\" field, and optionally \"nodes\" and \"local\"", "invalid_request_error", "bad request", nil)
		return
	}
	if len(req.Nodes) > 64 {
		proxy.WriteError(w, http.StatusBadRequest, "at most 64 nodes", "invalid_request_error", "bad request", nil)
		return
	}
	cfg := s.conf()
	p, _, ok := cfg.Resolve(req.Model)
	if !ok {
		msg := "unknown model " + req.Model
		if _, stored := cfg.ResolveUnsupported(req.Model); stored {
			msg += ": " + cfg.NotFoundText(req.Model)
		}
		proxy.WriteError(w, http.StatusNotFound, msg, "invalid_request_error", "model_not_found", nil)
		return
	}
	proxy.WriteError(w, http.StatusBadRequest, "profile "+p.Name+" has no model file", "invalid_request_error", "bad request", nil)
}
