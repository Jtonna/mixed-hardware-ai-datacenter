// Package llamacases holds the inputs the llama launch tests share: the
// reader of a profiles input, the synthetic placements every profile is run
// on and the changed cluster settings. The engine golden
// (internal/engine/enginegolden) and the script library's differential
// tests (examples/engines/llama) both use it, so their cases cannot drift
// apart.
package llamacases

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// ReadProfiles reads a profiles input: a configuration export (GET
// /api/config/export), the configuration view (GET /api/config), the
// profile list (GET /api/config/profiles) or one profile (GET
// /api/config/profiles/{id}). unknown names the fields this version does
// not know (config.ParseStoredDocument drops them).
func ReadProfiles(path string) (doc *config.Document, unknown []string, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if prof, ok := top["profile"]; ok {
		var id string
		if err := json.Unmarshal(top["id"], &id); err != nil || id == "" {
			return nil, nil, fmt.Errorf("%s: a single profile needs its id", path)
		}
		top = map[string]json.RawMessage{"profiles": json.RawMessage(fmt.Sprintf(`{%q:%s}`, id, prof))}
	}
	// the view lists every setting; only the ones set are the document's
	if set, ok := top["settings_set"]; ok {
		var keys []string
		var all map[string]json.RawMessage
		if json.Unmarshal(set, &keys) == nil && json.Unmarshal(top["settings"], &all) == nil {
			only := map[string]json.RawMessage{}
			for _, k := range keys {
				if v, ok := all[k]; ok {
					only[k] = v
				}
			}
			top["settings"], _ = json.Marshal(only)
		}
	}
	for _, k := range []string{"format", "revision", "exported_at", "updated_at", "configured", "error", "settings_set"} {
		delete(top, k)
	}
	b, _ = json.Marshal(top)
	return config.ParseStoredDocument(b)
}

// AltSettings changes every cluster setting the llama argument builders
// read, so a profile is also run with each of them the other way.
func AltSettings(d *config.Defaults) {
	d.HostDeviceFirst = !d.HostDeviceFirst
	d.HostNoMmap = !d.HostNoMmap
	d.CheckpointNearMinStep = flip(d.CheckpointNearMinStep, 64)
	d.CtxCheckpointsDevice = flip(d.CtxCheckpointsDevice, 1)
	d.CacheRAMMiB += 1000
	d.NodeHostCacheRAMMiB += 256
	d.CtxCheckpoints += 3
	d.ServerBin = "/opt/llama/bin/llama-server"
	d.LocalDevice = "Vulkan0"
	d.FitParamsBin = "/opt/llama/bin/llama-fit-params"
}

// flip is to when v is 0, else 0.
func flip(v, to int) int {
	if v == 0 {
		return to
	}
	return 0
}

// Placement is one named synthetic placement.
type Placement struct {
	Name      string
	Placement core.Placement
}

// Local is the scheduler's own machine as a placed node.
func Local(budget int) core.PlacedNode {
	return core.PlacedNode{ID: "local", Local: true, BudgetMiB: budget}
}

// Remote is node id at the documentation address 192.0.2.n (RFC 5737).
func Remote(id string, n, budget int) core.PlacedNode {
	return core.PlacedNode{ID: core.NodeID(id), Addr: fmt.Sprintf("192.0.2.%d:50052", n), BudgetMiB: budget}
}

// Steady is pn with a steady split size.
func Steady(pn core.PlacedNode, split int) core.PlacedNode {
	pn.SplitMiB = split
	return pn
}

// Placements are the synthetic placements every profile is run on: the
// local node, remote nodes, explicit, steady and budget splits, a host on a
// node, and the broken shapes the builders refuse.
func Placements() []Placement {
	local, remote, steady := Local, Remote, Steady
	return []Placement{
		{"1-local", core.Placement{Nodes: []core.PlacedNode{local(8000)}}},
		{"1-remote", core.Placement{Nodes: []core.PlacedNode{remote("node-a", 11, 6000)}}},
		{"2-local-remote", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000)}}},
		{"2-local-remote-hostfirst", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000)}, HostDeviceFirst: true}},
		{"2-remote-remote", core.Placement{Nodes: []core.PlacedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}}},
		{"2-explicit-split", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000)}, TensorSplit: []int{5, 3}}},
		{"2-bad-split", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000)}, TensorSplit: []int{1}}},
		{"2-zero-budgets", core.Placement{Nodes: []core.PlacedNode{local(-5), remote("node-a", 11, 0)}}},
		{"2-no-addr", core.Placement{Nodes: []core.PlacedNode{local(8000), {ID: "node-x", BudgetMiB: 4000}}}},
		{"3-local-2rpc-split", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000), remote("node-b", 12, 5000)}, TensorSplit: []int{2, 1, 1}}},
		{"3-local-2rpc-budgets", core.Placement{Nodes: []core.PlacedNode{local(9000), remote("node-a", 11, 6000), remote("node-b", 12, 5000)}}},
		{"3-steady", core.Placement{Nodes: []core.PlacedNode{steady(local(9000), 7000), steady(remote("node-a", 11, 6100), 5000), steady(remote("node-b", 12, 5900), 5000)}}},
		{"3-steady-partial", core.Placement{Nodes: []core.PlacedNode{steady(local(9000), 7000), remote("node-a", 11, 6100), steady(remote("node-b", 12, 5900), 5000)}}},
		{"3-remote-explicit", core.Placement{Nodes: []core.PlacedNode{remote("node-a", 11, 1), remote("node-b", 12, 1), remote("node-c", 13, 1)}, TensorSplit: []int{1, 2, 3}}},
		{"4-host-node-rpc", core.Placement{Host: "node-a", HostReserveMiB: 700, Nodes: []core.PlacedNode{
			remote("node-a", 11, 6000), remote("node-b", 12, 5000), remote("node-c", 13, 4000), remote("node-d", 14, 3000)}}},
		{"4-host-node-steady", core.Placement{Host: "node-a", HostReserveMiB: 900, Nodes: []core.PlacedNode{
			steady(remote("node-a", 11, 6000), 5200), steady(remote("node-b", 12, 5000), 5200), steady(remote("node-c", 13, 4000), 5200), steady(remote("node-d", 14, 3000), 5200)}}},
		{"4-local-3rpc", core.Placement{HostReserveMiB: 500, Nodes: []core.PlacedNode{
			local(12000), remote("node-a", 11, 6000), remote("node-b", 12, 5000), remote("node-c", 13, 4000)}}},
		{"empty", core.Placement{}},
	}
}

// ErrText is err's text, "" for nil.
func ErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
