package api

import "net/http"

// GET /api/debug/plan-inputs: the figures a placement is computed from
// that no other read shows (scheduler.PlanInputsDoc): per node the matched
// tier's headroom, shared memory, link speed and settle time, the live and
// plan budgets, the stable order's held figure, the last file loaded and
// whether the node is free; per sized profile the provider's base need.
// Read-only and engine-free; it names nodes only as GET /api/status does
// (id, hostname) and carries no address or key. Bounded: truncated says a
// list was cut. A recorded snapshot reads it to replay plans exactly
// (examples/engines/llama/tools/plan-snapshot).
func (s *Server) planInputsRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/debug/plan-inputs", s.handlePlanInputs)
}

func (s *Server) handlePlanInputs(w http.ResponseWriter, r *http.Request) {
	doc, err := s.sched.PlanInputs(r.Context())
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}
