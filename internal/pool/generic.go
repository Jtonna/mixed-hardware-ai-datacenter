package pool

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Generic launches for kind: script profiles (agent contract 6.17). The
// scheduler's script plan names a node, an engine build and the process's
// arguments; the pool sends that as a launch of role engine to the node's
// agent and drives the child exactly as a host launch (hostlaunch.go):
// lease renewals, state reads, the log copied, ready when the agent says
// so, the end when it reports one. The pool knows no engine.

var (
	_ scheduler.GenericLauncher = (*Pool)(nil)
	_ scheduler.EngineFactsView = (*Pool)(nil)
)

// EngineFacts is scheduler.EngineFactsView: what the active agent of node
// id advertises and reports, for profile scripts. False when the node has
// no registered, live agent.
func (p *Pool) EngineFacts(id core.NodeID) (scheduler.EngineNodeFacts, bool) {
	p.mu.Lock()
	defer supervise.Unlocked("pool", p.unlock)
	a := p.agents[string(id)]
	if a == nil || a.left || a.lost {
		return scheduler.EngineNodeFacts{}, false
	}
	f := scheduler.EngineNodeFacts{Name: a.reg.Name, Platform: a.platform, Capabilities: slices.Clone(a.reg.Capabilities),
		AwaitingFirstReport: a.hb == nil}
	if a.hb != nil {
		f.MemAvailableMiB = max(a.hb.MemAvailableMiB, 0)
		for _, d := range a.hb.Devices {
			f.Devices = append(f.Devices, script.Device{Kind: d.Backend, Name: d.Name, TotalMiB: d.TotalMiB, FreeMiB: d.FreeMiB})
		}
		for _, s := range a.hb.EngineSets {
			f.EngineSets = append(f.EngineSets, script.EngineRef{Engine: s.Engine, Build: s.Build})
		}
	}
	return f, true
}

// canGenericLocked says whether node id's agent takes a generic launch of
// runtime rt.
func (p *Pool) canGenericLocked(id core.NodeID, rt string) (bool, string) {
	a := p.agents[string(id)]
	switch {
	case a == nil || a.left:
		return false, "its agent is not registered"
	case a.lost:
		return false, "its agent is lost"
	case !slices.Contains(a.reg.Capabilities, agentproto.CapGenericLaunch):
		return false, fmt.Sprintf("its agent (release %s) does not advertise %s", a.reg.AgentRelease, agentproto.CapGenericLaunch)
	case rt == agentproto.RuntimeContainer && !slices.Contains(a.reg.Capabilities, agentproto.CapContainerLaunch):
		return false, fmt.Sprintf("its agent does not advertise %s", agentproto.CapContainerLaunch)
	}
	return true, ""
}

// StartGeneric is scheduler.GenericLauncher: it sends the generic launch and
// returns its child once the agent accepted it. A refusal is an error that
// carries the agent's reason and message.
func (p *Pool) StartGeneric(ctx context.Context, spec scheduler.GenericLaunchSpec) (instance.Child, error) {
	l, addrIP, err := p.holdGeneric(spec)
	if err != nil {
		return nil, err
	}
	g := spec.Spec
	req := agentproto.LaunchRequest{LaunchID: l.id, Role: agentproto.RoleEngine, Release: p.o.PotluckRelease,
		Label: spec.Label, LeaseTTLS: LeaseTTL.Seconds(), MinMemAvailableMiB: spec.MinMemAvailableMiB, Generic: &g}
	st, ref, err := p.postLaunch(ctx, l.base+agentproto.PathLaunch, req)
	switch {
	case ref != nil:
		p.forget(l, true)
		// Typed, as StartHost's: childStarted plans a reading_devices
		// refusal again instead of failing the load.
		return nil, &scheduler.LaunchRefused{Node: l.node, Reason: ref.Reason, Message: ref.Message,
			Text: fmt.Sprintf("the agent of %s refused the launch of %s/%s: %s: %s", l.name, g.Engine, g.Build, ref.Reason, ref.Message)}
	case err != nil:
		p.forget(l, false)
		var ue *url.Error
		if errors.As(err, &ue) && ctx.Err() == nil {
			p.agentUnreachable(l.node, err)
		}
		return nil, fmt.Errorf("%s: launch of %s/%s on %s: %v", ReasonAgentUnreachable, g.Engine, g.Build, l.name, err)
	}
	port := st.Port
	if port <= 0 {
		port = g.Port
	}
	func() {
		l.mu.Lock()
		defer supervise.Unlocked("pool", l.mu.Unlock)
		l.st, l.have = st, true
	}()
	h := &hostRun{p: p, l: l}
	// The port may only be known once the process is up; the agent reports
	// it in the launch state, which the first polls read.
	if port <= 0 {
		return nil, p.abandonGeneric(h, fmt.Errorf("the agent of %s accepted the launch of %s/%s but named no port", l.name, g.Engine, g.Build))
	}
	var lines engine.LoadLog // the plan's log filter, when it has log_match
	if spec.LogFilter != nil {
		lines = filterFeed{spec.LogFilter}
	}
	ch := instance.NewRemoteChild(net.JoinHostPort(addrIP, strconv.Itoa(port)), st.Command, g.APIKey, h.stop, nil, lines)
	ch.HealthPath = g.HealthPath
	ch.HealthWithKey = true // the engine got g.APIKey; its health path may need it
	h.ch = ch
	l.feed = ch.Feed
	p.log.Info("generic launch sent", "profile", spec.Profile, "node", l.node, "launch", l.id, "engine", g.Engine, "build", g.Build,
		"runtime", g.Runtime, "addr", ch.Addr())
	h.supervise()
	return ch, nil
}

// filterFeed feeds a launch's log lines to a script plan's log filter; it
// reports no load figures (the pool knows no engine).
type filterFeed struct{ f *measure.Filter }

func (l filterFeed) Feed(line string)         { l.f.Feed(line) }
func (filterFeed) Snapshot() engine.LoadStats { return engine.LoadStats{} }

// abandonGeneric stops a launch the pool cannot use and returns err.
func (p *Pool) abandonGeneric(h *hostRun, err error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if derr := p.deleteLaunch(ctx, h.l.base+agentproto.PathLaunch, h.l.id, true); derr != nil {
		p.log.Warn("stopping an unusable generic launch failed; its lease ends it", "launch", h.l.id, "err", derr)
	}
	p.forget(h.l, false)
	return err
}

// holdGeneric checks that the node takes the launch and holds a new launch
// for it.
func (p *Pool) holdGeneric(spec scheduler.GenericLaunchSpec) (*launch, string, error) {
	p.mu.Lock()
	defer supervise.Unlocked("pool", p.unlock)
	if ok, why := p.canGenericLocked(spec.Node, spec.Spec.Runtime); !ok {
		return nil, "", fmt.Errorf("%s: node %s cannot run %s/%s: %s", scheduler.ReasonNotCapable, spec.Node, spec.Spec.Engine, spec.Spec.Build, why)
	}
	a := p.agents[string(spec.Node)]
	p.seq++
	l := &launch{p: p, iid: spec.IID, node: spec.Node, name: a.reg.Name, profile: spec.Profile, key: spec.InstanceKey, mask: spec.MaskKeys,
		id:      fmt.Sprintf("ln-%d-%d-%d", p.o.Clock().UnixMilli(), spec.IID, p.seq),
		base:    p.agentBase(a),
		changed: make(chan struct{}, 1), done: make(chan struct{})}
	p.launches[l.id] = l
	p.publishLogSnapLocked()
	return l, a.reg.Addr, nil
}
