package script

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

// The no-place golden: scripts that never call fleet.place must plan byte
// for byte as they did before the built-in existed. The golden file was
// written by this test on the commit before fleet.place was added
// (go test ./internal/script -run TestNoPlaceGolden -update-noplace); from
// then on it is only compared.

var updateNoPlace = flag.Bool("update-noplace", false, "rewrite testdata/noplace-golden.json")

const noPlaceGolden = "testdata/noplace-golden.json"

// noPlaceCase is one script of the golden.
type noPlaceCase struct {
	name string
	src  string
	lib  map[string][]byte // extra library files for the llama engine
	req  Request
}

// llamaExample reads a file of the llama example package (library or
// profile).
func llamaExample(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "examples", "engines", "llama", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func noPlaceCases(t *testing.T) []noPlaceCase {
	t.Helper()
	llamaLib := map[string][]byte{"llama.star": []byte(llamaExample(t, "lib/llama.star"))}
	single := Request{Profile: "twin", Model: "twin", Options: map[string]string{
		"model": "models/qwen.gguf", "ctx": "8192", "flash_attn": "true", "kv_quant": "q8_0", "build": "b100",
		"node": "big", "device_mib": "9000", "ready_timeout_s": "435", "extra_arg_1": "--temp", "extra_arg_2": "0.6"}}
	cases := []noPlaceCase{
		{name: "example-program", src: exProgram},
		{name: "example-container", src: exContainer},
		{name: "example-split", src: exSplit},
		{name: "library-split", src: `load("@llama//split.star", "split")
def plan(req, fleet):
    return plan(split(fleet, engine("llama"), files.path("models/qwen.gguf"), 64, 2), api = "chat")
`},
		{name: "llama-single", src: llamaExample(t, "profiles/single.star"), lib: llamaLib, req: single},
		{name: "llama-split3", src: llamaExample(t, "profiles/split3.star"), lib: llamaLib},
		{name: "held-figures", src: `
def plan(req, fleet):
    out = []
    for n in fleet.nodes(evict = False):
        out.append("%s %d %d %s" % (n.id, n.free_device_mib, n.free_device_mib_if_evicted, n.held_by))
    fail(";".join(out))
`},
	}
	for i, src := range brokenScripts {
		cases = append(cases, noPlaceCase{name: "broken-" + itoa(i), src: src})
	}
	return cases
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// noPlaceResult is one script's plan or error, as the golden keeps it.
type noPlaceResult struct {
	Plan *Plan  `json:"plan,omitempty"`
	Err  *Error `json:"error,omitempty"`
}

func TestNoPlaceGolden(t *testing.T) {
	got := map[string]noPlaceResult{}
	for _, c := range noPlaceCases(t) {
		h := newHost()
		if c.lib != nil {
			h.files["example.gguf"] = 16000
			for _, key := range []string{"llama/b100", "llama/"} {
				e := h.engines[key]
				lib := map[string][]byte{}
				for k, v := range e.Lib {
					lib[k] = v
				}
				for k, v := range c.lib {
					lib[k] = v
				}
				e.Lib = lib
				e.Platforms = map[string][]string{
					"linux-x86_64-cuda":   {"llama-server", "rpc-server"},
					"linux-x86_64-vulkan": {"llama-server", "rpc-server"},
				}
				h.engines[key] = e
			}
		}
		h.nodes[1].HeldBy, h.nodes[1].FreeDeviceMiBIfEvicted, h.nodes[1].FreeRAMMiBIfEvicted = "other", 20000, 31000
		req := c.req
		if req.Profile == "" {
			req = Request{Profile: "p", Model: "m", Options: map[string]string{"ctx": "8192"}}
		}
		p, err := Run(context.Background(), c.src, req, h, Limits{})
		var r noPlaceResult
		if err != nil {
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("%s: error %T %v", c.name, err, err)
			}
			cp := *e
			r.Err = &cp
		} else {
			r.Plan = &p
		}
		got[c.name] = r
	}
	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	if *updateNoPlace {
		if err := os.MkdirAll(filepath.Dir(noPlaceGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(noPlaceGolden, b, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d cases)", noPlaceGolden, len(got))
		return
	}
	want, err := os.ReadFile(noPlaceGolden)
	if err != nil {
		t.Fatalf("%v (write it with -update-noplace on the commit before fleet.place)", err)
	}
	if !bytes.Equal(want, b) {
		var w map[string]json.RawMessage
		_ = json.Unmarshal(want, &w)
		var g map[string]json.RawMessage
		_ = json.Unmarshal(b, &g)
		for name := range g {
			if !bytes.Equal(compact(w[name]), compact(g[name])) {
				t.Errorf("%s:\n want %s\n got  %s", name, w[name], g[name])
			}
		}
		for name := range w {
			if _, ok := g[name]; !ok {
				t.Errorf("%s: in the golden, not run", name)
			}
		}
		t.Fatal("a script that does not call fleet.place plans differently than before")
	}
	if len(got) < 40 {
		t.Fatalf("%d cases, want at least 40", len(got))
	}
}

func compact(b []byte) []byte {
	var buf bytes.Buffer
	if json.Compact(&buf, b) != nil {
		return b
	}
	return buf.Bytes()
}
