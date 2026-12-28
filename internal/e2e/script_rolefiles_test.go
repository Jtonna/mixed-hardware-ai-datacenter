package e2e

import (
	"fmt"
	"strings"
	"testing"
)

// Per-role files and ready timeouts end to end: the real llm-scheduler and
// potluck-fake-agents --run-programs on three nodes.

// roleScript: w1 on ps5-b and w2 on ps5-c do not serve; host on ps5-a
// serves and names the model file (in env, so the toy program ignores it).
// w1Args are added to w1's args, w1Kw to its role() call; readyS is the
// plan's ready_timeout_s.
func roleScript(w1Args, w1Kw string, readyS int) string {
	return fmt.Sprintf(`
    script: |
      def plan(req, fleet):
          e = engine("toy")
          m = files.path("w.gguf")
          w1 = role(fleet.node("ps5-b"), e, program = %[1]q, name = "w1",
                    args = ["--listen", BIND, "--port", PORT%[2]s]%[3]s)
          w2 = role(fleet.node("ps5-c"), e, program = %[1]q, name = "w2", files = [],
                    args = ["--listen", BIND, "--port", PORT])
          h = role(fleet.node("ps5-a"), e, program = %[1]q, name = "host", serves = True,
                   args = ["--listen", BIND, "--port", PORT, "--peers", addr("w1") + "," + addr("w2")],
                   env = {"MODEL": m})
          return plan([w1, w2, h], api = "chat", ready_timeout_s = %[4]d)
`, toyProgram(), w1Args, w1Kw, readyS)
}

// holderProfile is a llama profile that is never loaded: its model line
// makes the cluster write w.gguf into the catalog.
const holderProfile = "  holder:\n    model: w.gguf\n    ctx: 2048\n"

// A worker node whose model source is push takes a role with files = []
// and refuses one that gets the plan's files (the default).
func TestScriptRoleFiles_PushNodeTakesARoleWithoutFiles(t *testing.T) {
	push := node("02:00:00:00:00:02", "ps5-b", 14000)
	push["model_source"] = "push"
	c := startSplitClusterOf(t, holderProfile+
		"  no-files:\n    kind: script\n"+roleScript("", ", files = []", 30)+
		"  default-files:\n    kind: script\n"+roleScript("", "", 30), nil,
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000), push, node("02:00:00:00:00:03", "ps5-c", 14000)})

	status, body := c.post("/api/plan", `{"model":"no-files"}`)
	if status != 200 || !strings.Contains(body, `"files":[]`) || !strings.Contains(body, `"files":["w.gguf"]`) {
		t.Fatalf("plan check: %d %s", status, body)
	}
	status, body = c.chat("no-files", false)
	if status != 200 || !strings.Contains(chatContent(t, body), "=ok") {
		t.Fatalf("chat with files = [] on the push node: %d %s", status, body)
	}
	if status, body := c.post("/api/unload", `{"model":"no-files"}`); status != 200 {
		t.Fatalf("unload: %d %s", status, body)
	}
	c.waitFor("no-files gone", 15e9, func() bool { return len(c.running()) == 0 })

	status, body = c.chat("default-files", false)
	if status == 200 || !strings.Contains(body, "no model sources") {
		t.Fatalf("chat with the plan's files on the push node: %d %s, want the agent's refusal", status, body)
	}
}

// A helper ready after the plan's ready_timeout_s but within its own is
// waited for; without its own timeout the same helper fails the load.
func TestScriptRoleTimeout_SlowHelperWithItsOwnTimeout(t *testing.T) {
	slow := `, "--start-delay", "3s"`
	c := startSplitCluster(t, holderProfile+
		"  own-timeout:\n    kind: script\n"+roleScript(slow, ", ready_timeout_s = 30", 1)+
		"  plan-timeout:\n    kind: script\n"+roleScript(slow, "", 1), nil)

	status, body := c.chat("own-timeout", false)
	if status != 200 || !strings.Contains(chatContent(t, body), "=ok") {
		t.Fatalf("chat with the helper's own timeout: %d %s", status, body)
	}
	if status, body := c.post("/api/unload", `{"model":"own-timeout"}`); status != 200 {
		t.Fatalf("unload: %d %s", status, body)
	}
	c.waitFor("own-timeout gone", 15e9, func() bool { return len(c.running()) == 0 })

	status, body = c.chat("plan-timeout", false)
	if status == 200 || !strings.Contains(body, "role w1 on ps5-b was not ready within 1s (the plan's ready_timeout_s)") {
		t.Fatalf("chat with the plan's timeout only: %d %s", status, body)
	}
}
