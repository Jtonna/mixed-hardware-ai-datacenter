package llama_test

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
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
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = norm(e)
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
// ports, on every profile, variant and placement.
func TestLibraryMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	gos := openGo(t, "library")
	cases := profileCases(t)
	var d diffs
	draft := map[string]int{} // comparisons per draft profile (draft_test.go)
	for _, c := range cases {
		before := d.n
		prof, cl := profDict(c.p), clDict(c.cl)
		where := c.String()

		a := gos.says(t, where, liveHostArgs(liveOf(t, c))...)
		d.check(where, "host_launch_args", a[0], call(t, g, th, "host_launch_args", prof, cl))
		d.check(where, "want_host_device_last", a[1], call(t, g, th, "want_host_device_last", prof, c.cl.HostDeviceFirst))

		for _, pc := range placements() {
			pl := pc.Placement
			w := where + " | " + pc.Name
			pd := plDict(pl)
			a := gos.says(t, w, liveLibrary(liveOf(t, c), pl)...)

			r := tuple(call(t, g, th, "build_args", prof, pd, 41000, cl))
			d.check(w, "build_args", a[0], r[0])
			d.check(w, "build_args error", a[1], r[1])

			d.check(w, "child_env", a[2], call(t, g, th, "child_env", pd))
			d.check(w, "local_device_last", a[3], call(t, g, th, "local_device_last", prof, pd, cl))
			d.check(w, "device_order", a[4], call(t, g, th, "device_order", prof, pd, cl))
			d.check(w, "split_fractions", a[5], call(t, g, th, "split_fractions", prof, pd))

			bin := c.cl.FitParamsBin
			r = tuple(call(t, g, th, "project_args", prof, pd, cl, bin))
			d.check(w, "project_args", a[6], r[0])
			d.check(w, "project_args devices", a[7], r[1])
			d.check(w, "project_args error", a[8], r[2])

			for i, h := range projectHosts(pl) {
				a := a[9+4*i:]
				r := tuple(call(t, g, th, "project_args_hosted", prof, pd, h.host, h.hostLast, c.cl.HostNoMmap, cl, bin))
				hw := w + " | " + h.name
				d.check(hw, "project_args_hosted", a[0], r[0])
				d.check(hw, "project_args_hosted devices", a[1], r[1])
				d.check(hw, "project_args_hosted order", a[2], r[2])
				d.check(hw, "project_args_hosted error", a[3], r[3])
			}
		}
		if isDraft(c) {
			draft[c.name] += d.n - before
		}
	}
	requireDraftCompared(t, draft, 1354)
	d.report(t, 78532) // what the committed cases give
}

// projectHost is one host position of a hosted projection.
type projectHost struct {
	name     string
	host     int
	hostLast bool
}

func projectHosts(pl placement) []projectHost {
	return []projectHost{{"host0-first", 0, false}, {"host0-last", 0, true}, {"hostN-last", len(pl.Nodes) - 1, true},
		{"host-out-of-range", len(pl.Nodes), false}}
}

// TestQuantizeSplitMatchesGo runs QuantizeSplit and the library's
// quantize_split on many weight lists.
func TestQuantizeSplitMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	gos := openGo(t, "quantize-split")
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
		a := gos.says(t, fmt.Sprint(w), liveQuantize(w))
		d.check(fmt.Sprint(w), "quantize_split", a[0], call(t, g, th, "quantize_split", w))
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
