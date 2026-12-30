package llama_test

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The plans of the example profiles (which use no probe helpers), written
// on the code before R6: every profile x settings case of single.star and
// the split3 example, plan or error, must stay exactly as it was.
//
//	go test ./examples/engines/llama -run TestR6PlansGolden -update-r6-plans-golden

var updateR6Plans = flag.Bool("update-r6-plans-golden", false, "rewrite testdata/r6_plans_golden.json")

const r6PlansFile = "testdata/r6_plans_golden.json"

type r6Plan struct {
	Case  string          `json:"case"`
	Plan  json.RawMessage `json:"plan,omitempty"`
	Error string          `json:"error,omitempty"`
}

func r6PlanOf(t *testing.T, name string, plan script.Plan, err error) r6Plan {
	t.Helper()
	if err != nil {
		return r6Plan{Case: name, Error: err.Error()}
	}
	b, merr := json.Marshal(plan)
	if merr != nil {
		t.Fatal(merr)
	}
	return r6Plan{Case: name, Plan: b}
}

func r6Plans(t *testing.T) []r6Plan {
	var out []r6Plan
	cases, _ := profileCases(t)
	for _, c := range cases {
		_, _, facts, _ := singleFleet()
		plan, err := runSingle(t, singleScript(t, c.cfg), singleOptions(c.p, 6841), facts)
		out = append(out, r6PlanOf(t, "single/"+c.String(), plan, err))
	}
	src, err := os.ReadFile("profiles/split3.star")
	if err != nil {
		t.Fatal(err)
	}
	pl := core.Placement{Nodes: []core.PlacedNode{{ID: "n1", BudgetMiB: 12000}, {ID: "n2", BudgetMiB: 12000}, {ID: "n3", BudgetMiB: 6000}}}
	_, facts := fleetOf(pl, true)
	plan, err := script.Run(context.Background(), string(src), script.Request{Profile: "split3", Model: "split3"},
		&scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
	return append(out, r6PlanOf(t, "split3", plan, err))
}

func TestR6PlansGolden(t *testing.T) {
	got := r6Plans(t)
	if *updateR6Plans {
		b, err := json.MarshalIndent(got, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r6PlansFile, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d plans", len(got))
		return
	}
	b, err := os.ReadFile(r6PlansFile)
	if err != nil {
		t.Fatalf("%v (run with -update-r6-plans-golden on the code before the change)", err)
	}
	var want []r6Plan
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(got) {
		t.Fatalf("%d plans, golden has %d", len(got), len(want))
	}
	if least := 117; len(got) < least {
		t.Fatalf("%d plans, want at least %d: the input shrank", len(got), least)
	}
	for i := range want {
		g, _ := json.Marshal(got[i])
		w, _ := json.Marshal(want[i])
		if string(g) != string(w) {
			t.Errorf("%s: differs from the golden\n got: %s\nwant: %s", want[i].Case, g, w)
		}
	}
}
