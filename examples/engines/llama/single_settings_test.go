package llama_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
)

// llamaSettings is cl as engine_settings.llama holds
// them (every key of the library's cl; the script
// takes the ones in its CL).
func llamaSettings(cl clSettings) map[string]map[string]any {
	m := map[string]any{}
	for _, e := range clDict(cl) {
		switch v := e.v.(type) {
		case int:
			m[e.k] = int64(v)
		default:
			m[e.k] = v
		}
	}
	return map[string]map[string]any{"llama": m}
}

// The committed single.star (CL at Potluck's defaults) with the settings in
// engine_settings.llama renders what Go renders under those settings, on
// every profile and settings variant: the migrated twin plans as the twin
// whose CL was edited.
func TestSingleReadsEngineSettings(t *testing.T) {
	cases := profileCases(t)
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	gos := openGo(t, "single-engine-settings")
	var d diffs
	started := map[string]int{}
	src := singleScript(t, nil)
	for _, c := range cases {
		pl, an, facts, addrOf := singleFleet()
		where := c.String()
		if err := root.ModelFile(an[0].ID, c.p.Model); err != nil {
			t.Fatal(err)
		}
		want, wantRef := startedOf(gos.says(t, where, liveLaunches(liveOf(t, c), pl, intp(0), true, root, an)[singleNode]...))
		req := script.Request{Profile: "twin", Model: "twin", Options: singleOptions(c.p, 6841), EngineSettings: llamaSettings(c.cl)}
		reqs, err := scriptRequests(src, req, &scriptHost{nodes: facts, eng: llamaEngine(t)}, addrOf)
		if err != nil {
			d.check(where, "script", "a plan", err.Error())
			continue
		}
		got, ref := root.Launch(an[0], reqs[singleNode])
		d.check(where, "refusal", wantRef, ref)
		d.check(where, "argv", want.Args, got.Args)
		d.check(where, "env", want.Env, got.Env)
		if ref == "" && wantRef == "" && len(got.Args) > 0 && slices.Equal(want.Args, got.Args) {
			started[c.input+"/"+c.name]++
		}
	}
	for _, name := range []string{"llama-fixture/twin-single-node", "llama-fixture/extra-managed-dup", "llama-fixture/extra-mixed"} {
		if started[name] != len(variants) {
			t.Errorf("%s started alike under %d of %d settings variants", name, started[name], len(variants))
		}
	}
	d.report(t, 288)
}

// Without the ready_timeout_s option the twin's timeout is the Go path's
// for its placement (LoadTimeoutFor over RemoteShares, rounded up to a
// second), from the node's link_mbs and the model's size; the option, when
// given, wins. Go has no upper bound: a slow link past a day (0.09 MB/s
// gives 95564 s for the 4096 MiB file) is the same value on both sides.
func TestSingleTimeoutFromLink(t *testing.T) {
	p := twinProfile(t)
	gos := openGo(t, "single-timeout")
	var d diffs
	for _, link := range []float64{0, 0.09, 0.5, 11, 117.5, 1250} {
		pl, _, facts, _ := singleFleet()
		facts[0].LinkMBs = link
		opts := singleOptions(p, 6841)
		delete(opts, "ready_timeout_s")
		got, err := runSingle(t, singleScript(t, nil), opts, facts)
		if err != nil {
			t.Fatalf("link %v: %v", link, err)
		}
		where := "link " + strconv.FormatFloat(link, 'f', -1, 64)
		// scriptHost: every file is 4096 MiB
		a := gos.says(t, where, liveTimeouts(liveOf(t, twinCase(t)), pl, map[string]float64{singleNode: link}, 4096<<20)...)
		d.check(where, "ready_timeout_s", a[2], got.ReadyTimeoutS)
		opts["ready_timeout_s"] = "435"
		if got, _ := runSingle(t, singleScript(t, nil), opts, facts); got.ReadyTimeoutS != 435 {
			t.Errorf("link %v: the option gave %d, want 435", link, got.ReadyTimeoutS)
		}
	}
	d.report(t, 6)
}

// A setting of the wrong type is refused, naming the key; keys the script
// does not know are left for other scripts.
func TestSingleEngineSettingsTypes(t *testing.T) {
	p := twinProfile(t)
	_, _, facts, _ := singleFleet()
	run := func(kv map[string]any) error {
		_, err := script.Run(t.Context(), singleScript(t, nil), script.Request{Profile: "twin", Model: "twin", Options: singleOptions(p, 6841),
			EngineSettings: map[string]map[string]any{"llama": kv}}, &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
		return err
	}
	if err := run(map[string]any{"ctx_checkpoints": "32"}); err == nil || !strings.Contains(err.Error(), "engine_settings llama ctx_checkpoints") {
		t.Fatalf("a string for an int: %v", err)
	}
	if err := run(map[string]any{"host_no_mmap": int64(1)}); err == nil || !strings.Contains(err.Error(), "engine_settings llama host_no_mmap") {
		t.Fatalf("an int for a bool: %v", err)
	}
	if err := run(map[string]any{"some_other_scripts_key": 0.5}); err != nil {
		t.Fatalf("an unknown key refused: %v", err)
	}
	if err := run(map[string]any{"node_host_cache_ram_mib": int64(-1)}); err == nil || !strings.Contains(err.Error(), "engine_settings llama node_host_cache_ram_mib: must not be negative") {
		t.Fatalf("a negative cache size: %v", err)
	}
	if err := run(map[string]any{"ctx_checkpoints": int64(-5)}); err == nil || !strings.Contains(err.Error(), "engine_settings llama ctx_checkpoints: must not be negative") {
		t.Fatalf("a negative checkpoint count: %v", err)
	}
}

// Key by key, the library refuses a value of engine_settings.llama exactly
// when the Go settings refused the same value under defaults:. Every key of single.star's CL is tried with values on
// both sides of each rule (pre-review finding 2: the sign check was lost).
func TestSingleEngineSettingsRefuseAsGo(t *testing.T) {
	p := twinProfile(t)
	_, _, facts, _ := singleFleet()
	src := singleScript(t, nil)
	ints := []int64{-1 << 31, -5, -1, 0, 1, 2, 32, 2048, 1 << 20}
	gos := openGo(t, "settings-refused")
	keys, n, refused := 0, 0, 0
	for _, e := range clDict(clSettings{}).with("device_overhead_mib", 128).with("host_overhead_mib", 1024) {
		if !strings.Contains(src, "\n    \""+e.k+"\": ") {
			continue // clDict has keys single.star's CL does not take
		}
		keys++
		var values []any
		switch e.v.(type) {
		case int:
			for _, v := range ints {
				values = append(values, v)
			}
		case bool:
			values = []any{true, false}
		default:
			t.Fatalf("%s: a %T in CL; add its values here", e.k, e.v)
		}
		for _, v := range values {
			goRefused := gos.says(t, e.k+" = "+fmtValue(v), liveRefuses(t, e.k, fmtValue(v)))[0].(bool)
			_, err := script.Run(t.Context(), src, script.Request{Profile: "twin", Model: "twin", Options: singleOptions(p, 6841),
				EngineSettings: map[string]map[string]any{"llama": {e.k: v}}}, &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
			libRefused := err != nil && strings.Contains(err.Error(), "engine_settings llama "+e.k+":")
			if err != nil && !libRefused {
				t.Fatalf("%s = %v: the script fails for another reason: %v", e.k, v, err)
			}
			if goRefused != libRefused {
				t.Errorf("%s = %v: Go refuses %v, the library refuses %v (%v)", e.k, v, goRefused, libRefused, err)
			}
			n++
			if goRefused {
				refused++
			}
		}
	}
	if keys != 12 || refused < 8*3+2+1 {
		t.Fatalf("%d keys, %d values tried, %d refused: want the 12 keys of CL, the 3 negative values of each of its 8 ints, fill_reserve_kib_per_token's 2 above 1024 and host_overhead_mib's 1 above 16384 refused", keys, n, refused)
	}
}

func fmtValue(v any) string {
	switch v := v.(type) {
	case int64:
		return strconv.FormatInt(v, 10)
	case bool:
		return strconv.FormatBool(v)
	}
	panic(v)
}
