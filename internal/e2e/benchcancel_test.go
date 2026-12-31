package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/fakeagent"
)

// Cancel from the Benchmarks pages, end to end on the real binary with two
// fake agents (v88): a run cancelled while its model loads on the agents, and
// a run cancelled while its load still waits in the scheduler's queue. After
// either: no instance, no reservation or claim, no queue entry, no worker
// launch left running on any agent, the steps not started skipped, the
// results so far kept, the outcome cancelled with who and why.

// nothingLeft: no instance, no queue entry, no reservation or claim on any
// node, every worker launch stopped.
func nothingLeft(t *testing.T, c *cluster, agents []*fakeagent.Agent, keep string) {
	t.Helper()
	c.waitFor("nothing of the run left", 20*time.Second, func() bool {
		st := c.jsonGet("/api/status")
		for _, in := range st["instances"].([]any) {
			if in.(map[string]any)["profile"] != keep {
				return false
			}
		}
		if q, _ := st["queue"].([]any); len(q) != 0 {
			return false
		}
		for _, nd := range st["view"].(map[string]any)["nodes"].([]any) {
			n := nd.(map[string]any)
			if s, _ := n["claimed_by"].(string); s != "" {
				return false
			}
			if h, _ := n["holder"].(string); h != "" && h != keep {
				return false
			}
			if r, _ := n["reserved_mib"].(float64); r != 0 && keep == "" {
				return false
			}
		}
		if keep == "" {
			for _, a := range agents {
				if s := a.LaunchState().State; s != "" && s != agentproto.StateExited {
					return false
				}
			}
		}
		return true
	})
}

func runDoc(t *testing.T, c *cluster, id string) map[string]any {
	t.Helper()
	var r map[string]any
	c.waitFor("the run finished", 20*time.Second, func() bool {
		r = c.jsonGet("/api/bench/runs/" + id)
		s := r["state"]
		return s == "cancelled" || s == "completed" || s == "failed" || s == "skipped"
	})
	return r
}

// The two cancels on script profiles.

// startBenchPair makes a benchmark of each of the two profiles and a group
// that runs them in that order.
func startBenchPair(t *testing.T, c *cluster, first, second string) {
	t.Helper()
	for _, p := range []string{first, second} {
		mustStatus(t, c, "POST", "/api/bench/benchmarks", `{"id":"b-`+p+`","name":"Check `+p+`","profile":"`+p+`","requests":[{"prompt":"hi","max_tokens":4}]}`, 201)
	}
	mustStatus(t, c, "POST", "/api/bench/groups", `{"id":"g","name":"Two","benchmarks":["b-`+first+`","b-`+second+`"],"cooldown_s":0,"only_when_idle":false}`, 201)
}

func TestBenchCancelWhileAScriptLoads(t *testing.T) {
	// split's first worker listens only after 25 s: the load stays starting
	slow := strings.Replace(splitScript(3000, 3000), `args = ["--listen", BIND, "--port", PORT], needs`, `args = ["--listen", BIND, "--port", PORT, "--start-delay", "25s"], needs`, 1)
	if slow == splitScript(3000, 3000) {
		t.Fatal("script not changed")
	}
	c := startSplitCluster(t, "  quick:\n    kind: script\n"+splitScript(1000, 1000)+"  split:\n    kind: script\n"+slow)
	startBenchPair(t, c.cluster, "quick", "split")
	run := mustStatus(t, c.cluster, "POST", "/api/bench/groups/g/run", `{"comment":"e2e cancel while loading"}`, 202)
	id := run["id"].(string)
	c.waitFor("split loading", 40*time.Second, func() bool {
		for _, in := range c.jsonGet("/api/status")["instances"].([]any) {
			if m := in.(map[string]any); m["profile"] == "split" && m["state"] == "starting" {
				return true
			}
		}
		return false
	})
	off := len(c.agentsOut.String())
	c.waitFor("split's worker launched", 20*time.Second, func() bool {
		return strings.Contains(c.stderr.String(), `msg="worker launches sent" profile=split`)
	})
	mustStatus(t, c.cluster, "POST", "/api/bench/runs/"+id+"/cancel", `{"comment":"wrong zones"}`, 202)
	r := runDoc(t, c.cluster, id)
	if r["state"] != "cancelled" || !strings.HasPrefix(r["error"].(string), "cancelled at step 2 of 2 by ") || !strings.HasSuffix(r["error"].(string), `: "wrong zones"`) {
		t.Fatalf("outcome: %v %q", r["state"], r["error"])
	}
	steps, _ := r["steps"].([]any)
	if len(steps) != 2 {
		t.Fatalf("steps: %v", steps)
	}
	s0, s1 := steps[0].(map[string]any), steps[1].(map[string]any)
	if reqs, _ := s0["requests"].([]any); s0["benchmark_id"] != "b-quick" || len(reqs) == 0 || s1["outcome"] != "cancelled" {
		t.Fatalf("steps: %v / %v", s0, s1)
	}
	nothingLeft(t, c.cluster, nil, "")
	c.waitFor("the half-started launch ended as stopped", 20*time.Second, func() bool {
		ends := c.endedSince(off)
		for _, e := range ends {
			if !strings.HasSuffix(e, ":"+agentproto.ExitStopped) && !strings.HasSuffix(e, ":"+agentproto.ExitForced) {
				t.Fatalf("ends %v", ends)
			}
		}
		return len(ends) > 0
	})
}

func TestBenchCancelWhileAScriptsLoadIsQueued(t *testing.T) {
	c := startScriptCluster(t, "  wide:\n    kind: script\n"+toyScript("node-1", "chat", 9000)+"  split:\n    kind: script\n"+toyScript("node-1", "chat", 9000),
		[]map[string]any{node("02:00:00:00:00:01", "node-1", 14000)})
	startBenchPair(t, c.cluster, "wide", "split")
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.post("/v1/chat/completions", `{"model":"wide","messages":[{"role":"user","content":"hi"}],"fake_delay_ms":10000}`)
	}()
	c.waitFor("wide answering", 20*time.Second, func() bool { return inFlight(c.cluster, "wide") > 0 })
	st, b, _ := c.do("POST", "/api/bench/benchmarks/b-split/run", `{"comment":"x","only_when_idle":false}`)
	if st != 409 || !strings.Contains(b, "evict_set_changed") || !strings.Contains(b, `"wide"`) {
		t.Fatalf("start without the list: %d %s", st, b)
	}
	run := mustStatus(t, c.cluster, "POST", "/api/bench/benchmarks/b-split/run", `{"comment":"x","only_when_idle":false,"evict":["wide"]}`, 202)
	id := run["id"].(string)
	c.waitFor("split queued with its claim", 20*time.Second, func() bool {
		q, _ := c.jsonGet("/api/status")["queue"].([]any)
		return len(q) == 1 && q[0].(map[string]any)["claimed"] == true
	})
	mustStatus(t, c.cluster, "POST", "/api/bench/runs/"+id+"/cancel", `{"comment":"not now"}`, 202)
	r := runDoc(t, c.cluster, id)
	if r["state"] != "cancelled" || !strings.HasSuffix(r["error"].(string), `: "not now"`) {
		t.Fatalf("outcome: %v %q", r["state"], r["error"])
	}
	nothingLeft(t, c.cluster, nil, "wide")
	<-done
	time.Sleep(2 * time.Second) // the withdrawn load does not come back
	if got := c.runningModels(); len(got) != 1 || got[0] != "wide:ready" {
		t.Fatalf("after the cancel: %v", got)
	}
}
