package e2e

import (
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// A command profile runs on the scheduler's own machine and uses nothing of
// the program release the agents get. It loads when no release is served, and
// when the engine on the scheduler's machine is of another build than it.
func TestCommandLoadsWhateverTheAgentReleaseIs(t *testing.T) {
	release := progtree.Write(t, t.TempDir(), progtree.Tree{Release: agentproto.Release,
		Llama: "a01665d30de2885879a64eae999067ef3ef5fd4b",
		Folders: map[string]map[string][]byte{
			"agent":              {"potluck-agent-linux-amd64": []byte("agent")},
			"linux-amd64-vulkan": {"llama-server": []byte("llama-server"), "rpc-server": []byte("rpc-server")},
		}})
	for _, tc := range []struct {
		name   string
		args   []string
		served bool
	}{
		{"no release", nil, false},
		{"a release of another engine build", []string{"--programs-dir", release}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startCluster(t, options{defaults: "  membership: agents\n", profiles: profilesCommand, args: tc.args,
				env: map[string]string{"FAKELLAMA_BUILD": "deadbeef1"}}) // the engine on this machine is of another build
			programs := c.jsonGet("/api/system")["programs"].(map[string]any)
			if programs["served"] != tc.served {
				t.Fatalf("programs %v, want served %v", programs, tc.served)
			}
			for _, k := range []string{"host_build", "host_build_error"} {
				if v, ok := programs[k]; ok {
					t.Errorf("programs still has %s: %v", k, v)
				}
			}
			if code, body, _ := c.do("POST", "/api/plan", `{"model":"big-a"}`); code != 200 || jsonOf(t, body)["action"] != "start" {
				t.Errorf("plan %d %s", code, body)
			}
			if code, body := c.chat("tiny:2k", false); code != 200 {
				t.Fatalf("chat %d %s", code, body)
			}
		})
	}
}
