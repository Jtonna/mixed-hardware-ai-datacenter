package scheduler

import "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"

// wire is what the proxy applies to the requests of a script instance:
// its plan's request_defaults and usage mapping (package wiremap). Both
// nil for other kinds and for plans without them.
type wire struct {
	defaults *wiremap.Defaults
	usage    *wiremap.Usage
}

func (in *inst) wire() wire {
	if in == nil || in.script == nil {
		return wire{}
	}
	return wire{defaults: in.script.plan.RequestDefaults, usage: in.script.plan.Usage}
}
