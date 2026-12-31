package api

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// Worker health of a loaded kind: script profile (design 8.4a): the nodes
// of its helper roles are watched while it is loaded, as the workers of any
// other instance. The node of the serving role is left open here.

// hostProber fails the connect probe for every port of the hosts in down.
type hostProber struct {
	mu   sync.Mutex
	down map[string]bool
}

func (p *hostProber) Connect(_ context.Context, addr string, _ time.Duration) error {
	host, _, _ := strings.Cut(addr, ":")
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down[host] {
		return errors.New("connect: i/o timeout")
	}
	return nil
}

func (p *hostProber) setDown(host string, down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down[host] = down
}

func healthIs(t *testing.T, e *env, id, state, probe string) func() bool {
	return func() bool {
		h := nodeHealth(t, e, id)
		return h != nil && h["state"] == state && h["channels"].(map[string]any)["probe"] == probe
	}
}

// The helper nodes of a loaded script have health "ok", and none once it is
// unloaded.
func TestScriptWorkerHealth_OKWhileLoaded(t *testing.T) {
	e, _, _ := rolesEnv(t)
	loadReady(t, e, "pair")
	for _, id := range []string{"node-1", "node-2"} {
		eventually(t, id+" reported ok while the script is loaded", healthIs(t, e, id, "ok", "unknown")) // the probe is off by default
	}
	if resp := e.post("/api/unload", `{"model":"pair"}`); resp.StatusCode != 200 {
		t.Fatalf("unload: %d %s", resp.StatusCode, body(t, resp))
	}
	for _, id := range []string{"node-1", "node-2"} {
		eventually(t, id+" without health after the unload", func() bool { return nodeHealth(t, e, id) == nil })
	}
}

// With the connect probe on, a helper that stops answering while its node
// still reports is "suspect", in the event (with its address) and in the
// status. The other helper stays "ok", and it is "ok" again when it answers.
func TestScriptWorkerHealth_SilentProbeIsSuspect(t *testing.T) {
	probe := &hostProber{down: map[string]bool{}}
	e, _, _ := rolesEnvWith(t, ", worker_probe_interval: 20ms, worker_silence: 200ms", probe)
	c := openEvents(t, e)
	loadReady(t, e, "pair")
	for _, id := range []string{"node-1", "node-2"} {
		eventually(t, id+" probed and ok", healthIs(t, e, id, "ok", "ok"))
	}
	probe.setDown("192.0.2.1", true) // node-1
	eventually(t, "node-1 suspect", healthIs(t, e, "node-1", "suspect", "silent"))
	if !healthIs(t, e, "node-2", "ok", "ok")() {
		t.Fatalf("node-2 health %v", nodeHealth(t, e, "node-2"))
	}
	for end := time.Now().Add(5 * time.Second); ; {
		if time.Now().After(end) {
			t.Fatal("no workerHealth event")
		}
		raw, ping := c.next(5 * time.Second)
		if ping {
			continue
		}
		msg := jsonOf(t, raw)
		if msg["type"] != "workerHealth" {
			continue
		}
		ev := jsonOf(t, msg["data"].(string))
		h, _ := ev["health"].(map[string]any)
		if addr, _ := ev["addr"].(string); ev["node"] != "node-1" || h["state"] != "suspect" || !strings.HasPrefix(addr, "192.0.2.1:") {
			t.Fatalf("event %v", ev)
		}
		break
	}
	probe.setDown("192.0.2.1", false)
	eventually(t, "node-1 ok again", healthIs(t, e, "node-1", "ok", "ok"))
}
