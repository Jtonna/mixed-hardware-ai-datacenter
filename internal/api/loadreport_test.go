package api

import (
	"encoding/json"
	"testing"
)

// The structured load report on /running and /api/status, recent_loads, and
// the loadStarted / loadFinished events.

func pretty(v any) string { b, _ := json.MarshalIndent(v, "", "  "); return string(b) }

func TestRecentLoadsOnRunningAndStatus(t *testing.T) {
	e := newEnv(t, chatOK)
	run := jsonOf(t, body(t, e.get("/running")))
	if rl, ok := run["recent_loads"].([]any); !ok || len(rl) != 0 {
		t.Fatalf("recent_loads on an idle scheduler = %v", run["recent_loads"])
	}
	e.post("/v1/chat/completions", chat("alpha")).Body.Close()
	var rl []any
	eventually(t, "the ready outcome", func() bool {
		run = jsonOf(t, body(t, e.get("/running")))
		rl, _ = run["recent_loads"].([]any)
		return len(rl) == 1
	})
	o := rl[0].(map[string]any)
	if o["model"] != "alpha" || o["outcome"] != "ready" || o["reason"] != "" || o["session_id"] == "" {
		t.Fatalf("outcome %v", o)
	}
	for _, k := range []string{"finished_at", "load_s"} {
		if _, ok := o[k].(float64); !ok {
			t.Errorf("%s = %v", k, o[k])
		}
	}
	if w, ok := o["workers"].([]any); !ok || len(w) != 0 { // clients read it as a list
		t.Errorf("workers = %v, want []", o["workers"])
	}
	// The running entry itself is unchanged.
	r := run["running"].([]any)[0].(map[string]any)
	if _, ok := r["load"]; ok {
		t.Errorf("a ready entry has a load object: %v", r)
	}
	st := jsonOf(t, body(t, e.get("/api/status")))
	if srl, _ := st["recent_loads"].([]any); len(srl) != 1 || srl[0].(map[string]any)["session_id"] != o["session_id"] {
		t.Fatalf("status recent_loads = %v", st["recent_loads"])
	}
	t.Logf("recent_loads entry:\n%s", pretty(o))
}

// runningOnly is GET /running reduced to its `running` key (recent_loads is
// a sibling that changes as loads finish), as compact JSON.
func runningOnly(t *testing.T, e *env) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body(t, e.get("/running"))), &m); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]json.RawMessage{"running": m["running"]})
	return string(b)
}
