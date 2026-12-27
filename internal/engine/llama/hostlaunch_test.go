package llama

import (
	"slices"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
)

// The host launch's extra_args are BuildArgs' own flags without what depends
// on where the program runs (design 8.1 item 5): the agent adds --host,
// --port, the model, the context, --rpc, --device and --tensor-split; a host
// on a node has no prompt cache in RAM and may load without mmap.
func TestHostLaunchArgsMatchTheServerCommand(t *testing.T) {
	p := core.Profile{Name: "x", Kind: core.KindLlama, Model: "m.gguf", Ctx: 8192, Parallel: 2, KVQuant: "q8_0", FlashAttn: true,
		ExtraArgs: []string{"--temp", "0.7"}}
	pl := core.Placement{Nodes: []core.PlacedNode{{ID: "a", Addr: "192.0.2.12:50052", BudgetMiB: 1000}, {ID: "b", Addr: "192.0.2.13:50052", BudgetMiB: 1000}}}
	full, err := BuildArgs(p, pl, 9000, engine.BuildOptions{ServerBin: "llama-server", ModelsDir: "/models", CacheRAMMiB: 2048, CtxCheckpoints: 32})
	if err != nil {
		t.Fatal(err)
	}
	placed := map[string]bool{"--host": true, "--port": true, "--model": true, "--ctx-size": true, "--parallel": true,
		"--rpc": true, "--device": true, "--tensor-split": true}
	var rest []string
	for i := 1; i < len(full); i++ {
		if placed[full[i]] {
			i++
			continue
		}
		rest = append(rest, full[i])
	}
	i := slices.Index(rest, "--cache-ram")
	rest[i+1] = "0"
	if got := HostLaunchArgs(p, engine.HostOptions{CtxCheckpoints: 32}); !slices.Equal(got, rest) {
		t.Fatalf("\n got %v\nwant %v", got, rest)
	}
	withNoMmap := HostLaunchArgs(p, engine.HostOptions{NoMmap: true, CtxCheckpoints: 32})
	if slices.Index(withNoMmap, "--no-mmap") < 0 || len(withNoMmap) != len(rest)+1 {
		t.Fatal(withNoMmap)
	}
	// None of the agent's own flags.
	for _, a := range withNoMmap {
		if placed[a] || a == "-m" || a == "-c" || a == "--api-key" {
			t.Fatal(a)
		}
	}
}
