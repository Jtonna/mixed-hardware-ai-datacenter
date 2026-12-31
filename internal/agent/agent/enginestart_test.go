package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

// newTenvWithStoredSet is an agent, not started yet, whose data folder holds
// the engine set eng/b1 from an earlier agent process. Potluck no longer has
// the set, so a fetch would fail.
func newTenvWithStoredSet(t *testing.T) *tenv {
	t.Helper()
	e := newTenvWith(t, func(o *Options, d *Deps) {
		o.RAMOnly = false
		d.RAMBacked = func(string) (bool, error) { return false, nil }
	})
	prog := []byte("engine program")
	sum := sha256.Sum256(prog)
	mb, _ := json.Marshal(agentproto.EngineManifest{Schema: 1, Engine: "eng", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Platforms: map[string]agentproto.EngineFileSet{"linux-amd64-vulkan": {Files: []agentproto.EngineFile{
			{Path: "bin/serve", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(prog)), Mode: "0755"}}}}})
	const manifest, file = "/api/pool/engines/eng/b1/manifest", "/api/pool/engines/eng/b1/files/linux-amd64-vulkan/bin/serve"
	e.pl.set(func() { e.pl.files[manifest], e.pl.files[file] = mb, prog })
	e.start()
	e.waitReady()
	if _, _, err := e.a.Engines.Acquire(context.Background(), "eng", "b1", 0); err != nil {
		t.Fatal(err)
	}
	e.a.Engines.Release("eng", "b1")
	e.stop()

	e.pl.set(func() { delete(e.pl.files, manifest); delete(e.pl.files, file) })
	a, err := New(e.opt, e.deps)
	if err != nil {
		t.Fatal(err)
	}
	e.a = a
	return e
}

// An agent that starts with engine sets on disk keeps them: they are read
// before the registration names the platform, reported in the heartbeat, and
// the next launch fetches nothing.
func TestAgentStartKeepsStoredEngineSets(t *testing.T) {
	e := newTenvWithStoredSet(t)
	e.start()
	e.waitReady()
	agenttest.Eventually(t, 10*time.Second, "the set in a heartbeat", func() bool { return len(e.pl.lastBeat().EngineSets) == 1 })
	if _, _, err := e.a.Engines.Acquire(context.Background(), "eng", "b1", 0); err != nil {
		t.Fatal("fetched again after the start:", err)
	}
}

// A build that a node holds is not removed from the engine store. That goes
// by the heartbeat, so it names a stored set from the first one on, also
// while the agent has not checked it yet (here its device read finds
// nothing, so it never does): a build removed then and imported again with
// other files under the same name would leave the node with the old ones.
func TestUncheckedEngineSetKeepsItsBuild(t *testing.T) {
	p := compatPool(t, "0.1.0", []byte("AGENT"))
	e := newTenvWithStoredSet(t)
	e.devOut.Store("Available devices:\n")
	base := e.pl.answer
	e.pl.set(func() {
		e.pl.beats = nil
		e.servedBy(p, "0.1.0", base)
	})
	e.start()
	agenttest.Eventually(t, 10*time.Second, "a heartbeat", func() bool { return e.pl.nBeats() > 0 })
	e.pl.mu.Lock()
	first, id := e.pl.beats[0], e.pl.registers[len(e.pl.registers)-1].ID
	e.pl.mu.Unlock()
	if first.ProgramsReady {
		t.Fatal("the node is ready: the set may be checked already")
	}
	body, _ := json.Marshal(first)
	p.Heartbeat(id, body)
	if h := p.EngineSetHolders("eng", "b1"); len(h) != 1 {
		t.Fatalf("the build could be removed: holders %v, first heartbeat lists %+v", h, first.EngineSets)
	}
}
