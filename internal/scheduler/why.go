package scheduler

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
)

// say words a message for the membership: messages are written once, in the
// fleet wording, and with agents the fleet phrases become pool phrases
// (config.PoolText). Reason codes never go through it.
func (c *schedCore) say(text string) string { return config.PoolText(c.agents, text) }

// nodeLabel is the name shown for a node in reasons: its hostname, else its id.
func nodeLabel(id core.NodeID, n core.Node) string {
	if n.Hostname != "" {
		return n.Hostname
	}
	return string(id)
}

// waitWhy says why a profile with no instance cannot be placed now. It is
// pure (it changes nothing) and feeds /api/plan, /api/status and the
// queue_timeout 503. The Reason is the 503's reason; the text is for people
// and carries the placer's typed reason through, or a more specific cause
// the placer cannot see because the scheduler filtered the node out first:
// quarantined nodes, a node without a known address.
func (c *schedCore) waitWhy(p *core.Profile) (Reason, string) {
	if e := c.gateRefusal(p); e != nil && c.insts[p.Name] == nil { // loadgate.go: no new load can start; an instance still there gives its own reason
		return e.Reason, e.Message
	}
	req := c.request(p)
	_, perr := placer.Place(req, c.freeCandidates(p, false))
	if perr == nil {
		return ReasonClusterBusy, "a placement is available; the next queue pass starts it"
	}
	reason, text := ReasonClusterBusy, perr.Error()
	var np *placer.NoPlacement
	if errors.As(perr, &np) && np.Reason == placer.NoFit {
		if t, ok := c.unpausingWhy(p, req); ok {
			reason, text = ReasonClusterBusy, t
		} else if r, t, ok := c.filteredWhy(p, req); ok {
			reason, text = r, t
		}
	}
	if !c.fresh && !localOnly(p) {
		return ReasonFleetStale, string(ReasonFleetStale) + "; " + text
	}
	return reason, text
}

// unpausePendingText is said of a node unpaused whose agent has not been
// told yet: the pool tells it with the next heartbeat answer (every 2 s,
// pool.HeartbeatEvery; agent contract 7.2), and the node takes load then.
const unpausePendingText = "unpause pending: it was unpaused and its agent is told with its next heartbeat, so the load starts within about 2 s"

// unpausingWhy answers NoFit when the profile would fit if the nodes that
// were unpaused, and whose agents have not been told yet, were free: it
// names them and says the load starts within about 2 s. Only such nodes are
// added; every other reason a node takes no load still counts.
func (c *schedCore) unpausingWhy(p *core.Profile, req placer.Request) (string, bool) {
	cands := c.freeCandidates(p, false)
	var names []string
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok || !n.Paused || !n.UnpausePending || !c.eligible(id) || c.agentHeld(id) || (localOnly(p) && !n.Local) || c.autoOff(p, n) {
			continue
		}
		if u := c.unplaced[id]; u != "" && u != UnplacedPaused {
			continue
		}
		if ns := c.nodes[id]; ns != nil && (ns.holder != "" || ns.claim != "" || ns.settle != setNone) {
			continue
		}
		cands = append(cands, placer.FromNode(n, c.liveBudget(id, n)))
		names = append(names, nodeLabel(id, n))
	}
	if len(names) == 0 {
		return "", false
	}
	if _, err := placer.Place(req, cands); err != nil {
		return "", false
	}
	word := "node"
	if len(names) > 1 {
		word = "nodes"
	}
	return fmt.Sprintf("%s %s: %s", word, strings.Join(names, ", "), unpausePendingText), true
}

// filteredWhy answers NoFit: would the need fit if quarantined or
// address-less nodes were usable? If so they are the cause.
func (c *schedCore) filteredWhy(p *core.Profile, req placer.Request) (Reason, string, bool) {
	var cands []placer.Candidate
	for _, id := range c.sortedNodeIDs() {
		n, ok := c.node(id)
		if !ok || (localOnly(p) && !n.Local) || !(n.Local || n.Online) {
			continue
		}
		if ns := c.nodes[id]; ns != nil && (ns.holder != "" || ns.claim != "" || ns.settle != setNone) {
			continue
		}
		cands = append(cands, c.candidate(id, n, c.liveBudget(id, n), true))
	}
	if _, err := placer.Place(req, cands); err != nil {
		return "", "", false
	}
	var parts []string
	var until time.Time
	var noAddr, excluded, noAuto []string
	for _, cd := range cands {
		n, _ := c.node(cd.ID)
		switch {
		case c.excluded(n):
			excluded = append(excluded, nodeLabel(cd.ID, n))
		case c.autoOff(p, n):
			noAuto = append(noAuto, nodeLabel(cd.ID, n))
		case c.quarantined(cd.ID):
			if u := c.nodes[cd.ID].quarUntil; u.After(until) {
				until = u
			}
		case !n.Local && n.Addr == "":
			noAddr = append(noAddr, nodeLabel(cd.ID, n))
		}
	}
	reason := ReasonClusterBusy
	if !until.IsZero() {
		parts = append(parts, fmt.Sprintf("nodes that would fit are quarantined until %s", until.Format("15:04:05")))
		reason = ReasonNodesQuarantined
	}
	slices.Sort(noAddr)
	for _, name := range noAddr {
		parts = append(parts, fmt.Sprintf("node %s has no known address", name))
		if reason == ReasonClusterBusy {
			reason = ReasonNodeNoAddress
		}
	}
	// An excluded node is named, but it does not set the reason: it is an
	// ordinary lack of room in the remaining pool, refused as such.
	slices.Sort(excluded)
	if len(excluded) > 0 {
		word := "nodes"
		if len(excluded) == 1 {
			word = "node"
		}
		parts = append(parts, fmt.Sprintf("%d %s excluded by config: %s", len(excluded), word, strings.Join(excluded, ", ")))
	}
	slices.Sort(noAuto)
	for _, name := range noAuto {
		parts = append(parts, fmt.Sprintf("node %s is in no_auto_nodes: only a load that names it uses it", name))
	}
	if len(parts) == 0 {
		return "", "", false
	}
	return reason, strings.Join(parts, "; "), true
}
