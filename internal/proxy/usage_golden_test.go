package proxy_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/tailreplay"
)

var updateUsageGolden = flag.Bool("update-usage-golden", false, "rewrite testdata/usage_golden.json from this build")

const usageGolden = "testdata/usage_golden.json"

// RequestFor is the client's body for a replayed tail: streamed for an
// event stream, plain otherwise.
func requestFor(tail tailreplay.Tail) string {
	if tail.SSE() {
		return `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	}
	return `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
}

// firstTokenFixed is how issue #31's fix moves the first token in the
// golden, which was written before it: the old figure was the first read
// with a data event or with no event at all, so a keep-alive comment (or
// an event with no generated text) set it. Every other figure of every
// tail stays as it was.
var firstTokenFixed = map[string]int{
	"sse 1 keep-alive before the first token":                1,
	"sse 4 keep-alives before the first token":               4,
	"sse 19 bare comment keep-alives before the first token": 19,
	"sse role-only event before the first token":             1,
	"sse OpenAI shape: role chunk, usage chunk, no timings":  1,
	"sse first token event split across writes":              2,
	"sse truncated during the prompt":                        -1,
	"sse error event only":                                   -1,
}

// addedAfterGolden are tails added to the corpus after the golden was
// written: answers with no generated text before their end, or only a
// refusal. Only a refusal (generated text) sets the first token; an empty
// completion or an error mid-stream leaves it unset, whatever keep-alives
// came first, so the request log has no first_token_at for them.
var addedAfterGolden = map[string]int{
	"sse refusal only":                       1,
	"sse empty completion":                   -1,
	"sse empty completion after keep-alives": -1,
	"sse error mid-stream after keep-alives": -1,
}

// The request-log figures of every recorded tail through the built-in
// reader (no usage mapping), against the golden written before the usage
// mapping and request defaults existed: every field, after every chunk,
// identical, but for the first token moved by issue #31's fix
// (firstTokenFixed).
func TestUsageGoldenBuiltIn(t *testing.T) {
	var got []tailreplay.Record
	for _, tail := range tailreplay.Corpus() {
		got = append(got, tailreplay.Replay(t, tail, requestFor(tail), proxy.Options{}))
	}
	if *updateUsageGolden {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(usageGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(usageGolden, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want := readUsageGolden(t)
	byName := map[string]tailreplay.Record{}
	for _, r := range got {
		byName[r.Name] = r
	}
	added := 0
	for _, r := range got {
		v, ok := addedAfterGolden[r.Name]
		if !ok {
			continue
		}
		added++
		if r.FirstTokenAtChunk != v {
			t.Errorf("%s: first token at chunk %d, want %d", r.Name, r.FirstTokenAtChunk, v)
		}
	}
	if added != len(addedAfterGolden) || len(got)-added != len(want) {
		t.Fatalf("%d records (%d added after the golden), golden has %d", len(got), added, len(want))
	}
	got = got[:0]
	for _, w := range want {
		g, ok := byName[w.Name]
		if !ok {
			t.Fatalf("%s: in the golden, not in the corpus", w.Name)
		}
		got = append(got, g)
	}
	moved := 0
	for i := range want {
		if v, ok := firstTokenFixed[want[i].Name]; ok {
			if want[i].FirstTokenAtChunk == v {
				t.Errorf("%s: the golden already has the first token at chunk %d", want[i].Name, v)
			}
			want[i].FirstTokenAtChunk = v
			moved++
		}
		g, _ := json.Marshal(got[i])
		w, _ := json.Marshal(want[i])
		if !bytes.Equal(g, w) {
			t.Errorf("%s:\n got  %s\n want %s", got[i].Name, g, w)
		}
	}
	if moved != len(firstTokenFixed) {
		t.Fatalf("%d of %d first-token changes matched a golden record", moved, len(firstTokenFixed))
	}
}

func readUsageGolden(t *testing.T) []tailreplay.Record {
	t.Helper()
	b, err := os.ReadFile(usageGolden)
	if err != nil {
		t.Fatal(err)
	}
	var recs []tailreplay.Record
	if err := json.Unmarshal(b, &recs); err != nil {
		t.Fatal(err)
	}
	return recs
}
