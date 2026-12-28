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

// The request-log figures of every recorded tail through the built-in
// reader (no usage mapping), against the golden written before the usage
// mapping and request defaults existed. Every field, after every chunk.
func TestUsageGoldenBuiltIn(t *testing.T) {
	var got []tailreplay.Record
	for _, tail := range tailreplay.Corpus() {
		got = append(got, tailreplay.Replay(t, tail, requestFor(tail), proxy.Options{}))
	}
	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	if *updateUsageGolden {
		if err := os.MkdirAll(filepath.Dir(usageGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(usageGolden, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(usageGolden)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(b, want) {
		return
	}
	var old []tailreplay.Record
	if err := json.Unmarshal(want, &old); err != nil {
		t.Fatal(err)
	}
	if len(old) != len(got) {
		t.Fatalf("%d records, golden has %d", len(got), len(old))
	}
	for i := range got {
		g, _ := json.Marshal(got[i])
		w, _ := json.Marshal(old[i])
		if !bytes.Equal(g, w) {
			t.Errorf("%s:\n got  %s\n want %s", got[i].Name, g, w)
		}
	}
}
