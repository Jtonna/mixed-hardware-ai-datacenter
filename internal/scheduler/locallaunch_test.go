package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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
	bin, err := os.ReadFile(llamaharness.BuildFakeLlama(t))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "l1", Platforms: map[string]map[string][]byte{
		localTestPlatform: {"bin/server": bin}, "linux-x86_64": {"other": []byte("x")}}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(t.TempDir())
	if _, err := st.Import(src); err != nil {
		t.Fatal(err)
	}
	return st
}

func newLocalLaunch(t *testing.T, st enginestore.Store) *LocalLaunch {
	t.Helper()
	lo := ports.Free(t, "127.0.0.1")
	pa, err := instance.NewPortAllocator(lo, lo)
	if err != nil {
		t.Fatal(err)
	}
	models := t.TempDir()
	os.WriteFile(filepath.Join(models, "m.gguf"), []byte("gguf"), 0o644)
	l := &LocalLaunch{Launcher: &instance.ProcessLauncher{Ports: pa, StopGrace: time.Second, HealthInterval: 20 * time.Millisecond},
		Engines: st, Platform: localTestPlatform, Allowed: map[enginestore.Ref]bool{localRef: true}, ModelsDir: models,
		FilePath: func(rel string) (string, bool) {
			p := filepath.Join(models, rel)
			_, err := os.Stat(p)
			return p, err == nil && !strings.Contains(rel, "..")
		},
		KeyDir: filepath.Join(t.TempDir(), "local-launch")}
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	return l
}

func localSpec() agentproto.GenericSpec {
	return agentproto.GenericSpec{Engine: "toy", Build: "l1", Runtime: agentproto.RuntimeProgram, Program: "bin/server",
		Args:       []string{"--host", "{bind}", "--port", "{port}", "-m", "{file:m.gguf}", "--api-key-file", "{keyfile}", "--dir", "{engine_dir}"},
		Env:        map[string]string{"FAKELLAMA_HEALTH_KEY": "{key}", "FAKELLAMA_MODELS": "{models}", "CUDA_VISIBLE_DEVICES": ""},
		HealthPath: "/health", APIKey: "k-0123456789abcdefXYZ"}
}

func TestParseLocalBuilds(t *testing.T) {
	got, err := ParseLocalBuilds("llama/abc, toy/l1\n# a comment\n  vllm/0.9 # trailing\n\n")
	if err != nil {
		t.Fatal(err)
	}
	want := map[enginestore.Ref]bool{{Engine: "llama", Build: "abc"}: true, {Engine: "toy", Build: "l1"}: true, {Engine: "vllm", Build: "0.9"}: true}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for r := range want {
		if !got[r] {
			t.Fatalf("missing %v in %v", r, got)
		}
	}
	for _, bad := range []string{"llama", "llama/", "/b", "Llama/x", "a/b/c"} {
		if _, err := ParseLocalBuilds(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if m, err := ParseLocalBuilds(""); err != nil || len(m) != 0 {
		t.Fatalf("empty: %v %v", m, err)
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
		"empty list":  {func(g *agentproto.GenericSpec, l *LocalLaunch) { l.Allowed = nil }, "allowlist (LLM_SCHEDULER_LOCAL_ENGINE_BUILDS or LLM_SCHEDULER_LOCAL_ENGINE_BUILDS_FILE) is empty"},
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
// env, ready only with the key, the key file gone once it ends.
func TestLocalLaunch_StartsReadyStops(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "start.jsonl")
	t.Setenv("FAKELLAMA_START_LOG", logPath)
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
	if instance.APIKeyOf(ch) != g.APIKey || instance.AddrOf(ch) != "127.0.0.1:"+itoa(ch.Port()) {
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
	want := []string{prog, "--host", "127.0.0.1", "--port", itoa(ch.Port()), "-m", filepath.Join(l.ModelsDir, "m.gguf"), "--api-key-file", kf, "--dir", dir}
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

// Only builds with files for the scheduler's platform at start stay
// allowed: a later import or merge does not widen the allowlist.
func TestLocalLaunch_KeepPresent(t *testing.T) {
	st := localStore(t)
	l := &LocalLaunch{Engines: st, Platform: localTestPlatform, Allowed: map[enginestore.Ref]bool{
		localRef: true, {Engine: "toy", Build: "later"}: true, {Engine: "llama", Build: "x"}: true}}
	if got := l.KeepPresent(); !slices.Equal(got, []string{"llama/x", "toy/later"}) || len(l.Allowed) != 1 || !l.Allowed[localRef] {
		t.Fatalf("dropped %v, kept %v", got, l.Allowed)
	}
	l2 := &LocalLaunch{Engines: st, Platform: "scheduler-other", Allowed: map[enginestore.Ref]bool{localRef: true}}
	if got := l2.KeepPresent(); !slices.Equal(got, []string{"toy/l1"}) || len(l2.Allowed) != 0 {
		t.Fatalf("other platform: dropped %v, kept %v", got, l2.Allowed)
	}
}
