package scheduler

import (
	"fmt"
	"net/http"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// gateRefusal is the refusal of p's load by the load gate (Options.LoadGate,
// Pool.LoadGate: no verified program release is served, or the host
// program is not the release's llama build, design 5.1), or nil when the
// gate lets it through or does not cover it.
//
// The gate covers the loads startInstance checks it for: with agents, every
// profile but a script profile (whose generic launches never asked it). It
// is fixed for the scheduler's life (cmd/llm-scheduler loadPrograms, at
// start) and the same for every node, so a closed gate cannot open by
// itself: waiting cannot help, and a request is refused at once. A node
// that is merely not ready yet (an agent that has not registered or
// reported its programs since a restart) is not the gate; such a request
// still waits.
//
// The message carries the gate's own text, which names the cause (no
// verified release, the host program's build not readable, or another
// build), and a cause-neutral remedy: each cause is fixed differently.
func (c *schedCore) gateRefusal(p *core.Profile) *Error {
	if !c.agents || c.loadGate == nil || isScript(p) {
		return nil
	}
	err := c.loadGate()
	if err == nil {
		return nil
	}
	return &Error{Status: http.StatusServiceUnavailable, Reason: ReasonSameBuild,
		Message: fmt.Sprintf("profile %s cannot be loaded: the same-build rule refuses every load: %s; loads stay refused until the scheduler is restarted with that fixed (GET /api/system, programs, names the check's result)", p.Name, err)}
}
