package e2e

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// logSink is a fake log store: it keeps the address and the body of
// everything it is sent.
type logSink struct {
	*httptest.Server
	got syncBuf
}

func newLogSink(t *testing.T) *logSink {
	s := &logSink{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			body = z
		}
		b, _ := io.ReadAll(body)
		s.got.Write([]byte(r.URL.String() + "\n" + string(b) + "\n"))
	}))
	t.Cleanup(s.Close)
	return s
}

// A request's "user" value, a launch's arguments and the helpers' addresses
// reach neither the log store nor the printed log, for a load that serves and
// for one whose program cannot be started (its error quotes the whole command
// line). The API still has all of them.
func TestLogsHoldNoClientIDsOrCommands(t *testing.T) {
	const user, arg = "planted-user-5c1e", "planted-argument-7f3a"
	good := strings.Replace(splitScript(3000, 3000), `addr("w1") + "," + addr("w2")]`, `addr("w1") + "," + addr("w2"), "`+arg+`"]`, 1)
	bad := strings.Replace(good, `"PEER_KEYS": `, `"FAKE_START_FAILS": "1", "PEER_KEYS": `, 1)
	if !strings.Contains(good, arg) || bad == good {
		t.Fatal("script not changed")
	}
	sink := newLogSink(t)
	c := startProgramCluster(t, buildToyEngine(t), options{
		profiles: "  toy-split:\n    kind: script\n" + good + "  toy-bad:\n    kind: script\n" + bad,
		env:      map[string]string{"LLM_SCHEDULER_LOGS_STORE_URL": sink.URL + "/logs"},
		args:     []string{"--history-dir", t.TempDir()}, // without one there are no event records
	}, splitNodes())

	chat := func(model string) (int, string) {
		return c.post("/v1/chat/completions", `{"model":"`+model+`","user":"`+user+`","messages":[{"role":"user","content":"hi"}]}`)
	}
	if status, body := chat("toy-split"); status != 200 {
		t.Fatalf("chat: %d %s", status, body)
	}
	// the API keeps what the log leaves out
	if _, body := c.get("/running"); !strings.Contains(body, arg) {
		t.Errorf("/running does not show the command: %s", body)
	}
	addrs := c.roleAddrs("toy-split")
	if addrs["w1"] == "" || addrs["w2"] == "" {
		t.Fatalf("role addresses %v", addrs)
	}
	c.waitFor("the request in the request log", 10*time.Second, func() bool {
		_, body := c.get("/api/requests")
		return strings.Contains(body, user)
	})
	if status, body := c.post("/api/unload", `{"model":"toy-split"}`); status != 200 {
		t.Fatalf("unload: %d %s", status, body)
	}
	if status, body := chat("toy-bad"); status != 502 || !strings.Contains(body, arg) {
		t.Fatalf("the failed start must answer 502 with the text: %d %s", status, body)
	}

	// Both request records, the failed load's event and its line have arrived.
	c.waitFor("the records at the store", 20*time.Second, func() bool {
		s := sink.got.String()
		return strings.Count(s, `"source":"request"`) >= 2 && strings.Contains(s, `"type":"loadStarted"`) &&
			strings.Contains(s, `"type":"loadFinished"`) && strings.Contains(s, `"_msg":"load step step=failed `)
	})
	for what, text := range map[string]string{"the log store": sink.got.String(), "the printed log": c.stderr.String()} {
		for _, bad := range []string{user, arg, "PEER_KEYS", "127.0.0.2:", "127.0.0.3:", "127.0.0.4:"} {
			for _, line := range strings.Split(text, "\n") {
				if strings.Contains(line, bad) {
					t.Errorf("%s holds %q: %s", what, bad, line)
				}
			}
		}
	}
}
