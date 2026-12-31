package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// fakeAPI is a scheduler API with the tool's routes only: a configuration
// with revisions, settings, plan answers per profile, a status with
// instances and a queue, load and unload, and chat completions.
type fakeAPI struct {
	t  *testing.T
	mu sync.Mutex

	revision int64
	profiles map[string]map[string]any
	settings map[string]any
	plans    map[string]map[string]any   // profile -> plan answer
	cmds     map[string]string           // profile -> the command a load of it reports
	insts    map[string]map[string]any   // loaded profile -> status instance
	queue    []map[string]any            // queue entries
	answers  map[string]func(int) string // model -> content of the n-th request
	chats    []map[string]any            // every chat request body
	calls    []string                    // "METHOD /path?query" of every request
	imports  int                         // imports that wrote
	loads    int                         // loads served (each instance's created time)
	// llama is the engine store's llama builds: build -> platform digests;
	// active the active build (GET /api/engines)
	llama  map[string]map[string]string
	active string
	// libs is the llama.star of a build that does not carry the tool's own
	// ("": the build has none); GET /api/engines/llama/{build}
	libs map[string]string
	// engineSettings is the configuration's engine_settings ({engine:
	// {key: value}}; nil: the section is not exported)
	engineSettings map[string]map[string]any
	// bumpOnSettings: the next so many settings reads find the
	// configuration one revision further (an edit between the tool's
	// export read and its settings read)
	bumpOnSettings int
	// bumpBeforeImport makes another writer change the configuration
	// between the tool's read and its import (a revision conflict).
	bumpBeforeImport bool
	// render: the plan of a script profile carries the args and env its own
	// script gives (runTwin), as the scheduler's does
	render bool
	// for group twins: nodeExtra are more fields of a node of GET
	// /api/nodes, scriptNodes the nodes a script sees (nil: node-1 only),
	// peaks its measured row by node, loadOn the nodes a load uses (nil:
	// node-1). A script profile whose plan answer is empty gets the whole
	// plan its script gives.
	nodeExtra   map[string]map[string]any
	scriptNodes []script.NodeFacts
	peaks       map[string]string
	loadOn      []string
	runs        []any // GET /api/needs' projection runs
	// models are the model files GET /api/models/{file} knows: size and
	// modification time
	models map[string][2]int64
	// events is the history: a load writes loadFinished, an unload
	// instanceUnloaded; onEvent may change or drop (nil) each
	events  []map[string]any
	onEvent func(map[string]any) map[string]any
	// finish is the finish_reason of an answer ("": stop); onLoad runs after
	// a load was served
	finish string
	// fault may fail a call ("METHOD path"): "500" answers an error and does
	// nothing, "drop" does it and loses the answer; "" serves it
	fault func(call string) string
	// how a load goes: "" ready at once, "starting", or "queued"
	loadAs string
	// late: a load shows up only after this many status reads
	late       int
	readyAfter int // a "starting" load is ready after this many status reads (0: never)
	reads      int // status reads since the load
	stopReads  int // an unloaded instance is still there, "stopping", for this many status reads
	platforms  map[string]string
	historyOff bool
	onLoad     func()
}

// event adds an event of the loaded instance of profile m to the history,
// seconds after its load.
func (f *fakeAPI) event(typ, m string, seconds int64, data map[string]any) {
	at, _ := time.Parse(time.RFC3339, str(f.insts[m]["created"]))
	e := map[string]any{"ts": at.UnixMilli() + seconds*1000, "type": typ, "severity": "info", "profile": m, "nodes": f.loadedOn(),
		"instance_key": "in-" + str(f.insts[m]["created"]), "summary": m + ": " + typ, "data": data}
	if f.onEvent != nil {
		e = f.onEvent(e)
	}
	if e != nil {
		f.events = append(f.events, e)
	}
}

func newFake(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, revision: 100, profiles: map[string]map[string]any{}, plans: map[string]map[string]any{},
		libs: map[string]string{}, cmds: map[string]string{}, insts: map[string]map[string]any{}, answers: map[string]func(int) string{},
		llama: map[string]map[string]string{"b1": {"linux-x86_64-cuda": "d1c", "linux-x86_64-vulkan": "d1v"},
			"b2": {"linux-x86_64-cuda": "d2c", "linux-x86_64-vulkan": "d2v"}}, active: "b1",
		platforms: map[string]string{"node-1": "linux-x86_64-cuda", "node-2": "linux-x86_64-cuda", "node-3": "linux-x86_64-vulkan"},
		models:    map[string][2]int64{"example.gguf": {4096, 1700000000000}, "other.gguf": {512, 1700000000001}},
		settings:  goSettings(map[string]any{"worker_model_dir": true, "cache_ram_mib": 2048})}
	return f
}

// goSettings is what GET /api/config/settings answers on a configuration
// at Potluck's defaults with over set: every setting of the settings scope
// (config.SettingFields), as the route lists them.
func goSettings(over map[string]any) map[string]any {
	c := &config.Config{Defaults: config.DefaultDefaults(), Logs: config.DefaultLogs()}
	out := map[string]any{}
	for _, f := range config.SettingFields(config.ScopeSettings) {
		out[f.Key] = config.SettingValue(c, f.Scope, f.Key)
	}
	for k, v := range over {
		if _, ok := out[k]; !ok {
			panic("goSettings: no setting " + k)
		}
		out[k] = v
	}
	return out
}

func (f *fakeAPI) start(t *testing.T) string {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv.URL
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		call += "?" + r.URL.RawQuery
	}
	f.calls = append(f.calls, call)
	body, _ := io.ReadAll(r.Body)
	var in map[string]any
	if len(body) > 0 {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&in); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
	}
	if _, ok := in["force"]; ok || strings.Contains(r.URL.RawQuery, "force") {
		f.t.Errorf("the tool sent force: %s %s", call, body)
	}
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if f.fault != nil {
		switch f.fault(r.Method + " " + r.URL.Path) {
		case "500":
			reply(500, map[string]any{"error": map[string]any{"type": "internal", "message": "a fault of the fake"}})
			return
		case "409":
			reply(409, map[string]any{"error": map[string]any{"type": "conflict", "message": "refused by the fake"}})
			return
		case "drop":
			reply = func(int, any) { panic(http.ErrAbortHandler) }
		}
	}
	if b, ok := strings.CutPrefix(r.URL.Path, "/api/engines/llama/"); ok && r.Method == "GET" {
		if _, ok := f.llama[b]; !ok {
			reply(404, map[string]any{"error": map[string]any{"type": "not_found", "message": "no engine build llama/" + b + " in the store"}})
			return
		}
		src, ok := f.libs[b]
		if !ok {
			src = lib.Llama
		}
		files := []map[string]any{{"path": "a_first.star", "sha256": sha("another file"), "size": 12}}
		if src != "" {
			files = append(files, map[string]any{"path": "llama.star", "sha256": sha(src), "size": len(src)})
		}
		reply(200, map[string]any{"engine": "llama", "build": b, "lib": files})
		return
	}
	if m, ok := strings.CutPrefix(r.URL.Path, "/api/models/"); ok && r.Method == "GET" {
		x, ok := f.models[m]
		if !ok {
			reply(404, map[string]any{"error": map[string]any{"type": "not_found", "message": "no model file " + m}})
			return
		}
		reply(200, map[string]any{"key": m, "file": m, "exists": x[0] > 0, "size_bytes": x[0], "added_at": x[1]})
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/needs":
		reply(200, map[string]any{"needs": []any{}, "projection": map[string]any{"projections": f.runs}})
	case "GET /api/nodes":
		var nodes []any
		for _, id := range sortedKeys(f.platforms) {
			n := map[string]any{"id": id, "name": id, "platform": f.platforms[id]}
			maps.Copy(n, f.nodeExtra[id])
			nodes = append(nodes, n)
		}
		reply(200, map[string]any{"nodes": nodes})
	case "GET /api/history":
		q := r.URL.Query()
		since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
		evs := []any{}
		for _, e := range f.events {
			if ts, _ := fnum(canon(e["ts"])); str(e["profile"]) == q.Get("profile") && int64(ts) >= since {
				evs = append(evs, e)
			}
		}
		on := "on"
		if f.historyOff {
			on = "off"
		}
		reply(200, map[string]any{"events": evs, "history": on})
	case "GET /api/config/export":
		doc := map[string]any{"format": "llm-scheduler-config/1", "revision": f.revision, "exported_at": 1,
			"settings": map[string]any{"worker_model_dir": true}, "tiers": []any{}, "profiles": f.profiles}
		if f.engineSettings != nil {
			doc["engine_settings"] = f.engineSettings
		}
		reply(200, doc)
	case "GET /api/engines":
		builds := []map[string]any{}
		for _, b := range sortedKeys(f.llama) {
			builds = append(builds, map[string]any{"build": b, "active": b == f.active, "platform_digests": f.llama[b]})
		}
		reply(200, map[string]any{"engines": []map[string]any{{"engine": "sdcpp", "active": "x", "builds": []any{}},
			{"engine": "llama", "active": f.active, "builds": builds}}})
	case "GET /api/config/settings":
		if f.bumpOnSettings > 0 {
			f.bumpOnSettings--
			f.revision++
		}
		reply(200, map[string]any{"revision": f.revision, "settings": f.settings, "settings_set": []string{"worker_model_dir"}})
	case "POST /api/config/import":
		if f.bumpBeforeImport {
			f.revision++
		}
		if m := r.Header.Get("If-Match"); m != strconv.FormatInt(f.revision, 10) {
			reply(409, map[string]any{"error": map[string]any{"type": "stale_revision", "message": "stale", "current_revision": f.revision}})
			return
		}
		if r.URL.Query().Get("replace") != "1" {
			reply(409, map[string]any{"error": map[string]any{"type": "conflict", "message": "a configuration exists"}})
			return
		}
		var doc struct {
			Profiles map[string]map[string]any `json:"profiles"`
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil {
			reply(400, map[string]any{"error": map[string]any{"type": "invalid", "message": err.Error()}})
			return
		}
		changed := !sameProfiles(f.profiles, doc.Profiles)
		if r.URL.Query().Get("dry_run") == "1" {
			reply(200, map[string]any{"revision": f.revision, "changed": changed, "dry_run": true, "diff": []any{}})
			return
		}
		f.profiles = doc.Profiles
		f.revision++
		f.imports++
		reply(200, map[string]any{"revision": f.revision, "changed": changed, "dry_run": false, "diff": []any{}})
	case "POST /api/config/profiles":
		if f.bumpBeforeImport {
			f.revision++
		}
		if m := r.Header.Get("If-Match"); m != strconv.FormatInt(f.revision, 10) {
			reply(409, map[string]any{"error": map[string]any{"type": "stale_revision", "message": "stale", "current_revision": f.revision}})
			return
		}
		id := str(in["id"])
		delete(in, "id")
		delete(in, "comment")
		if r.URL.Query().Get("dry_run") != "1" {
			f.profiles[id] = in
			f.revision++
		}
		reply(201, map[string]any{"id": id, "revision": f.revision, "changed": true, "dry_run": r.URL.Query().Get("dry_run") == "1", "diff": []any{}})
	case "POST /api/plan":
		p, ok := f.plans[str(in["model"])]
		if !ok {
			reply(404, map[string]any{"error": map[string]any{"type": "not_found", "message": "no profile"}})
			return
		}
		if body := f.profiles[str(in["model"])]; body != nil && kindOf(body) != "script" { // as the scheduler answers (TestGoPlanShape)
			for _, n := range list(p["placement"]) {
				if n := obj(n); n["role"] != nil || n["share"] != nil {
					f.t.Errorf("the plan of kind: llama profile %s has a role or a share: the scheduler gives neither", in["model"])
				}
			}
		}
		if body := f.profiles[str(in["model"])]; f.render && kindOf(body) == "script" {
			pl, err := runTwin(f.t, body, f, str(obj(body["engines"])["llama"]))
			if err != nil {
				reply(500, map[string]any{"error": map[string]any{"type": "script", "message": err.Error()}})
				return
			}
			if len(p) == 0 {
				p = scriptPlan(pl, str(obj(body["engines"])["llama"]))
			}
			for i, r := range list(obj(p["script"])["roles"]) {
				obj(r)["args"], obj(r)["env"], obj(r)["program"], obj(r)["node_name"] = pl.Roles[i].Args, pl.Roles[i].Env, pl.Roles[i].Program, pl.Roles[i].Node
			}
		}
		reply(200, p)
	case "GET /api/status":
		if f.loads > 0 {
			f.reads++
		}
		for m, v := range f.insts {
			if v["state"] == "stopping" {
				if f.stopReads--; f.stopReads < 0 {
					delete(f.insts, m)
				}
			}
			if v["state"] == "starting" && f.readyAfter > 0 && f.reads >= f.readyAfter {
				v["state"], v["waiters"] = "ready", 0
				f.event("loadFinished", m, 5, map[string]any{"outcome": "ready", "reason": ""})
			}
		}
		var insts []any
		for _, v := range f.insts {
			if f.late > 0 {
				f.late--
				continue
			}
			insts = append(insts, v)
		}
		reply(200, map[string]any{"instances": insts, "queue": f.queue, "config_revision": f.revision})
	case "POST /api/load":
		m := str(in["model"])
		cmd, ok := f.cmds[m]
		if !ok {
			reply(404, map[string]any{"error": map[string]any{"message": "no profile"}})
			return
		}
		f.loads++
		if f.loadAs == "queued" {
			f.queue = append(f.queue, map[string]any{"profile": m, "waiters": 1})
			reply(200, map[string]any{"msg": "loading", "model": m})
			return
		}
		in := f.instance(m, cmd)
		in["created"] = fmt.Sprintf("2026-12-28T09:%02d:00Z", f.loads)
		f.insts[m] = in
		if f.loadAs == "starting" {
			in["state"], in["waiters"] = "starting", 1
			if f.onLoad != nil {
				f.onLoad()
			}
			reply(200, map[string]any{"msg": "loading", "model": m})
			return
		}
		f.event("loadFinished", m, 5, map[string]any{"outcome": "ready", "reason": ""})
		if f.onLoad != nil {
			f.onLoad()
		}
		reply(200, map[string]any{"msg": "loading", "model": m})
	case "POST /api/unload":
		// as the scheduler without force: a loading or busy instance is
		// refused, and of a queue entry only the loads are withdrawn, the
		// clients' requests ("client") stay
		m := str(in["model"])
		// the scheduler's own error body (internal/api/api.go, unload):
		// code is the HTTP status, and the word is in reason
		refuse409 := func(message, reason string) {
			proxy.WriteError(w, http.StatusConflict, message, "invalid_request_error", reason, nil)
		}
		x := f.insts[m]
		if x != nil && (x["state"] == "starting" || fmt.Sprint(x["in_flight"]) != "0") {
			refuse409(m+" is busy", "busy")
			return
		}
		if x == nil {
			n := len(f.queue)
			f.queue = slices.DeleteFunc(f.queue, func(q map[string]any) bool { return q["profile"] == m && q["client"] == nil })
			switch {
			case len(f.queue) < n:
				reply(200, map[string]any{"msg": "withdrawn", "model": m, "withdrawn_queued_loads": 1, "still_queued": len(f.queue)})
			case queued(map[string]any{"queue": canon(f.queue)}, m):
				refuse409(m+" is not loaded; 1 waiting in the queue for it", "queued")
			default:
				reply(200, map[string]any{"msg": "not loaded", "model": m})
			}
			return
		}
		f.event("instanceUnloaded", m, 20, map[string]any{"reason": "api", "ended_normally": true})
		if x["state"] = "stopping"; f.stopReads == 0 {
			delete(f.insts, m)
		}
		reply(200, map[string]any{"msg": "ok", "model": m})
	case "POST /v1/chat/completions":
		f.chats = append(f.chats, in)
		m := str(in["model"])
		if _, ok := f.insts[m]; !ok {
			reply(503, map[string]any{"error": map[string]any{"message": "not loaded in this fake"}})
			return
		}
		n := 0
		for _, c := range f.chats {
			if str(c["model"]) == m {
				n++
			}
		}
		content := "the same answer"
		if a, ok := f.answers[m]; ok {
			content = a(n)
		}
		finish := "stop"
		if f.finish != "" {
			finish = f.finish
		}
		reply(200, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content, "reasoning_content": "thought"}, "finish_reason": finish}},
			"usage":   map[string]any{"prompt_tokens": 26, "completion_tokens": len(strings.Fields(content))},
			"timings": map[string]any{"predicted_per_second": 18.25, "prompt_per_second": 24.7}})
	default:
		f.t.Errorf("the tool called a route the fake does not serve: %s", call)
		reply(404, map[string]any{"error": map[string]any{"message": "no route"}})
	}
}

// instance is a ready status instance of profile m with command cmd; a
// script profile's instance carries its script view.
func (f *fakeAPI) instance(m, cmd string) map[string]any {
	in := map[string]any{"profile": m, "state": "ready", "cmd": cmd, "host_node": "node-1", "host": "node",
		"created": "2026-12-28T08:00:00Z", "in_flight": 0, "waiters": 0,
		"nodes": []any{map[string]any{"id": "node-1", "role": "host", "share": 1}}}
	if f.loadOn != nil {
		var nodes, roles []any
		for i, n := range f.loadOn {
			nodes = append(nodes, map[string]any{"id": n})
			roles = append(roles, map[string]any{"name": fmt.Sprintf("r%d", i), "node": n, "build": "b1", "serves": i == 0})
		}
		in["host_node"], in["nodes"], in["script"] = f.loadOn[0], nodes, map[string]any{"roles": roles}
		return in
	}
	if p := f.profiles[m]; p != nil && str(p["kind"]) == "script" {
		in["script"] = map[string]any{"roles": []any{map[string]any{"name": "host", "node": "node-1", "build": "b1", "serves": true,
			"env": map[string]any{"LLAMA_RPC_FILE_LOAD": "required"}}}, "measured_peak_mib": 6095}
	}
	return in
}

// loadedOn are the names of the nodes a load uses.
func (f *fakeAPI) loadedOn() []any {
	if f.loadOn == nil {
		return []any{"node-1"}
	}
	var out []any
	for _, n := range f.loadOn {
		out = append(out, n)
	}
	return out
}

// scriptPlan is the plan report of a script's plan (internal/scheduler
// script.go): the serving role's share is 1, the others' 0.
func scriptPlan(pl script.Plan, build string) map[string]any {
	var places, roles []any
	host := ""
	for _, r := range pl.Roles {
		role, share := "helper", 0
		if r.Serves {
			role, share, host = "host", 1, r.Node
		}
		places = append(places, map[string]any{"id": r.Node, "role": role, "share": share})
		roles = append(roles, map[string]any{"name": r.Name, "node": r.Node, "build": r.Build, "serves": r.Serves,
			"device_mib": r.Needs.DeviceMiB, "ram_mib": r.Needs.RAMMiB})
	}
	return map[string]any{"action": "start", "victims": []any{}, "host_node": host, "placement": places,
		"memory": map[string]any{"nodes": []any{}}, "script": map[string]any{"engines": map[string]any{"llama": build}, "roles": roles}}
}

func sameProfiles(a, b map[string]map[string]any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	var u, v any
	_ = json.Unmarshal(x, &u)
	_ = json.Unmarshal(y, &v)
	return fmt.Sprint(u) == fmt.Sprint(v)
}

// ---- the fixtures: one profile on one node, as the first twin was ----

const (
	goCmd   = "llama-server --host 192.0.2.50 --port 50061 -m /models/example.gguf -c 65536 --parallel 1 --api-key-file /run/potluck/launch/ln-1.key --n-gpu-layers 999 --fit off --jinja --cache-ram 0 --ctx-checkpoints 32 -lv 4 --checkpoint-near-min-step 2048 -ctk q4_0 -ctv q4_0 --flash-attn on --chat-template-kwargs '{\"enable_thinking\": false}' -t 6 --ctx-checkpoints-device 0"
	twinCmd = "llama-server --host 192.0.2.50 --port 50100 -m /models/example.gguf -c 65536 --parallel 1 --api-key-file /run/potluck/launch/ln-2.key --n-gpu-layers 999 --fit off --jinja --cache-ram 0 --ctx-checkpoints 32 -lv 4 --checkpoint-near-min-step 2048 -ctk q4_0 -ctv q4_0 --flash-attn on --chat-template-kwargs '{\"enable_thinking\": false}' -t 6 --ctx-checkpoints-device 0"
)

func llamaProfile() map[string]any {
	return map[string]any{"model": "example.gguf", "ctx": 65536, "kv_quant": "q4_0", "flash_attn": true, "needs_mib": 5953,
		"force_nodes": []any{"node-1"}, "host": "node", "load_timeout": "7m15s", "stage": "production",
		"aliases": []any{"example"}, "description": "An example model on one node.",
		"extra_args": []any{"--chat-template-kwargs", `{"enable_thinking": false}`, "-t", "6", "--ctx-checkpoints-device", "0"}}
}

// planPair is a real profile's two plans, the built-in one and its script
// twin's, with the ids replaced (testdata/plan_pair.json), read as the
// client reads an answer. Every plan of the fake is made from it, so it has
// the fields a real one has and no others.
type planPair struct {
	Profile     map[string]any `json:"profile"`
	TwinOptions map[string]any `json:"twin_options"`
	Settings    map[string]any `json:"settings"`
	Go          map[string]any `json:"go"`
	Twin        map[string]any `json:"twin"`
}

func realPair() planPair {
	b, err := os.ReadFile("testdata/plan_pair.json")
	if err != nil {
		panic(err)
	}
	var p planPair
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		panic(err)
	}
	return p
}

// goPlan is the built-in plan of a profile on node-1. Its memory row is one
// that is not projected (no projected_* buffers) and it has no host memory
// term, both of which the scheduler leaves out when it has no figures;
// tests of the buffers add them.
func goPlan() map[string]any {
	p := realPair().Go
	p["host_node"] = "node-1"
	obj(list(p["placement"])[0])["id"] = "node-1"
	row := obj(list(obj(p["memory"])["nodes"])[0])
	row["id"], row["node"], row["basis"] = "node-1", "node-1", "measured"
	for k := range row {
		if strings.HasPrefix(k, "projected_") || strings.HasPrefix(k, "runtime_") {
			delete(row, k)
		}
	}
	delete(p, "host_memory")
	obj(obj(p["memory"])["projection"])["llama_build"] = "b1" // the scheduler's own llama (figures.go projectedOn)
	return p
}

// twinPlan is the plan of its script twin: one role, and no memory section.
func twinPlan(build string) map[string]any {
	p := realPair().Twin
	p["host_node"] = "node-1"
	obj(list(p["placement"])[0])["id"] = "node-1"
	sc := obj(p["script"])
	sc["engines"] = map[string]any{"llama": build}
	r := obj(list(sc["roles"])[0])
	r["node"], r["node_name"], r["build"] = "node-1", "node-1", build
	return p
}

// fleet sets up the fake with profile "alpha" (and its plans and command).
func fleet(t *testing.T) (*fakeAPI, string) {
	f := newFake(t)
	f.profiles["alpha"] = llamaProfile()
	f.profiles["other"] = map[string]any{"model": "other.gguf", "ctx": 8192, "force_nodes": []any{"node-2"}, "host": "node"}
	f.plans["alpha"] = goPlan()
	f.plans["alpha--script"] = twinPlan("b1")
	f.cmds["alpha"], f.cmds["alpha--script"] = goCmd, twinCmd
	return f, f.start(t)
}

// tool runs the tool and returns its exit code, stdout and stderr.
func tool(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	return toolCtx(t, context.Background(), args...)
}

func toolCtx(t *testing.T, ctx context.Context, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	now := func() time.Time { return time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC) }
	code := run(ctx, args, &out, &errb, now)
	return code, out.String(), errb.String()
}

func decode[T any](t *testing.T, s string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, s)
	}
	return v
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// madeScript is single.star with its CL table at f's settings, as make
// writes it.
func madeScript(t *testing.T, f *fakeAPI) string {
	t.Helper()
	b, _ := json.Marshal(f.settings)
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	src, err := cltable.ForTwin(profiles.Single, lib.Llama, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	return src
}
