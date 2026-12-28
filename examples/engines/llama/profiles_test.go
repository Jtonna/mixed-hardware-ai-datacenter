package llama_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The example profile script runs and returns a host and two workers whose
// host argv names both workers and splits the model over three devices.
func TestExampleProfileSplit3(t *testing.T) {
	src, err := os.ReadFile("profiles/split3.star")
	if err != nil {
		t.Fatal(err)
	}
	pl := core.Placement{Nodes: []core.PlacedNode{{ID: "n1", BudgetMiB: 12000}, {ID: "n2", BudgetMiB: 12000}, {ID: "n3", BudgetMiB: 6000}}}
	_, facts := fleetOf(pl, true)
	h := &scriptHost{nodes: facts, eng: llamaEngine(t)}
	got, err := script.Run(context.Background(), string(src), script.Request{Profile: "split3", Model: "split3"}, h, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Roles) != 3 {
		t.Fatalf("roles %+v", got.Roles)
	}
	host := strings.Join(got.Roles[0].Args, " ")
	for _, want := range []string{"--rpc {addr:w1},{addr:w2}", "--tensor-split", "-m {file:example.gguf}"} {
		if !strings.Contains(host, want) {
			t.Errorf("host args %q lack %q", host, want)
		}
	}
	for _, w := range got.Roles[1:] {
		if w.Program != "rpc-server" {
			t.Errorf("worker %s runs %s", w.Name, w.Program)
		}
	}
}
