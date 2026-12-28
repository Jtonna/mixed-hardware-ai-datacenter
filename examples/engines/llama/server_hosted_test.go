package llama_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
)

// profiles/server_hosted.star, the script twin of a kind: llama profile
// with host: server and force_nodes, against the Go path: for every
// profile of the committed fixtures under every settings variant, on every
// shape below, llama-server on the scheduler's machine (Go: LaunchArgs and
// ChildEnv of the local child; script: its role rendered by the local
// launcher) and each node's rpc-server (through the real agent launch
// manager) must start the same program with the same argv and env.

const serverHostedPath = "profiles/server_hosted.star"

// serverPlat is the scheduler machine's platform in these tests.
const serverPlat = "scheduler-test"

// serverShape is one host: server placement: the forced nodes in order and
// their tensor_split (nil for one node). gpu: the nodes alternate with
// discrete GPUs, starting with a shared-memory node.
type serverShape struct {
	name    string
	nodes   int
	weights []int
	gpu     bool
}

// serverShapes: the shapes of the host: server profiles in production (one
// node; 2, 3 and 6 shared-memory nodes with their weights), and edges.
var serverShapes = []serverShape{
	{"1-shared", 1, nil, false},
	{"2-shared-50-50", 2, []int{50, 50}, false},
	{"3-shared-33-33-34", 3, []int{33, 33, 34}, false},
	{"3-shared-34-33-33", 3, []int{34, 33, 33}, false},
	{"6-shared-17-17-17-17-16-16", 6, []int{17, 17, 17, 17, 16, 16}, false},
	{"1-gpu", 1, nil, true},
	{"3-weight-0", 3, []int{0, 1, 1}, false},
	{"4-mixed", 4, []int{40, 20, 20, 20}, true},
}

// serverScript is server_hosted.star with its CL table's settings set to
// cfg's (models_dir stays MODELS: the local launcher's models folder).
func serverScript(t *testing.T, cfg *config.Config) string {
	t.Helper()
	b, err := os.ReadFile(serverHostedPath)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if cfg == nil {
		return src
	}
	cl := clDict(cfg)
	var out []string
	in := false
	for _, line := range strings.Split(src, "\n") {
		switch {
		case line == "CL = {":
			in = true
		case line == "}":
			in = false
		case in:
			k, _, ok := strings.Cut(strings.TrimSpace(line), ":")
			if k = strings.Trim(k, `"`); ok && k != "models_dir" {
				v, found := clValue(cl, k)
				if !found {
					t.Fatalf("CL key %s is not a setting", k)
				}
				line = fmt.Sprintf("    %q: %s,", k, literal(v))
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func clValue(cl kv, k string) (any, bool) {
	for _, e := range cl {
		if e.k == k {
			return e.v, true
		}
	}
	return nil, false
}

// serverFleet is shape s as Go's placement (the forced nodes, no local
// node, no host on a node) and as agents and script facts, the scheduler's
// machine last among the facts.
func serverFleet(s serverShape) (core.Placement, []agentrender.Node, []script.NodeFacts, map[string]string) {
	pl := core.Placement{TensorSplit: slices.Clone(s.weights)}
	for i := range s.nodes {
		pl.Nodes = append(pl.Nodes, llamacases.Remote(fmt.Sprintf("node-%c", 'a'+i), 11+i, 12000))
	}
	an, facts := fleetOf(pl, true)
	if !s.gpu {
		for i := 1; i < len(an); i++ {
			one := core.Placement{Nodes: []core.PlacedNode{pl.Nodes[i]}}
			a, f := fleetOf(one, true)
			a[0].Bind = an[i].Bind
			an[i], facts[i] = a[0], f[0]
		}
	} else if s.nodes == 1 {
		one := core.Placement{Nodes: pl.Nodes}
		an, facts = fleetOf(one, false)
	}
	addrOf := map[string]string{}
	for i := range pl.Nodes {
		pl.Nodes[i].Addr = fmt.Sprintf("%s:%d", an[i].Bind, agentrender.Port)
		addrOf[string(pl.Nodes[i].ID)] = pl.Nodes[i].Addr
		facts[i].LinkMBs = 100
	}
	facts = append(facts, script.NodeFacts{ID: "scheduler", Name: "scheduler", Platform: serverPlat, Local: true, FreeDeviceMiB: 0, FreeRAMMiB: 30000})
	return pl, an, facts, addrOf
}

// serverOptions are the twin's options for p on shape s.
func serverOptions(p core.Profile, s serverShape) map[string]string {
	o := singleOptions(p, 0)
	delete(o, "node")
	delete(o, "device_mib")
	o["host_ram_mib"] = "1536"
	for i := range s.nodes {
		o[fmt.Sprintf("node_%d", i+1)] = fmt.Sprintf("node-%c", 'a'+i)
		o[fmt.Sprintf("device_mib_%d", i+1)] = strconv.Itoa(3000 + 100*i)
		if s.weights != nil {
			o[fmt.Sprintf("weight_%d", i+1)] = strconv.Itoa(s.weights[i])
		}
	}
	return o
}

// serverEngine is the llama engine with the scheduler machine's platform
// (llama-server only), and the same build as a store package, with the
// local launcher that renders its roles.
func serverEngine(t *testing.T, cfg *config.Config) (script.Engine, *scheduler.LocalLaunch) {
	t.Helper()
	eng := llamaEngine(t)
	eng.Platforms[serverPlat] = []string{"llama-server"}
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "llama", Build: "b1", Platforms: map[string]map[string][]byte{
		serverPlat: {"llama-server": []byte("not run")}}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(t.TempDir())
	ref, err := st.Import(src)
	if err != nil {
		t.Fatal(err)
	}
	ll := &scheduler.LocalLaunch{Engines: st, Platform: serverPlat, Allowed: map[enginestore.Ref]string{},
		ModelsDir: cfg.ModelsDir, FilePath: func(rel string) (string, bool) { return filepath.Join(cfg.ModelsDir, rel), true }}
	if e, ok := scheduler.LocalEntry(st, ref, serverPlat); ok {
		_, ll.Allowed[ref], _ = strings.Cut(e, "@")
	}
	return eng, ll
}

func TestServerHostedMatchesGo(t *testing.T) {
	cases, skipped := profileCases(t)
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	var d diffs
	hosts, workers, refusedAlike := 0, 0, 0
	lls := map[*config.Config]*scheduler.LocalLaunch{}
	var eng script.Engine
	for _, c := range cases {
		ll, ok := lls[c.cfg]
		if !ok {
			eng, ll = serverEngine(t, c.cfg)
			lls[c.cfg] = ll
		}
		for _, s := range serverShapes {
			pl, an, facts, addrOf := serverFleet(s)
			where := fmt.Sprintf("%s | %s", c, s.name)
			for _, a := range an {
				if err := root.ModelFile(a.ID, c.p.Model); err != nil {
					t.Fatal(err)
				}
			}
			p := c.p
			p.Host, p.TensorSplit = core.HostServer, slices.Clone(s.weights)
			e := engine.For(p)
			argv, goErr := e.LaunchArgs(p, pl, 41000, instance.OptionsFromConfig(c.cfg))
			reqs, err := scriptRequests(serverScript(t, c.cfg), script.Request{Profile: "twin", Model: "twin", Options: serverOptions(p, s)},
				&scriptHost{nodes: facts, eng: eng}, addrOf)
			if goErr != nil || err != nil {
				if goErr != nil && err != nil && strings.Contains(err.Error(), goErr.Error()) {
					refusedAlike++
				} else {
					d.check(where, "refusal", llamacases.ErrText(goErr), llamacases.ErrText(err))
				}
				continue
			}
			if len(reqs) != len(an)+1 {
				d.check(where, "roles", len(an)+1, len(reqs))
				continue
			}
			// llama-server on the scheduler's machine
			h := *reqs["scheduler"].Generic
			out, err := ll.Render(h, 41000, "/keys/1-host.key")
			if err != nil {
				d.check(where+" | host", "render", "", err.Error())
				continue
			}
			want := append([]string(nil), e.ChildEnv(p, pl)...)
			sort.Strings(want)
			d.check(where+" | host", "program", "llama-server", filepath.Base(out.Argv[0]))
			d.check(where+" | host", "argv after the program", argv[1:], out.Argv[1:])
			d.check(where+" | host", "env", want, out.Env)
			d.check(where+" | host", "ram need", int64(1536), h.ExpectRAMMiB)
			d.check(where+" | host", "device need", int64(0), h.ExpectMiB)
			d.check(where+" | host", "files", goFiles(p, true, c.cfg), h.Files)
			if slices.Equal(argv[1:], out.Argv[1:]) {
				hosts++
			}
			// rpc-server on each node, as pool workers.go asks for it
			for i, a := range an {
				wreq := agentproto.LaunchRequest{LaunchID: "ln-diff", Role: agentproto.RoleWorker, Label: p.Model,
					Worker: &agentproto.WorkerSpec{ModelDir: c.cfg.Defaults.WorkerModelDir, ExtraArgs: []string{}}}
				wantL, wantRef := root.Launch(a, wreq)
				gotL, ref := root.Launch(a, reqs[a.ID])
				w := fmt.Sprintf("%s | w%d", where, i+1)
				d.check(w, "refusal", wantRef, ref)
				d.check(w, "program", wantL.Program, gotL.Program)
				d.check(w, "argv", wantL.Args, gotL.Args)
				d.check(w, "env", wantL.Env, gotL.Env)
				d.check(w, "files", goFiles(p, false, c.cfg), reqs[a.ID].Generic.Files)
				if ref == "" && len(gotL.Args) > 0 && slices.Equal(wantL.Args, gotL.Args) {
					workers++
				}
			}
		}
	}
	t.Logf("%d profile x variant cases on %d shapes; host launches alike %d, worker launches alike %d, refused alike %d; skipped %v",
		len(cases), len(serverShapes), hosts, workers, refusedAlike, skipped)
	d.report(t, 18000)
	// what the committed fixtures give: fewer means cases vanished
	if hosts < 928 || workers < 2668 {
		t.Fatalf("host launches %d, worker launches %d alike: the test's input shrank", hosts, workers)
	}
}

func serverRun(t *testing.T, opts map[string]string, facts []script.NodeFacts) (script.Plan, error) {
	t.Helper()
	eng, _ := serverEngine(t, &config.Config{ModelsDir: "/models"})
	return script.Run(t.Context(), serverScript(t, nil), script.Request{Profile: "twin", Model: "twin", Options: opts},
		&scriptHost{nodes: facts, eng: eng}, script.Limits{})
}

// The plan: llama-server on the scheduler's machine serving with RAM only,
// rpc-server w1, w2, ... on the nodes in order with their needs; without
// ready_timeout_s, the Go load timeout for the placement.
func TestServerHostedPlan(t *testing.T) {
	p, s := twinProfile(t), serverShapes[2]
	pl, _, facts, _ := serverFleet(s)
	opts := serverOptions(p, s)
	delete(opts, "ready_timeout_s")
	got, err := serverRun(t, opts, facts)
	if err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, r := range got.Roles {
		roles = append(roles, fmt.Sprintf("%s %s %s serves=%v %d/%d", r.Name, r.Node, r.Program, r.Serves, r.Needs.DeviceMiB, r.Needs.RAMMiB))
	}
	want := []string{"host scheduler llama-server serves=true 0/1536", "w1 node-a rpc-server serves=false 3000/0",
		"w2 node-b rpc-server serves=false 3100/0", "w3 node-c rpc-server serves=false 3200/0"}
	if !slices.Equal(roles, want) {
		t.Fatalf("roles %q, want %q", roles, want)
	}
	p.TensorSplit = s.weights
	fr := engine.SplitFractions(engine.For(p), p, pl)
	d := instance.LoadTimeoutFor(4096<<20, instance.RemoteShares(fr, pl, func(core.NodeID) float64 { return 100 }))
	if secs := int((d + time.Second - 1) / time.Second); got.ReadyTimeoutS != secs {
		t.Fatalf("ready timeout %d s, want Go's %d s (%v)", got.ReadyTimeoutS, secs, d)
	}
	host := got.Roles[0].Args
	if i := slices.Index(host, "--rpc"); i < 0 || host[i+1] != "{addr:w1},{addr:w2},{addr:w3}" {
		t.Errorf("host argv %q: want the workers in order", host)
	}
}

// The refusals: the scheduler's machine must take launches, the nodes must
// be the workers, named once, free and with room, and the options must
// describe the placement.
func TestServerHostedRefuses(t *testing.T) {
	p, s := twinProfile(t), serverShapes[2]
	for _, c := range []struct {
		name  string
		opts  func(map[string]string)
		facts func([]script.NodeFacts) []script.NodeFacts
		says  string
	}{
		{"no scheduler's machine", nil, func(f []script.NodeFacts) []script.NodeFacts { return f[:len(f)-1] }, "and there is none"},
		{"launches off", nil, func(f []script.NodeFacts) []script.NodeFacts {
			f[len(f)-1].LaunchesOff = "the operator's allowlist is empty"
			return f
		}, "hosts on the scheduler's machine: the operator's allowlist is empty"},
		{"no nodes", func(o map[string]string) {
			for i := 1; i <= 3; i++ {
				delete(o, fmt.Sprintf("node_%d", i))
				delete(o, fmt.Sprintf("weight_%d", i))
				delete(o, fmt.Sprintf("device_mib_%d", i))
			}
		}, nil, "option node_1 is required"},
		{"one node with weights", func(o map[string]string) {
			for i := 2; i <= 3; i++ {
				delete(o, fmt.Sprintf("node_%d", i))
				delete(o, fmt.Sprintf("device_mib_%d", i))
				delete(o, fmt.Sprintf("weight_%d", i))
			}
		}, nil, "one node takes the whole model"},
		{"a weight missing", func(o map[string]string) { delete(o, "weight_3") }, nil, "weight_1 to weight_3: one per node"},
		{"a need missing", func(o map[string]string) { delete(o, "device_mib_3") }, nil, "device_mib_1 to device_mib_3: one per node"},
		{"weights add up to 0", func(o map[string]string) { o["weight_1"], o["weight_2"], o["weight_3"] = "0", "0", "0" }, nil, "the weights add up to 0"},
		{"no host RAM figure", func(o map[string]string) { delete(o, "host_ram_mib") }, nil, "option host_ram_mib is required"},
		{"a node twice", func(o map[string]string) { o["node_3"] = "node-a" }, nil, "node node-a is named twice (node_3)"},
		{"the scheduler's machine as a node", func(o map[string]string) { o["node_2"] = "scheduler" }, nil, "node_2 is the scheduler's machine"},
		{"unknown node", func(o map[string]string) { o["node_2"] = "node-z" }, nil, `no node "node-z"`},
		{"unknown option", func(o map[string]string) { o["host"] = "server" }, nil, "unknown option host"},
		{"worker held", nil, func(f []script.NodeFacts) []script.NodeFacts { f[2].HeldBy = "other"; return f }, "holds other; not evicting"},
		{"no room on a worker", nil, func(f []script.NodeFacts) []script.NodeFacts { f[1].FreeDeviceMiB = 3099; return f }, "node node-b has no room now"},
		{"another platform", nil, func(f []script.NodeFacts) []script.NodeFacts { f[1].Platform = "linux-arm64-vulkan"; return f }, "has no programs in llama build b1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, facts, _ := serverFleet(s)
			opts := serverOptions(p, s)
			if c.opts != nil {
				c.opts(opts)
			}
			if c.facts != nil {
				facts = c.facts(facts)
			}
			pl, err := serverRun(t, opts, facts)
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("got %v (roles %d), want a refusal saying %q", err, len(pl.Roles), c.says)
			}
		})
	}
}
