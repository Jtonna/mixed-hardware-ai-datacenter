package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// runTwin is the plan the profile's script gives on the fake's node-1 with llama
// build b (the fake's digests), from the package's library, as the scheduler
// would for a load.
func runTwin(t *testing.T, body map[string]any, f *fakeAPI, b string) (script.Plan, error) {
	t.Helper()
	lib, err := os.ReadFile("../../lib/llama.star")
	if err != nil {
		t.Fatal(err)
	}
	files := []string{"llama-server", "rpc-server"}
	e := script.Engine{Name: "llama", Build: b, Runtime: "program", Digests: f.llama[b], Lib: map[string][]byte{"llama.star": lib},
		Platforms: map[string][]string{"linux-x86_64-cuda": files, "linux-x86_64-vulkan": files}}
	opts := map[string]string{}
	for k, v := range obj(body["options"]) {
		switch x := v.(type) {
		case string:
			opts[k] = x
		case bool:
			opts[k] = strconv.FormatBool(x)
		default:
			opts[k] = fmt.Sprint(canon(x))
		}
	}
	pins := map[string]string{}
	for k, v := range obj(body["engines"]) {
		pins[k] = str(v)
	}
	h := &loadHost{e: e, nodes: []script.NodeFacts{{ID: "node-1", Name: "node-1", Platform: "linux-x86_64-cuda", Tier: "gpu",
		FreeDeviceMiB: 24000, FreeRAMMiB: 60000, TotalDeviceMiB: 24576, Capabilities: []string{"generic_launch", "host_launch", "host_device_last"}}}}
	if f.scriptNodes != nil {
		h.nodes = f.scriptNodes
	}
	h.peaks = f.peaks
	return script.Run(context.Background(), str(body["script"]), script.Request{Profile: "alpha", Model: "alpha", Options: opts, Engines: pins}, h, script.Limits{})
}

type loadHost struct {
	e     script.Engine
	nodes []script.NodeFacts
	peaks map[string]string // a node's measured row, whatever the key
}

func (h *loadHost) Measured(key, node, engine, digest string) []byte {
	if r, ok := h.peaks[node]; ok {
		return []byte(r)
	}
	return nil
}

func (h *loadHost) Nodes() []script.NodeFacts { return h.nodes }

func (h *loadHost) Engines() script.Engines { return h }

func (h *loadHost) Engine(name, build string) (script.Engine, bool) {
	if name != h.e.Name || (build != "" && build != h.e.Build) {
		return script.Engine{}, false
	}
	return h.e, true
}

func (h *loadHost) FileSize(string) (int64, bool) { return 4096 << 20, true }

func (h *loadHost) Probe(context.Context, string, string, string, []string) ([]byte, error) {
	return nil, errors.New("no probes here")
}
