package api

import (
	"testing"
)

// The group list carries task_count, the tasks a run of the group sends (the
// board's "72 tasks").
func TestBenchGroupTaskCount(t *testing.T) {
	e := benchEnvChat(t, tasksChat)
	runTasks(t, e)
	// the stored set's three tasks; plus an inline set of two
	_, b, _ := e.do("GET", "/api/bench/groups", "")
	if g := jsonOf(t, b)["groups"].([]any)[0].(map[string]any); g["task_count"] != float64(3) {
		t.Fatalf("task_count %v: %s", g["task_count"], b)
	}
	for _, c := range [][3]string{
		{"POST", "/api/bench/benchmarks", `{"id":"ti","profile":"alpha","phases":[{"type":"tasks","tasks":{"id":"inl","version":1,"tasks":[{"id":"a","prompt":"TASK-ONE"},{"id":"b","prompt":"TASK-TWO"}]}}]}`},
		{"POST", "/api/bench/benchmarks", `{"id":"lo","profile":"alpha","phases":[{"type":"load"},{"type":"unload"}]}`},
		{"POST", "/api/bench/suites", `{"id":"both","benchmarks":["tb","ti","lo"],"cooldown_s":0}`},
		{"POST", "/api/bench/suites", `{"id":"loads","benchmarks":["lo"],"cooldown_s":0}`},
	} {
		if st, b, _ := e.do(c[0], c[1], c[2]); st != 201 {
			t.Fatalf("%s %s: %d %s", c[0], c[1], st, b)
		}
	}
	_, b, _ = e.do("GET", "/api/bench/groups", "")
	for _, g := range jsonOf(t, b)["groups"].([]any) {
		g := g.(map[string]any)
		switch g["id"] {
		case "both":
			if g["task_count"] != float64(5) {
				t.Fatalf("both: task_count %v", g["task_count"])
			}
		case "loads":
			if _, has := g["task_count"]; has {
				t.Fatalf("a group without tasks has task_count %v", g["task_count"])
			}
		}
	}
}
