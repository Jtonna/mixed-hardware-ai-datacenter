package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ---- routes ----

func TestOnlyTheListedRoutes(t *testing.T) {
	f, url := fleet(t)
	c := &Client{Base: url}
	for _, r := range []struct{ m, p string }{{"GET", "/api/config/revisions"}, {"DELETE", "/api/config/profiles/alpha"},
		{"PUT", "/api/config/profiles/alpha"}, {"POST", "/api/models/unload"}, {"GET", "/api/config/export/../profiles"}} {
		err := c.Do(context.Background(), r.m, r.p, nil, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "is not one of the tool's routes") {
			t.Errorf("%s %s: %v, want refused", r.m, r.p, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused route reached the API: %v", f.calls)
	}
	code, out, _ := tool(t, "help")
	for _, r := range Routes {
		if code != 0 || !strings.Contains(out, r.Method) || !strings.Contains(out, r.Path) {
			t.Fatalf("help (exit %d) does not list %s %s:\n%s", code, r.Method, r.Path, out)
		}
	}
}

// ---- capture ----

func TestCapture(t *testing.T) {
	f, url := fleet(t)
	dir := t.TempDir()
	ca, cb := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")

	// not loaded: refused, nothing loaded
	code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", ca)
	if code != 1 || !strings.Contains(errs, "not loaded") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// --load needs --apply
	code, _, errs = tool(t, "capture", "--api", url, "--profile", "alpha", "--out", ca, "--load")
	if code != 1 || !strings.Contains(errs, "give --apply too") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	// loaded by the tool, captured, unloaded
	code, _, errs = tool(t, "capture", "--api", url, "--profile", "alpha", "--out", ca, "--load", "--apply")
	if code != 0 || len(f.insts) != 0 || !slices.Contains(f.calls, "POST /api/load") || !slices.Contains(f.calls, "POST /api/unload") {
		t.Fatalf("exit %d, instances %v, calls %v: %s", code, f.insts, f.calls, errs)
	}
	// already loaded: captured as it is, left loaded
	f.insts["alpha"] = f.instance("alpha", serverCmd)
	code, _, errs = tool(t, "capture", "--api", url, "--profile", "alpha", "--out", cb)
	if code != 0 || f.insts["alpha"] == nil {
		t.Fatalf("exit %d: %s", code, errs)
	}
	a, _ := readCapture(ca)
	if a.Roles[0].Program != "llama-server" || a.Roles[0].Removed["port"] != "50061" || !slices.Contains(a.Roles[0].Argv, `{"enable_thinking": false}`) {
		t.Fatalf("capture %+v", a.Roles[0])
	}
	// the same launch twice: the same command line, and what the API does not
	// give is named
	b, _ := readCapture(cb)
	if !slices.Equal(a.Roles[0].Argv, b.Roles[0].Argv) || !slices.Contains(b.NotExposed, gapEnv) || b.Kind != "script" || b.Roles[0].Env != nil {
		t.Fatalf("capture %+v", b)
	}
}

func TestLoadRefusesWhenTheFleetIsBusy(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *fakeAPI)
		says  string
	}{
		{"loaded on the node", func(f *fakeAPI) {
			in := f.instance("other", "llama-server")
			in["host_node"], in["nodes"] = "node-9", []any{map[string]any{"id": "node-1"}}
			f.insts["other"] = in
		}, "other is loaded on node-1"},
		{"queued", func(f *fakeAPI) { f.queue = []map[string]any{{"profile": "other"}} }, "queued"},
		{"already loaded", func(f *fakeAPI) { f.insts["alpha"] = f.instance("alpha", serverCmd) }, "already loaded"},
		{"would evict", func(f *fakeAPI) { f.plans["alpha"]["victims"] = []any{map[string]any{"profile": "other"}} }, "never evicts"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			c.setup(f)
			code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", filepath.Join(t.TempDir(), "a.json"), "--load", "--apply")
			if code != 1 || !strings.Contains(errs, c.says) || slices.Contains(f.calls, "POST /api/load") || slices.Contains(f.calls, "POST /api/unload") {
				t.Fatalf("exit %d, calls %v: %s", code, f.calls, errs)
			}
		})
	}
}

func TestCommandSplit(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"a b  c", []string{"a", "b", "c"}},
		{`x '{"k": 1}' ''`, []string{"x", `{"k": 1}`, ""}},
		{`x 'it'\''s'`, []string{"x", "it's"}},
	} {
		got, err := splitCommand(c.in)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%q: %q %v, want %q", c.in, got, err, c.want)
		}
	}
	if _, err := splitCommand("x 'open"); err == nil {
		t.Error("an unclosed quote was accepted")
	}
}

// ---- ask ----

func TestAsk(t *testing.T) {
	f, url := fleet(t)
	prompt := filepath.Join(t.TempDir(), "p.txt")
	if err := os.WriteFile(prompt, []byte("In three sentences, explain why the sky is blue."), 0o644); err != nil {
		t.Fatal(err)
	}
	f.insts["alpha"] = f.instance("alpha", serverCmd)
	code, out, errs := tool(t, "ask", "--api", url, "--profile", "alpha", "--seed", "42", "--prompt-file", prompt, "--max-tokens", "512")
	res := decode[AskOut](t, out)
	if code != 0 || !res.Comparable || len(res.Runs) != 2 || res.Runs[0].PromptTokens != 26 || *res.Runs[0].DecodeTokPerS != 18.25 {
		t.Fatalf("exit %d: %s\n%s", code, errs, out)
	}
	// the request names the model, the messages, the seed, stream and the
	// length cap: no sampling field
	for _, c := range f.chats {
		var keys []string
		for k := range c {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"max_tokens", "messages", "model", "seed", "stream"}) {
			t.Fatalf("request fields %v", keys)
		}
	}
	// output that varies with the same seed: not comparable (exit 3)
	f.answers["alpha"] = func(n int) string { return fmt.Sprintf("answer %d", n) }
	code, out, _ = tool(t, "ask", "--api", url, "--profile", "alpha", "--seed", "42", "--prompt-file", prompt)
	if res = decode[AskOut](t, out); code != 3 || res.Result != "not comparable" {
		t.Fatalf("exit %d: %+v", code, res)
	}
	// not loaded and no --load: refused, no request sent
	delete(f.insts, "alpha")
	n := len(f.chats)
	if code, _, errs = tool(t, "ask", "--api", url, "--profile", "alpha", "--seed", "42", "--prompt-file", prompt); code != 1 || len(f.chats) != n {
		t.Fatalf("exit %d: %s", code, errs)
	}
}
