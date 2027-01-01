package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func getState(t *testing.T, at string) agentproto.LaunchState {
	t.Helper()
	var st agentproto.LaunchState
	if err := getJSON(context.Background(), at+agentproto.PathLaunch, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// --accept-generic: the node lists generic_launch and takes an engine
// launch (a fake engine on the launch's port); every other call reaches the
// fake agent behind the front.
func TestAcceptGeneric(t *testing.T) {
	agentPort, workerPort := freeLoopbackPort(t), freeLoopbackPort(t)
	base := startScheduler(t, agentPort, workerPort)
	nodes := []Node{{ID: "02:00:00:00:00:01", Name: "pod-a"}}
	fillDefaults(&nodes[0])
	assignAddrs(nodes, "127.0.0.2")
	launchLog := filepath.Join(t.TempDir(), "launches.jsonl")
	f, err := Start(context.Background(), Options{Scheduler: base, Release: "auto", AgentPort: agentPort, WorkerPort: workerPort,
		AcceptLaunches: true, AcceptGeneric: true, LaunchLog: launchLog, Heartbeat: 100 * time.Millisecond}, nodes, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	if f.Agents[0].Answer() == nil {
		t.Fatalf("not registered: %+v", f.Agents[0].Refusals())
	}
	if !slices.Contains(f.Agents[0].Capabilities, agentproto.CapGenericLaunch) {
		t.Fatal(f.Agents[0].Capabilities)
	}
	at := "http://" + net.JoinHostPort("127.0.0.2", strconv.Itoa(agentPort))
	key := "k0123456789abcdefXYZ"
	launch := `{"launch_id":"g1","role":"engine","release":"` + agentproto.Release + `","lease_ttl_s":30,"generic":{"engine":"sdcpp","build":"b1",` +
		`"runtime":"program","program":"sd-server","args":["--listen","{bind}:{port}","--key={key}","-m","{file:m.gguf}"],"health_path":"/health","api_key":"` + key + `"}}`
	code, body := post(t, at+"/launch", launch)
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, body)
	}
	var st agentproto.LaunchState
	json.Unmarshal([]byte(body), &st)
	if st.Role != agentproto.RoleEngine || st.Port == 0 || strings.Contains(body, key) || !strings.Contains(strings.Join(st.Command, " "), "--key={key}") {
		t.Fatalf("%s", body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for getState(t, at).State != agentproto.StateReady {
		if time.Now().After(deadline) {
			t.Fatalf("not ready: %+v", getState(t, at))
		}
		time.Sleep(20 * time.Millisecond)
	}
	eng := "http://" + net.JoinHostPort("127.0.0.2", strconv.Itoa(st.Port))
	if resp, err := http.Get(eng + "/health"); err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	req, _ := http.NewRequest("POST", eng+"/v1/images/generations", strings.NewReader("{}"))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 401 {
		t.Fatal("no key: want 401", err)
	}
	req, _ = http.NewRequest("POST", eng+"/v1/images/generations", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+key)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatal("with the key: want 200", err)
	}
	// A worker launch is busy while the engine runs; a lease and a stop
	// reach the engine launch.
	if code, body := post(t, at+"/launch", `{"launch_id":"w1","role":"worker","lease_ttl_s":30}`); code != 409 || !strings.Contains(body, "busy") {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := post(t, at+"/launch/g1/lease", ""); code != 204 {
		t.Fatal(code)
	}
	dreq, _ := http.NewRequest("DELETE", at+"/launch/g1", nil)
	resp, err := http.DefaultClient.Do(dreq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	if st := getState(t, at); st.State != agentproto.StateExited || st.Exit.Reason != agentproto.ExitStopped {
		t.Fatalf("%+v", st)
	}
	if len(f.EngineLaunches(0)) != 1 {
		t.Fatal(f.EngineLaunches(0))
	}
	// Refusals as the real agent's.
	if code, body := post(t, at+"/launch", strings.Replace(launch, "{file:m.gguf}", "{nope}", 1)); code != 400 || !strings.Contains(body, agentproto.ReasonBadPlaceholder) {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := post(t, at+"/launch", strings.Replace(launch, `"runtime":"program"`, `"runtime":"container"`, 1)); code != 501 || !strings.Contains(body, agentproto.ReasonRuntimeUnsupported) {
		t.Fatalf("%d %s", code, body)
	}
	// A worker launch passes through to the fake agent behind the front,
	// which refuses the role as the real agent does.
	if code, body := post(t, at+"/launch", `{"launch_id":"w2","role":"worker","lease_ttl_s":30}`); code != 400 || !strings.Contains(body, "role must be engine") {
		t.Fatalf("%d %s", code, body)
	}
	if st := getState(t, at); st.LaunchID != "g1" {
		t.Fatalf("%+v", st)
	}
	// --launch-log: every launch request the front received, of any role,
	// refused or not, in order, with the node's name.
	b, err := os.ReadFile(launchLog)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var l struct {
			Node    string                   `json:"node"`
			Request agentproto.LaunchRequest `json:"request"`
		}
		if err := json.Unmarshal([]byte(line), &l); err != nil || l.Node != "pod-a" {
			t.Fatalf("launch log line %q: %v", line, err)
		}
		ids = append(ids, l.Request.LaunchID+"/"+string(l.Request.Role))
	}
	if want := []string{"g1/engine", "w1/worker", "g1/engine", "g1/engine", "w2/worker"}; !slices.Equal(ids, want) {
		t.Fatalf("launch log %v, want %v", ids, want)
	}
}
