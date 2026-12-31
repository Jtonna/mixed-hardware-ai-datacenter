package scheduler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/logrelay"
)

// An agent's log line that quotes a helper's key, pushed through the log
// relay while the instance runs and shortly after its teardown, is stored
// masked; once the grace period is over the key is no longer in the set.
// The set never shows its keys.
func TestScript_MultiRole_RelayMasksHelperKeys(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", strings.Replace(hostAndWorker(3000, 2000, 500), `env = {"API_KEY": KEY,`, `env = {"API_KEY": KEY, "PEER_KEY": role_key("worker"),`, 1))
	w := h.request("s")
	key := h.lastLaunch().spec.Workers[0].Generic.APIKey
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	h.healthy("s")
	serveKey := h.lastGeneric().Spec.APIKey
	h.release(h.granted(w))

	var mu sync.Mutex
	var bodies []string
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
	}))
	defer store.Close()
	masker := func() func(string) string { // as Scheduler.LaunchKeyMasker, on the harness clock
		ps := h.c.keys.pairs(h.clk.Now())
		if ps == nil {
			return nil
		}
		return func(t string) string { return maskPairs(t, ps) }
	}
	relay, err := logrelay.New(logrelay.Options{StoreURL: store.URL, Config: config.DefaultLogs,
		Node:   func(id string) (logrelay.Node, bool) { return logrelay.Node{StartID: "s1", Name: id}, id == "a" },
		Launch: func(string, string) (string, bool) { return "", false }, Mask: masker})
	if err != nil {
		t.Fatal(err)
	}
	line := `{"_msg":"launch start failed","err":"systemd-run --setenv=PEER_KEY=` + key + ` --setenv=API_KEY=` + serveKey + `"}` + "\n"
	push := func(what string) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/pool/nodes/a/logs?source=launch&launch_id=ln-1", strings.NewReader(line))
		req.Header.Set(agentproto.HeaderAgentStartID, "s1")
		rec := httptest.NewRecorder()
		relay.ServeNode(rec, req, "a")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", what, rec.Code, rec.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		return bodies[len(bodies)-1]
	}
	masked := `{"_msg":"launch start failed","err":"systemd-run --setenv=PEER_KEY={key:worker} --setenv=API_KEY={key:host}"}` + "\n"
	if got := push("while it runs"); got != masked {
		t.Fatalf("while it runs: %q", got)
	}
	h.unloadNow("s")
	h.settleAll()
	h.noInst("s")
	h.clk.Advance(keyMaskGrace - time.Minute)
	if got := push("after teardown"); got != masked {
		t.Fatalf("after teardown: %q", got)
	}
	h.clk.Advance(2 * time.Minute)
	if h.c.keys.pairs(h.clk.Now()) != nil {
		t.Fatal("keys kept past the grace period")
	}
	if got := push("after the grace period"); got != line {
		t.Fatalf("after the grace period the line is passed as it is: %q", got)
	}
}

// The set of ended instances is bounded: the oldest goes first.
func TestKeySetBounded(t *testing.T) {
	s := newKeySet()
	now := time.Unix(1e9, 0)
	for i := range keyMaskRetired + 10 {
		s.put(uint64(i), "r", strings.Repeat("k", 8)+string(rune('a'+i%26))+strings.Repeat("x", i%7))
		s.retire(uint64(i), now)
	}
	if len(s.retired) != keyMaskRetired || len(s.live) != 0 {
		t.Fatalf("retired %d live %d", len(s.retired), len(s.live))
	}
	s.put(1, "r", "short")
	if ps := s.pairs(now); len(ps) != keyMaskRetired {
		t.Fatalf("pairs %d (a key under 8 characters is never masked)", len(ps))
	}
}
