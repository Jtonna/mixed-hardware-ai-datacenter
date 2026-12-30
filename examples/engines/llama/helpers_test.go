package llama_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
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

// variants of the cluster settings the llama path reads: the configured
// ones, and every one of them changed (the engine golden's, and
// worker_model_dir, which only a host launch on a node reads).
var variants = []struct {
	name  string
	apply func(*config.Defaults)
}{
	{"configured", func(*config.Defaults) {}},
	{"alt", func(d *config.Defaults) {
		llamacases.AltSettings(d)
		d.WorkerModelDir = !d.WorkerModelDir // read by a host launch on a node
	}},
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
	fixtureLlamaProfiles = map[string]int{"golden-fixture": 28, "llama-fixture": 28}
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
		doc, _, err := llamacases.ReadProfiles(ins[in])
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

// placements are the engine golden's synthetic placements
// (testutil/llamacases) and more with a host on a node.
func placements() []llamacases.Placement {
	remote := llamacases.Remote
	steady := llamacases.Steady
	return append(llamacases.Placements(), []llamacases.Placement{
		{Name: "2-remote-tiny-host", Placement: core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{1, 100}}},
		{Name: "2-remote-zero-host", Placement: core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{0, 4}}},
		{Name: "2-remote-bad-split", Placement: core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}, TensorSplit: []int{1}}},
		{Name: "2-remote-negative-split", Placement: core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 6000), remote("node-b", 12, 3000)}, TensorSplit: []int{-1, 3}}},
		{Name: "2-remote-tiny-fraction", Placement: core.Placement{Host: "node-a", Nodes: []core.PlacedNode{remote("node-a", 11, 1), remote("node-b", 12, 1)}, TensorSplit: []int{1, 300000}}},
		{Name: "3-remote-budgets-reserve", Placement: core.Placement{Host: "node-a", HostReserveMiB: 2500, Nodes: []core.PlacedNode{
			remote("node-a", 11, 11000), remote("node-b", 12, 7300), remote("node-c", 13, 6900)}}},
		{Name: "3-remote-reserve-clamp", Placement: core.Placement{Host: "node-a", HostReserveMiB: 99999, Nodes: []core.PlacedNode{
			remote("node-a", 11, 3000), remote("node-b", 12, 3000), remote("node-c", 13, 3000)}}},
		{Name: "5-remote-steady", Placement: core.Placement{Host: "node-a", HostReserveMiB: 300, Nodes: []core.PlacedNode{
			steady(remote("node-a", 11, 9000), 4100), steady(remote("node-b", 12, 9000), 4100), steady(remote("node-c", 13, 9000), 4100),
			steady(remote("node-d", 14, 9000), 4100), steady(remote("node-e", 15, 9000), 4100)}}},
		{Name: "6-remote-uneven", Placement: core.Placement{Host: "node-a", Nodes: []core.PlacedNode{
			remote("node-a", 11, 13), remote("node-b", 12, 7), remote("node-c", 13, 1), remote("node-d", 14, 1),
			remote("node-e", 15, 1), remote("node-f", 16, 1)}}},
	}...)
}

// ---- Go values as Starlark values and back ----

func toStar(v any) starlark.Value {
	switch x := v.(type) {
	case starlark.Value:
		return x // already a script value (a fleet.place answer)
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
		with("node_host_cache_ram_mib", d.NodeHostCacheRAMMiB).with("worker_model_dir", d.WorkerModelDir).
		with("count_host_memory", d.CountHostMemory).with("fill_reserve_kib_per_token", d.FillReserveKiBPerToken)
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
// placeholder names and stand-ins for the built-ins only hosted_roles uses
// (fail is Starlark's own).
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
		"role": unused("role"), "addr": unused("addr"), "mem": unused("mem"),
		"engine": unused("engine"), "probe": unused("probe"), "plan": unused("plan"), "engine_settings": unused("engine_settings"),
		"files": starlarkstruct.FromStringDict(starlark.String("files"), starlark.StringDict{"path": unused("files.path"), "stat": unused("files.stat")}),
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
	sargs := make(starlark.Tuple, len(args))
	for i, a := range args {
		sargs[i] = toStar(a)
	}
	v, err := llamalib.CallStar(th, g, name, sargs)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return fromStar(v)
}
