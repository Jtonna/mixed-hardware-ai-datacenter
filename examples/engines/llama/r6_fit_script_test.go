package llama_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// fitHost is scriptHost with ProbeAsync: the fit tool's JSON answer once
// answered is set, pending before.
type fitHost struct {
	scriptHost
	answered string
	reqs     []script.ProbeRequest
}

func (h *fitHost) ProbeAsync(_ context.Context, req script.ProbeRequest) ([]byte, string, error) {
	h.reqs = append(h.reqs, req)
	if h.answered == "" {
		return nil, "its helpers run now", nil
	}
	return []byte(h.answered), "", nil
}

// A profile that measures its memory with the fit tool against helper RPC
// workers, reads the answer with fit_parse and charges each node with
// projected_shares: pending first (never launched), then the plan's needs
// are the shares.
const fitScript = `
load("@llama//llama.star", "fit_parse", "projected_shares")

def plan(req, fleet):
    e = engine("llama")
    w = role("w1", e, program = "rpc-server", args = ["--host", BIND, "--port", PORT], name = "rpc")
    out = probe(e, "llama-fit-params", ["--rpc", addr("rpc"), "--device", "RPC0,CUDA0", "--fit-print", "json"],
                helpers = [w], wait = False)
    if out == None:
        fail("measuring")
    proj, err = fit_parse(out, ["RPC0", "CUDA0"], 13000 * 1048576)
    if err:
        fail(err)
    terms = [{"runtime_mib": 300, "runtime_src": "measured", "host_mib": 0, "logged": None},
             {"runtime_mib": 250, "runtime_src": "setting", "host_mib": 0, "logged": None}]
    s = projected_shares(proj, terms, 0.0, 4096)
    worker = role("w1", e, program = "rpc-server", args = ["--host", BIND, "--port", PORT], name = "rpc",
                  needs = mem(device_mib = s[0]["share_mib"]))
    host = role("h1", e, program = "llama-server", args = ["--port", PORT, "--rpc", addr("rpc")], name = "host",
                serves = True, needs = mem(device_mib = s[1]["share_mib"]))
    return plan([worker, host], api = "chat")
`

const fitAnswer = `{"schema":"potluck-fit/1","build":{"commit":"602c4ba02"},"unit":"MiB","n_ctx":8192,"type_k":"q8_0","type_v":"q8_0","flash_attn":"enabled",` +
	`"devices":[{"index":0,"name":"RPC0[192.0.2.2:50052]","kind":"gpu","backend":"RPC","model":6000,"context":400,"compute":200,"output":0,"self":6600,"scratch":0},` +
	`{"index":1,"name":"CUDA0","kind":"gpu","backend":"CUDA","model":6500,"context":400,"compute":300,"output":1,"self":7201,"scratch":120}],` +
	`"host":{"name":"Host","model":500,"model_resident":200,"model_mapped_lazy":300,"context":0,"compute":20,"output":0,"self":220,"scratch":0}}`

func TestFitScript_PendingThenShares(t *testing.T) {
	facts := []script.NodeFacts{
		{ID: "w1", Name: "w1", Platform: "linux-x86_64-vulkan", FreeDeviceMiB: 9000, FreeRAMMiB: 9000, TotalDeviceMiB: 9000, Capabilities: []string{"generic_launch"}},
		{ID: "h1", Name: "h1", Platform: "linux-x86_64-cuda", FreeDeviceMiB: 9000, FreeRAMMiB: 9000, TotalDeviceMiB: 9000, Capabilities: []string{"generic_launch"}},
	}
	eng := llamaEngine(t)
	h := &fitHost{scriptHost: scriptHost{nodes: facts, eng: eng}}
	req := script.Request{Profile: "fit", Model: "fit"}
	p, err := script.Run(context.Background(), fitScript, req, h, script.Limits{})
	if err != nil || len(p.Pending) != 1 || len(p.Roles) != 0 {
		t.Fatalf("pending run: %+v %v", p, err)
	}
	if r := h.reqs[0]; len(r.Helpers) != 1 || r.Helpers[0].Node != "w1" || !strings.Contains(strings.Join(r.Args, " "), "--rpc {addr:rpc}") {
		t.Fatalf("request %+v", r)
	}
	h.answered = fitAnswer
	p, err = script.Run(context.Background(), fitScript, req, h, script.Limits{})
	if err != nil || len(p.Pending) != 0 || len(p.Roles) != 2 {
		t.Fatalf("answered run: %+v %v", p, err)
	}
	// worker: self 6600 + dequant ceil(8192*4096/1 MiB)=32 +1 + measured runtime 300
	// host device: self 7201 + scratch 120 + the CUDA context 66 (the setting gives way)
	if w, hst := p.Roles[0].Needs.DeviceMiB, p.Roles[1].Needs.DeviceMiB; w != 6600+33+300 || hst != 7201+120+66 {
		t.Fatalf("needs %d %d", w, hst)
	}
}
