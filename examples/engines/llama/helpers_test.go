package llama_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// envProfiles names a configuration export (GET /api/config/export) whose
// profiles are run besides the committed fixtures. It is read from that
// path only; nothing of it is written anywhere.
const envProfiles = "POTLUCK_GOLDEN_PROFILES"

// libPath is the library under test.
var libPath = filepath.Join("lib", "llama.star")

// inputs are the profile sets of the differential: the engine golden's
// fixture, this package's fixture and, when envProfiles is set, an export.
func inputs(t *testing.T) map[string]string {
	t.Helper()
	in := map[string]string{
		"golden-fixture": filepath.Join("..", "..", "..", "internal", "engine", "enginegolden", "testdata", "fixture-profiles.json"),
		"llama-fixture":  filepath.Join("testdata", "profiles.json"),
	}
	if p := os.Getenv(envProfiles); p != "" {
		in["export"] = p
	}
	return in
}

// readInput reads a profiles input as the engine golden does
// (enginegolden/golden_test.go readInput).
func readInput(path string) (*config.Document, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if prof, ok := top["profile"]; ok {
		var id string
		if err := json.Unmarshal(top["id"], &id); err != nil || id == "" {
			return nil, fmt.Errorf("%s: a single profile needs its id", path)
		}
		top = map[string]json.RawMessage{"profiles": json.RawMessage(fmt.Sprintf(`{%q:%s}`, id, prof))}
	}
	if set, ok := top["settings_set"]; ok {
		var keys []string
		var all map[string]json.RawMessage
		if json.Unmarshal(set, &keys) == nil && json.Unmarshal(top["settings"], &all) == nil {
			only := map[string]json.RawMessage{}
			for _, k := range keys {
				if v, ok := all[k]; ok {
					only[k] = v
				}
			}
			top["settings"], _ = json.Marshal(only)
		}
	}
	for _, k := range []string{"format", "revision", "exported_at", "updated_at", "configured", "error", "settings_set"} {
		delete(top, k)
	}
	b, _ = json.Marshal(top)
	doc, _, err := config.ParseStoredDocument(b)
	return doc, err
}

// variants of the cluster settings the llama path reads: the configured
// ones, and every one of them changed.
var variants = []struct {
	name  string
	apply func(*config.Defaults)
}{
	{"configured", func(*config.Defaults) {}},
	{"alt", func(d *config.Defaults) {
		d.HostDeviceFirst = !d.HostDeviceFirst
		d.HostNoMmap = !d.HostNoMmap
		d.WorkerModelDir = !d.WorkerModelDir
		d.CheckpointNearMinStep = flip(d.CheckpointNearMinStep, 64)
		d.CtxCheckpointsDevice = flip(d.CtxCheckpointsDevice, 1)
		d.CacheRAMMiB += 1000
		d.NodeHostCacheRAMMiB += 256
		d.CtxCheckpoints += 3
		d.ServerBin = "/opt/llama/bin/llama-server"
		d.LocalDevice = "Vulkan0"
		d.FitParamsBin = "/opt/llama/bin/llama-fit-params"
	}},
}

func flip(v, to int) int {
	if v == 0 {
		return to
	}
	return 0
}

// profileCase is one profile of one input under one variant.
type profileCase struct {
	input, name, variant string
	p                    core.Profile
	cfg                  *config.Config
}

func (c profileCase) String() string { return c.input + " | " + c.name + " | " + c.variant }

// The committed fixtures are the differential's floor: if a later config
// rule starts refusing their profiles, or a fixture shrinks, the tests must
// fail rather than compare less. Only the optional export may lose profiles
// quietly (it is the owner's own file).
var (
	// fixtureRefused are the committed fixtures' profiles that are meant
	// not to build (the engine golden records their errors). Any other
	// profile of a committed fixture that does not build fails the test,
	// and so does one of these that builds.
	fixtureRefused = map[string]bool{
		"golden-fixture/command-invalid-no-port": true,
		"golden-fixture/invalid-kv":              true,
		"golden-fixture/invalid-parallel":        true,
	}
	// fixtureLlamaProfiles is the least number of kind: llama profiles each
	// committed fixture holds.
	fixtureLlamaProfiles = map[string]int{"golden-fixture": 28, "llama-fixture": 18}
)

// profileCases builds every profile of every input, each validated alone
// with its document's settings and tiers (as the engine golden does), under
// every variant. A committed fixture's profile that does not build fails
// the test unless fixtureRefused lists it; the export's are counted in
// skipped. Profiles of another kind are counted in skipped.
func profileCases(t *testing.T) (out []profileCase, skipped map[string]int) {
	t.Helper()
	skipped = map[string]int{}
	llamaProfiles, seenRefused := map[string]int{}, map[string]bool{}
	ins := inputs(t)
	names := make([]string, 0, len(ins))
	for n := range ins {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, in := range names {
		doc, err := readInput(ins[in])
		if err != nil {
			t.Fatal(err)
		}
		pnames := make([]string, 0, len(doc.Profiles))
		for n := range doc.Profiles {
			pnames = append(pnames, n)
		}
		sort.Strings(pnames)
		for _, name := range pnames {
			spec := doc.Profiles[name]
			if spec == nil {
				spec = &config.ProfileSpec{}
			}
			d := doc.Clone()
			d.Profiles = map[string]*config.ProfileSpec{name: spec}
			cfg, err := config.Build(d, config.Bootstrap{ModelsDir: "/models"}, config.Options{
				FileExists: func(string) bool { return true },
				KeepArgs:   map[string][]string{name: spec.ExtraArgs},
				KeepPaths:  map[string]string{name: spec.Model},
			})
			_, committed := fixtureLlamaProfiles[in]
			refused := fixtureRefused[in+"/"+name]
			switch {
			case err != nil && committed && !refused:
				t.Fatalf("%s: profile %s of a committed fixture does not build: %v", in, name, err)
			case err == nil && refused:
				t.Fatalf("%s: profile %s is listed in fixtureRefused but builds", in, name)
			case err != nil:
				if refused {
					seenRefused[in+"/"+name] = true
				}
				skipped[in+": does not build"]++
				continue
			}
			p := *cfg.Profiles[name]
			if p.Kind != core.KindLlama {
				skipped[in+": kind "+string(p.Kind)]++
				continue
			}
			llamaProfiles[in]++
			for _, v := range variants {
				vc := *cfg
				v.apply(&vc.Defaults)
				out = append(out, profileCase{input: in, name: name, variant: v.name, p: p, cfg: &vc})
			}
		}
	}
	for name := range fixtureRefused {
		if !seenRefused[name] {
			t.Fatalf("%s is listed in fixtureRefused but is not in its fixture", name)
		}
	}
	for in, least := range fixtureLlamaProfiles {
		if llamaProfiles[in] < least {
			t.Fatalf("%s: %d kind: llama profiles, want at least %d (the fixture shrank)", in, llamaProfiles[in], least)
		}
	}
	return out, skipped
}

type placementCase struct {
	name string
	pl   core.Placement
}

// placements are the engine golden's synthetic placements
// (enginegolden/golden_test.go) and a few more. Addresses are
// documentation addresses (RFC 5737).
func placements() []placementCase {
	local := func(budget int) core.PlacedNode { return core.PlacedNode{ID: "local", Local: true, BudgetMiB: budget} }
	remote := func(id string, n, budget int) core.PlacedNode {
		return core.PlacedNode{ID: core.NodeID(id), Addr: fmt.Sprintf("192.0.2.%d:50052", n), BudgetMiB: budget}
	}
	steady := func(pn core.PlacedNode, split int) core.PlacedNode { pn.SplitMiB = split; return pn }
	return []placementCase{
		{"1-local", core.Placement{Nodes: []core.PlacedNode{local(8000)}}},
		{"1-remote", core.Placement{Nodes: []core.PlacedNode{remote("node-a", 11, 6000)}}},
		{"2-local-remote", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000)}}},
		{"2-local-remote-hostfirst", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000)}, HostDeviceFirst: true}},
		{"2-remote-remote", core.Placement{Nodes: []core.PlacedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}}},
		{"2-explicit-split", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000)}, TensorSplit: []int{5, 3}}},
		{"2-bad-split", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000)}, TensorSplit: []int{1}}},
		{"2-zero-budgets", core.Placement{Nodes: []core.PlacedNode{local(-5), remote("node-a", 11, 0)}}},
		{"2-no-addr", core.Placement{Nodes: []core.PlacedNode{local(8000), {ID: "node-x", BudgetMiB: 4000}}}},
		{"3-local-2rpc-split", core.Placement{Nodes: []core.PlacedNode{local(8000), remote("node-a", 11, 6000), remote("node-b", 12, 5000)}, TensorSplit: []int{2, 1, 1}}},
		{"3-local-2rpc-budgets", core.Placement{Nodes: []core.PlacedNode{local(9000), remote("node-a", 11, 6000), remote("node-b", 12, 5000)}}},
		{"3-steady", core.Placement{Nodes: []core.PlacedNode{steady(local(9000), 7000), steady(remote("node-a", 11, 6100), 5000), steady(remote("node-b", 12, 5900), 5000)}}},
		{"3-steady-partial", core.Placement{Nodes: []core.PlacedNode{steady(local(9000), 7000), remote("node-a", 11, 6100), steady(remote("node-b", 12, 5900), 5000)}}},
		{"3-remote-explicit", core.Placement{Nodes: []core.PlacedNode{remote("node-a", 11, 1), remote("node-b", 12, 1), remote("node-c", 13, 1)}, TensorSplit: []int{1, 2, 3}}},
		{"4-host-node-rpc", core.Placement{Host: "node-a", HostReserveMiB: 700, Nodes: []core.PlacedNode{
			remote("node-a", 11, 6000), remote("node-b", 12, 5000), remote("node-c", 13, 4000), remote("node-d", 14, 3000)}}},
		{"4-host-node-steady", core.Placement{Host: "node-a", HostReserveMiB: 900, Nodes: []core.PlacedNode{
			steady(remote("node-a", 11, 6000), 5200), steady(remote("node-b", 12, 5000), 5200), steady(remote("node-c", 13, 4000), 5200), steady(remote("node-d", 14, 3000), 5200)}}},
		{"4-local-3rpc", core.Placement{HostReserveMiB: 500, Nodes: []core.PlacedNode{
			local(12000), remote("node-a", 11, 6000), remote("node-b", 12, 5000), remote("node-c", 13, 4000)}}},
		{"empty", core.Placement{}},
		// beyond the engine golden
		{"2-remote-tiny-host", core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{1, 100}}},
		{"2-remote-zero-host", core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{0, 4}}},
		{"2-remote-bad-split", core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}, TensorSplit: []int{1}}},
		{"2-remote-negative-split", core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}, TensorSplit: []int{-1, 3}}},
		{"2-remote-tiny-fraction", core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{1, 300000}}},
		{"3-remote-budgets-reserve", core.Placement{Host: "node-a", HostReserveMiB: 2500, Nodes: []core.PlacedNode{
			remote("node-a", 11, 11000), remote("node-b", 12, 7300), remote("node-c", 13, 6900)}}},
		{"3-remote-reserve-clamp", core.Placement{Host: "node-a", HostReserveMiB: 99999, Nodes: []core.PlacedNode{
			remote("node-a", 11, 3000), remote("node-b", 12, 3000), remote("node-c", 13, 3000)}}},
		{"5-remote-steady", core.Placement{Host: "node-a", HostReserveMiB: 300, Nodes: []core.PlacedNode{
			steady(remote("node-a", 11, 9000), 4100), steady(remote("node-b", 12, 9000), 4100), steady(remote("node-c", 13, 9000), 4100),
			steady(remote("node-d", 14, 9000), 4100), steady(remote("node-e", 15, 9000), 4100)}}},
		{"6-remote-uneven", core.Placement{Host: "node-a", Nodes: []core.PlacedNode{
			remote("node-a", 11, 13), remote("node-b", 12, 7), remote("node-c", 13, 1), remote("node-d", 14, 1),
			remote("node-e", 15, 1), remote("node-f", 16, 1)}}},
	}
}

// ---- Go values as Starlark values and back ----

func toStar(v any) starlark.Value {
	switch x := v.(type) {
	case nil:
		return starlark.None
	case bool:
		return starlark.Bool(x)
	case int:
		return starlark.MakeInt(x)
	case int64:
		return starlark.MakeInt64(x)
	case float64:
		return starlark.Float(x)
	case string:
		return starlark.String(x)
	case []string:
		l := make([]starlark.Value, len(x))
		for i, s := range x {
			l[i] = starlark.String(s)
		}
		return starlark.NewList(l)
	case []int:
		l := make([]starlark.Value, len(x))
		for i, n := range x {
			l[i] = starlark.MakeInt(n)
		}
		return starlark.NewList(l)
	case []any:
		l := make([]starlark.Value, len(x))
		for i, e := range x {
			l[i] = toStar(e)
		}
		return starlark.NewList(l)
	case kv:
		d := starlark.NewDict(len(x))
		for _, e := range x {
			_ = d.SetKey(starlark.String(e.k), toStar(e.v))
		}
		return d
	}
	panic(fmt.Sprintf("toStar: %T", v))
}

// kv is an ordered map, so generated literals are stable.
type kv []struct {
	k string
	v any
}

func (m kv) with(k string, v any) kv {
	return append(m, struct {
		k string
		v any
	}{k, v})
}

func fromStar(v starlark.Value) any {
	switch x := v.(type) {
	case starlark.NoneType:
		return nil
	case starlark.Bool:
		return bool(x)
	case starlark.Int:
		n, _ := x.Int64()
		return n
	case starlark.Float:
		return float64(x)
	case starlark.String:
		return string(x)
	case *starlark.List:
		out := make([]any, x.Len())
		for i := range out {
			out[i] = fromStar(x.Index(i))
		}
		return out
	case starlark.Tuple:
		out := make([]any, len(x))
		for i := range out {
			out[i] = fromStar(x[i])
		}
		return out
	}
	panic(fmt.Sprintf("fromStar: %s", v.Type()))
}

// literal writes v as Starlark source.
func literal(v any) string {
	return toStar(v).String()
}

func profDict(p core.Profile) kv {
	return kv{}.with("kind", string(p.Kind)).with("model", p.Model).with("ctx", p.Ctx).with("parallel", p.Parallel).
		with("kv_quant", p.KVQuant).with("flash_attn", p.FlashAttn).with("extra_args", nonNilS(p.ExtraArgs)).
		with("tensor_split", nonNilI(p.TensorSplit)).with("host_device_first", p.HostDeviceFirst)
}

func clDict(c *config.Config) kv {
	d := c.Defaults
	return kv{}.with("server_bin", d.ServerBin).with("models_dir", c.ModelsDir).with("local_device", d.LocalDevice).
		with("cache_ram_mib", d.CacheRAMMiB).with("ctx_checkpoints", d.CtxCheckpoints).
		with("checkpoint_near_min_step", d.CheckpointNearMinStep).with("ctx_checkpoints_device", d.CtxCheckpointsDevice).
		with("host_device_first", d.HostDeviceFirst).with("host_no_mmap", d.HostNoMmap).
		with("node_host_cache_ram_mib", d.NodeHostCacheRAMMiB).with("worker_model_dir", d.WorkerModelDir)
}

func plDict(pl core.Placement) kv {
	nodes := make([]any, len(pl.Nodes))
	for i, n := range pl.Nodes {
		nodes[i] = kv{}.with("id", string(n.ID)).with("addr", n.Addr).with("local", n.Local).
			with("budget_mib", n.BudgetMiB).with("split_mib", n.SplitMiB)
	}
	return kv{}.with("nodes", nodes).with("tensor_split", nonNilI(pl.TensorSplit)).with("host", string(pl.Host)).
		with("host_device_first", pl.HostDeviceFirst).with("host_reserve_mib", pl.HostReserveMiB)
}

func nonNilS(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilI(s []int) []int {
	if s == nil {
		return []int{}
	}
	return s
}

// ---- the library in a bare Starlark thread ----

// dialect is the script runtime's (internal/script runtime.go fileOptions).
var dialect = &syntax.FileOptions{Set: true, While: false, TopLevelControl: true, GlobalReassign: false, Recursion: false}

// loadLib runs the library's top level with the script runtime's
// placeholder names and stand-ins for the built-ins only hosted_roles uses.
func loadLib(t *testing.T) (starlark.StringDict, *starlark.Thread) {
	t.Helper()
	src, err := os.ReadFile(libPath)
	if err != nil {
		t.Fatal(err)
	}
	unused := func(name string) *starlark.Builtin {
		return starlark.NewBuiltin(name, func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
			return nil, fmt.Errorf("%s is not available in the function-level test", name)
		})
	}
	pre := starlark.StringDict{
		"BIND": starlark.String("{bind}"), "PORT": starlark.String("{port}"), "KEYFILE": starlark.String("{keyfile}"),
		"MODELS": starlark.String("{models}"), "KEY": starlark.String("{key}"), "ENGINE_DIR": starlark.String("{engine_dir}"),
		"fail": unused("fail"), "role": unused("role"), "addr": unused("addr"), "mem": unused("mem"),
		"engine": unused("engine"), "probe": unused("probe"), "plan": unused("plan"),
	}
	th := &starlark.Thread{Name: "lib", Print: func(*starlark.Thread, string) {}}
	g, err := starlark.ExecFileOptions(dialect, th, "@llama//llama.star", src, pre)
	if err != nil {
		t.Fatalf("library: %v", err)
	}
	g.Freeze()
	return g, th
}

// call calls a library function with Go arguments and returns its result as Go values.
func call(t *testing.T, g starlark.StringDict, th *starlark.Thread, name string, args ...any) any {
	t.Helper()
	fn, ok := g[name]
	if !ok {
		t.Fatalf("library has no %s", name)
	}
	sargs := make(starlark.Tuple, len(args))
	for i, a := range args {
		sargs[i] = toStar(a)
	}
	v, err := starlark.Call(th, fn, sargs, nil)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return fromStar(v)
}
