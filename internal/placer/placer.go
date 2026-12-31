package placer

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/estimate"
)

// ForcedNode is one force_nodes entry. Name is as written in config; ID is
// what the caller resolved it to under design section 6 (an id, or the
// hostname of exactly one online member), or empty when it resolves to
// nothing. The placer matches on ID only and reports Name when missing.
type ForcedNode struct {
	Name string
	ID   core.NodeID
}

// Request is everything about the profile and policy the placer needs.
type Request struct {
	NeedMiB    int   // what the load takes on all its nodes together
	AllowTiers []int // permitted tier priorities; empty means all
	// Force is force_nodes in device order. When non-empty the placement
	// is exactly these nodes, with no fit check and no max_pool limit.
	Force       []ForcedNode
	MaxPool     int // the most nodes of a placement, at least 1 (not checked when forced)
	MinShareMiB int // defaults.min_share_mib

	// The memory reservation rule; all zero keeps the rules above exactly.
	//
	// PerNodeReserveMiB is the fill reserve: memory every node of the
	// placement keeps for the growth while the context fills. Each budget
	// counts this much less in the sum rule, and a shared-memory node's
	// share check adds it.
	PerNodeReserveMiB int
	// MarginMiB, when above 0, holds each shared-memory node to its own
	// budget: its share (need x its budget over the sum) + reserve + margin
	// must fit, for a placement of any size.
	MarginMiB int

	// ByCount, when set, is the need of a placement of n nodes at index n
	// (a measured need depends on the device count: each device holds its
	// own compute buffer). An entry whose NeedMiB is above 0 replaces NeedMiB
	// and MarginMiB for a set of that many nodes (For).
	ByCount []CountNeed

	// EqualMiB, when above 0, makes the choice among nodes that fit stable
	// (stable.go): nodes whose steady figures are closer than this are
	// equal, ordered warm first, then by name; a plan's split of two or more
	// nodes is by the class figure when every node holds its share that way.
	// 0 keeps today's order (budget, then ID) and split (by live budget).
	// Never used for a forced placement.
	EqualMiB int

	// MinNodes, when above 1, leaves out placements of fewer nodes (not
	// checked when forced). The scheduler sets it to ask again for a larger
	// set when its memory reservation gate refuses a smaller one.
	MinNodes int

	// MaxNodes is the profile's max_nodes: when above 0, the most nodes a
	// placement may have, every node counted (a node that hosts the
	// llama-server and every RPC worker). The placer never returns a larger
	// set: the pool sizes it tries stop at min(MaxPool, MaxNodes), and
	// CheckCapacity counts only that many nodes. A forced request listing
	// more nodes is invalid. 0: no cap of its own (max_pool alone).
	MaxNodes int
}

// Limit is the most nodes a placement of req may have: max_pool, or the
// profile's max_nodes when that is lower.
func (req Request) Limit() int {
	if req.MaxNodes > 0 && req.MaxNodes < req.MaxPool {
		return req.MaxNodes
	}
	return req.MaxPool
}

// capped is the max_nodes a refusal names: the profile's cap when it is what
// limits the pool (below max_pool), else 0.
func (req Request) capped() int {
	if req.MaxNodes > 0 && req.MaxNodes < req.MaxPool {
		return req.MaxNodes
	}
	return 0
}

// CountNeed is the need and margin of a placement of one node count.
type CountNeed struct {
	NeedMiB   int
	MarginMiB int
}

// For is req for a set of n nodes: its ByCount entry in place of the need and
// margin, when there is one.
func (req Request) For(n int) Request {
	if n > 0 && n < len(req.ByCount) && req.ByCount[n].NeedMiB > 0 {
		c := req.ByCount[n]
		req.NeedMiB, req.MarginMiB = c.NeedMiB, c.MarginMiB
	}
	return req
}

// Candidate is one node offered to the placer.
//
// The caller passes only nodes that are, per design 7.1: the local node or
// online in a view no older than stale_after; remote with a known address;
// matched to a tier (Priority is that tier's priority); not quarantined;
// and, for Place, free (not held, not claimed by any entry, not settling)
// or, for Plan, either free or held by an Evictable. The placer itself
// applies the two remaining eligibility rules: the profile's allow_tiers
// and budget ≥ min_share (on the budget given). A candidate failing either
// is silently not usable.
type Candidate struct {
	ID        core.NodeID
	Addr      string // rpc ip:port; empty for the local node
	Local     bool
	Priority  int // matched tier's priority; lower is preferred
	BudgetMiB int // live budget (free node) or plan budget (held node), design 7.1
	// Shared marks a shared-memory node (a PS5): a load that overfills it
	// takes the whole machine down, so a split placement is checked on this
	// node's own budget, with the margin.
	Shared bool

	// The stable order (Request.EqualMiB above 0; see stable.go). Name is
	// the node's name ("" orders by ID); Warm says the node's page cache
	// likely holds this profile's model file (the last load that became
	// ready there used it); SteadyMiB is the node's budget with idle noise
	// filtered out by the caller (0: BudgetMiB). Fit is always checked on
	// BudgetMiB.
	Name      string
	Warm      bool
	SteadyMiB int

	rep int // the steady figure of the node's class (stable.go); 0 when not used
}

// FromNode builds a Candidate from a node view entry and the budget the
// caller computed for it (n.LiveBudgetMiB() for a free node, the plan
// budget for a held one).
func FromNode(n core.Node, budgetMiB int) Candidate {
	return Candidate{ID: n.ID, Addr: n.Addr, Local: n.Local, Priority: n.Priority, BudgetMiB: budgetMiB, Shared: n.SharedMemory}
}

// Evictable is an instance the caller has found evictable for the entry
// (design 8.3: ready, past its hold, and idle or the entry has waited
// drain_after), with every node it holds at plan budget.
type Evictable struct {
	Instance     string
	Nodes        []Candidate // plan budgets
	Busy         bool        // in_flight > 0
	LoadDuration time.Duration
	IdleFor      time.Duration // now − last_used; 0 when busy
}

// PlanResult is a placement over free and evictable nodes.
type PlanResult struct {
	// Placement's nodes are the entry's claim.
	Placement core.Placement
	// Victims are the instances holding at least one placed node, sorted.
	// Using one node of an instance makes the whole instance a victim;
	// its other nodes are not claimed.
	Victims []string
}

// Place implements design 7.3 over free nodes at live budgets: 8.3 step 1,
// and step 4 when given exactly the claimed nodes (the placement may use a
// subset; the caller releases the rest).
//
// Forced (req.Force non-empty): exactly the forced nodes in config order,
// no fit check; ForcedUnavailable names any not usable.
//
// Otherwise, for each distinct priority t ascending, over the usable nodes
// with priority ≤ t:
//
//  1. single nodes that fit: best (lowest) priority, then smallest budget,
//     then ID;
//  2. else for k = 2..max_pool (or the profile's max_nodes when lower), the
//     first k for which some k-node pool fits:
//     best worst-tier (lowest maximum priority), then largest total
//     budget, then the lexicographically smallest list of sorted IDs;
//  3. else the next t.
//
// No level fits: NoFit. Results do not depend on input order.
//
// Device order of the returned nodes: better tier first, then larger
// budget, then ID. Each PlacedNode carries its budget for the split.
//
// Complexity: n usable nodes, L levels. Singles O(n) per level. The pool
// size and level are found with top-k sums (O(L·n log n)); the best pool
// of that size is then found by enumerating k-subsets in budget order with
// a bound that prunes branches which cannot reach the need, at most
// C(n, max_pool) subsets (12 870 for n = 16, max_pool = 8), done once.
func Place(req Request, free []Candidate) (core.Placement, error) {
	return PlaceContext(context.Background(), req, free)
}

// PlaceContext is Place with a search that ends when ctx does (the pool
// search is C(n, k)): it then returns an error wrapping ctx's.
func PlaceContext(ctx context.Context, req Request, free []Candidate) (core.Placement, error) {
	nodes, err := prepare(req, free, nil)
	if err != nil {
		return core.Placement{}, err
	}
	chosen, err := choose(ctx, req, nodes, nil)
	if err != nil {
		return core.Placement{}, err
	}
	return toPlacement(req, chosen), nil
}

// Plan implements design 8.3 step 2: Place's rules over the free nodes
// (live budgets) together with every node of every evictable instance
// (plan budgets).
//
// "The placer's tier rules pick the nodes; ties go to the plan with the
// fewest victims, then idle victims over busy, then the shortest
// load_duration, then the longest idle" is read as this total order on
// candidate node sets at the level and size Place would use:
//
//	single: priority ↑, victims, budget ↑, ID ↑
//	pool:   worst priority ↑, victims, total budget ↓, sorted IDs ↑
//
// where "victims" compares, in turn: number of victim instances ↑, number
// of busy victims ↑ (idle over busy), Σ load_duration of victims ↑
// (shortest first), Σ idle time of victims ↓ (longest first). The tier rules (level, single
// before pool, pool size, tier) come first; the victim criteria come
// before the budget preferences, so a plan never evicts more than the
// tier rules require just to gain budget. With no evictables Plan picks
// exactly what Place picks.
//
// Forced: exactly the forced nodes; victims are their holders.
func Plan(req Request, free []Candidate, evictable []Evictable) (PlanResult, error) {
	return PlanContext(context.Background(), req, free, evictable)
}

// PlanContext is Plan with a search that ends when ctx does, as
// PlaceContext.
func PlanContext(ctx context.Context, req Request, free []Candidate, evictable []Evictable) (PlanResult, error) {
	nodes, err := prepare(req, free, evictable)
	if err != nil {
		return PlanResult{}, err
	}
	chosen, err := choose(ctx, req, nodes, evictable)
	if err != nil {
		return PlanResult{}, err
	}
	var victims []string
	for _, c := range chosen {
		if c.owner >= 0 && !slices.Contains(victims, evictable[c.owner].Instance) {
			victims = append(victims, evictable[c.owner].Instance)
		}
	}
	sort.Strings(victims)
	return PlanResult{Placement: toPlacement(req, chosen), Victims: victims}, nil
}

// CheckCapacity implements the fail-fast check of design 7.2: does the
// need fit the plan budgets of all eligible nodes together, using the best
// max_pool of them? eligible is every node meeting 7.1's eligibility
// except allow_tiers and min_share (applied here), held or not, at plan
// budget. It returns nil when the need fits, else a *NoPlacement with
// Reason ExceedsCapacity and the need, required and capacity figures.
// A forced request always passes (forced placement has no fit check).
func CheckCapacity(req Request, eligible []Candidate) error {
	if err := validateRequest(req); err != nil {
		return err
	}
	if len(req.Force) > 0 {
		return nil
	}
	nodes, err := prepare(req, eligible, nil)
	if err != nil {
		return err
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].BudgetMiB != nodes[j].BudgetMiB {
			return nodes[i].BudgetMiB > nodes[j].BudgetMiB
		}
		return nodes[i].ID < nodes[j].ID
	})
	if len(nodes) > req.Limit() {
		nodes = nodes[:req.Limit()] // max_pool, or the profile's max_nodes when lower
	}
	// A set of the largest k budgets is the best k-node pool (the fit rules
	// are monotone in budgets), so the need can fit some placement exactly
	// when one of these prefixes fits.
	top := make([]Candidate, len(nodes))
	for i, c := range nodes {
		top[i] = c.Candidate
	}
	for k := 1; k <= len(top); k++ {
		if fitsSet(req, top[:k]) {
			return nil
		}
	}
	req = req.For(len(top))
	capacity := 0
	for _, c := range top {
		capacity += max(c.BudgetMiB, 0)
	}
	required := req.NeedMiB + len(top)*req.PerNodeReserveMiB // the fill reserve on every node
	for _, c := range top {
		if c.Shared { // the margin on every shared node, as fitsSet applies it (review N4)
			required += max(req.MarginMiB, 0)
		}
	}
	return &NoPlacement{Reason: ExceedsCapacity, NeedMiB: req.NeedMiB, RequiredMiB: required, CapacityMiB: capacity, MaxNodes: req.capped()}
}

// FitsNodes reports whether the nodes together hold the need (design 7.5:
// re-check on exactly the pre-flighted nodes), and each shared-memory node its
// own share with the margin. A forced request always fits.
func FitsNodes(req Request, nodes []Candidate) bool {
	if len(req.Force) > 0 {
		return true
	}
	return fitsSet(req, nodes)
}

// ---- internals ----

type cand struct {
	Candidate
	owner int // index into evictables; -1 when free
}

// fits is the sum rule: the budgets, each less the fill reserve, reach the
// need.
func fits(req Request, budgets []int) bool {
	req = req.For(len(budgets))
	if req.PerNodeReserveMiB > 0 {
		less := make([]int, len(budgets))
		for i, b := range budgets {
			less[i] = b - req.PerNodeReserveMiB
		}
		budgets = less
	}
	return estimate.FitsMeasured(budgets, req.NeedMiB)
}

// fitsSet is the fit rule for a chosen set: the summed budgets reach the
// need, and with a margin every shared-memory node holds its own share.
func fitsSet(req Request, set []Candidate) bool {
	req = req.For(len(set))
	budgets := make([]int, len(set))
	for i, c := range set {
		budgets[i] = c.BudgetMiB
	}
	return fits(req, budgets) && (req.MarginMiB <= 0 || sharesFit(req, set, false))
}

// sharesFit holds each node to its share of the need, need x weight over the
// sum of the weights, with the fill reserve and, on a shared-memory node, the
// margin. With steady false the share follows the live budgets (the split a
// launch uses) and only shared-memory nodes are checked; with steady true it
// follows the class figures (stable.go) and every node is checked, since that
// split is not proportional to the budgets it is held to.
func sharesFit(req Request, set []Candidate, steady bool) bool {
	weight := func(c Candidate) int64 {
		if steady {
			return int64(max(c.rep, 1))
		}
		return int64(max(c.BudgetMiB, 1))
	}
	var sum int64
	for _, c := range set {
		sum += weight(c)
	}
	for _, c := range set {
		if !c.Shared && !steady {
			continue
		}
		share := (int64(req.NeedMiB)*weight(c) + sum - 1) / sum
		if c.Shared {
			share += int64(max(req.MarginMiB, 0))
		}
		if share+int64(req.PerNodeReserveMiB) > int64(c.BudgetMiB) {
			return false
		}
	}
	return true
}

func invalid(format string, a ...any) error {
	return &NoPlacement{Reason: InvalidInput, Detail: fmt.Sprintf(format, a...)}
}

func validateRequest(req Request) error {
	if req.NeedMiB < 0 {
		return invalid("negative need %d", req.NeedMiB)
	}
	if len(req.Force) == 0 && req.MaxPool < 1 {
		return invalid("max_pool %d below 1", req.MaxPool)
	}
	if req.MaxNodes < 0 {
		return invalid("max_nodes %d below 0", req.MaxNodes)
	}
	if req.MaxNodes > 0 && len(req.Force) > req.MaxNodes {
		return invalid("force_nodes lists %d nodes, above the profile's max_nodes %d", len(req.Force), req.MaxNodes)
	}
	seen := map[core.NodeID]bool{}
	for _, f := range req.Force {
		if f.ID == "" {
			continue
		}
		if seen[f.ID] {
			return invalid("forced node %s listed twice", f.ID)
		}
		seen[f.ID] = true
	}
	return nil
}

// prepare validates, merges free and evictable nodes, drops nodes failing
// allow_tiers or min_share, and sorts by ID.
func prepare(req Request, free []Candidate, ev []Evictable) ([]cand, error) {
	if err := validateRequest(req); err != nil {
		return nil, err
	}
	all := make([]cand, 0, len(free))
	for _, c := range free {
		all = append(all, cand{c, -1})
	}
	instances := map[string]bool{}
	for i, e := range ev {
		if e.Instance == "" {
			return nil, invalid("evictable instance with empty name")
		}
		if instances[e.Instance] {
			return nil, invalid("evictable instance %s listed twice", e.Instance)
		}
		instances[e.Instance] = true
		for _, c := range e.Nodes {
			all = append(all, cand{c, i})
		}
	}
	seen := map[core.NodeID]bool{}
	out := all[:0:0]
	for _, c := range all {
		if c.ID == "" {
			return nil, invalid("candidate with empty id")
		}
		if seen[c.ID] {
			return nil, invalid("node %s offered twice", c.ID)
		}
		seen[c.ID] = true
		if len(req.AllowTiers) > 0 && !slices.Contains(req.AllowTiers, c.Priority) {
			continue
		}
		if c.BudgetMiB < req.MinShareMiB {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	setClasses(req, out) // stable.go
	return out, nil
}

func choose(ctx context.Context, req Request, nodes []cand, ev []Evictable) ([]cand, error) {
	if len(req.Force) > 0 {
		return chooseForced(req, nodes)
	}
	var levels []int
	for _, c := range nodes {
		if !slices.Contains(levels, c.Priority) {
			levels = append(levels, c.Priority)
		}
	}
	sort.Ints(levels)
	s := searcher{req: req, ev: ev, ctx: ctx, stop: new(searchStop)}
	for _, t := range levels {
		var level []cand
		for _, c := range nodes {
			if c.Priority <= t {
				level = append(level, c)
			}
		}
		if req.MinNodes <= 1 {
			if best := s.bestSingle(level); best != nil {
				return best, nil
			}
		}
		for k := max(2, req.MinNodes); k <= req.Limit() && k <= len(level); k++ {
			best := s.bestPool(level, k)
			if s.stop.err != nil {
				return nil, fmt.Errorf("placer: the search was stopped at %d of %d nodes: %w", k, len(level), s.stop.err)
			}
			if best != nil {
				return best, nil
			}
		}
	}
	return nil, &NoPlacement{Reason: NoFit, NeedMiB: req.NeedMiB, RequiredMiB: req.NeedMiB, MaxNodes: req.capped()}
}

func chooseForced(req Request, nodes []cand) ([]cand, error) {
	byID := map[core.NodeID]cand{}
	for _, c := range nodes {
		byID[c.ID] = c
	}
	var out []cand
	var missing []string
	for _, f := range req.Force {
		c, ok := byID[f.ID]
		if f.ID == "" || !ok {
			missing = append(missing, f.Name)
			continue
		}
		out = append(out, c)
	}
	if len(missing) > 0 {
		return nil, &NoPlacement{Reason: ForcedUnavailable, Missing: missing, NeedMiB: req.NeedMiB, RequiredMiB: req.NeedMiB}
	}
	return out, nil
}

// toPlacement orders non-forced nodes for --device: better tier first,
// then larger budget, then ID. Forced nodes keep config order.
func toPlacement(req Request, chosen []cand) core.Placement {
	nodes := slices.Clone(chosen)
	if stableOn(req) {
		return stablePlacement(req, nodes)
	}
	if len(req.Force) == 0 {
		sort.Slice(nodes, func(i, j int) bool {
			a, b := nodes[i], nodes[j]
			if a.Priority != b.Priority {
				return a.Priority < b.Priority
			}
			if a.BudgetMiB != b.BudgetMiB {
				return a.BudgetMiB > b.BudgetMiB
			}
			return a.ID < b.ID
		})
	}
	p := core.Placement{Nodes: make([]core.PlacedNode, len(nodes))}
	for i, c := range nodes {
		p.Nodes[i] = core.PlacedNode{ID: c.ID, Addr: c.Addr, Local: c.Local, BudgetMiB: c.BudgetMiB}
	}
	return p
}

// victimKey is the victim part of the plan order (see Plan).
type victimKey struct {
	count, busy int
	load, idle  time.Duration
}

// compare returns <0 when a is the better plan.
func (a victimKey) compare(b victimKey) int {
	switch {
	case a.count != b.count:
		return a.count - b.count
	case a.busy != b.busy:
		return a.busy - b.busy
	case a.load != b.load:
		return cmpDur(a.load, b.load)
	case a.idle != b.idle:
		return cmpDur(b.idle, a.idle)
	}
	return 0
}

func cmpDur(a, b time.Duration) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

type searcher struct {
	req Request
	ev  []Evictable
	// ctx ends the pool search (stop.err is then ctx's error); nil: never.
	ctx  context.Context
	stop *searchStop
}

// searchStop counts the pool search's steps, so ctx is asked only every
// stopEvery of them, and holds why the search stopped.
type searchStop struct {
	steps int
	err   error
}

const stopEvery = 1024

// stopped reports whether the search must end now.
func (s searcher) stopped() bool {
	if s.stop == nil || s.ctx == nil {
		return false
	}
	if s.stop.err != nil {
		return true
	}
	if s.stop.steps++; s.stop.steps%stopEvery == 0 {
		s.stop.err = s.ctx.Err()
	}
	return s.stop.err != nil
}

func (s searcher) victims(set []cand) victimKey {
	var k victimKey
	var seen []int
	for _, c := range set {
		if c.owner < 0 || slices.Contains(seen, c.owner) {
			continue
		}
		seen = append(seen, c.owner)
		e := s.ev[c.owner]
		k.count++
		if e.Busy {
			k.busy++
		}
		k.load += e.LoadDuration
		k.idle += e.IdleFor
	}
	return k
}

// bestSingle: priority ↑, victims, budget ↑, ID ↑ among single nodes that fit.
func (s searcher) bestSingle(level []cand) []cand {
	var best *cand
	var bestV victimKey
	for i := range level {
		c := &level[i]
		if !fitsSet(s.req, []Candidate{c.Candidate}) {
			continue
		}
		v := s.victims([]cand{*c})
		if best == nil || singleLess(*c, v, *best, bestV) {
			best, bestV = c, v
		}
	}
	if best == nil {
		return nil
	}
	return []cand{*best}
}

func singleLess(a cand, av victimKey, b cand, bv victimKey) bool {
	if a.Priority != b.Priority {
		return a.Priority < b.Priority
	}
	if c := av.compare(bv); c != 0 {
		return c < 0
	}
	if a.rep > 0 && b.rep > 0 { // stable.go: equal classes by warm, then name
		if a.rep != b.rep {
			return a.rep < b.rep
		}
		return stableLess(a.Candidate, b.Candidate)
	}
	if a.BudgetMiB != b.BudgetMiB {
		return a.BudgetMiB < b.BudgetMiB
	}
	return a.ID < b.ID
}

// poolKey is a pool's position in the order: worst priority ↑, victims,
// total budget ↓, sorted IDs ↑.
type poolKey struct {
	worst   int
	victims victimKey
	total   int
	ids     []core.NodeID // sorted
	// stable.go (EqualMiB): total is the class figures' sum; then more warm
	// nodes first; then the sorted names.
	stable bool
	warm   int
	names  []string
}

func (s searcher) poolKey(set []cand) poolKey {
	k := poolKey{victims: s.victims(set), stable: len(set) > 0 && set[0].rep > 0}
	for _, c := range set {
		k.worst = max(k.worst, c.Priority)
		if k.stable {
			k.total += c.rep
			k.names = append(k.names, nameOf(c.Candidate))
			if c.Warm {
				k.warm++
			}
		} else {
			k.total += c.BudgetMiB
		}
		k.ids = append(k.ids, c.ID)
	}
	slices.Sort(k.ids)
	slices.Sort(k.names)
	return k
}

func poolLess(a, b poolKey) bool {
	if a.worst != b.worst {
		return a.worst < b.worst
	}
	if c := a.victims.compare(b.victims); c != 0 {
		return c < 0
	}
	if a.total != b.total {
		return a.total > b.total
	}
	if a.stable && b.stable {
		if a.warm != b.warm {
			return a.warm > b.warm
		}
		if c := slices.Compare(a.names, b.names); c != 0 {
			return c < 0
		}
	}
	return slices.Compare(a.ids, b.ids) < 0
}

// bestPool returns the best k-node pool of level that fits, or nil. It
// first rejects k when even the k largest budgets do not fit (fit is
// monotone in every budget, so then no k-pool fits), then enumerates
// k-subsets in descending budget order, pruning a branch when its chosen
// budgets plus the largest remaining ones cannot fit.
func (s searcher) bestPool(level []cand, k int) []cand {
	byBudget := slices.Clone(level)
	sort.Slice(byBudget, func(i, j int) bool {
		if byBudget[i].BudgetMiB != byBudget[j].BudgetMiB {
			return byBudget[i].BudgetMiB > byBudget[j].BudgetMiB
		}
		return byBudget[i].ID < byBudget[j].ID
	})
	top := make([]int, k)
	for i := range top {
		top[i] = byBudget[i].BudgetMiB
	}
	if !fits(s.req, top) {
		return nil
	}
	var best []cand
	var bestKey poolKey
	chosen := make([]cand, 0, k)
	budgets := make([]int, 0, k)
	var walk func(start int)
	walk = func(start int) {
		if s.stopped() {
			return
		}
		if len(chosen) == k {
			if !fitsSet(s.req, candidatesOf(chosen)) {
				return
			}
			key := s.poolKey(chosen)
			if best == nil || poolLess(key, bestKey) {
				best, bestKey = slices.Clone(chosen), key
			}
			return
		}
		need := k - len(chosen)
		for i := start; i+need <= len(byBudget); i++ {
			// Bound: the best this branch can do is byBudget[i : i+need].
			bound := append(slices.Clone(budgets), budgetsOf(byBudget[i:i+need])...)
			if !fits(s.req, bound) {
				return // later i only have smaller budgets
			}
			chosen = append(chosen, byBudget[i])
			budgets = append(budgets, byBudget[i].BudgetMiB)
			walk(i + 1)
			chosen = chosen[:len(chosen)-1]
			budgets = budgets[:len(budgets)-1]
		}
	}
	walk(0)
	return best
}

func candidatesOf(cs []cand) []Candidate {
	out := make([]Candidate, len(cs))
	for i, c := range cs {
		out[i] = c.Candidate
	}
	return out
}

func budgetsOf(cs []cand) []int {
	out := make([]int, len(cs))
	for i, c := range cs {
		out[i] = c.BudgetMiB
	}
	return out
}
