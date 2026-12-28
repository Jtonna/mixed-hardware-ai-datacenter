package scheduler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The launches the scheduler sends for the plan shapes in use (image
// profiles: one program role or one container role with a model file; a
// single-node chat twin; a host with a helper) are fixed in a golden file
// written from main before per-role files and timeouts existed. A plan
// whose roles name neither must send byte-identical launches, and keep the
// same history record. Set POTLUCK_UPDATE_GOLDEN=1 to write it again.

var scriptShapes = []struct{ name, src string }{
	{"images program", `
def plan(req, fleet):
    e = engine("fake")
    m = files.path("m/w.bin")
    return plan([role("d", e, program = "serve", args = ["--model", m, "--listen-ip", BIND, "--listen-port", PORT],
        env = {"API_KEY_FILE": KEYFILE}, needs = mem(device_mib = 2000, ram_mib = 300))], api = "images", ready_timeout_s = 300)
`},
	{"images container", `
def plan(req, fleet):
    e = engine("box")
    m = files.path("m/w.bin")
    return plan([role("d", e, name = "sd", args = ["--model", m, "--port", PORT], env = {"API_KEY": KEY},
        needs = mem(device_mib = 2500), shm_mib = 512)], api = "images", keep = "always", health = "/ready")
`},
	{"chat single-node twin", `
def plan(req, fleet):
    e = engine("fake")
    m = files.path("m/w.bin")
    return plan([role("a", e, program = "serve", name = "host", serves = True,
        args = ["--host", BIND, "--port", PORT, "-m", m, "-c", "8192", "--api-key-file", KEYFILE],
        env = {"GGML_RPC_FILE_LOAD": "0"}, needs = mem(device_mib = 4000))], api = "chat", ready_timeout_s = 435)
`},
	{"chat host and helper", `
def plan(req, fleet):
    e = engine("fake")
    m = files.path("m/w.bin")
    w = role("d", e, program = "serve", name = "w1", args = ["--host", BIND, "--port", PORT], needs = mem(device_mib = 2000))
    h = role("a", e, program = "serve", name = "host", serves = True,
        args = ["--host", BIND, "--port", PORT, "-m", m, "--rpc", addr("w1"), "--api-key-file", KEYFILE], needs = mem(device_mib = 3000))
    return plan([w, h], api = "chat", ready_timeout_s = 90)
`},
}

// shapeLaunches is what the scheduler would send for each role of each
// shape (the key blanked: it is new every launch), and the history record.
func shapeLaunches(t *testing.T) map[string]any {
	t.Helper()
	h, sv := scriptHarness(t)
	f := sv.facts["d"]
	f.Capabilities = append(slices.Clone(f.Capabilities), agentproto.CapContainerLaunch)
	sv.facts["d"] = f
	h.viewChanged()
	out := map[string]any{}
	for _, s := range scriptShapes {
		p := &core.Profile{Name: "shape", Kind: core.KindScript, Script: s.src}
		pl, err := script.Run(t.Context(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost}, script.Limits{})
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		roles := map[string]any{}
		for _, r := range pl.Roles {
			n, _ := h.c.node(core.NodeID(r.Node))
			g, minAvail := h.c.genericSpec(pl, r, n)
			g.APIKey = ""
			roles[r.Name] = map[string]any{"spec": g, "min_mem_available_mib": minAvail}
		}
		out[s.name] = map[string]any{"launches": roles, "history": planData(pl)}
	}
	return out
}

func TestScriptShapes_LaunchesUnchanged(t *testing.T) {
	got, err := json.MarshalIndent(shapeLaunches(t), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "script_shapes.golden.json")
	if os.Getenv("POTLUCK_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(got)+"\n" {
		t.Fatalf("the launches of the plan shapes changed:\n got %s\nwant %s", got, want)
	}
}
