package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// The test binary is the probe sandbox helper too: the sandbox starts
// /proc/self/exe with ProbeHelperArg, which here is this binary.
func init() {
	if len(os.Args) >= 2 && os.Args[1] == ProbeHelperArg {
		os.Exit(ProbeHelperMain())
	}
}

var (
	probeToolOnce sync.Once
	probeToolBin  []byte
	probeToolErr  error
)

// probeToolName is the tool's file name in the test packages.
func probeToolName() string {
	if runtime.GOOS == "windows" {
		return "probetool.exe"
	}
	return "probetool"
}

// probeTool builds testdata/probetool once and returns its bytes.
func probeTool(t *testing.T) []byte {
	t.Helper()
	probeToolOnce.Do(func() {
		dir, err := os.MkdirTemp("", "probetool-build-")
		if err != nil {
			probeToolErr = err
			return
		}
		defer os.RemoveAll(dir)
		out := filepath.Join(dir, probeToolName())
		cmd := exec.Command("go", "build", "-o", out, "./testdata/probetool")
		cmd.Env = append(os.Environ(), "GOFLAGS=-buildvcs=false", "CGO_ENABLED=0")
		if b, err := cmd.CombinedOutput(); err != nil {
			probeToolErr = err
			probeToolBin = b
			return
		}
		probeToolBin, probeToolErr = os.ReadFile(out)
	})
	if probeToolErr != nil {
		t.Fatalf("build probetool: %v %s", probeToolErr, probeToolBin)
	}
	return probeToolBin
}

// probeStore imports a package with the probe tool for this platform (and
// extra tools, and tools of other platforms) and returns the store root and
// a host on it.
func probeStore(t *testing.T, extra map[string][]byte, other map[string]map[string][]byte) (string, *probeHost) {
	t.Helper()
	plat := DefaultToolsPlatform()
	tools := map[string][]byte{probeToolName(): probeTool(t)}
	for k, v := range extra {
		tools[k] = v
	}
	all := map[string]map[string][]byte{plat: tools}
	for k, v := range other {
		all[k] = v
	}
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "p1",
		Platforms: map[string]map[string][]byte{"linux-x86_64": {"serve": []byte("x")}}, Tools: all}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	st := enginestore.Open(root)
	if _, err := st.Import(src); err != nil {
		t.Fatal(err)
	}
	models := probeModels(t)
	os.WriteFile(filepath.Join(models, "w.bin"), []byte("weights"), 0o644)
	h := &probeHost{deps: ScriptDeps{Engines: st, ToolsPlatform: plat, ProbeTimeout: 20 * time.Second,
		FilePath: func(rel string) (string, bool) { return filepath.Join(models, rel), rel == "w.bin" },
		Sandbox:  testSandbox(models, root)}}
	return root, h
}

// probeModels is a models folder the sandbox uid can read (t.TempDir's
// parents are private to the test's user).
func probeModels(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "probe-models-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	os.Chmod(d, 0o755)
	return d
}

// testSandbox is the sandbox of the tests: the real one where it exists
// (Linux as root), else the development switch.
func testSandbox(protected ...string) ProbeSandbox {
	sb := ProbeSandbox{ProtectedDirs: protected}
	if m, _ := probeModeOf(sb, runtime.GOOS, os.Geteuid()); m != probeSandboxed {
		sb.UnsandboxedDev = true
	}
	return sb
}

type probeEcho struct {
	Args []string `json:"args"`
	Env  []string `json:"env"`
	Cwd  string   `json:"cwd"`
}

// The tool gets its arguments as a list (nothing is interpreted but file
// tokens), an environment with nothing of the scheduler's, and a fresh
// working folder that is removed afterwards.
func TestProbe_ArgvEnvAndWorkingFolder(t *testing.T) {
	t.Setenv("POTLUCK_TEST_SECRET", "do-not-leak")
	_, h := probeStore(t, nil, nil)
	args := []string{"echo", "a b; rm -rf / $(id) `x` | y > z", "{file:w.bin}", "--x={file:w.bin}"}
	out, err := h.Probe(context.Background(), "toy", "p1", probeToolName(), args)
	if err != nil {
		t.Fatal(err)
	}
	var e probeEcho
	if err := json.Unmarshal(out, &e); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(e.Args) != 4 || e.Args[0] != "echo" || e.Args[1] != args[1] || !strings.HasSuffix(e.Args[2], "w.bin") ||
		!strings.HasPrefix(e.Args[3], "--x=") || strings.Contains(strings.Join(e.Args, " "), "{file:") {
		t.Fatalf("args %q", e.Args)
	}
	for _, kv := range e.Env {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "HOME", "TMPDIR", "LC_ALL", "TMP", "TEMP", "USERPROFILE", "SYSTEMROOT":
		default:
			t.Errorf("inherited or unexpected variable %q", kv)
		}
		if strings.Contains(kv, "do-not-leak") {
			t.Errorf("the scheduler's environment reached the tool: %q", kv)
		}
	}
	if filepath.Base(e.Cwd) != "work" || !strings.Contains(e.Cwd, "potluck-probe-") {
		t.Fatalf("cwd %q", e.Cwd)
	}
	if _, err := os.Stat(e.Cwd); !os.IsNotExist(err) {
		t.Fatalf("working folder %s left behind: %v", e.Cwd, err)
	}
}

// Only a tool engine.json lists for this machine's platform runs; a file
// token outside the catalog is refused; Windows scripts are refused.
func TestProbe_OnlyListedToolsAndCatalogFiles(t *testing.T) {
	_, h := probeStore(t, map[string][]byte{"run.cmd": []byte("@echo {}\r\n")},
		map[string]map[string][]byte{"plan9-mips": {"elsewhere": []byte("other platform")}})
	ctx := context.Background()
	for _, tc := range []struct {
		build, tool string
		args        []string
		want        string
	}{
		{"p1", "elsewhere", nil, "is not listed by toy/p1 for platform"},
		{"p1", "serve", nil, "is not listed"}, // a node program is not a tool
		{"p1", "nope", nil, "is not listed"},
		{"p9", probeToolName(), nil, "not in the store"},
		{"p1", "run.cmd", nil, "Windows script"},
		{"p1", probeToolName(), []string{"{file:../etc/passwd}"}, "not in the catalog"},
		{"p1", probeToolName(), []string{"{file:other.bin}"}, "not in the catalog"},
	} {
		if _, err := h.Probe(ctx, "toy", tc.build, tc.tool, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s %v: err %v, want %q", tc.build, tc.tool, tc.args, err, tc.want)
		}
	}
}

// The tool's sha256 is checked right before it runs, on the bytes that run:
// a tool changed in the store keeping its size and modification time (so
// the store's stamp still trusts it) is refused.
func TestProbe_RechecksShaBeforeExec(t *testing.T) {
	root, h := probeStore(t, nil, nil)
	p := filepath.Join(root, "toy", "p1", "tools", DefaultToolsPlatform(), probeToolName())
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	b[len(b)-1] ^= 0xff
	os.Chmod(p, 0o755)
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(p, fi.ModTime(), fi.ModTime())
	_, err = h.Probe(context.Background(), "toy", "p1", probeToolName(), nil)
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("a changed tool ran: %v", err)
	}
}

// A tool that runs too long is killed at the timeout; one that writes too
// much is killed at the cap; a failing tool's stderr is in the error.
func TestProbe_TimeoutOutputCapAndFailure(t *testing.T) {
	skipUnderRace(t)
	_, h := probeStore(t, nil, nil)
	h.deps.ProbeTimeout = 500 * time.Millisecond
	start := time.Now()
	_, err := h.Probe(context.Background(), "toy", "p1", probeToolName(), []string{"sleep"})
	if err == nil || !strings.Contains(err.Error(), "did not finish within") {
		t.Fatalf("sleep: %v", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("timeout took %s", d)
	}
	h.deps.ProbeTimeout = 20 * time.Second
	start = time.Now()
	_, err = h.Probe(context.Background(), "toy", "p1", probeToolName(), []string{"flood"})
	if err == nil || !strings.Contains(err.Error(), "output is more than") {
		t.Fatalf("flood: %v", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("output cap took %s (not killed at the cap)", d)
	}
	_, err = h.Probe(context.Background(), "toy", "p1", probeToolName(), []string{"fail"})
	if err == nil || !strings.Contains(err.Error(), "the tool says no") {
		t.Fatalf("fail: %v", err)
	}
}

// Without the sandbox (not Linux as root) probe is refused unless the
// development switch is on; the reason says how to turn it on.
func TestProbe_RefusedWithoutSandboxOrSwitch(t *testing.T) {
	for _, tc := range []struct {
		goos string
		euid int
		dev  bool
		want probeMode
	}{
		{"linux", 0, false, probeSandboxed}, {"linux", 0, true, probeSandboxed},
		{"linux", 1000, false, probeRefused}, {"linux", 1000, true, probeLimitsOnly},
		{"windows", -1, false, probeRefused}, {"windows", -1, true, probeUnsandboxed},
		{"darwin", 0, false, probeRefused}, {"darwin", 501, true, probeUnsandboxed},
	} {
		m, why := probeModeOf(ProbeSandbox{UnsandboxedDev: tc.dev}, tc.goos, tc.euid)
		if m != tc.want || (m == probeRefused) != strings.Contains(why, EnvProbeUnsandboxedDev) {
			t.Errorf("%s euid %d dev %v: %v %q, want %v", tc.goos, tc.euid, tc.dev, m, why, tc.want)
		}
	}
	_, h := probeStore(t, nil, nil)
	if m, _ := probeModeOf(h.deps.Sandbox, runtime.GOOS, os.Geteuid()); m == probeSandboxed {
		t.Skip("this machine has the sandbox (Linux as root): nothing is refused here")
	}
	h.deps.Sandbox.UnsandboxedDev = false
	_, err := h.Probe(context.Background(), "toy", "p1", probeToolName(), nil)
	if err == nil || !strings.Contains(err.Error(), "probe refused") || !strings.Contains(err.Error(), EnvProbeUnsandboxedDev) {
		t.Fatalf("probe without the sandbox or the switch: %v", err)
	}
}

// A failed probe is answered with its failure for probeFailureBackoff
// without running again; after the backoff, or for another (edited) script,
// it runs again. Other arguments are another probe.
func TestProbe_FailureBackoff(t *testing.T) {
	_, h := probeStore(t, nil, nil)
	now := time.Now()
	h.clock = func() time.Time { return now }
	ctx := context.Background()
	probe := func(args ...string) error {
		_, err := h.Probe(ctx, "toy", "p1", probeToolName(), args)
		return err
	}
	ranAndFailed := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "the tool says no") && !strings.Contains(err.Error(), "not run again")
	}
	if err := probe("fail"); !ranAndFailed(err) {
		t.Fatalf("first: %v", err)
	}
	now = now.Add(probeFailureBackoff - time.Second)
	if err := probe("fail"); err == nil || !strings.Contains(err.Error(), "not run again") || !strings.Contains(err.Error(), "the tool says no") {
		t.Fatalf("within the backoff: %v", err)
	}
	if err := probe("fail", "other"); !ranAndFailed(err) {
		t.Fatalf("other arguments: %v", err)
	}
	now = now.Add(2 * time.Second)
	if err := probe("fail"); !ranAndFailed(err) {
		t.Fatalf("after the backoff: %v", err)
	}
	if err := probe("fail"); err == nil || !strings.Contains(err.Error(), "not run again") {
		t.Fatalf("held again after the second failure: %v", err)
	}
	// another script (an edited profile) asking the same is another probe
	if _, err := h.Probe(withProbeScope(ctx, "def plan(req, fleet): pass  # edited"), "toy", "p1", probeToolName(), []string{"fail"}); !ranAndFailed(err) {
		t.Fatalf("an edited script: %v", err)
	}
	// a success is never held back
	if _, err := h.Probe(ctx, "toy", "p1", probeToolName(), []string{"echo"}); err != nil {
		t.Fatal(err)
	}
}

// One probe at a time.
func TestProbe_OneSlot(t *testing.T) {
	if probeSlots != 1 || cap(probeSem) != 1 {
		t.Fatalf("probe slots %d", cap(probeSem))
	}
}
