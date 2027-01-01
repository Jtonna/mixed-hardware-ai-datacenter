package e2e

import (
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The steps of a load (internal/scheduler/steps.go) in the real scheduler's
// log and at a log store.

var stepRE = regexp.MustCompile(`msg="load step" step=(\S+) instance_key=(\S+) profile=(\S+) outcome=(\S+) `)

// stepLines are the printed log's lines of a step of profile's loads; step ""
// is every step.
func (c *cluster) stepLines(profile, step string) []string {
	var out []string
	for _, l := range strings.Split(c.stderr.String(), "\n") {
		if m := stepRE.FindStringSubmatch(l); m != nil && m[3] == profile && (step == "" || m[1] == step) {
			out = append(out, l)
		}
	}
	return out
}

// stepsByKey are profile's steps by load, and the keys in the order the
// loads began.
func (c *cluster) stepsByKey(profile string) (keys []string, steps map[string][]string) {
	steps = map[string][]string{}
	for _, l := range c.stepLines(profile, "") {
		m := stepRE.FindStringSubmatch(l)
		if steps[m[2]] == nil {
			keys = append(keys, m[2])
		}
		steps[m[2]] = append(steps[m[2]], m[1])
	}
	return keys, steps
}

// Four loads of three-role scripts on the fake fleet: one served and evicted,
// the one that evicts it, one whose serving role cannot start and one that
// loses a helper. Every step is logged once, in order, under one key. The
// store gets the key and the profile as fields. No line holds the prompt, the
// caller's key, a launch key or a command.
func TestLoadSteps(t *testing.T) {
	const prompt, arg, access = "planted-prompt-91ab", "planted-argument-4c2d", "planted-access-key-77e0"
	good := strings.Replace(splitScript(9000, 3000), `addr("w1") + "," + addr("w2")]`, `addr("w1") + "," + addr("w2"), "`+arg+`"]`, 1)
	bad := strings.Replace(good, `"PEER_KEYS": `, `"FAKE_START_FAILS": "1", "PEER_KEYS": `, 1)
	if !strings.Contains(good, arg) || bad == good {
		t.Fatal("script not changed")
	}
	sink := newLogSink(t)
	c := startProgramCluster(t, buildToyEngine(t), options{
		profiles: "  toy-a:\n    kind: script\n" + good + "  toy-b:\n    kind: script\n" + good + "  toy-bad:\n    kind: script\n" + bad,
		env:      map[string]string{"LLM_SCHEDULER_LOGS_STORE_URL": sink.URL + "/logs"},
	}, splitNodes())
	chat := func(model string, want int) {
		t.Helper()
		req, err := http.NewRequest("POST", c.url+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"`+prompt+`"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+access)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if body, _ := io.ReadAll(resp.Body); resp.StatusCode != want {
			t.Fatalf("%s: %d %s", model, resp.StatusCode, body)
		}
	}
	check := func(profile string, want ...string) string {
		t.Helper()
		var keys []string
		var steps map[string][]string
		c.waitFor("the last step of "+profile, 15*time.Second, func() bool {
			keys, steps = c.stepsByKey(profile)
			return len(keys) == 1 && len(steps[keys[0]]) >= len(want)
		})
		if got := steps[keys[0]]; !slices.Equal(got, want) {
			t.Fatalf("steps of %s: %v\nwant %v", profile, got, want)
		}
		return keys[0]
	}
	one := func(profile, step string, want ...string) {
		t.Helper()
		ls := c.stepLines(profile, step)
		for _, w := range want {
			if len(ls) != 1 || !strings.Contains(ls[0]+" ", w) {
				t.Fatalf("%s of %s lacks %q: %v", step, profile, w, ls)
			}
		}
	}

	chat("toy-a", 200)
	served := []string{"queued", "planned", "placed", "launch", "launch", "helpers_ready", "launch", "server_started", "ready"}
	keyA := check("toy-a", served...)
	_, given := c.get("/upstream/toy-a/keys") // the serving role's own key and both helpers'
	launchKeys := strings.Split(given, ",")
	if len(launchKeys) != 3 || len(launchKeys[0]) < 16 || len(launchKeys[1]) < 16 || len(launchKeys[2]) < 16 {
		t.Fatalf("launch keys %q", given)
	}
	launches := strings.Join(c.stepLines("toy-a", "launch"), "\n")
	for _, w := range []string{"node_id=02:00:00:00:00:02 role=w1 engine=toy build=b1", "node_id=02:00:00:00:00:03 role=w2 ", "node_id=02:00:00:00:00:01 role=host "} {
		if !strings.Contains(launches, w) {
			t.Errorf("no launch step with %q:\n%s", w, launches)
		}
	}
	one("toy-a", "planned", " script=", " config_revision=", "host=toy/b1@02:00:00:00:00:01")
	one("toy-a", "placed", " roles=3 ", " request_count=1 ")
	one("toy-a", "helpers_ready", " count=2 ")
	one("toy-a", "server_started", " launch_id=ln-")

	chat("toy-b", 200) // evicts toy-a
	keyB := check("toy-b", append([]string{"queued", "planned", "evicting"}, served[2:]...)...)
	check("toy-a", append(slices.Clone(served), "stopping", "unloaded")...)
	one("toy-b", "evicting", "victims=[toy-a]", "victim_keys=["+keyA+"]")
	one("toy-a", "unloaded", " outcome=ok ", " why=evicted ", " evicted_for=toy-b evicted_for_key="+keyB+" ", " requests_served=1 ")

	w1 := c.roleAddrs("toy-b")["w1"]
	resp, err := http.Post("http://"+w1+"/exit", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	c.waitFor("toy-b unloaded", 20*time.Second, func() bool { return len(c.stepLines("toy-b", "unloaded")) == 1 })
	one("toy-b", "unloaded", " outcome=failed ", " why=worker_exited ", " node_id=02:00:00:00:00:02 ", " exit_reason=")

	chat("toy-bad", 502)
	c.waitFor("toy-bad failed", 10*time.Second, func() bool { return len(c.stepLines("toy-bad", "failed")) == 1 })
	one("toy-bad", "failed", " outcome=failed ", " phase=loading ", " node_id=02:00:00:00:00:01 ", " exit_reason=start_failed ", " request_count=1")

	c.waitFor("the steps at the store", 20*time.Second, func() bool {
		s := sink.got.String()
		return strings.Contains(s, `"_msg":"load step step=ready instance_key=`+keyA) && strings.Contains(s, `"_msg":"load step step=failed `)
	})
	store := sink.got.String()
	if want := `"instance_key":"` + keyA + `","profile":"toy-a"`; !strings.Contains(store, want) {
		t.Errorf("no line has the fields %s", want)
	}
	text := c.stderr.String() + store
	for _, no := range append([]string{prompt, arg, access, "PEER_KEYS", "API_KEY", "127.0.0.2:", "127.0.0.3:", "127.0.0.4:"}, launchKeys...) {
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, no) {
				t.Errorf("a line holds %q: %s", no, line)
			}
		}
	}
	for _, p := range []string{"toy-a", "toy-b", "toy-bad"} {
		for _, l := range c.stepLines(p, "") {
			for _, n := range splitNodes() {
				if strings.Contains(l, n["name"].(string)) {
					t.Errorf("a step names a node by its name: %s", l)
				}
			}
		}
	}
	for _, p := range []string{"toy-a", "toy-b", "toy-bad"} {
		t.Logf("%s:\n%s", p, strings.Join(c.stepLines(p, ""), "\n"))
	}
}
