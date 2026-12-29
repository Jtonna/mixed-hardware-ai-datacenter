package scheduler

import (
	"context"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Tags are labels for people (enginestore.Labels): a profile's engines pin
// that names a tag is not a build name, and the plan is refused as for any
// unknown build, through the scheduler's real path (scriptRequest, the
// store adapter, a real store). An explicit engine(build=<tag>) is refused
// the same way.
func TestEnginePin_ATagIsNotABuild(t *testing.T) {
	st := twoBuildStore(t) // toy a (active), b
	if _, _, err := st.EditLabels(enginestore.Ref{Engine: "toy", Build: "b"}, enginestore.LabelEdit{Add: []string{"stable"}}); err != nil {
		t.Fatal(err)
	}
	if !st.Labels(enginestore.Ref{Engine: "toy", Build: "b"}).HasTag("stable") {
		t.Fatal("the tag was not set")
	}
	nodes := []script.NodeFacts{{ID: "n1", Name: "n1", Platform: "linux-x86_64", FreeDeviceMiB: 8000, FreeRAMMiB: 8000,
		Capabilities: []string{agentproto.CapGenericLaunch}}}
	host := runHost{nodes: nodes, shared: &probeHost{deps: ScriptDeps{Engines: st}}}

	pinned := &core.Profile{Name: "by-tag", Kind: core.KindScript, Script: pinTestScript, Engines: map[string]string{"toy": "stable"}}
	_, err := script.Run(context.Background(), pinned.Script, scriptRequest(pinned), host, script.Limits{})
	if err == nil || !strings.Contains(err.Error(), `no build "stable" of engine "toy"`) {
		t.Fatalf("a pin naming a tag: %v, want the unknown-build refusal", err)
	}
	explicit := `def plan(req, fleet):
    e = engine("toy", build = "stable")
    return plan([role(fleet.nodes(can_run = e)[0], e, program = "serve")], api = "chat")
`
	if _, err := script.Run(context.Background(), explicit, scriptRequest(&core.Profile{Name: "x", Kind: core.KindScript}), host, script.Limits{}); err == nil ||
		!strings.Contains(err.Error(), "stable") {
		t.Fatalf("engine(build = <tag>): %v, want a refusal", err)
	}
	// the store adapter itself: a tag resolves to nothing
	if _, ok := (storeEngines{st: st}).Engine("toy", "stable"); ok {
		t.Fatal("the store adapter resolved a tag")
	}
}
