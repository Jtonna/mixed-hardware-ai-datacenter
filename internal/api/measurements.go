package api

import (
	"net/http"
	"strconv"
)

// GET /api/measurements?key=<key>&limit=<n>: the script measurements the
// scheduler holds (scheduler.MeasurementsDoc), read-only. Without key every
// key is listed. limit is 1 to 4096, default 100; total says how many rows
// match, so a cut list is visible as total > len(measurements).

const (
	measurementsDefaultLimit = 100
	measurementsMaxKey       = 200
)

func (s *Server) handleMeasurements(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	key := q.Get("key")
	if len(key) > measurementsMaxKey {
		apiErr(w, http.StatusBadRequest, "key is longer than %d bytes", measurementsMaxKey)
		return
	}
	limit := measurementsDefaultLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			apiErr(w, http.StatusBadRequest, "limit must be a whole number of 1 or more, got %q", raw)
			return
		}
		limit = n
	}
	doc, err := s.sched.Measurements(r.Context(), key, limit)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": doc.Key, "limit": doc.Limit, "total": doc.Total,
		"measurements": jsonView(doc.Rows)})
}
