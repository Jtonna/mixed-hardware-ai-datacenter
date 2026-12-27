package llama_test

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// The helpers of args_test.go, for these tests of the rendered line
// (instance.RenderCommand, which this package cannot import inside).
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

// The setting host_device_first gives the order before release 0.1.13 for
// every profile: the placement order, local device included.
func TestBuildArgsSettingHostDeviceFirst(t *testing.T) {
	o := testOpts
	o.HostDeviceFirst = true
	for _, tc := range []struct {
		pl         core.Placement
		dev, split string
	}{
		{core.Placement{Nodes: []core.PlacedNode{local(7895), remote("a", "192.0.2.2:50052", 14000), remote("b", "192.0.2.3:50052", 7000)}}, "CUDA0,RPC0,RPC1", "9,15,8"},
		{core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 100), local(200), remote("b", "192.0.2.3:50052", 300)}}, "RPC0,CUDA0,RPC1", "5,11,16"},
	} {
		argv, err := llama.BuildArgs(llamaProfile(), tc.pl, 1, o)
		if err != nil {
			t.Fatal(err)
		}
		if s := instance.RenderCommand(argv); !strings.Contains(s, "--device "+tc.dev+" --tensor-split "+tc.split) {
			t.Errorf("%s", s)
		}
		if llama.LocalDeviceLast(llamaProfile(), tc.pl, o) {
			t.Errorf("LocalDeviceLast with the setting on")
		}
	}
}

// The host weight is reduced (hostReserved, node 0) BEFORE the reorder: the
// reserve stays on the host's weight wherever the host's device ends up.
func TestBuildArgsHostReserveBeforeReorder(t *testing.T) {
	pl := core.Placement{Nodes: []core.PlacedNode{local(8000), remote("a", "192.0.2.2:50052", 6000), remote("b", "192.0.2.3:50052", 5000)},
		Host: "host-1", HostReserveMiB: 1000}
	argv, err := llama.BuildArgs(llamaProfile(), pl, 1, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	if s := instance.RenderCommand(argv); !strings.Contains(s, "--device RPC0,RPC1,CUDA0 --tensor-split 11,9,12") {
		t.Fatalf("%s", s)
	}
}

func TestBuildArgsMatchesAppendixA1(t *testing.T) {
	p := llamaProfile()
	p.Name = "gemma-4-12b:64k"
	p.Model = "gemma-4-12b-it-Q4_K_M.gguf"
	p.Ctx = 65536
	p.KVQuant = "q8_0"
	p.FlashAttn = true
	argv, err := llama.BuildArgs(p, core.Placement{Nodes: []core.PlacedNode{remote("ps5", "192.0.2.2:50052", 14000)}}, 5801, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	want := "llama-server-rpc --host 127.0.0.1 --port 5801 --model /models/gemma-4-12b-it-Q4_K_M.gguf --n-gpu-layers 999 --fit off --ctx-size 65536 --parallel 1 --jinja --cache-ram 2048 --ctx-checkpoints 32 -lv 4 --rpc 192.0.2.2:50052 --device RPC0 -ctk q8_0 -ctv q8_0 --flash-attn on"
	if got := instance.RenderCommand(argv); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// The hub extracts workers and context with these regexes (design A.1).
func TestRenderCommandHubRegexes(t *testing.T) {
	rpcRe := regexp.MustCompile(`--rpc[= ]+(\S+)`)
	ctxRe := regexp.MustCompile(`(?:--ctx-size|-c)[= ]+(\d+)`)
	p := llamaProfile()
	p.Ctx = 4096
	p.Parallel = 3
	argv, err := llama.BuildArgs(p, core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 5), remote("b", "192.0.2.3:50052", 5)}}, 5801, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	s := instance.RenderCommand(argv)
	if m := rpcRe.FindStringSubmatch(s); m == nil || m[1] != "192.0.2.2:50052,192.0.2.3:50052" {
		t.Errorf("rpc regex on %q: %v", s, m)
	}
	if m := ctxRe.FindStringSubmatch(s); m == nil || m[1] != "12288" {
		t.Errorf("ctx regex on %q: %v", s, m)
	}
}

// The projection runs with the real load's order: the local device last,
// and devices names the --device list as passed (DeviceOrder maps it back).
func TestProjectArgsLocalDeviceLast(t *testing.T) {
	pl := core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 100), local(200), remote("b", "192.0.2.3:50052", 300)}}
	argv, devices, err := llama.ProjectArgs(llamaProfile(), pl, testOpts, "fit")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(devices, []string{"RPC0", "RPC1", "CUDA0"}) || !strings.Contains(instance.RenderCommand(argv), "--device RPC0,RPC1,CUDA0 --tensor-split 5,16,11") {
		t.Fatalf("devices %q argv %q", devices, argv)
	}
	if o := llama.DeviceOrder(llamaProfile(), pl, testOpts); !reflect.DeepEqual(engine.Unpermute(devices, o), []string{"RPC0", "CUDA0", "RPC1"}) {
		t.Fatalf("placement order of the devices: %q", engine.Unpermute(devices, o))
	}
}

func TestProjectArgsLocalDeviceKeepsPlacementOrderWithHostDeviceFirst(t *testing.T) {
	pl := core.Placement{Nodes: []core.PlacedNode{remote("a", "192.0.2.2:50052", 100), local(200), remote("b", "192.0.2.3:50052", 300)}}
	o := testOpts
	o.HostDeviceFirst = true
	argv, devices, err := llama.ProjectArgs(llamaProfile(), pl, o, "fit")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(devices, []string{"RPC0", "CUDA0", "RPC1"}) || !strings.Contains(instance.RenderCommand(argv), "--device RPC0,CUDA0,RPC1 --tensor-split 5,11,16") {
		t.Fatalf("devices %q argv %q", devices, argv)
	}
}
