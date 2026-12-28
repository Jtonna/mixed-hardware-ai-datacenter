package llama_test

import (
	"context"
	"hash/fnv"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The library's measure key (llama.star Part 3) and the twin's use of it
// (profiles/single.star): the key is made of the load's memory-relevant
// settings, never of the profile's name, so a twin and the profile it
// replaces keep their figures through a swap of names.

func TestFNVMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	for _, s := range []string{"", "a", "model=x.gguf\nctx=65536", "näive ünïcode", strings.Repeat("long ", 400)} {
		h := fnv.New64a()
		h.Write([]byte(s))
		if got, want := callStar(t, g, th, "fnv1a64", s).String(), strconv.FormatUint(h.Sum64(), 10); got != want {
			t.Errorf("fnv1a64(%q) = %s, want %s", s, got, want)
		}
	}
}

// measuringHost is the fake fleet with stored rows for measured().
type measuringHost struct {
	*scriptHost
	rows map[string]string // key|node|engine|build -> row
}

func (h *measuringHost) Measured(key, node, engine, build string) []byte {
	if r, ok := h.rows[key+"|"+node+"|"+engine+"|"+build]; ok {
		return []byte(r)
	}
	return nil
}

// twinCL is the part of single.star's CL its measure key reads.
var twinCL = map[string]any{"ctx_checkpoints_device": int64(2), "host_no_mmap": false}

func TestTwinMeasureKey(t *testing.T) {
	g, th := loadLib(t)
	cases, _ := profileCases(t)
	_, _, facts, _ := singleFleet()
	src := singleScript(t, nil)
	keys := map[string]string{} // key -> measure_key_text
	n := 0
	for _, c := range cases {
		if c.variant != "configured" {
			continue
		}
		opts := singleOptions(c.p, 6841)
		var got []string
		for _, name := range []string{"twin-q7", "twin-q7--script", "swapped-name"} {
			pl, err := script.Run(context.Background(), src, script.Request{Profile: name, Model: name, Options: opts},
				&scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
			if err != nil {
				t.Fatalf("%s: %v", c, err)
			}
			if strings.Contains(pl.MeasureKey, name) || !strings.HasPrefix(pl.MeasureKey, "llama/") || len(pl.LogMatch) == 0 {
				t.Fatalf("%s: key %q (profile %s), log_match %v", c, pl.MeasureKey, name, pl.LogMatch)
			}
			got = append(got, pl.MeasureKey)
		}
		if got[0] != got[1] || got[1] != got[2] {
			t.Fatalf("%s: the key follows the profile's name: %v", c, got)
		}
		// the library's own key for the same settings is the twin's
		// (single.star's CL and the test catalog's file size, 4096 MiB)
		prof := profDict(c.p)
		one := map[string]any{"nodes": []any{map[string]any{"id": singleNode}}}
		text := callGo(t, g, th, "measure_key_text", prof, one, twinCL, int64(4096)).(string)
		if lib := callGo(t, g, th, "measure_key", prof, one, twinCL, int64(4096)); lib != got[0] {
			t.Fatalf("%s: library key %v, twin key %s", c, lib, got[0])
		}
		if prev, ok := keys[got[0]]; ok && prev != text {
			t.Fatalf("two settings share key %s:\n%s\n--\n%s", got[0], prev, text)
		}
		keys[got[0]] = text
		n++
	}
	if n < 10 {
		t.Fatalf("only %d profiles", n)
	}
	t.Logf("%d profiles, %d keys", n, len(keys))
	// a setting that changes memory changes the key
	base := map[string]any{"model": "dir/m.gguf", "ctx": int64(4096), "extra_args": []any{}}
	k0 := callGo(t, g, th, "measure_key", base, map[string]any{})
	for name, v := range map[string]any{"ctx": int64(8192), "parallel": int64(2), "kv_quant": "q8_0", "flash_attn": true, "extra_args": []any{"-b", "512"}} {
		m := map[string]any{}
		for k, x := range base {
			m[k] = x
		}
		m[name] = v
		if k := callGo(t, g, th, "measure_key", m, map[string]any{}); k == k0 {
			t.Errorf("%s does not change the key %v", name, k0)
		}
	}
	if k := callGo(t, g, th, "measure_key", base, map[string]any{"nodes": []any{map[string]any{}, map[string]any{}}, "tensor_split": []any{int64(1), int64(2)}}); k == k0 {
		t.Error("the split does not change the key")
	}
	// review S2: the checkpoints on the device, the host's mapping and the
	// model file's size
	for name, c := range map[string][]any{
		"ctx_checkpoints_device": {map[string]any{"ctx_checkpoints_device": int64(3)}, int64(0)},
		"host_no_mmap":           {map[string]any{"host_no_mmap": true}, int64(0)},
		"model file size":        {map[string]any{}, int64(5120)},
	} {
		if k := callGo(t, g, th, "measure_key", base, map[string]any{}, c[0], c[1]); k == k0 {
			t.Errorf("%s does not change the key %v", name, k0)
		}
	}
}

// The twin plans with device_mib as the floor: a measured peak or logged
// total above it raises the need, a kill raises it by a tenth, a lower
// figure leaves it.
func TestTwinLearnedNeed(t *testing.T) {
	p := twinProfile(t)
	_, _, facts, _ := singleFleet()
	plain := singleScript(t, nil)
	reserve := strings.Replace(plain, `"fill_reserve_kib_per_token": 0,`, `"fill_reserve_kib_per_token": 8,`, 1)
	if reserve == plain {
		t.Fatal("no fill_reserve_kib_per_token in CL")
	}
	opts := singleOptions(p, 6000)
	opts["buffers_mib"] = "5000"
	first, err := script.Run(context.Background(), plain, script.Request{Profile: "twin", Options: opts}, &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Roles[0].Needs.DeviceMiB != 6000 || !strings.Contains(first.ReduceArgs, `"buffers_mib":5000`) {
		t.Fatalf("nothing measured: need %d, want the stated 6000; args %s", first.Roles[0].Needs.DeviceMiB, first.ReduceArgs)
	}
	id := first.MeasureKey + "|" + singleNode + "|llama|b1"
	marked := `{"v": 1, "self_check": {"marked": true, "in_force_mib": {"` + facts[0].ID + `": 5400}}}`
	for _, c := range []struct {
		name, src, row string
		want           int64
	}{
		{"peak_mib is not the scheduler's peak", reserve, `{"peak_mib": 7000}`, 6000},
		{"cycle peak, reserve off", plain, `{"cycle_peak_mib": 7000}`, 6000},
		{"cycle peak, reserve on", reserve, `{"cycle_peak_mib": 7000}`, 7000},
		{"logged buffers above the projection", plain, `{"reduced": ` + marked + `}`, 6400},
		{"a kill raises nothing", reserve, `{"kills": [{"reason": "oom_kill", "at": "", "device_mib": 6000, "ram_mib": 0}]}`, 6000},
		{"a row of another shape", reserve, `{"reduced": {"devices": "x"}, "kills": "x", "cycle_peak_mib": "x"}`, 6000},
		{"more than the node has", reserve, `{"cycle_peak_mib": 8000}`, -1}, // refused, never squeezed
	} {
		h := &measuringHost{scriptHost: &scriptHost{nodes: facts, eng: llamaEngine(t)}, rows: map[string]string{id: c.row}}
		pl, err := script.Run(context.Background(), c.src, script.Request{Profile: "twin", Options: opts}, h, script.Limits{})
		if c.want < 0 {
			if err == nil || !strings.Contains(err.Error(), "needs device 8000 MiB") {
				t.Errorf("%s: %v, want a refusal for room", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := pl.Roles[0].Needs.DeviceMiB; got != c.want {
			t.Errorf("%s: need %d, want %d", c.name, got, c.want)
		}
	}
}

// A twin of a host-memory profile reserves what Go reserves: for a
// checkpoint size Go had no rule for when device_mib was copied, the
// largest checkpoint its own loads logged (reduced_end) adds slots x
// ctx-checkpoints x that size, as Go's hostTermOn adds it to the host
// node's share once a load has logged it (the term itself is compared
// with Go in internal/scheduler r5_hostterm_diff_test.go); a known size,
// or host memory not counted, adds nothing.
func TestTwinHostMemory(t *testing.T) {
	_, _, facts, _ := singleFleet()
	counted := strings.Replace(singleScript(t, nil), `"count_host_memory": False,`, `"count_host_memory": True,`, 1)
	if counted == singleScript(t, nil) {
		t.Fatal("no count_host_memory in CL")
	}
	p := core.Profile{Model: "w.gguf", Ctx: 8192, Parallel: 2}
	row := `{"peak_mib": 0, "reduced": {}, "kills": [], "reduced_end": {"v": 1, "host_mem": {"largest_checkpoint_mib": 40.5}}}`
	for _, c := range []struct {
		name, src string
		ck        map[string]string
		row       string
		want      int64
	}{
		{"unknown, counted, logged", counted, map[string]string{"ckpt_family": "windowed", "ckpt_unknown": "true"}, row, 4000 + 2*32*405/10},
		{"unknown, counted, nothing logged yet", counted, map[string]string{"ckpt_family": "windowed", "ckpt_unknown": "true"}, "", 4000},
		{"unknown, not counted", singleScript(t, nil), map[string]string{"ckpt_family": "windowed", "ckpt_unknown": "true"}, row, 4000},
		{"known size, counted", counted, map[string]string{"ckpt_family": "recurrent", "ckpt_cell_mib": "50.25"}, row, 4000},
		{"no checkpoints", counted, nil, row, 4000},
	} {
		opts := singleOptions(p, 4000)
		for k, v := range c.ck {
			opts[k] = v
		}
		base := &scriptHost{nodes: facts, eng: llamaEngine(t)}
		first, err := script.Run(context.Background(), c.src, script.Request{Profile: "twin", Options: opts}, base, script.Limits{})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		rows := map[string]string{}
		if c.row != "" {
			rows[first.MeasureKey+"|"+singleNode+"|llama|b1"] = c.row
		}
		pl, err := script.Run(context.Background(), c.src, script.Request{Profile: "twin", Options: opts}, &measuringHost{scriptHost: base, rows: rows}, script.Limits{})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := pl.Roles[0].Needs.DeviceMiB; got != c.want {
			t.Errorf("%s: need %d, want %d", c.name, got, c.want)
		}
		if !pl.OnEnd || !strings.Contains(pl.ReduceArgs, `"ckpt"`) {
			t.Errorf("%s: on_end %v, reduce_args %s", c.name, pl.OnEnd, pl.ReduceArgs)
		}
	}
	// a bad checkpoint option is refused
	opts := singleOptions(p, 4000)
	opts["ckpt_cell_mib"] = "5x"
	if _, err := script.Run(context.Background(), counted, script.Request{Profile: "twin", Options: opts}, &scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{}); err == nil || !strings.Contains(err.Error(), "ckpt_cell_mib") {
		t.Fatalf("%v", err)
	}
}
