package script

import (
	"context"
	"slices"
	"testing"
)

// engine_settings(name) is the request's settings of that engine as a
// frozen dict in key order (empty when none), and the plan records which
// engines' settings the run read, a library's reads included.
func TestEngineSettingsBuiltin(t *testing.T) {
	src := `
load("@llama//settings.star", "lib_reads")

def plan(req, fleet):
    s = engine_settings("llama")
    if type(s) != "dict":
        fail("type %s" % type(s))
    if list(s.keys()) != ["a_str", "b_bool", "c_int", "d_float"]:
        fail("keys %s" % list(s.keys()))
    if s["a_str"] != "x" or s["b_bool"] != True or s["c_int"] != 7 or type(s["c_int"]) != "int" or s["d_float"] != 0.5:
        fail("values %r" % s)
    none = engine_settings("vllm")
    if none != {}:
        fail("none %r" % none)
    lib_reads()
    e = engine("llama")
    return plan([role("n1", e, program = "server", serves = True, args = ["--port", PORT])], api = "chat")
`
	h := newHost()
	lib := h.engines["llama/"]
	lib.Lib = map[string][]byte{"settings.star": []byte(`
def lib_reads():
    return engine_settings("sdcpp")
`)}
	h.engines["llama/"], h.engines["llama/b100"] = lib, lib
	req := Request{Profile: "p", Model: "m", EngineSettings: map[string]map[string]any{
		"llama": {"d_float": 0.5, "c_int": int64(7), "b_bool": true, "a_str": "x"},
	}}
	p, err := Run(context.Background(), src, req, h, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"llama", "sdcpp", "vllm"}; !slices.Equal(p.SettingsRead, want) {
		t.Fatalf("SettingsRead %v, want %v", p.SettingsRead, want)
	}

	// frozen: a script cannot change what another run, or the next call, sees
	frozen := `
def plan(req, fleet):
    s = engine_settings("llama")
    s["c_int"] = 8
    return plan([], api = "chat")
`
	_, err = Run(context.Background(), frozen, req, h, Limits{})
	wantErr(t, err, KindScript, "frozen")

	// a script that never calls it reads nothing
	p, err = runScript(t, h, roleSrc(""))
	if err != nil || p.SettingsRead != nil {
		t.Fatalf("SettingsRead %v, %v", p.SettingsRead, err)
	}
	_, err = runScript(t, h, `
def plan(req, fleet):
    return engine_settings()
`)
	wantErr(t, err, KindInvalid, "engine_settings")
}

// link_mbs is each node's tier link speed as a float; 0.0 when unknown.
func TestNodeLinkMBs(t *testing.T) {
	h := newHost()
	h.nodes[0].LinkMBs = 117.5
	src := `
def plan(req, fleet):
    a, b = fleet.node("n1"), fleet.node("n2")
    if a.link_mbs != 117.5 or b.link_mbs != 0.0 or type(b.link_mbs) != "float":
        fail("link_mbs %r %r" % (a.link_mbs, b.link_mbs))
    return plan([role(a, engine("llama"), program = "server", serves = True, args = ["--port", PORT])], api = "chat")
`
	p, err := runScript(t, h, src)
	if err != nil || !p.LinkRead {
		t.Fatalf("LinkRead %v, %v; want true for a script that reads link_mbs", p.LinkRead, err)
	}
	// a node's other fields, dir() and a library's read
	p, err = runScript(t, h, `
def plan(req, fleet):
    a = fleet.node("n1")
    if "link_mbs" not in dir(a) or a.free_device_mib < 0:
        fail("fields")
    return plan([role(a, engine("llama"), program = "server", serves = True, args = ["--port", PORT])], api = "chat")
`)
	if err != nil || p.LinkRead {
		t.Fatalf("LinkRead %v, %v; want false for a script that does not read link_mbs", p.LinkRead, err)
	}
	lib := h.engines["llama/"]
	lib.Lib = map[string][]byte{"link.star": []byte("def link(n):\n    return getattr(n, \"link_mbs\")\n")}
	h.engines["llama/"], h.engines["llama/b100"] = lib, lib
	p, err = runScript(t, h, `
load("@llama//link.star", "link")

def plan(req, fleet):
    a = fleet.node("n1")
    link(a)
    return plan([role(a, engine("llama"), program = "server", serves = True, args = ["--port", PORT])], api = "chat")
`)
	if err != nil || !p.LinkRead {
		t.Fatalf("LinkRead %v, %v; want true for a library's getattr", p.LinkRead, err)
	}
}
