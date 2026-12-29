package script

import (
	"context"
	"encoding/json"
	"fmt"

	"go.starlark.net/starlark"
)

// Probes with helper roles, asynchronous probes and a per-call memory cap
// (probe(..., helpers=, wait=, memory_mib=)). The runtime only shapes the
// request; the host runs it (AsyncProber). A probe without any of the three
// keeps the plain path (Host.Probe) exactly as before.
//
// A helper is a role(...) value: a program of an engine set that the host
// starts on the role's node for the probe only, with nothing loaded and no
// memory need, so the tool (on the scheduler machine) can talk to it. The
// tool's args name a helper's address with addr("<helper name>"). With
// helpers the probe is always asynchronous (wait=False): starting programs
// on nodes takes longer than one script run.
//
// While an asynchronous probe has no answer yet, probe returns None and the
// run is pending: its plan carries Plan.Pending, and the caller never
// launches anything from a pending plan; it runs the script again later.

// MaxProbeHelpers is the most helpers one probe may start.
const MaxProbeHelpers = 16

// ProbeRequest is one probe as the host gets it.
type ProbeRequest struct {
	Engine, Build, Tool string
	Args                []string
	// Helpers are the helper roles, in the order given (names unique, one
	// per node, no needs, not serving, no model files, no keys).
	Helpers []Role
	// Wait: answer within this run (no helpers). False: answer from the
	// host's cache, else pending while the host runs it.
	Wait bool
	// MemoryMiB is the tool's memory cap the call asks for; 0: the host's
	// cap. It may only lower the cap: the host refuses a larger one.
	MemoryMiB int64
}

// AsyncProber is a Host that runs helper, asynchronous and memory-capped
// probes.
type AsyncProber interface {
	// ProbeAsync returns the tool's stdout, or a non-empty pending reason
	// while the probe has no answer yet (never with Wait), or the error.
	ProbeAsync(ctx context.Context, req ProbeRequest) (out []byte, pending string, err error)
}

// probeOpts are probe's arguments beyond engine, tool and args.
type probeOpts struct {
	helpers []Role
	wait    bool
	memMiB  int64
	set     bool // any of the three was given
}

func (r *run) probeOptions(helpersV, waitV, memV starlark.Value) (probeOpts, error) {
	o := probeOpts{wait: true}
	if helpersV != starlark.None {
		o.set = true
		seq, ok := helpersV.(starlark.Indexable)
		if !ok {
			return o, invalidf("probe: helpers must be a list of role(...) values, got %s", helpersV.Type())
		}
		names, nodes := map[string]bool{}, map[string]bool{}
		for i := 0; i < seq.Len(); i++ {
			rv, ok := seq.Index(i).(*roleValue)
			if !ok {
				return o, invalidf("probe: helpers[%d] must be a role(...) value, got %s", i, seq.Index(i).Type())
			}
			h := rv.r
			if err := helperShape(h); err != nil {
				return o, err
			}
			if names[h.Name] {
				return o, invalidf("probe: two helpers are named %q", h.Name)
			}
			if nodes[h.Node] {
				return o, invalidf("probe: two helpers are on node %s (a node runs one launch at a time)", h.Node)
			}
			names[h.Name], nodes[h.Node] = true, true
			o.helpers = append(o.helpers, h)
		}
		if len(o.helpers) > MaxProbeHelpers {
			return o, invalidf("probe: %d helpers, at most %d", len(o.helpers), MaxProbeHelpers)
		}
	}
	if waitV != starlark.None {
		o.set = true
		b, ok := waitV.(starlark.Bool)
		if !ok {
			return o, invalidf("probe: wait must be True or False, got %s", waitV.Type())
		}
		o.wait = bool(b)
	}
	if memV != starlark.None {
		o.set = true
		n, err := toInt64("probe", "memory_mib", memV)
		if err != nil {
			return o, err
		}
		if n <= 0 {
			return o, invalidf("probe: memory_mib must be positive, got %d", n)
		}
		o.memMiB = n
	}
	if len(o.helpers) > 0 && o.wait {
		return o, invalidf("probe: helpers need wait = False (starting them takes longer than a script run)")
	}
	return o, nil
}

// helperShape checks one helper role: it loads nothing and needs nothing.
func helperShape(h Role) error {
	switch {
	case h.Serves:
		return invalidf("probe: helper %s must not serve", h.Name)
	case h.Needs.DeviceMiB != 0 || h.Needs.RAMMiB != 0:
		return invalidf("probe: helper %s must not have needs (a helper loads nothing)", h.Name)
	case h.Files != nil:
		return invalidf("probe: helper %s has files=; a helper gets no model files", h.Name)
	}
	for _, s := range append(append([]string{}, h.Args...), mapValues(h.Env)...) {
		for _, m := range tokenRE.FindAllStringSubmatch(s, -1) {
			switch m[1] {
			case "file":
				return invalidf("probe: helper %s names a model file (%s); a helper loads nothing", h.Name, m[0])
			case "models":
				return invalidf("probe: helper %s names the models folder (MODELS); a helper loads nothing", h.Name)
			case "key", "keyfile":
				return invalidf("probe: helper %s uses a key (%s); a helper gets none", h.Name, m[0])
			case "addr":
				return invalidf("probe: helper %s names an address (%s); only the tool's args may", h.Name, m[0])
			}
		}
	}
	return nil
}

// probeAsync is probe() with helpers, wait or memory_mib.
func (r *run) probeAsync(ev *engineValue, tool string, list []string, o probeOpts) (starlark.Value, error) {
	ap, ok := r.host.(AsyncProber)
	if !ok {
		return nil, &probeError{msg: fmt.Sprintf("probe %s %s: this host cannot run probes with helpers, wait or memory_mib", ev.e.Name, tool)}
	}
	helperNames := map[string]bool{}
	for _, h := range o.helpers {
		helperNames[h.Name] = true
	}
	for i, a := range list {
		for _, m := range tokenRE.FindAllStringSubmatch(a, -1) {
			if m[1] == "addr" && !helperNames[m[2]] {
				return nil, invalidf("probe: args[%d] names %s, which is not one of its helpers", i, m[0])
			}
		}
	}
	req := ProbeRequest{Engine: ev.e.Name, Build: ev.e.Build, Tool: tool, Args: list, Helpers: o.helpers, Wait: o.wait, MemoryMiB: o.memMiB}
	kb, _ := json.Marshal(req)
	key := "async\x00" + string(kb)
	if v, ok := r.probes[key]; ok {
		return v, nil
	}
	out, pending, err := ap.ProbeAsync(r.ctx, req)
	if err != nil {
		if r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
		return nil, &probeError{msg: fmt.Sprintf("probe %s %s: %v", ev.e.Name, tool, err)}
	}
	if pending != "" {
		if o.wait {
			return nil, &probeError{msg: fmt.Sprintf("probe %s %s: the host answered pending to a waiting probe", ev.e.Name, tool)}
		}
		r.pending = append(r.pending, fmt.Sprintf("probe %s %s: %s", ev.e.Name, tool, pending))
		return starlark.None, nil
	}
	v, err := r.decodeProbe(ev, tool, out)
	if err != nil {
		return nil, err
	}
	r.probes[key] = v
	return v, nil
}
