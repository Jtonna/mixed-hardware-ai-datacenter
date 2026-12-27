package pool

import (
	"cmp"
	"fmt"
	"sort"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// EngineSetHolders names the nodes that hold, or may hold, the engine set
// engine/build, for the engine store's removal (DELETE
// /api/engines/{engine}/{build}): a build a node holds is not removed. It
// fails closed, so a node whose holdings are not known counts:
//
//   - an agent in the pool whose last heartbeat lists the set (engine_sets,
//     agent contract 6.17), live or lost: a lost node is offline, and its
//     last report is the last word on what it holds;
//   - an agent that has registered but sent no heartbeat yet (seconds after
//     its registration): what it holds is not known;
//   - a machine of the previous run (KnownFrom) that has not registered
//     since this start: what it holds is not known.
//
// Not counted: a node that left the pool (its agent deregistered, at its
// uninstall) and a node the owner removed (DELETE /api/nodes/{id}), which is
// the way to release a build held by a machine that is gone for good.
// Sorted.
func (p *Pool) EngineSetHolders(engine, build string) []string {
	p.mu.Lock()
	defer supervise.Unlocked("pool", p.unlock)
	var out []string
	for id, a := range p.agents {
		if a.left {
			continue
		}
		name := cmp.Or(a.reg.Name, id)
		if a.hb == nil {
			out = append(out, fmt.Sprintf("node %s (registered, no report yet: what it holds is not known)", name))
			continue
		}
		for _, s := range a.hb.EngineSets {
			if s.Engine != engine || s.Build != build {
				continue
			}
			if a.lost {
				out = append(out, fmt.Sprintf("node %s (offline since %s; its last report lists the set)", name, a.lastSeen.UTC().Format(time.RFC3339)))
			} else {
				out = append(out, fmt.Sprintf("node %s (holds the set)", name))
			}
			break
		}
	}
	for id, k := range p.known {
		if _, ok := p.agents[id]; ok || p.admin[id].Removed {
			continue
		}
		out = append(out, fmt.Sprintf("node %s (not back since the restart: what it holds is not known)", cmp.Or(k.Name, id)))
	}
	sort.Strings(out)
	return out
}
