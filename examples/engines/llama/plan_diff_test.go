package llama_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
)

// The plan-level differential: a kind: llama profile hosted on a node
// (host: node, or chosen by auto_host) against a kind: script profile that
// calls the library's hosted_roles with the same profile, settings and
// placement. Both are turned into launch requests the way the scheduler
// does and run through the real agent launch manager of each node; the
// program, argv and environment each node would start must be identical.

// envShow, set to <placement>/<profile>/<variant> (for example
// 4-host-node-rpc/plain/configured), logs both paths' launches of that case.
const envShow = "LLAMA_DIFF_SHOW"

// apiKey is every launch's key (the scheduler makes a new one per launch;
// both paths only ever write it to a key file).
const apiKey = "diffkeydiffkeydiffkey0123"

// goHostRequests is what the scheduler sends for a load of p on pl with
// its host on pl.Nodes[0] (pl.Host): the host launch of hostnode.go
// hostSpec / pool StartHost and the worker launches of pool workers.go.
// hostLast is deviceorder.go outputHostOf with an agent that advertises
// host_device_last: wanted, a split, the host's share above 1/(n_layer+1)
// (nLayer nil: the model's layer count could not be read; 0: no sizer).
func goHostRequests(p core.Profile, pl core.Placement, cfg *config.Config, nLayer *int) (host agentproto.LaunchRequest, workers []agentproto.LaunchRequest) {
	e := engine.For(p)
	spec := &agentproto.HostSpec{Model: p.Model, Ctx: p.Ctx, Parallel: max(p.Parallel, 1), Workers: []string{}, TensorSplit: []float64{},
		ExtraArgs: engine.HostLaunchArgs(e, p, instance.HostOptionsFromConfig(cfg)), RPCFileLoad: agentproto.RPCFileLoadOff, APIKey: apiKey}
	if cfg.Defaults.WorkerModelDir {
		spec.RPCFileLoad = agentproto.RPCFileLoadRequired
	}
	spec.StrictFileLoad = spec.RPCFileLoad == agentproto.RPCFileLoadRequired
	for _, n := range pl.Nodes[1:] {
		spec.Workers = append(spec.Workers, n.Addr)
	}
	fr := engine.SplitFractions(e, p, pl)
	if len(pl.Nodes) > 1 {
		spec.TensorSplit = append(spec.TensorSplit, fr...)
	}
	if p.Kind == core.KindLlama && len(pl.Nodes) >= 2 && engine.WantHostDeviceLast(e, p, cfg.Defaults.HostDeviceFirst) && fr[0] > 0 {
		switch {
		case nLayer == nil:
		case *nLayer <= 0:
			spec.HostDeviceLast = true
		default:
			spec.HostDeviceLast = fr[0] > 1/float64(*nLayer+1)
		}
	}
	host = agentproto.LaunchRequest{LaunchID: "ln-diff", Role: agentproto.RoleHost, Label: p.Model, Host: spec}
	for range pl.Nodes[1:] {
		workers = append(workers, agentproto.LaunchRequest{LaunchID: "ln-diff", Role: agentproto.RoleWorker, Label: p.Model,
			Worker: &agentproto.WorkerSpec{ModelDir: cfg.Defaults.WorkerModelDir, ExtraArgs: []string{}}})
	}
	return host, workers
}

// goFiles is the model files the Go path makes a node's launch need: the
// host's model (HostSpec.Model, pool hostnode), a worker's only when it
// gets the model dir (pool workers.go WorkerSpec.ModelDir =
// worker_model_dir; agent/launch/manager.go needShare).
func goFiles(p core.Profile, host bool, cfg *config.Config) []string {
	if host || cfg.Defaults.WorkerModelDir {
		return []string{p.Model}
	}
	return []string{}
}

// scriptHost is the script runtime's view of the fake fleet.
type scriptHost struct {
	nodes []script.NodeFacts
	eng   script.Engine
	// files are the catalog's files by path, in bytes; nil: every file
	// exists at 4096 MiB.
	files map[string]int64
}

func (h *scriptHost) Nodes() []script.NodeFacts { return h.nodes }
func (h *scriptHost) Engines() script.Engines   { return h }
func (h *scriptHost) Engine(name, build string) (script.Engine, bool) {
	if name != h.eng.Name || (build != "" && build != h.eng.Build) {
		return script.Engine{}, false
	}
	return h.eng, true
}
func (h *scriptHost) FileSize(rel string) (int64, bool) {
	if h.files == nil {
		return 4096 << 20, true
	}
	n, ok := h.files[rel]
	return n, ok
}
func (h *scriptHost) Probe(context.Context, string, string, string, []string) ([]byte, error) {
	return nil, errors.New("no probes here")
}

func llamaEngine(t *testing.T) script.Engine {
	t.Helper()
	lib, err := os.ReadFile(libPath)
	if err != nil {
		t.Fatal(err)
	}
	files := []string{"llama-server", "rpc-server"}
	return script.Engine{Name: "llama", Build: "b1", Runtime: "program",
		Platforms: map[string][]string{"linux-x86_64-vulkan": files, "linux-x86_64-cuda": files},
		Lib:       map[string][]byte{"llama.star": lib}}
}

// fleetOf is pl's nodes as agents (alternating shared-memory Vulkan and
// discrete CUDA nodes, starting with the kind sharedFirst says) and as the
// script sees them.
func fleetOf(pl core.Placement, sharedFirst bool) ([]agentrender.Node, []script.NodeFacts) {
	var an []agentrender.Node
	var facts []script.NodeFacts
	for i, n := range pl.Nodes {
		shared := (i%2 == 0) == sharedFirst
		a := agentrender.Node{ID: string(n.ID), Bind: fmt.Sprintf("198.51.100.%d", 10+i)}
		f := script.NodeFacts{ID: string(n.ID), Name: string(n.ID), FreeDeviceMiB: int64(n.BudgetMiB), FreeRAMMiB: 30000,
			Capabilities: []string{agentproto.CapGenericLaunch}}
		if shared {
			a.Device = agentproto.Device{Name: "Vulkan0", Backend: agentproto.BackendVulkan, TotalMiB: 16000, FreeMiB: 14000, SharesSystemMemory: true}
			f.Platform, f.SharedMemory, f.TotalDeviceMiB = "linux-x86_64-vulkan", true, 16000
		} else {
			a.Device = agentproto.Device{Name: "CUDA0", Backend: "cuda", TotalMiB: 24576, FreeMiB: 24000}
			a.CUDA, a.LibraryPath = true, "/opt/llama/lib"
			f.Platform, f.TotalDeviceMiB = "linux-x86_64-cuda", 24576
		}
		f.Devices = []script.Device{{Kind: a.Device.Backend, Name: a.Device.Name, TotalMiB: a.Device.TotalMiB, FreeMiB: a.Device.FreeMiB}}
		an = append(an, a)
		facts = append(facts, f)
	}
	return an, facts
}

// hostedScript is the profile script of one case: the profile, settings and
// placement as literals, and hosted_roles.
func hostedScript(p core.Profile, cfg *config.Config, pl core.Placement, nLayer *int) string {
	nl := "None"
	if nLayer != nil {
		nl = fmt.Sprint(*nLayer)
	}
	return fmt.Sprintf(`load("@llama//llama.star", "hosted_roles")

PROF = %s
CL = %s
PL = %s

def plan(req, fleet):
    e = engine("llama")
    model = files.path(PROF["model"])
    return plan(hosted_roles(e, fleet, PROF, CL, PL, model, n_layer = %s), api = "chat")
`, literal(profDict(p)), literal(clDict(cfg)), literal(plDict(pl)), nl)
}

// scriptRequests runs the script for req and turns its plan into launch requests
// as the scheduler does (script.go genericSpec, fillAddrs): {addr:<role>}
// becomes the address of the node that runs that role, which is what its
// agent reports (the node's address and the launch's port). The result is
// keyed by node id.
func scriptRequests(src string, req script.Request, h *scriptHost, addrOf map[string]string) (map[string]agentproto.LaunchRequest, error) {
	pl, err := script.Run(context.Background(), src, req, h, script.Limits{})
	if err != nil {
		return nil, err
	}
	byName := map[string]string{}
	for _, r := range pl.Roles {
		byName[r.Name] = addrOf[r.Node]
	}
	fill := func(s string) string {
		for name, a := range byName {
			s = strings.ReplaceAll(s, "{addr:"+name+"}", a)
		}
		return s
	}
	out := map[string]agentproto.LaunchRequest{}
	for _, r := range pl.Roles {
		g := agentproto.GenericSpec{Engine: r.Engine, Build: r.Build, Runtime: r.Runtime, Program: r.Program,
			Env: map[string]string{}, HealthPath: r.Health, APIKey: apiKey, Files: append([]string{}, pl.FilesOf(r)...),
			ExpectMiB: r.Needs.DeviceMiB, ExpectRAMMiB: r.Needs.RAMMiB}
		if g.HealthPath == "" && r.Serves {
			g.HealthPath = pl.Health
		}
		for _, a := range r.Args {
			g.Args = append(g.Args, fill(a))
		}
		for k, v := range r.Env {
			g.Env[k] = fill(v)
		}
		out[r.Node] = agentproto.LaunchRequest{LaunchID: "ln-diff", Role: agentproto.RoleEngine, Label: "p", Generic: &g}
	}
	return out, nil
}

// hostedPlacements are the placements a host on a node can have: no local
// node, the host first.
func hostedPlacements() []llamacases.Placement {
	var out []llamacases.Placement
	for _, pc := range placements() {
		if len(pc.Placement.Nodes) == 0 {
			continue
		}
		local := false
		for _, n := range pc.Placement.Nodes {
			local = local || n.Local || n.Addr == ""
		}
		if local {
			continue
		}
		pc.Placement.Host = pc.Placement.Nodes[0].ID
		out = append(out, pc)
	}
	return out
}

func intp(n int) *int { return &n }

// TestHostedPlanMatchesGo is the plan-level differential.
func TestHostedPlanMatchesGo(t *testing.T) {
	cases, skipped := profileCases(t)
	eng := llamaEngine(t)
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	var d diffs
	filesCompared := 0
	filesKinds := map[string]int{} // whose files were compared
	refusedBoth := map[string]int{}
	// outcomes counts the launches whose outcome both paths agree on
	outcomes := map[string]int{}
	draft := map[string]int{} // launches started alike per draft profile (draft_test.go)
	layers := []*int{intp(40), intp(0), nil}
	for ci, c := range cases {
		for pi, pc := range hostedPlacements() {
			pl := pc.Placement
			nLayer := layers[(ci+pi)%len(layers)]
			an, facts := fleetOf(pl, (ci+pi)%2 == 0)
			where := fmt.Sprintf("%s | %s | n_layer %v", c, pc.Name, deref(nLayer))
			// every node's worker address is the one its agent reports: its
			// address and the launch's port (the same on both paths here)
			pl.Nodes = append([]core.PlacedNode(nil), pl.Nodes...)
			addrOf := map[string]string{}
			for i, n := range pl.Nodes {
				pl.Nodes[i].Addr = fmt.Sprintf("%s:%d", an[i].Bind, agentrender.Port)
				addrOf[string(n.ID)] = pl.Nodes[i].Addr
				if err := root.ModelFile(an[i].ID, c.p.Model); err != nil {
					t.Fatal(err)
				}
			}

			// the Go path
			hreq, wreqs := goHostRequests(c.p, pl, c.cfg, nLayer)
			want := map[string]agentrender.Started{}
			wantRef := map[string]string{}
			for i, a := range an {
				req := hreq
				if i > 0 {
					req = wreqs[i-1]
				}
				st, ref := root.Launch(a, req)
				want[a.ID], wantRef[a.ID] = st, ref
			}

			// the script path
			reqs, err := scriptRequests(hostedScript(c.p, c.cfg, pl, nLayer), script.Request{Profile: "p", Model: "p"}, &scriptHost{nodes: facts, eng: eng}, addrOf)
			if err != nil {
				// the script refused the load: the Go path must have been
				// refused by an agent with the same message
				var msgs []string
				for _, a := range an {
					if wantRef[a.ID] != "" {
						msgs = append(msgs, wantRef[a.ID])
					}
				}
				se := err.(*script.Error)
				if se.Kind != script.KindFail || len(msgs) == 0 || !strings.HasSuffix(msgs[0], ": "+se.Msg) {
					d.check(where, "refusal", strings.Join(msgs, "; "), err.Error())
				} else {
					d.n++
					refusedBoth[se.Msg]++
				}
				continue
			}
			for _, a := range an {
				req, ok := reqs[a.ID]
				if !ok {
					d.check(where, "role on "+a.ID, "a launch", "none")
					continue
				}
				st, ref := root.Launch(a, req)
				wantOut, gotOut := outcome(want[a.ID], wantRef[a.ID]), outcome(st, ref)
				d.check(where+" | "+a.ID, "outcome", wantOut, gotOut)
				if wantOut == gotOut {
					outcomes[gotOut]++
					if gotOut == started && isDraft(c) {
						draft[c.name]++
					}
				}
				if os.Getenv(envShow) == pc.Name+"/"+c.name+"/"+c.variant {
					t.Logf("%s on %s:\n go     %s %q %q %s\n script %s %q %q %s", pc.Name, a.ID, want[a.ID].Program, want[a.ID].Args, want[a.ID].Env, wantRef[a.ID], st.Program, st.Args, st.Env, ref)
				}
				d.check(where+" | "+a.ID, "refusal", wantRef[a.ID], ref)
				d.check(where+" | "+a.ID, "program", want[a.ID].Program, st.Program)
				d.check(where+" | "+a.ID, "argv", want[a.ID].Args, st.Args)
				d.check(where+" | "+a.ID, "env", want[a.ID].Env, st.Env)
				// the model files the launch is sent: the Go host needs the
				// model (HostSpec.Model), a Go worker the model source only
				// with worker_model_dir (WorkerSpec.ModelDir); a script
				// launch names the files it needs (GenericSpec.Files)
				d.check(where+" | "+a.ID, "files", goFiles(c.p, a.ID == string(pl.Host), c.cfg), req.Generic.Files)
				filesCompared++
				switch {
				case a.ID == string(pl.Host):
					filesKinds["host"]++
				case c.cfg.Defaults.WorkerModelDir:
					filesKinds["worker, model dir"]++
				default:
					filesKinds["worker, no model dir"]++
				}
			}
			if len(reqs) != len(an) {
				d.check(where, "roles", len(an), len(reqs))
			}
		}
	}
	t.Logf("%d profile x variant cases, launch outcomes alike %v, plans refused alike %v, launches whose files were compared %d %v; skipped %v",
		len(cases), outcomes, refusedBoth, filesCompared, filesKinds, skipped)
	for _, k := range []string{"host", "worker, model dir", "worker, no model dir"} {
		if filesKinds[k] == 0 {
			t.Fatalf("no launch of a %s had its files compared", k)
		}
	}
	if least := 3772; filesCompared < least {
		t.Fatalf("%d launches had their files compared, want at least %d: the test's input shrank", filesCompared, least)
	}
	// every launch not refused on both paths must have started on both
	if n := outcomes[startedNothing]; n > 0 {
		t.Fatalf("%d launches started nothing on either path", n)
	}
	requireDraftCompared(t, draft, 82)
	// what the committed fixtures give: a smaller number means cases vanished
	if least := 4756; outcomes[started] < least {
		t.Fatalf("%d launches started on both paths, want at least %d: the test's input shrank", outcomes[started], least)
	}
	d.report(t, 23780)
}

// The outcome of one launch on one path.
const (
	started        = "started"
	refused        = "refused"
	startedNothing = "started nothing"
)

func outcome(st agentrender.Started, refusal string) string {
	switch {
	case refusal != "":
		return refused
	case len(st.Args) > 0:
		return started
	}
	return startedNothing
}

func deref(p *int) any {
	if p == nil {
		return "None"
	}
	return *p
}
