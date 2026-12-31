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

// An agent that starts with engine sets on disk keeps them: they are read
// before the registration names the platform, reported in a heartbeat once
// checked, and the next launch fetches nothing.
func TestAgentStartKeepsStoredEngineSets(t *testing.T) {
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
	if _, err := e.a.Engines.Acquire(context.Background(), "eng", "b1", 0); err != nil {
		t.Fatal(err)
	}
	e.a.Engines.Release("eng", "b1")
	e.stop()

	// The new agent process; Potluck no longer has the set, so a fetch fails.
	e.pl.set(func() { delete(e.pl.files, manifest); delete(e.pl.files, file) })
	a, err := New(e.opt, e.deps)
	if err != nil {
		t.Fatal(err)
	}
	e.a = a
	e.start()
	e.waitReady()
	agenttest.Eventually(t, 10*time.Second, "the set in a heartbeat", func() bool { return len(e.pl.lastBeat().EngineSets) == 1 && len(a.Engines.Sets()) == 1 })
	if _, err := a.Engines.Acquire(context.Background(), "eng", "b1", 0); err != nil {
		t.Fatal("fetched again after the start:", err)
	}
}
