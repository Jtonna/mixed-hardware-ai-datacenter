package main

import (
	"fmt"
	"strings"
	"testing"
)

// Review M2 (second round): make writes single.star's buffers as the
// figures in force (the logged ones once Go's self-check of the projection
// failed, so nothing is lowered twice) and the model's checkpoint options
// whatever count_host_memory says now (the twin reads that setting when it
// plans).
func TestMakeWritesTheFiguresInForce(t *testing.T) {
	projected := map[string]any{"projected_model_mib": 5000, "projected_context_mib": 700, "projected_compute_mib": 300}
	with := func(row map[string]any, extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range row {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	for _, c := range []struct {
		name      string
		row       map[string]any
		selfCheck string         // the plan's memory.projection.self_check
		hostMem   map[string]any // the plan's host_memory
		want      map[string]any // the options expected (absent: nil)
		note      string
	}{
		{"projected", projected, "", nil,
			map[string]any{"buffers_mib": 6000.0, "buffers_device_mib": 6000.0}, ""},
		{"the self-check failed: the logged figures, device the same", projected, "failed", nil,
			map[string]any{"buffers_mib": 6000.0, "buffers_device_mib": 6000.0}, ""},
		{"JSON form: self less output", with(projected, map[string]any{"projected_self_mib": 6100, "projected_output_mib": 40}), "", nil,
			map[string]any{"buffers_mib": 6000.0, "buffers_device_mib": 6060.0}, ""},
		{"JSON form, marked: the logged buffers", with(projected, map[string]any{"projected_output_mib": 40}), "failed", nil,
			map[string]any{"buffers_mib": 6000.0, "buffers_device_mib": 6000.0}, ""},
		{"not projected: no buffers, said", map[string]any{}, "", nil,
			map[string]any{"buffers_mib": nil, "buffers_device_mib": nil}, "buffers_mib not written"},
		{"checkpoints, count_host_memory off", projected, "", map[string]any{"family": "recurrent", "cell_mib": 50.25, "counted": false},
			map[string]any{"ckpt_family": "recurrent", "ckpt_cell_mib": "50.25", "ckpt_unknown": false}, ""},
		{"checkpoint size unknown", projected, "", map[string]any{"family": "windowed", "cell_mib": 0, "size_unknown": true},
			map[string]any{"ckpt_family": "windowed", "ckpt_cell_mib": "0", "ckpt_unknown": true}, ""},
		{"a size read from a log this run stays unknown", projected, "", map[string]any{"family": "windowed", "cell_mib": 12.5, "from_log": true},
			map[string]any{"ckpt_family": "windowed", "ckpt_cell_mib": "0", "ckpt_unknown": true}, ""},
		{"no checkpoints", projected, "", map[string]any{"family": ""},
			map[string]any{"ckpt_family": nil}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			row := obj(list(obj(f.plans["alpha"]["memory"])["nodes"])[0])
			for k, v := range c.row {
				row[k] = v
			}
			if c.selfCheck != "" {
				obj(f.plans["alpha"]["memory"])["projection"] = map[string]any{"state": "used", "self_check": c.selfCheck, "llama_build": "b1"}
			}
			if c.hostMem != nil {
				f.plans["alpha"]["host_memory"] = c.hostMem
			}
			code, out, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1")
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errs)
			}
			res := decode[MakeOut](t, out)
			opts := obj(res.Profiles[0].Body["options"])
			for k, v := range c.want {
				if fmt.Sprint(opts[k]) != fmt.Sprint(v) {
					t.Errorf("option %s = %v, want %v (options %v)", k, opts[k], v, opts)
				}
			}
			if c.note != "" && !strings.Contains(fmt.Sprint(res.Profiles[0].Notes), c.note) {
				t.Errorf("notes %v: no %q", res.Profiles[0].Notes, c.note)
			}
		})
	}
}

// A draft model's buffers are in Go's self-check but not in the rows: make
// refuses rather than copy buffers that are too small.
func TestMakeRefusesADraftModel(t *testing.T) {
	f, url := fleet(t)
	f.profiles["alpha"]["extra_args"] = append(list(f.profiles["alpha"]["extra_args"]), "-md", "draft.gguf")
	code, out, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1")
	if code != 1 || !strings.Contains(out+errs, "a draft model") {
		t.Fatalf("exit %d: %s", code, errs)
	}
}
