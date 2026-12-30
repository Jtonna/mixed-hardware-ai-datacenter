package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The check of a script profile that is not saved (POST
// /api/config/check-profile): its script runs against the fleet as it is
// now, with the limits of a saved one, and the plan is judged as a saved
// profile's plan check judges it. It does less than that check: it starts no
// helper and runs no engine tool, and it leaves nothing behind that a later
// plan or request could read (no probe answer or failure, no order of the
// kept answers, no API family of the profile).

const (
	needsToolRun = "needs a tool run: the check of an unsaved profile runs no engine tools and has no stored answer for this one. " +
		"To get the answer, save the profile at stage test and run the saved check, or run the figures step"
	needsHelperRun = "needs a tool run with helpers: the check of an unsaved profile starts none and has no stored answer for this one. " +
		"To get the answer, save the profile at stage test and send it a request, or run the figures step"
)

// checkHost is a run's host that answers probes from the stored answers only.
type checkHost struct{ runHost }

func (h checkHost) Probe(_ context.Context, engine, build, tool string, args []string) ([]byte, error) {
	if sp, ok := h.shared.(script.StoredProber); ok {
		if out, ok := sp.StoredProbe(engine, build, tool, args); ok {
			return out, nil
		}
	}
	if h.s != nil && h.s.probes != nil { // a build or a tool that is not there is said as such
		if _, _, err := h.s.probes.asyncKey(script.ProbeRequest{Engine: engine, Build: build, Tool: tool, Args: args}, nil); err != nil {
			return nil, err
		}
	}
	return nil, errors.New(needsToolRun)
}

func (h checkHost) ProbeAsync(_ context.Context, req script.ProbeRequest) ([]byte, string, error) {
	if h.s == nil || h.s.probes == nil {
		return nil, "", errors.New(needsToolRun)
	}
	facts := map[string]script.NodeFacts{}
	for _, f := range h.nodes {
		facts[f.ID] = f
	}
	key, _, err := h.s.probes.asyncKey(req, facts)
	var pe *pendingErr
	switch {
	case errors.As(err, &pe) && !req.Wait:
		return nil, pe.why, nil
	case err != nil:
		return nil, "", err
	}
	if out, ok := h.s.async.peek(key); ok {
		return out, "", nil
	}
	switch {
	case len(req.Helpers) > 0:
		return nil, needsHelperRun, nil
	case req.Wait:
		return nil, "", errors.New(needsToolRun)
	}
	return nil, needsToolRun, nil
}

// CheckScript plans p, a script profile that need not be saved, as a request
// for it would meet the fleet now. It changes nothing. A copy loaded under
// p's name does not stop the check: Instance is its state, and its nodes
// count as those of any loaded model (it may be the plan's own victim).
func (s *Scheduler) CheckScript(ctx context.Context, p *core.Profile) (PlanReport, error) {
	if !isScript(p) {
		return PlanReport{}, fmt.Errorf("profile %s is not a script profile", p.Name)
	}
	type facts struct {
		nodes    []script.NodeFacts
		place    *placeInput
		measures measureSnap
		req      script.Request
	}
	f, err := askRead(s, ctx, "script facts of an unsaved "+p.Name, func(c *schedCore) facts {
		return facts{nodes: c.scriptHostNodes(), place: c.scriptPlaceInput(p, 0, c.scriptNodes()), measures: c.measureSnapshot(), req: scriptRequestOf(p, c.cfg)}
	})
	if err != nil {
		return PlanReport{}, err
	}
	h := checkHost{runHost{nodes: f.nodes, shared: s.scriptHost, place: f.place, s: s, profile: f.req.Profile, measures: f.measures, reads: &readLog{}}}
	t0 := time.Now()
	pl, runErr := script.Run(withProbeScope(ctx, p.Script), p.Script, f.req, h, s.opts.Scripts.Limits)
	took := time.Since(t0)
	plan := &pl
	if runErr != nil {
		plan = nil
	}
	return askRead(s, ctx, "script check of an unsaved "+p.Name, func(c *schedCore) PlanReport {
		r := c.scriptJudge(p, plan, runErr, took)
		if in := c.insts[p.Name]; in != nil {
			r.Instance = in.state.String()
		}
		if b, on := c.backoffActive(p.Name); on && r.Reason == "" {
			r.Reason = fmt.Sprintf("the saved profile is backed off after a failed load (until %s); saving a change does not end that by itself", b.until.Format(time.RFC3339))
		}
		return r
	})
}

// ScriptCheckError is the report of a script that does not parse, as a plan
// check shows a script's own error; false when it does.
func ScriptCheckError(id, src string, engines map[string]string) (PlanReport, bool) {
	err := script.Check(src)
	if err == nil {
		return PlanReport{}, false
	}
	return PlanReport{Profile: id, Host: core.HostNode, Action: PlanReject, Reason: fmt.Sprintf("profile %s: script: %v", id, err),
		Script: &ScriptView{Error: scriptErrorView(err), Engines: maps.Clone(engines)}}, true
}
