package scheduler

import (
	"fmt"
	"os"
	"reflect"
	"regexp"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// The llama library's placement arguments against the Go request (R7.2):
// for every test profile under every settings variant and a grid of
// context sizes, parallel slots and fill reserve settings, the library's
// fill_reserve_mib is the Go fillReserveMiB, and place_args, read as a
// fleet.place call, gives the placer request the Go path builds (request)
// in everything a placement depends on: the pool limit, the minimum share,
// the tiers, the forced nodes, the per-node reserve and the warm-file
// preference. The library is only read from the examples tree; nothing of
// it is linked into the scheduler.

const llamaLibPath = "../../examples/engines/llama/lib/llama.star"

// llamaLib runs the library's top level (as examples/engines/llama's
// loadLib does), with stand-ins for the built-ins it does not call here.
func llamaLib(t *testing.T) (starlark.StringDict, *starlark.Thread) {
	t.Helper()
	src, err := os.ReadFile(llamaLibPath)
	if err != nil {
		t.Fatal(err)
	}
	unused := func(name string) *starlark.Builtin {
		return starlark.NewBuiltin(name, func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
			return nil, fmt.Errorf("%s is not available here", name)
		})
	}
	pre := starlark.StringDict{}
	for _, k := range []string{"BIND", "PORT", "KEYFILE", "MODELS", "KEY", "ENGINE_DIR"} {
		pre[k] = starlark.String("{" + k + "}")
	}
	th := &starlark.Thread{Name: "lib"}
	opts := &syntax.FileOptions{Set: true, TopLevelControl: true}
	// every other name the runtime predeclares (fail, role, files, ...) is
	// a stand-in: these functions call none of them, and a name another
	// step adds to the runtime needs no edit here
	undefined := regexp.MustCompile(`undefined: ([A-Za-z_][A-Za-z0-9_]*)`)
	var g starlark.StringDict
	for range 100 {
		g, err = starlark.ExecFileOptions(opts, th, "@llama//llama.star", src, pre)
		m := undefined.FindStringSubmatch(fmt.Sprint(err))
		if err == nil || m == nil {
			break
		}
		pre[m[1]] = unused(m[1])
	}
	if err != nil {
		t.Fatalf("library: %v", err)
	}
	g.Freeze()
	return g, th
}

func starDict(m map[string]any) *starlark.Dict {
	d := starlark.NewDict(len(m))
	for k, v := range m {
		var sv starlark.Value
		switch x := v.(type) {
		case int:
			sv = starlark.MakeInt(x)
		case string:
			sv = starlark.String(x)
		case bool:
			sv = starlark.Bool(x)
		case float64:
			sv = starlark.Float(x)
		case []string:
			l := make([]starlark.Value, len(x))
			for i, s := range x {
				l[i] = starlark.String(s)
			}
			sv = starlark.NewList(l)
		case []int:
			l := make([]starlark.Value, len(x))
			for i, n := range x {
				l[i] = starlark.MakeInt(n)
			}
			sv = starlark.NewList(l)
		default:
			panic(fmt.Sprintf("starDict: %T", v))
		}
		_ = d.SetKey(starlark.String(k), sv)
	}
	return d
}

func (h *harness) libDicts(p *core.Profile) (prof, cl *starlark.Dict) {
	d := h.cfg.Defaults
	prof = starDict(map[string]any{"kind": string(p.Kind), "model": p.Model, "ctx": p.Ctx, "parallel": p.Parallel,
		"force_nodes": append([]string{}, p.ForceNodes...), "allow_tiers": append([]int{}, p.AllowTiers...), "max_nodes": p.MaxNodes})
	cl = starDict(map[string]any{"max_pool": d.MaxPool, "min_share_mib": d.MinShareMiB, "fill_reserve_kib_per_token": d.FillReserveKiBPerToken})
	return prof, cl
}

// libPlaceRequest is place_args for p read as fleet.place(need, **args).
func libPlaceRequest(t *testing.T, g starlark.StringDict, th *starlark.Thread, prof, cl *starlark.Dict, need int) script.PlaceRequest {
	t.Helper()
	v, err := llamalib.CallStar(th, g, "place_args", starlark.Tuple{prof, cl})
	if err != nil {
		t.Fatalf("place_args: %v", err)
	}
	d := v.(*starlark.Dict)
	req := script.PlaceRequest{NeedMiB: int64(need), Evict: true}
	strs := func(v starlark.Value) []string {
		var out []string
		it := v.(*starlark.List)
		for i := range it.Len() {
			out = append(out, string(it.Index(i).(starlark.String)))
		}
		return out
	}
	for _, k := range d.Keys() {
		val, _, _ := d.Get(k)
		n, _ := starlark.AsInt32(val)
		switch string(k.(starlark.String)) {
		case "min_share_mib":
			req.MinShareMiB = int64(n)
		case "reserve_mib":
			req.ReserveMiB = int64(n)
		case "max_nodes":
			req.MaxNodes = n
		case "tiers":
			req.Tiers = strs(val)
		case "nodes":
			req.Nodes = strs(val)
		case "prefer_last_loaded":
			req.PreferLastLoaded = string(val.(starlark.String))
		default:
			t.Fatalf("place_args gave %s, which this test does not read", k)
		}
	}
	return req
}

func TestLibraryPlaceArgsMatchGo(t *testing.T) {
	g, th := llamaLib(t)
	shapes := []struct{ ctx, parallel int }{{0, 0}, {4096, 1}, {8191, 3}, {32768, 4}, {1000, 2}, {131072, 1}}
	kibs := []int{-1, 0, 1, 64, 160, 1000} // -1: as the variant sets it
	compared, fills := 0, 0
	for _, v := range placeVariants {
		for _, kib := range kibs {
			h := newHarness(t)
			placeFleet(h)
			v.set(h)
			if kib >= 0 {
				h.cfg.Defaults.FillReserveKiBPerToken = kib
			}
			profiles := placeProfiles(h)
			h.viewChanged()
			for _, p := range profiles {
				for _, sh := range shapes {
					p.Ctx, p.Parallel = sh.ctx, sh.parallel
					what := fmt.Sprintf("%s kib %d %s ctx %d parallel %d", v.name, kib, p.Name, sh.ctx, sh.parallel)
					prof, cl := h.libDicts(p)
					fv, err := llamalib.CallStar(th, g, "fill_reserve_mib", starlark.Tuple{prof, cl})
					if err != nil {
						t.Fatal(err)
					}
					if lib, _ := starlark.AsInt32(fv); lib != h.c.fillReserveMiB(p) {
						t.Errorf("%s: fill reserve: library %d, go %d", what, lib, h.c.fillReserveMiB(p))
					}
					fills++
					req := libPlaceRequest(t, g, th, prof, cl, p.NeedsMiB)
					in := h.c.scriptPlaceInput(p, 0, h.c.scriptNodes())
					got, err := in.request(req)
					if err != nil {
						t.Fatalf("%s: %v (%+v)", what, err, req)
					}
					want, _, err := h.c.request(p)
					if err != nil {
						t.Fatal(err)
					}
					if len(p.ForceNodes) > 0 {
						// forced: no fit check, so only which nodes and in
						// what order, and the rules that drop one
						if !reflect.DeepEqual(got.Force, want.Force) || got.MinShareMiB != want.MinShareMiB || !reflect.DeepEqual(got.AllowTiers, want.AllowTiers) {
							t.Errorf("%s: forced request\n  library %+v %d %v\n  go      %+v %d %v", what, got.Force, got.MinShareMiB, got.AllowTiers, want.Force, want.MinShareMiB, want.AllowTiers)
						}
						compared++
						continue
					}
					if got.Limit() != min(want.Limit(), script.MaxPlacePool) || got.MinShareMiB != want.MinShareMiB ||
						!reflect.DeepEqual(got.AllowTiers, want.AllowTiers) || got.PerNodeReserveMiB != want.PerNodeReserveMiB || len(got.Force) != 0 {
						t.Errorf("%s: request\n  library limit %d min_share %d tiers %v reserve %d force %v\n  go      limit %d min_share %d tiers %v reserve %d",
							what, got.Limit(), got.MinShareMiB, got.AllowTiers, got.PerNodeReserveMiB, got.Force,
							want.Limit(), want.MinShareMiB, want.AllowTiers, want.PerNodeReserveMiB)
					}
					if req.PreferLastLoaded != lastFileOf(p) {
						t.Errorf("%s: prefer_last_loaded %q, go warms on %q", what, req.PreferLastLoaded, lastFileOf(p))
					}
					compared++
				}
			}
		}
	}
	t.Logf("%d requests and %d fill reserves compared", compared, fills)
	if compared != len(placeVariants)*len(kibs)*12*len(shapes) {
		t.Fatalf("%d compared", compared)
	}
}
