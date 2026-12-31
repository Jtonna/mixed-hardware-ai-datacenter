package llama_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"go.starlark.net/starlark"
)

// Part 3's policy functions on their own. What the scheduler reserves
// after a sequence of events is compared with Go end to end in
// internal/scheduler r5_policy_diff_test.go.

// logged_by_node against per-node sums of the Go reader's figures, rounded
// up, over every fixture log: on one node
// every device is the host node's; split over two, the RPC devices are
// the worker's by their endpoint.
func TestLoggedByNodeMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	gos := openGo(t, "logged-by-node")
	var d diffs
	logs := fixtureLogs(t)
	logs["mtp rounds"] = mtpRounds
	for k, v := range roundCases {
		logs[k] = v
	}
	r := rand.New(rand.NewPCG(7, 2026))
	for i := 0; i < 40; i++ {
		logs[fmt.Sprintf("generated-%03d", i)] = generatedLog(r, 10+r.IntN(70))
	}
	pats := libFilter(t, g)
	for logName, all := range logs {
		// every prefix of the log: the figures as they grow through a load
		for k := 0; k <= len(all); k++ {
			lines := all[:k]
			name := fmt.Sprintf("%s[:%d]", logName, k)
			snap := gos.says(t, name, liveSnapshot(lines)...) // the devices, then the host memory
			red := callStar(t, g, th, "load_log_reduce", filtered(pats, lines))
			// one node, the host: every device without an endpoint is its own
			// (a worker's, named by its endpoint, is no node of this placement)
			var m, k, c float64
			named := false
			hostParts := map[string][3]float64{}
			for _, dv := range snap[:len(snap)-1] {
				dv := dv.(map[string]any)
				if dv["host"].(bool) {
					continue
				}
				dev, model, kvs, comp := dv["name"].(string), dv["model_mib"].(float64), dv["kv_mib"].(float64), dv["compute_mib"].(float64)
				key := "n1"
				if i := strings.IndexByte(dev, '['); i >= 0 && strings.HasSuffix(dev, "]") {
					key = dev[i+1 : len(dev)-1]
				} else {
					named = true
					m, k, c = m+model, k+kvs, c+comp
				}
				p := hostParts[key]
				hostParts[key] = [3]float64{p[0] + model, p[1] + kvs, p[2] + comp}
			}
			one := []any{map[string]any{"node": "n1", "endpoint": ""}}
			got := callGo(t, g, th, "logged_by_node", red, one, "n1").([]any)
			byNode, all := got[0].(map[string]any), got[1].(bool)
			d.check(name, "all seen (one node)", named, all)
			if named {
				n := byNode["n1"].(map[string]any)
				want := int64(ceil(m)) + int64(ceil(k)) + int64(ceil(c))
				d.check(name, "model", int64(ceil(m)), n["model_mib"])
				d.check(name, "context", int64(ceil(k)), n["context_mib"])
				d.check(name, "compute", int64(ceil(c)), n["compute_mib"])
				d.check(name, "total", want, n["total_mib"])
			}
			// a split: the host n1 and, for each endpoint the log names, a worker
			nodes := []any{map[string]any{"node": "n1", "endpoint": ""}}
			for _, key := range slices.Sorted(maps.Keys(hostParts)) {
				if key != "n1" {
					nodes = append(nodes, map[string]any{"node": "w-" + key, "endpoint": key})
				}
			}
			got = callGo(t, g, th, "logged_by_node", red, nodes, "n1").([]any)
			byNode = got[0].(map[string]any)
			for key, p := range hostParts {
				node := key
				if key != "n1" {
					node = "w-" + key
				}
				n, ok := byNode[node].(map[string]any)
				if !ok {
					d.check(name, "node "+node, "present", "missing")
					continue
				}
				d.check(name+" "+node, "total", int64(ceil(p[0]))+int64(ceil(p[1]))+int64(ceil(p[2])), n["total_mib"])
			}
		}
	}
	d.report(t, 2000)
}

// self_check: Go's tolerance, max(1 % of the figure in force, 32 MiB) on
// every node; any node off marks them all; a log that misses a node is
// not checked.
func TestSelfCheckRule(t *testing.T) {
	g, th := loadLib(t)
	nodes := []any{map[string]any{"node": "a"}, map[string]any{"node": "b"}}
	logged := func(a, b int64) map[string]any {
		return map[string]any{"a": map[string]any{"total_mib": a}, "b": map[string]any{"total_mib": b}}
	}
	var d diffs
	for _, want := range []int64{1000, 3200, 4200, 7000, 12000} {
		tol := max(want/100, 32)
		for _, off := range []int64{0, tol, tol + 1, -tol, -tol - 1} {
			got := callGo(t, g, th, "self_check", logged(want, want+off), true, map[string]any{"a": want, "b": want}, nodes).([]any)
			marked := got[0] != nil
			d.check(fmt.Sprintf("in force %d, b off by %d", want, off), "marked", off > tol || -off > tol, marked)
			if marked {
				d.check(fmt.Sprintf("in force %d", want), "new figures", map[string]any{"a": want, "b": want + off}, got[0])
				d.check(fmt.Sprintf("in force %d", want), "one warning", 1, len(got[1].([]any)))
			}
		}
	}
	got := callGo(t, g, th, "self_check", logged(1, 99999), false, map[string]any{"a": 5000, "b": 5000}, nodes).([]any)
	d.check("a node not seen", "marked", nil, got[0])
	d.report(t, 26)
}

// learned_need on one node: the logged buffers in place of the projected
// once the self-check is marked, a cycle peak above that with peaks in
// use, kills nothing; and any row that is not the library's, or not of its
// shape, is nothing (review M3: a strange row never fails the plan).
func TestLearnedNeedPolicy(t *testing.T) {
	g, th := loadLib(t)
	args := map[string]any{"placement": map[string]any{"host": "n1", "nodes": []any{map[string]any{"node": "n1", "endpoint": "", "buffers_mib": int64(7000)}}}}
	marked := func(f int64) map[string]any {
		return map[string]any{"v": int64(1), "self_check": map[string]any{"marked": true, "in_force_mib": map[string]any{"n1": f}}}
	}
	for _, c := range []struct {
		name  string
		m     any
		peaks bool
		want  int64
	}{
		{"nothing measured", map[string]any{}, true, 7812},
		{"log above the projection", map[string]any{"reduced": marked(7400)}, false, 8212},
		{"log below the projection", map[string]any{"reduced": marked(6800)}, false, 7612},
		{"not marked", map[string]any{"reduced": map[string]any{"v": int64(1), "self_check": map[string]any{"marked": false, "in_force_mib": map[string]any{"n1": int64(9000)}}}}, false, 7812},
		{"peak above, peaks in use", map[string]any{"cycle_peak_mib": int64(9000)}, true, 9000},
		{"peak above, peaks not in use", map[string]any{"cycle_peak_mib": int64(9000)}, false, 7812},
		{"peak below", map[string]any{"cycle_peak_mib": int64(7000)}, true, 7812},
		{"peak_mib alone is not the scheduler's peak", map[string]any{"peak_mib": int64(9900)}, true, 7812},
		{"kills raise nothing", map[string]any{"kills": []any{map[string]any{"device_mib": int64(7812)}, map[string]any{"device_mib": int64(8593)}}}, true, 7812},
		{"marked and a peak", map[string]any{"reduced": marked(7400), "cycle_peak_mib": int64(8300)}, true, 8300},
		// review M3: none of these fails the plan
		{"another version", map[string]any{"reduced": map[string]any{"v": int64(2), "self_check": map[string]any{"marked": true, "in_force_mib": map[string]any{"n1": int64(9000)}}}}, false, 7812},
		{"an old row without v", map[string]any{"reduced": map[string]any{"devices": []any{map[string]any{"name": "CUDA0", "model_mib": 9000.0}}}}, false, 7812},
		{"devices not a list", map[string]any{"reduced": map[string]any{"v": int64(1), "devices": "x", "self_check": "x"}}, false, 7812},
		{"a figure as a string", map[string]any{"reduced": marked(0), "cycle_peak_mib": "9000"}, true, 7812},
		{"in force not a dict", map[string]any{"reduced": map[string]any{"v": int64(1), "self_check": map[string]any{"marked": true, "in_force_mib": []any{int64(1)}}}}, false, 7812},
		{"a kill without device_mib", map[string]any{"kills": []any{map[string]any{"reason": "oom_kill"}, "x"}}, true, 7812},
		{"kills not a list", map[string]any{"kills": "x"}, true, 7812},
		{"not a dict at all", "x", true, 7812},
	} {
		if got := callGo(t, g, th, "learned_need", int64(7812), c.m, args, c.peaks); got != c.want {
			t.Errorf("%s: learned_need = %v, want %d", c.name, got, c.want)
		}
	}
	// without a placement in args there is no self-check to follow
	if got := callGo(t, g, th, "learned_need", int64(7812), map[string]any{"reduced": marked(7400)}, map[string]any{}, false); got != int64(7812) {
		t.Errorf("no placement: %v", got)
	}
}

// load_log_on_ready keeps the figures in force across loads as a marked
// projection does, warns only when a load disagrees with them (review M4b:
// not on every load), and fails, keeping the last result, on a log that
// names no device or was cut (review S1). A stored result of another
// format is warned about and replaced.
func TestOnReadySelfCheckAcrossLoads(t *testing.T) {
	g, th := loadLib(t)
	args := map[string]any{"placement": map[string]any{"host": "n1", "nodes": []any{map[string]any{"node": "n1", "endpoint": "", "buffers_mib": int64(7000)}}}}
	log := func(model int) []any {
		return []any{fmt.Sprintf("load_tensors:      Vulkan0 model buffer size =  %d.00 MiB", model)}
	}
	prior := map[string]any{"reduced": map[string]any{}, "reduced_end": map[string]any{}}
	type step struct {
		model   int
		marked  bool
		inForce int64
		warns   int
	}
	for i, s := range []step{
		{7000, false, 7000, 0}, // agrees with the projection: no warning
		{7010, false, 7000, 0},
		{7400, true, 7400, 1}, // disagrees: marked
		{7400, true, 7400, 0}, // agrees with the logged figure: no warning
		{7020, true, 7020, 1}, // disagrees with the figure in force (7400)
		{7030, true, 7020, 0},
	} {
		info := map[string]any{"lines_dropped": int64(0), "args": args, "prior": prior}
		got := callGo(t, g, th, "load_log_on_ready", log(s.model), nil, info).(map[string]any)
		sc := got["self_check"].(map[string]any)
		ws, _ := got["warnings"].([]any)
		if sc["marked"] != s.marked || sc["in_force_mib"].(map[string]any)["n1"] != s.inForce || len(ws) != s.warns {
			t.Fatalf("load %d (%d MiB): %v, warnings %v", i+1, s.model, sc, ws)
		}
		prior = map[string]any{"reduced": got, "reduced_end": map[string]any{}}
	}
	for _, c := range []struct {
		lines   []any
		dropped int64
		want    string
	}{
		{[]any{"main: server is listening"}, 0, "names no device"},
		{log(7000), 3, "was cut (3 matching lines dropped)"},
	} {
		_, err := callStarErr(g, th, "load_log_on_ready", c.lines, nil, map[string]any{"lines_dropped": c.dropped})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.lines, err, c.want)
		}
	}
	got := callGo(t, g, th, "load_log_on_ready", log(7000), nil, map[string]any{"prior": map[string]any{"reduced": map[string]any{"devices": "old"}}}).(map[string]any)
	if ws, _ := got["warnings"].([]any); len(ws) != 1 || !strings.Contains(ws[0].(string), "not this llama library's") || got["v"] != int64(1) {
		t.Fatalf("%v", got)
	}
}

// callStarErr is callStar returning the error.
func callStarErr(g starlark.StringDict, th *starlark.Thread, name string, args ...any) (starlark.Value, error) {
	sargs := make(starlark.Tuple, len(args))
	for i, a := range args {
		sargs[i] = starOf(a)
	}
	return starlark.Call(th, g[name], sargs, nil)
}
