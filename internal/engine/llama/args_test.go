package llama

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
)

var testOpts = engine.BuildOptions{
	ServerBin:   "llama-server-rpc",
	ModelsDir:   "/models",
	LocalDevice: "CUDA0",
	CacheRAMMiB: 2048, CtxCheckpoints: 32,
}

func remote(id, addr string, budget int) core.PlacedNode {
	return core.PlacedNode{ID: core.NodeID(id), Addr: addr, BudgetMiB: budget}
}

func local(budget int) core.PlacedNode {
	return core.PlacedNode{ID: "host-1", Local: true, BudgetMiB: budget}
}

func llamaProfile() core.Profile {
	return core.Profile{Name: "g", Kind: core.KindLlama, Model: "g.gguf", Ctx: 8192, Parallel: 1, KVQuant: "f16"}
}

func TestBuildArgsLlama(t *testing.T) {
	q8 := llamaProfile()
	q8.Ctx = 65536
	q8.KVQuant = "q8_0"
	q8.FlashAttn = true

	par := llamaProfile()
	par.Ctx = 4096
	par.Parallel = 2

	zeroPar := llamaProfile()
	zeroPar.Parallel = 0

	extra := llamaProfile()
	extra.ExtraArgs = []string{"--no-webui", "--threads", "4"}

	forced := llamaProfile()
	forced.TensorSplit = []int{60, 40}

	first := llamaProfile()
	first.HostDeviceFirst = true

	base := func(port, ctx, par string) []string {
		return []string{"llama-server-rpc", "--host", "127.0.0.1", "--port", port, "--model", "/models/g.gguf",
			"--n-gpu-layers", "999", "--fit", "off", "--ctx-size", ctx, "--parallel", par, "--jinja", "--cache-ram", "2048", "--ctx-checkpoints", "32", "-lv", "4"}
	}
	cat := func(parts ...[]string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}

	tests := []struct {
		name string
		prof core.Profile
		pl   core.Placement
		want []string
	}{
		{"local only", llamaProfile(), core.Placement{Nodes: []core.PlacedNode{local(7000)}},
			cat(base("5801", "8192", "1"), []string{"--device", "CUDA0"})},
		{"one remote q8 flash", q8, core.Placement{Nodes: []core.PlacedNode{remote("ps5", "192.0.2.2:50052", 14000)}},
			cat(base("5801", "65536", "1"), []string{"--rpc", "192.0.2.2:50052", "--device", "RPC0", "-ctk", "q8_0", "-ctv", "q8_0", "--flash-attn", "on"})},
		{"two remotes split from budgets", llamaProfile(), core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 14000), remote("b", "192.0.2.3:50052", 7000)}},
			cat(base("5801", "8192", "1"), []string{"--rpc", "192.0.2.2:50052,192.0.2.3:50052", "--device", "RPC0,RPC1", "--tensor-split", "21,11"})},
		// The local device is named last (WantHostDeviceLast), its split
		// weight moved with it; the RPC names keep the --rpc order.
		{"local first in the placement, last on the command line", llamaProfile(), core.Placement{Nodes: []core.PlacedNode{local(7895), remote("a", "192.0.2.2:50052", 14000), remote("b", "192.0.2.3:50052", 7000)}},
			cat(base("5801", "8192", "1"), []string{"--rpc", "192.0.2.2:50052,192.0.2.3:50052", "--device", "RPC0,RPC1,CUDA0", "--tensor-split", "15,8,9"})},
		{"local in the middle counts only remotes and goes last", llamaProfile(), core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 100), local(200), remote("b", "192.0.2.3:50052", 300)}},
			cat(base("5801", "8192", "1"), []string{"--rpc", "192.0.2.2:50052,192.0.2.3:50052", "--device", "RPC0,RPC1,CUDA0", "--tensor-split", "5,16,11"})},
		{"a forced split moves with the local device", forced, core.Placement{Nodes: []core.PlacedNode{local(1), remote("a", "192.0.2.2:50052", 1)}},
			cat(base("5801", "8192", "1"), []string{"--rpc", "192.0.2.2:50052", "--device", "RPC0,CUDA0", "--tensor-split", "40,60"})},
		{"profile asks for the host device first", first, core.Placement{Nodes: []core.PlacedNode{local(7895), remote("a", "192.0.2.2:50052", 14000), remote("b", "192.0.2.3:50052", 7000)}},
			cat(base("5801", "8192", "1"), []string{"--rpc", "192.0.2.2:50052,192.0.2.3:50052", "--device", "CUDA0,RPC0,RPC1", "--tensor-split", "9,15,8"})},
		{"parallel multiplies ctx", par, core.Placement{Nodes: []core.PlacedNode{local(7000)}},
			cat(base("5801", "8192", "2"), []string{"--device", "CUDA0"})},
		{"parallel zero means one", zeroPar, core.Placement{Nodes: []core.PlacedNode{local(7000)}},
			cat(base("5801", "8192", "1"), []string{"--device", "CUDA0"})},
		{"profile tensor split wins over budgets", forced, core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 1), remote("b", "192.0.2.3:50052", 1)}},
			cat(base("5801", "8192", "1"), []string{"--rpc", "192.0.2.2:50052,192.0.2.3:50052", "--device", "RPC0,RPC1", "--tensor-split", "60,40"})},
		{"placement tensor split wins", llamaProfile(), core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 1), remote("b", "192.0.2.3:50052", 1)}, TensorSplit: []int{1, 3}},
			cat(base("5801", "8192", "1"), []string{"--rpc", "192.0.2.2:50052,192.0.2.3:50052", "--device", "RPC0,RPC1", "--tensor-split", "1,3"})},
		{"single device omits split even when one is given", forced, core.Placement{Nodes: []core.PlacedNode{local(5)}, TensorSplit: []int{100}},
			cat(base("5801", "8192", "1"), []string{"--device", "CUDA0"})},
		{"extra args last", extra, core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 14000)}},
			cat(base("5801", "8192", "1"), []string{"--rpc", "192.0.2.2:50052", "--device", "RPC0", "--no-webui", "--threads", "4"})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildArgs(tc.prof, tc.pl, 5801, testOpts)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestDeviceOrderAndPermute(t *testing.T) {
	p := llamaProfile()
	for _, tc := range []struct {
		name string
		pl   core.Placement
		want []int
	}{
		{"remotes only", core.Placement{Nodes: []core.PlacedNode{remote("a", "x:1", 1), remote("b", "y:1", 1)}}, []int{0, 1}},
		{"local first", core.Placement{Nodes: []core.PlacedNode{local(1), remote("a", "x:1", 1), remote("b", "y:1", 1)}}, []int{1, 2, 0}},
		{"local middle", core.Placement{Nodes: []core.PlacedNode{remote("a", "x:1", 1), local(1), remote("b", "y:1", 1)}}, []int{0, 2, 1}},
		{"local last", core.Placement{Nodes: []core.PlacedNode{remote("a", "x:1", 1), local(1)}}, []int{0, 1}},
		{"local alone", core.Placement{Nodes: []core.PlacedNode{local(1)}}, []int{0}},
	} {
		got := DeviceOrder(p, tc.pl, testOpts)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: order %v, want %v", tc.name, got, tc.want)
		}
		v := []string{"n0", "n1", "n2"}[:len(tc.pl.Nodes)]
		if back := engine.Unpermute(engine.Permute(v, got), got); !reflect.DeepEqual(back, v) {
			t.Errorf("%s: engine.Unpermute(Permute) = %v", tc.name, back)
		}
	}
	if w := []int{1, 2}; !reflect.DeepEqual(engine.Unpermute(w, []int{0, 0}), w) {
		t.Error("Unpermute of a non-permutation must return its input")
	}
}

func TestBuildArgsWindowsModelsDir(t *testing.T) {
	o := testOpts
	o.ModelsDir = `C:\models`
	argv, err := BuildArgs(llamaProfile(), core.Placement{Nodes: []core.PlacedNode{local(1)}}, 1, o)
	if err != nil {
		t.Fatal(err)
	}
	if argv[6] != `C:\models\g.gguf` {
		t.Fatalf("model arg = %q", argv[6])
	}
}

func TestBuildArgsErrors(t *testing.T) {
	noLocalDev := testOpts
	noLocalDev.LocalDevice = ""
	tests := []struct {
		name string
		opts engine.BuildOptions
		pl   core.Placement
		want string
	}{
		{"empty placement", testOpts, core.Placement{}, "no nodes"},
		{"remote without address", testOpts, core.Placement{Nodes: []core.PlacedNode{remote("a", "", 5)}}, "address"},
		{"split length mismatch", testOpts, core.Placement{Nodes: []core.PlacedNode{local(1), remote("a", "x:1", 1)}, TensorSplit: []int{1}}, "tensor split"},
		{"explicit split with no positive value", testOpts, core.Placement{Nodes: []core.PlacedNode{local(5), remote("a", "x:1", 5)}, TensorSplit: []int{0, 0}}, "tensor split"},
		{"explicit split with a negative value", testOpts, core.Placement{Nodes: []core.PlacedNode{local(5), remote("a", "x:1", 5)}, TensorSplit: []int{-1, 3}}, "negative"},
		{"no local device configured", noLocalDev, core.Placement{Nodes: []core.PlacedNode{local(1)}}, "local device"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildArgs(llamaProfile(), tc.pl, 1, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// Forced placement has no fit check (design 7.3), so a node's budget can be
// zero or negative (free below headroom); budget-derived weights are clamped
// to at least 1 instead of failing the load. Explicit splits are not.
func TestBuildArgsBudgetSplitClampedToOne(t *testing.T) {
	for _, tc := range []struct {
		budgets [2]int
		want    string
	}{
		// the local device (first budget) is named last, its weight with it
		{[2]int{-300, 5000}, "31,1"},
		{[2]int{0, 0}, "16,16"},
		{[2]int{7000, -1}, "1,31"},
	} {
		pl := core.Placement{Nodes: []core.PlacedNode{local(tc.budgets[0]), remote("a", "x:1", tc.budgets[1])}}
		argv, err := BuildArgs(llamaProfile(), pl, 1, testOpts)
		if err != nil {
			t.Fatalf("%v: %v", tc.budgets, err)
		}
		got := ""
		for i, a := range argv {
			if a == "--tensor-split" {
				got = argv[i+1]
			}
		}
		if got != tc.want {
			t.Errorf("%v: --tensor-split %q, want %q", tc.budgets, got, tc.want)
		}
	}
}

// Defect 2: llama initialises its CUDA backend whatever --device says, which
// costs ~102 MiB of the host GPU per child. A placement without the local node
// hides the GPU from the child; one with it leaves the variable inherited.
func TestChildEnvOverrides(t *testing.T) {
	remoteOnly := core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 1), remote("b", "192.0.2.3:50052", 1)}}
	withLocal := core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 1), local(1)}}
	localOnly := core.Placement{Nodes: []core.PlacedNode{local(1)}}

	if got := ChildEnvOverrides(llamaProfile(), remoteOnly); !reflect.DeepEqual(got, []string{"CUDA_VISIBLE_DEVICES="}) {
		t.Errorf("remote only: %q", got)
	}
	if got := ChildEnvOverrides(llamaProfile(), withLocal); len(got) != 0 {
		t.Errorf("with local node: %q", got)
	}
	if got := ChildEnvOverrides(llamaProfile(), localOnly); len(got) != 0 {
		t.Errorf("local only: %q", got)
	}
}

// The instance command joins the model with the shared path rule
// (internal/modelpath): a sub-folder keeps working, a path the rule refuses
// never reaches llama-server.
func TestBuildArgsModelPathRule(t *testing.T) {
	pl := core.Placement{Nodes: []core.PlacedNode{local(1)}}
	p := llamaProfile()
	p.Model = "sub/g.gguf"
	argv, err := BuildArgs(p, pl, 1, testOpts)
	if err != nil || argv[6] != "/models/sub/g.gguf" {
		t.Fatalf("sub-folder: %q %v", argv, err)
	}
	for _, bad := range []string{".trash/0123/g.gguf", "../g.gguf", "/etc/g.gguf", `sub\g.gguf`} {
		p.Model = bad
		if argv, err := BuildArgs(p, pl, 1, testOpts); err == nil {
			t.Errorf("model %q: built %q, want refused", bad, argv)
		}
	}
}
