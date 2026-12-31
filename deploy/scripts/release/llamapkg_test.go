package releasescripts

// The proof of llama-engine-package.sh (step R0 of moving llama.cpp out of
// the scheduler core): the real script, run with the real llm-scheduler
// binary on a small fake release-programs folder, packs exactly the bytes the
// release's SHA256SUMS name, lists every platform and program, carries the
// repository's lib/llama.star unchanged, is taken by the engine store, and
// refuses a tampered program.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// llamaBuild is the fake release's builds.llama; its first 9 characters are
// the commit every fake llama program carries.
const llamaBuild = "abcdef1234567890abcdef1234567890abcdef12"

// pkgEnv is one run of the script: a fake release folder, the files the
// scheduler image would give, and the llm-scheduler binary.
type pkgEnv struct {
	t               *testing.T
	bash, bin, rel  string
	fit, sched, out string
	schedLib        string // a library of the scheduler image (--scheduler-lib)
	tmp             string // TMPDIR of the runs: the script's work folder goes here
	path            string // PATH of the runs ("": this process's)
	stdout          string
	code            int
	sums            map[string]map[string]string // platform -> file -> SHA256SUMS entry
}

// buildLLMScheduler builds cmd/llm-scheduler once per test binary.
var llmSchedulerBin string

func needPkgTools(t *testing.T) string {
	t.Helper()
	b := findBash()
	if b == "" {
		t.Skip("no bash on this machine")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the package script runs on Linux (it is tested in a Linux container)")
	}
	for _, tool := range []string{"jq", "sha256sum", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on this machine", tool)
		}
	}
	return b
}

func llmScheduler(t *testing.T) string {
	t.Helper()
	if llmSchedulerBin != "" {
		return llmSchedulerBin
	}
	dir, err := os.MkdirTemp("", "llama-pkg-bin-")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "llm-scheduler")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../../cmd/llm-scheduler")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build llm-scheduler: %v\n%s", err, out)
	}
	llmSchedulerBin = bin
	return bin
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// fakeProgram is a program file carrying the build's commit (as a real
// llama-server carries it in its version string).
func fakeProgram(name, platform string) string {
	return fmt.Sprintf("#!/bin/sh\n# %s for %s, build %s\necho commit %s\n", name, platform, llamaBuild[:9], llamaBuild[:9])
}

// newPkgEnv writes a release folder with two platforms (CUDA with a shared
// library), exporters and an agent folder the package must leave out.
func newPkgEnv(t *testing.T) *pkgEnv {
	t.Helper()
	e := &pkgEnv{t: t, bash: needPkgTools(t), bin: llmScheduler(t), sums: map[string]map[string]string{}}
	root := t.TempDir()
	e.rel = filepath.Join(root, "programs", "0.1.13")
	write(t, filepath.Join(e.rel, "release.json"), `{
  "release": "0.1.13",
  "builds": {"llama": "`+llamaBuild+`", "node_exporter": "1.8.2"},
  "platforms": {
    "linux-amd64-vulkan": {"os": "linux", "arch": "amd64", "backend": "vulkan"},
    "linux-amd64-cuda": {"os": "linux", "arch": "amd64", "backend": "cuda"}
  }
}
`, 0o644)
	files := map[string]map[string]string{
		"linux-amd64-vulkan": {"llama-server": "", "rpc-server": "", "node_exporter": "exporter\n"},
		"linux-amd64-cuda":   {"llama-server": "", "rpc-server": "", "libggml-cuda.so.1": "\x7fELF fake library\n", "node_exporter": "exporter\n", "nvidia_gpu_exporter": "exporter\n"},
		"agent":              {"potluck-agent-linux-amd64": "agent\n"},
	}
	for plat, fs := range files {
		var lines []string
		e.sums[plat] = map[string]string{}
		for name, body := range fs {
			if body == "" {
				body = fakeProgram(name, plat)
			}
			write(t, filepath.Join(e.rel, plat, name), body, 0o755)
			e.sums[plat][name] = sha([]byte(body))
			lines = append(lines, e.sums[plat][name]+"  "+name)
		}
		sort.Strings(lines)
		write(t, filepath.Join(e.rel, plat, "SHA256SUMS"), strings.Join(lines, "\n")+"\n", 0o644)
	}
	e.fit = filepath.Join(root, "image", "llama-fit-params")
	e.sched = filepath.Join(root, "image", "llama-server-rpc")
	write(t, e.fit, fakeProgram("llama-fit-params", "scheduler"), 0o755)
	write(t, e.sched, fakeProgram("llama-server-rpc", "scheduler"), 0o755)
	e.schedLib = filepath.Join(root, "image", "libllama.so")
	write(t, e.schedLib, "\x7fELF fake scheduler library\n", 0o644)
	e.out = filepath.Join(root, "llama.tgz")
	e.tmp = t.TempDir()
	return e
}

// run runs llama-engine-package.sh with args before the two positional ones.
func (e *pkgEnv) run(args ...string) {
	e.t.Helper()
	abs, _ := filepath.Abs("llama-engine-package.sh")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	all := append([]string{abs, "--llm-scheduler", e.bin}, args...)
	all = append(all, e.rel, e.out)
	cmd := exec.CommandContext(ctx, e.bash, all...)
	cmd.Env = append(os.Environ(), "TMPDIR="+e.tmp)
	if e.path != "" {
		cmd.Env = append(cmd.Env, "PATH="+e.path)
	}
	out, err := cmd.CombinedOutput()
	e.stdout, e.code = string(out), 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			e.t.Fatalf("run: %v\n%s", err, out)
		}
		e.code = ee.ExitCode()
	}
}

// noWorkLeft: the script removed its work folder.
func (e *pkgEnv) noWorkLeft() {
	e.t.Helper()
	if left, _ := os.ReadDir(e.tmp); len(left) != 0 {
		e.t.Errorf("work folder left behind: %v", left[0].Name())
	}
}

// readArchive returns every file of a .tgz by name.
func readArchive(t *testing.T, p string) map[string][]byte {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	out := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[strings.TrimPrefix(h.Name, "./")] = b
	}
}

type pkgManifest struct {
	Engine, Build, Runtime string
	Platforms              map[string]struct{ Files []enginestore.File }
	Tools                  map[string]struct{ Files []enginestore.File }
	Lib                    []struct{ Path, SHA256 string }
}

func TestLlamaEnginePackage(t *testing.T) {
	e := newPkgEnv(t)
	const schedPlat = "scheduler-image"
	e.run("--fit-params", e.fit, "--scheduler-server", e.sched, "--scheduler-platform", schedPlat)
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.stdout)
	}
	t.Log(e.stdout)
	e.noWorkLeft()
	files := readArchive(t, e.out)
	var m pkgManifest
	if err := json.Unmarshal(files["engine.json"], &m); err != nil {
		t.Fatalf("engine.json: %v", err)
	}
	if m.Engine != "llama" || m.Build != llamaBuild || m.Runtime != "program" {
		t.Errorf("engine %q build %q runtime %q", m.Engine, m.Build, m.Runtime)
	}

	// The platforms: the release's own, by the same keys, plus the
	// scheduler's; each holds exactly its llama programs and libraries.
	want := map[string]map[string]string{
		"linux-amd64-vulkan": {"llama-server": e.sums["linux-amd64-vulkan"]["llama-server"], "rpc-server": e.sums["linux-amd64-vulkan"]["rpc-server"]},
		"linux-amd64-cuda": {"llama-server": e.sums["linux-amd64-cuda"]["llama-server"], "rpc-server": e.sums["linux-amd64-cuda"]["rpc-server"],
			"libggml-cuda.so.1": e.sums["linux-amd64-cuda"]["libggml-cuda.so.1"]},
		schedPlat: {"llama-server": sha([]byte(fakeProgram("llama-server-rpc", "scheduler")))},
	}
	if len(m.Platforms) != len(want) {
		t.Errorf("platforms %v, want %d", keysOf(m.Platforms), len(want))
	}
	for plat, wf := range want {
		got := map[string]enginestore.File{}
		for _, f := range m.Platforms[plat].Files {
			got[f.Path] = f
		}
		if len(got) != len(wf) {
			t.Errorf("%s lists %v, want %v", plat, keysOf(got), keysOf(wf))
		}
		for name, sum := range wf {
			f, ok := got[name]
			switch {
			case !ok:
				t.Errorf("%s: %s not listed", plat, name)
			case f.SHA256 != sum:
				t.Errorf("%s/%s: engine.json sha256 %s, SHA256SUMS %s", plat, name, f.SHA256, sum)
			case sha(files[plat+"/"+name]) != sum:
				t.Errorf("%s/%s: packed bytes do not match SHA256SUMS", plat, name)
			case f.Mode != "0755":
				t.Errorf("%s/%s: mode %s, want 0755 (--exec)", plat, name, f.Mode)
			}
		}
	}
	for name := range files {
		if strings.Contains(name, "exporter") || strings.Contains(name, "agent") || strings.HasSuffix(name, "SHA256SUMS") {
			t.Errorf("packed %s, which is not a llama program", name)
		}
	}

	// The scheduler's tool and the library.
	tf := m.Tools["linux-x86_64"].Files
	fitSum := sha([]byte(fakeProgram("llama-fit-params", "scheduler")))
	if len(tf) != 1 || tf[0].Path != "llama-fit-params" || tf[0].SHA256 != fitSum || tf[0].Mode != "0755" ||
		sha(files["tools/linux-x86_64/llama-fit-params"]) != fitSum {
		t.Errorf("tools: %+v", m.Tools)
	}
	lib, err := os.ReadFile("../../../examples/engines/llama/lib/llama.star")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(files["lib/llama.star"], lib) || len(m.Lib) != 1 || m.Lib[0].SHA256 != sha(lib) {
		t.Errorf("lib/llama.star in the package is not the repository's (%d lib entries)", len(m.Lib))
	}

	// The engine store takes the archive as it is.
	a, err := os.Open(e.out)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	st := enginestore.Open(t.TempDir())
	res, err := st.ImportArchive(context.Background(), a, enginestore.ImportOptions{})
	if err != nil {
		t.Fatalf("engine store import: %v", err)
	}
	if !res.Created || res.Engine != "llama" || res.Build != llamaBuild || len(res.Platforms) != 3 || len(res.Tools) != 1 {
		t.Errorf("import: %+v", res)
	}
}

// --gguf-facts puts the facts tool beside llama-fit-params in the tools of
// the scheduler's platform, executable, with its own sum.
func TestLlamaEnginePackageGGUFFacts(t *testing.T) {
	e := newPkgEnv(t)
	facts := filepath.Join(t.TempDir(), "potluck-gguf-facts")
	write(t, facts, fakeProgram("gguf-facts", "scheduler"), 0o755)
	e.run("--fit-params", e.fit, "--gguf-facts", facts)
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.stdout)
	}
	files := readArchive(t, e.out)
	var m pkgManifest
	if err := json.Unmarshal(files["engine.json"], &m); err != nil {
		t.Fatal(err)
	}
	got := map[string]enginestore.File{}
	for _, f := range m.Tools["linux-x86_64"].Files {
		got[f.Path] = f
	}
	sum := sha([]byte(fakeProgram("gguf-facts", "scheduler")))
	if f, ok := got["gguf-facts"]; !ok || len(got) != 2 || f.SHA256 != sum || f.Mode != "0755" || sha(files["tools/linux-x86_64/gguf-facts"]) != sum {
		t.Fatalf("tools: %+v", m.Tools)
	}
	e2 := newPkgEnv(t)
	e2.run("--gguf-facts", filepath.Join(t.TempDir(), "missing"))
	if e2.code == 0 {
		t.Fatal("a missing --gguf-facts file was packed")
	}
}

// fitTool is a llama-fit-params whose commit string is id, stored as a
// compiler stores it (a zero byte on both sides).
func fitTool(id string) string { return "\x7fELF fake fit tool\x00" + id + "\x00rest of the file\n" }

// TestLlamaEnginePackageFitCommit: llama-fit-params is taken with the first 9
// characters of builds.llama, or with exactly the first 7 as a whole id and
// its sha256 given. Nothing else passes, with or without a digest.
func TestLlamaEnginePackageFitCommit(t *testing.T) {
	short := llamaBuild[:7]
	const noDigest, right, wrong = "", "right", "wrong"
	cases := []struct {
		name, id, digest string
		says             string // "": packed
	}{
		{"9 characters", llamaBuild[:9], noDigest, ""},
		{"9 characters, right digest", llamaBuild[:9], right, ""},
		{"9 characters, wrong digest", llamaBuild[:9], wrong, "not the --fit-params-sha256"},
		{"the whole commit", llamaBuild, noDigest, ""},
		{"7 characters, right digest", short, right, ""},
		{"7 characters, no digest", short, noDigest, "give its --fit-params-sha256"},
		{"7 characters, wrong digest", short, wrong, "not the --fit-params-sha256"},
		{"another commit, no digest", "0123456", noDigest, "does not carry llama build"},
		{"another commit, its digest", "0123456", right, "does not carry llama build"},
		{"7 characters at the start of another id", short + "99", right, "does not carry llama build"},
		{"7 characters at the end of another id", "99" + short, right, "does not carry llama build"},
		{"7 characters inside another id", "9" + short + "9", right, "does not carry llama build"},
		{"7 characters before an upper-case digit", short + "F0", right, "does not carry llama build"},
		{"8 characters", llamaBuild[:8], right, "does not carry llama build"},
		{"6 characters", llamaBuild[:6], right, "does not carry llama build"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newPkgEnv(t)
			body := fitTool(c.id)
			write(t, e.fit, body, 0o755)
			args := []string{"--platform", "linux-amd64-cuda", "--fit-params", e.fit}
			switch c.digest {
			case right:
				args = append(args, "--fit-params-sha256", sha([]byte(body)))
			case wrong:
				args = append(args, "--fit-params-sha256", sha([]byte("another file")))
			}
			e.run(args...)
			e.noWorkLeft()
			if c.says != "" {
				if e.code == 0 || !strings.Contains(e.stdout, c.says) {
					t.Errorf("exit %d, want a refusal saying %q:\n%s", e.code, c.says, e.stdout)
				}
				if _, err := os.Stat(e.out); err == nil {
					t.Error("an archive was left")
				}
				return
			}
			if e.code != 0 {
				t.Fatalf("exit %d\n%s", e.code, e.stdout)
			}
			if got := readArchive(t, e.out)["tools/linux-x86_64/llama-fit-params"]; string(got) != body {
				t.Errorf("the packed tool is not the file given (%d bytes)", len(got))
			}
		})
	}
}

// TestLlamaEnginePackageShortCommitOnlyForFit: the other programs still need
// 9 characters, also when a digest of llama-fit-params is given.
func TestLlamaEnginePackageShortCommitOnlyForFit(t *testing.T) {
	short := fitTool(llamaBuild[:7])
	for _, prog := range []string{"llama-server", "rpc-server"} {
		t.Run(prog, func(t *testing.T) {
			e := newPkgEnv(t)
			write(t, e.fit, short, 0o755)
			dir := filepath.Join(e.rel, "linux-amd64-cuda")
			write(t, filepath.Join(dir, prog), short, 0o755)
			sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "SHA256SUMS"), strings.ReplaceAll(string(sums), e.sums["linux-amd64-cuda"][prog], sha([]byte(short))), 0o644)
			e.run("--fit-params", e.fit, "--fit-params-sha256", sha([]byte(short)))
			if e.code == 0 || !strings.Contains(e.stdout, "linux-amd64-cuda/"+prog+" does not carry llama build") {
				t.Errorf("exit %d, want %s refused:\n%s", e.code, prog, e.stdout)
			}
		})
	}
	t.Run("the scheduler's llama-server", func(t *testing.T) {
		e := newPkgEnv(t)
		write(t, e.fit, short, 0o755)
		write(t, e.sched, short, 0o755)
		e.run("--fit-params", e.fit, "--fit-params-sha256", sha([]byte(short)), "--scheduler-server", e.sched, "--scheduler-platform", "scheduler-image")
		if e.code == 0 || !strings.Contains(e.stdout, "llama-server-rpc does not carry llama build") {
			t.Errorf("exit %d, want it refused:\n%s", e.code, e.stdout)
		}
	})
}

// TestLlamaEnginePackageRefuses: a tampered program and inputs that would
// give a wrong package stop the script, and no archive is left.
func TestLlamaEnginePackageRefuses(t *testing.T) {
	cases := []struct {
		name   string
		change func(e *pkgEnv)
		args   func(e *pkgEnv) []string
		says   string
	}{
		{"tampered program", func(e *pkgEnv) {
			p := filepath.Join(e.rel, "linux-amd64-cuda", "rpc-server")
			b, _ := os.ReadFile(p)
			b[len(b)-2] ^= 1
			os.WriteFile(p, b, 0o755)
		}, nil, "does not match its SHA256SUMS entry"},
		{"tampered library", func(e *pkgEnv) {
			os.WriteFile(filepath.Join(e.rel, "linux-amd64-cuda", "libggml-cuda.so.1"), []byte("other\n"), 0o755)
		}, nil, "does not match its SHA256SUMS entry"},
		{"another build's program", func(e *pkgEnv) {
			body := strings.ReplaceAll(fakeProgram("llama-server", "x"), llamaBuild[:9], "000000000")
			p := filepath.Join(e.rel, "linux-amd64-vulkan")
			os.WriteFile(filepath.Join(p, "llama-server"), []byte(body), 0o755)
			sums, _ := os.ReadFile(filepath.Join(p, "SHA256SUMS"))
			os.WriteFile(filepath.Join(p, "SHA256SUMS"), []byte(strings.ReplaceAll(string(sums), e.sums["linux-amd64-vulkan"]["llama-server"], sha([]byte(body)))), 0o644)
		}, nil, "does not carry llama build"},
		{"no rpc-server", func(e *pkgEnv) {
			p := filepath.Join(e.rel, "linux-amd64-vulkan", "SHA256SUMS")
			sums, _ := os.ReadFile(p)
			var keep []string
			for _, l := range strings.Split(strings.TrimSpace(string(sums)), "\n") {
				if !strings.HasSuffix(l, " rpc-server") {
					keep = append(keep, l)
				}
			}
			os.WriteFile(p, []byte(strings.Join(keep, "\n")+"\n"), 0o644)
		}, nil, "lists no rpc-server"},
		{"scheduler platform is a node platform", nil, func(e *pkgEnv) []string {
			return []string{"--scheduler-server", e.sched, "--scheduler-platform", "linux-amd64-cuda"}
		}, "is a node platform"},
		{"scheduler server without a platform", nil, func(e *pkgEnv) []string {
			return []string{"--scheduler-server", e.sched}
		}, "go together"},
		{"unknown platform", nil, func(e *pkgEnv) []string {
			return []string{"--platform", "linux-arm64-vulkan"}
		}, "is not in"},
		{"tool of another build", func(e *pkgEnv) {
			os.WriteFile(e.fit, []byte("#!/bin/sh\necho commit 000000000\n"), 0o755)
		}, func(e *pkgEnv) []string { return []string{"--fit-params", e.fit} }, "does not carry llama build"},
		{"digest without the tool", nil, func(e *pkgEnv) []string {
			return []string{"--fit-params-sha256", strings.Repeat("a", 64)}
		}, "--fit-params-sha256 needs --fit-params"},
		{"digest that is no sha256", nil, func(e *pkgEnv) []string {
			return []string{"--fit-params", e.fit, "--fit-params-sha256", strings.Repeat("a", 63)}
		}, "is not 64 lower-case hex digits"},
		{"tool that is not a file", nil, func(e *pkgEnv) []string {
			return []string{"--fit-params", e.fit + ".none"}
		}, "is not a file"},
		// --build: only <builds.llama>-lib<7-40 lower-case hex>, within the
		// store's name rule, so a package never claims programs it lacks.
		{"build name of another llama build", nil, func(e *pkgEnv) []string {
			return []string{"--build", "0123456789abcdef0123456789abcdef01234567-lib1a2b3c4"}
		}, "does not start with this release's llama build"},
		{"build name with a shortened llama build", nil, func(e *pkgEnv) []string {
			return []string{"--build", llamaBuild[:9] + "-lib1a2b3c4"}
		}, "does not start with this release's llama build"},
		{"build name without -lib", nil, func(e *pkgEnv) []string {
			return []string{"--build", llamaBuild + "-1a2b3c4"}
		}, "does not start with this release's llama build"},
		{"build name with 6 hex digits", nil, func(e *pkgEnv) []string {
			return []string{"--build", llamaBuild + "-lib1a2b3c"}
		}, "7 to 40 lower-case hex digits"},
		{"build name with upper-case hex", nil, func(e *pkgEnv) []string {
			return []string{"--build", llamaBuild + "-lib1A2B3C4"}
		}, "7 to 40 lower-case hex digits"},
		{"build name with a non-hex suffix", nil, func(e *pkgEnv) []string {
			return []string{"--build", llamaBuild + "-lib1a2b3c4-x"}
		}, "7 to 40 lower-case hex digits"},
		{"build name with 41 hex digits", nil, func(e *pkgEnv) []string {
			return []string{"--build", llamaBuild + "-lib" + strings.Repeat("a", 41)}
		}, "7 to 40 lower-case hex digits"},
		{"build name over the store's 64 characters", nil, func(e *pkgEnv) []string {
			return []string{"--build", llamaBuild + "-lib" + strings.Repeat("a", 21)} // 40+4+21 = 65
		}, "not a valid package build name"},
		// --scheduler-lib: only with --scheduler-server, lib*.so* names, once each.
		{"scheduler library without the scheduler server", nil, func(e *pkgEnv) []string {
			return []string{"--scheduler-lib", e.schedLib}
		}, "--scheduler-lib needs --scheduler-server"},
		{"scheduler library that is not a file", nil, func(e *pkgEnv) []string {
			return []string{"--scheduler-server", e.sched, "--scheduler-platform", "scheduler-image", "--scheduler-lib", e.schedLib + ".none"}
		}, "is not a file"},
		{"scheduler library not named lib*.so*", func(e *pkgEnv) {
			write(e.t, filepath.Join(filepath.Dir(e.sched), "llama-helper"), "x\n", 0o644)
		}, func(e *pkgEnv) []string {
			return []string{"--scheduler-server", e.sched, "--scheduler-platform", "scheduler-image", "--scheduler-lib", filepath.Join(filepath.Dir(e.sched), "llama-helper")}
		}, "must be lib*.so*"},
		{"scheduler library given twice", nil, func(e *pkgEnv) []string {
			return []string{"--scheduler-server", e.sched, "--scheduler-platform", "scheduler-image", "--scheduler-lib", e.schedLib, "--scheduler-lib", e.schedLib}
		}, "given twice"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newPkgEnv(t)
			if c.change != nil {
				c.change(e)
			}
			var args []string
			if c.args != nil {
				args = c.args(e)
			}
			e.run(args...)
			if e.code == 0 || !strings.Contains(e.stdout, c.says) {
				t.Errorf("exit %d, want a refusal saying %q:\n%s", e.code, c.says, e.stdout)
			}
			if _, err := os.Stat(e.out); err == nil {
				t.Error("an archive was left")
			}
			e.noWorkLeft()
		})
	}
}

// TestLlamaEnginePackageOnePlatform: --platform packs only the platforms
// named, and with no optional input the package has no tools.
func TestLlamaEnginePackageOnePlatform(t *testing.T) {
	e := newPkgEnv(t)
	e.run("--platform", "linux-amd64-vulkan")
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.stdout)
	}
	var m pkgManifest
	if err := json.Unmarshal(readArchive(t, e.out)["engine.json"], &m); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(m.Platforms); len(got) != 1 || got[0] != "linux-amd64-vulkan" || len(m.Tools) != 0 {
		t.Errorf("platforms %v tools %v", got, m.Tools)
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestLlamaEnginePackageMissingCommands: a command the script needs that is
// not on PATH stops it before it reads or writes anything, with one line
// naming every missing command.
func TestLlamaEnginePackageMissingCommands(t *testing.T) {
	e := newPkgEnv(t)
	// a PATH holding every command the script runs except jq
	bin := t.TempDir()
	for _, tool := range []string{"sha256sum", "awk", "grep", "sort", "diff", "mktemp", "cp", "basename", "dirname", "mkdir", "rm", "date", "cat"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s on this machine", tool)
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	e.path = bin
	e.bin = filepath.Join(t.TempDir(), "no-llm-scheduler")
	e.run()
	want := "missing on PATH: jq " + e.bin + " ("
	if e.code == 0 || !strings.Contains(e.stdout, want) || strings.Count(strings.TrimSpace(e.stdout), "\n") != 0 {
		t.Errorf("exit %d, want one line naming %q:\n%s", e.code, want, e.stdout)
	}
	if _, err := os.Stat(e.out); err == nil {
		t.Error("an archive was written")
	}
	e.noWorkLeft()
}

// TestLlamaEnginePackageBuildName: one run with --build packs every platform,
// the scheduler-machine platform and the tools under the library release's
// name; the programs are the release's bytes as without --build, and the
// engine store takes the archive under that name. The longest name the
// store's rule allows (64 characters) is taken too.
func TestLlamaEnginePackageBuildName(t *testing.T) {
	for _, suffix := range []string{"1a2b3c4", strings.Repeat("0123456789", 2)} {
		name := llamaBuild + "-lib" + suffix
		t.Run(fmt.Sprintf("%d chars", len(name)), func(t *testing.T) {
			if !enginestore.ValidName(name) {
				t.Fatalf("%s: the store's rule refuses it", name)
			}
			e := newPkgEnv(t)
			const schedPlat = "scheduler-linux-x86_64"
			e.run("--build", name, "--fit-params", e.fit, "--scheduler-server", e.sched, "--scheduler-platform", schedPlat)
			if e.code != 0 {
				t.Fatalf("exit %d\n%s", e.code, e.stdout)
			}
			e.noWorkLeft()
			files := readArchive(t, e.out)
			var m pkgManifest
			if err := json.Unmarshal(files["engine.json"], &m); err != nil {
				t.Fatalf("engine.json: %v", err)
			}
			if m.Engine != "llama" || m.Build != name {
				t.Errorf("engine %q build %q, want llama %q", m.Engine, m.Build, name)
			}
			if got := keysOf(m.Platforms); len(got) != 3 || len(m.Tools) != 1 || len(m.Lib) != 1 {
				t.Errorf("platforms %v tools %v lib %d", got, keysOf(m.Tools), len(m.Lib))
			}
			for _, plat := range []string{"linux-amd64-cuda", "linux-amd64-vulkan"} {
				for _, f := range m.Platforms[plat].Files {
					if want := e.sums[plat][f.Path]; f.SHA256 != want || sha(files[plat+"/"+f.Path]) != want {
						t.Errorf("%s/%s: not the release's bytes", plat, f.Path)
					}
				}
			}
			if !strings.Contains(e.stdout, "package build "+name) || !strings.Contains(e.stdout, "(llama/"+name+",") {
				t.Errorf("output does not name the package build:\n%s", e.stdout)
			}
			a, err := os.Open(e.out)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			res, err := enginestore.Open(t.TempDir()).ImportArchive(context.Background(), a, enginestore.ImportOptions{})
			if err != nil {
				t.Fatalf("engine store import: %v", err)
			}
			if !res.Created || res.Build != name || len(res.Platforms) != 3 || len(res.Tools) != 1 {
				t.Errorf("import: %+v", res)
			}
		})
	}
}

// TestLlamaEnginePackageDefaultName: without --build the package keeps the
// release's builds.llama, as before (the existing single-platform call).
func TestLlamaEnginePackageDefaultName(t *testing.T) {
	e := newPkgEnv(t)
	e.run("--platform", "linux-amd64-cuda")
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.stdout)
	}
	var m pkgManifest
	if err := json.Unmarshal(readArchive(t, e.out)["engine.json"], &m); err != nil {
		t.Fatal(err)
	}
	if m.Build != llamaBuild || len(m.Platforms) != 1 {
		t.Errorf("build %q platforms %v", m.Build, keysOf(m.Platforms))
	}
}

// TestLlamaEnginePackageSchedulerLib: --scheduler-lib packs a library next
// to the scheduler platform's llama-server, with its bytes and sum, as an
// executable-mode library like the node platforms' ones.
func TestLlamaEnginePackageSchedulerLib(t *testing.T) {
	e := newPkgEnv(t)
	const schedPlat = "scheduler-linux-x86_64"
	e.run("--platform", "linux-amd64-cuda", "--scheduler-server", e.sched, "--scheduler-platform", schedPlat, "--scheduler-lib", e.schedLib)
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.stdout)
	}
	e.noWorkLeft()
	files := readArchive(t, e.out)
	var m pkgManifest
	if err := json.Unmarshal(files["engine.json"], &m); err != nil {
		t.Fatalf("engine.json: %v", err)
	}
	libBody, _ := os.ReadFile(e.schedLib)
	want := map[string]string{"llama-server": sha([]byte(fakeProgram("llama-server-rpc", "scheduler"))), "libllama.so": sha(libBody)}
	got := map[string]enginestore.File{}
	for _, f := range m.Platforms[schedPlat].Files {
		got[f.Path] = f
	}
	if len(got) != len(want) {
		t.Errorf("%s lists %v, want %v", schedPlat, keysOf(got), keysOf(want))
	}
	for name, sum := range want {
		if f := got[name]; f.SHA256 != sum || f.Mode != "0755" || sha(files[schedPlat+"/"+name]) != sum {
			t.Errorf("%s/%s: %+v, want sha256 %s mode 0755 and the same bytes", schedPlat, name, f, sum)
		}
	}
	if !strings.Contains(e.stdout, "== "+schedPlat+": libllama.so from ") {
		t.Errorf("output does not name the packed library:\n%s", e.stdout)
	}
}
