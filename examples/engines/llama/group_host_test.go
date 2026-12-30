package llama_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
)

// profiles/group-split.star with host_from_group: the host is one more part
// of the group.

// hostingFleet is n nodes zone-1 ... zone-n of 12000 MiB that can all host.
func hostingFleet(n int) ([]agentrender.Node, []script.NodeFacts) {
	an, facts := groupFleet(n, false)
	an, facts = an[1:], facts[1:]
	for i := range facts {
		facts[i].Capabilities = append(facts[i].Capabilities, agentproto.CapHostLaunch, agentproto.CapHostDeviceLast)
	}
	return an, facts
}

func groupHostOptions(p core.Profile, weights []int) map[string]string {
	o := groupOptions(p, weights)
	delete(o, "host")
	o["host_from_group"] = "true"
	o["figures_digests"] = vulkan + "=build:b1"
	return o
}

// Whichever 3 of 5 nodes are free, they get the host's part and the two
// workers', and the plan is the same but for the node ids.
func TestGroupHostAnyFreeNodes(t *testing.T) {
	p := twinProfile(t)
	want, subsets := "", 0
	for _, busy := range []string{"held", "full", "paused"} {
		for skip := 0; skip < 32; skip++ {
			_, facts := hostingFleet(5)
			var free []string
			for i := range facts {
				if skip>>i&1 == 0 {
					free = append(free, facts[i].ID)
					continue
				}
				switch busy {
				case "held":
					facts[i].HeldBy, facts[i].FreeDeviceMiB, facts[i].FreeRAMMiB = "other", 100, 100
				case "full":
					facts[i].FreeDeviceMiB, facts[i].FreeDeviceMiBIfEvicted = 4900, 4900 // 5000 needed
				default:
					facts[i].NotNow = "paused by an operator"
				}
			}
			if len(free) != 3 {
				continue
			}
			pl, err := runGroup(t, groupHostOptions(p, evenSplit), &scriptHost{nodes: facts, eng: llamaEngine(t)})
			if err != nil {
				t.Fatalf("%s, free %v: %v", busy, free, err)
			}
			got := planNodes(pl)
			slices.Sort(got)
			if !slices.Equal(got, free) {
				t.Errorf("%s: nodes %v, want %v", busy, got, free)
			}
			if !pl.Roles[0].Serves || pl.Roles[0].Program != "llama-server" {
				t.Errorf("the first role is not the host: %+v", pl.Roles[0])
			}
			if s := shapeOf(t, pl); want == "" {
				want = s
			} else if s != want {
				t.Errorf("%s, free %v: another plan shape\n%s\n%s", busy, free, s, want)
			}
			subsets++
		}
	}
	if subsets != 30 {
		t.Fatalf("%d subsets", subsets)
	}
}

// Which node hosts, and which never.
func TestGroupHostPicks(t *testing.T) {
	p := twinProfile(t)
	cannot := func(f *script.NodeFacts) { f.Capabilities = []string{agentproto.CapGenericLaunch} }
	room := func(f *script.NodeFacts, mib int64) { f.FreeDeviceMiB, f.FreeDeviceMiBIfEvicted = mib, mib }
	for _, c := range []struct {
		name  string
		facts func(f []script.NodeFacts)
		opts  func(o map[string]string)
		want  []string // host, w1, w2; nil: no plan
		says  string
	}{
		{name: "all free", want: []string{"zone-1", "zone-3", "zone-2"}},
		{name: "a node that cannot host is a worker", facts: func(f []script.NodeFacts) { cannot(&f[0]) }, want: []string{"zone-2", "zone-3", "zone-1"}},
		{name: "the only host is kept for the host's part", facts: func(f []script.NodeFacts) { cannot(&f[1]); cannot(&f[2]); cannot(&f[3]) },
			want: []string{"zone-1", "zone-3", "zone-2"}},
		{name: "no generic launches", facts: func(f []script.NodeFacts) { f[0].Capabilities = f[0].Capabilities[1:] }, want: []string{"zone-2", "zone-4", "zone-3"}},
		{name: "a full node hosts nothing", facts: func(f []script.NodeFacts) { room(&f[0], 4999) }, want: []string{"zone-2", "zone-4", "zone-3"}},
		{name: "paused", facts: func(f []script.NodeFacts) { f[0].NotNow = "paused by an operator" }, want: []string{"zone-2", "zone-4", "zone-3"}},
		{name: "no_auto", facts: func(f []script.NodeFacts) { f[0].NoAuto = true }, want: []string{"zone-2", "zone-4", "zone-3"}},
		{name: "another platform", facts: func(f []script.NodeFacts) { f[0].Platform = cuda }, want: []string{"zone-2", "zone-4", "zone-3"}},
		{name: "a held node waits for the free ones", facts: func(f []script.NodeFacts) { f[0].HeldBy = "x" }, want: []string{"zone-2", "zone-4", "zone-3"}},
		{name: "another memory kind", facts: func(f []script.NodeFacts) { f[0].SharedMemory = false },
			opts: func(o map[string]string) { o["group_shared_memory"] = "true" }, want: []string{"zone-2", "zone-4", "zone-3"}},
		{name: "a roomy node goes to a worker when the host fits a smaller one", facts: func(f []script.NodeFacts) {
			room(&f[2], 5050) // the host needs 5000, the workers 5100 and 5200
			f[3].HeldBy = "x"
		}, want: []string{"zone-3", "zone-2", "zone-1"}},
		{name: "one instance goes rather than two", facts: func(f []script.NodeFacts) {
			f[0].HeldBy, f[1].HeldBy, f[2].HeldBy, f[3].HeldBy = "x", "y", "y", "y"
		}, want: []string{"zone-2", "zone-4", "zone-3"}},
		{name: "an older agent does not host while others can", facts: func(f []script.NodeFacts) { f[0].Capabilities = f[0].Capabilities[:2] },
			want: []string{"zone-2", "zone-3", "zone-1"}},
		{name: "another device name does not host", facts: func(f []script.NodeFacts) {
			f[1].Devices = []script.Device{{Kind: "vulkan", Name: "Vulkan1", TotalMiB: 16000, FreeMiB: 14000}}
			f[0].HeldBy = "x"
		}, want: []string{"zone-3", "zone-4", "zone-2"}},
		{name: "one node short", facts: func(f []script.NodeFacts) { f[0].NotNow = "offline"; room(&f[1], 100) }, says: "2 of the 3 nodes needed on platform " + vulkan},
		{name: "nobody has room for the host's part", opts: func(o map[string]string) { o["device_mib_1"] = "12001" },
			says: "none is left with room for the host's part of device 12001 MiB"},
		{name: "nobody can host", facts: func(f []script.NodeFacts) {
			for i := range f {
				cannot(&f[i])
			}
		}, says: "no node on platform " + vulkan + " that takes new load now can host"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, facts := hostingFleet(4)
			if c.facts != nil {
				c.facts(facts)
			}
			opts := groupHostOptions(p, evenSplit)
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
			if got := planNodes(pl); !slices.Equal(got, c.want) {
				t.Errorf("parts on %v, want %v", got, c.want)
			}
		})
	}
}

// evict = False: only free nodes, for the host's part and the others.
func TestPickNodesFreeOnly(t *testing.T) {
	src := func(first string) string {
		return `load("@llama//llama.star", "pick_nodes")

def plan(req, fleet):
    e = engine("llama")
    needs = [mem(device_mib = 5000), mem(device_mib = 6000)]
    ns = pick_nodes(fleet, e, needs, "` + vulkan + `", evict = False` + first + `)
    return plan([role(ns[i], e, program = ["llama-server", "rpc-server"][i], name = ["host", "w1"][i], needs = needs[i], serves = i == 0) for i in range(2)], api = "chat")
`
	}
	for _, first := range []string{"", ", first = fleet.nodes()"} {
		_, facts := hostingFleet(3)
		facts[0].HeldBy = "x"
		pl, err := script.Run(t.Context(), src(first), groupRequest(nil), &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		if got := planNodes(pl); slices.Contains(got, "zone-1") {
			t.Errorf("%q: picked %v with a held node", first, got)
		}
		facts[1].HeldBy = "x"
		_, err = script.Run(t.Context(), src(first), groupRequest(nil), &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
		if err == nil || !strings.Contains(err.Error(), "1 of the 2 nodes needed") {
			t.Errorf("%q: one free node: %v, want a wait", first, err)
		}
	}
}

// exclude also holds for the first need's own nodes.
func TestPickNodesExcludeWithFirst(t *testing.T) {
	src := `load("@llama//llama.star", "pick_nodes")

def plan(req, fleet):
    e = engine("llama")
    needs = [mem(device_mib = 5000), mem(device_mib = 6000)]
    ns = pick_nodes(fleet, e, needs, "` + vulkan + `", exclude = [fleet.node("zone-1")], first = fleet.nodes())
    return plan([role(ns[i], e, program = ["llama-server", "rpc-server"][i], name = ["host", "w1"][i], needs = needs[i], serves = i == 0) for i in range(2)], api = "chat")
`
	_, facts := hostingFleet(3)
	pl, err := script.Run(t.Context(), src, groupRequest(nil), &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got := planNodes(pl); slices.Contains(got, "zone-1") || len(got) != 2 {
		t.Errorf("picked %v with zone-1 excluded", got)
	}
}

// The host's part follows the hosts' peaks on any node of the group.
func TestGroupHostFollowsPeaks(t *testing.T) {
	p := twinProfile(t)
	_, facts := hostingFleet(5)
	facts[4].HeldBy = "other" // never picked here
	base := &scriptHost{nodes: facts, eng: llamaEngine(t)}
	opts := groupHostOptions(p, evenSplit)
	first, err := runGroup(t, opts, base)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		rows map[string]string
		want []int64
	}{
		{"a host's peak on a node that is not picked", map[string]string{"zone-5": `{"role": "host", "cycle_peak_mib": 6500}`}, []int64{6500, 5100, 5200}},
		{"the highest of several", map[string]string{"zone-1": `{"role": "host", "cycle_peak_mib": 6100}`, "zone-2": `{"role": "host", "cycle_peak_mib": 6700}`,
			"zone-3": `{"role": "host", "cycle_peak_mib": 6200}`}, []int64{6700, 5100, 5200}},
		{"a worker's peak is the workers'", map[string]string{"zone-1": `{"role": "w1", "cycle_peak_mib": 7000}`}, []int64{5000, 7000, 7000}},
	} {
		h := &measuringHost{scriptHost: base, rows: map[string]string{}}
		for n, r := range c.rows {
			h.rows[first.MeasureKey+"|"+n+"|llama|build:b1"] = r
		}
		pl, err := runGroup(t, opts, h)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []int64
		for _, r := range pl.Roles {
			got = append(got, r.Needs.DeviceMiB)
		}
		if !slices.Equal(got, c.want) || pl.MeasureKey != first.MeasureKey {
			t.Errorf("%s: needs %v, want %v (same key: %v)", c.name, got, c.want, pl.MeasureKey == first.MeasureKey)
		}
	}
}

// The launches of a shape hosted in the group are the built-in path's, with
// workers and without.
func TestGroupHostMatchesGo(t *testing.T) {
	cases, _ := profileCases(t)
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	eng := llamaEngine(t)
	var d diffs
	launches := 0
	for _, c := range cases {
		if c.p.HostDeviceFirst {
			continue
		}
		src := groupScript(t, c.cfg)
		for _, weights := range [][]int{evenSplit, {60, 40}, {1, 30, 30}, {20, 20, 20, 20, 20}, {100}} {
			for _, lastCap := range []bool{true, false} {
				an, facts := hostingFleet(6)
				facts[0].HeldBy = "other"
				if !lastCap {
					for i := range facts {
						facts[i].Capabilities = facts[i].Capabilities[:2]
					}
				}
				where := fmt.Sprintf("%s | %v | host_device_last %v", c, weights, lastCap)
				nodeOf, addrOf := map[string]agentrender.Node{}, map[string]string{}
				for _, a := range an {
					nodeOf[a.ID], addrOf[a.ID] = a, fmt.Sprintf("%s:%d", a.Bind, agentrender.Port)
					if err := root.ModelFile(a.ID, c.p.Model); err != nil {
						t.Fatal(err)
					}
				}
				h := &scriptHost{nodes: facts, eng: eng}
				req := groupRequest(groupHostOptions(c.p, weights))
				plan, err := script.Run(t.Context(), src, req, h, script.Limits{})
				if err != nil {
					t.Fatalf("%s: %v", where, err)
				}
				reqs, err := scriptRequests(src, req, h, addrOf)
				if err != nil {
					t.Fatalf("%s: %v", where, err)
				}
				ids := planNodes(plan)
				pl := core.Placement{Host: core.NodeID(ids[0]), TensorSplit: slices.Clone(weights)}
				if len(weights) == 1 {
					pl.TensorSplit = nil
				}
				for _, id := range ids {
					n := llamacases.Remote(id, 0, 12000)
					n.Addr = addrOf[id]
					pl.Nodes = append(pl.Nodes, n)
				}
				hreq, wreqs := goSplitRequests(c.p, pl, c.cfg, 40, lastCap)
				for i, id := range ids {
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
	t.Logf("%d launches started on both paths", launches)
	if launches < 3000 {
		t.Fatalf("%d launches compared: the test's input shrank", launches)
	}
	d.report(t, 12000)
}

func TestGroupHostOptions(t *testing.T) {
	p := twinProfile(t)
	for _, c := range []struct {
		name string
		opts func(map[string]string)
		says string
	}{
		{"both", func(o map[string]string) { o["host"] = "zone-1" }, "give host or host_from_group: true, not both"},
		{"neither", func(o map[string]string) { o["host_from_group"] = "false" }, "option host is required"},
		{"figures of another build", func(o map[string]string) { o["figures_digests"] = vulkan + "=build:b0" }, remake},
	} {
		_, facts := hostingFleet(4)
		opts := groupHostOptions(p, evenSplit)
		c.opts(opts)
		if _, err := runGroup(t, opts, &scriptHost{nodes: facts, eng: llamaEngine(t)}); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want an error saying %q", c.name, err, c.says)
		}
	}
	// one node, no timeout given: the Go formula, for the whole model
	_, facts := hostingFleet(2)
	opts := groupHostOptions(p, []int{100})
	delete(opts, "ready_timeout_s")
	pl, err := runGroup(t, opts, &scriptHost{nodes: facts, eng: llamaEngine(t)})
	if err != nil || len(pl.Roles) != 1 || pl.ReadyTimeoutS != 120 || strings.Contains(strings.Join(pl.Roles[0].Args, " "), "--rpc") {
		t.Errorf("one node: %v, %+v", err, pl)
	}
}
