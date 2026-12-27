package launch

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

// TestOldShapedLaunchesGolden pins what a 0.1.12-shaped worker or host launch
// hands the runner: unit, program, argv, env, log and exit paths, OOM score
// adjustment and the key file's bytes. The golden file was written by this
// same test run against the tree at e8324b7 (before the 0.1.13 review
// fixes), so a difference means those commits changed the llama path.
// PLK_GOLDEN_UPDATE=1 rewrites it.
func TestOldShapedLaunchesGolden(t *testing.T) {
	plain := newEnv(t, true)
	g := newGeneric(t, true)
	if g.m.deps.Engines == nil || g.m.deps.Container == nil {
		t.Fatal("the generic env has the generic deps")
	}
	t.Run("plain", func(t *testing.T) { oldShaped(t, plain, plain.m) })
	t.Run("with generic and container deps", func(t *testing.T) { oldShaped(t, g.env, g.m) })
}

func oldShaped(t *testing.T, e *env, m *Manager) {
	os.WriteFile(filepath.Join(e.cfg.ModelDir, "m.gguf"), []byte("x"), 0o644)
	e.device = &agentproto.Device{Name: "Vulkan0", Backend: agentproto.BackendVulkan, FreeMiB: 9000, TotalMiB: 16000}
	e.setProbe("192.0.2.50:50052", true)
	root := filepath.Dir(e.cfg.StateDir)
	norm := func(s string) string {
		s = strings.ReplaceAll(s, root, "<root>")
		return strings.ReplaceAll(s, `\`, "/")
	}
	type rec struct {
		Unit, Path, LogPath, ExitPath string
		Args, Env                     []string
		OOMScoreAdjust                int
		KeyFile                       string `json:",omitempty"`
		Container                     bool
	}
	var got []rec
	add := func(keyPath string) {
		s := e.runner.lastSpec()
		r := rec{Unit: s.Unit, Path: norm(s.Path), LogPath: norm(s.LogPath), ExitPath: norm(s.ExitPath),
			OOMScoreAdjust: s.OOMScoreAdjust, Container: s.Image != "" || len(s.Mounts) != 0 || len(s.Ports) != 0 || s.MemoryLimitBytes != 0}
		for _, a := range s.Args {
			r.Args = append(r.Args, norm(a))
		}
		for _, v := range s.Env {
			r.Env = append(r.Env, norm(v))
		}
		if keyPath != "" {
			b, _ := os.ReadFile(keyPath)
			r.KeyFile = string(b)
		}
		got = append(got, r)
	}

	w := workerReq("ln-w")
	w.Worker.ExtraArgs = []string{"--threads", "4"}
	w.Worker.ExpectMiB = 500
	if _, ref := m.Start(context.Background(), w); ref != nil {
		t.Fatal(ref)
	}
	add("")
	m.Stop("ln-w", true)
	agenttest.Eventually(t, 5*time.Second, "worker gone", func() bool { return !e.runner.proc("potluck-launch-ln-w").alive() })
	e.run()
	e.waitState(agentproto.StateExited)

	host := agentproto.LaunchRequest{LaunchID: "ln-h", Role: agentproto.RoleHost, Release: "0.1.0", LeaseTTLS: 20,
		Host: &agentproto.HostSpec{Model: "m.gguf", Ctx: 4096, Parallel: 2, Workers: []string{"192.0.2.50:50052"},
			TensorSplit: []float64{1, 1}, APIKey: "abcdefghijklmnop1234", ExpectMiB: 1000, ExtraArgs: []string{"-fa", "on"}}}
	if _, ref := m.Start(context.Background(), host); ref != nil {
		t.Fatal(ref)
	}
	add(filepath.Join(e.cfg.StateDir, "launch", "ln-h.key"))

	b, _ := json.MarshalIndent(got, "", "  ")
	b = append(b, '\n')
	golden := filepath.Join("testdata", "oldshape.golden.json")
	if os.Getenv("PLK_GOLDEN_UPDATE") == "1" {
		if err := os.WriteFile(golden, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ReplaceAll(string(want), "\r\n", "\n") != string(b) {
		t.Fatalf("a 0.1.12-shaped launch changed:\n got %s\nwant %s", b, want)
	}
}
