package e2e

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// oldForm is a whole stored configuration as a scheduler of the last releases
// wrote it: a membership setting, no local_node, a full fleet section and a
// recovery section that is off. The node name of the scheduler's own machine
// is in the fleet section alone, and no_auto_nodes and a tier depend on it.
func oldForm(membership string) string {
	return `{"settings": {"membership": "` + membership + `", "ttl": "0s", "queue_timeout": "60s"},
	"tiers": [{"match": {"hostname": "pod-*"}, "priority": 1, "headroom_mib": 1024, "shared_memory": true, "link_mb_s": 1000},
		{"match": {"local": true}, "priority": 3, "headroom_mib": 256}],
	"profiles": {"cmd-a": {"kind": "command", "cmd": "a-program --port ${PORT}", "needs_mib": 100, "aliases": ["a-name"]},
		"cmd-b": {"kind": "command", "cmd": "b-program --port ${PORT}", "needs_mib": 200, "display_name": "B"}},
	"exclude_nodes": [], "no_auto_nodes": ["host-1"], "node_overrides": {},
	"recovery": {"enabled": false, "actions": ["restart_rpc_server"], "min_interval": "2m0s", "step_wait": "1m30s", "request_ttl": "45s", "http_timeout": "3s"},
	"fleet": {"url": "http://192.0.2.1:8090", "local_node": "host-1", "stale_after": "1m0s"}}`
}

const oldSectionsWarning = "not used any more"

// The stored form of the last releases, written straight into the store: the
// scheduler starts on it with one warning, its own machine keeps its node
// name and tier, a settings write needs no force and leaves the old sections
// out, the next start is silent, and a rollback to the old revision still has
// the name. With POTLUCK_OLDER_SCHEDULER set
// (scripts/scheduler-db-older-check.sh) the older scheduler then starts on the
// database and serves the same profiles and the same machine.
func TestStoredOldSectionsStartAndGoBack(t *testing.T) {
	for _, membership := range []string{"agents", "fleet"} {
		t.Run("membership_"+membership, func(t *testing.T) { checkOldForm(t, membership) })
	}
}

func checkOldForm(t *testing.T, membership string) {
	data := filepath.Join(t.TempDir(), "data")
	seed := filepath.Join(t.TempDir(), "seed.yaml")
	if err := os.WriteFile(seed, []byte("profiles: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(schedBin, "import-config", "--data-dir", data, "--models-dir", t.TempDir(), seed).CombinedOutput(); err != nil {
		t.Fatalf("import-config: %v\n%s", err, out)
	}
	db, err := bench.OpenShared(data)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO config_revisions (revision, ts, source, actor, doc) VALUES (2, 0, 'test', 'test', ?)`, oldForm(membership))
		return err
	})
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	programs := progtree.Write(t, t.TempDir(), progtree.Tree{Release: agentproto.Release,
		Llama: "a01665d30de2885879a64eae999067ef3ef5fd4b",
		Folders: map[string]map[string][]byte{
			"agent":        {"potluck-agent-linux-amd64": []byte("agent")},
			scriptPlatform: {"llama-server": []byte("llama-server"), "rpc-server": []byte("rpc-server")},
		}})
	engines := engineStore(t)
	start := func(bin string) *scriptCluster {
		saved := schedBin
		schedBin = bin
		defer func() { schedBin = saved }()
		agentPort, workerPort := freeLoopbackPort(t), freeLoopbackPort(t)
		c := startCluster(t, options{keepConfig: true, topLevel: "data_dir: \"" + filepath.ToSlash(data) + "\"\n",
			args: []string{"--programs-dir", programs},
			env: map[string]string{"LLM_SCHEDULER_TEST_AGENT_PORT": strconv.Itoa(agentPort),
				"LLM_SCHEDULER_TEST_WORKER_PORT": strconv.Itoa(workerPort), "LLM_SCHEDULER_ENGINES_DIR": engines}})
		sc := &scriptCluster{cluster: c, agentPort: agentPort, workerPort: workerPort}
		sc.startFakeAgents([]map[string]any{node("02:00:00:00:00:02", "pod-a", 14000)})
		return sc
	}
	// machines is the name, tier and automatic placement of every node
	machines := func(c *scriptCluster) string {
		st := c.jsonGet("/api/status")
		var out []string
		for _, n := range st["view"].(map[string]any)["nodes"].([]any) {
			m := n.(map[string]any)
			out = append(out, fmt.Sprintf("%v local=%v priority=%v auto=%v", m["hostname"], m["local"], m["priority"], m["auto"]))
		}
		return strings.Join(out, "; ")
	}
	profiles := func(c *scriptCluster) string { return canonJSON(c.jsonGet("/api/config/export")["profiles"]) }
	warnings := func(c *scriptCluster) []string {
		var out []string
		for _, l := range strings.Split(c.stderr.String(), "\n") {
			if strings.Contains(l, oldSectionsWarning) || strings.Contains(l, "does not know") || strings.Contains(l, "is invalid") {
				out = append(out, l)
			}
		}
		return out
	}
	settings := func(c *scriptCluster) map[string]any { return c.jsonGet("/api/config")["settings"].(map[string]any) }

	c := start(schedBin)
	w := warnings(c)
	if len(w) != 1 || !strings.Contains(w[0], `settings="fleet.stale_after, fleet.url, membership, recovery"`) {
		t.Fatalf("want one warning naming the old sections, got %q", w)
	}
	want, wantProfiles := machines(c), profiles(c)
	t.Logf("machines: %s", want)
	// no_auto_nodes and the local tier match the name from the fleet section
	if !strings.Contains(want, "host-1 local=true priority=3 auto=false") || !strings.Contains(want, "pod-a local=false priority=1 auto=true") {
		t.Fatalf("machines: %s", want)
	}
	if !strings.Contains(wantProfiles, `"cmd-a"`) || !strings.Contains(wantProfiles, `"cmd-b"`) {
		t.Fatalf("profiles: %s", wantProfiles)
	}
	if settings(c)["local_node"] != "host-1" {
		t.Fatalf("local_node %v", settings(c)["local_node"])
	}
	if st := c.jsonGet("/api/status"); st["membership"] != "agents" {
		t.Fatalf("status membership %v", st["membership"])
	}
	// a client's write of the setting that is gone
	status, body, _ := c.do("PATCH", "/api/config/settings", `{"membership":"agents"}`)
	if status != 400 || !strings.Contains(body, "is retired") {
		t.Fatalf("PATCH membership: %d %s", status, body)
	}
	// a settings write needs no force, and stores the document without the old sections
	if status, body, _ = c.do("PATCH", "/api/config/settings", `{"queue_timeout":"71s"}`); status != 200 {
		t.Fatalf("PATCH without force: %d %s", status, body)
	}
	stopCluster(t, c.cluster)
	stored := func() map[string]any {
		db, err := bench.OpenShared(data)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var doc string
		if err := db.DB().QueryRow(`SELECT doc FROM config_revisions ORDER BY revision DESC LIMIT 1`).Scan(&doc); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	check := func(what string) {
		t.Helper()
		doc := stored()
		for _, k := range []string{"fleet", "recovery", "node_overrides"} {
			if _, ok := doc[k]; ok {
				t.Errorf("%s: the stored document has %s", what, k)
			}
		}
		s := doc["settings"].(map[string]any)
		if _, ok := s["membership"]; ok || s["local_node"] != "host-1" {
			t.Errorf("%s: stored settings %v", what, s)
		}
	}
	check("after the write")

	c = start(schedBin)
	if w := warnings(c); len(w) != 0 {
		t.Errorf("the second start warns: %q", w)
	}
	if got := machines(c); got != want {
		t.Errorf("after the write the machines are %s, want %s", got, want)
	}
	if status, body := c.post("/api/config/revisions/2/rollback", "{}"); status != 200 {
		t.Fatalf("rollback to the old revision: %d %s", status, body)
	}
	c.waitFor("the rolled back settings", 10*time.Second, func() bool { return settings(c)["local_node"] == "host-1" })
	if got := machines(c); got != want {
		t.Errorf("after the rollback the machines are %s, want %s", got, want)
	}
	stopCluster(t, c.cluster)
	check("after the rollback")

	older := os.Getenv("POTLUCK_OLDER_SCHEDULER")
	if older == "" {
		return
	}
	c = start(older)
	if w := warnings(c); len(w) != 0 {
		t.Errorf("the older scheduler warns: %q", w)
	}
	if got := machines(c); got != want {
		t.Errorf("the older scheduler's machines are %s, want %s", got, want)
	}
	if got := profiles(c); got != wantProfiles {
		t.Errorf("the older scheduler's profiles are %s, want %s", got, wantProfiles)
	}
	if settings(c)["local_node"] != "host-1" {
		t.Errorf("the older scheduler's local_node %v", settings(c)["local_node"])
	}
	if status, body, _ := c.do("PATCH", "/api/config/settings", `{"queue_timeout":"72s"}`); status != 200 {
		t.Errorf("the older scheduler's write without force: %d %s", status, body)
	}
	stopCluster(t, c.cluster)
	t.Logf("older scheduler %s: started on this build's database with no warning, same machines (%s) and profiles, took a write", older, want)
}
