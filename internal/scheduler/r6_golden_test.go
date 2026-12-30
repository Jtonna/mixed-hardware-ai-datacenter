package scheduler

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fitparams"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// runTestScript runs p's script against the core's node facts now.
func runTestScript(h *harness, p *core.Profile) (*script.Plan, error) {
	plan, err := script.Run(context.Background(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost}, script.Limits{})
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

// The byte-identity gate of R6 (probe with helper roles), written on the
// code before the change: for kind llama scenarios through the projection
// pass, and for script profiles that do not use helpers, everything the
// core emits (the event trace, the pass and launch effects, the generic
// starts, the history and the dry plans) must stay exactly as it was.
//
//	go test ./internal/scheduler -run TestR6Golden -update-r6-golden

var updateR6Golden = flag.Bool("update-r6-golden", false, "rewrite testdata/r6_golden.json from the code as it is")

const r6GoldenFile = "testdata/r6_golden.json"

type r6Record struct {
	Name     string            `json:"name"`
	Trace    []string          `json:"trace"`
	Projects []json.RawMessage `json:"projects,omitempty"`
	Launches []json.RawMessage `json:"launches,omitempty"`
	Stops    []string          `json:"stops,omitempty"`
	Generics []json.RawMessage `json:"generics,omitempty"`
	History  []json.RawMessage `json:"history,omitempty"`
	Plans    []json.RawMessage `json:"plans,omitempty"`
}

func r6JSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return b
}

// r6Take is what scenario name left in h, with the dry plans of plans.
func r6Take(t *testing.T, name string, h *harness, plans []json.RawMessage) r6Record {
	t.Helper()
	r := r6Record{Name: name, Trace: h.trace, Plans: plans}
	for _, ef := range h.projects {
		r.Projects = append(r.Projects, r6JSON(t, map[string]any{"job": ef.job, "spec": ef.spec, "argv": ef.argv, "env": ef.env}))
	}
	for _, ef := range h.wlaunches {
		r.Launches = append(r.Launches, r6JSON(t, ef.spec))
	}
	for _, ef := range h.wstops {
		r.Stops = append(r.Stops, fmt.Sprintf("%+v", ef))
	}
	for _, g := range h.generics {
		g.Spec.APIKey, g.MaskKeys = "", nil // random per launch
		r.Generics = append(r.Generics, r6JSON(t, g))
	}
	for _, e := range h.histLog {
		r.History = append(r.History, r6JSON(t, e))
	}
	return r
}

func (h *harness) r6Plan(t *testing.T, profile string) json.RawMessage {
	t.Helper()
	return r6JSON(t, h.c.dryPlan(profile))
}

func r6Scenarios(t *testing.T) []r6Record {
	var out []r6Record

	{ // a pass runs before the first load, then the load uses its figures
		h := loopTight(t)
		plans := []json.RawMessage{h.r6Plan(t, "loop")}
		h.request("loop")
		ef := h.lastProject()
		h.step(evProjected{job: ef.job, res: fitparams.Result{Stdout: h.loopPrint(ef), Took: 900 * time.Millisecond}})
		h.passStopSeen()
		plans = append(plans, h.r6Plan(t, "loop"))
		out = append(out, r6Take(t, "llama pass then load", h, plans))
	}
	{ // a pass whose output cannot be read refuses the load
		h := loopTight(t)
		h.request("loop")
		ef := h.lastProject()
		h.step(evProjected{job: ef.job, res: fitparams.Result{Stdout: "garbage\n"}})
		h.passStopSeen()
		out = append(out, r6Take(t, "llama pass output unreadable", h, []json.RawMessage{h.r6Plan(t, "loop")}))
	}
	{ // a pass whose tool fails
		h := loopTight(t)
		h.request("loop")
		ef := h.lastProject()
		h.step(evProjected{job: ef.job, err: fmt.Errorf("exit status 1")})
		h.passStopSeen()
		out = append(out, r6Take(t, "llama pass tool failed", h, []json.RawMessage{h.r6Plan(t, "loop")}))
	}
	{ // a projection kept already: no pass, the load at once
		h := loopTight(t)
		h.c.putProjection(h.keyedRow("loop", loopFits))
		plans := []json.RawMessage{h.r6Plan(t, "loop")}
		h.request("loop")
		out = append(out, r6Take(t, "llama projected already", h, plans))
	}
	{ // a projection that does not fit refuses
		h := loopTight(t)
		tooBig := loopFits
		tooBig[1].ContextMiB = 2300
		h.c.putProjection(h.keyedRow("loop", tooBig))
		h.request("loop")
		out = append(out, r6Take(t, "llama projection does not fit", h, []json.RawMessage{h.r6Plan(t, "loop")}))
	}
	{ // a script profile without probes: one role on a node
		h, _ := scriptHarness(t)
		p := h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
		w := h.request("s")
		h.healthy("s")
		gr := h.granted(w)
		h.release(gr)
		h.unloadNow("s")
		r := r6Take(t, "script one role", h, nil)
		plan, err := runTestScript(h, p)
		r.Plans = append(r.Plans, r6JSON(t, h.c.scriptDryPlan(p, plan, err, time.Millisecond)))
		out = append(out, r)
	}
	{ // a script profile on the discrete-GPU node, refused for room
		h, _ := scriptHarness(t)
		p := h.scripted("big", scriptOn("d", "chat", 90000, 0, "on_demand"))
		h.request("big")
		r := r6Take(t, "script refused for room", h, nil)
		plan, err := runTestScript(h, p)
		r.Plans = append(r.Plans, r6JSON(t, h.c.scriptDryPlan(p, plan, err, time.Millisecond)))
		out = append(out, r)
	}
	return out
}

func TestR6Golden(t *testing.T) {
	got := r6Scenarios(t)
	if *updateR6Golden {
		b, err := json.MarshalIndent(got, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(r6GoldenFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r6GoldenFile, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d scenarios", len(got))
		return
	}
	b, err := os.ReadFile(r6GoldenFile)
	if err != nil {
		t.Fatalf("%v (run with -update-r6-golden on the code before the change)", err)
	}
	var want []r6Record
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(got) {
		t.Fatalf("%d scenarios, golden has %d", len(got), len(want))
	}
	for i := range want {
		g, _ := json.Marshal(got[i])
		w, _ := json.Marshal(want[i])
		var gn, wn any
		json.Unmarshal(g, &gn)
		json.Unmarshal(w, &wn)
		gb, _ := json.Marshal(gn)
		wb, _ := json.Marshal(wn)
		if string(gb) != string(wb) {
			t.Errorf("%s: differs from the golden\n got: %s\nwant: %s", want[i].Name, gb, wb)
		}
	}
}
