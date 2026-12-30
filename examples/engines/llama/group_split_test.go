package llama_test

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
)

// profiles/group-split.star: a pinned host and any free nodes of a
// platform. What the scheduler makes of its plans (paused, settling,
// excluded, held nodes) is in internal/scheduler/groupsplit_test.go.

const groupPath = "profiles/group-split.star"

const vulkan, cuda = "linux-x86_64-vulkan", "linux-x86_64-cuda"

func groupScript(t *testing.T, cfg *config.Config) string {
	t.Helper()
	b, err := os.ReadFile(groupPath)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if cfg == nil {
		return src
	}
	i := strings.Index(src, "\nCL = {\n")
	j := strings.Index(src[i+1:], "\n}\n")
	if i < 0 || j < 0 {
		t.Fatalf("%s: no CL = {...} table to replace", groupPath)
	}
	return src[:i+1] + "CL = " + literal(clDict(cfg)) + src[i+1+j+2:]
}

// groupFleet is a host ("host-pc", a discrete GPU or, with sharedHost, a
// shared-memory node) and n shared-memory nodes zone-1 ... zone-n of 12000
// MiB, as agents and as script facts.
func groupFleet(n int, sharedHost bool) ([]agentrender.Node, []script.NodeFacts) {
	an, facts := fleetOf(core.Placement{Nodes: []core.PlacedNode{llamacases.Remote("host-pc", 11, 7500)}}, sharedHost)
	facts[0].Capabilities = append(facts[0].Capabilities, agentproto.CapHostLaunch, agentproto.CapHostDeviceLast)
	facts[0].FreeDeviceMiBIfEvicted, facts[0].FreeRAMMiBIfEvicted = 7500, 30000
	for i := range n {
		a, f := fleetOf(core.Placement{Nodes: []core.PlacedNode{llamacases.Remote(fmt.Sprintf("zone-%d", i+1), 21+i, 12000)}}, true)
		a[0].Bind = fmt.Sprintf("198.51.100.%d", 21+i)
		f[0].FreeDeviceMiBIfEvicted, f[0].FreeRAMMiBIfEvicted = 12000, 12000
		an, facts = append(an, a[0]), append(facts, f[0])
	}
	return an, facts
}

// groupOptions are the options of p with a slot per weight.
func groupOptions(p core.Profile, weights []int) map[string]string {
	o := singleOptions(p, 0)
	for _, k := range []string{"node", "device_mib", "build"} {
		delete(o, k)
	}
	o["host"], o["group_platform"], o["workers"], o["n_layer"] = "host-pc", vulkan, strconv.Itoa(len(weights)-1), "40"
	for i, w := range weights {
		o[fmt.Sprintf("weight_%d", i+1)] = strconv.Itoa(w)
		o[fmt.Sprintf("device_mib_%d", i+1)] = strconv.Itoa(5000 + 100*i)
	}
	return o
}

func groupRequest(opts map[string]string) script.Request {
	return script.Request{Profile: "grp", Model: "grp", Options: opts, Engines: map[string]string{"llama": "b1"}}
}

func runGroup(t *testing.T, opts map[string]string, h script.Host) (script.Plan, error) {
	t.Helper()
	return script.Run(t.Context(), groupScript(t, nil), groupRequest(opts), h, script.Limits{})
}

func planNodes(pl script.Plan) []string {
	var out []string
	for _, r := range pl.Roles {
		out = append(out, r.Node)
	}
	return out
}

// shapeOf is a plan without its node ids.
func shapeOf(t *testing.T, pl script.Plan) string {
	t.Helper()
	pl.Roles = slices.Clone(pl.Roles)
	for i := range pl.Roles {
		pl.Roles[i].Node = ""
	}
	return mustJSON(t, pl)
}

var evenSplit = []int{20, 40, 40}

// Whichever 2 of 5 nodes are free, they get the parts, and the plan is the
// same but for the node ids: roles, arguments, needs, timeout and measure
// key. The other nodes hold a model or are full.
func TestGroupSplitAnyFreeNodes(t *testing.T) {
	p := twinProfile(t)
	want, subsets := "", 0
	for _, busy := range []string{"held", "full"} {
		for a := 1; a <= 5; a++ {
			for b := a + 1; b <= 5; b++ {
				_, facts := groupFleet(5, false)
				for i := 1; i <= 5; i++ {
					switch {
					case i == a || i == b:
					case busy == "held":
						facts[i].HeldBy, facts[i].FreeDeviceMiB, facts[i].FreeRAMMiB = "other", 100, 100
					default:
						facts[i].FreeDeviceMiB, facts[i].FreeDeviceMiBIfEvicted = 5000, 5000 // 5100 needed
					}
				}
				pl, err := runGroup(t, groupOptions(p, evenSplit), &scriptHost{nodes: facts, eng: llamaEngine(t)})
				if err != nil {
					t.Fatalf("%s, free %d and %d: %v", busy, a, b, err)
				}
				got := planNodes(pl)
				slices.Sort(got)
				if w := []string{"host-pc", fmt.Sprintf("zone-%d", a), fmt.Sprintf("zone-%d", b)}; !slices.Equal(got, w) {
					t.Errorf("%s: nodes %v, want %v", busy, got, w)
				}
				if s := shapeOf(t, pl); want == "" {
					want = s
				} else if s != want {
					t.Errorf("%s, free %d and %d: another plan shape\n%s\n%s", busy, a, b, s, want)
				}
				subsets++
			}
		}
	}
	if subsets != 20 {
		t.Fatalf("%d subsets", subsets)
	}
}

// Which nodes are picked, and which never.
func TestGroupSplitPicks(t *testing.T) {
	p := twinProfile(t)
	for _, c := range []struct {
		name  string
		facts func(f []script.NodeFacts)
		opts  func(o map[string]string)
		want  []string // the workers' nodes in slot order; nil: no plan
		says  string
	}{
		{name: "all free: the first by id, not by free memory", facts: func(f []script.NodeFacts) {
			f[4].FreeDeviceMiB, f[4].FreeDeviceMiBIfEvicted = 15000, 15000
			f[1], f[4] = f[4], f[1]
		}, want: []string{"zone-2", "zone-1"}},
		{name: "a better tier before a lower id", facts: func(f []script.NodeFacts) {
			for i := range f {
				f[i].Tier = "2"
			}
			f[4].Tier = "1"
			f[1], f[4] = f[4], f[1] // the scheduler lists the best tier first
		}, want: []string{"zone-1", "zone-4"}},
		{name: "no new load now", facts: func(f []script.NodeFacts) { f[1].NotNow = "paused by an operator" }, want: []string{"zone-3", "zone-2"}},
		{name: "a no_auto node", facts: func(f []script.NodeFacts) { f[1].NoAuto = true }, want: []string{"zone-3", "zone-2"}},
		{name: "another platform", facts: func(f []script.NodeFacts) { f[1].Platform = cuda }, want: []string{"zone-3", "zone-2"}},
		{name: "no generic launches", facts: func(f []script.NodeFacts) { f[1].Capabilities = nil }, want: []string{"zone-3", "zone-2"}},
		{name: "a full node", facts: func(f []script.NodeFacts) { f[1].FreeDeviceMiB, f[1].FreeDeviceMiBIfEvicted = 100, 100 }, want: []string{"zone-3", "zone-2"}},
		{name: "a held node waits for the free ones", facts: func(f []script.NodeFacts) { f[1].HeldBy = "other" }, want: []string{"zone-3", "zone-2"}},
		{name: "shared memory asked for", facts: func(f []script.NodeFacts) { f[1].SharedMemory = false },
			opts: func(o map[string]string) { o["group_shared_memory"] = "true" }, want: []string{"zone-3", "zone-2"}},
		{name: "the larger part goes where it fits", facts: func(f []script.NodeFacts) {
			for _, i := range []int{1, 2, 4} {
				f[i].FreeDeviceMiB, f[i].FreeDeviceMiBIfEvicted = 5150, 5150 // slot 2 needs 5100, slot 3 5200
			}
		}, want: []string{"zone-1", "zone-3"}},
		{name: "too few free: one held node fills up", facts: func(f []script.NodeFacts) {
			f[1].HeldBy, f[2].HeldBy, f[3].HeldBy = "x", "y", "z"
		}, want: []string{"zone-1", "zone-4"}},
		{name: "as few instances as possible are named", facts: func(f []script.NodeFacts) {
			f[1].HeldBy, f[2].HeldBy, f[3].HeldBy, f[4].HeldBy = "x", "y", "x", "z"
		}, want: []string{"zone-3", "zone-1"}},
		{name: "the host's own holder goes anyway", facts: func(f []script.NodeFacts) {
			f[0].HeldBy, f[1].HeldBy, f[2].HeldBy, f[3].HeldBy, f[4].HeldBy = "z", "x", "y", "x", "z"
		}, want: []string{"zone-1", "zone-4"}},
		{name: "a held node that would be full even without its model", facts: func(f []script.NodeFacts) {
			for i := 2; i <= 4; i++ {
				f[i].HeldBy, f[i].FreeDeviceMiBIfEvicted = "x", 4000
			}
		}, says: "1 of the 2 nodes needed on platform " + vulkan},
		{name: "too few nodes", facts: func(f []script.NodeFacts) {
			for i := 2; i <= 4; i++ {
				f[i].NotNow = "offline"
			}
		}, says: "1 of the 2 nodes needed"},
		{name: "the host is not a worker of its own group", facts: func(f []script.NodeFacts) {
			f[0].Platform, f[0].SharedMemory, f[0].FreeDeviceMiB, f[0].FreeDeviceMiBIfEvicted = vulkan, true, 12000, 12000
		}, want: []string{"zone-2", "zone-1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, facts := groupFleet(4, false)
			c.facts(facts)
			opts := groupOptions(p, evenSplit)
			if c.opts != nil {
				c.opts(opts)
			}
			pl, err := runGroup(t, opts, &scriptHost{nodes: facts, eng: llamaEngine(t)})
			if c.want == nil {
				var se *script.Error
				if !errors.As(err, &se) || se.Kind != script.KindNotNow || !strings.Contains(se.Msg, c.says) {
					t.Fatalf("got %v (nodes %v), want a wait saying %q", err, planNodes(pl), c.says)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := planNodes(pl)[1:]; !slices.Equal(got, c.want) {
				t.Errorf("workers on %v, want %v", got, c.want)
			}
		})
	}
}

// pick_nodes for another script: several platforms, of which the build runs
// on some, and no host to leave out.
func TestPickNodesOnlyWhereTheBuildRuns(t *testing.T) {
	const src = `load("@llama//llama.star", "pick_nodes")

def plan(req, fleet):
    e = engine("llama")
    needs = [mem(device_mib = 5000)]
    n = pick_nodes(fleet, e, needs, ["linux-arm64-vulkan", "linux-x86_64-vulkan"])[0]
    return plan([role(n, e, program = "llama-server", name = "host", needs = needs[0], serves = True)], api = "chat")
`
	_, facts := groupFleet(3, false)
	facts[1].Platform = "linux-arm64-vulkan"
	pl, err := script.Run(t.Context(), src, groupRequest(nil), &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got := planNodes(pl); !slices.Equal(got, []string{"zone-2"}) {
		t.Errorf("picked %v, want zone-2: the build has no programs for zone-1", got)
	}
}

// Too few nodes: fleet.wait when the scheduler has it, else a refusal.
func TestPickNodesWaitsWhereItCan(t *testing.T) {
	g, th := loadLib(t)
	waited := errors.New("waited")
	none := starlark.NewBuiltin("fleet.nodes", func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
		return starlark.NewList(nil), nil
	})
	need := starlarkstruct.FromStringDict(starlark.String("mem"), starlark.StringDict{"device_mib": starlark.MakeInt(5000), "ram_mib": starlark.MakeInt(0)})
	said := ""
	pick := func(attrs starlark.StringDict) error {
		attrs["nodes"] = none
		fleet := starlarkstruct.FromStringDict(starlark.String("fleet"), attrs)
		_, err := starlark.Call(th, g["pick_nodes"], starlark.Tuple{fleet, starlark.None, starlark.NewList([]starlark.Value{need}), starlark.String(vulkan)}, nil)
		return err
	}
	err := pick(starlark.StringDict{"wait": starlark.NewBuiltin("fleet.wait", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
		said, _ = starlark.AsString(args[0])
		return nil, waited
	})})
	const msg = "0 of the 1 nodes needed on platform " + vulkan
	if !errors.Is(err, waited) || !strings.Contains(said, msg) {
		t.Errorf("with fleet.wait: %v, said %q; want a wait saying %q", err, said, msg)
	}
	if err := pick(starlark.StringDict{}); err == nil || errors.Is(err, waited) || !strings.Contains(err.Error(), msg) {
		t.Errorf("without fleet.wait: %v, want a refusal saying %q", err, msg)
	}
}

// The needs follow the peaks a slot's role left on any node of the group,
// whether the node is picked or not and with the fill reserve off.
func TestGroupSplitFollowsPeaks(t *testing.T) {
	p := twinProfile(t)
	_, facts := groupFleet(4, false)
	facts[4].HeldBy = "other" // listed, never picked here
	uneven := []int{20, 30, 50}
	key := ""
	for _, c := range []struct {
		name    string
		weights []int
		rows    map[string]string // node -> row
		want    []int64           // host, w1, w2; stated 5000, 5100, 5200
	}{
		{"nothing measured", evenSplit, nil, []int64{5000, 5100, 5200}},
		{"a peak on a node that is not picked", evenSplit, map[string]string{"zone-4": `{"role": "w1", "cycle_peak_mib": 6000}`}, []int64{5000, 6000, 6000}},
		{"the highest of several nodes", evenSplit, map[string]string{"zone-1": `{"role": "w1", "cycle_peak_mib": 5900}`, "zone-2": `{"role": "w2", "cycle_peak_mib": 6100}`,
			"zone-3": `{"role": "w2", "cycle_peak_mib": 5800}`}, []int64{5000, 6100, 6100}},
		{"a peak below the stated need lowers nothing", evenSplit, map[string]string{"zone-1": `{"role": "w1", "cycle_peak_mib": 5150}`}, []int64{5000, 5150, 5200}},
		{"a larger part's peak is not a smaller part's", uneven, map[string]string{"zone-1": `{"role": "w2", "cycle_peak_mib": 7000}`}, []int64{5000, 5100, 7000}},
		{"a smaller part's peak holds for a larger one", uneven, map[string]string{"zone-1": `{"role": "w1", "cycle_peak_mib": 7000}`}, []int64{5000, 7000, 7000}},
		{"the host follows its own", evenSplit, map[string]string{"host-pc": `{"role": "host", "cycle_peak_mib": 6500}`}, []int64{6500, 5100, 5200}},
		{"a host's peak is no worker's", evenSplit, map[string]string{"zone-1": `{"role": "host", "cycle_peak_mib": 9000}`}, []int64{5000, 5100, 5200}},
		{"a worker's peak is not the host's", evenSplit, map[string]string{"host-pc": `{"role": "w1", "cycle_peak_mib": 9000}`}, []int64{5000, 5100, 5200}},
		{"rows of another shape", evenSplit, map[string]string{"zone-1": `{"role": "w1", "cycle_peak_mib": "x"}`, "zone-2": `{"role": 3}`, "zone-3": `{}`}, []int64{5000, 5100, 5200}},
	} {
		opts := groupOptions(p, c.weights)
		base := &scriptHost{nodes: facts, eng: llamaEngine(t)}
		first, err := runGroup(t, opts, base)
		if err != nil {
			t.Fatal(err)
		}
		key = first.MeasureKey
		h := &measuringHost{scriptHost: base, rows: map[string]string{}}
		for n, r := range c.rows {
			h.rows[key+"|"+n+"|llama|build:b1"] = r
		}
		pl, err := runGroup(t, opts, h)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []int64
		for _, r := range pl.Roles {
			got = append(got, r.Needs.DeviceMiB)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: needs %v, want %v", c.name, got, c.want)
		}
		if pl.MeasureKey != key {
			t.Errorf("%s: the key changed with what was measured", c.name)
		}
	}
	// a peak no node has room for ends in a wait, never a squeezed part
	opts := groupOptions(p, evenSplit)
	base := &scriptHost{nodes: facts, eng: llamaEngine(t)}
	first, err := runGroup(t, opts, base)
	if err != nil {
		t.Fatal(err)
	}
	h := &measuringHost{scriptHost: base, rows: map[string]string{first.MeasureKey + "|zone-1|llama|build:b1": `{"role": "w1", "cycle_peak_mib": 12001}`}}
	if pl, err := runGroup(t, opts, h); err == nil || !strings.Contains(err.Error(), "none is left with room for a part of device 12001 MiB") {
		t.Errorf("a peak above every node: %v (nodes %v)", err, planNodes(pl))
	}
}

// The launches are the built-in split path's for the same fixed shares:
// program, argv (--rpc order, --device, --tensor-split) and environment of
// the host and every worker, through the real agent launch manager.
func TestGroupSplitMatchesGo(t *testing.T) {
	cases, _ := profileCases(t)
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	eng := llamaEngine(t)
	var d diffs
	launches := 0
	for _, c := range cases {
		if c.p.HostDeviceFirst {
			continue // no option for the profile's own host_device_first
		}
		src := groupScript(t, c.cfg)
		for _, weights := range [][]int{evenSplit, {50, 50}, {1, 30, 30}, {25, 25, 25, 25}} {
			for _, sharedHost := range []bool{false, true} {
				for _, lastCap := range []bool{true, false} {
					an, facts := groupFleet(5, sharedHost)
					facts[1].HeldBy = "other" // so the workers are not simply the first nodes
					if !lastCap {
						facts[0].Capabilities = facts[0].Capabilities[:2]
					}
					where := fmt.Sprintf("%s | %v | shared host %v | host_device_last %v", c, weights, sharedHost, lastCap)
					nodeOf, addrOf := map[string]agentrender.Node{}, map[string]string{}
					for _, a := range an {
						nodeOf[a.ID], addrOf[a.ID] = a, fmt.Sprintf("%s:%d", a.Bind, agentrender.Port)
						if err := root.ModelFile(a.ID, c.p.Model); err != nil {
							t.Fatal(err)
						}
					}
					h := &scriptHost{nodes: facts, eng: eng}
					req := groupRequest(groupOptions(c.p, weights))
					plan, err := script.Run(t.Context(), src, req, h, script.Limits{})
					if err != nil {
						t.Fatalf("%s: %v", where, err)
					}
					reqs, err := scriptRequests(src, req, h, addrOf)
					if err != nil {
						t.Fatalf("%s: %v", where, err)
					}
					// Go's launch on the nodes the script picked
					pl := core.Placement{Host: "host-pc", TensorSplit: slices.Clone(weights)}
					for _, id := range planNodes(plan) {
						n := llamacases.Remote(id, 0, 12000)
						n.Addr = addrOf[id]
						pl.Nodes = append(pl.Nodes, n)
					}
					hreq, wreqs := goSplitRequests(c.p, pl, c.cfg, 40, lastCap)
					for i, id := range planNodes(plan) {
						goReq := hreq
						if i > 0 {
							goReq = wreqs[i-1]
						}
						want, wantRef := root.Launch(nodeOf[id], goReq)
						got, ref := root.Launch(nodeOf[id], reqs[id])
						d.check(where+" | "+id, "refusal", wantRef, ref)
						d.check(where+" | "+id, "program", want.Program, got.Program)
						d.check(where+" | "+id, "argv", want.Args, got.Args)
						d.check(where+" | "+id, "env", want.Env, got.Env)
						if ref == "" && wantRef == "" && len(got.Args) > 0 {
							launches++
						}
					}
				}
			}
		}
	}
	t.Logf("%d launches started on both paths", launches)
	if launches < 3000 {
		t.Fatalf("%d launches compared: the test's input shrank", launches)
	}
	d.report(t, 12000)
}

// One host command line in full, for an invented model.
func TestGroupSplitHostLine(t *testing.T) {
	_, facts := groupFleet(4, false)
	facts[1].HeldBy = "other"
	p := core.Profile{Model: "example-9b.gguf", Ctx: 8192, KVQuant: "q8_0", FlashAttn: true, ExtraArgs: []string{"--temp", "0.6"}}
	opts := groupOptions(p, evenSplit)
	run := func() script.Plan {
		t.Helper()
		pl, err := runGroup(t, opts, &scriptHost{nodes: facts, eng: llamaEngine(t)})
		if err != nil {
			t.Fatal(err)
		}
		return pl
	}
	pl := run()
	line := strings.Join(pl.Roles[0].Args, " ")
	const want = "--rpc {addr:w1},{addr:w2} --device RPC0,RPC1,CUDA0 --tensor-split 0.4,0.4,0.2"
	if !strings.Contains(line, want) || !strings.HasPrefix(line, "--host {bind} --port {port} -m {file:example-9b.gguf} -c 8192") {
		t.Errorf("host line %q, want it to hold %q", line, want)
	}
	for _, r := range pl.Roles[1:] {
		if r.Program != "rpc-server" || r.Serves || strings.Join(r.Args, " ") != "--host {bind} --port {port}" {
			t.Errorf("worker %s: %s %v serves=%v", r.Name, r.Program, r.Args, r.Serves)
		}
	}
	// no ready_timeout_s: the Go formula; no link speed is known here
	delete(opts, "ready_timeout_s")
	if pl := run(); pl.ReadyTimeoutS != 120 {
		t.Errorf("timeout %d, want 120", pl.ReadyTimeoutS)
	}
	for i := range facts {
		facts[i].LinkMBs = 100
	}
	// 120 s + 2 x 4096 MiB / 100 MB/s, whatever the shares
	if pl := run(); pl.ReadyTimeoutS != 206 {
		t.Errorf("timeout %d, want 206", pl.ReadyTimeoutS)
	}
}

func TestGroupSplitRefuses(t *testing.T) {
	p := twinProfile(t)
	for _, c := range []struct {
		name  string
		opts  func(map[string]string)
		facts func([]script.NodeFacts)
		says  string
	}{
		{"no host", func(o map[string]string) { delete(o, "host") }, nil, "option host is required"},
		{"no group", func(o map[string]string) { delete(o, "group_platform") }, nil, "option group_platform is required"},
		{"no workers", func(o map[string]string) { o["workers"] = "0" }, nil, "option workers must be 1 or more"},
		{"a weight too few", func(o map[string]string) { delete(o, "weight_3") }, nil, "weight_1 to weight_3: one per slot, the host and 2 workers"},
		{"a need too few", func(o map[string]string) { delete(o, "device_mib_3") }, nil, "device_mib_1 to device_mib_3: one per slot"},
		{"ram for some", func(o map[string]string) { o["ram_mib_1"] = "1" }, nil, "ram_mib_1 to ram_mib_3: one per slot or none"},
		{"no share", func(o map[string]string) { o["weight_1"], o["weight_2"], o["weight_3"] = "0", "0", "0" }, nil, "the weights add up to 0"},
		{"no n_layer", func(o map[string]string) { delete(o, "n_layer") }, nil, "option n_layer is required"},
		{"a worker named", func(o map[string]string) { o["node_2"] = "zone-1" }, nil, "unknown option node_2"},
		{"a group without programs", func(o map[string]string) { o["group_platform"] = "linux-arm64-vulkan" }, nil, "group_platform linux-arm64-vulkan has no programs"},
		{"no figures", func(o map[string]string) { delete(o, "figures_digests") }, nil, "record no build"},
		{"figures of another build", func(o map[string]string) { o["figures_digests"] = cuda + "=build:b1," + vulkan + "=build:b0" }, nil, remake},
		{"host cannot host", nil, func(f []script.NodeFacts) { f[0].Capabilities = f[0].Capabilities[:1] }, "cannot host: its agent does not advertise host_launch"},
		{"host paused", nil, func(f []script.NodeFacts) { f[0].NotNow = "paused by an operator" }, "paused by an operator"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, facts := groupFleet(4, false)
			opts := groupOptions(p, evenSplit)
			if c.opts != nil {
				c.opts(opts)
			}
			if c.facts != nil {
				c.facts(facts)
			}
			pl, err := runGroup(t, opts, &scriptHost{nodes: facts, eng: llamaEngine(t)})
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("got %v (nodes %v), want an error saying %q", err, planNodes(pl), c.says)
			}
		})
	}
	_, facts := groupFleet(4, false)
	req := groupRequest(groupOptions(p, evenSplit))
	req.Engines = nil
	_, err := script.Run(t.Context(), groupScript(t, nil), req, &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
	if err == nil || !strings.Contains(err.Error(), "pin the llama build") {
		t.Errorf("without a pin: %v", err)
	}
}

// The script's settings table is split.star's.
func TestGroupSplitSettingsAreSplits(t *testing.T) {
	table := func(src string) string {
		_, rest, _ := strings.Cut(src, "\nCL = {\n")
		body, _, ok := strings.Cut(rest, "\n}\n")
		if !ok {
			t.Fatal("no CL table")
		}
		return body
	}
	if a, b := table(groupScript(t, nil)), table(splitScript(t, nil)); a != b {
		t.Errorf("CL tables differ:\n%s\n%s", a, b)
	}
}
