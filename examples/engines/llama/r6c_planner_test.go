package llama_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// leastPlanner is what the committed cases give: the floor of the check.
const leastPlanner = 1166

// plannerCL is the settings literal of a case: clDict and the settings the
// planner reads besides (the Go path's defaults section).
func plannerCL(cfg *config.Config) kv {
	d := cfg.Defaults
	return clDict(cfg).with("device_overhead_mib", d.DeviceOverheadMiB).with("host_overhead_mib", d.HostOverheadMiB).
		with("margin_measured_mib", d.MarginMeasuredMiB)
}

// projectedScript is hostedScript with each node's need measured first by
// probe_needs: llama-fit-params against helpers.
func projectedScript(p core.Profile, cfg *config.Config, pl core.Placement, nLayer *int) string {
	nl := "None"
	if nLayer != nil {
		nl = fmt.Sprint(*nLayer)
	}
	return fmt.Sprintf(`load("@llama//llama.star", "hosted_roles", "probe_needs")

PROF = %s
CL = %s
PL = %s

def plan(req, fleet):
    e = engine("llama")
    r = probe_needs(e, fleet, PROF, CL, PL, n_layer = %s)
    if r == None:
        fail("measuring")
    needs = {n["id"]: mem(device_mib = r[0][i]["total_mib"]) for i, n in enumerate(PL["nodes"])}
    return plan(hosted_roles(e, fleet, PROF, CL, PL, files.path(PROF["model"]), n_layer = %s, needs = needs), api = "chat")
`, literal(profDict(p)), literal(plannerCL(cfg)), literal(plDict(pl)), nl, nl)
}

// fitAnswerFor is a JSON answer of the fit tool for devices: model buffers
// adding up to the model's totalMiB.
func fitAnswerFor(devices []string, totalMiB int) string {
	k := len(devices)
	per := (totalMiB - 96) / k
	var ds []string
	for i, d := range devices {
		m := per
		if i == k-1 {
			m = totalMiB - 96 - per*(k-1)
		}
		ctx, comp := 100+10*i, 50+5*i
		ds = append(ds, fmt.Sprintf(`{"index":%d,"name":"%s[192.0.2.%d:50052]","kind":"gpu","backend":"RPC","model":%d,"context":%d,"compute":%d,"output":0,"self":%d,"scratch":0}`,
			i, d, 10+i, m, ctx, comp, m+ctx+comp))
	}
	return `{"schema":"potluck-fit/1","build":{"commit":"602c4ba02"},"unit":"MiB","n_ctx":8192,"type_k":"f16","type_v":"f16","flash_attn":"disabled",` +
		`"devices":[` + strings.Join(ds, ",") + `],` +
		`"host":{"name":"Host","model":96,"model_resident":96,"model_mapped_lazy":0,"context":0,"compute":20,"output":0,"self":116,"scratch":0}}`
}

// The planner's wrapper over every profile case and hosted placement of
// the plan differential, on one node or more and with worker_model_dir on or
// off: probe_needs asks for the probe the Go pass
// runs (projection_input, checked against the Go pass in the scheduler's
// tests) against one helper rpc-server per node and plans nothing while it
// is pending; with the answer each node's figure is its total from projected_needs (checked against the plan's memory rows in
// TestR6cPlannerNeedsEqualPlanMemoryRows).
func TestProbeNeedsOverTheHostedCases(t *testing.T) {
	cases, _ := profileCases(t)
	eng := llamaEngine(t)
	lib, err := llamalib.Load()
	if err != nil {
		t.Fatal(err)
	}
	layers := []*int{intp(40), intp(0), nil}
	n, refused, one, modelDir := 0, 0, 0, 0
	reasons := map[string]int{}
	var bad []string
	ctx := context.Background()
	for ci, c := range cases {
		for pi, pc := range hostedPlacements() {
			pl := pc.Placement
			nLayer := layers[(ci+pi)%len(layers)]
			_, facts := fleetOf(pl, (ci+pi)%2 == 0)
			where := fmt.Sprintf("%s | %s | n_layer %v", c, pc.Name, deref(nLayer))
			var nl any
			if nLayer != nil {
				nl = *nLayer
			}
			prof, cl, pd := kvM(profDict(c.p)), kvM(plannerCL(c.cfg)), kvM(plDict(pl))
			last, err := lib.Call("host_device_last", prof, cl, pd, nl)
			if err != nil {
				t.Fatal(err)
			}
			addrs := make([]string, len(pl.Nodes))
			for i := range addrs {
				addrs[i] = fmt.Sprintf("{addr:p%d}", i+1)
			}
			r, err := lib.Call("_projection_input", prof, cl, pd, 0, last, addrs, "{file:"+c.p.Model+"}")
			if err != nil {
				t.Fatal(err)
			}
			ri := r.([]any)
			h := &fitHost{scriptHost: scriptHost{nodes: facts, eng: eng}}
			req := script.Request{Profile: "p", Model: "p"}
			src := projectedScript(c.p, c.cfg, pl, nLayer)
			p, err := script.Run(ctx, src, req, h, script.Limits{})
			if e, _ := ri[1].(string); e != "" {
				// refused before any probe: the reason is the script's error
				why := e
				if err == nil || len(h.reqs) != 0 || !strings.Contains(err.Error(), why) {
					bad = append(bad, fmt.Sprintf("%s: want a refusal (%q), got %+v %v", where, why, p, err))
				}
				refused++
				reasons[strings.SplitN(why, ":", 3)[min(1, len(strings.SplitN(why, ":", 3))-1)]]++
				continue
			}
			if err != nil || len(p.Pending) != 1 || len(p.Roles) != 0 || len(h.reqs) != 1 {
				bad = append(bad, fmt.Sprintf("%s: pending run: %+v %v (%d requests)", where, p, err, len(h.reqs)))
				continue
			}
			inp := ri[0].(llamalib.M)
			pr := h.reqs[0]
			if pr.Tool != "llama-fit-params" || pr.Wait {
				bad = append(bad, fmt.Sprintf("%s: request %s wait %v", where, pr.Tool, pr.Wait))
			}
			if d := llamalib.Diff(inp["args"], anyOf(pr.Args)); d != "" {
				bad = append(bad, fmt.Sprintf("%s: tool args: %s", where, d))
			}
			if len(pr.Helpers) != len(pl.Nodes) {
				bad = append(bad, fmt.Sprintf("%s: %d helpers for %d nodes", where, len(pr.Helpers), len(pl.Nodes)))
				continue
			}
			for i, hr := range pr.Helpers {
				if hr.Node != string(pl.Nodes[i].ID) || hr.Name != fmt.Sprintf("p%d", i+1) || hr.Program != "rpc-server" ||
					!reflect.DeepEqual(hr.Args, []string{"--host", "{bind}", "--port", "{port}"}) || hr.Files != nil || hr.Serves {
					bad = append(bad, fmt.Sprintf("%s: helper %d: %+v", where, i, hr))
				}
			}
			// the answer
			devices := make([]string, 0)
			for _, d := range inp["devices"].([]any) {
				devices = append(devices, d.(string))
			}
			// every file of the test catalog is 4096 MiB; a split model
			// counts all its shards (model_bytes)
			sh, err := lib.Call("shard_names", c.p.Model)
			if err != nil {
				t.Fatal(err)
			}
			totalMiB := 4096 * len(sh.([]any))
			h.answered = fitAnswerFor(devices, totalMiB)
			h.reqs = nil
			p, err = script.Run(ctx, src, req, h, script.Limits{})
			if err != nil || len(p.Pending) != 0 {
				bad = append(bad, fmt.Sprintf("%s: answered run: %+v %v", where, p, err))
				continue
			}
			want, err := script.Run(ctx, hostedScript(c.p, c.cfg, pl, nLayer), req, &scriptHost{nodes: facts, eng: eng}, script.Limits{})
			if err != nil {
				bad = append(bad, fmt.Sprintf("%s: hosted_roles refused (%v) where the planner planned", where, err))
				continue
			}
			out, err := llamalib.DecodeJSON(h.answered)
			if err != nil {
				t.Fatal(err)
			}
			fr, err := lib.Call("fit_parse", out, inp["devices"], int64(totalMiB)<<20)
			if err != nil {
				t.Fatal(err)
			}
			proj := fr.([]any)
			runtime := make([]any, len(pl.Nodes))
			shared := make([]any, len(pl.Nodes))
			for i := range pl.Nodes {
				runtime[i] = llamalib.M{"runtime_mib": max(c.cfg.Defaults.DeviceOverheadMiB, 0), "runtime_src": "setting", "logged": nil}
				shared[i] = facts[i].SharedMemory
			}
			extra := 0
			if facts[0].SharedMemory {
				extra = max(c.cfg.Defaults.HostOverheadMiB, 0)
			}
			fill := 0
			if k := c.cfg.Defaults.FillReserveKiBPerToken; k > 0 {
				fill = (k*max(c.p.Ctx, 0)*max(c.p.Parallel, 1) + 1023) / 1024
			}
			nr, err := lib.Call("_projected_needs", proj[0], inp, runtime, shared, 0.0, 4096, fill, extra, nil, c.cfg.Defaults.MarginMeasuredMiB)
			if err != nil {
				t.Fatalf("%s: projected_needs: %v", where, err)
			}
			needs := nr.([]any)[0].([]any)
			if len(p.Roles) != len(want.Roles) {
				bad = append(bad, fmt.Sprintf("%s: %d roles, hosted_roles %d", where, len(p.Roles), len(want.Roles)))
				continue
			}
			for i, role := range p.Roles {
				w := want.Roles[i]
				node := indexOfNode(pl, role.Node)
				total := needs[node].(llamalib.M)["total_mib"].(int64)
				if role.Needs.DeviceMiB != total || role.Needs.RAMMiB != 0 {
					bad = append(bad, fmt.Sprintf("%s: role %s needs %+v, projected_needs total %d", where, role.Name, role.Needs, total))
				}
				role.Needs, w.Needs = script.Need{}, script.Need{}
				if !reflect.DeepEqual(role, w) {
					bad = append(bad, fmt.Sprintf("%s: role %s:\n got  %+v\n want %+v", where, role.Name, role, w))
				}
			}
			n++
			if len(pl.Nodes) == 1 {
				one++
			}
			if c.cfg.Defaults.WorkerModelDir {
				modelDir++
			}
		}
	}
	t.Logf("%d planned cases compared (%d on one node, %d with worker_model_dir), %d refused alike %v, %d differences", n, one, modelDir, refused, reasons, len(bad))
	if len(bad) > 0 {
		if len(bad) > 30 {
			bad = append(bad[:30], fmt.Sprintf("... and %d more", len(bad)-30))
		}
		t.Fatalf("the planner differs:\n%s", strings.Join(bad, "\n"))
	}
	if n < leastPlanner || one == 0 || modelDir == 0 {
		t.Fatalf("%d planned cases compared, want at least %d; %d on one node and %d with worker_model_dir, want some of each", n, leastPlanner, one, modelDir)
	}
}

// kvM is an ordered literal as a llamalib dict.
func kvM(m kv) llamalib.M {
	out := llamalib.M{}
	for _, e := range m {
		switch v := e.v.(type) {
		case kv:
			out[e.k] = kvM(v)
		case []any:
			l := make([]any, len(v))
			for i, x := range v {
				if k, ok := x.(kv); ok {
					l[i] = kvM(k)
				} else {
					l[i] = x
				}
			}
			out[e.k] = l
		default:
			out[e.k] = v
		}
	}
	return out
}

func anyOf(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func indexOfNode(pl core.Placement, id string) int {
	for i, n := range pl.Nodes {
		if string(n.ID) == id {
			return i
		}
	}
	return -1
}
