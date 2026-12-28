package scheduler

import (
	"context"
	"slices"
	"strings"
)

// Plan inputs: the figures a placement is computed from that no other
// read shows (GET /api/debug/plan-inputs). A recorded snapshot of the
// fleet needs them to replay a plan exactly: the tier settings each node
// was matched to, the budgets the placer reads, the held figure of the
// stable order, the file a node last loaded, and the base need of every
// profile the scheduler has sized. Engine-free, read-only, and bounded.

// Bounds of one answer: a fleet or a catalog larger than this is cut
// (Truncated says so), sorted by id and profile name first. Variables only
// so a test can lower them.
var (
	maxPlanInputNodes = 512
	maxPlanInputNeeds = 2048
)

// PlanInputsDoc is the answer of GET /api/debug/plan-inputs.
type PlanInputsDoc struct {
	Nodes []PlanInputNode `json:"nodes"`
	Needs []PlanInputNeed `json:"needs"`
	// PlacementToleranceMiB is the tolerance HeldMiB is held to (0: no
	// stable order, so there are no held figures).
	PlacementToleranceMiB int  `json:"placement_tolerance_mib"`
	Truncated             bool `json:"truncated"`
}

// PlanInputNode is one node of the view. It names the node as
// GET /api/status does (id and hostname) and carries no address.
type PlanInputNode struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	// The matched tier's settings (core.Node).
	HeadroomMiB  int     `json:"headroom_mib"`
	SharedMemory bool    `json:"shared_memory"`
	LinkMBs      float64 `json:"link_mbs"`
	SettleMS     int64   `json:"settle_ms"`
	// The placer's budgets: live (free figure less headroom and, on a
	// shared-memory node, its floor) and plan (best known empty figure
	// less headroom).
	LiveBudgetMiB int `json:"live_budget_mib"`
	PlanBudgetMiB int `json:"plan_budget_mib"`
	// HeldMiB is the stable order's held figure; null when there is none.
	HeldMiB *int `json:"held_mib"`
	// LastFile is the model file of the last load that became ready on
	// the node ("" when none is known): the warm tie-break.
	LastFile string `json:"last_file"`
	// Free: the placer may place on the node now (eligible, not held,
	// claimed, paused or settling).
	Free bool `json:"free"`
}

// PlanInputNeed is a profile's need as its provider gave it, before the
// estimate margin and before learned figures (only profiles the scheduler
// has sized since it started: a plan check sizes one).
type PlanInputNeed struct {
	Profile string `json:"profile"`
	// BaseMiB is the provider's figure; Measured whether it is a measured
	// figure (needs_mib or a projection) rather than an estimate.
	BaseMiB  int  `json:"base_mib"`
	Measured bool `json:"measured"`
	// DeviceMiB is an estimate's per-device cost; FileBytes the model's
	// size on disk.
	DeviceMiB int   `json:"device_mib"`
	FileBytes int64 `json:"file_bytes"`
}

// PlanInputs reads the plan inputs on the loop, as one consistent copy.
func (s *Scheduler) PlanInputs(ctx context.Context) (PlanInputsDoc, error) {
	return askRead(s, ctx, "plan-inputs", func(c *schedCore) PlanInputsDoc { return c.planInputs() })
}

func (c *schedCore) planInputs() PlanInputsDoc {
	doc := PlanInputsDoc{Nodes: []PlanInputNode{}, Needs: []PlanInputNeed{}, PlacementToleranceMiB: c.cfg.Defaults.PlacementToleranceMiB}
	for _, id := range c.sortedNodeIDs() { // the nodes GET /api/status lists
		n, ok := c.node(id)
		if !ok {
			continue
		}
		row := PlanInputNode{ID: string(id), Hostname: n.Hostname, HeadroomMiB: n.HeadroomMiB, SharedMemory: n.SharedMemory,
			LinkMBs: n.LinkMBs, SettleMS: n.Settle.Milliseconds(), LiveBudgetMiB: c.liveBudget(id, n), PlanBudgetMiB: c.planBudget(id, n),
			LastFile: c.lastFileOn(id), Free: c.isFree(id)}
		if h, ok := c.steady[id]; ok && c.cfg.Defaults.PlacementToleranceMiB > 0 {
			row.HeldMiB = &h
		}
		doc.Nodes = append(doc.Nodes, row)
	}
	for name, ni := range c.needs_ {
		doc.Needs = append(doc.Needs, PlanInputNeed{Profile: name, BaseMiB: ni.Need.MiB, Measured: ni.Need.Measured,
			DeviceMiB: ni.DeviceMiB, FileBytes: ni.FileBytes})
	}
	slices.SortFunc(doc.Needs, func(a, b PlanInputNeed) int { return strings.Compare(a.Profile, b.Profile) })
	if len(doc.Nodes) > maxPlanInputNodes {
		doc.Nodes, doc.Truncated = doc.Nodes[:maxPlanInputNodes], true
	}
	if len(doc.Needs) > maxPlanInputNeeds {
		doc.Needs, doc.Truncated = doc.Needs[:maxPlanInputNeeds], true
	}
	return doc
}
