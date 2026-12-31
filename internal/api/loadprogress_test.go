package api

import (
	"testing"
)

func TestReadyInstanceHasNoLoadFields(t *testing.T) {
	e := newEnv(t, chatOK)
	e.post("/v1/chat/completions", chat("alpha")).Body.Close()
	r := jsonOf(t, body(t, e.get("/running")))["running"].([]any)[0].(map[string]any)
	if _, ok := r["load_progress"]; ok {
		t.Fatalf("ready entry has load_progress: %v", r)
	}
	i0 := jsonOf(t, body(t, e.get("/api/status")))["instances"].([]any)[0].(map[string]any)
	for k := range i0 {
		// load_mode (how the weights travel) belongs to the instance, not to its progress
		if len(k) > 5 && k[:5] == "load_" && k != "load_duration" && k != "load_deadline" && k != "load_mode" {
			t.Errorf("ready instance has %s", k)
		}
	}
}
