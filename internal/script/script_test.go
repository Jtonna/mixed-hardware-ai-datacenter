package script

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- fake host (fixtures may name engines) ----

type fakeHost struct {
	nodes   []NodeFacts
	engines map[string]Engine // key name/build; name/"" = active
	files   map[string]int64

	mu       sync.Mutex
	probes   int
	probeOut map[string]string // tool -> stdout
	probeErr error
	block    bool // Probe waits for ctx
}

func (h *fakeHost) Nodes() []NodeFacts { return h.nodes }
func (h *fakeHost) Engines() Engines   { return h }
func (h *fakeHost) Engine(name, build string) (Engine, bool) {
	e, ok := h.engines[name+"/"+build]
	return e, ok
}
func (h *fakeHost) FileSize(rel string) (int64, bool) {
	s, ok := h.files[rel] // MiB
	return s << 20, ok
}
func (h *fakeHost) Probe(ctx context.Context, engine, build, tool string, args []string) ([]byte, error) {
	h.mu.Lock()
	h.probes++
	h.mu.Unlock()
	if h.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if h.probeErr != nil {
		return nil, h.probeErr
	}
	out, ok := h.probeOut[tool]
	if !ok {
		return nil, fmt.Errorf("no tool %s", tool)
	}
	return []byte(out), nil
}

const splitLib = `
# split(fleet, eng, model, layers, workers): a host on the first node that can
# run eng, and up to "workers" RPC workers on the next ones. Layers are shared
# in proportion to each node's free device memory, with integer maths only.
def split(fleet, eng, model, layers, workers):
    nodes = fleet.nodes(can_run = eng)
    if len(nodes) < 2:
        fail("split needs at least two nodes, have %d" % len(nodes))
    nodes = nodes[:workers + 1]
    total = 0
    for n in nodes:
        total += n.free_device_mib
    shares = []
    given = 0
    for n in nodes:
        s = layers * n.free_device_mib // total
        shares.append(s)
        given += s
    shares[0] += layers - given          # the remainder goes to the host
    per_layer = model.size_mib // layers + 1
    roles = []
    rpc = []
    for i in range(1, len(nodes)):
        name = "w%d" % i
        rpc.append(addr(name))
        roles.append(role(nodes[i], eng, program = "rpc-server",
            args = ["--host", BIND, "--port", PORT],
            needs = mem(device_mib = shares[i] * per_layer),
            name = name))
    host = role(nodes[0], eng, program = "server",
        args = ["-m", model, "--port", PORT, "--host", BIND, "--api-key-file", KEYFILE,
                "--rpc", ",".join(rpc), "--tensor-split", ",".join([str(s) for s in shares])],
        needs = mem(device_mib = shares[0] * per_layer, ram_mib = 512),
        name = "host", serves = True)
    return [host] + roles
`

func newHost() *fakeHost {
	llama := Engine{Name: "llama", Build: "b100", Runtime: "program",
		Platforms: map[string][]string{
			"linux-x86_64-cuda":   {"server", "rpc-server", "lib/libggml.so"},
			"linux-x86_64-vulkan": {"server", "rpc-server"},
		},
		Lib: map[string][]byte{"split.star": []byte(splitLib), "lib/cycle_a.star": []byte(`load("@llama//cycle_b.star", "b")
a = 1`), "cycle_b.star": []byte(`load("@llama//cycle_a.star", "a")
b = 1`), "broken.star": []byte("def x(:\n")}}
	llamaOld := llama
	llamaOld.Build = "b099"
	sd := Engine{Name: "sdcpp", Build: "master-1339", Runtime: "program",
		Platforms: map[string][]string{"linux-x86_64-cuda": {"sd-server"}}}
	vllm := Engine{Name: "vllm", Build: "0.11", Runtime: "container", Image: "docker.io/vllm/vllm-openai@sha256:abc"}
	return &fakeHost{
		nodes: []NodeFacts{
			{ID: "n1", Name: "big", Platform: "linux-x86_64-cuda", Tier: "gpu", FreeDeviceMiB: 24000, FreeRAMMiB: 60000, TotalDeviceMiB: 24576,
				Devices: []Device{{Kind: "cuda", Name: "gpu0", TotalMiB: 24576, FreeMiB: 24000}}, Capabilities: []string{"generic_launch", "container_launch"},
				EngineSets: []EngineRef{{"llama", "b100"}}},
			{ID: "n2", Name: "mid", Platform: "linux-x86_64-cuda", Tier: "gpu", FreeDeviceMiB: 12000, FreeRAMMiB: 30000, TotalDeviceMiB: 12288,
				Capabilities: []string{"generic_launch"}},
			{ID: "n3", Name: "console", Platform: "linux-x86_64-vulkan", Tier: "shared", FreeDeviceMiB: 8000, FreeRAMMiB: 8000, TotalDeviceMiB: 16000,
				SharedMemory: true, Capabilities: []string{"generic_launch"}},
			{ID: "n4", Name: "console", Platform: "linux-arm64", Tier: "shared", FreeDeviceMiB: 4000, FreeRAMMiB: 4000, SharedMemory: true},
		},
		engines: map[string]Engine{
			"llama/b100": llama, "llama/": llama, "llama/b099": llamaOld,
			"sdcpp/master-1339": sd, "sdcpp/": sd,
			"vllm/0.11": vllm, "vllm/": vllm,
		},
		files:    map[string]int64{"models/qwen.gguf": 19000, "models/sdxl.safetensors": 6500},
		probeOut: map[string]string{"meta": `{"layers": 64, "ctx": 131072, "kinds": ["q4", "q8"]}`},
	}
}

func runScript(t *testing.T, h Host, src string) (Plan, error) {
	t.Helper()
	return Run(context.Background(), src, Request{Profile: "p", Model: "m", Options: map[string]string{"ctx": "8192"}}, h, Limits{})
}

func mustRun(t *testing.T, h Host, src string) Plan {
	t.Helper()
	p, err := runScript(t, h, src)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return p
}

func wantErr(t *testing.T, err error, kind ErrorKind, sub string) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("want %s error containing %q, got nil", kind, sub)
	}
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("error is %T, not *Error: %v", err, err)
	}
	if e.Kind != kind || !strings.Contains(e.Error(), sub) {
		t.Fatalf("want %s error containing %q, got %s: %v", kind, sub, e.Kind, e)
	}
	return e
}

// ---- the three doc examples ----

const exProgram = `
def plan(req, fleet):
    sd = engine("sdcpp")
    model = files.path("models/sdxl.safetensors")
    need = mem(device_mib = model.size_mib + 2048, ram_mib = 1024)
    nodes = fleet.nodes(can_run = sd, fits = need)
    if not nodes:
        fail("no node has room for %d MiB" % need.device_mib)
    r = role(nodes[0], sd, program = "sd-server",
        args = ["--model", model, "--listen-ip", BIND, "--listen-port", PORT],
        env = {"API_KEY_FILE": KEYFILE},
        needs = need)
    return plan([r], api = "images", ready_timeout_s = 300)
`

const exContainer = `
def plan(req, fleet):
    v = engine("vllm", build = "0.11")
    nodes = fleet.nodes(can_run = v)
    if not nodes:
        fail("no node can launch containers")
    r = role(nodes[0], v,
        args = ["--model", MODELS + "/" + req.model, "--port", PORT, "--host", BIND,
                "--max-model-len", req.options["ctx"]],
        env = {"VLLM_API_KEY": KEY},
        needs = mem(device_mib = 20000, ram_mib = 8000), shm_mib = 2048)
    return plan([r], api = "chat", keep = "always")
`

const exSplit = `
def plan(req, fleet):
    l = engine("llama")
    model = files.path("models/qwen.gguf")
    host_node = fleet.node("big")
    workers = [n for n in fleet.nodes(can_run = l) if n.id != host_node.id]
    roles = []
    for i, w in enumerate(workers):
        roles.append(role(w, l, program = "rpc-server", name = "w%d" % i,
            args = ["--host", BIND, "--port", PORT], needs = mem(device_mib = 4000)))
    host = role(host_node, l, program = "server", name = "host", serves = True,
        args = ["-m", model, "--host", BIND, "--port", PORT,
                "--rpc", ",".join([addr(r.name) for r in roles])],
        needs = mem(device_mib = 12000))
    return plan([host] + roles, api = "chat")
`

func TestExampleProgram(t *testing.T) {
	p := mustRun(t, newHost(), exProgram)
	if len(p.Roles) != 1 {
		t.Fatalf("roles %d", len(p.Roles))
	}
	r := p.Roles[0]
	if r.Node != "n1" || r.Program != "sd-server" || r.Runtime != "program" || !r.Serves || r.Build != "master-1339" {
		t.Fatalf("role %+v", r)
	}
	if got := strings.Join(r.Args, " "); got != "--model {file:models/sdxl.safetensors} --listen-ip {bind} --listen-port {port}" {
		t.Fatalf("args %q", got)
	}
	if r.Env["API_KEY_FILE"] != "{keyfile}" || r.Needs != (Need{8548, 1024}) {
		t.Fatalf("role %+v", r)
	}
	if p.API != "images" || p.Health != "/health" || p.Keep != "on_demand" || p.ReadyTimeoutS != 300 {
		t.Fatalf("plan %+v", p)
	}
	if strings.Join(p.Files, ",") != "models/sdxl.safetensors" {
		t.Fatalf("files %v", p.Files)
	}
}

func TestExampleContainer(t *testing.T) {
	p := mustRun(t, newHost(), exContainer)
	r := p.Roles[0]
	if r.Node != "n1" || r.Runtime != "container" || r.Image != "docker.io/vllm/vllm-openai@sha256:abc" || r.Program != "" {
		t.Fatalf("role %+v", r)
	}
	if got := strings.Join(r.Args, " "); got != "--model {models}/m --port {port} --host {bind} --max-model-len 8192" {
		t.Fatalf("args %q", got)
	}
	if r.Env["VLLM_API_KEY"] != "{key}" || r.ShmMiB != 2048 {
		t.Fatalf("env %v shm_mib %d", r.Env, r.ShmMiB)
	}
	if p.Keep != "always" || len(p.Files) != 0 {
		t.Fatalf("plan %+v", p)
	}
}

func TestExampleSplit(t *testing.T) {
	p := mustRun(t, newHost(), exSplit)
	if len(p.Roles) != 3 {
		t.Fatalf("roles %+v", p.Roles)
	}
	h := p.Roles[0]
	if h.Name != "host" || !h.Serves || h.Node != "n1" {
		t.Fatalf("host %+v", h)
	}
	if got := strings.Join(h.Args, " "); !strings.Contains(got, "--rpc {addr:w0},{addr:w1}") {
		t.Fatalf("host args %q", got)
	}
	if p.Roles[1].Node != "n2" || p.Roles[2].Node != "n3" || p.Roles[1].Serves {
		t.Fatalf("workers %+v", p.Roles[1:])
	}
}

// ---- library with a real split ----

func TestLibrarySplit(t *testing.T) {
	src := `
load("@llama//split.star", "split")
def plan(req, fleet):
    l = engine("llama")
    m = files.path("models/qwen.gguf")
    meta = probe(l, "meta", args = [m])
    return plan(split(fleet, l, m, meta["layers"], 2), api = "chat")
`
	h := newHost()
	p := mustRun(t, h, src)
	if len(p.Roles) != 3 {
		t.Fatalf("roles %d", len(p.Roles))
	}
	// free 24000, 12000, 8000 (total 44000); 64 layers:
	// 64*24000//44000=34, 64*12000//44000=17, 64*8000//44000=11; remainder 2 to the host.
	host := p.Roles[0]
	if got := host.Args[len(host.Args)-1]; got != "36,17,11" {
		t.Fatalf("tensor split %q", got)
	}
	per := int64(19000/64 + 1)
	if host.Needs.DeviceMiB != 36*per || p.Roles[1].Needs.DeviceMiB != 17*per || p.Roles[2].Needs.DeviceMiB != 11*per {
		t.Fatalf("needs %+v %+v %+v", host.Needs, p.Roles[1].Needs, p.Roles[2].Needs)
	}
	if host.Args[1] != "{file:models/qwen.gguf}" || !strings.Contains(strings.Join(host.Args, " "), "--rpc {addr:w1},{addr:w2}") {
		t.Fatalf("host args %q", host.Args)
	}
	if p.Roles[2].Node != "n3" || p.Roles[2].Program != "rpc-server" {
		t.Fatalf("worker %+v", p.Roles[2])
	}
	if h.probes != 1 {
		t.Fatalf("probes %d", h.probes)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := []struct{ src, kind, sub string }{
		{`load("@llama//nope.star", "x")` + "\ndef plan(req, fleet):\n    return 1\n", "invalid", "no library file nope.star"},
		{`load("@ghost//x.star", "x")` + "\ndef plan(req, fleet):\n    return 1\n", "invalid", `no engine "ghost"`},
		{`load("@llama//cycle_a.star", "a")` + "\ndef plan(req, fleet):\n    return 1\n", "script", "load cycle"},
		{`load("@llama//broken.star", "x")` + "\ndef plan(req, fleet):\n    return 1\n", "syntax", "@llama//broken.star:1:8: got ':'"},
		{`load("@llama//split.star", "nope")` + "\ndef plan(req, fleet):\n    return 1\n", "script", "nope"},
		{`load("/etc/passwd", "x")` + "\ndef plan(req, fleet):\n    return 1\n", "syntax", "only @<engine>//<file>.star"},
		{`load("@llama//../x.star", "x")` + "\ndef plan(req, fleet):\n    return 1\n", "syntax", "only @<engine>//<file>.star"},
	}
	for _, c := range cases {
		_, err := runScript(t, newHost(), c.src)
		wantErr(t, err, ErrorKind(c.kind), c.sub)
	}
}

// ---- fleet ----

func TestFilters(t *testing.T) {
	src := `
def ids(ns):
    return ",".join([n.id for n in ns])
def plan(req, fleet):
    l = engine("llama")
    sd = engine("sdcpp")
    v = engine("vllm")
    got = [
        ids(fleet.nodes()),
        ids(fleet.nodes(can_run = l)),
        ids(fleet.nodes(can_run = sd)),
        ids(fleet.nodes(can_run = v)),
        ids(fleet.nodes(tier = "shared")),
        ids(fleet.nodes(tier = ["gpu", "shared"], platform = "linux-x86_64-vulkan")),
        ids(fleet.nodes(fits = mem(device_mib = 10000))),
        ids(fleet.nodes(fits = mem(device_mib = 3000, ram_mib = 3000))),
        ids(fleet.nodes(fits = mem(device_mib = 5000, ram_mib = 4000))),
    ]
    fail("|".join(got))
`
	_, err := runScript(t, newHost(), src)
	e := wantErr(t, err, KindFail, "")
	want := "n1,n2,n3,n4|n1,n2,n3|n1,n2|n1|n3,n4|n3|n1,n2|n1,n2,n3|n1,n2"
	if e.Msg != want {
		t.Fatalf("filters\n got %s\nwant %s", e.Msg, want)
	}
}

func TestNodeFields(t *testing.T) {
	src := `
def plan(req, fleet):
    n = fleet.node("n1")
    d = n.devices[0]
    fail("%s %s %s %s %d %d %d %s %s %s %s %d %s %s" % (n.name, n.id, n.platform, n.tier, n.free_device_mib,
        n.free_ram_mib, n.total_device_mib, n.shared_memory, n.capabilities, n.holds(engine("llama")),
        n.holds(engine("llama", build = "b099")), d.total_mib, d.kind, fleet.node("mid").shared_memory))
`
	_, err := runScript(t, newHost(), src)
	e := wantErr(t, err, KindFail, "")
	want := `big n1 linux-x86_64-cuda gpu 24000 60000 24576 False ["generic_launch", "container_launch"] True False 24576 cuda False`
	if e.Msg != want {
		t.Fatalf("\n got %s\nwant %s", e.Msg, want)
	}
}

func TestPinnedNodeByName(t *testing.T) {
	for _, pin := range []string{`fleet.node("mid")`, `"mid"`, `"n2"`} {
		src := fmt.Sprintf(`
def plan(req, fleet):
    return plan([role(%s, engine("llama"), program = "server")], api = "chat")
`, pin)
		p := mustRun(t, newHost(), src)
		if p.Roles[0].Node != "n2" {
			t.Fatalf("%s: node %s", pin, p.Roles[0].Node)
		}
	}
}

func TestUnknownNode(t *testing.T) {
	_, err := runScript(t, newHost(), `
def plan(req, fleet):
    n = fleet.node("ghost")
`)
	e := wantErr(t, err, KindInvalid, `no node "ghost"`)
	if e.Pos != "profile.star:3:19" {
		t.Fatalf("pos %q", e.Pos)
	}
	_, err = runScript(t, newHost(), `
def plan(req, fleet):
    return plan([role("ghost", engine("llama"), program = "server")], api = "chat")
`)
	wantErr(t, err, KindInvalid, `no node "ghost"`)
	_, err = runScript(t, newHost(), `
def plan(req, fleet):
    fleet.node("console")
`)
	wantErr(t, err, KindInvalid, "ambiguous")
}

// ---- role validation ----

func TestRoleValidation(t *testing.T) {
	cases := []struct{ body, sub string }{
		// engine without files for the node's platform (n4 is arm64)
		{`role("n4", engine("llama"), program = "server")`, `no files for platform "linux-arm64" of node n4`},
		// sdcpp has no vulkan build
		{`role("n3", engine("sdcpp"), program = "sd-server")`, `no files for platform "linux-x86_64-vulkan"`},
		// container on a node without container_launch
		{`role("n2", engine("vllm"))`, "node n2 cannot launch containers"},
		{`role("n1", engine("vllm"), program = "x")`, "leave program out"},
		{`role("n1", engine("llama"))`, "program must be a string"},
		{`role("n1", engine("llama"), program = "../../bin/sh")`, `no program "../../bin/sh"`},
		{`role("n1", engine("llama"), program = "server", needs = 5)`, "needs must be mem"},
		{`role("n1", engine("llama"), program = "server", name = "a b")`, "bad role name"},
		{`role("n1", engine("llama"), program = "server", args = "x")`, "args must be a list"},
		{`role("n1", engine("llama"), program = "server", args = [1.5])`, "want a string, int or file"},
		{`role("n1", engine("llama"), program = "server", env = {"A=B": "x"})`, "bad env name"},
		{`role("n1", engine("llama"), program = "server", args = ["{nope}"])`, "unknown placeholder {nope}"},
		{`role("n1", engine("llama"), program = "server", args = ["{port:1}"])`, "bad placeholder {port:1}"},
		{`role("n1", engine("llama"), program = "server", args = ["{file:models/none}"])`, "catalog has no file"},
		{`role("n1", "llama", program = "server")`, "want engine"},
		{`role("n1", engine("llama"), program = "server", args = ["--api-key", KEY])`, "args[1] holds KEY"},
		{`role("n1", engine("llama"), program = "server", args = ["--api-key={key}"])`, "pass it in env"},
		{`role("n1", engine("llama"), program = "server", shm_mib = 64)`, "shm_mib is for container engines only"},
		{`role("n1", engine("vllm"), shm_mib = -1)`, "shm_mib must not be negative"},
		{`role("n1", engine("vllm"), shm_mib = "1")`, "shm_mib must be an int"},
		{`role("n1", engine("llama"), program = "server", health = "health")`, "health must be a path starting with /"},
		{`role("n1", engine("llama"), program = "server", health = "/a b")`, "health must be a path starting with /"},
		{`mem(device_mib = -1)`, "must not be negative"},
		{`mem(device_mib = "1")`, "must be an int"},
		{`engine("ghost")`, `no engine "ghost"`},
		{`engine("llama", build = "b1")`, `no build "b1"`},
		{`files.path("models/none")`, "catalog has no file"},
	}
	for _, c := range cases {
		src := "def plan(req, fleet):\n    " + c.body + "\n"
		_, err := runScript(t, newHost(), src)
		e := wantErr(t, err, KindInvalid, c.sub)
		if e.Pos != "profile.star:2:"+fmt.Sprint(5+strings.Index(c.body, "(")) && !strings.HasPrefix(e.Pos, "profile.star:2:") {
			t.Fatalf("%s: pos %q", c.body, e.Pos)
		}
	}
}

func TestPlanValidation(t *testing.T) {
	r := `role("n1", engine("llama"), program = "server"`
	cases := []struct{ body, sub string }{
		{`plan([], api = "chat")`, "no roles"},
		{`plan([1], api = "chat")`, "roles[0] is a int"},
		{`plan([` + r + `), ` + r + `)], api = "chat")`, "two roles are named"},
		{`plan([` + r + `, name = "a"), ` + r + `, name = "b")], api = "chat")`, "none has serves=True"},
		{`plan([` + r + `, name = "a", serves = True), ` + r + `, name = "b", serves = True)], api = "chat")`, "2 roles have serves=True"},
		{`plan([` + r + `)], api = "text")`, "api must be"},
		{`plan([` + r + `)], api = "chat", keep = "never")`, "keep must be"},
		{`plan([` + r + `)], api = "chat", health = "health")`, "health must be a path"},
		{`plan([` + r + `)], api = "chat", health = "/health#x")`, "health must be a path"},
		{`plan([` + r + `)], api = "chat", ready_timeout_s = 0)`, "ready_timeout_s must be"},
		{`plan([` + r + `, args = [addr("w")])], api = "chat")`, `has no role "w"`},
		{`plan([` + r + `, args = [addr("main")])], api = "chat")`, "its own address"},
		{`plan(` + r + `), api = "chat")`, "roles must be a list"},
	}
	for _, c := range cases {
		_, err := runScript(t, newHost(), "def plan(req, fleet):\n    return "+c.body+"\n")
		wantErr(t, err, KindInvalid, c.sub)
	}
	_, err := runScript(t, newHost(), "def plan(req, fleet):\n    return 42\n")
	wantErr(t, err, KindInvalid, "must return the value of plan(...), got int")
}

// ---- failure kinds ----

func TestFail(t *testing.T) {
	_, err := runScript(t, newHost(), `
def helper():
    fail("model too big for this fleet")
def plan(req, fleet):
    helper()
`)
	e := wantErr(t, err, KindFail, "model too big for this fleet")
	if e.Pos != "profile.star:3:9" || e.Msg != "model too big for this fleet" {
		t.Fatalf("%+v", e)
	}
	if !strings.Contains(e.Backtrace, "helper") {
		t.Fatalf("backtrace %q", e.Backtrace)
	}
}

func TestStepLimit(t *testing.T) {
	src := `
def plan(req, fleet):
    x = 0
    for i in range(100000000):
        x += i
`
	_, err := Run(context.Background(), src, Request{}, newHost(), Limits{MaxSteps: 10000})
	e := wantErr(t, err, KindSteps, "step limit (10000 steps)")
	if !strings.HasPrefix(e.Pos, "profile.star:") {
		t.Fatalf("pos %q", e.Pos)
	}
}

func TestTimeout(t *testing.T) {
	src := `
def plan(req, fleet):
    x = 0
    for i in range(1000000000):
        x += i
`
	start := time.Now()
	_, err := Run(context.Background(), src, Request{}, newHost(), Limits{MaxSteps: 1 << 62, Timeout: 50 * time.Millisecond})
	wantErr(t, err, KindTimeout, "did not finish within 50ms")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
	// A probe that blocks is ended by the deadline too.
	h := newHost()
	h.block = true
	_, err = Run(context.Background(), `
def plan(req, fleet):
    probe(engine("llama"), "meta")
`, Request{}, h, Limits{Timeout: 50 * time.Millisecond})
	wantErr(t, err, KindTimeout, "did not finish")
	// The caller's context counts as well.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = Run(ctx, src, Request{}, newHost(), Limits{})
	wantErr(t, err, KindTimeout, "context canceled")
}

func TestProbe(t *testing.T) {
	src := `
def plan(req, fleet):
    l = engine("llama")
    a = probe(l, "meta", args = ["x", 1])
    b = probe(l, "meta", args = ["x", 1])
    c = probe(l, "meta", args = ["y"])
    fail("%d %d %s %s" % (a["layers"], c["ctx"], a["kinds"], a == b))
`
	h := newHost()
	_, err := runScript(t, h, src)
	e := wantErr(t, err, KindFail, "")
	if e.Msg != `64 131072 ["q4", "q8"] True` {
		t.Fatalf("msg %q", e.Msg)
	}
	if h.probes != 2 { // (x,1) once, (y) once
		t.Fatalf("host probes %d, want 2", h.probes)
	}
	// Across runs through CacheProbes: no new host calls.
	ch := CacheProbes(h)
	_, _ = runScript(t, ch, src)
	_, _ = runScript(t, ch, src)
	if h.probes != 4 {
		t.Fatalf("host probes after two cached runs %d, want 4", h.probes)
	}
	// A different build is a different key.
	_, _ = runScript(t, ch, strings.ReplaceAll(src, `engine("llama")`, `engine("llama", build = "b099")`))
	if h.probes != 6 {
		t.Fatalf("host probes %d, want 6", h.probes)
	}
	// Mutating a probe result is an error (results are frozen).
	_, err = runScript(t, h, `
def plan(req, fleet):
    probe(engine("llama"), "meta")["layers"] = 1
`)
	wantErr(t, err, KindScript, "frozen")
}

func TestProbeErrors(t *testing.T) {
	h := newHost()
	h.probeOut["bad"] = "not json"
	_, err := runScript(t, h, "def plan(req, fleet):\n    probe(engine(\"llama\"), \"bad\")\n")
	wantErr(t, err, KindProbe, "output is not JSON")
	_, err = runScript(t, h, "def plan(req, fleet):\n    probe(engine(\"llama\"), \"missing\")\n")
	wantErr(t, err, KindProbe, "no tool missing")
	_, err = runScript(t, h, "def plan(req, fleet):\n    probe(engine(\"llama\"), \"../sh\")\n")
	wantErr(t, err, KindInvalid, "bad tool name")
	// failures are not cached
	h2 := newHost()
	h2.probeErr = errors.New("boom")
	ch := CacheProbes(h2)
	_, _ = runScript(t, ch, "def plan(req, fleet):\n    probe(engine(\"llama\"), \"meta\")\n")
	_, _ = runScript(t, ch, "def plan(req, fleet):\n    probe(engine(\"llama\"), \"meta\")\n")
	if h2.probes != 2 {
		t.Fatalf("failed probes were cached: %d", h2.probes)
	}
}

// ---- determinism ----

func TestDeterministic(t *testing.T) {
	src := `
load("@llama//split.star", "split")
def plan(req, fleet):
    l = engine("llama")
    m = files.path("models/qwen.gguf")
    files.path("models/sdxl.safetensors")
    roles = split(fleet, l, m, 64, 2)
    env = {}
    for k in ["Z", "A", "M", "B", "Y", "C"]:
        env[k] = k + str(hash(k))
    s = set(["b", "a", "c"])
    roles.append(role("n1", l, program = "server", name = "extra", env = env, args = list(s)))
    return plan(roles, api = "chat")
`
	var first []byte
	for i := 0; i < 20; i++ {
		p := mustRun(t, newHost(), src)
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = b
			continue
		}
		if !bytes.Equal(first, b) {
			t.Fatalf("run %d differs:\n%s\n%s", i, first, b)
		}
	}
	if !bytes.Contains(first, []byte(`"files":["models/qwen.gguf","models/sdxl.safetensors"]`)) ||
		!bytes.Contains(first, []byte(`"args":["b","a","c"]`)) {
		t.Fatalf("plan json %s", first)
	}
}

// ---- syntax and Check ----

func TestCheck(t *testing.T) {
	if err := Check(exSplit); err != nil {
		t.Fatalf("Check(exSplit): %v", err)
	}
	if err := Check("load(\"@llama//split.star\", \"split\")\n" + exProgram); err != nil {
		t.Fatalf("Check with load: %v", err)
	}
	cases := []struct{ src, sub string }{
		{"def plan(req, fleet):\n    return nope\n", "undefined: nope"},
		{"def plan(req fleet):\n", "got identifier"},
		{"x = 1\n", "no top-level def plan"},
		{"def plan(req):\n    pass\n", "exactly two parameters"},
		{"def plan(req, fleet):\n    pass\nplan = 1\n", "reserved"},
		{"load(\"@llama//split.star\", plan = \"split\")\ndef plan(req, fleet):\n    pass\n", "reserved"},
		{"def plan(req, fleet):\n    while True:\n        pass\n", "does not support while loops"},
		{"def plan(req, fleet):\n    pass\nx = 1\nx = 2\n", "cannot reassign"},
		{"load(\"os\", \"x\")\ndef plan(req, fleet):\n    pass\n", "only @<engine>//<file>.star"},
	}
	for _, c := range cases {
		err := Check(c.src)
		wantErr(t, err, KindSyntax, c.sub)
		_, err = runScript(t, newHost(), c.src)
		wantErr(t, err, KindSyntax, c.sub)
	}
}

func TestRecursionRefused(t *testing.T) {
	_, err := runScript(t, newHost(), `
def f(n):
    return f(n - 1) if n > 0 else 0
def plan(req, fleet):
    f(3)
`)
	wantErr(t, err, KindScript, "called recursively")
}

func TestNoIO(t *testing.T) {
	// None of the usual escape hatches exist.
	for _, name := range []string{"open", "exec", "eval", "__import__", "time", "random", "os", "json", "print_file"} {
		err := Check("def plan(req, fleet):\n    " + name + "\n")
		wantErr(t, err, KindSyntax, "undefined: "+name)
	}
	// print is a silent no-op.
	_, err := runScript(t, newHost(), "def plan(req, fleet):\n    print(\"hi\")\n    fail(\"ok\")\n")
	wantErr(t, err, KindFail, "ok")
}

// Broken scripts never panic and always give an *Error.
var brokenScripts = []string{
	"",
	"def",
	"def plan(req, fleet):\n",
	"def plan(req, fleet):\n    return plan\n",
	"def plan(req, fleet):\n    return 1 // 0\n",
	"def plan(req, fleet):\n    return [][1]\n",
	"def plan(req, fleet):\n    return fleet.nodes()[0].nope\n",
	"def plan(req, fleet):\n    return fleet.nodes(can_run = 1)\n",
	"def plan(req, fleet):\n    return fleet.nodes(tier = [1])\n",
	"def plan(req, fleet):\n    return fleet.nodes(fits = 1)\n",
	"def plan(req, fleet):\n    return fleet.node()\n",
	"def plan(req, fleet):\n    return files.path(1)\n",
	"def plan(req, fleet):\n    return files.path(\"\")\n",
	"def plan(req, fleet):\n    return files.path(\"{x}\")\n",
	"def plan(req, fleet):\n    return mem(1, 2, 3)\n",
	"def plan(req, fleet):\n    return mem(device_mib = 1 << 70)\n",
	"def plan(req, fleet):\n    return probe()\n",
	"def plan(req, fleet):\n    return role()\n",
	"def plan(req, fleet):\n    return plan()\n",
	"def plan(req, fleet):\n    return fail()\n",
	"def plan(req, fleet):\n    return addr(\"\")\n",
	"def plan(req, fleet):\n    return req.options.nope\n",
	"def plan(req, fleet):\n    req.options[\"x\"] = 1\n",
	"def plan(req, fleet):\n    fleet.nodes()[0].capabilities.append(\"x\")\n",
	"def plan(req, fleet):\n    return engine(\"llama\").platforms.append(1)\n",
	"def plan(req, fleet):\n    return {fleet.nodes()[0]: 1, engine(\"llama\"): 2, mem(): 3, files.path(\"models/qwen.gguf\"): 4}[[]]\n",
	"def plan(req, fleet):\n    return {role(\"n1\", engine(\"llama\"), program = \"server\"): 1}\n",
	"def plan(req, fleet):\n    return mem() + 1\n",
	"def plan(req, fleet):\n    return files.path(\"models/qwen.gguf\") * 2\n",
	"def plan(req, fleet):\n    return engine(\"llama\", build = 1)\n",
	"def plan(req, fleet):\n    return plan([role(\"n1\", engine(\"llama\"), program = \"server\")], api = \"chat\", ready_timeout_s = \"x\")\n",
	"def plan(req, fleet):\n    return 'x' * (1 << 40)\n",
	"\x00\xff\xfe",
	"def plan(req, fleet):\n\treturn 1\n  x\n",
}

func TestBrokenScripts(t *testing.T) {
	for i, src := range brokenScripts {
		_, err := runScript(t, newHost(), src)
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("script %d: want *Error, got %T %v", i, err, err)
		}
		if e.Kind == KindInternal {
			t.Fatalf("script %d: internal error %v", i, e)
		}
		_ = Check(src)
	}
}

// A host that panics is caught as an internal error, not a crash.
type panicHost struct{ *fakeHost }

func (panicHost) FileSize(string) (int64, bool) { panic("host bug") }

func TestRecoverGuard(t *testing.T) {
	_, err := runScript(t, panicHost{newHost()}, "def plan(req, fleet):\n    files.path(\"x\")\n")
	wantErr(t, err, KindInternal, "panic: host bug")
}

func FuzzRun(f *testing.F) {
	for _, s := range append(append([]string{}, brokenScripts...), exProgram, exContainer, exSplit) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		_, err := Run(context.Background(), src, Request{Model: "m"}, newHost(), Limits{MaxSteps: 100000, Timeout: time.Second})
		if err != nil {
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("want *Error, got %T %v", err, err)
			}
			if e.Kind == KindInternal {
				t.Fatalf("internal error: %v", e)
			}
		}
		_ = Check(src)
	})
}

// role(health=) is the role's own health path, kept in the plan.
func TestRoleHealthPath(t *testing.T) {
	src := `
def plan(req, fleet):
    e = engine("llama")
    w = role("n2", e, program = "server", name = "w", health = "/ready")
    h = role("n1", e, program = "server", name = "h", serves = True, args = ["--rpc", addr("w")])
    return plan([w, h], api = "chat")
`
	p, err := runScript(t, newHost(), src)
	if err != nil {
		t.Fatal(err)
	}
	if p.Roles[0].Health != "/ready" || p.Roles[1].Health != "" || p.Health != "/health" {
		t.Fatalf("%+v", p)
	}
}

// A node held by Potluck's own instance: free now and free if evicted are
// separate figures, and fits= picks one by evict=.
func TestHeldNodeFigures(t *testing.T) {
	h := newHost()
	n2 := &h.nodes[1] // mid: 12000 device / 30000 RAM with ours unloaded
	n2.HeldBy, n2.FreeDeviceMiBIfEvicted, n2.FreeRAMMiBIfEvicted = "other", n2.FreeDeviceMiB, n2.FreeRAMMiB
	n2.FreeDeviceMiB, n2.FreeRAMMiB = 2000, 26000 // other uses 10000 of it now
	h.nodes[0].FreeRAMMiB = -1                    // big: system memory not known
	src := `
def ids(ns):
    return ",".join([n.id for n in ns])
def plan(req, fleet):
    m = fleet.node("mid")
    b = fleet.node("big")
    need = mem(device_mib = 5000, ram_mib = 4000)
    fail("%s %d %d %d %d|%r %d %d|%s|%s|%s" % (m.held_by, m.free_device_mib, m.free_ram_mib,
        m.free_device_mib_if_evicted, m.free_ram_mib_if_evicted,
        b.held_by, b.free_device_mib_if_evicted, b.free_ram_mib_if_evicted,
        ids(fleet.nodes(fits = need)), ids(fleet.nodes(fits = need, evict = False)),
        ids(fleet.nodes(fits = mem(device_mib = 3000, ram_mib = 3000), evict = False))))
`
	_, err := runScript(t, h, src)
	e := wantErr(t, err, KindFail, "")
	want := `other 2000 26000 12000 30000|"" 24000 -1|n1,n2|n1|n1,n3`
	if e.Msg != want {
		t.Fatalf("\n got %s\nwant %s", e.Msg, want)
	}
	_, err = runScript(t, newHost(), "def plan(req, fleet):\n    return fleet.nodes(evict = 1)\n")
	wantErr(t, err, KindInvalid, "evict")
}

// role_key(<role>): another role's key, only in the serving role's env.
func TestRoleKey(t *testing.T) {
	ok := `
def plan(req, fleet):
    e = engine("llama")
    w = role("n2", e, program = "server", name = "w", env = {"API_KEY": KEY})
    h = role("n1", e, program = "server", name = "h", serves = True,
             args = ["--rpc", addr("w")], env = {"PEER_KEY": role_key("w"), "BOTH": "{key:w}," + KEY})
    return plan([w, h], api = "chat")
`
	p, err := runScript(t, newHost(), ok)
	if err != nil {
		t.Fatal(err)
	}
	if p.Roles[1].Env["PEER_KEY"] != "{key:w}" || p.Roles[1].Env["BOTH"] != "{key:w},{key}" {
		t.Fatalf("%+v", p.Roles[1].Env)
	}
	bad := []struct{ body, sub string }{
		// on a command line
		{`role("n1", e, program = "server", name = "h", serves = True, args = ["--peer-key", role_key("w")])`, `holds role_key("w")`},
		{`role("n1", e, program = "server", name = "h", serves = True, args = ["{key:w}"])`, `holds role_key("w")`},
		// only the serving role, never its own, only a role of the plan
		{`role("n1", e, program = "server", name = "h", serves = True, env = {"K": role_key("h")})`, "uses its own key"},
		{`role("n1", e, program = "server", name = "h", serves = True, env = {"K": role_key("ghost")})`, `no role "ghost"`},
		{`role("n1", e, program = "server", name = "h", serves = True, env = {"K": "{key:a b}"})`, "bad placeholder"},
	}
	for _, c := range bad {
		src := "def plan(req, fleet):\n    e = engine(\"llama\")\n    w = role(\"n2\", e, program = \"server\", name = \"w\")\n    h = " + c.body + "\n    return plan([w, h], api = \"chat\")\n"
		_, err := runScript(t, newHost(), src)
		wantErr(t, err, KindInvalid, c.sub)
	}
	helper := `
def plan(req, fleet):
    e = engine("llama")
    w = role("n2", e, program = "server", name = "w", env = {"K": role_key("h")})
    h = role("n1", e, program = "server", name = "h", serves = True)
    return plan([w, h], api = "chat")
`
	_, err = runScript(t, newHost(), helper)
	wantErr(t, err, KindInvalid, "only the serving role may hold another role's key")
	_, err = runScript(t, newHost(), "def plan(req, fleet):\n    role_key(\"a b\")\n")
	wantErr(t, err, KindInvalid, "bad role name")
}

// A node in no_auto_nodes is never listed by fleet.nodes(); a script
// reaches it only by naming it.
func TestNoAutoNodes(t *testing.T) {
	h := newHost()
	h.nodes[1].NoAuto = true // mid
	src := `
def ids(ns):
    return ",".join([n.id for n in ns])
def plan(req, fleet):
    m = fleet.node("mid")
    fail("%s|%s|%s|%r %r" % (ids(fleet.nodes()), ids(fleet.nodes(can_run = engine("llama"))),
        ids(fleet.nodes(fits = mem(device_mib = 1000))), m.no_auto, fleet.node("big").no_auto))
`
	_, err := runScript(t, h, src)
	e := wantErr(t, err, KindFail, "")
	if want := "n1,n3,n4|n1,n3|n1,n3,n4|True False"; e.Msg != want {
		t.Fatalf("\n got %s\nwant %s", e.Msg, want)
	}
	named := `
def plan(req, fleet):
    return plan([role(fleet.node("mid"), engine("llama"), program = "server")], api = "chat")
`
	if p, err := runScript(t, h, named); err != nil || p.Roles[0].Node != "n2" {
		t.Fatalf("named no_auto node: %v %+v", err, p)
	}
}
