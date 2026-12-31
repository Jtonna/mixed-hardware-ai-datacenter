package llama_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	_ "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/builtin"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/estimate"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/pool"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/tailreplay"
)

// The Go side of the comparisons: everything here asks Potluck's own code
// for kind: llama profiles, to write the Go answers and to hold them to it.
// It goes with that code; testdata/go-answers stays.

// liveCase is a case as Potluck's configuration builds it.
type liveCase struct {
	p   core.Profile
	cfg *config.Config
}

// fixtureRefused are the fixtures' profiles that are meant not to build.
var fixtureRefused = map[string]bool{
	"golden-fixture/command-invalid-no-port": true,
	"golden-fixture/invalid-kv":              true,
	"golden-fixture/invalid-parallel":        true,
}

var liveOnce = sync.OnceValues(buildLive)

func liveAll(t *testing.T) (map[string]liveCase, caseFile) {
	t.Helper()
	type both = struct {
		m map[string]liveCase
		f caseFile
	}
	v, err := liveOnce()
	if err != nil {
		t.Fatal(err)
	}
	b := both(v)
	return b.m, b.f
}

func liveOf(t *testing.T, c profileCase) liveCase {
	t.Helper()
	m, _ := liveAll(t)
	l, ok := m[c.String()]
	if !ok {
		t.Fatalf("%s: not in the fixtures", c)
	}
	return l
}

func buildLive() (out struct {
	m map[string]liveCase
	f caseFile
}, err error) {
	out.m = map[string]liveCase{}
	out.f.Made = "The llama profiles and cluster settings the library's tests run, as Potluck's configuration built them at commit " +
		"b1f3d32a from two fixture documents of kind: llama profiles. Potluck no longer builds such a profile. " +
		"testdata/go-answers holds the Go code's answers for exactly these cases: a changed case has none."
	at := map[clSettings]int{}
	place := func(s clSettings) int {
		i, ok := at[s]
		if !ok {
			i = len(out.f.Settings)
			at[s] = i
			out.f.Settings = append(out.f.Settings, s)
		}
		return i
	}
	for _, in := range []struct{ name, path string }{
		{"golden-fixture", filepath.Join("..", "..", "..", "internal", "engine", "enginegolden", "testdata", "fixture-profiles.json")},
		{"llama-fixture", filepath.Join("testdata", "profiles.json")},
	} {
		doc, _, err := llamacases.ReadProfiles(in.path)
		if err != nil {
			return out, err
		}
		names := make([]string, 0, len(doc.Profiles))
		for n := range doc.Profiles {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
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
			if refused := fixtureRefused[in.name+"/"+name]; refused != (err != nil) {
				return out, errors.Join(errors.New(in.name+"/"+name+": builds or not, unlike fixtureRefused says"), err)
			} else if refused {
				continue
			}
			p := *cfg.Profiles[name]
			if p.Kind != core.KindLlama {
				continue
			}
			c := caseOf{Input: in.name, Name: name, Settings: map[string]int{}, Profile: profile{Model: p.Model, Ctx: p.Ctx, Parallel: p.Parallel,
				KVQuant: p.KVQuant, FlashAttn: p.FlashAttn, ExtraArgs: nonNilS(p.ExtraArgs), TensorSplit: nonNilI(p.TensorSplit), HostDeviceFirst: p.HostDeviceFirst}}
			for _, v := range variants {
				vc := *cfg
				if v == "alt" {
					llamacases.AltSettings(&vc.Defaults)
					vc.Defaults.WorkerModelDir = !vc.Defaults.WorkerModelDir // read by a host launch on a node
				}
				c.Settings[v] = place(settingsOf(&vc))
				out.m[in.name+" | "+name+" | "+v] = liveCase{p: p, cfg: &vc}
			}
			out.f.Profiles = append(out.f.Profiles, c)
		}
	}
	return out, nil
}

func settingsOf(c *config.Config) clSettings {
	d := c.Defaults
	return clSettings{ServerBin: d.ServerBin, ModelsDir: c.ModelsDir, LocalDevice: d.LocalDevice, CacheRAMMiB: d.CacheRAMMiB,
		CtxCheckpoints: d.CtxCheckpoints, CheckpointNearMinStep: d.CheckpointNearMinStep, CtxCheckpointsDevice: d.CtxCheckpointsDevice,
		HostDeviceFirst: d.HostDeviceFirst, HostNoMmap: d.HostNoMmap, NodeHostCacheRAMMiB: d.NodeHostCacheRAMMiB,
		WorkerModelDir: d.WorkerModelDir, CountHostMemory: d.CountHostMemory, FillReserveKiBPerToken: d.FillReserveKiBPerToken,
		FitParamsBin: d.FitParamsBin, DeviceOverheadMiB: d.DeviceOverheadMiB, HostOverheadMiB: d.HostOverheadMiB, MarginMeasuredMiB: d.MarginMeasuredMiB}
}

// testdata/cases.json is what the configuration builds from the fixtures.
func TestCasesAreWhatTheConfigurationBuilds(t *testing.T) {
	_, f := liveAll(t)
	b, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	if *recordGo {
		if err := os.WriteFile(casesPath, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(b) {
		t.Fatalf("%s is not what the configuration builds now", casesPath)
	}
}

// The placements of cases_test.go begin with the engine golden's.
func TestPlacementsAreTheEngineGoldens(t *testing.T) {
	mine := placements()
	for i, pc := range llamacases.Placements() {
		if got, want := literal(plDict(mine[i].Placement)), literal(plDict(placementOf(pc.Placement))); mine[i].Name != pc.Name || got != want {
			t.Errorf("%s: %s, want %s %s", mine[i].Name, got, pc.Name, want)
		}
	}
}

func placementOf(pl core.Placement) placement {
	out := placement{TensorSplit: pl.TensorSplit, Host: string(pl.Host), HostDeviceFirst: pl.HostDeviceFirst, HostReserveMiB: pl.HostReserveMiB}
	for _, n := range pl.Nodes {
		out.Nodes = append(out.Nodes, placedNode{ID: string(n.ID), Addr: n.Addr, Local: n.Local, BudgetMiB: n.BudgetMiB, SplitMiB: n.SplitMiB})
	}
	return out
}

func corePlacement(pl placement) core.Placement {
	out := core.Placement{TensorSplit: slices.Clone(pl.TensorSplit), Host: core.NodeID(pl.Host), HostDeviceFirst: pl.HostDeviceFirst, HostReserveMiB: pl.HostReserveMiB}
	for _, n := range pl.Nodes {
		out.Nodes = append(out.Nodes, core.PlacedNode{ID: core.NodeID(n.ID), Addr: n.Addr, Local: n.Local, BudgetMiB: n.BudgetMiB, SplitMiB: n.SplitMiB})
	}
	return out
}

// liveLaunches is what each node of pl starts for a load by the scheduler's
// own code: scheduler.HostSpecFor (the device order of deviceorder.go and
// hostnode.go hostSpec) sent as pool.HostLaunchRequest, each worker as
// pool.WorkerLaunchRequest, through the real agent launch manager. lastCap:
// the host's agent advertises host_device_last. nLayer is the model's layer
// count as the scheduler's sizer reads it: nil when the model cannot be
// read, 0 for a core without a sizer. By node id, as says takes it:
// program, argv, environment, refusal and, for the host, whether its device
// is named last.
func liveLaunches(c liveCase, own placement, nLayer *int, lastCap bool, root *agentrender.Root, an []agentrender.Node) map[string][]any {
	pl := corePlacement(own)
	if pl.Host == "" {
		pl.Host = pl.Nodes[0].ID
	}
	f := scheduler.HostSpecFacts{CanHostDeviceLast: func(core.NodeID) bool { return lastCap }}
	switch {
	case nLayer == nil:
		f.OutputLayer = func(*core.Profile) (scheduler.OutputLayer, error) {
			return scheduler.OutputLayer{}, errors.New("the model cannot be read")
		}
	case *nLayer > 0:
		f.OutputLayer = func(*core.Profile) (scheduler.OutputLayer, error) { return scheduler.OutputLayer{Layers: *nLayer}, nil }
	}
	spec := scheduler.HostSpecFor(c.cfg, c.p, pl, f)
	spec.APIKey = apiKey
	nodes := map[string]agentrender.Node{}
	for _, a := range an {
		nodes[a.ID] = a
	}
	out := map[string][]any{}
	for i, n := range pl.Nodes {
		req := agentproto.LaunchRequest{}
		last := false
		if i == 0 {
			req = pool.HostLaunchRequest("ln-diff", "", spec)
			last = req.Host.HostDeviceLast
		} else {
			req = pool.WorkerLaunchRequest("ln-diff", "", spec.Label, scheduler.WorkerTarget{}, c.cfg.Defaults.WorkerModelDir)
		}
		st, ref := root.Launch(nodes[string(n.ID)], req)
		out[string(n.ID)] = []any{st.Program, st.Args, st.Env, ref, last}
	}
	return out
}

// liveSplit is liveLaunches of p with the split of pl as its own.
func liveSplit(c liveCase, own placement, nLayer int, lastCap bool, root *agentrender.Root, an []agentrender.Node) map[string][]any {
	c.p.TensorSplit = slices.Clone(own.TensorSplit)
	return liveLaunches(c, own, &nLayer, lastCap, root, an)
}

// liveDefaults is c with Potluck's default settings.
func liveDefaults(c liveCase) liveCase {
	cfg := *c.cfg
	cfg.Defaults = config.DefaultDefaults()
	return liveCase{p: c.p, cfg: &cfg}
}

// liveHostArgs: the engine's part of a host launch on a node, and whether
// the profile wants the host's device last.
func liveHostArgs(c liveCase) []any {
	e := engine.For(c.p)
	return []any{engine.HostLaunchArgs(e, c.p, instance.HostOptionsFromConfig(c.cfg)), engine.WantHostDeviceLast(e, c.p, c.cfg.Defaults.HostDeviceFirst)}
}

// liveLibrary is what the engine gives for c on a placement, in the order
// TestLibraryMatchesGo compares it: the calls the engine golden records.
func liveLibrary(c liveCase, own placement) []any {
	e, p, pl, o, bin := engine.For(c.p), c.p, corePlacement(own), instance.OptionsFromConfig(c.cfg), c.cfg.Defaults.FitParamsBin
	argv, err := e.LaunchArgs(p, pl, 41000, o)
	pa, pdv, perr := engine.ProjectArgs(e, p, pl, o, bin)
	out := []any{argv, llamacases.ErrText(err), e.ChildEnv(p, pl), engine.LocalDeviceLast(e, p, pl, o), engine.DeviceOrder(e, p, pl, o),
		engine.SplitFractions(e, p, pl), pa, pdv, llamacases.ErrText(perr)}
	for _, h := range projectHosts(own) {
		a, dv, ord, err := engine.ProjectArgsHosted(e, p, pl, h.host, h.hostLast, c.cfg.Defaults.HostNoMmap, o, bin)
		out = append(out, a, dv, ord, llamacases.ErrText(err))
	}
	return out
}

func liveQuantize(w []int) []int { return llama.QuantizeSplit(slices.Clone(w)) }

// liveTensorSplit: whether the launch is refused, and its --tensor-split.
func liveTensorSplit(c liveCase, own placement) []any {
	argv, err := engine.For(c.p).LaunchArgs(c.p, corePlacement(own), 41000, instance.OptionsFromConfig(c.cfg))
	want := ""
	if i := slices.Index(argv, "--tensor-split"); i >= 0 {
		want = argv[i+1]
	}
	return []any{err != nil, want}
}

// liveServer is a llama-server on the scheduler's machine: the refusal, the
// argv after the program, the environment sorted.
func liveServer(c liveCase, own placement) []any {
	e, pl := engine.For(c.p), corePlacement(own)
	argv, err := e.LaunchArgs(c.p, pl, 41000, instance.OptionsFromConfig(c.cfg))
	if err != nil {
		return []any{err.Error(), nil, nil}
	}
	env := slices.Clone(e.ChildEnv(c.p, pl))
	sort.Strings(env)
	return []any{"", argv[1:], env}
}

// liveTimeouts: the remote shares' fractions and link speeds, then the load
// timeout of each size, rounded up to a second.
func liveTimeouts(c liveCase, own placement, links map[string]float64, sizes ...int64) []any {
	pl := corePlacement(own)
	shares := instance.RemoteShares(engine.SplitFractions(engine.For(c.p), c.p, pl), pl, func(id core.NodeID) float64 { return links[string(id)] })
	fr, lk := []any{}, []any{}
	for _, s := range shares {
		fr, lk = append(fr, s.Fraction), append(lk, s.LinkMBs)
	}
	out := []any{fr, lk}
	for _, size := range sizes {
		out = append(out, int64((instance.LoadTimeoutFor(size, shares)+time.Second-1)/time.Second))
	}
	return out
}

// liveFileBytes is the model size the load timeout is made from.
func liveFileBytes(t *testing.T, dir, model string) int64 {
	t.Helper()
	cn := &scheduler.ConfigNeeds{Cfg: &config.Config{ModelsDir: dir}}
	info, err := cn.Need(&core.Profile{Name: "p", Kind: core.KindLlama, Model: model})
	if err != nil {
		t.Fatal(err)
	}
	return info.FileBytes
}

// liveCheckpoints: a checkpoint's size as the plan check shows it, then the
// MiB of each number of them.
func liveCheckpoints(cellBytes int64, ns []int) []any {
	ck := estimate.Ckpt{CellBytes: cellBytes}
	shown, _ := json.Marshal(ck.CellMiB())
	out := []any{string(shown)}
	for _, n := range ns {
		out = append(out, ck.TotalMiB(n))
	}
	return out
}

// liveSnapshot is what the engine's load-log reader has after lines, as the
// library's dicts: each device, then the host memory.
func liveSnapshot(lines []string) []any {
	l := llama.NewLoadLog()
	for _, s := range lines {
		l.Feed(s)
	}
	s := l.Snapshot()
	var out []any
	for _, d := range s.Devices {
		out = append(out, map[string]any{"name": d.Name, "host": d.Host, "model_mib": d.ModelMiB, "kv_mib": d.KVMiB, "compute_mib": d.ComputeMiB})
	}
	h := s.HostMem
	return append(out, map[string]any{"recurrent_mib": h.RecurrentMiB, "checkpoint_mib": h.CheckpointMiB,
		"checkpoints_created": int64(h.CheckpointsCreated), "checkpoints_held": int64(h.CheckpointsHeld), "largest_checkpoint_mib": h.LargestCheckpointMiB})
}

// liveRefuses: whether the settings refuse key: value under defaults.
func liveRefuses(t *testing.T, key, value string) bool {
	t.Helper()
	_, err := config.Parse([]byte("defaults:\n  " + key + ": " + value + "\n"))
	refused := err != nil && strings.Contains(err.Error(), "defaults: "+key+":")
	if err != nil && !refused {
		t.Fatalf("%s = %s: the Go settings fail for another reason: %v", key, value, err)
	}
	return refused
}

// liveUsage is the request log's record of tail, read by the built-in
// reader, as JSON.
func liveUsage(t *testing.T, tail tailreplay.Tail, req string) string {
	t.Helper()
	return mustJSON(t, tailreplay.Replay(t, tail, req, proxy.Options{}))
}

// liveTimings is request body b after the built-in live-timings rewrite.
func liveTimings(t *testing.T, b string) []any {
	t.Helper()
	got, ok := rewritten(t, b, func(e *proxy.Extracted) bool { return e.AddTimingsPerToken() })
	return []any{got, ok}
}
