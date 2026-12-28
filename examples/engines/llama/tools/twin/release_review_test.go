package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
)

// The release review's findings (potluck-notes twin-lead-review.md): each
// test fails on the tool before its fix.

// measured runs every measurement of alpha against the fake (make, plan,
// both captures, compare, both asks) and returns the files, for a record
// made later.
type measuredFiles struct {
	dir, plan, cmp, askA, askB, prompt string
}

func measured(t *testing.T, url string, maxTokens string) measuredFiles {
	t.Helper()
	m := measuredFiles{dir: t.TempDir()}
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	write := func(name string, args ...string) string {
		code, out, errs := tool(t, args...)
		if code != 0 && code != 3 {
			t.Fatalf("%v: exit %d: %s", args, code, errs)
		}
		p := filepath.Join(m.dir, name)
		if err := os.WriteFile(p, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	m.plan = write("plan.json", "plan", "--api", url, "--profiles", "alpha")
	ca, cb := filepath.Join(m.dir, "a.cap"), filepath.Join(m.dir, "b.cap")
	write("ca.json", "capture", "--api", url, "--profile", "alpha", "--out", ca, "--load", "--apply")
	write("cb.json", "capture", "--api", url, "--profile", "alpha--script", "--out", cb, "--load", "--apply")
	m.cmp = write("cmp.json", "compare", "--a", ca, "--b", cb)
	m.prompt = filepath.Join(m.dir, "p.txt")
	_ = os.WriteFile(m.prompt, []byte("In three sentences, explain why the sky is blue."), 0o644)
	ask := []string{"--seed", "42", "--prompt-file", m.prompt, "--load", "--apply"}
	if maxTokens != "" {
		ask = append(ask, "--max-tokens", maxTokens)
	}
	m.askA = write("ask-a.json", append([]string{"ask", "--api", url, "--profile", "alpha"}, ask...)...)
	m.askB = write("ask-b.json", append([]string{"ask", "--api", url, "--profile", "alpha--script"}, ask...)...)
	return m
}

// record records alpha from m; extra replaces or adds flags.
func (m measuredFiles) record(t *testing.T, url string, extra ...string) (int, Record, string) {
	t.Helper()
	args := []string{"record", "--api", url, "--file", filepath.Join(m.dir, "r.jsonl"), "--profile", "alpha", "--plan", m.plan, "--compare", m.cmp,
		"--ask-a", m.askA, "--ask-b", m.askB, "--prompt-file", m.prompt, "--peaks-a", "5937,5940,5935", "--peaks-b", "5950,5948,5951", "--need", "6841"}
	args = append(args, operatorArgs()...)
	code, out, errs := tool(t, append(args, extra...)...)
	var r Record
	if code == 0 {
		r = decode[Record](t, out)
	}
	return code, r, errs
}

func operatorArgs() []string {
	var out []string
	for _, o := range operatorPass {
		out = append(out, "--proof", o)
	}
	return out
}

// TestRecordRefusesMeasurementsOfAnEditedBody (MF1): P (or its twin)
// edited after it was measured. Without the fix record passes, stores the
// new bodies' hashes, and the swap then replaces the edited P with the
// twin of its old body, dropping the edit.
func TestRecordRefusesMeasurementsOfAnEditedBody(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(f *fakeAPI)
		says string
	}{
		{"P's extra_args after the captures", func(f *fakeAPI) {
			p := f.profiles["alpha"]
			p["extra_args"] = append(slices.Clone(p["extra_args"].([]any)), "--flash-attn", "on")
		}, "alpha changed after it"},
		{"P's kv_quant after the captures", func(f *fakeAPI) { f.profiles["alpha"]["kv_quant"] = "q8_0" }, "alpha changed after it"},
		{"the twin's script after the captures", func(f *fakeAPI) {
			f.profiles["alpha--script"]["script"] = str(f.profiles["alpha--script"]["script"]) + "\n# edited\n"
		}, "alpha--script changed after it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			m := measured(t, url, "")
			c.edit(f)
			f.revision++
			code, _, errs := m.record(t, url)
			if code != 1 || !strings.Contains(errs, c.says) {
				t.Fatalf("record of measurements of the old body: exit %d: %s", code, errs)
			}
		})
	}
	// unedited, the same measurements record and pass
	f, url := fleet(t)
	m := measured(t, url, "")
	if code, r, errs := m.record(t, url); code != 0 || !r.Pass {
		t.Fatalf("exit %d, pass %v: %s", code, r.Pass, errs)
	}
	_ = f
}

// TestStaleInstanceIsRefused (MF1): an instance loaded before its profile
// was edited runs the old body (the status marks it stale_profile); a
// capture from the status, a read-in of node files and an ask of it are
// refused.
func TestStaleInstanceIsRefused(t *testing.T) {
	f, url := fleet(t)
	stale := f.instance("alpha", goCmd)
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

// TestRecordComparesTheCapturesItself (SF3): a compare answer edited to
// say "equal" over captures that differ is refused; record does not take
// a verdict it did not reach itself.
func TestRecordComparesTheCapturesItself(t *testing.T) {
	f, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	dir := t.TempDir()
	ca, cb := filepath.Join(dir, "a.cap"), filepath.Join(dir, "b.cap")
	f.insts["alpha"] = f.instance("alpha", goCmd)
	f.insts["alpha--script"] = f.instance("alpha--script", strings.Replace(twinCmd, "-t 6", "-t 8", 1))
	for _, x := range []struct{ p, out string }{{"alpha", ca}, {"alpha--script", cb}} {
		if code, _, errs := tool(t, "capture", "--api", url, "--profile", x.p, "--out", x.out); code != 0 {
			t.Fatal(errs)
		}
	}
	_, out, _ := tool(t, "compare", "--a", ca, "--b", cb)
	co := decode[CompareOut](t, out)
	if co.Argv != "differ" {
		t.Fatalf("the captures should differ: %+v", co)
	}
	co.Result, co.Argv, co.Differences = "equal", "equal", []string{}
	cmp := filepath.Join(dir, "cmp.json")
	writeJSON(t, cmp, co)
	code, out, errs := tool(t, "record", "--api", url, "--file", filepath.Join(dir, "r.jsonl"), "--profile", "alpha", "--compare", cmp)
	if code != 1 || !strings.Contains(errs, "the captures it names compare differ") {
		t.Fatalf("an edited verdict: exit %d: %s\n%s", code, errs, out)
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
	if err := crossCheck(c, in, ""); err != nil || !c.Checked {
		t.Fatalf("crossCheck: %v", err)
	}
}

// TestUnreadableMapsAreNotMeasured (review nit): a process whose maps
// cannot be read has no known libraries or model files; two such captures
// do not compare "equal" on programs.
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
	if co := compareCaptures(c, c); co.Programs != "not measured" || co.Result != "incomplete" {
		t.Fatalf("two captures without maps: programs %s, result %s", co.Programs, co.Result)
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
	err = crossCheck(c, in, "")
	if err == nil || strings.Contains(err.Error(), "hf_LEAKME") || !strings.Contains(err.Error(), redacted) {
		t.Fatalf("%v", err)
	}
}

// TestOutputsAreOperatorOnly (review nit): captures, markers and records
// are written 0600.
func TestOutputsAreOperatorOnly(t *testing.T) {
	f, url := fleet(t)
	dir := t.TempDir()
	m := measured(t, url, "")
	if code, _, errs := m.record(t, url); code != 0 {
		t.Fatal(errs)
	}
	mk := filepath.Join(dir, "alpha.load.json")
	if code, _, errs := tool(t, "load", "--api", url, "--profile", "alpha", "--marker", mk, "--apply"); code != 0 {
		t.Fatal(errs)
	}
	_ = f
	for _, p := range []string{filepath.Join(m.dir, "a.cap"), filepath.Join(m.dir, "r.jsonl"), mk} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v, want 0600", filepath.Base(p), st.Mode().Perm())
		}
	}
}

// TestTokensProofNeedsTheAgreedPromptAndALength (N4): a tokens proof from
// a request cut at a few tokens, or from asks of another prompt than the
// agreed one, does not pass.
func TestTokensProofNeedsTheAgreedPromptAndALength(t *testing.T) {
	t.Run("--max-tokens 1", func(t *testing.T) {
		_, url := fleet(t)
		m := measured(t, url, "1")
		code, r, errs := m.record(t, url)
		if code != 0 || r.Proofs["tokens"].Status != "fail" || r.Pass {
			t.Fatalf("exit %d, tokens %+v: %s", code, r.Proofs["tokens"], errs)
		}
	})
	t.Run("another prompt", func(t *testing.T) {
		_, url := fleet(t)
		m := measured(t, url, "")
		agreed := filepath.Join(m.dir, "agreed.txt")
		_ = os.WriteFile(agreed, []byte("the agreed prompt"), 0o644)
		code, r, errs := m.record(t, url, "--prompt-file", agreed)
		if code != 0 || r.Proofs["tokens"].Status != "fail" || r.Pass {
			t.Fatalf("exit %d, tokens %+v: %s", code, r.Proofs["tokens"], errs)
		}
	})
	t.Run("the agreed prompt, a real length", func(t *testing.T) {
		_, url := fleet(t)
		m := measured(t, url, "512")
		if code, r, errs := m.record(t, url); code != 0 || r.Proofs["tokens"].Status != "pass" {
			t.Fatalf("exit %d, tokens %+v: %s", code, r.Proofs["tokens"], errs)
		}
	})
}

// TestStaticNeedsAcceptedPerProfile (N5): a commented-out load of
// learned_need does not count (the script is parsed), and static needs on
// a shared-memory node are accepted only for the profiles named.
func TestStaticNeedsAcceptedPerProfile(t *testing.T) {
	swap := func(t *testing.T, script func(string) string, args ...string) (int, string, *fakeAPI) {
		f, url := fleet(t)
		rec := proven(t, f, url, operatorPass...)
		obj(list(obj(f.plans["alpha"]["memory"])["nodes"])[0])["shared"] = true
		if script != nil {
			tw := f.profiles["alpha--script"]
			tw["script"] = script(str(tw["script"]))
			recs, err := latestRecords(rec)
			if err != nil {
				t.Fatal(err)
			}
			r := recs["alpha"]
			r.TwinSHA256 = bodyHash(tw)
			if err := appendRecord(rec, &r); err != nil {
				t.Fatal(err)
			}
		}
		code, _, errs := tool(t, append([]string{"swap", "--api", url, "--profiles", "alpha", "--record", rec, "--apply"}, args...)...)
		return code, errs, f
	}
	commented := func(s string) string {
		return s + "\n# load(\"@llama//llama.star\", \"learned_need\")\nX = \"load(\\\"@llama//llama.star\\\", \\\"learned_need\\\")\"\n"
	}
	if code, errs, f := swap(t, commented); code != 1 || !strings.Contains(errs, "static needs") || f.profiles["alpha--llama"] != nil {
		t.Fatalf("a commented-out load counted: exit %d: %s", code, errs)
	}
	if code, errs, f := swap(t, nil, "--accept-static-needs"); code != 2 || f.profiles["alpha--llama"] != nil {
		t.Fatalf("a batch-wide accept: exit %d: %s", code, errs)
	}
	if code, errs, f := swap(t, nil, "--accept-static-needs", "beta"); code != 1 || !strings.Contains(errs, "names beta") || f.profiles["alpha--llama"] != nil {
		t.Fatalf("an accept naming another profile: exit %d: %s", code, errs)
	}
	if code, errs, f := swap(t, nil, "--accept-static-needs", "alpha"); code != 0 || f.profiles["alpha--llama"] == nil {
		t.Fatalf("alpha named: exit %d: %s", code, errs)
	}
}

// TestUnswapDescribesASplitTwin (N6): unswap names the twin's own script,
// told from the script's text before its CL table (make sets only CL).
func TestUnswapDescribesASplitTwin(t *testing.T) {
	for _, c := range []struct{ file, src string }{{"single.star", profiles.Single}, {"split.star", profiles.Split}, {"server_hosted.star", profiles.ServerHosted}} {
		src, err := scriptWithCL(c.src, newFake(t).settings)
		if err != nil {
			t.Fatal(err)
		}
		p := map[string]any{"kind": "script", "stage": "production", "script": src, "engines": map[string]any{"llama": "b1"}}
		_, twin := unswapped(p, llamaProfile(), "alpha")
		if d := str(twin["description"]); !strings.Contains(d, "("+c.file+",") || !strings.Contains(d, "b1") {
			t.Errorf("%s: description %q", c.file, d)
		}
	}
}
