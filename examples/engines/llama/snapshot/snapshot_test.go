package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI answers the three allowed calls with a small fleet whose names,
// addresses and paths are the kind a real recording must hide, and counts
// every call it gets.
type fakeAPI struct {
	mu    sync.Mutex
	calls []string
	token string
	// inputs: the scheduler has GET /api/debug/plan-inputs
	inputs bool
	// status replaces fakeStatus when set
	status string
}

const fakePlanInputs = `{"placement_tolerance_mib": 128, "truncated": false,
 "nodes": [
  {"id": "console-attic", "hostname": "console-attic", "headroom_mib": 900, "shared_memory": true, "link_mbs": 11, "settle_ms": 3000,
   "live_budget_mib": 12700, "plan_budget_mib": 15100, "held_mib": 12650, "last_file": "/models/qwen3-32b-q4.gguf", "free": true},
  {"id": "kitchen-box", "hostname": "kitchen-box", "headroom_mib": 200, "shared_memory": false, "link_mbs": 0, "settle_ms": 2000,
   "live_budget_mib": 300, "plan_budget_mib": 7800, "held_mib": null, "last_file": "/home/someone/kitchen-box.gguf", "free": true}],
 "needs": [{"profile": "qwen-console-attic", "base_mib": 19000, "measured": true, "device_mib": 0, "file_bytes": 1}]}`

const fakeStatus = `{
 "instances": [], "queue": [],
 "view": {"nodes": [
  {"id": "kitchen-box", "hostname": "kitchen-box", "addr": "", "local": true, "online": true, "priority": 3, "total_mib": 8000, "free_mib": 500, "live_budget_mib": 300},
  {"id": "console-attic", "hostname": "console-attic", "addr": "192.0.2.31:50052", "local": false, "online": true, "priority": 1, "total_mib": 16000, "free_mib": 13600, "live_budget_mib": 12600, "free_avg_mib": 13550},
  {"id": "console-den", "hostname": "console-den", "addr": "192.0.2.32:50052", "local": false, "online": true, "priority": 1, "total_mib": 16000, "free_mib": 13000, "live_budget_mib": 12000},
  {"id": "02:00:00:00:00:01", "hostname": "studio-laptop", "addr": "[2001:db8::17]:50052", "local": false, "online": true, "priority": 2, "total_mib": 8000, "free_mib": 7000, "live_budget_mib": 6800}
 ]}}`

const fakeExport = `{
 "format": "llm-scheduler-config/1", "revision": 42, "exported_at": 1766836800000,
 "settings": {"membership": "agents", "server_bin": "/home/someone/llama/bin/llama-server", "api_key": "sk-very-secret"},
 "tiers": [{"match": {"hostname": "console-*"}, "priority": 1, "headroom_mib": 1000, "shared_memory": true}],
 "fleet": {"url": "http://fleet-console.lan:9000", "dns": "192.0.2.201"},
 "profiles": {
  "qwen-console-attic": {"model": "qwen3-32b-q4.gguf", "ctx": 8192, "force_nodes": ["console-attic", "CONSOLE-Den"]},
  "gemma": {"model": "/models/gemma/gemma-27b.gguf", "ctx": 4096},
  "whisper": {"kind": "command", "cmd": "whisper --port ${PORT}"},
  "art": {"kind": "script", "script": "def plan(req, fleet): fail('x')"}
 }}`

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	if f.token != "" && r.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/status":
		if f.status != "" {
			io.WriteString(w, f.status)
			return
		}
		io.WriteString(w, fakeStatus)
	case "GET /api/config/export":
		io.WriteString(w, fakeExport)
	case "GET /api/debug/plan-inputs":
		if !f.inputs {
			http.Error(w, "no such path", http.StatusNotFound)
			return
		}
		io.WriteString(w, fakePlanInputs)
	case "POST /api/plan":
		var req struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		json.NewEncoder(w).Encode(map[string]any{"model": req.Model, "action": "start", "need_mib": 20000, "measured": true,
			"placement": []map[string]any{{"id": "console-attic", "addr": "192.0.2.31:50052", "budget_mib": 12600}, {"id": "02:00:00:00:00:01", "addr": "[2001:db8::17]:50052", "budget_mib": 6800}},
			"reason":    "placed on console-attic and studio-laptop (192.0.2.31, 2001:db8::17); log in /home/someone/potluck/child.log"})
	default:
		http.Error(w, "not here", http.StatusTeapot)
	}
}

func record(t *testing.T, f *fakeAPI) (*Snapshot, *Mapping) {
	t.Helper()
	srv := httptest.NewServer(f)
	defer srv.Close()
	r := &Recorder{Base: srv.URL, Token: f.token, Now: func() time.Time { return time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC) }}
	s, m, err := r.Record(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s, m
}

func TestRecordReadsOnlyAndAnonymizes(t *testing.T) {
	f := &fakeAPI{token: "tok-123"}
	s, m := record(t, f)
	// only the allowed calls, one plan per llama profile (kind command and
	// script are not llama)
	want := []string{"GET /api/config/export", "GET /api/status", "POST /api/plan", "POST /api/plan", "GET /api/debug/plan-inputs"}
	if strings.Join(f.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls %v, want %v", f.calls, want)
	}
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	found, err := Check(b, m.Real())
	if err != nil || len(found) > 0 {
		t.Fatalf("not clean: %v %v\n%s", err, found, b)
	}
	text := string(b)
	for _, gone := range []string{"console-", "CONSOLE", "kitchen", "someone", "192.0.2", "2001:db8", "02:00:00", "fleet-console", "sk-very-secret", "tok-123", "/home/"} {
		if strings.Contains(strings.ToLower(text), strings.ToLower(gone)) {
			t.Errorf("the snapshot still has %q", gone)
		}
	}
	// stable generic names by priority, then id: the two consoles, the
	// laptop, the scheduler's machine
	var ids []string
	for _, n := range s.Nodes {
		ids = append(ids, n.ID+"="+n.Addr)
	}
	if got := strings.Join(ids, " "); got != "node-a= node-b=node-b:50052 node-c=node-c:50052 node-d=[node-d]:50052" &&
		got != "node-a=node-a:50052 node-b=node-b:50052 node-c=[node-c]:50052 node-d=" {
		t.Fatalf("nodes %s", got)
	}
	for _, keep := range []string{"qwen3-32b-q4.gguf", "/models/gemma/gemma-27b.gguf", `"redacted"`, "path-1", "host-1", "placement"} {
		if !strings.Contains(text, keep) {
			t.Errorf("the snapshot lost %q", keep)
		}
	}
	// a profile name with a machine name in it is renamed, its plan with it
	if _, ok := s.Plans["qwen-node-a"]; !ok {
		t.Errorf("plans %v", keys(s.Plans))
	}
	if s.Source.ConfigRevision != 42 || s.Source.RecordedAt != "2026-12-27T12:00:00Z" || len(s.Missing) == 0 {
		t.Errorf("source %+v missing %v", s.Source, s.Missing)
	}
	// headroom is derived from the live budget, and says so
	if n := s.Nodes[0]; n.HeadroomMiB != 1000 || len(n.Derived) == 0 {
		t.Errorf("node %+v", n)
	}
	// the mapping holds every real name
	real := strings.Join(m.Real(), " ")
	for _, r := range []string{"console-attic", "kitchen-box", "192.0.2.31", "192.0.2.201", "studio-laptop", "02:00:00:00:00:01", "fleet-console.lan", "/home/someone/llama/bin/llama-server"} {
		if !strings.Contains(real, r) {
			t.Errorf("mapping lacks %q: %v", r, m.Names)
		}
	}
}

// With GET /api/debug/plan-inputs the tier settings are exact (not
// derived), held figures, last files and base needs are recorded, all
// anonymized; without it (404 above) they are listed as missing.
func TestRecordReadsPlanInputsWhenPresent(t *testing.T) {
	s, m := record(t, &fakeAPI{inputs: true})
	b, _ := s.Encode()
	if found, err := Check(b, m.Real()); err != nil || len(found) > 0 {
		t.Fatalf("not clean: %v %v\n%s", err, found, b)
	}
	byHost := map[string]Node{}
	for _, n := range s.Nodes {
		byHost[n.ID] = n
	}
	attic, local := byHost["node-a"], byHost["node-d"]
	if attic.HeadroomMiB != 900 || !attic.SharedMemory || attic.LinkMBs != 11 || attic.SettleMS != 3000 || len(attic.Derived) != 0 ||
		attic.HeldMiB == nil || *attic.HeldMiB != 12650 || attic.LastFile != "/models/qwen3-32b-q4.gguf" {
		t.Errorf("node-a %+v", attic)
	}
	if local.HeadroomMiB != 200 || local.HeldMiB != nil || strings.Contains(local.LastFile, "kitchen") || strings.Contains(local.LastFile, "/home/") {
		t.Errorf("node-d %+v", local)
	}
	if nd, ok := s.Needs["qwen-node-a"]; !ok || nd.MiB != 19000 || !nd.Measured {
		t.Errorf("needs %+v", s.Needs)
	}
	if strings.Join(s.Missing, "|") != strings.Join(MissingWithInputs, "|") {
		t.Errorf("missing %v", s.Missing)
	}

	without, _ := record(t, &fakeAPI{})
	if without.Needs != nil || strings.Join(without.Missing, "|") != strings.Join(Missing, "|") || len(without.Nodes[0].Derived) == 0 {
		t.Errorf("without the route: needs %v missing %v node %+v", without.Needs, without.Missing, without.Nodes[0])
	}
}

func TestRecordIsDeterministic(t *testing.T) {
	a, _ := record(t, &fakeAPI{})
	b, _ := record(t, &fakeAPI{})
	ab, _ := a.Encode()
	bb, _ := b.Encode()
	if string(ab) != string(bb) {
		t.Fatal("two recordings of the same API differ")
	}
	p, err := Parse(ab)
	if err != nil {
		t.Fatal(err)
	}
	if pb, _ := p.Encode(); string(pb) != string(ab) {
		t.Fatal("parse and encode changes the bytes")
	}
}

func TestRecorderRefusesEveryOtherCall(t *testing.T) {
	f := &fakeAPI{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	cl := &http.Client{Transport: readOnly{http.DefaultTransport}}
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/load"}, {"POST", "/api/unload"}, {"DELETE", "/api/models/pin/x"}, {"GET", "/unload"},
		{"POST", "/api/config/import"}, {"GET", "/api/needs"}, {"PUT", "/api/plan"}, {"POST", "/api/status"},
	} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, nil)
		_, err := cl.Do(req)
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s %s: %v, want refused", c.method, c.path, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("refused calls reached the API: %v", f.calls)
	}
	// a redirect is not followed either
	red := httptest.NewServer(http.RedirectHandler(srv.URL+"/api/load", http.StatusTemporaryRedirect))
	defer red.Close()
	_, _, err := (&Recorder{Base: red.URL}).Record(context.Background())
	if err == nil || len(f.calls) != 0 {
		t.Fatalf("redirect: %v, calls %v", err, f.calls)
	}
	for _, bad := range []string{"", "ftp://x", "not a url", "http://"} {
		if _, _, err := (&Recorder{Base: bad}).Record(context.Background()); err == nil {
			t.Errorf("base %q accepted", bad)
		}
	}
}

func TestCheckFindsPrivateStrings(t *testing.T) {
	cases := map[string]string{
		`{"a": "192.0.2.5"}`:                      "an address",
		`{"a": "see [2001:db8::1]:80"}`:           "an address",
		`{"a": "fe80::1ff:fe23:4567:890a"}`:       "an address",
		`{"a": "00:1A:2b:3c:4D:5e"}`:              "a MAC-like id",
		`{"a": "box.local"}`:                      "a private host name",
		`{"box.lan": 1}`:                          "a private host name",
		`{"a": "/home/someone/x"}`:                "a home directory",
		`{"a": "C:\\Users\\someone"}`:             "a home directory",
		`{"a": "ssh-ed25519 AAAAC3Nza"}`:          "key material",
		`{"a": "-----BEGIN OPENSSH PRIVATE KEY"}`: "key material",
		`{"api_key": "abc"}`:                      "secret-looking field",
		`{"x": {"token": "t"}}`:                   "secret-looking field",
	}
	for in, what := range cases {
		found, err := Check([]byte(in), nil)
		if err != nil || len(found) == 0 || !strings.Contains(strings.Join(found, " "), what) {
			t.Errorf("%s: %v %v, want %s", in, found, err, what)
		}
	}
	clean := `{"t": "2026-12-27T12:00:00Z", "d": "10:00:00", "v": "b4851", "n": "node-a:50052", "l": "127.0.0.1", "api_key": "redacted", "p": "/api/plan", "m": "/models/x.gguf", "x": "1.2.3"}`
	if found, err := Check([]byte(clean), nil); err != nil || len(found) > 0 {
		t.Errorf("clean input: %v %v", found, err)
	}
	// with a mapping, a replaced name anywhere is found, in any case
	found, _ := Check([]byte(`{"profiles": {"Qwen-Kitchen-Box": 1}}`), []string{"kitchen-box", "ab"})
	if len(found) != 1 {
		t.Errorf("mapping check: %v", found)
	}
}

func TestWriteFilesRefusesTheMappingInARepoAndAnUncleanSnapshot(t *testing.T) {
	s, m := record(t, &fakeAPI{})
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	snapPath := filepath.Join(repo, "snap.json")
	err := WriteFiles(s, m, snapPath, filepath.Join(repo, "sub", "map.json"))
	if err == nil || !strings.Contains(err.Error(), "inside the git repository") {
		t.Fatalf("mapping in a repo: %v", err)
	}
	if _, err := os.Stat(snapPath); err == nil {
		t.Fatal("the snapshot was written although the mapping was refused")
	}
	priv := filepath.Join(dir, "private")
	_ = os.MkdirAll(priv, 0o700)
	if err := WriteFiles(s, m, snapPath, filepath.Join(priv, "map.json")); err != nil {
		t.Fatal(err)
	}
	rm, err := ReadMapping(filepath.Join(priv, "map.json"))
	if err != nil || rm.Snapshot != "snap.json" || len(rm.Names) == 0 {
		t.Fatalf("mapping %+v %v", rm, err)
	}
	// a snapshot that still names a machine is not written
	s.Nodes[0].Hostname = "192.168.1.9"
	other := filepath.Join(dir, "other.json")
	if err := WriteFiles(s, m, other, filepath.Join(priv, "map2.json")); err == nil || !strings.Contains(err.Error(), "still names a machine") {
		t.Fatalf("unclean: %v", err)
	}
	if _, err := os.Stat(other); err == nil {
		t.Fatal("an unclean snapshot was written")
	}
}

func TestLetters(t *testing.T) {
	for i, want := range map[int]string{0: "a", 25: "z", 26: "aa", 27: "ab", 51: "az", 52: "ba", 701: "zz", 702: "aaa"} {
		if got := letters(i); got != want {
			t.Errorf("letters(%d) = %s, want %s", i, got, want)
		}
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A busy fleet: the ready instances are kept (anonymized, in the order
// they became ready), a starting one and a queue entry only make their
// profiles busy, and those are what a replay cannot rebuild.
func TestRecordKeepsReadyInstances(t *testing.T) {
	busy := strings.Replace(fakeStatus, `"instances": [], "queue": [],`, `"instances": [
  {"profile": "gemma", "state": "ready", "ready_since": "2026-12-27T11:30:00.000Z", "last_used": "2026-12-27T11:59:00.000Z", "in_flight": 2,
   "nodes": [{"id": "02:00:00:00:00:01", "budget_mib": 6800, "role": "helper"}]},
  {"profile": "qwen-console-attic", "state": "ready", "ready_since": "2026-12-27T11:00:00.000Z", "last_used": "2026-12-27T11:10:00.000Z", "in_flight": 0,
   "pinned_nodes": ["console-attic"], "nodes": [{"id": "console-attic", "budget_mib": 12600, "role": "helper"}]},
  {"profile": "art", "state": "starting", "nodes": []}],
 "queue": [{"profile": "gemma"}],`, 1)
	if busy == fakeStatus {
		t.Fatal("the fixture did not change")
	}
	s, m := record(t, &fakeAPI{status: busy})
	b, _ := s.Encode()
	if found, err := Check(b, m.Real()); err != nil || len(found) > 0 {
		t.Fatalf("not clean: %v %v", err, found)
	}
	if len(s.Instances) != 2 || s.Instances[0].ReadySince > s.Instances[1].ReadySince {
		t.Fatalf("instances %+v, want the two ready ones in ready order", s.Instances)
	}
	first, second := s.Instances[0], s.Instances[1]
	if first.Profile != "qwen-node-a" || strings.Contains(first.PinnedNodes[0], "console") || strings.Contains(second.Nodes[0].ID, "02:00") {
		t.Fatalf("not anonymized: %+v", s.Instances)
	}
	if second.InFlight != 2 || second.Nodes[0].BudgetMiB != 6800 || first.LastUsed != "2026-12-27T11:10:00.000Z" {
		t.Fatalf("figures lost: %+v", s.Instances)
	}
	if len(s.Busy) != 3 || len(s.Queued) != 1 || s.Queued[0] != second.Profile {
		t.Fatalf("busy %v queued %v", s.Busy, s.Queued)
	}
	// the queued profile and the starting one
	if u := s.Unreplayable(); len(u) != 2 {
		t.Fatalf("unreplayable %v, want the queued and the starting profile", u)
	}
}

// The mapping holds the real names: a mapping file that already exists
// with a wider mode is left 0600, as a new one is.
func TestWriteFilesLeavesAnExistingMappingPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are POSIX")
	}
	s, m := record(t, &fakeAPI{})
	dir := t.TempDir()
	mapPath := filepath.Join(dir, "map.json")
	if err := os.WriteFile(mapPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mapPath, 0o644); err != nil { // past the umask
		t.Fatal(err)
	}
	if err := WriteFiles(s, m, filepath.Join(dir, "snap.json"), mapPath); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(mapPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mapping mode %o after writing over a 0644 file, want 600", mode)
	}
	if rm, err := ReadMapping(mapPath); err != nil || len(rm.Names) == 0 {
		t.Fatalf("mapping %+v %v", rm, err)
	}
}
