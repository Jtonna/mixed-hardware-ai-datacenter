package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The release review's findings (potluck-notes twin-lead-review.md): each
// test fails on the tool before its fix.

// TestStaleInstanceIsRefused (MF1): an instance loaded before its profile
// was edited runs the old body (the status marks it stale_profile); a
// capture from the status, a read-in of node files and an ask of it are
// refused.
func TestStaleInstanceIsRefused(t *testing.T) {
	f, url := fleet(t)
	stale := f.instance("alpha", serverCmd)
	stale["stale_profile"] = true
	f.insts["alpha"] = stale
	dir := t.TempDir()
	if code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(dir, "a.cap")); code != 1 || !strings.Contains(errs, "stale_profile") {
		t.Fatalf("capture of a stale instance: exit %d: %s", code, errs)
	}
	prompt := filepath.Join(dir, "p.txt")
	_ = os.WriteFile(prompt, []byte("hello"), 0o644)
	n := len(f.chats)
	if code, _, errs := tool(t, "ask", "--api", url, "--profile", "alpha", "--seed", "1", "--prompt-file", prompt); code != 1 || !strings.Contains(errs, "stale_profile") || len(f.chats) != n {
		t.Fatalf("ask of a stale instance: exit %d, %d request(s): %s", code, len(f.chats)-n, errs)
	}
	ah, aw := nodeFiles(t, "programs/0.1.13/linux-amd64-vulkan", hostEnv)
	f.insts["alpha"] = map[string]any{"profile": "alpha", "state": "ready", "host_node": "node-1", "stale_profile": true,
		"nodes": []any{map[string]any{"id": "node-1"}, map[string]any{"id": "node-2"}},
		"cmd":   renderCommand(append(hostArgv("/opt/rel")[:21], "--api-key", "{key}", hostArgv("")[23], hostArgv("")[24]))}
	if code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(dir, "n.cap"), "--from-node-file", ah, "--from-node-file", aw); code != 1 || !strings.Contains(errs, "stale_profile") {
		t.Fatalf("read-in against a stale instance: exit %d: %s", code, errs)
	}
}

// TestNodeReadInMatchesTheRolesPerNode (SF4): node files on the right
// nodes but with the wrong process on one (a llama-server where the
// instance runs an rpc-server) are refused.
func TestNodeReadInMatchesTheRolesPerNode(t *testing.T) {
	f, url := fleet(t)
	sh := shells(t)
	dir := t.TempDir()
	fx := writeProc(t, dir, sysDir(t), "programs/0.1.13/linux-amd64-vulkan", hostEnv, false)
	files := map[string]string{}
	for _, n := range []struct{ pid, label, file string }{{"4242", "node-1", "host.json"}, {"4242", "node-2", "wrong.json"}} {
		out, err := runScript(t, sh[0], "-r", fx.root, "-l", n.label, n.pid)
		if err != nil {
			t.Fatal(err)
		}
		files[n.file] = filepath.Join(dir, n.file)
		if err := os.WriteFile(files[n.file], []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.insts["alpha"] = map[string]any{"profile": "alpha", "state": "ready", "host_node": "node-1",
		"nodes": []any{map[string]any{"id": "node-1"}, map[string]any{"id": "node-2"}},
		"cmd":   renderCommand(append(hostArgv("/opt/rel")[:21], "--api-key", "{key}", hostArgv("")[23], hostArgv("")[24]))}
	code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(dir, "x.cap"), "--from-node-file", files["host.json"], "--from-node-file", files["wrong.json"])
	if code != 1 || !strings.Contains(errs, "on node-2 the node files hold [llama-server], the instance runs [rpc-server]") {
		t.Fatalf("a wrong role on node-2: exit %d: %s", code, errs)
	}
}

// writeOneProc writes a fake /proc with one llama-server process, pid
// 4244, of argv and env; maps "" gives an empty maps file, maps "dir" one
// that cannot be read.
func writeOneProc(t *testing.T, argv, env []string, maps string) (root string) {
	t.Helper()
	dir := t.TempDir()
	root = filepath.Join(dir, "proc")
	exe := filepath.Join(dir, "bin", "llama-server")
	files := map[string]string{exe: "program", filepath.Join(root, "4244", "cmdline"): strings.Join(append([]string{exe}, argv...), "\x00") + "\x00",
		filepath.Join(root, "4244", "environ"): strings.Join(env, "\x00") + "\x00"}
	if maps != "dir" {
		files[filepath.Join(root, "4244", "maps")] = maps
	}
	for p, b := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if maps == "dir" {
		if err := os.MkdirAll(filepath.Join(root, "4244", "maps"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(exe, filepath.Join(root, "4244", "exe")); err != nil {
		t.Fatal(err)
	}
	return root
}

// TestURLQueriesAreHidden (SF2): the query and fragment of a URL, where a
// token or a presigned signature sits, are hidden in argv (-mu,
// --model-url=, a bare URL) and in an environment value shown in clear
// (LLAMA_*), by the script as an HMAC and in an API capture as
// {redacted}; what comes before the "?" stays readable, and a node
// capture of it still checks against the status command.
func TestURLQueriesAreHidden(t *testing.T) {
	sh := shells(t)
	argv := []string{"-mu", "https://hf.co/x.gguf?token=QUERYSECRET3", "--model-url=https://h/x?token=TOK3",
		"https://b.s3.example/m.gguf?X-Amz-Signature=SIG4&X-Amz-Credential=CRED5", "--alias", "https://h/y#FRAG6", "--port", "8080"}
	env := []string{"LLAMA_ARG_MODEL_URL=https://hf.co/x?access_token=ENVQ10", "GGML_X=https://h/z#FRAG7", "MESA_X=https://h/plain", "PATH=/usr/bin", "LD_LIBRARY_PATH=/opt/lib"}
	root := writeOneProc(t, argv, env, "")
	wantArgv := []string{"-mu", "https://hf.co/x.gguf" + hmacOf("?token=QUERYSECRET3"), "--model-url=https://h/x" + hmacOf("?token=TOK3"),
		"https://b.s3.example/m.gguf" + hmacOf("?X-Amz-Signature=SIG4&X-Amz-Credential=CRED5"), "--alias", "https://h/y" + hmacOf("#FRAG6"), "--port", "8080"}
	// an allowed name holding a URL is hidden whole, credentials or not
	wantEnv := []string{"LLAMA_ARG_MODEL_URL=" + hmacOf("https://hf.co/x?access_token=ENVQ10"), "GGML_X=" + hmacOf("https://h/z#FRAG7"),
		"MESA_X=" + hmacOf("https://h/plain"), "PATH=/usr/bin", "LD_LIBRARY_PATH=/opt/lib"}
	secrets := []string{"QUERYSECRET3", "TOK3", "SIG4", "CRED5", "FRAG6", "ENVQ10", "FRAG7"}
	var doc string
	for _, s := range sh {
		out, err := runScript(t, s, "-r", root, "-l", "node-1", "4244")
		if err != nil {
			t.Fatalf("%v: %v", s, err)
		}
		for _, x := range secrets {
			if strings.Contains(out, x) {
				t.Errorf("%v: %q is in the document", s, x)
			}
		}
		d := decode[NodeDoc](t, out)
		gotArgv, _ := bytesOfAll(d.Processes[0].Argv)
		gotEnv, _ := bytesOfAll(d.Processes[0].Env)
		if !slices.Equal(gotArgv[1:], wantArgv) || !slices.Equal(gotEnv, wantEnv) {
			t.Errorf("%v:\nargv %q\nwant %q\nenv  %q\nwant %q", s, gotArgv[1:], wantArgv, gotEnv, wantEnv)
		}
		doc = out
	}
	got := strings.Join(redactArgv(argv), " ")
	for _, x := range secrets[:5] {
		if strings.Contains(got, x) {
			t.Errorf("API capture: %q in %s", x, got)
		}
	}
	if !strings.Contains(got, "https://hf.co/x.gguf"+redacted) || !strings.Contains(got, "--model-url=https://h/x"+redacted) || !strings.Contains(got, "--port 8080") {
		t.Errorf("API capture: %s", got)
	}
	// the node capture's hidden queries still match the status command
	nf := filepath.Join(t.TempDir(), "n.json")
	if err := os.WriteFile(nf, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := captureFromNodes("alpha", []string{nf}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"profile": "alpha", "state": "ready", "host_node": "node-1", "nodes": []any{map[string]any{"id": "node-1"}},
		"cmd": renderCommand(append([]string{"llama-server"}, argv...))}
	if err := crossCheck(c, in); err != nil || !c.Checked {
		t.Fatalf("crossCheck: %v", err)
	}
}

// TestUnreadableMapsAreNotMeasured (review nit): a process whose maps
// cannot be read has no known libraries or model files, and the capture says so
// instead of an empty list.
func TestUnreadableMapsAreNotMeasured(t *testing.T) {
	sh := shells(t)
	root := writeOneProc(t, []string{"--port", "1"}, []string{"PATH=/usr/bin"}, "dir")
	out, err := runScript(t, sh[0], "-r", root, "-l", "node-1", "4244")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"maps_error":"cannot read`) {
		t.Errorf("no maps_error: %s", out)
	}
	nf := filepath.Join(t.TempDir(), "n.json")
	if err := os.WriteFile(nf, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := captureFromNodes("alpha", []string{nf}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Roles[0]; r.MapsError == "" || r.Libs != nil || r.Files != nil || !strings.Contains(strings.Join(r.Notes, "; "), "not read") {
		t.Fatalf("a capture without maps: %+v", r)
	}
}

// TestHostMismatchDoesNotEchoASecret (review nit): the refusal of a host
// process that is not the instance's shows the status's values redacted.
func TestHostMismatchDoesNotEchoASecret(t *testing.T) {
	nf := filepath.Join(t.TempDir(), "n.json")
	writeJSON(t, nf, map[string]any{"format": nodeCaptureFormat, "label": "node-1", "salt_id": "0011223344556677", "captured_at": "2026-12-28T09:00:00Z",
		"processes": []any{map[string]any{"pid": 1, "exe": "/opt/llama-server", "exe_sha256": nil, "argv": []string{"/opt/llama-server", "--hf-token"}, "env": nil, "libs": []any{}, "files": []any{}}}})
	c, err := captureFromNodes("alpha", []string{nf}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"profile": "alpha", "state": "ready", "host_node": "node-1", "nodes": []any{map[string]any{"id": "node-1"}},
		"cmd": "/opt/llama-server --hf-token hf_LEAKME"}
	err = crossCheck(c, in)
	if err == nil || strings.Contains(err.Error(), "hf_LEAKME") || !strings.Contains(err.Error(), redacted) {
		t.Fatalf("%v", err)
	}
}

// TestOutputsAreOperatorOnly (review nit): captures, markers and model test
// files are written 0600.
func TestOutputsAreOperatorOnly(t *testing.T) {
	f, url := fleet(t)
	dir := t.TempDir()
	f.answers["alpha"] = func(int) string { return goodAnswer }
	capt, tests := filepath.Join(dir, "a.cap"), filepath.Join(dir, "tests.jsonl")
	if code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", capt, "--load", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	if code, _, errs := runModelTest(t, url, tests, "alpha"); code != 0 {
		t.Fatal(errs)
	}
	mk := filepath.Join(dir, "alpha.load.json")
	if code, _, errs := tool(t, "load", "--api", url, "--profile", "alpha", "--marker", mk, "--apply"); code != 0 {
		t.Fatal(errs)
	}
	for _, p := range []string{capt, tests, mk} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v, want 0600", filepath.Base(p), st.Mode().Perm())
		}
	}
}
