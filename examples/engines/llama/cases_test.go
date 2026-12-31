package llama_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// The cases the library is compared on: testdata/cases.json holds the
// profiles and cluster settings, the placements are below. The types are
// this package's own: Potluck itself has no llama profile.

const casesPath = "testdata/cases.json"

// profile is a llama profile as the library's functions take it.
type profile struct {
	Model           string   `json:"model"`
	Ctx             int      `json:"ctx"`
	Parallel        int      `json:"parallel"`
	KVQuant         string   `json:"kv_quant"`
	FlashAttn       bool     `json:"flash_attn"`
	ExtraArgs       []string `json:"extra_args"`
	TensorSplit     []int    `json:"tensor_split"`
	HostDeviceFirst bool     `json:"host_device_first"`
}

// clSettings are the cluster settings the library reads (its CL table) and
// the memory figures beside them.
type clSettings struct {
	ServerBin              string `json:"server_bin"`
	ModelsDir              string `json:"models_dir"`
	LocalDevice            string `json:"local_device"`
	CacheRAMMiB            int    `json:"cache_ram_mib"`
	CtxCheckpoints         int    `json:"ctx_checkpoints"`
	CheckpointNearMinStep  int    `json:"checkpoint_near_min_step"`
	CtxCheckpointsDevice   int    `json:"ctx_checkpoints_device"`
	HostDeviceFirst        bool   `json:"host_device_first"`
	HostNoMmap             bool   `json:"host_no_mmap"`
	NodeHostCacheRAMMiB    int    `json:"node_host_cache_ram_mib"`
	WorkerModelDir         bool   `json:"worker_model_dir"`
	CountHostMemory        bool   `json:"count_host_memory"`
	FillReserveKiBPerToken int    `json:"fill_reserve_kib_per_token"`
	FitParamsBin           string `json:"fit_params_bin"`
	DeviceOverheadMiB      int    `json:"device_overhead_mib"`
	HostOverheadMiB        int    `json:"host_overhead_mib"`
	MarginMeasuredMiB      int    `json:"margin_measured_mib"`
}

// placedNode is one node of a placement, in launch order.
type placedNode struct {
	ID, Addr  string
	Local     bool // the scheduler's own machine
	BudgetMiB int
	SplitMiB  int
}

// placement is where a model goes.
type placement struct {
	Nodes           []placedNode
	TensorSplit     []int
	Host            string
	HostDeviceFirst bool
	HostReserveMiB  int
}

type namedPlacement struct {
	Name      string
	Placement placement
}

// variants are the cluster settings every profile is run under: the
// configured ones, and every one of them changed.
var variants = []string{"configured", "alt"}

// profileCase is one profile of one input under one variant.
type profileCase struct {
	input, name, variant string
	p                    profile
	cl                   clSettings
}

func (c profileCase) String() string { return c.input + " | " + c.name + " | " + c.variant }

// caseFile is testdata/cases.json. Settings holds each table once; a
// profile names its own by place, per variant.
type caseFile struct {
	Made     string       `json:"made"`
	Settings []clSettings `json:"settings"`
	Profiles []caseOf     `json:"profiles"`
}

type caseOf struct {
	Input    string         `json:"input"`
	Name     string         `json:"name"`
	Profile  profile        `json:"profile"`
	Settings map[string]int `json:"settings"`
}

// leastProfiles is what the committed file holds: a comparison on fewer
// must fail.
const leastProfiles = 58

// profileCases are the profiles of testdata/cases.json, each under every
// variant.
func profileCases(t *testing.T) (out []profileCase) {
	t.Helper()
	b, err := os.ReadFile(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	var f caseFile
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("%s: %v", casesPath, err)
	}
	if len(f.Profiles) < leastProfiles {
		t.Fatalf("%s: %d profiles, want at least %d", casesPath, len(f.Profiles), leastProfiles)
	}
	for _, c := range f.Profiles {
		for _, v := range variants {
			i, ok := c.Settings[v]
			if !ok || i < 0 || i >= len(f.Settings) {
				t.Fatalf("%s: %s/%s has no %s settings", casesPath, c.Input, c.Name, v)
			}
			out = append(out, profileCase{input: c.Input, name: c.Name, variant: v, p: c.Profile, cl: f.Settings[i]})
		}
	}
	return out
}

// localNode is the scheduler's own machine as a placed node.
func localNode(budget int) placedNode {
	return placedNode{ID: "local", Local: true, BudgetMiB: budget}
}

// remoteNode is node id at the documentation address 192.0.2.n (RFC 5737).
func remoteNode(id string, n, budget int) placedNode {
	return placedNode{ID: id, Addr: fmt.Sprintf("192.0.2.%d:50052", n), BudgetMiB: budget}
}

// steadyNode is pn with a steady split size.
func steadyNode(pn placedNode, split int) placedNode {
	pn.SplitMiB = split
	return pn
}

// placements are the synthetic placements every profile is run on: the
// local node, remote nodes, explicit, steady and budget splits, a host on a
// node, and broken shapes that are refused.
func placements() []namedPlacement {
	local, remote, steady := localNode, remoteNode, steadyNode
	return []namedPlacement{
		{"1-local", placement{Nodes: []placedNode{local(8000)}}},
		{"1-remote", placement{Nodes: []placedNode{remote("node-a", 11, 6000)}}},
		{"2-local-remote", placement{Nodes: []placedNode{local(8000), remote("node-a", 11, 6000)}}},
		{"2-local-remote-hostfirst", placement{Nodes: []placedNode{local(8000), remote("node-a", 11, 6000)}, HostDeviceFirst: true}},
		{"2-remote-remote", placement{Nodes: []placedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}}},
		{"2-explicit-split", placement{Nodes: []placedNode{local(8000), remote("node-a", 11, 6000)}, TensorSplit: []int{5, 3}}},
		{"2-bad-split", placement{Nodes: []placedNode{local(8000), remote("node-a", 11, 6000)}, TensorSplit: []int{1}}},
		{"2-zero-budgets", placement{Nodes: []placedNode{local(-5), remote("node-a", 11, 0)}}},
		{"2-no-addr", placement{Nodes: []placedNode{local(8000), {ID: "node-x", BudgetMiB: 4000}}}},
		{"3-local-2rpc-split", placement{Nodes: []placedNode{local(8000), remote("node-a", 11, 6000), remote("node-b", 12, 5000)}, TensorSplit: []int{2, 1, 1}}},
		{"3-local-2rpc-budgets", placement{Nodes: []placedNode{local(9000), remote("node-a", 11, 6000), remote("node-b", 12, 5000)}}},
		{"3-steady", placement{Nodes: []placedNode{steady(local(9000), 7000), steady(remote("node-a", 11, 6100), 5000), steady(remote("node-b", 12, 5900), 5000)}}},
		{"3-steady-partial", placement{Nodes: []placedNode{steady(local(9000), 7000), remote("node-a", 11, 6100), steady(remote("node-b", 12, 5900), 5000)}}},
		{"3-remote-explicit", placement{Nodes: []placedNode{remote("node-a", 11, 1), remote("node-b", 12, 1), remote("node-c", 13, 1)}, TensorSplit: []int{1, 2, 3}}},
		{"4-host-node-rpc", placement{Host: "node-a", HostReserveMiB: 700, Nodes: []placedNode{
			remote("node-a", 11, 6000), remote("node-b", 12, 5000), remote("node-c", 13, 4000), remote("node-d", 14, 3000)}}},
		{"4-host-node-steady", placement{Host: "node-a", HostReserveMiB: 900, Nodes: []placedNode{
			steady(remote("node-a", 11, 6000), 5200), steady(remote("node-b", 12, 5000), 5200), steady(remote("node-c", 13, 4000), 5200), steady(remote("node-d", 14, 3000), 5200)}}},
		{"4-local-3rpc", placement{HostReserveMiB: 500, Nodes: []placedNode{
			local(12000), remote("node-a", 11, 6000), remote("node-b", 12, 5000), remote("node-c", 13, 4000)}}},
		{"empty", placement{}},
		{"2-remote-tiny-host", placement{Host: "node-a", Nodes: []placedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{1, 100}}},
		{"2-remote-zero-host", placement{Host: "node-a", Nodes: []placedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{0, 4}}},
		{"2-remote-bad-split", placement{Host: "node-a", Nodes: []placedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}, TensorSplit: []int{1}}},
		{"2-remote-negative-split", placement{Host: "node-a", Nodes: []placedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}, TensorSplit: []int{-1, 3}}},
		{"2-remote-tiny-fraction", placement{Host: "node-a", Nodes: []placedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{1, 300000}}},
		{"3-remote-budgets-reserve", placement{Host: "node-a", HostReserveMiB: 2500, Nodes: []placedNode{
			remote("node-a", 11, 11000), remote("node-b", 12, 7300), remote("node-c", 13, 6900)}}},
		{"3-remote-reserve-clamp", placement{Host: "node-a", HostReserveMiB: 99999, Nodes: []placedNode{
			remote("node-a", 11, 3000), remote("node-b", 12, 3000), remote("node-c", 13, 3000)}}},
		{"5-remote-steady", placement{Host: "node-a", HostReserveMiB: 300, Nodes: []placedNode{
			steady(remote("node-a", 11, 9000), 4100), steady(remote("node-b", 12, 9000), 4100), steady(remote("node-c", 13, 9000), 4100),
			steady(remote("node-d", 14, 9000), 4100), steady(remote("node-e", 15, 9000), 4100)}}},
		{"6-remote-uneven", placement{Host: "node-a", Nodes: []placedNode{
			remote("node-a", 11, 13), remote("node-b", 12, 7), remote("node-c", 13, 1), remote("node-d", 14, 1),
			remote("node-e", 15, 1), remote("node-f", 16, 1)}}},
	}
}
