package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestEngineTagArgs(t *testing.T) {
	for _, c := range []struct {
		args                    []string
		flags, pos, add, remove []string
	}{
		{[]string{"llama/b1", "+stable", "-old"}, nil, []string{"llama/b1"}, []string{"stable"}, []string{"old"}},
		{[]string{"--url", "http://x", "llama/b1", "-canary", "--note", "-fast +2"}, []string{"--url", "http://x", "--note", "-fast +2"}, []string{"llama/b1"}, nil, []string{"canary"}},
		{[]string{"llama/b1", "-key", "k", "--comment=why"}, []string{"-key", "k", "--comment=why"}, []string{"llama/b1"}, nil, nil},
		{[]string{"llama/b1", "--", "-key", "+url"}, nil, []string{"llama/b1"}, []string{"url"}, []string{"key"}},
		{[]string{"llama", "b1", "--clear-note", "--bogus"}, []string{"--clear-note", "--bogus"}, []string{"llama", "b1"}, nil, nil},
	} {
		flags, pos, add, remove := tagArgs(c.args)
		if !slices.Equal(flags, c.flags) || !slices.Equal(pos, c.pos) || !slices.Equal(add, c.add) || !slices.Equal(remove, c.remove) {
			t.Errorf("%q: flags %q pos %q add %q remove %q", c.args, flags, pos, add, remove)
		}
	}
}

func TestEngineCLI_TagShowAndListByTag(t *testing.T) {
	var seen []string
	var patch map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		switch {
		case r.Method == "PATCH" && r.URL.Path == "/api/engines/llama/b1":
			b, _ := io.ReadAll(r.Body)
			patch = nil
			json.Unmarshal(b, &patch)
			io.WriteString(w, `{"engine":"llama","build":"b1","tags":["stable"],"note":"fine","digest":"abc"}`)
		case r.Method == "PATCH":
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"invalid label: tag \"Bad\""}}`)
		case r.Method == "GET" && r.URL.Path == "/api/engines/llama/b1":
			io.WriteString(w, `{"engine":"llama","build":"b1","runtime":"program","active":true,"digest":"`+strings.Repeat("d", 64)+`",
				"platforms":[{"platform":"linux-x86_64-cuda","digest":"`+strings.Repeat("p", 64)+`","files":[{"path":"server","sha256":"`+strings.Repeat("f", 64)+`","size":12,"mode":"0755"}]}],
				"tools":[],"lib":[{"path":"split.star","sha256":"`+strings.Repeat("l", 64)+`","size":3}],"tags":["stable"],"note":"fine","pinned_by":["twin"]}`)
		case r.Method == "GET" && r.URL.Path == "/api/engines":
			io.WriteString(w, `{"engines":[{"engine":"llama","active":"b1","builds":[{"build":"b1","runtime":"program","active":true,"digest":"0123456789abcdef",
				"platforms":["linux-x86_64-cuda"],"platform_digests":{"linux-x86_64-cuda":"fedcba9876543210"},"tags":["stable","canary"]}]}],"problems":[],"engine_import":"on"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv(envSchedURL, srv.URL)

	code, out, errs := runEngine(t, "tag", "llama/b1", "+stable", "-old", "--note", "fine", "--comment", "canary passed")
	if code != 0 || !strings.Contains(out, "llama/b1: tags stable") || !strings.Contains(out, "note: fine") {
		t.Fatalf("tag: %d %s %s", code, out, errs)
	}
	if engJSON(patch["add"]) != `["stable"]` || engJSON(patch["remove"]) != `["old"]` || patch["note"] != "fine" || patch["comment"] != "canary passed" {
		t.Fatalf("patch body: %v", patch)
	}
	if code, _, _ := runEngine(t, "tag", "llama/b1", "--clear-note"); code != 0 || patch["note"] != "" || patch["add"] != nil {
		t.Fatalf("clear note: %d %v", code, patch)
	}
	patch = nil
	if code, _, _ := runEngine(t, "tag", "llama/b1", "--note", ""); code != 0 || patch == nil || patch["note"] != "" {
		t.Fatalf(`--note "" must clear the note: %d %v`, code, patch)
	}
	if code, _, errs := runEngine(t, "tag", "llama/b2", "+Bad"); code != 1 || !strings.Contains(errs, "invalid label") {
		t.Fatalf("a refused tag: %d %s", code, errs)
	}
	if code, out, _ := runEngine(t, "tag", "llama/b1"); code != 0 || !strings.Contains(out, "tags stable") {
		t.Fatalf("tag without changes prints the tags: %d %s", code, out)
	}
	for _, bad := range [][]string{{"tag"}, {"tag", "llama"}, {"tag", "llama/b1", "--note", "x", "--clear-note"}, {"tag", "llama/b1", "--note", "", "--clear-note"}, {"show"}} {
		if code, _, _ := runEngine(t, bad...); code != 2 {
			t.Errorf("%q: %d, want 2", bad, code)
		}
	}
	code, out, _ = runEngine(t, "show", "llama/b1")
	if code != 0 || !strings.Contains(out, "llama/b1 (active, runtime program)") || !strings.Contains(out, "pinned by  twin") ||
		!strings.Contains(out, "platform linux-x86_64-cuda") || !strings.Contains(out, strings.Repeat("f", 64)) || !strings.Contains(out, "split.star") {
		t.Fatalf("show: %d %s", code, out)
	}
	code, out, _ = runEngine(t, "list", "--tag", "stable")
	if code != 0 || !strings.Contains(out, "DIGEST") || !strings.Contains(out, "0123456789ab ") || !strings.Contains(out, "stable,canary") ||
		!strings.Contains(out, "linux-x86_64-cuda@fedcba987654") {
		t.Fatalf("list: %d %s", code, out)
	}
	if !slices.Contains(seen, "GET /api/engines?tag=stable") {
		t.Fatalf("requests: %v", seen)
	}
}

func engJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
