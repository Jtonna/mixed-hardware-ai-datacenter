package snapshot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The names of the status view are not all the names of a fleet: a removed
// agent, a node only force_nodes names, and the machine words people put in
// profile and benchmark names. All invented.
const namedStatus = `{
 "instances": [], "queue": [],
 "agents": [
  {"id": "ps9-ab12cd34", "name": "ps9-ab12cd34", "state": "active"},
  {"id": "02:00:00:00:00:07", "name": "ps9-0f1e2d3c", "state": "removed"}],
 "view": {"nodes": [
  {"id": "ps9-ab12cd34", "hostname": "ps9-ab12cd34", "addr": "192.0.2.41:50052", "online": true, "priority": 1, "total_mib": 16000, "free_mib": 13600, "live_budget_mib": 12600},
  {"id": "labbox-desktop", "hostname": "labbox-desktop", "addr": "", "local": true, "online": true, "priority": 3, "total_mib": 8000, "free_mib": 500, "live_budget_mib": 300}
 ]}}`

const namedExport = `{
 "format": "llm-scheduler-config/1", "revision": 7,
 "settings": {"membership": "agents", "bench_not_startable": ["s7-labbox-agent-as-worker", "s2-ps9-0f1e2d3c-alone", "s1-tower-gpu-alone"]},
 "no_auto_nodes": ["mesa-llm"],
 "exclude_nodes": ["attic-*"],
 "profiles": {
  "mini-iq3:64k-LabBox": {"model": "mini.gguf", "ctx": 4096, "force_nodes": ["labbox-desktop"], "aliases": ["mini-tower"]},
  "bench-ps9-0f1e2d3c": {"model": "b.gguf", "ctx": 4096, "force_nodes": ["ps9-0f1e2d3c"]},
  "big": {"model": "big.gguf", "ctx": 4096, "force_nodes": ["TOWER-llm", "02:00:00:00:00:07"], "display_name": "Big (Tower)",
          "description": "runs on desktop/Tower, never the ATTIC; mesa2 is spare", "extra_args": ["--llm", "a moment, mesage"]}
 }}`

func recordNamed(t *testing.T) (*Snapshot, *Mapping, []byte) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			io.WriteString(w, namedStatus)
		case "/api/config/export":
			io.WriteString(w, namedExport)
		default:
			io.WriteString(w, `{"action": "queue", "reason": "forced node tower-llm is not in the fleet view"}`)
		}
	}))
	defer srv.Close()
	s, m, err := (&Recorder{Base: srv.URL}).Record(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return s, m, b
}

func TestNodeNamesAreReplacedWhereverTheyAppear(t *testing.T) {
	s, m, b := recordNamed(t)
	low := strings.ToLower(string(b))
	for _, gone := range []string{"ps9", "ab12cd34", "0f1e2d3c", "tower", "labbox", "attic", "mesa-", "mesa2", "02:00:00"} {
		if strings.Contains(low, gone) {
			t.Errorf("the snapshot still has %q", gone)
		}
	}
	if found, err := Check(b, m.Real()); err != nil || len(found) > 0 {
		t.Errorf("not clean: %v %v", found, err)
	}
	if found, err := Check(b, nil); err != nil || len(found) > 0 {
		t.Errorf("not clean without the mapping: %v %v", found, err)
	}
	var cfg struct {
		Settings map[string]any
		Profiles map[string]struct {
			ForceNodes  []string `json:"force_nodes"`
			Aliases     []string
			DisplayName string `json:"display_name"`
			Description string
			ExtraArgs   []string `json:"extra_args"`
		}
	}
	if err := json.Unmarshal(s.Config, &cfg); err != nil {
		t.Fatal(err)
	}
	// one node, one name: its whole name and the word of it, everywhere
	lab := s.Nodes[1].ID // priority 3, after the console
	big := cfg.Profiles["big"]
	if s.Nodes[0].ID != "node-a" || lab != "node-b" || len(big.ForceNodes) != 2 {
		t.Fatalf("nodes %+v, big %+v", s.Nodes, big)
	}
	tower, removed := big.ForceNodes[0], big.ForceNodes[1]
	if tower == removed || !strings.HasPrefix(tower, "node-") || !strings.HasPrefix(removed, "node-") || removed == "node-a" || tower == "node-b" {
		t.Errorf("forced %v: want two names of their own", big.ForceNodes)
	}
	mini, ok := cfg.Profiles["mini-iq3:64k-"+lab]
	if !ok || mini.ForceNodes[0] != lab || mini.Aliases[0] != "mini-"+tower {
		t.Errorf("profiles %v, mini %+v", keys(cfg.Profiles), mini)
	}
	// the removed agent is one node by its id and by its name
	if bp := cfg.Profiles["bench-"+removed]; len(bp.ForceNodes) != 1 || bp.ForceNodes[0] != removed {
		t.Errorf("profiles %v, want bench-%s forcing it", keys(cfg.Profiles), removed)
	}
	if got, _ := json.Marshal(cfg.Settings["bench_not_startable"]); string(got) != `["s7-`+lab+`-agent-as-worker","s2-`+removed+`-alone","s1-`+tower+`-gpu-alone"]` {
		t.Errorf("bench names %s", got)
	}
	if big.DisplayName != "Big ("+tower+")" || !strings.HasPrefix(big.Description, "runs on desktop/"+tower+", never the name-") {
		t.Errorf("big %+v", big)
	}
	// a longer word that only contains a short one, and common words, stay
	if len(big.ExtraArgs) != 2 || big.ExtraArgs[0] != "--llm" || big.ExtraArgs[1] != "a moment, mesage" {
		t.Errorf("extra_args %v", big.ExtraArgs)
	}
	if _, ok := s.Plans["bench-"+removed]; !ok || !strings.Contains(string(s.Plans["big"]), "forced node "+tower+" is not") {
		t.Errorf("plans %v, big %s", keys(s.Plans), s.Plans["big"])
	}
}

// --check finds a host word left in a profile name (with the mapping), and
// a node name left in a field that names nodes (without it).
func TestCheckFindsLeftNodeNames(t *testing.T) {
	_, m, b := recordNamed(t)
	left := func(old, with string) string {
		out := strings.Replace(string(b), old, with, 1)
		if out == string(b) {
			t.Fatalf("the snapshot has no %q", old)
		}
		return out
	}
	for _, c := range []struct {
		name, in string
		real     []string
		want     string
	}{
		{"host word in a bench name", left("-agent-as-worker", "-labbox-as-worker"), m.Real(), `a replaced name "labbox"`},
		{"host word, other case", left("Big (", "Big TOWER ("), m.Real(), `a replaced name "TOWER"`},
		{"short host word", left("Big (", "Big mesa_2 ("), m.Real(), `a replaced name "mesa"`},
		{"force_nodes", `{"force_nodes": ["node-a", "tower-llm"]}`, nil, `a node name "tower-llm"`},
		{"its words elsewhere", `{"force_nodes": ["tower-llm"], "name": "s1-tower-alone"}`, nil, `.name: a word of a node name "tower"`},
		{"node_overrides", `{"node_overrides": {"labbox": {}}}`, nil, `a node name "labbox"`},
		{"hostname", `{"nodes": [{"hostname": "labbox"}]}`, nil, `a node name "labbox"`},
		{"exclude glob", `{"exclude_nodes": ["attic-*"]}`, nil, `a node name "attic-*"`},
		{"word and 8 hex digits", `{"bench": "llama-12345678 s2-ps9-0f1e2d3c-alone"}`, nil, `a host name "ps9-0f1e2d3c"`},
	} {
		found, err := Check([]byte(c.in), c.real)
		if err != nil || !strings.Contains(strings.Join(found, "\n"), c.want) {
			t.Errorf("%s: %v %v, want %s", c.name, found, err, c.want)
		}
	}
	for _, clean := range []string{
		`{"force_nodes": ["node-a", "node-ab"], "exclude_nodes": ["name-1-*"], "hostname": "pattern-1", "host_node": ""}`,
		`{"build": "b4851-20261229", "v": "llama-12345678", "id": "550e8400-e29b-41d4-a716-446655440000"}`,
	} {
		if found, err := Check([]byte(clean), nil); err != nil || len(found) > 0 {
			t.Errorf("%s: %v %v", clean, found, err)
		}
	}
}

// A snapshot --check fails is not written, inside a repository or not.
func TestWriteFilesRefusesALeftNodeName(t *testing.T) {
	s, m, _ := recordNamed(t)
	s.Config = json.RawMessage(strings.Replace(string(s.Config), "-agent-as-worker", "-labbox-as-worker", 1))
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "repo", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"repo/s.json", "s.json"} {
		p = filepath.Join(dir, p)
		if err := WriteFiles(s, m, p, filepath.Join(dir, "map.json")); err == nil || !strings.Contains(err.Error(), "labbox") {
			t.Errorf("%s: %v, want refused for labbox", p, err)
		}
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was written", p)
		}
	}
}
