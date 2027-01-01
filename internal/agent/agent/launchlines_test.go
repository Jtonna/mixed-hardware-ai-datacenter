package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

// What the agent logs about a launch reaches Potluck under that launch, from
// the step that gets its engine files to its exit, and not as a line of the
// agent: for a set that is fetched, one that is held, and one that cannot be
// had.
func TestLaunchLinesGoUnderTheirLaunch(t *testing.T) {
	port := freePort(t)
	e, sink, _ := newLogsTenv(t, true, func(o *Options, d *Deps) {
		o.EnginePortMin, o.EnginePortMax = port, port
		o.RAMOnly = false // on a disk a set stays after its launch
		d.RAMBacked = func(string) (bool, error) { return false, nil }
	})
	prog, _ := os.ReadFile(agenttest.Install(t, t.TempDir(), "rpc-server")) // a program that listens on --host/--port
	sum := sha256.Sum256(prog)
	mb, _ := json.Marshal(agentproto.EngineManifest{Schema: 1, Engine: "eng", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Platforms: map[string]agentproto.EngineFileSet{"linux-amd64-vulkan": {Files: []agentproto.EngineFile{
			{Path: "bin/serve", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(prog)), Mode: "0755"}}}}})
	e.pl.set(func() {
		e.pl.files["/api/pool/engines/eng/b1/manifest"] = mb
		e.pl.files["/api/pool/engines/eng/b1/files/linux-amd64-vulkan/bin/serve"] = prog
	})
	e.start()
	e.waitReady()

	launch := func(id, build string, want int) {
		t.Helper()
		w := e.do("POST", agentproto.PathLaunch, agentproto.LaunchRequest{LaunchID: id, Role: agentproto.RoleEngine, Release: "0.1.0",
			Label: "engine test", LeaseTTLS: 20, MinMemAvailableMiB: 1000, Generic: &agentproto.GenericSpec{Engine: "eng", Build: build,
				Runtime: agentproto.RuntimeProgram, Program: "bin/serve", Args: []string{"--host", "{bind}", "--port", "{port}"},
				ExpectRAMMiB: 500}}, fromPotluck)
		if w.Code != want {
			t.Fatalf("launch %s: %d %s", id, w.Code, w.Body)
		}
	}
	line := func(id, sub string) {
		t.Helper()
		var l map[string]any
		agenttest.Eventually(t, 10*time.Second, sub+" of "+id, func() bool {
			l = sink.find("launch_id="+id+"&source=launch", sub)
			return l != nil
		})
		if l["unit"] != agentproto.AgentUnitName || !strings.Contains(l["_msg"].(string), "launch_id="+id) {
			t.Fatalf("%v", l)
		}
	}
	for _, c := range []struct{ id, programs string }{{"ln-1", "programs=fetched "}, {"ln-2", "programs=held "}} {
		launch(c.id, "b1", 202)
		line(c.id, "load step step=programs")
		line(c.id, c.programs)
		line(c.id, "launch started")
		if w := e.do("DELETE", "/launch/"+c.id, nil, fromPotluck); w.Code != 200 {
			t.Fatal(w.Code)
		}
		line(c.id, "launch exited")
	}
	launch("ln-3", "b2", 424) // a build Potluck does not have
	line("ln-3", "outcome=failed")

	for _, p := range sink.all() {
		if p.query != "source=agent" {
			continue
		}
		for _, l := range p.lines {
			if m, _ := l["_msg"].(string); strings.Contains(m, " launch_id=") || l["unit"] != nil {
				t.Errorf("a line about a launch came as the agent's: %v", l)
			}
		}
	}
	if sink.find("source=agent", "registered") == nil {
		t.Error("the agent's other lines are still its own")
	}
}
