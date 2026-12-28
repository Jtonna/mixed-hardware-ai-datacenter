package api

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
)

var updateLiveTimingsGolden = flag.Bool("update-live-timings-golden", false, "rewrite testdata/live_timings_golden.json from this build")

const liveTimingsGolden = "testdata/live_timings_golden.json"

// The body a kind: llama profile's model server receives, for every
// combination of the requests_live_timings setting, a benchmark header,
// the route and the shape of the body, against the golden written before
// request defaults existed: the built-in rewrite must stay byte for byte.
func TestLiveTimingsGoldenKindLlama(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var lengths []int64
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notUnderTest(w, r) {
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies, lengths = append(bodies, string(b)), append(lengths, r.ContentLength)
		mu.Unlock()
		chatOK(w, r)
	})
	e := newEnv(t, up)
	type row struct {
		Setting  bool   `json:"requests_live_timings"`
		Bench    bool   `json:"bench"`
		Path     string `json:"path"`
		Sent     string `json:"sent"`
		Received string `json:"received"`
	}
	sentBodies := []string{
		`{"model":"alpha","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"alpha","stream":false,"messages":[]}`,
		`{"model":"alpha","messages":[]}`,
		`{"model":"alpha","stream":"true","messages":[]}`,
		`{"model":"alpha","stream":true,"timings_per_token":false,"messages":[]}`,
		`{"model":"alpha","stream":true,"timings_per_token":true}`,
		`{"model":"alpha","stream":true,"stream_options":{"include_usage":true},"messages":[]}`,
		"  \n{ \"model\" : \"alpha\", \"stream\" : true , \"n\": 1.50}",
		`{"model":"alpha","messages":[{"stream":true}]}`,
	}
	var got []row
	for _, setting := range []bool{false, true} {
		e.cfg.RequestsLiveTimings = setting
		for _, bench := range []bool{false, true} {
			for _, path := range []string{"/v1/chat/completions", "/v1/completions", "/v1/embeddings"} {
				for _, sent := range sentBodies {
					req, _ := http.NewRequest("POST", e.front.URL+path, strings.NewReader(sent))
					req.Header.Set("Content-Type", "application/json")
					if bench {
						req.Header.Set("X-Bench-Run", "run-1")
					}
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if resp.StatusCode != 200 {
						t.Fatalf("%s %s: %d", path, sent, resp.StatusCode)
					}
					mu.Lock()
					last, n := bodies[len(bodies)-1], lengths[len(lengths)-1]
					mu.Unlock()
					if n != int64(len(last)) {
						t.Fatalf("Content-Length %d for %d bytes", n, len(last))
					}
					got = append(got, row{Setting: setting, Bench: bench, Path: path, Sent: sent, Received: last})
				}
			}
		}
	}
	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	if *updateLiveTimingsGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(liveTimingsGolden, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(liveTimingsGolden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, want) {
		t.Fatalf("the bodies a kind: llama model server receives changed:\n%s", b)
	}
}
