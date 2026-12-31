package e2e

import (
	"bufio"
	"encoding/json"
	"os"
	"runtime"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// loggedLaunch is a line of potluck-fake-agents' --launch-log.
type loggedLaunch struct {
	Node    string                   `json:"node"`
	Request agentproto.LaunchRequest `json:"request"`
}

func readLaunchLog(t *testing.T, path string) []loggedLaunch {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []loggedLaunch
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var l loggedLaunch
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("launch log: %v: %s", err, sc.Text())
		}
		out = append(out, l)
	}
	return out
}

func nodeStatus(c *cluster, id string) map[string]any {
	c.t.Helper()
	view, _ := c.jsonGet("/api/status")["view"].(map[string]any)
	nodes, _ := view["nodes"].([]any)
	for _, n := range nodes {
		if m, _ := n.(map[string]any); m != nil && m["id"] == id {
			return m
		}
	}
	return map[string]any{}
}

func mustJSON(v any) string { b, _ := json.MarshalIndent(v, "", "  "); return string(b) }
