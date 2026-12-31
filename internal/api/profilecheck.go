package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgsvc"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// cfgCheckProfile is POST /api/config/check-profile {"id", "profile"}: what
// saving the profile and planning it would answer, without saving it. The
// body's profile is a whole profile, as a write takes it. The answer is 200
// with
//
//	revision   the configuration it was checked against
//	messages   what a write would refuse ([] when it would be accepted); for
//	           a stored profile of a kind this version does not run, sent
//	           unchanged: that it is kept as stored and cannot run
//	plan       for kind script: the plan as POST /api/plan shows it, or the
//	           script's error with its place in plan.script.error; null when
//	           there is none (another kind, or a refused field)
//
// It writes, loads and starts nothing (scheduler CheckScript).
func (s *Server) cfgCheckProfile(w http.ResponseWriter, r *http.Request) {
	sv := s.svc(w)
	if sv == nil {
		return
	}
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		ID      string          `json:"id"`
		Profile json.RawMessage `json:"profile"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		apiErr(w, http.StatusBadRequest, `the body must be {"id": "...", "profile": {...}}: %v`, err)
		return
	}
	if req.ID == "" || len(req.Profile) == 0 || req.Profile[0] != '{' {
		apiErr(w, http.StatusBadRequest, `the body must be {"id": "...", "profile": {...}}`)
		return
	}
	out := map[string]any{"id": req.ID, "revision": sv.Revision(), "messages": []string{}, "plan": nil}
	spec, err := cfgsvc.ParseProfile(req.Profile)
	var p *core.Profile
	if err == nil {
		var rev int64
		p, rev, err = sv.CheckProfile(r.Context(), req.ID, spec)
		out["revision"] = rev
	}
	var ve *cfgsvc.ValidationError
	switch {
	case errors.As(err, &ve):
		out["messages"] = ve.Messages
		if spec != nil && spec.Kind == string(core.KindScript) && spec.Script != "" {
			if rep, bad := scheduler.ScriptCheckError(req.ID, spec.Script, spec.Engines); bad {
				out["plan"] = planJSON(rep)
			}
		}
	case err != nil:
		s.cfgErr(w, err)
		return
	case p == nil: // stored, of a kind this version does not run, and unchanged
		out["messages"] = []string{config.UnsupportedText(req.ID, core.Kind(spec.Kind))}
	case p.Kind == core.KindScript:
		rep, err := s.sched.CheckScript(r.Context(), p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		out["plan"] = planJSON(rep)
	}
	writeJSON(w, http.StatusOK, out)
}

// planJSON is a plan report as POST /api/plan shows it.
func planJSON(rep scheduler.PlanReport) map[string]any {
	v := jsonView(rep).(map[string]any)
	v["model"] = v["profile"]
	delete(v, "profile")
	return v
}
