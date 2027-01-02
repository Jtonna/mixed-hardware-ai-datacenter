package llama_test

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/launchrender"
)

// profiles/split.star, the script twin of a kind: llama profile with
// force_nodes and tensor_split hosted on a node, against the Go path: for
// every profile of the committed fixtures under every settings variant, on
// every split shape below, with the host's agent advertising
// host_device_last or not and the layer count known or not, each node's
// launch (program, argv, environment) through the real agent launch
// manager must be identical.

const splitPath = "profiles/split.star"

// splitShape is one forced split in Go's launch order: the host first, its
// weight moved with it (hostauto.go hostedCopy).
type splitShape struct {
	name    string
	weights []int
	// sharedHost: the host is a shared-memory node; the others
	// alternate from the other kind when mixed is set, else all shared
	sharedHost, mixed bool
}

// splitShapes: the shapes of the node-hosted forced splits in production
// (2, 3 and 4 shared-memory nodes with even weights, the host moved to the front), and
// the edges of the device-order rule.
var splitShapes = []splitShape{
	{"2-shared-even", []int{50, 50}, true, false},
	{"3-shared-33-33-34", []int{33, 33, 34}, true, false},
	{"3-shared-host-moved", []int{33, 34, 33}, true, false},
	{"4-shared-even", []int{25, 25, 25, 25}, true, false},
	{"host-small-share", []int{1, 30, 30}, true, false},    // below 1/(n_layer+1) for n_layer 40: old order
	{"host-above-half", []int{3, 1}, true, false},          // any layer count gives the new order
	{"host-weight-0", []int{0, 1, 1}, true, false},         // a coordinating host: old order
	{"gpu-host-mixed", []int{40, 20, 20, 20}, false, true}, // a discrete-GPU host, shared-memory workers
	{"5-mixed", []int{3, 2, 2, 2, 1}, true, true},
}

// splitScript is split.star with its CL table replaced by cl's settings.
func splitScript(t *testing.T, cl *clSettings) string {
	t.Helper()
	b, err := os.ReadFile(splitPath)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if cl == nil {
		return src
	}
	i := strings.Index(src, "\nCL = {\n")
	j := strings.Index(src[i+1:], "\n}\n")
	if i < 0 || j < 0 {
		t.Fatalf("%s: no CL = {...} table to replace", splitPath)
	}
	return src[:i+1] + "CL = " + literal(clDict(*cl)) + src[i+1+j+2:]
}

// splitFleet is shape s as a placement (host first, Host set, the
// weights as the forced split) and as agents and script facts. lastCap:
// the host's agent advertises host_device_last.
func splitFleet(s splitShape, lastCap bool) ([]launchrender.Node, []script.NodeFacts, map[string]string) {
	pl := placement{TensorSplit: slices.Clone(s.weights)}
	for i := range s.weights {
		pl.Nodes = append(pl.Nodes, remoteNode(fmt.Sprintf("node-%c", 'a'+i), 11+i, 12000))
	}
	pl.Host = pl.Nodes[0].ID
	an, facts := fleetOf(pl, s.sharedHost)
	if !s.mixed {
		for i := 1; i < len(an); i++ { // every node the host's kind
			one := placement{Nodes: []placedNode{pl.Nodes[i]}}
			a, f := fleetOf(one, s.sharedHost)
			a[0].Bind = an[i].Bind
			an[i], facts[i] = a[0], f[0]
		}
	}
	addrOf := map[string]string{}
	for i := range pl.Nodes {
		pl.Nodes[i].Addr = fmt.Sprintf("%s:%d", an[i].Bind, launchrender.Port)
		addrOf[pl.Nodes[i].ID] = pl.Nodes[i].Addr
		facts[i].Capabilities = append(facts[i].Capabilities, agentproto.CapHostLaunch)
	}
	if lastCap {
		facts[0].Capabilities = append(facts[0].Capabilities, agentproto.CapHostDeviceLast)
	}
	return an, facts, addrOf
}

// splitOptions are the twin's options for p on shape s.
func splitOptions(p profile, s splitShape, nLayer int) map[string]string {
	o := singleOptions(p, 0)
	delete(o, "node")
	delete(o, "device_mib")
	o["n_layer"] = strconv.Itoa(nLayer)
	for i, w := range s.weights {
		o[fmt.Sprintf("node_%d", i+1)] = fmt.Sprintf("node-%c", 'a'+i)
		o[fmt.Sprintf("weight_%d", i+1)] = strconv.Itoa(w)
		o[fmt.Sprintf("device_mib_%d", i+1)] = strconv.Itoa(3000 + 100*i)
	}
	return o
}

func TestSplitMatchesGo(t *testing.T) {
	cases := profileCases(t)
	eng := llamaEngine(t)
	root := launchrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	gos := openGo(t, "split")
	var d diffs
	started, order := 0, map[bool]int{} // launches started alike; host launches by device order (last or not)
	notExpressed := 0
	for _, c := range cases {
		if c.p.HostDeviceFirst {
			notExpressed++ // the twin tool refuses the profile's own host_device_first
			continue
		}
		for _, s := range splitShapes {
			for _, lastCap := range []bool{true, false} {
				for _, nLayer := range []int{40, 0} {
					an, facts, addrOf := splitFleet(s, lastCap)
					where := fmt.Sprintf("%s | %s | host_device_last %v | n_layer %d", c, s.name, lastCap, nLayer)
					for _, a := range an {
						if err := root.ModelFile(a.ID, c.p.Model); err != nil {
							t.Fatal(err)
						}
					}
					reqs, err := scriptRequests(splitScript(t, &c.cl), script.Request{Profile: "twin", Model: "twin", Options: splitOptions(c.p, s, nLayer)},
						&scriptHost{nodes: facts, eng: eng}, addrOf)
					if err != nil {
						d.check(where, "script", "a plan", err.Error())
						continue
					}
					if len(reqs) != len(an) {
						d.check(where, "roles", len(an), len(reqs))
						continue
					}
					for i, a := range an {
						said := gos.saved(t, where+" | "+a.ID)
						want, wantRef := startedOf(said)
						got, ref := root.Launch(a, reqs[a.ID])
						d.check(where+" | "+a.ID, "refusal", wantRef, ref)
						d.check(where+" | "+a.ID, "program", want.Program, got.Program)
						d.check(where+" | "+a.ID, "argv", want.Args, got.Args)
						d.check(where+" | "+a.ID, "env", want.Env, got.Env)
						if ref == "" && wantRef == "" && len(got.Args) > 0 && slices.Equal(want.Args, got.Args) {
							started++
							if i == 0 {
								order[said[4].(bool)]++
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d profile x variant cases on %d shapes; launches started alike %d; host launches with the host's device last %d, first %d; %d profiles with their own host_device_first not compared",
		len(cases), len(splitShapes), started, order[true], order[false], notExpressed)
	// both device orders must have been compared, many times
	if order[true] < 800 || order[false] < 3000 {
		t.Fatalf("host launches by device order %v: both orders must be compared", order)
	}
	// what the committed fixtures give: fewer means cases vanished
	if least := 12000; started < least {
		t.Fatalf("%d launches started alike, want at least %d: the test's input shrank", started, least)
	}
	d.report(t, 51000)
}

func splitProfile(t *testing.T) (profile, splitShape) {
	t.Helper()
	return twinProfile(t), splitShapes[1]
}

// The plan: the host on node_1 serving, rpc-server workers w1, w2, ... on
// the others in order, each node's need from its options, one timeout.
func TestSplitPlan(t *testing.T) {
	p, s := splitProfile(t)
	_, facts, _ := splitFleet(s, true)
	opts := splitOptions(p, s, 40)
	opts["ram_mib_1"], opts["ram_mib_2"], opts["ram_mib_3"] = "100", "0", "0"
	pl, err := script.Run(t.Context(), splitScript(t, nil), script.Request{Profile: "twin", Model: "twin", Options: opts},
		&scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range pl.Roles {
		got = append(got, fmt.Sprintf("%s %s %s serves=%v %d/%d", r.Name, r.Node, r.Program, r.Serves, r.Needs.DeviceMiB, r.Needs.RAMMiB))
	}
	want := []string{"host node-a llama-server serves=true 3000/100", "w1 node-b rpc-server serves=false 3100/0", "w2 node-c rpc-server serves=false 3200/0"}
	if !slices.Equal(got, want) || pl.ReadyTimeoutS != 435 {
		t.Fatalf("roles %q (timeout %d), want %q", got, pl.ReadyTimeoutS, want)
	}
	host := pl.Roles[0].Args
	if i := slices.Index(host, "--tensor-split"); i < 0 || host[i+1] != "0.33,0.34,0.33" {
		t.Errorf("host argv %q: want the weights 33,33,34 with the host's device last (RPC0,RPC1,own)", host)
	}
}

// The committed split.star takes engine_settings.llama over its table: the same
// plan as with the values written into the table, and another one than without
// them. A value of another type is refused.
func TestSplitReadsEngineSettings(t *testing.T) {
	p, s := splitProfile(t)
	_, facts, _ := splitFleet(s, true)
	run := func(src string, engine map[string]any) (string, error) {
		pl, err := script.Run(t.Context(), src, script.Request{Profile: "twin", Model: "twin", Options: splitOptions(p, s, 40),
			EngineSettings: map[string]map[string]any{"llama": engine}}, &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
		return fmt.Sprintf("%+v", pl.Roles), err
	}
	src := splitScript(t, nil)
	edited := strings.Replace(strings.Replace(src, `"ctx_checkpoints": 32`, `"ctx_checkpoints": 7`, 1), `"host_no_mmap": False`, `"host_no_mmap": True`, 1)
	plain, err0 := run(src, nil)
	table, err1 := run(edited, nil)
	engine, err2 := run(src, map[string]any{"ctx_checkpoints": int64(7), "host_no_mmap": true})
	if err0 != nil || err1 != nil || err2 != nil {
		t.Fatal(err0, err1, err2)
	}
	if engine != table || engine == plain {
		t.Errorf("engine settings: %s\nin the table:    %s\nwithout:         %s", engine, table, plain)
	}
	if _, err := run(src, map[string]any{"ctx_checkpoints": "7"}); err == nil || !strings.Contains(err.Error(), "engine_settings llama ctx_checkpoints: want a int") {
		t.Errorf("a value of another type: %v", err)
	}
}

// The refusals: the script never evicts, never guesses, and needs a split.
func TestSplitRefuses(t *testing.T) {
	p, s := splitProfile(t)
	for _, c := range []struct {
		name  string
		opts  func(map[string]string)
		facts func([]script.NodeFacts)
		says  string
	}{
		{"one node", func(o map[string]string) {
			for _, k := range []string{"node_2", "node_3", "weight_2", "weight_3", "device_mib_2", "device_mib_3"} {
				delete(o, k)
			}
		}, nil, "a split needs node_1 and node_2"},
		{"a weight missing", func(o map[string]string) { delete(o, "weight_3") }, nil, "weight_1 to weight_3: one per node"},
		{"a need missing", func(o map[string]string) { delete(o, "device_mib_3") }, nil, "device_mib_1 to device_mib_3: one per node"},
		{"a gap in the nodes", func(o map[string]string) { delete(o, "node_2") }, nil, "node_2 is missing"},
		{"ram for some nodes", func(o map[string]string) { o["ram_mib_1"] = "1" }, nil, "ram_mib_1 to ram_mib_3: one per node or none"},
		{"weights add up to 0", func(o map[string]string) { o["weight_1"], o["weight_2"], o["weight_3"] = "0", "0", "0" }, nil, "the weights add up to 0"},
		{"negative weight", func(o map[string]string) { o["weight_2"] = "-1" }, nil, "option weight_2 must be a whole number"},
		{"a node twice", func(o map[string]string) { o["node_3"] = "node-a" }, nil, "node node-a is named twice (node_3)"},
		{"unknown node", func(o map[string]string) { o["node_2"] = "node-z" }, nil, `no node "node-z"`},
		{"no n_layer", func(o map[string]string) { delete(o, "n_layer") }, nil, "option n_layer is required"},
		{"unknown option", func(o map[string]string) { o["tensor_split"] = "1,1,1" }, nil, "unknown option tensor_split"},
		{"bad numbered option", func(o map[string]string) { o["node_x"] = "node-a" }, nil, "unknown option node_x"},
		{"worker held", nil, func(f []script.NodeFacts) { f[2].HeldBy = "other" }, "holds other; not evicting"},
		{"no room on a worker", nil, func(f []script.NodeFacts) { f[1].FreeDeviceMiB = 3099 }, "node node-b has no room now"},
		{"host cannot host", nil, func(f []script.NodeFacts) { f[0].Capabilities = []string{agentproto.CapGenericLaunch} }, "node node-a cannot host: its agent does not advertise host_launch"},
		{"another platform", nil, func(f []script.NodeFacts) { f[1].Platform = "linux-arm64-vulkan" }, "has no programs in llama build b1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, facts, _ := splitFleet(s, true)
			opts := splitOptions(p, s, 40)
			if c.opts != nil {
				c.opts(opts)
			}
			if c.facts != nil {
				c.facts(facts)
			}
			pl, err := script.Run(t.Context(), splitScript(t, nil), script.Request{Profile: "twin", Model: "twin", Options: opts},
				&scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("got %v (roles %d), want a refusal saying %q", err, len(pl.Roles), c.says)
			}
		})
	}
}
