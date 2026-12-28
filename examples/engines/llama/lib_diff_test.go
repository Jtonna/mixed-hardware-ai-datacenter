package llama_test

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	_ "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/builtin"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
)

// diffs collects the differences of one test.
type diffs struct {
	n     int
	lines []string
}

func (d *diffs) check(where, what string, want, got any) {
	d.n++
	if reflect.DeepEqual(norm(want), norm(got)) {
		return
	}
	d.lines = append(d.lines, fmt.Sprintf("%s: %s: go %v, script %v", where, what, show(want), show(got)))
}

// report fails the test on any difference, and when it made fewer than
// least comparisons: least is what the committed inputs are known to give,
// so a test whose input shrank (or vanished) fails instead of passing on
// less.
func (d *diffs) report(t *testing.T, least int) {
	t.Helper()
	t.Logf("%d comparisons, %d differences", d.n, len(d.lines))
	if d.n == 0 || d.n < least {
		t.Fatalf("%d comparisons, want at least %d: the test's input shrank", d.n, least)
	}
	if len(d.lines) == 0 {
		return
	}
	l := d.lines
	if len(l) > 80 {
		l = append(l[:80:80], fmt.Sprintf("... and %d more", len(d.lines)-80))
	}
	t.Fatalf("the library differs from the Go code:\n%s", strings.Join(l, "\n"))
}

// norm makes Go and Starlark results comparable: every list is []any, every
// int an int64. nil, None and an empty list are all the empty list: right
// for argv and env, where Go returns nil for none; it also means a library
// function that returns None where Go returns an empty list passes.
func norm(v any) any {
	switch x := v.(type) {
	case nil:
		return []any{}
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case []int:
		out := make([]any, len(x))
		for i, n := range x {
			out[i] = int64(n)
		}
		return out
	case []float64:
		out := make([]any, len(x))
		for i, f := range x {
			out[i] = f
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = norm(e)
		}
		return out
	case int:
		return int64(x)
	}
	return v
}

func show(v any) string {
	s := fmt.Sprintf("%#v", v)
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// tuple splits a library (value..., error) result.
func tuple(v any) []any { return v.([]any) }

// TestLibraryMatchesGo compares every library function with the Go code it
// ports, on every profile, variant and placement: exactly the calls the
// engine golden records (enginegolden/adapter_test.go), through the same
// engine seam the scheduler uses.
func TestLibraryMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	cases, skipped := profileCases(t)
	t.Logf("%d profile x variant cases; skipped %v", len(cases), skipped)
	var d diffs
	draft := map[string]int{} // comparisons per draft profile (draft_test.go)
	for _, c := range cases {
		before := d.n
		p, cfg := c.p, c.cfg
		e := engine.For(p)
		o := instance.OptionsFromConfig(cfg)
		ho := instance.HostOptionsFromConfig(cfg)
		prof, cl := profDict(p), clDict(cfg)
		where := c.String()

		d.check(where, "host_launch_args", engine.HostLaunchArgs(e, p, ho), call(t, g, th, "host_launch_args", prof, cl))
		d.check(where, "want_host_device_last", engine.WantHostDeviceLast(e, p, cfg.Defaults.HostDeviceFirst),
			call(t, g, th, "want_host_device_last", prof, cfg.Defaults.HostDeviceFirst))

		for _, pc := range placements() {
			pl := pc.Placement
			w := where + " | " + pc.Name
			pd := plDict(pl)

			argv, err := e.LaunchArgs(p, pl, 41000, o)
			r := tuple(call(t, g, th, "build_args", prof, pd, 41000, cl))
			d.check(w, "build_args", argv, r[0])
			d.check(w, "build_args error", llamacases.ErrText(err), r[1])

			d.check(w, "child_env", e.ChildEnv(p, pl), call(t, g, th, "child_env", pd))
			d.check(w, "local_device_last", engine.LocalDeviceLast(e, p, pl, o), call(t, g, th, "local_device_last", prof, pd, cl))
			d.check(w, "device_order", engine.DeviceOrder(e, p, pl, o), call(t, g, th, "device_order", prof, pd, cl))
			d.check(w, "split_fractions", engine.SplitFractions(e, p, pl), call(t, g, th, "split_fractions", prof, pd))

			bin := cfg.Defaults.FitParamsBin
			pa, pdv, err := engine.ProjectArgs(e, p, pl, o, bin)
			r = tuple(call(t, g, th, "project_args", prof, pd, cl, bin))
			d.check(w, "project_args", pa, r[0])
			d.check(w, "project_args devices", pdv, r[1])
			d.check(w, "project_args error", llamacases.ErrText(err), r[2])

			last := len(pl.Nodes) - 1
			for _, h := range []struct {
				name     string
				host     int
				hostLast bool
			}{{"host0-first", 0, false}, {"host0-last", 0, true}, {"hostN-last", last, true}, {"host-out-of-range", len(pl.Nodes), false}} {
				a, dv, ord, err := engine.ProjectArgsHosted(e, p, pl, h.host, h.hostLast, cfg.Defaults.HostNoMmap, o, bin)
				r := tuple(call(t, g, th, "project_args_hosted", prof, pd, h.host, h.hostLast, cfg.Defaults.HostNoMmap, cl, bin))
				hw := w + " | " + h.name
				d.check(hw, "project_args_hosted", a, r[0])
				d.check(hw, "project_args_hosted devices", dv, r[1])
				d.check(hw, "project_args_hosted order", ord, r[2])
				d.check(hw, "project_args_hosted error", llamacases.ErrText(err), r[3])
			}
		}
		if isDraft(c) {
			draft[c.name] += d.n - before
		}
	}
	requireDraftCompared(t, draft, 1354)
	d.report(t, 78532) // what the committed fixtures give
}

// TestQuantizeSplitMatchesGo runs QuantizeSplit and the library's
// quantize_split on many weight lists.
func TestQuantizeSplitMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	var d diffs
	seed := uint32(7)
	next := func(n int) int { seed = seed*1664525 + 1013904223; return int(seed>>8) % n }
	for i := 0; i < 3000; i++ {
		n := 1 + next(40)
		w := make([]int, n)
		for j := range w {
			switch next(6) {
			case 0:
				w[j] = 0
			case 1:
				w[j] = -next(50)
			default:
				w[j] = next(20000)
			}
		}
		want := llama.QuantizeSplit(append([]int(nil), w...))
		d.check(fmt.Sprint(w), "quantize_split", want, call(t, g, th, "quantize_split", w))
	}
	d.report(t, 3000)
}

// TestFmtFloatMatchesAgent checks fmt_float against the agent's
// strconv.FormatFloat(v, 'f', -1, 64) of a host launch's tensor_split.
func TestFmtFloatMatchesAgent(t *testing.T) {
	g, th := loadLib(t)
	var d diffs
	vals := []float64{0, 1, 0.5, 1.0 / 3, 2.0 / 3, 1.0 / 6, 1.0 / 32, 31.0 / 32, 1e-4, 9.99e-5, 1.0 / 300001, 3e-7, 1.0 / 101, 0.1, 0.2, 0.3}
	for i := 1; i <= 64; i++ {
		for j := 1; j <= i; j++ {
			vals = append(vals, float64(j)/float64(i))
		}
	}
	for _, v := range vals {
		d.check(fmt.Sprint(v), "fmt_float", strconv.FormatFloat(v, 'f', -1, 64), call(t, g, th, "fmt_float", v))
	}
	d.report(t, len(vals))
}

// TestAtoiMatchesGo checks atoi against strconv.Atoi.
func TestAtoiMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	var d diffs
	for _, s := range []string{"", "0", "7", "+7", "-7", "-", "+", "007", "1e3", "0x10", "1_000", " 1", "1 ", "3.5",
		"9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775809", "99999999999999999999"} {
		v, err := strconv.Atoi(s)
		if err != nil {
			v = 0 // Atoi's value beside a range error is not used
		}
		r := tuple(call(t, g, th, "atoi", s))
		d.check(fmt.Sprintf("%q", s), "atoi", []any{int64(v), err == nil}, r)
	}
	d.report(t, 19)
}
