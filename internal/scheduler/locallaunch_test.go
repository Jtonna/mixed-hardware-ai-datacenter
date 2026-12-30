package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	llamaharness "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/harness"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/ports"
)

const localTestPlatform = "scheduler-test"

var localRef = enginestore.Ref{Engine: "toy", Build: "l1"}

// localStore is a store with toy/l1, whose program "server" for the
// scheduler's platform is the fake llama-server (and "other" for a node
// platform only).
func localStore(t *testing.T) *enginestore.Dir {
	t.Helper()
	return localStoreIn(t, t.TempDir())
}

// localStoreIn is localStore with its store under dir.
func localStoreIn(t *testing.T, dir string) *enginestore.Dir {
	t.Helper()
	bin, err := os.ReadFile(llamaharness.BuildFakeLlama(t))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "l1", Platforms: map[string]map[string][]byte{
		localTestPlatform: {"bin/server": bin}, "linux-x86_64": {"other": []byte("x")}}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(filepath.Join(dir, "engines"))
	if _, err := st.Import(src); err != nil {
		t.Fatal(err)
	}
	return st
}

func newLocalLaunch(t *testing.T, st enginestore.Store) *LocalLaunch {
	t.Helper()
	return newLocalLaunchIn(t, st, t.TempDir())
}

// newLocalLaunchIn is newLocalLaunch with its models and key folders
// under dir.
func newLocalLaunchIn(t *testing.T, st enginestore.Store, dir string) *LocalLaunch {
	t.Helper()
	lo := ports.Free(t, "127.0.0.1")
	pa, err := instance.NewPortAllocator(lo, lo)
	if err != nil {
		t.Fatal(err)
	}
	models := filepath.Join(dir, "models")
	if err := os.MkdirAll(models, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(models, "m.gguf"), []byte("gguf"), 0o644)
	l := &LocalLaunch{Launcher: &instance.ProcessLauncher{Ports: pa, StopGrace: time.Second, HealthInterval: 20 * time.Millisecond},
		Engines: st, Platform: localTestPlatform, Allowed: map[enginestore.Ref]string{}, ModelsDir: models,
		FilePath: func(rel string) (string, bool) {
			p := filepath.Join(models, rel)
			_, err := os.Stat(p)
			return p, err == nil && !strings.Contains(rel, "..")
		},
		KeyDir: filepath.Join(dir, "local-launch")}
	l.rootAsRoot = true // run as root in a container, the tests start roles as root unless they set RunAs
	if e, ok := LocalEntry(st, localRef, localTestPlatform); ok {
		_, l.Allowed[localRef], _ = strings.Cut(e, "@")
	}
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	return l
}

// localPin is the digest an allowlist entry gives ref as st holds it now.
func localPin(t *testing.T, st enginestore.Store, ref enginestore.Ref) string {
	t.Helper()
	e, ok := LocalEntry(st, ref, localTestPlatform)
	if !ok {
		t.Fatalf("%v has no files for %s", ref, localTestPlatform)
	}
	_, d, _ := strings.Cut(e, "@")
	return d
}

func localSpec() agentproto.GenericSpec {
	return agentproto.GenericSpec{Engine: "toy", Build: "l1", Runtime: agentproto.RuntimeProgram, Program: "bin/server",
		Args:       []string{"--host", "{bind}", "--port", "{port}", "-m", "{file:m.gguf}", "--api-key-file", "{keyfile}", "--dir", "{engine_dir}"},
		Env:        map[string]string{"FAKELLAMA_HEALTH_KEY": "{key}", "FAKELLAMA_MODELS": "{models}", "CUDA_VISIBLE_DEVICES": ""},
		HealthPath: "/health", APIKey: "k-0123456789abcdefXYZ"}
}

func TestParseLocalEngines(t *testing.T) {
	got, err := ParseLocalEngines("llama/abc@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, toy/l1@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n  vllm/0.9@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\t\n")
	if err != nil {
		t.Fatal(err)
	}
	want := map[enginestore.Ref]string{{Engine: "llama", Build: "abc"}: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", {Engine: "toy", Build: "l1"}: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", {Engine: "vllm", Build: "0.9"}: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"llama", "llama/", "llama/x", "/b@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "Llama/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "llama/x@sha256:abc", "llama@x=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"llama/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + "0", "llama/x@SHA256:" + strings.Repeat("a", 64), "llama/*@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "*/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "llama/b*@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "llama/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa,llama/x@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"llama/x/y@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "llama/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "# llama/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"} {
		if _, err := ParseLocalEngines(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if m, err := ParseLocalEngines("llama/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa llama/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil || len(m) != 1 {
		t.Fatalf("the same entry twice: %v %v", m, err)
	}
	if m, err := ParseLocalEngines(" , \n"); err != nil || len(m) != 0 {
		t.Fatalf("empty: %v %v", m, err)
	}
}

// At start, entries the store cannot run as pinned are dropped (with why);
// the matching one stays.
func TestLocalLaunch_KeepMatching(t *testing.T) {
	st := localStore(t)
	l := newLocalLaunch(t, st)
	pin := l.Allowed[localRef]
	l.Allowed[enginestore.Ref{Engine: "toy", Build: "gone"}] = pin
	l.Allowed[enginestore.Ref{Engine: "llama", Build: "x"}] = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	got := l.KeepMatching()
	if len(got) != 2 || !strings.HasPrefix(got[0], "llama/x@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa: ") || !strings.HasPrefix(got[1], "toy/gone@"+pin+": ") ||
		!strings.Contains(got[1], "the store has no files of it") || len(l.Allowed) != 1 || l.Allowed[localRef] != pin {
		t.Fatalf("dropped %q, kept %v", got, l.Allowed)
	}
	l.Allowed[localRef] = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if got := l.KeepMatching(); len(got) != 1 || !strings.Contains(got[0], "is not the one the allowlist") || len(l.Allowed) != 0 {
		t.Fatalf("other bytes: dropped %q, kept %v", got, l.Allowed)
	}
	if why := l.allows(localRef); !strings.HasPrefix(why, "local launches are off") {
		t.Fatalf("all dropped: %q", why)
	}
	if s := l.Status(); s.On || len(s.Dropped) != 3 || !strings.HasPrefix(s.Dropped[2].Refused, "dropped at start: engine build toy/l1 in the store is not the one") {
		t.Fatalf("status %+v", s)
	}
}

// What can never run on the scheduler's machine is refused before any key
// file is written or any port taken.
func TestLocalLaunch_Refusals(t *testing.T) {
	l := newLocalLaunch(t, localStore(t))
	cases := map[string]struct {
		mod  func(*agentproto.GenericSpec, *LocalLaunch)
		want string
	}{
		"not allowed": {func(g *agentproto.GenericSpec, l *LocalLaunch) { g.Build = "l2" }, "not in the scheduler machine's allowlist"},
		"empty list":  {func(g *agentproto.GenericSpec, l *LocalLaunch) { l.Allowed = nil }, "local launches are off: no engine build is allowed on the scheduler's machine; see docs/script-profiles.md"},
		"off":         {func(g *agentproto.GenericSpec, l *LocalLaunch) { l.Off = "no key folder" }, "local launches are off: no key folder"},
		"container": {func(g *agentproto.GenericSpec, l *LocalLaunch) {
			g.Runtime, g.Program = agentproto.RuntimeContainer, ""
		}, "never containers"},
		"port":           {func(g *agentproto.GenericSpec, l *LocalLaunch) { g.Port = 9000 }, "is chosen there"},
		"no health":      {func(g *agentproto.GenericSpec, l *LocalLaunch) { g.HealthPath = "" }, "needs a path starting with /"},
		"no key":         {func(g *agentproto.GenericSpec, l *LocalLaunch) { g.APIKey = "" }, "no valid api_key"},
		"key in args":    {func(g *agentproto.GenericSpec, l *LocalLaunch) { g.Args = append(g.Args, "--api-key", "{key}") }, "would be in its process list"},
		"bad env":        {func(g *agentproto.GenericSpec, l *LocalLaunch) { g.Env = map[string]string{"A-B": "x"} }, "is not a variable name"},
		"addr":           {func(g *agentproto.GenericSpec, l *LocalLaunch) { g.Args = append(g.Args, "{addr:w1}") }, "expanded by the scheduler"},
		"program escape": {func(g *agentproto.GenericSpec, l *LocalLaunch) { g.Program = "../x" }, "program"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l2 := *l
			g := localSpec()
			tc.mod(&g, &l2)
			_, err := l2.StartGeneric(context.Background(), GenericLaunchSpec{IID: 1, Profile: "p", Role: "host", Local: true, Spec: g})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			if ents, _ := os.ReadDir(l.KeyDir); len(ents) != 0 {
				t.Fatalf("key folder has %d files after a refusal", len(ents))
			}
		})
	}
	// a program the store has no file of for the scheduler's platform
	g := localSpec()
	g.Program = "other"
	if _, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 2, Profile: "p", Role: "host", Local: true, Spec: g}); err == nil ||
		!strings.Contains(err.Error(), "for the scheduler's platform scheduler-test") {
		t.Fatalf("other platform's program: %v", err)
	}
	if ents, _ := os.ReadDir(l.KeyDir); len(ents) != 0 {
		t.Fatalf("key folder has %d files after a failed start", len(ents))
	}
	// a model file outside the models folder
	g = localSpec()
	g.Args = append(g.Args, "{file:../etc/passwd}")
	if _, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 3, Profile: "p", Role: "host", Local: true, Spec: g}); err == nil ||
		!strings.Contains(err.Error(), "is not a model file under the scheduler's models folder") {
		t.Fatalf("file outside: %v", err)
	}
}

// A role on the scheduler's machine: the store's verified program, bound
// to 127.0.0.1 on the shared port range, its key only in a 0600 file and
// env, ready only with the key, the key file gone once it ends. It
// inherits nothing of the scheduler's environment (R4 pre-review finding
// 1c): only the base environment and its own env.
func TestLocalLaunch_StartsReadyStops(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "start.jsonl")
	t.Setenv("FAKELLAMA_SCHEDULER_SECRET", "s3cret") // in the scheduler's env: never the role's
	st := localStore(t)
	l := newLocalLaunch(t, st)
	os.WriteFile(filepath.Join(l.KeyDir, "stale.key"), []byte("old"), 0o600)
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(l.KeyDir); len(ents) != 0 {
		t.Fatal("Prepare left a stale key file")
	}
	g := localSpec()
	g.Env["FAKELLAMA_START_LOG"] = logPath
	ch, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 42, Profile: "p", Role: "host", Local: true, Spec: g,
		MaskKeys: map[string]string{"host": g.APIKey}})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Stop(instance.StopKill)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := ch.WaitHealthy(ctx); err != nil {
		t.Fatalf("not ready (the health poll must carry the key): %v %q", err, ch.Tail(20))
	}
	if instance.APIKeyOf(ch) != g.APIKey || instance.AddrOf(ch) != "127.0.0.1:"+strconv.Itoa(ch.Port()) {
		t.Fatalf("key %q addr %q", instance.APIKeyOf(ch), instance.AddrOf(ch))
	}
	kf := filepath.Join(l.KeyDir, "42-host.key")
	fi, err := os.Stat(kf)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file %v %v", fi, err)
	}
	if b, _ := os.ReadFile(kf); string(b) != g.APIKey+"\n" {
		t.Fatalf("key file holds %q", b)
	}
	prog, dir, _ := st.ProgramPath(localRef, localTestPlatform, "bin/server")
	argv := ch.Argv()
	want := []string{prog, "--host", "127.0.0.1", "--port", strconv.Itoa(ch.Port()), "-m", filepath.Join(l.ModelsDir, "m.gguf"), "--api-key-file", kf, "--dir", dir}
	if !slices.Equal(argv, want) {
		t.Fatalf("argv\n got %q\nwant %q", argv, want)
	}
	if strings.Contains(strings.Join(argv, " "), g.APIKey) {
		t.Fatal("the key is on the command line")
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec struct{ Env map[string]string }
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Env["FAKELLAMA_HEALTH_KEY"] != g.APIKey || rec.Env["FAKELLAMA_MODELS"] != l.ModelsDir {
		t.Fatalf("env %v", rec.Env)
	}
	if _, ok := rec.Env["FAKELLAMA_SCHEDULER_SECRET"]; ok {
		t.Fatalf("the role inherited the scheduler's environment: %v", rec.Env)
	}
	if v, ok := rec.Env["CUDA_VISIBLE_DEVICES"]; !ok || v != "" {
		t.Fatalf("CUDA_VISIBLE_DEVICES %q %v", v, ok)
	}
	ch.Stop(instance.StopGraceful)
	select {
	case <-ch.Exited():
	case <-time.After(15 * time.Second):
		t.Fatal("did not exit")
	}
	if _, err := os.Stat(kf); !os.IsNotExist(err) {
		t.Fatalf("key file still there after the exit: %v", err)
	}
}

// The allowlist pins bytes, not a name: a build of the store whose files
// for the scheduler's platform differ from its entry's digest is refused,
// at the plan check and at the start, the way the store lets one appear
// under an allowed name (another build made active, the allowed one
// removed, other content imported under its name: keyless API writes).
// Another build of the same engine is refused too, and the status shows
// it all, read only.
func TestLocalLaunch_PinnedBytes(t *testing.T) {
	st := localStore(t)
	l := newLocalLaunch(t, st)
	if s := l.Status(); !s.On || len(s.Allowed) != 1 || s.Allowed[0].Refused != "" || s.Allowed[0].Entry != "toy/l1@"+localPin(t, st, localRef) {
		t.Fatalf("status %+v", s)
	}
	// another build of the listed engine
	src := filepath.Join(t.TempDir(), "l2")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "l2", Platforms: map[string]map[string][]byte{
		localTestPlatform: {"bin/server": []byte("#!/bin/sh\necho other\n")}}}); err != nil {
		t.Fatal(err)
	}
	l2, err := st.Import(src)
	if err != nil {
		t.Fatal(err)
	}
	g := localSpec()
	g.Build = "l2"
	if err := l.Check(g); err == nil || !strings.Contains(err.Error(), "engine build toy/l2 is not in the scheduler machine's allowlist (LLM_SCHEDULER_LOCAL_ENGINES)") {
		t.Fatalf("another build of the engine: %v", err)
	}
	// the allowed name with other bytes: make l2 active, remove l1, import other bytes as l1
	if err := st.SetActive(l2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Remove(localRef, nil); err != nil {
		t.Fatal(err)
	}
	if why := l.allows(localRef); !strings.Contains(why, "the store has no files of it") {
		t.Fatalf("removed: %q", why)
	}
	swap := filepath.Join(t.TempDir(), "swap")
	if err := enginepkg.Write(swap, enginepkg.Spec{Engine: "toy", Build: "l1", Platforms: map[string]map[string][]byte{
		localTestPlatform: {"bin/server": []byte("#!/bin/sh\necho swapped\n")}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Import(swap); err != nil {
		t.Fatalf("the store refuses the same name again after a removal (then the name alone would do): %v", err)
	}
	why := l.allows(localRef)
	if !strings.Contains(why, "engine build toy/l1 in the store is not the one the allowlist (LLM_SCHEDULER_LOCAL_ENGINES) pins") {
		t.Fatalf("swapped bytes allowed: %q", why)
	}
	_, err = l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 9, Profile: "p", Role: "host", Local: true, Spec: localSpec()})
	if err == nil || !strings.Contains(err.Error(), "is not the one the allowlist") {
		t.Fatalf("start of swapped bytes: %v", err)
	}
	if ents, _ := os.ReadDir(l.KeyDir); len(ents) != 0 {
		t.Fatal("a key file after the refusal")
	}
	s := l.Status()
	if s.On != true || len(s.Allowed) != 1 || s.Allowed[0].Refused != why || len(s.Entries) != 2 {
		t.Fatalf("status %+v", s)
	}
	// a nil or empty allowlist: off, read only
	for _, off := range []*LocalLaunch{nil, {Engines: st, Platform: localTestPlatform}} {
		s := off.Status()
		if s.On || !strings.Contains(s.Off, "local launches are off") || s.Env != EnvLocalEngines || len(s.Allowed) != 0 {
			t.Fatalf("off status %+v", s)
		}
	}
}

// The R4 pre-review's bypass (finding 1): a keyless merge adds a platform
// to the allowed build (allowed while it is in use, the files already there
// untouched), and a role then loads a file of it. The entry pins the whole
// build, so after the merge the build is refused at the plan check and at
// the start.
func TestLocalLaunch_MergedPlatformIsRefused(t *testing.T) {
	st := localStore(t)
	l := newLocalLaunch(t, st)
	if why := l.allows(localRef); why != "" {
		t.Fatal(why)
	}
	src := filepath.Join(t.TempDir(), "merge")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "l1", Platforms: map[string]map[string][]byte{
		"zz-any": {"hook.so": []byte("not a library")}}}); err != nil {
		t.Fatal(err)
	}
	var arch bytes.Buffer
	if _, err := enginestore.Pack(src, &arch, enginestore.PackOptions{}); err != nil {
		t.Fatal(err)
	}
	res, err := st.ImportArchive(context.Background(), &arch, enginestore.ImportOptions{Merge: true})
	if err != nil || !slices.Equal(res.Added, []string{"zz-any"}) {
		t.Fatalf("merge: %v %+v", err, res)
	}
	want := "engine build toy/l1 in the store is not the one the allowlist (LLM_SCHEDULER_LOCAL_ENGINES) pins"
	if why := l.allows(localRef); !strings.Contains(why, want) || !strings.Contains(why, "a platform merged into it") {
		t.Fatalf("after the merge: %q", why)
	}
	g := localSpec()
	g.Env["LD_PRELOAD"] = "{engine_dir}/../zz-any/hook.so"
	if _, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 5, Profile: "p", Role: "host", Local: true, Spec: g}); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("start after the merge: %v", err)
	}
}
