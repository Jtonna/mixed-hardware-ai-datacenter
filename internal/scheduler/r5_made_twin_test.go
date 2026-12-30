package scheduler

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	llamalib "github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/inforce"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
)

// Review M2 (second round), make then load: a twin made from Go's plan as
// the twin tool makes it (single.star with device_mib the plan's
// will_take and buffers_mib / buffers_device_mib from inforce.Buffers on
// the plan's row) reserves what the Go profile reserves, whatever Go had
// measured before the twin was made (nothing, a log equal to the
// projection, above it, below it), then through further loads whose log
// is equal, above or below, and after a build change, for which it is made
// again: its device_mib is a snapshot of the build's projection, and of the
// mark a disagreeing log left on it (Go's mark is per llama build, so a
// twin made on a marked projection drifts at the build change even when the
// new build projects the same: twin plan finds it). With the projected
// buffers copied in place of the ones in force, the twin of a marked
// projection is lowered or raised a second time (the mutation file).
func TestR5_MadeTwinReservesAsGo(t *testing.T) {
	withLlamaLib(t)
	withTwinFile(t)
	before := map[string][]polEvent{
		"nothing measured":           nil,
		"a log equal to it":          {polLogged(polModel, 0, 7000)},
		"a log above the projection": {polLogged(6400, 0, 7000)},
		"a log below the projection": {polLogged(5500, 0, 6500)},
	}
	after := []polEvent{polLogged(polModel, 0, 7000), polLogged(6400, 0, 7000), polLogged(6420, 0, 7000), polLogged(5500, 0, 6500),
		polLoad(7000, "normal"), {what: "build"}, polLogged(6400, 0, 7000), polLoad(7000, "normal"),
		// cycle peaks above the made figure: with the fill reserve on, Go
		// raises its reservation to them (release review, wave 1 addendum)
		polLoad(9500, "normal"), polLoad(8000, "normal")}
	var n, marked, refused, abovePeak int
	var diffs []string
	for _, name := range []string{"nothing measured", "a log equal to it", "a log above the projection", "a log below the projection"} {
		for _, output := range []int{0, 40} {
			for _, reserve := range []bool{false, true} {
				where := fmt.Sprintf("%s / output %d / reserve %v", name, output, reserve)
				goSide := newPolGoOutput(t, openNeedStore(t), reserve, output)
				for _, ev := range before[name] {
					goSide.load(ev)
				}
				opts := madeOptions(t, goSide, "b1")
				twin := newMadeTwin(t, opts, "b1", goSide)
				compare := func(at string) {
					gr, tr := goSide.reserved(), twin.reserved()
					n++
					if gr["a"] != tr["a"] {
						diffs = append(diffs, fmt.Sprintf("%s, %s: go reserves %d, the made twin %d (options %v)", where, at, gr["a"], tr["a"], opts))
					}
				}
				compare("just made")
				for i, ev := range after {
					if ev.what == "build" {
						// device_mib is a snapshot of the build's projection
						// (and of its mark): the twin re-pinned on the new
						// build refuses to load, and is made again on it
						goSide.setBuild(polBuild2)
						stale := newMadeTwin(t, opts, "b2", goSide)
						if err := stale.planErr(); err == nil || !strings.Contains(err.Error(), "were made for build b1 (build:b1 on linux-x86_64), this load uses build b2 (build:b2): make the twin again") {
							t.Errorf("%s: the re-pinned twin plans (%v), want a refusal", where, err)
						} else {
							refused++
						}
						opts = madeOptions(t, goSide, "b2")
						twin = newMadeTwin(t, opts, "b2", goSide)
					} else {
						g0 := goSide.reserved()["a"]
						goSide.load(ev)
						twin.load(ev)
						if goSide.reserved()["a"] != g0 {
							marked++
						}
						// a cycle peak above the figure the twin was made
						// with: Go raises its reservation (fill reserve on),
						// and compare below holds the twin to the same
						if made, _ := strconv.Atoi(opts["device_mib"]); reserve && ev.model == nil && ev.gave > made && goSide.reserved()["a"] > made {
							abovePeak++
						}
					}
					compare(fmt.Sprintf("after event %d (%s)", i+1, ev))
				}
			}
		}
	}
	t.Logf("%d comparisons, %d differences, %d changes of Go's figure, %d loads with the reserve on whose cycle peak raised Go above the made figure, %d re-pinned twins refused at the build change", n, len(diffs), marked, abovePeak, refused)
	for _, d := range diffs {
		t.Error(d)
	}
	if abovePeak < 8 {
		t.Errorf("%d loads raised Go above the made twin's figure by a peak: want one per sequence with the reserve on at least", abovePeak)
	}
	if refused != 16 {
		t.Errorf("%d re-pinned twins refused at the build change, want all 16", refused)
	}
	if n < 140 || marked < 40 {
		t.Fatalf("%d comparisons, %d changes: the sequences shrank", n, marked)
	}
}

// newPolGoOutput is the one-node Go side whose projection has an output
// buffer of output MiB (the JSON form's: in the self-check's replacement,
// not in the device figure).
func newPolGoOutput(t *testing.T, st *needstore.Store, reserve bool, output int) *polGo {
	g := newPolGo(t, st, false, reserve, polBuild1, false)
	if output > 0 {
		g.output = output
		for k := range g.h.c.proj.rows {
			delete(g.h.c.proj.rows, k)
		}
		g.setBuild(polBuild1)
	}
	return g
}

// madeOptions are the made twin's options, from Go's plan of m now, made
// on llama build (withLlamaLib's builds have no digests: the name stands
// for the programs).
func madeOptions(t *testing.T, g *polGo, build string) map[string]string {
	r := g.h.c.dryPlan("m")
	if r.Memory == nil || len(r.Memory.Nodes) != 1 {
		t.Fatalf("go plan: no memory rows: %+v", r)
	}
	row := r.Memory.Nodes[0]
	if want := g.reserved()["a"]; row.WillTakeMiB != want {
		t.Fatalf("the plan check says %d, the reservation is %d", row.WillTakeMiB, want)
	}
	failed := r.Memory.Projection != nil && r.Memory.Projection.SelfCheck == SelfCheckFailed
	buf, dev, ok := inforce.Buffers(inforce.Row{ModelMiB: int64(row.ProjectedModelMiB), ContextMiB: int64(row.ProjectedContextMiB),
		ComputeMiB: int64(row.ProjectedComputeMiB), OutputMiB: int64(row.ProjectedOutputMiB), SelfMiB: int64(row.ProjectedSelfMiB),
		Projected: row.ProjectedModelMiB > 0}, failed)
	if !ok {
		t.Fatalf("go plan row not projected: %+v", row)
	}
	return map[string]string{"model": "twin.gguf", "ctx": "32768", "node": "a", "ready_timeout_s": "3600",
		"device_mib": fmt.Sprint(row.WillTakeMiB), "buffers_mib": fmt.Sprint(buf), "buffers_device_mib": fmt.Sprint(dev),
		"figures_build": build, "figures_digests": "linux-x86_64=build:" + build}
}

// newMadeTwin is single.star as the twin tool writes it, on node a: its CL
// table written by the function twin make itself calls (cltable.ForTwin,
// the only writer) from Go's settings as GET /api/config/settings lists
// them (every setting of g's configuration, numbers as JSON decodes them),
// so the twin carries the cluster's fill reserve because the tool copied
// it, not because the test set it (release review, wave 1 addendum: the
// tool dropped R5's two keys and this test, which set the value in the
// file by hand, could not see it).
func newMadeTwin(t *testing.T, opts map[string]string, build string, g *polGo) *polTwin {
	settings := map[string]any{}
	for _, f := range config.SettingFields(config.ScopeSettings) {
		v := config.SettingValue(g.h.cfg, f.Scope, f.Key)
		switch x := v.(type) {
		case int:
			v = float64(x)
		case int64:
			v = float64(x)
		}
		settings[f.Key] = v
	}
	src, err := cltable.ForTwin(profiles.Single, llamalib.Llama, settings, nil)
	if err != nil {
		t.Fatalf("the twin tool's CL writer: %v", err)
	}
	if tb, _ := cltable.Parse(src); !slices.Contains(tb, cltable.Entry{Key: "fill_reserve_kib_per_token", Value: int64(g.h.cfg.Defaults.FillReserveKiBPerToken)}) {
		t.Fatalf("the made twin's CL table %v does not carry Go's fill reserve %d", tb, g.h.cfg.Defaults.FillReserveKiBPerToken)
	}
	mdb, err := bench.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mdb.Close() })
	mst, err := measure.Open(mdb)
	if err != nil {
		t.Fatal(err)
	}
	return newPolTwinFrom(t, mst, false, opts, build, false, src)
}

// withTwinFile gives the test host the made twin's model file.
func withTwinFile(t *testing.T) {
	old := testScriptHost.files
	f := maps.Clone(old)
	f["twin.gguf"] = 4096
	testScriptHost.files = f
	t.Cleanup(func() { testScriptHost.files = old })
}
