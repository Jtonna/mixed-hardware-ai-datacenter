package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---- capture-proc.sh ----

// The /proc fixtures: a host and a worker shaped like a real split launch
// (synthetic addresses from 192.0.2.0/24, no real names), with the bytes
// a JSON writer gets wrong: quotes, backslashes, a tab, a newline, bytes
// above 0x7f, and secrets in the environment and in argv.
func hostArgv(folder string) []string {
	return []string{folder + "/llama-server", "--host", "192.0.2.50", "--port", "50061", "-m", "/models/example.gguf",
		"-c", "65536", "--parallel", "1", "--rpc", "192.0.2.51:50052,192.0.2.52:50052",
		"--device", "RPC0,RPC1,Vulkan0", "--tensor-split", "33,34,33", "--api-key-file", "/run/potluck/launch/ln-1.key",
		"--chat-template-kwargs", `{"enable_thinking": false}`, "--api-key", "hunter2", "--alias=a\tb\nc\\d\"e", "caf\xc3\xa9\xff"}
}

func hostEnv(folder string) []string {
	return []string{"LLAMA_RPC_FILE_LOAD=required", "LD_LIBRARY_PATH=" + folder, "POTLUCK_API_TOKEN=abc123",
		"HOME=/var/lib/potluck", "EMPTY=", "NOVALUE"}
}

func workerArgv(folder string) []string {
	return []string{folder + "/rpc-server", "--host", "0.0.0.0", "--port", "50052", "--model-dir", "/models"}
}

type procFixture struct {
	root   string // the fake /proc
	folder string // the program folder
	sys    string // a folder of "system" libraries
}

// writeProc builds a fake /proc with pid 4242 (llama-server) and 4243
// (rpc-server), programs in folder, under dir, "system" libraries in sys
// (shared by fixtures, as a node's system libraries are). deleted adds a mapped
// library that was deleted on disk (it cannot be hashed).
func writeProc(t *testing.T, dir, sys, folder string, envOf func(string) []string, deleted bool) procFixture {
	t.Helper()
	f := procFixture{root: filepath.Join(dir, "proc"), folder: filepath.Join(dir, folder), sys: sys}
	for _, d := range []string{f.folder, f.sys} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string, b []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	nul := func(ss []string) []byte { return []byte(strings.Join(ss, "\x00") + "\x00") }
	write(filepath.Join(f.folder, "llama-server"), []byte("llama-server program bytes"))
	write(filepath.Join(f.folder, "rpc-server"), []byte("rpc-server program bytes"))
	write(filepath.Join(f.folder, "libggml-vulkan.so"), []byte("vulkan backend"))
	write(filepath.Join(f.folder, "libllama.so.0"), []byte("llama library"))
	write(filepath.Join(f.sys, "libc.so.6"), []byte("c library"))
	write(filepath.Join(f.sys, "example.gguf"), []byte("model bytes"))
	for pid, p := range map[string]struct {
		argv, env []string
		prog      string
		libs      []string
	}{
		"4242": {hostArgv(f.folder), envOf(f.folder), "llama-server", []string{"libggml-vulkan.so", "libllama.so.0"}},
		"4243": {workerArgv(f.folder), []string{"LLAMA_RPC_FILE_LOAD=required"}, "rpc-server", []string{"libggml-vulkan.so"}},
	} {
		d := filepath.Join(f.root, pid)
		write(filepath.Join(d, "cmdline"), nul(p.argv))
		write(filepath.Join(d, "environ"), nul(p.env))
		exe := filepath.Join(f.folder, p.prog)
		if err := os.Symlink(exe, filepath.Join(d, "exe")); err != nil {
			t.Fatal(err)
		}
		var maps strings.Builder
		line := func(path string) {
			fmt.Fprintf(&maps, "7f0000000000-7f0000001000 r--p 00000000 08:01 1234       %s\n", path)
		}
		line(exe)
		line(exe) // a file is mapped several times; listed once
		for _, l := range p.libs {
			line(filepath.Join(f.folder, l))
		}
		line(filepath.Join(f.sys, "libc.so.6"))
		if pid == "4242" {
			line(filepath.Join(f.sys, "example.gguf")) // the model, mapped by the host
		}
		if deleted {
			line(filepath.Join(f.sys, "libgone.so.1") + " (deleted)")
		}
		maps.WriteString("7ffd00000000-7ffd00021000 rw-p 00000000 00:00 0          [stack]\n")
		maps.WriteString("7f0000002000-7f0000003000 rw-p 00000000 00:00 0 \n")
		write(filepath.Join(d, "maps"), []byte(maps.String()))
	}
	// a kernel thread: an empty cmdline, never matched by -n
	write(filepath.Join(f.root, "2", "cmdline"), nil)
	return f
}

// shells are the ways the script is run: sh and bash when present, with
// the system's awk; busybox alone when TWIN_TEST_BUSYBOX names a busybox
// binary or one is on PATH; and sh with gawk as awk when gawk is
// installed. "busybox sh" alone is not busybox: ash runs the awk, od and
// sha256sum on PATH (mawk and coreutils in the test image), which is how
// a script that busybox awk refuses (release review SF1) passed. So the
// busybox run gets a PATH of busybox's applets only. On a gate run
// (POTLUCK_GATE=1) a missing busybox, mawk or gawk fails the test
// (toolMissing): a release is never judged without every run.
func shells(t *testing.T) [][]string {
	if runtime.GOOS != "linux" {
		t.Skip("capture-proc.sh reads /proc: Linux only")
	}
	gate := os.Getenv(gateEnv) == "1"
	var out [][]string
	var names []string
	for _, s := range []string{"sh", "bash"} {
		if p, err := exec.LookPath(s); err == nil {
			out, names = append(out, []string{p}), append(names, s)
		}
	}
	env, _ := exec.LookPath("env")
	bb := os.Getenv("TWIN_TEST_BUSYBOX")
	if bb == "" {
		bb, _ = exec.LookPath("busybox")
	}
	switch {
	case bb == "" || env == "":
		toolMissing(t, gate, "no busybox: set TWIN_TEST_BUSYBOX to run the script with busybox alone too")
	default:
		dir := t.TempDir()
		if b, err := exec.Command(bb, "--install", "-s", dir).CombinedOutput(); err != nil {
			t.Fatalf("busybox --install: %v: %s", err, b)
		}
		for _, a := range []string{"sh", "awk", "od", "sed", "sha256sum", "readlink", "sort", "cat", "tr", "ls", "date"} {
			if _, err := os.Lstat(filepath.Join(dir, a)); err != nil {
				t.Fatalf("busybox has no %s applet: %v", a, err)
			}
		}
		out, names = append(out, []string{env, "PATH=" + dir, filepath.Join(dir, "sh")}), append(names, "busybox alone")
	}
	// each awk by name, whichever the system's awk is
	for _, awk := range []string{"mawk", "gawk"} {
		bin, err := exec.LookPath(awk)
		if err != nil || env == "" {
			toolMissing(t, gate, "no %s: install it to run the script with %s as awk too", awk, awk)
			continue
		}
		dir := t.TempDir()
		if err := os.Symlink(bin, filepath.Join(dir, "awk")); err != nil {
			t.Fatal(err)
		}
		out, names = append(out, []string{env, "PATH=" + dir + ":" + os.Getenv("PATH"), "sh"}), append(names, "sh with "+awk)
	}
	if len(out) == 0 {
		t.Skip("no shell")
	}
	t.Logf("capture-proc.sh runs %d ways: %s", len(out), strings.Join(names, ", "))
	return out
}

// gateEnv marks a gate run: the release's tool tests set it
// (deploy/scripts/release/twin-script-tests.sh).
const gateEnv = "POTLUCK_GATE"

// toolMissing reports a program the script tests need that is not
// installed: a log line on a developer's run, a test failure on a gate run.
func toolMissing(t testing.TB, gate bool, format string, args ...any) {
	t.Helper()
	if gate {
		t.Errorf("%s=1: "+format, append([]any{gateEnv}, args...)...)
		return
	}
	t.Logf(format, args...)
}

// TestToolMissingFailsOnAGateRun: the same missing program is a log line
// on a normal run and a failure on a gate run.
func TestToolMissingFailsOnAGateRun(t *testing.T) {
	for _, gate := range []bool{false, true} {
		r := &recordingTB{TB: t}
		toolMissing(r, gate, "no %s", "gawk")
		if failed := len(r.errors) > 0; failed != gate || len(r.errors)+len(r.logs) != 1 {
			t.Errorf("gate %v: errors %q, logs %q", gate, r.errors, r.logs)
		}
	}
}

// recordingTB keeps what a helper reports instead of reporting it.
type recordingTB struct {
	testing.TB
	errors, logs []string
}

func (r *recordingTB) Helper()                   {}
func (r *recordingTB) Errorf(f string, a ...any) { r.errors = append(r.errors, fmt.Sprintf(f, a...)) }
func (r *recordingTB) Logf(format string, a ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, a...))
}

// testSalt is the batch salt of the tests, with the bytes 0x36 and 0x5c
// that make a NUL in the HMAC pads.
const testSalt = "365c00ff0123456789abcdeffedcba9876543210a5a5a5a5a5a5a5a5a5a5a5a5"

// saltFile writes testSalt to a file.
func saltFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "batch.salt")
	if err := os.WriteFile(p, []byte(testSalt+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// hmacOf is the HMAC-SHA256 of v under testSalt, as capture-proc.sh
// prints it.
func hmacOf(v string) string {
	key, _ := hex.DecodeString(testSalt)
	m := hmac.New(sha256.New, key)
	m.Write([]byte(v))
	return "hmac:" + hex.EncodeToString(m.Sum(nil))
}

// runScript runs capture-proc.sh with the test salt.
func runScript(t *testing.T, shell []string, args ...string) (string, error) {
	t.Helper()
	return runScriptIn(t, shell, nil, append([]string{"-s", saltFile(t)}, args...)...)
}

func runScriptIn(t *testing.T, shell []string, stdin []byte, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(shell[0], append(append(shell[1:], "capture-proc.sh"), args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("%v: %s", err, errb.String())
	}
	return out.String(), nil
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

var stamp = regexp.MustCompile(`"captured_at":"[^"]*"`)

func TestCaptureProcScript(t *testing.T) {
	sh := shells(t)
	f := writeProc(t, t.TempDir(), t.TempDir(), "programs/0.1.13/linux-amd64-vulkan", hostEnv, true)
	var first string
	for _, s := range sh {
		out, err := runScript(t, s, "-r", f.root, "-l", "node-1", "4242", "4243")
		if err != nil {
			t.Fatalf("%v: %v", s, err)
		}
		if first == "" {
			first = out
		} else if stamp.ReplaceAllString(out, "") != stamp.ReplaceAllString(first, "") {
			t.Fatalf("%v prints another document:\n%s\nvs\n%s", s, out, first)
		}
	}
	var d NodeDoc
	if err := json.Unmarshal([]byte(first), &d); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, first)
	}
	if d.Format != nodeCaptureFormat || d.Label != "node-1" || d.SaltID != sha(mustHex(testSalt))[:16] || len(d.Processes) != 2 {
		t.Fatalf("document %+v", d)
	}
	h := d.Processes[0]
	argv, err := bytesOfAll(h.Argv)
	if err != nil {
		t.Fatal(err)
	}
	want := hostArgv(f.folder)
	want[slices.Index(want, "hunter2")] = hmacOf("hunter2")
	if !slices.Equal(argv, want) {
		t.Errorf("argv\n got %q\nwant %q", argv, want)
	}
	env, _ := bytesOfAll(h.Env)
	wantEnv := hostEnv(f.folder)
	wantEnv[2] = "POTLUCK_API_TOKEN=" + hmacOf("abc123")
	if !slices.Equal(env, wantEnv) {
		t.Errorf("env\n got %q\nwant %q", env, wantEnv)
	}
	if h.ExeSHA256 == nil || *h.ExeSHA256 != sha("llama-server program bytes") || h.Exe != f.folder+"/llama-server" {
		t.Errorf("exe %s %v", h.Exe, h.ExeSHA256)
	}
	var libs []string
	for _, l := range h.Libs {
		s := "nil"
		if l.SHA256 != nil {
			s = *l.SHA256
		}
		libs = append(libs, fmt.Sprintf("%s %s %v", filepath.Base(l.Path), s, l.Deleted))
	}
	wantLibs := []string{"libggml-vulkan.so " + sha("vulkan backend") + " false", "libllama.so.0 " + sha("llama library") + " false",
		"libc.so.6 " + sha("c library") + " false", "libgone.so.1 nil true"}
	slices.Sort(libs)
	slices.Sort(wantLibs)
	if !slices.Equal(libs, wantLibs) {
		t.Errorf("libs\n got %q\nwant %q", libs, wantLibs)
	}

	if len(h.Files) != 1 || h.Files[0].Path != filepath.Join(f.sys, "example.gguf") || h.Files[0].Size == nil || *h.Files[0].Size != 11 || len(d.Processes[1].Files) != 0 {
		t.Errorf("model files %+v / %+v", h.Files, d.Processes[1].Files)
	}

	// by program name: only the worker; the kernel thread is skipped
	for _, s := range sh {
		out, err := runScript(t, s, "-r", f.root, "-n", "rpc-*")
		if err != nil {
			t.Fatal(err)
		}
		var d NodeDoc
		if err := json.Unmarshal([]byte(out), &d); err != nil || len(d.Processes) != 1 || d.Processes[0].PID != 4243 {
			t.Fatalf("%v -n: %v %s", s, err, out)
		}
	}
	// refusals: no argument, a pid that is not a number, no such process
	for _, args := range [][]string{{}, {"-r", f.root, "12x"}, {"-r", f.root, "999"}, {"-n", "x", "1"}} {
		if _, err := runScript(t, sh[0], args...); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	// no salt, or a salt that is not 64 hex digits: refused
	short := filepath.Join(t.TempDir(), "short.salt")
	_ = os.WriteFile(short, []byte("abcd"), 0o600)
	for _, args := range [][]string{{"-r", f.root, "4242"}, {"-s", short, "-r", f.root, "4242"}} {
		if out, err := runScriptIn(t, sh[0], nil, args...); err == nil {
			t.Errorf("%v accepted: %s", args, out)
		}
	}
}

func mustHex(s string) string {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// TestCaptureProcHidesSecrets (review M4): every leak the review found,
// in argv and in the environment, comes out as an HMAC under the batch
// salt (never in clear, never as a plain sha256 a guess could match), the
// salt itself is not printed, and the names in clear stay readable. With
// -s - the salt comes from stdin.
func TestCaptureProcHidesSecrets(t *testing.T) {
	sh := shells(t)
	dir := t.TempDir()
	root, exe := filepath.Join(dir, "proc"), filepath.Join(dir, "bin", "llama-server")
	argv := []string{exe, "--hf-token", "hf_SECRETVALUE123", "-hft", "hf_SHORT", "--api-key-file", "/run/k.key",
		"--secret-thing=s1", "--rpc", "192.0.2.51:50052", "--db=postgres://u:pa55w0rd@db/x", "https://tok9@host/x"}
	env := []string{"DATABASE_URL=postgres://u:pa55w0rd@db/x", "DB_PASS=hunter2", "DISCORD_WEBHOOK_URL=https://discord.com/api/webhooks/1/abcSECRET",
		"PGPASSWORD=pw1", "PATH=/usr/bin", "GGML_VK_VISIBLE_DEVICES=0", "LLAMA_ARG_HF_TOKEN=hf_X1", "LLAMA_ARG_MODEL_URL=https://u2:pw2@host/m"}
	for p, b := range map[string]string{exe: "program", filepath.Join(root, "4244", "cmdline"): strings.Join(argv, "\x00") + "\x00",
		filepath.Join(root, "4244", "environ"): strings.Join(env, "\x00") + "\x00", filepath.Join(root, "4244", "maps"): ""} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(exe, filepath.Join(root, "4244", "exe")); err != nil {
		t.Fatal(err)
	}
	wantArgv := []string{exe, "--hf-token", hmacOf("hf_SECRETVALUE123"), "-hft", hmacOf("hf_SHORT"), "--api-key-file", "/run/k.key",
		"--secret-thing=" + hmacOf("s1"), "--rpc", "192.0.2.51:50052", "--db=" + hmacOf("postgres://u:pa55w0rd@db/x"), hmacOf("https://tok9@host/x")}
	wantEnv := []string{"DATABASE_URL=" + hmacOf("postgres://u:pa55w0rd@db/x"), "DB_PASS=" + hmacOf("hunter2"),
		"DISCORD_WEBHOOK_URL=" + hmacOf("https://discord.com/api/webhooks/1/abcSECRET"), "PGPASSWORD=" + hmacOf("pw1"),
		"PATH=/usr/bin", "GGML_VK_VISIBLE_DEVICES=0", "LLAMA_ARG_HF_TOKEN=" + hmacOf("hf_X1"), "LLAMA_ARG_MODEL_URL=" + hmacOf("https://u2:pw2@host/m")}
	secrets := []string{"SECRETVALUE123", "hf_SHORT", "s1\"", "pa55w0rd", "tok9", "hunter2", "abcSECRET", "pw1", "hf_X1", "pw2", testSalt}
	for _, v := range []string{"hf_SECRETVALUE123", "hunter2", "pw1", "postgres://u:pa55w0rd@db/x", "https://discord.com/api/webhooks/1/abcSECRET"} {
		secrets = append(secrets, sha(v)) // unsalted: pw1's is c592df4a...
	}
	for i, s := range sh {
		var out string
		var err error
		if i == 0 {
			out, err = runScriptIn(t, s, []byte(testSalt), "-s", "-", "-r", root, "-l", "node-1", "4244")
		} else {
			out, err = runScript(t, s, "-r", root, "-l", "node-1", "4244")
		}
		if err != nil {
			t.Fatalf("%v: %v", s, err)
		}
		for _, x := range secrets {
			if strings.Contains(out, x) {
				t.Errorf("%v: %q is in the document:\n%s", s, x, out)
			}
		}
		var d NodeDoc
		if err := json.Unmarshal([]byte(out), &d); err != nil {
			t.Fatalf("%v: %v", s, err)
		}
		gotArgv, _ := bytesOfAll(d.Processes[0].Argv)
		gotEnv, _ := bytesOfAll(d.Processes[0].Env)
		if !slices.Equal(gotArgv, wantArgv) || !slices.Equal(gotEnv, wantEnv) {
			t.Errorf("%v:\nargv %q\nwant %q\nenv  %q\nwant %q", s, gotArgv, wantArgv, gotEnv, wantEnv)
		}
	}
	// an API capture hides the same flags and URL credentials
	got := redactArgv(argv[1:])
	for _, x := range []int{1, 3, 6, 9, 10} {
		if !strings.HasSuffix(got[x], redacted) {
			t.Errorf("API capture argv[%d] %q not redacted", x, got[x])
		}
	}
	if got[5] != "/run/k.key" || got[8] != "192.0.2.51:50052" {
		t.Errorf("API capture redacted too much: %q", got)
	}
	// captures under two salts cannot be compared: every hidden value
	// would differ
	if co := compareCaptures(&Capture{Source: "node", SaltID: "a1"}, &Capture{Source: "node", SaltID: "b2"}); co.Result != "differ" {
		t.Errorf("two salts compared %s", co.Result)
	}
}

// TestCaptureProcOnARealProcess runs the script on a real child process.
func TestCaptureProcOnARealProcess(t *testing.T) {
	sh := shells(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep")
	}
	child := exec.Command(sleep, "30")
	child.Env = []string{"PATH=/usr/bin:/bin", "MY_SECRET=s3cret", "PLAIN=yes"}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	time.Sleep(100 * time.Millisecond)
	real, _ := filepath.EvalSymlinks(sleep)
	b, _ := os.ReadFile(real)
	for _, s := range sh {
		out, err := runScript(t, s, "-l", "node-1", fmt.Sprint(child.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		var d NodeDoc
		if err := json.Unmarshal([]byte(out), &d); err != nil {
			t.Fatalf("%v", err)
		}
		p := d.Processes[0]
		if p.ExeSHA256 == nil || *p.ExeSHA256 != sha(string(b)) {
			t.Errorf("%v: exe sha %v", s, p.ExeSHA256)
		}
		if !slices.Equal(p.Argv, []string{sleep, "30"}) ||
			!slices.Equal(p.Env, []string{"PATH=/usr/bin:/bin", "MY_SECRET=" + hmacOf("s3cret"), "PLAIN=" + hmacOf("yes")}) {
			t.Errorf("%v: argv %q env %q", s, p.Argv, p.Env)
		}
	}
}

// ---- reading node files in, and comparing ----

// sysDirs is one "system" library folder per test.
var sysDirs = map[string]string{}

func sysDir(t *testing.T) string {
	if d, ok := sysDirs[t.Name()]; ok {
		return d
	}
	d := t.TempDir()
	sysDirs[t.Name()] = d
	return d
}

// nodeFiles runs the script on a fixture and writes one node file per
// node: the host on node-1, the worker on node-2.
func nodeFiles(t *testing.T, folder string, envOf func(string) []string) (host, worker string) {
	t.Helper()
	return nodeFilesOn(t, folder, envOf, "node-1", "node-2")
}

// nodeFilesOn is nodeFiles with the host's and the worker's node ids.
func nodeFilesOn(t *testing.T, folder string, envOf func(string) []string, hostNode, workerNode string) (host, worker string) {
	t.Helper()
	sh := shells(t)
	dir := t.TempDir()
	f := writeProc(t, dir, sysDir(t), folder, envOf, false)
	for _, n := range []struct{ pid, label, file string }{{"4242", hostNode, "host.json"}, {"4243", workerNode, "worker.json"}} {
		out, err := runScript(t, sh[0], "-r", f.root, "-l", n.label, n.pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n.file), []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "host.json"), filepath.Join(dir, "worker.json")
}

func TestNodeCaptureCompare(t *testing.T) {
	f, url := fleet(t)
	f.insts["alpha"] = map[string]any{"profile": "alpha", "state": "ready", "host_node": "node-1",
		"nodes": []any{map[string]any{"id": "node-1"}, map[string]any{"id": "node-2"}},
		"cmd":   renderCommand(append(hostArgv("/opt/rel")[:21], "--api-key", "{key}", hostArgv("")[23], hostArgv("")[24]))}
	dir := t.TempDir()
	ingest := func(name string, files ...string) (int, *Capture, string) {
		args := []string{"capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(dir, name)}
		for _, x := range files {
			args = append(args, "--from-node-file", x)
		}
		code, _, errs := tool(t, args...)
		c, _ := readCapture(filepath.Join(dir, name))
		return code, c, errs
	}

	// A: the release programs; B: the engine build's folder. Equal but for
	// the folder: compare passes argv, env and programs.
	ah, aw := nodeFiles(t, "programs/0.1.13/linux-amd64-vulkan", hostEnv)
	bh, bw := nodeFiles(t, "programs/engines/llama/b1/linux-amd64-vulkan", hostEnv)
	code, ca, errs := ingest("a.cap", ah, aw)
	if code != 0 || len(ca.Roles) != 2 || ca.Roles[0].Role != "host" || ca.Roles[1].Role != "worker" || len(ca.NotExposed) != 0 {
		t.Fatalf("exit %d: %s\n%+v", code, errs, ca)
	}
	if !slices.Contains(ca.Notes, "host argv checked against the status command") {
		t.Errorf("not checked against the status: %v", ca.Notes)
	}
	if ca.Roles[0].Env["LD_LIBRARY_PATH"] != normFolder || !slices.Contains(ca.Roles[0].Argv, "192.0.2.51:{port},192.0.2.52:{port}") {
		t.Errorf("not normalized: %v %v", ca.Roles[0].Env, ca.Roles[0].Argv)
	}
	delete(f.insts, "alpha") // B is read in after the instance is gone: a note, no check
	code, cb, errs := ingest("b.cap", bw, bh)
	if code != 0 || !slices.ContainsFunc(cb.Notes, func(s string) bool { return strings.Contains(s, "not checked") }) {
		t.Fatalf("exit %d: %s %v", code, errs, cb.Notes)
	}
	code, out, _ := tool(t, "compare", "--a", filepath.Join(dir, "a.cap"), "--b", filepath.Join(dir, "b.cap"))
	res := decode[CompareOut](t, out)
	if code != 0 || res.Result != "equal" || res.Env != "equal" || res.Programs != "equal" || len(res.Allowed) != 2 {
		t.Fatalf("exit %d: %+v", code, res)
	}

	// another environment: differ, naming the variable
	ch, cw := nodeFiles(t, "programs/engines/llama/b1/linux-amd64-vulkan", func(folder string) []string {
		return append(hostEnv(folder), "GGML_VK_VISIBLE_DEVICES=1")
	})
	ingest("c.cap", ch, cw)
	code, out, _ = tool(t, "compare", "--a", filepath.Join(dir, "a.cap"), "--b", filepath.Join(dir, "c.cap"))
	res = decode[CompareOut](t, out)
	if code != 1 || res.Env != "differ" || !slices.ContainsFunc(res.Differences, func(s string) bool { return strings.Contains(s, "GGML_VK_VISIBLE_DEVICES only in B") }) {
		t.Fatalf("exit %d: %+v", code, res)
	}

	// another library: programs differ
	c, _ := readCapture(filepath.Join(dir, "b.cap"))
	c.Roles[1].Libs[0].SHA256 = sha("another build")
	writeJSON(t, filepath.Join(dir, "d.cap"), c)
	code, out, _ = tool(t, "compare", "--a", filepath.Join(dir, "a.cap"), "--b", filepath.Join(dir, "d.cap"))
	if res = decode[CompareOut](t, out); code != 1 || res.Programs != "differ" {
		t.Fatalf("exit %d: %+v", code, res)
	}
	// a library not read: programs not measured, the result incomplete
	c, _ = readCapture(filepath.Join(dir, "b.cap"))
	c.Roles[0].Libs[0].SHA256 = ""
	writeJSON(t, filepath.Join(dir, "e.cap"), c)
	code, out, _ = tool(t, "compare", "--a", filepath.Join(dir, "a.cap"), "--b", filepath.Join(dir, "e.cap"))
	if res = decode[CompareOut](t, out); code != 3 || res.Programs != "not measured" {
		t.Fatalf("exit %d: %+v", code, res)
	}
	// an API capture against a node capture: refused as a difference
	api := &Capture{Format: captureFormat, Source: "api", Roles: ca.Roles[:1]}
	writeJSON(t, filepath.Join(dir, "api.cap"), api)
	if code, _, _ = tool(t, "compare", "--a", filepath.Join(dir, "api.cap"), "--b", filepath.Join(dir, "b.cap")); code != 1 {
		t.Fatalf("exit %d", code)
	}
}

func TestNodeCaptureRefusals(t *testing.T) {
	f, url := fleet(t)
	dir := t.TempDir()
	ah, aw := nodeFiles(t, "programs/0.1.13/linux-amd64-vulkan", hostEnv)
	run := func(files ...string) (int, string) {
		args := []string{"capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(dir, "x.cap")}
		for _, x := range files {
			args = append(args, "--from-node-file", x)
		}
		code, _, errs := tool(t, args...)
		return code, errs
	}
	// the instance runs on other nodes
	f.insts["alpha"] = map[string]any{"profile": "alpha", "state": "ready", "host_node": "node-1",
		"nodes": []any{map[string]any{"id": "node-1"}, map[string]any{"id": "node-3"}}, "cmd": "llama-server --port 1"}
	if code, errs := run(ah, aw); code != 1 || !strings.Contains(errs, "the instance runs on node-1, node-3") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// the host process is not the instance's
	f.insts["alpha"]["nodes"] = []any{map[string]any{"id": "node-1"}, map[string]any{"id": "node-2"}}
	if code, errs := run(ah, aw); code != 1 || !strings.Contains(errs, "is not the instance's") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	delete(f.insts, "alpha")
	// the same node file twice: two llama-server on one node
	if code, errs := run(ah, ah); code != 1 || !strings.Contains(errs, "two llama-server processes on node-1") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// no label
	var d map[string]any
	b, _ := os.ReadFile(ah)
	_ = json.Unmarshal(b, &d)
	d["label"] = ""
	writeJSON(t, filepath.Join(dir, "nolabel.json"), d)
	if code, errs := run(filepath.Join(dir, "nolabel.json")); code != 1 || !strings.Contains(errs, "-l <the scheduler's node id>") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// --load does not go with node files
	if code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(dir, "x.cap"), "--from-node-file", ah, "--load", "--apply"); code != 2 {
		t.Fatalf("exit %d: %s", code, errs)
	}
}

// TestRecordFromNodeCaptures: with node captures env and programs are
// the tool's proofs, and a statement cannot replace them.
func TestRecordFromNodeCaptures(t *testing.T) {
	f, url := fleet(t)
	dir := t.TempDir()
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	ah, aw := nodeFiles(t, "programs/0.1.13/linux-amd64-vulkan", hostEnv)
	bh, bw := nodeFiles(t, "programs/engines/llama/b1/linux-amd64-vulkan", hostEnv)
	// each read in while its profile is loaded, so both are checked
	// against the instance
	for _, x := range []struct{ profile, out, h, w, folder string }{
		{"alpha", "a.cap", ah, aw, "/opt/rel"}, {"alpha--script", "b.cap", bh, bw, "/opt/b1"}} {
		f.insts = map[string]map[string]any{x.profile: {"profile": x.profile, "state": "ready", "host_node": "node-1",
			"nodes": []any{map[string]any{"id": "node-1"}, map[string]any{"id": "node-2"}},
			"cmd":   renderCommand(append(hostArgv(x.folder)[:21], "--api-key", "{key}", hostArgv("")[23], hostArgv("")[24]))}}
		if code, _, errs := tool(t, "capture", "--api", url, "--profile", x.profile, "--out", filepath.Join(dir, x.out), "--from-node-file", x.h, "--from-node-file", x.w); code != 0 {
			t.Fatal(errs)
		}
	}
	_, out, _ := tool(t, "compare", "--a", filepath.Join(dir, "a.cap"), "--b", filepath.Join(dir, "b.cap"))
	cmp := filepath.Join(dir, "cmp.json")
	if err := os.WriteFile(cmp, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(dir, "r.jsonl")
	code, out, errs := tool(t, "record", "--api", url, "--file", rec, "--profile", "alpha", "--compare", cmp)
	r := decode[Record](t, out)
	if code != 0 || r.Proofs["argv"].Status != "pass" || r.Proofs["env"].Status != "pass" || r.Proofs["programs"].Status != "pass" || r.Proofs["env"].Source != "tool" {
		t.Fatalf("exit %d: %s\n%+v", code, errs, r.Proofs)
	}
	code, _, errs = tool(t, "record", "--api", url, "--file", rec, "--profile", "alpha", "--compare", cmp, "--proof", "env=pass:I looked")
	if code != 1 || !strings.Contains(errs, "a statement cannot replace a measurement") {
		t.Fatalf("exit %d: %s", code, errs)
	}
}

func TestNormalizeValue(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"/p/rel", "{folder}"},
		{"/p/rel/libx.so", "/p/rel/libx.so"}, // a file under the folder keeps its full path
		{"/p/rel/model.gguf", "/p/rel/model.gguf"},
		{"/a:/p/rel:/b", "/a:{folder}:/b"},
		{"--x=/p/rel", "--x={folder}"},
		{"--x=/p/rel/y", "--x=/p/rel/y"},
		{"/p/release/libx.so", "/p/release/libx.so"}, // not the folder, a longer name
		{"/q/p/rel", "/q/p/rel"},                     // not at a path start
		{"/run/k.key", "{keyfile}"},
	} {
		if got := normalizeValue(c.in, "/p/rel", "/run/k.key"); got != c.want {
			t.Errorf("%q: %q, want %q", c.in, got, c.want)
		}
	}
	for _, c := range []struct{ in, want string }{
		{"/p/rel/libx.so", "{folder}/libx.so"}, {"/p/release/libx.so", "/p/release/libx.so"}, {"/usr/lib/libc.so.6", "/usr/lib/libc.so.6"},
	} {
		if got := normalizeLibPath(c.in, "/p/rel"); got != c.want {
			t.Errorf("library %q: %q, want %q", c.in, got, c.want)
		}
	}
}

// TestDifferentModelFilesDiffer (review N1): two launches whose -m names
// different files under their program folders, or the same path with
// another size, compare "differ"; normalizing the folder never hides a
// model file.
func TestDifferentModelFilesDiffer(t *testing.T) {
	proc := func(folder, model string, size int64) NodeProc {
		h := sha("llama-server program bytes")
		return NodeProc{PID: 1, Exe: folder + "/llama-server", ExeSHA256: &h, Argv: []string{folder + "/llama-server", "-m", model, "--port", "1"},
			Env: []string{"LD_LIBRARY_PATH=" + folder}, Libs: []NodeLib{}, Files: []NodeFile{{Path: model, Size: &size}}}
	}
	capture := func(p NodeProc) *Capture {
		r, err := nodeRole("node-1", p)
		if err != nil {
			t.Fatal(err)
		}
		return &Capture{Source: "node", Roles: []CaptureRole{r}}
	}
	same := compareCaptures(capture(proc("/opt/a", "/models/m.gguf", 7)), capture(proc("/opt/b", "/models/m.gguf", 7)))
	if same.Result != "equal" {
		t.Fatalf("one model file in two program folders: %s %v", same.Result, same.Differences)
	}
	for _, c := range []struct {
		name string
		a, b NodeProc
	}{
		{"two files under the program folders", proc("/opt/a", "/opt/a/m.gguf", 7), proc("/opt/b", "/opt/b/m.gguf", 7)},
		{"one path, another size", proc("/opt/a", "/models/m.gguf", 7), proc("/opt/b", "/models/m.gguf", 8)},
	} {
		t.Run(c.name, func(t *testing.T) {
			if co := compareCaptures(capture(c.a), capture(c.b)); co.Result != "differ" || co.Argv != "differ" {
				t.Fatalf("%s %s %v", co.Result, co.Argv, co.Differences)
			}
		})
	}
}

// renderCommand renders argv as the scheduler's status does
// (instance.RenderCommand): an argument with a character outside
// [a-zA-Z0-9_@%+=:,./-] in single quotes, ' written as '\”.
func renderCommand(argv []string) string {
	safe := regexp.MustCompile(`^[a-zA-Z0-9_@%+=:,./-]+$`)
	out := make([]string, len(argv))
	for i, a := range argv {
		if safe.MatchString(a) {
			out[i] = a
		} else {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(out, " ")
}

func writeJSON(t *testing.T, file string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLoadAndUnload: load leaves the profile loaded for the node
// captures, with the same refusals as --load, and writes the instance to
// a marker; both need --apply.
func TestLoadAndUnload(t *testing.T) {
	f, url := fleet(t)
	mk := filepath.Join(t.TempDir(), "alpha.load.json")
	if code, _, errs := tool(t, "load", "--api", url, "--profile", "alpha", "--marker", mk); code != 1 || !strings.Contains(errs, "give --apply") || len(f.insts) != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if code, _, errs := tool(t, "load", "--api", url, "--profile", "alpha", "--apply"); code != 2 || len(f.insts) != 0 {
		t.Fatalf("no marker: exit %d: %s", code, errs)
	}
	if code, _, errs := tool(t, "load", "--api", url, "--profile", "alpha", "--marker", mk, "--apply"); code != 0 || f.insts["alpha"] == nil {
		t.Fatalf("exit %d: %s", code, errs)
	}
	f.cmds["beta"] = goCmd
	f.plans["beta"] = goPlan() // the same node: refused, nothing evicted
	if code, _, errs := tool(t, "load", "--api", url, "--profile", "beta", "--marker", filepath.Join(t.TempDir(), "b"), "--apply"); code != 1 || !strings.Contains(errs, "alpha is loaded on node-1") || f.insts["beta"] != nil {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if code, _, errs := tool(t, "unload", "--api", url, "--marker", mk, "--apply"); code != 0 || len(f.insts) != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if _, err := os.Stat(mk); !os.IsNotExist(err) {
		t.Fatalf("the marker is still there: %v", err)
	}
}

// TestUnloadOnlyItsOwnLoad (review M5): unload stops only the instance
// twin load started (the marker's), and never while requests are in
// flight, waiting or queued; --load's own unload waits the same way. load
// refuses a second load over a marker not unloaded.
func TestUnloadOnlyItsOwnLoad(t *testing.T) {
	f, url := fleet(t)
	mk := filepath.Join(t.TempDir(), "alpha.load.json")
	unload := func(args ...string) (int, string) {
		code, _, errs := tool(t, append([]string{"unload", "--api", url, "--apply", "--wait", "0s"}, args...)...)
		return code, errs
	}
	// no marker: never "unload any profile by name"
	f.insts["other"] = f.instance("other", goCmd)
	if code, errs := unload("--profile", "other"); code != 2 || f.insts["other"] == nil {
		t.Fatalf("exit %d: %s", code, errs)
	}
	delete(f.insts, "other")
	if code, _, errs := tool(t, "load", "--api", url, "--profile", "alpha", "--marker", mk, "--apply"); code != 0 {
		t.Fatal(errs)
	}
	if code, _, errs := tool(t, "load", "--api", url, "--profile", "alpha", "--marker", mk, "--apply"); code != 1 || !strings.Contains(errs, "was not unloaded") {
		t.Fatalf("a second load over the marker: exit %d: %s", code, errs)
	}
	mine := f.insts["alpha"]
	for _, c := range []struct {
		name  string
		setup func()
		args  []string
		says  string
	}{
		{"another profile named", func() {}, []string{"--profile", "other"}, "marks a load of alpha, not other"},
		{"loaded again by someone else", func() {
			in := f.instance("alpha", goCmd)
			in["created"] = "2026-12-28T09:30:00Z"
			f.insts["alpha"] = in
		}, nil, "not the tool's to unload"},
		{"a request in flight", func() { mine["in_flight"] = 1 }, nil, "1 request(s) in flight"},
		{"a request waiting", func() { mine["waiters"] = 2 }, nil, "2 waiting"},
		{"queued", func() { f.queue = []map[string]any{{"profile": "alpha"}} }, nil, "queued true"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.insts["alpha"], mine["in_flight"], mine["waiters"], f.queue = mine, 0, 0, nil
			c.setup()
			f.calls = nil
			code, errs := unload(append([]string{"--marker", mk}, c.args...)...)
			if code != 1 || !strings.Contains(errs, c.says) || slices.Contains(f.calls, "POST /api/unload") || f.insts["alpha"] == nil {
				t.Fatalf("exit %d, calls %v: %s", code, f.calls, errs)
			}
		})
	}
	f.insts["alpha"], mine["in_flight"], mine["waiters"], f.queue = mine, 0, 0, nil
	if code, errs := unload("--marker", mk); code != 0 || f.insts["alpha"] != nil {
		t.Fatalf("exit %d: %s", code, errs)
	}

	// --load: a request of someone else's still in flight when the tool's
	// task ends: the instance is left loaded, not cut off
	prompt := filepath.Join(t.TempDir(), "p.txt")
	_ = os.WriteFile(prompt, []byte("hello"), 0o644)
	f.answers["alpha"] = func(int) string {
		f.insts["alpha"]["in_flight"] = 1
		return "the same answer"
	}
	f.calls = nil
	code, _, errs := tool(t, "ask", "--api", url, "--profile", "alpha", "--seed", "1", "--prompt-file", prompt, "--load", "--apply", "--wait", "0s")
	if code != 1 || !strings.Contains(errs, "1 request(s) in flight") || !strings.Contains(errs, "left loaded") || f.insts["alpha"] == nil || slices.Contains(f.calls, "POST /api/unload") {
		t.Fatalf("exit %d, calls %v: %s", code, f.calls, errs)
	}
}
