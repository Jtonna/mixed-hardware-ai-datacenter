package api

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgsvc"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/modelfiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// What a model file delete and an engine build delete do when the only user
// of the file or the build is a kind: script profile (scriptnames.go).

// scriptNodeView is one agent node that takes generic launches.
type scriptNodeView struct{ *fakeView }

func (v *scriptNodeView) Nodes() []core.Node {
	return []core.Node{{ID: "n1", Hostname: "n1", Online: true, Addr: "127.0.0.1:50052", TotalMiB: 16000, FreeMiB: 15000,
		Priority: 1, HeadroomMiB: 1000, SharedMemory: true}}
}
func (v *scriptNodeView) FetchNode(context.Context, core.NodeID) (core.Node, error) {
	return v.Nodes()[0], nil
}
func (v *scriptNodeView) EngineFacts(id core.NodeID) (scheduler.EngineNodeFacts, bool) {
	return scheduler.EngineNodeFacts{Name: "n1", Platform: "linux-x86_64-cuda", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 15000}, id == "n1"
}

// openingLauncher starts generic launches that open the model files their
// spec names, as a real engine does, and are then ready.
type openingLauncher struct {
	port  int
	dir   string
	mu    sync.Mutex
	specs []scheduler.GenericLaunchSpec
	open  []*os.File
	kids  fakeLauncher // its hold and noExit hooks work on the children started here
}

func (l *openingLauncher) Launch(context.Context, scheduler.WorkerLaunchSpec, func(scheduler.WorkerReport)) scheduler.WorkerResult {
	return scheduler.WorkerResult{Reason: scheduler.ReasonAgentUnreachable}
}
func (l *openingLauncher) Stop(uint64, []core.NodeID) {}
func (l *openingLauncher) ForceNode(core.NodeID)      {}
func (l *openingLauncher) LoadDone(uint64)            {}
func (l *openingLauncher) StartGeneric(_ context.Context, spec scheduler.GenericLaunchSpec) (instance.Child, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.specs = append(l.specs, spec)
	for _, f := range spec.Spec.Files {
		h, err := os.Open(filepath.Join(l.dir, f))
		if err != nil {
			return nil, err
		}
		l.open = append(l.open, h)
	}
	return &fakeChild{port: l.port, exited: make(chan instance.ExitStatus, 1), hold: l.kids.holdCh(), l: &l.kids}, nil
}

type scriptDelEnv struct {
	*trashEnv
	engines *enginestore.Dir
	gl      *openingLauncher
	hold    chan struct{} // a request whose body has HOLD is answered when it closes
}

// newScriptDelEnv is a real scheduler (agents membership), configuration
// service, engine store (toy b1 and b2, b2 active) and API on a real models
// folder. Only the node and the engine process are fakes. mods change the
// options before both are made.
func newScriptDelEnv(t *testing.T, mods ...func(*scheduler.Options, *Options)) *scriptDelEnv {
	t.Helper()
	te := &trashEnv{dir: t.TempDir()}
	st, err := bench.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cs, err := cfgstore.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	te.bs, te.cs = st, cs
	var sched *scheduler.Scheduler
	var srv *Server
	svc := cfgsvc.New(context.Background(), cfgsvc.Options{Store: cs, Boot: config.Bootstrap{ModelsDir: te.dir}, Parse: config.Options{TrainedCtx: te.trainedCtx},
		Apply:    func(c *config.Config) { sched.ApplyConfig(c) },
		OnChange: func(ev cfgsvc.ChangeEvent) { srv.PublishConfig(ev) }})
	te.svc = svc
	d := enginestore.Open(t.TempDir())
	for _, b := range []string{"b1", "b2"} {
		if _, err := d.Import(enginePkg(t, "toy", b)); err != nil {
			t.Fatal(err)
		}
	}
	hold := make(chan struct{})
	te2 := &scriptDelEnv{trashEnv: te, hold: hold}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, _ := io.ReadAll(r.Body); strings.Contains(string(b), "HOLD") {
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}
		w.Write([]byte("{}"))
	}))
	t.Cleanup(up.Close)
	gl := &openingLauncher{port: up.Listener.Addr().(*net.TCPAddr).Port, dir: te.dir}
	cfg := svc.Config()
	so := scheduler.Options{View: &scriptNodeView{&fakeView{ch: make(chan struct{}, 1)}}, Prober: noProber{}, Launcher: &fakeLauncher{port: gl.port},
		Workers: gl, Needs: scheduler.NeedFunc(testNeed), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Scripts: scheduler.ScriptDeps{Engines: d, FileSize: func(rel string) (int64, bool) { // as cmd/llm-scheduler scriptDeps
			fi, err := os.Stat(filepath.Join(te.dir, filepath.FromSlash(rel)))
			if err != nil || !fi.Mode().IsRegular() {
				return 0, false
			}
			return fi.Size(), true
		}}}
	e := &env{t: t, cfg: cfg, upstream: up, logs: &syncBuf{}}
	o := Options{Config: svc, Audit: cs, BenchStore: st, Engines: d, Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Now: time.Now,
		trashOps:        &modelfiles.Ops{Mkdir: func(p string, m fs.FileMode) error { return os.Mkdir(p, m) }, Rename: os.Rename, Access: func(string) error { return nil }},
		trashUnloadWait: time.Second, trashClearEvery: -1, keyExpiryEvery: -1, modelsWritable: func(string) (bool, bool) { return true, true }}
	for _, m := range mods {
		m(&so, &o)
	}
	withTestProjector(&so, cfg)
	if sched, err = scheduler.New(cfg, so); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sched.Run(ctx); close(done) }()
	e.sched = sched
	srv = New(cfg, sched, o)
	e.api, e.front = srv, httptest.NewServer(srv)
	t.Cleanup(func() {
		e.front.CloseClientConnections()
		e.front.Close()
		cancel()
		<-done
		srv.Close()
		for _, h := range gl.open {
			h.Close()
		}
	})
	te.env = e
	se := te2
	se.engines, se.gl = d, gl
	if st, m := e.cdo("POST", "/api/engines/toy/active", `{"build":"b2"}`, nil); st != 200 {
		t.Fatalf("activate: %d %v", st, m)
	}
	return se
}

// toyFileScript names its file in an option no part of core knows.
const toyFileScript = `
def plan(req, fleet):
    e = %ENGINE%
    f = files.path(req.options["weights"])
    r = role("n1", e, program = "server", args = ["--weights", str(f), "--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 1000, ram_mib = 10), name = "serve")
    return plan([r], api = "chat", health = "/health", keep = "on_demand", ready_timeout_s = 60)
`

func toyScriptFor(engineCall string) string {
	return strings.Replace(toyFileScript, "%ENGINE%", engineCall, 1)
}

func (se *scriptDelEnv) profile(id string, spec map[string]any) {
	se.t.Helper()
	spec["id"] = id
	if st, m := se.cdo("POST", "/api/config/profiles", engToJSON(spec), nil); st != 200 && st != 201 {
		se.t.Fatalf("profile %s: %d %v", id, st, m)
	}
}

func (se *scriptDelEnv) script(id, engineCall string, engines map[string]any) {
	se.t.Helper()
	spec := map[string]any{"kind": "script", "script": toyScriptFor(engineCall), "options": map[string]any{"weights": "w.gguf"}}
	if engines != nil {
		spec["engines"] = engines
	}
	se.profile(id, spec)
}

func (se *scriptDelEnv) chat(id string) (int, string) {
	se.t.Helper()
	resp := se.post("/v1/chat/completions", `{"model":"`+id+`","messages":[{"role":"user","content":"hi"}]}`)
	b := body(se.t, resp)
	return resp.StatusCode, b
}

func (se *scriptDelEnv) load(id string) {
	se.t.Helper()
	if st, b := se.chat(id); st != 200 {
		se.t.Fatalf("load %s: %d %s", id, st, b)
	}
}

func (se *scriptDelEnv) instance(id string) *scheduler.InstanceStatus {
	se.t.Helper()
	st, err := se.sched.Status(context.Background())
	if err != nil {
		se.t.Fatal(err)
	}
	for i := range st.Instances {
		if st.Instances[i].Profile == id {
			return &st.Instances[i]
		}
	}
	return nil
}

func (se *scriptDelEnv) del(body string) (int, map[string]any) {
	se.t.Helper()
	return se.cdo("POST", "/api/models/delete/w.gguf", body, trashUI)
}

// refused: the delete is 409 in_use with every part of want, and nothing
// changed.
func (se *scriptDelEnv) refused(body string, want ...string) {
	se.t.Helper()
	before, rev := se.profileIDs(), se.svc.Revision()
	st, m := se.del(body)
	if st != 409 || errOf(m)["reason"] != "in_use" {
		se.t.Fatalf("%s: %d %v, want 409 in_use", body, st, m)
	}
	msg, _ := errOf(m)["message"].(string)
	for _, w := range want {
		if !strings.Contains(msg, w) {
			se.t.Fatalf("%s: message %q, want %q in it", body, msg, w)
		}
	}
	if !se.has("w.gguf") || engToJSON(se.profileIDs()) != engToJSON(before) || se.svc.Revision() != rev {
		se.t.Fatalf("%s: a refused delete changed something", body)
	}
	if ents, _ := os.ReadDir(filepath.Join(se.dir, ".trash")); len(ents) != 0 {
		se.t.Fatalf("%s: left in the trash folder: %v", body, ents)
	}
}

const (
	plainDelete     = `{"comment":"x"}`
	dryDelete       = `{"comment":"x","dry_run":true}`
	interruptDelete = `{"comment":"x","interrupt":true}`
	interruptDry    = `{"comment":"x","interrupt":true,"dry_run":true}`
)

// A file a script profile names is not deleted: loaded or not (then the
// profile was never planned), with or without a kind: llama profile of the
// same file, dry run or not, and not with interrupt either.
func TestModelDelete_FileOnlyAScriptProfileNames(t *testing.T) { checkFileAScriptNames(t, false) }

func TestModelDelete_FileOnlyAScriptProfileNames_BuiltinCopy(t *testing.T) {
	checkFileAScriptNames(t, true)
}

func checkFileAScriptNames(t *testing.T, builtinCopy bool) {
	for _, tc := range []struct {
		name         string
		loaded, copy bool
	}{
		{"never planned", false, builtinCopy},
		{"loaded", true, builtinCopy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := newScriptDelEnv(t)
			se.file("w.gguf", "GGUF-weights")
			se.script("m", `engine("toy")`, nil)
			if tc.copy {
				se.profile("m--llama", map[string]any{"model": "w.gguf", "ctx": 2048, "needs_mib": 100})
			}
			want := []string{"script profile m names it (option weights)"}
			if tc.loaded {
				se.load("m")
				want = append(want, "m is ready")
			}
			for _, b := range []string{dryDelete, plainDelete, interruptDry, interruptDelete} {
				se.refused(b, want...)
			}
			if tc.loaded != (se.instance("m") != nil) {
				t.Fatal("the refused interrupt touched the instance")
			}
			// the profile gone (and unloaded), the file may go
			if tc.loaded {
				if err := se.sched.UnloadFor(context.Background(), "m", true, "test"); err != nil {
					t.Fatal(err)
				}
				eventually(t, "m unloaded", func() bool { return se.instance("m") == nil })
			}
			if st, m := se.cdo("DELETE", "/api/config/profiles/m", "", nil); st != 200 {
				t.Fatalf("delete profile: %d %v", st, m)
			}
			if st, m := se.del(plainDelete); st != 200 || se.has("w.gguf") {
				t.Fatalf("delete once free: %d %v", st, m)
			}
		})
	}
}

// computedName is a script whose text and options never hold the file's name.
const computedName = `
def plan(req, fleet):
    f = files.path(req.options["base"] + "." + "gguf")
    r = role("n1", engine("toy"), program = "server", args = ["--weights", str(f), "--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 1000, ram_mib = 10), name = "serve")
    return plan([r], api = "chat", health = "/health", keep = "on_demand", ready_timeout_s = 60)
`

// What a plan named counts although no text of the profile names the file:
// an instance's, which interrupt unloads as any instance.
func TestModelDelete_RecordedFilesOfAnInstance(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.profile("c", map[string]any{"kind": "script", "script": computedName, "options": map[string]any{"base": "w"}})
	se.load("c")
	se.refused(dryDelete, "c is ready")
	se.refused(plainDelete, "c is ready")
	st, m := se.del(interruptDry)
	if st != 200 || !strings.Contains(engToJSON(m["would_interrupt"]), `"profile":"c"`) {
		t.Fatalf("interrupt dry run: %d %v", st, m)
	}
	if st, m = se.del(interruptDelete); st != 200 || se.has("w.gguf") || se.instance("c") != nil || !strings.Contains(engToJSON(m["interrupted"]), `"profile":"c"`) {
		t.Fatalf("interrupt: %d %v", st, m)
	}
	if engToJSON(se.profileIDs()) != `["c"]` {
		t.Fatalf("profiles: %v", se.profileIDs())
	}
}

// benchRun adds a queued benchmark run whose suite has a step on profile;
// the returned func takes it out.
func (se *scriptDelEnv) benchRun(id, profile string) func() {
	se.t.Helper()
	if _, err := se.bs.DB().Exec(`INSERT INTO runs (id, suite_id, suite_name, state, queued_at, started_at, finished_at, version, suite) VALUES (?,'s','S','queued',1,0,0,'v',?)`,
		id, `{"steps":[{"profile":"`+profile+`"}]}`); err != nil {
		se.t.Fatal(err)
	}
	return func() {
		if _, err := se.bs.DB().Exec(`DELETE FROM runs WHERE id = ?`, id); err != nil {
			se.t.Fatal(err)
		}
	}
}

// A benchmark run of a profile whose plan alone names the file refuses the
// delete, with interrupt too, and the instance stays. A run of another
// profile does not.
func TestModelDelete_RunOfAProfileOnlyItsPlanNamesTheFile(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.profile("c", map[string]any{"kind": "script", "script": computedName, "options": map[string]any{"base": "w"}})
	se.load("c")
	se.benchRun("r0", "another")
	end := se.benchRun("r1", "c")
	for _, b := range []string{dryDelete, plainDelete, interruptDry, interruptDelete} {
		se.refused(b, "c is ready", "benchmark run(s) r1 use it")
	}
	if se.instance("c") == nil {
		t.Fatal("the refused interrupt unloaded the instance")
	}
	end()
	if st, m := se.del(interruptDelete); st != 200 || se.has("w.gguf") {
		t.Fatalf("interrupt without the run: %d %v", st, m)
	}
}

// What the plan of a queued request names counts as an instance's does.
func TestModelDelete_RecordedFilesOfAQueuedPlan(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.file("other.gguf", "GGUF-other")
	se.profile("busy", map[string]any{"kind": "script", "script": computedName, "options": map[string]any{"base": "other"}})
	se.profile("c", map[string]any{"kind": "script", "script": computedName, "options": map[string]any{"base": "w"}})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer sync.OnceFunc(func() { close(se.hold) })()
	se.load("busy")
	ask := func(id string, code *int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(se.front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"`+id+`","messages":[{"role":"user","content":"HOLD"}]}`))
			if err == nil {
				resp.Body.Close()
				*code = resp.StatusCode
			}
		}()
	}
	var c1, c2 int
	ask("busy", &c1)
	eventually(t, "busy serves", func() bool { in := se.instance("busy"); return in != nil && in.InFlight == 1 })
	ask("c", &c2)
	eventually(t, "c is queued with a plan", func() bool {
		q, err := se.sched.QueuedFiles(context.Background())
		return err == nil && len(q["c"]) == 1
	})
	se.refused(dryDelete, "request(s) for c are queued")
	se.refused(plainDelete, "request(s) for c are queued")
	end := se.benchRun("r1", "c")
	se.refused(interruptDry, "request(s) for c are queued", "benchmark run(s) r1 use it")
	se.refused(interruptDelete, "request(s) for c are queued", "benchmark run(s) r1 use it")
	end()
	if st, m := se.del(interruptDelete); st != 200 || se.has("w.gguf") || !strings.Contains(engToJSON(m["interrupted"]), `"queued_cancelled":1`) {
		t.Fatalf("interrupt: %d %v", st, m)
	}
	if se.instance("busy") == nil {
		t.Fatal("another file's instance was unloaded")
	}
}

// Which options and script texts name w.gguf, through the API.
func TestModelDelete_WhatNamesTheFile(t *testing.T) {
	const noRun = "def plan(req, fleet):\n    fail(\"never planned\")\n"
	for _, tc := range []struct {
		name    string
		options map[string]any
		script  string
		where   string // "" : the delete goes ahead
	}{
		{"a bare name", map[string]any{"x": "w.gguf"}, noRun, "option x"},
		{"a relative path to it", map[string]any{"x": "./w.gguf"}, noRun, "option x"},
		{"an absolute path", map[string]any{"x": "/somewhere/w.gguf"}, noRun, "option x"},
		{"a link to it", map[string]any{"x": "link.gguf"}, noRun, "option x"},
		{"in a longer text", map[string]any{"x": "--weights=w.gguf --n 3"}, noRun, "option x"},
		{"an option's name", map[string]any{"w.gguf": 1}, noRun, "option w.gguf"},
		{"a string of the script", nil, noRun + "F = \"w.gguf\"\n", "its script, line 3"},
		{"an escaped string of the script", nil, noRun + "F = \"w\\x2egguf\"\n", "its script, line 3"},
		{"only a comment", nil, noRun + "# was w.gguf\n", ""},
		{"a longer file's name ends with it", map[string]any{"x": "my-w.gguf"}, noRun, ""},
		{"a longer file's name starts with it", map[string]any{"x": "w.gguf.old"}, noRun, ""},
		{"another file whose name has it after a space", map[string]any{"x": "my w.gguf"}, noRun, ""},
		{"another file of that name in a folder", map[string]any{"x": "sub/w.gguf"}, noRun, ""},
		{"a path of that name where nothing is", map[string]any{"x": "gone/w.gguf"}, noRun, "option x"},
		{"a folder of that name", map[string]any{"x": "w.gguf/part"}, noRun, ""},
		{"another case", map[string]any{"x": "W.gguf"}, noRun, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := newScriptDelEnv(t)
			for _, f := range []string{"w.gguf", "my-w.gguf", "w.gguf.old", "my w.gguf"} {
				se.file(f, "GGUF-"+f)
			}
			if err := os.Mkdir(filepath.Join(se.dir, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			se.file("sub/w.gguf", "GGUF-another")
			if err := os.Symlink("w.gguf", filepath.Join(se.dir, "link.gguf")); err != nil {
				t.Fatal(err)
			}
			spec := map[string]any{"kind": "script", "script": tc.script}
			if tc.options != nil {
				spec["options"] = tc.options
			}
			se.profile("m", spec)
			if tc.where != "" {
				se.refused(dryDelete, "script profile m names it ("+tc.where+")")
				se.refused(plainDelete, "script profile m names it ("+tc.where+")")
				return
			}
			if st, m := se.del(plainDelete); st != 200 || se.has("w.gguf") {
				t.Fatalf("delete: %d %v", st, m)
			}
		})
	}
}

// A script profile that names the file and is written while a delete runs:
// the delete is undone. With kind: llama profiles to take out, their
// revision does not match any more; without, the names are read again.
func TestModelDelete_ScriptProfileWrittenMeanwhile(t *testing.T) {
	checkWrittenMeanwhile(t, false, "in_use", `["late"]`)
}

func TestModelDelete_ScriptProfileWrittenMeanwhile_BuiltinCopy(t *testing.T) {
	checkWrittenMeanwhile(t, true, "config_refused", `["late","m--llama"]`)
}

func checkWrittenMeanwhile(t *testing.T, builtinCopy bool, reason, left string) {
	for _, tc := range []struct {
		copy         bool
		reason, left string
	}{
		{builtinCopy, reason, left},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			se := newScriptDelEnv(t)
			se.file("w.gguf", "GGUF-weights")
			if tc.copy {
				se.profile("m--llama", map[string]any{"model": "w.gguf", "ctx": 2048, "needs_mib": 100})
			}
			se.api.opts.trashStop = func(step string) bool {
				if step == "delete:after-record" {
					se.script("late", `engine("toy")`, nil)
				}
				return false
			}
			st, m := se.del(plainDelete)
			if st != 409 || errOf(m)["reason"] != tc.reason || !se.has("w.gguf") {
				t.Fatalf("%d %v", st, m)
			}
			if engToJSON(se.profileIDs()) != tc.left {
				t.Fatalf("profiles: %v", se.profileIDs())
			}
			if _, l := se.cdo("GET", "/api/models/trash", "", nil); len(l["items"].([]any)) != 0 {
				t.Fatalf("trash: %v", l)
			}
		})
	}
}

// A file that kind: llama profiles alone name is deleted and takes them with
// it, whatever script profiles of other files there are.
func TestModelDelete_LlamaProfilesUnchanged(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.file("v.gguf", "GGUF-other")
	se.profile("l1", map[string]any{"model": "w.gguf", "ctx": 2048, "needs_mib": 100})
	se.profile("l2", map[string]any{"model": "v.gguf", "ctx": 2048, "needs_mib": 100})
	se.profile("m", map[string]any{"kind": "script", "script": toyScriptFor(`engine("toy")`), "options": map[string]any{"weights": "v.gguf"}})
	se.load("m")
	st, m := se.del(dryDelete)
	if st != 200 || engToJSON(m["profiles"]) != `["l1"]` || m["would_interrupt"] != nil {
		t.Fatalf("dry run: %d %v", st, m)
	}
	st, m = se.del(plainDelete)
	if st != 200 || engToJSON(m["profiles_removed"]) != `["l1"]` || se.has("w.gguf") || !se.has("v.gguf") {
		t.Fatalf("delete: %d %v", st, m)
	}
	if st, m := se.cdo("POST", "/api/models/trash/"+m["trash_id"].(string)+"/restore", plainDelete, trashUI); st != 200 || !se.has("w.gguf") {
		t.Fatalf("restore: %d %v", st, m)
	}
	if engToJSON(se.profileIDs()) != `["l1","l2","m"]` || se.instance("m") == nil {
		t.Fatalf("profiles: %v", se.profileIDs())
	}
}

// Which uses of an engine build that is not the active one keep it from
// being removed.
func TestEngineDelete_BuildOnlyAScriptProfileUses(t *testing.T) {
	byOption := `engine("toy", build = req.options.get("build"))`
	for _, tc := range []struct {
		name, call string
		options    map[string]any
		pins       map[string]any
		loaded     bool
		want       int
		detail     string
	}{
		{"pinned by the engines field, not loaded", `engine("toy")`, nil, map[string]any{"toy": "b1"}, false, 409, `"kind":"pin"`},
		{"pinned by the engines field, loaded", `engine("toy")`, nil, map[string]any{"toy": "b1"}, true, 409, `"kind":"instance"`},
		{"named in the script, loaded", `engine("toy", build = "b1")`, nil, nil, true, 409, `"kind":"instance"`},
		{"named in the script, not loaded", `engine("toy", build = "b1")`, nil, nil, false, 409, `"kind":"script_mention","line":3,`},
		{"named in an option, loaded", byOption, map[string]any{"build": "b1"}, nil, true, 409, `"kind":"instance"`},
		{"named in an option, not loaded", byOption, map[string]any{"build": "b1"}, nil, false, 409, `"kind":"script_mention","message":"profile m (stage production): it names build b1 (option build)`},
		{"another build in the option", byOption, map[string]any{"build": "b2"}, nil, false, 200, ""},
		{"a longer build name", byOption, map[string]any{"build": "b1-x"}, nil, false, 200, ""},
		{"pinned to another build", `engine("toy")`, map[string]any{"note": "not b1"}, map[string]any{"toy": "b2"}, false, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := newScriptDelEnv(t)
			se.file("w.gguf", "GGUF-weights")
			opts := map[string]any{"weights": "w.gguf"}
			for k, v := range tc.options {
				opts[k] = v
			}
			spec := map[string]any{"kind": "script", "script": toyScriptFor(tc.call), "options": opts}
			if tc.pins != nil {
				spec["engines"] = tc.pins
			}
			se.profile("m", spec)
			if tc.loaded {
				se.load("m")
			}
			st, m := se.cdo("DELETE", "/api/engines/toy/b1", "", nil)
			if st != tc.want || (tc.detail != "" && !strings.Contains(engToJSON(m["uses_detail"]), tc.detail)) {
				t.Fatalf("%d %s, want %d with %s", st, engToJSON(m), tc.want, tc.detail)
			}
			if on := se.engines.OnDisk(enginestore.Ref{Engine: "toy", Build: "b1"}); on != (tc.want == 409) {
				t.Fatalf("on disk: %v", on)
			}
		})
	}
}

// A profile that holds the build's name and cannot use the engine is not a
// use of it.
func TestEngineDelete_BuildNameOfAnotherEngine(t *testing.T) {
	se := newScriptDelEnv(t)
	if _, err := se.engines.Import(enginePkg(t, "other", "b1")); err != nil {
		t.Fatal(err)
	}
	se.profile("m", map[string]any{"kind": "script", "script": toyScriptFor(`engine("other", build = "b1")`)})
	if st, m := se.cdo("DELETE", "/api/engines/toy/b1", "", nil); st != 200 {
		t.Fatalf("%d %v", st, m)
	}
}

// familyScript names an engine by name only (its active build), one file in
// a folder in the script and one through an option.
const familyScript = `
def plan(req, fleet):
    e = engine("toy")
    main = files.path("family/main.gguf")
    aux = files.path(req.options["aux"])
    r = role("n1", e, program = "server", args = ["--main", str(main), "--aux", str(aux), "--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 1000, ram_mib = 10), name = "serve")
    return plan([r], api = "chat", health = "/health", keep = "on_demand", ready_timeout_s = 60)
`

func newFamilyEnv(t *testing.T) *scriptDelEnv {
	t.Helper()
	se := newScriptDelEnv(t)
	if err := os.Mkdir(filepath.Join(se.dir, "family"), 0o755); err != nil {
		t.Fatal(err)
	}
	se.file("family/main.gguf", "GGUF-main")
	se.file("family/aux.gguf", "GGUF-aux")
	se.profile("pic", map[string]any{"kind": "script", "script": familyScript, "options": map[string]any{"aux": "family/aux.gguf"}})
	return se
}

// Files in folders: the delete route takes no name with a folder, and the
// check itself knows them.
func TestModelDelete_FilesInAFolder(t *testing.T) {
	se := newFamilyEnv(t)
	for _, load := range []bool{false, true} {
		if load {
			se.load("pic")
			if in := se.instance("pic"); in == nil || in.Script == nil || engToJSON(in.Script.Files) != `["family/aux.gguf","family/main.gguf"]` {
				t.Fatalf("recorded files: %+v", in)
			}
		}
		for file, where := range map[string]string{"family/main.gguf": "its script, line 4", "family/aux.gguf": "option aux"} {
			if got := se.api.scriptsNamingFile(file); len(got) != 1 || got[0] != "script profile pic names it ("+where+")" {
				t.Fatalf("%s: %v", file, got)
			}
			for _, key := range []string{file, strings.ReplaceAll(file, "/", "%2F")} {
				if st, m := se.cdo("POST", "/api/models/delete/"+key, plainDelete, trashUI); st != 400 || errOf(m)["reason"] != "bad_name" || !se.has(file) {
					t.Fatalf("%s: %d %v", key, st, m)
				}
			}
		}
	}
	// another file of the last name, outside the folder, is not theirs
	se.file("main.gguf", "GGUF-another")
	if got := se.api.scriptsNamingFile("main.gguf"); len(got) != 0 {
		t.Fatalf("main.gguf: %v", got)
	}
	if st, m := se.cdo("POST", "/api/models/delete/main.gguf", plainDelete, trashUI); st != 200 || !se.has("family/main.gguf") {
		t.Fatalf("main.gguf: %d %v", st, m)
	}
}

// A script that names an engine without a build runs its active build. That
// build stays: as the active one while there are others, as the last one
// because the script names the engine, and while an instance runs it. A
// build that is none of these is free: the script's next plan does not use it.
func TestEngineDelete_ActiveBuildOfAScriptsEngine(t *testing.T) {
	se := newFamilyEnv(t) // toy b1 and b2, b2 active
	del := func(build string, want int, detail string) {
		t.Helper()
		st, m := se.cdo("DELETE", "/api/engines/toy/"+build, "", nil)
		if st != want || !strings.Contains(engToJSON(m["uses_detail"]), detail) {
			t.Fatalf("delete %s: %d %s, want %d with %s", build, st, engToJSON(m), want, detail)
		}
		if on := se.engines.OnDisk(enginestore.Ref{Engine: "toy", Build: build}); on != (want == 409) {
			t.Fatalf("%s on disk: %v", build, on)
		}
	}
	del("b2", 409, `"kind":"active"`)
	se.load("pic")
	if st, m := se.cdo("POST", "/api/engines/toy/active", `{"build":"b1"}`, nil); st != 200 {
		t.Fatalf("activate b1: %d %v", st, m)
	}
	del("b1", 409, `"kind":"active"`)
	del("b2", 409, `"kind":"instance"`)
	if err := se.sched.UnloadFor(context.Background(), "pic", true, "test"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pic unloaded", func() bool { return se.instance("pic") == nil })
	del("b2", 200, "")
	del("b1", 409, `"kind":"script_mention"`) // the last build
	se.load("pic")
}
