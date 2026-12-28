package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/placeholder"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/fakeagent"
)

// Generic launches (agent contract 6.17) with --accept-generic. The fake
// agent of internal/testutil/fakeagent knows worker and host launches only,
// so a front sits on the agent port: it takes role engine launches itself
// and passes every other call to the fake agent, which then listens on a
// port of its own on the same address. An engine launch runs a fake engine
// in process: an HTTP server on the launch's port (the one asked for, or
// one of --engine-ports) that answers the health path with 200 and any
// other path with a small JSON answer, only with "Authorization: Bearer
// <api_key>" when the launch has a key. The placeholders are checked and
// expanded as the real agent does (bad_placeholder); the command in the
// launch state shows {key}, never the key. Engine sets are not fetched
// unless --run-programs is given; with it, the sets in the node's cache
// folder go in the heartbeat's engine_sets (heldSets), and deleting a set's
// folder stands in for the real agent's eviction.

type genericFront struct {
	addr    string
	release string
	agent   *fakeagent.Agent
	proxy   *httputil.ReverseProxy
	inner   string // base URL of the fake agent behind the front
	portMin int
	portMax int
	srv     *http.Server
	caps    []string

	// --run-programs (programs.go): potluck is the scheduler's base URL,
	// platform the node's platform key, cache where engine sets are kept.
	runPrograms bool
	potluck     string
	platform    string
	cache       string
	// launchLog is Options.LaunchLog.
	launchLog string
	// pushOnly: the node's model source is push (Node.ModelSource).
	pushOnly bool

	// inflight counts the requests the in-process fake engine is answering
	// now (its answers say how many, so a test sees one job at a time).
	inflight atomic.Int64

	mu       sync.Mutex
	cur      *engineRun
	engine   bool // the last launch accepted is an engine launch
	launches []agentproto.LaunchRequest
}

type engineRun struct {
	req     agentproto.LaunchRequest
	state   string
	port    int
	command []string
	exit    *agentproto.ExitInfo
	ln      net.Listener
	srv     *http.Server
	started time.Time
	log     bytes.Buffer
	leases  int
	// cmd is the real program (--run-programs); stopping the exit reason
	// asked for.
	cmd      *exec.Cmd
	stopping string
}

// freePortOn returns a port that can be bound on addr now.
func freePortOn(addr string) (int, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// startFront binds addr:port for the front and proxies to the fake agent at
// addr:innerPort.
func startFront(addr string, port, innerPort int, a *fakeagent.Agent, release string, portMin, portMax int) (*genericFront, error) {
	inner := "http://" + net.JoinHostPort(addr, strconv.Itoa(innerPort))
	u, _ := url.Parse(inner)
	f := &genericFront{addr: addr, release: release, agent: a, proxy: httputil.NewSingleHostReverseProxy(u), inner: inner,
		portMin: portMin, portMax: portMax, caps: slices.Clone(a.Capabilities)}
	ln, err := net.Listen("tcp", net.JoinHostPort(addr, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	f.srv = &http.Server{Handler: f.handler()}
	go f.srv.Serve(ln)
	return f, nil
}

func (f *genericFront) Close() {
	f.srv.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cur != nil {
		f.endLocked(agentproto.ExitStopped)
	}
}

// Launches are the engine launch requests the front accepted.
func (f *genericFront) Launches() []agentproto.LaunchRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.launches)
}

func (f *genericFront) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /launch", f.postLaunch)
	mux.HandleFunc("GET /launch", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.engine && f.cur != nil {
			defer f.mu.Unlock()
			writeJSON(w, 200, f.stateLocked())
			return
		}
		f.mu.Unlock()
		f.proxy.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /launch/log", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.engine && f.cur != nil {
			data := append([]byte(nil), f.cur.log.Bytes()...)
			f.mu.Unlock()
			since, _ := strconv.Atoi(r.URL.Query().Get("since"))
			since = min(max(since, 0), len(data))
			w.Header().Set(agentproto.HeaderNextOffset, strconv.Itoa(len(data)))
			w.Write(data[since:])
			return
		}
		f.mu.Unlock()
		f.proxy.ServeHTTP(w, r)
	})
	mux.HandleFunc("POST /launch/{id}/lease", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if c := f.cur; c != nil && c.req.LaunchID == r.PathValue("id") {
			defer f.mu.Unlock()
			if c.state == agentproto.StateExited {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			c.leases++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		f.mu.Unlock()
		f.proxy.ServeHTTP(w, r)
	})
	mux.HandleFunc("DELETE /launch/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if c := f.cur; c != nil && c.req.LaunchID == r.PathValue("id") {
			defer f.mu.Unlock()
			if c.state != agentproto.StateExited {
				why := agentproto.ExitStopped
				if r.URL.Query().Get("force") == "1" {
					why = agentproto.ExitForced
				}
				f.endLocked(why)
			}
			writeJSON(w, 200, f.stateLocked())
			return
		}
		f.mu.Unlock()
		f.proxy.ServeHTTP(w, r)
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.cur != nil && f.cur.state != agentproto.StateExited {
			f.endLocked(agentproto.ExitReset)
		}
		f.mu.Unlock()
		f.proxy.ServeHTTP(w, r)
	})
	mux.Handle("/", f.proxy)
	return mux
}

func (f *genericFront) refuse(w http.ResponseWriter, reason, format string, a ...any) {
	writeJSON(w, agentproto.LaunchRefusalStatus[reason], agentproto.LaunchRefusal{Reason: reason, Message: fmt.Sprintf(format, a...)})
}

func busyState(s string) bool {
	return s == agentproto.StateStarting || s == agentproto.StateReady || s == agentproto.StateStopping
}

func (f *genericFront) postLaunch(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		f.refuse(w, agentproto.ReasonInvalidRequest, "body: %v", err)
		return
	}
	var req agentproto.LaunchRequest
	if err := json.Unmarshal(body, &req); err != nil {
		f.refuse(w, agentproto.ReasonInvalidRequest, "body: %v", err)
		return
	}
	if f.launchLog != "" {
		logLaunch(f.launchLog, f.agent.Name, body)
	}
	setDir := ""
	if g := req.Generic; f.runPrograms && req.Role == agentproto.RoleEngine && g != nil && g.Runtime == agentproto.RuntimeProgram {
		// programs.go: fetched before the lock (the scheduler serves the files)
		d, err := fetchSet(r.Context(), f.potluck, f.cache, g.Engine, g.Build, f.platform)
		if err != nil {
			f.refuse(w, agentproto.ReasonEngineNotHeld, "%v", err)
			return
		}
		setDir = d
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cur != nil && busyState(f.cur.state) {
		writeJSON(w, 409, agentproto.LaunchRefusal{Reason: agentproto.ReasonBusy, Message: "launch " + f.cur.req.LaunchID + " is " + f.cur.state, LaunchID: f.cur.req.LaunchID})
		return
	}
	if req.Role != agentproto.RoleEngine {
		// The fake agent's own launch; the answer says whether it took it.
		rec := &statusRecorder{ResponseWriter: w}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		f.proxy.ServeHTTP(rec, r)
		if rec.code == http.StatusAccepted {
			f.engine = false
		}
		return
	}
	if st := f.agent.LaunchState(); busyState(st.State) {
		writeJSON(w, 409, agentproto.LaunchRefusal{Reason: agentproto.ReasonBusy, Message: "launch " + st.LaunchID + " is " + st.State, LaunchID: st.LaunchID})
		return
	}
	if f.agent.Paused() {
		f.refuse(w, agentproto.ReasonPaused, "the node is paused")
		return
	}
	if req.Release != f.release {
		f.refuse(w, agentproto.ReasonReleaseMismatch, "request release %q, agent release %q", req.Release, f.release)
		return
	}
	g := req.Generic
	if g == nil || !agentproto.ValidEngineName(g.Engine) || !agentproto.ValidEngineName(g.Build) {
		f.refuse(w, agentproto.ReasonInvalidRequest, "role engine needs a generic object with a valid engine and build")
		return
	}
	switch g.Runtime {
	case agentproto.RuntimeProgram:
	case agentproto.RuntimeContainer:
		if !slices.Contains(f.caps, agentproto.CapContainerLaunch) {
			f.refuse(w, agentproto.ReasonRuntimeUnsupported, "fake agent (potluck-fake-agents): this node does not list container_launch")
			return
		}
		if !agentproto.ImageDigestRE.MatchString(g.Image) {
			f.refuse(w, agentproto.ReasonInvalidRequest, "image %q is not named by digest", g.Image)
			return
		}
	default:
		f.refuse(w, agentproto.ReasonRuntimeUnsupported, "runtime %q", g.Runtime)
		return
	}
	if err := placeholder.Check(g.Args, g.Env); err != nil {
		f.refuse(w, agentproto.ReasonBadPlaceholder, "%v", err)
		return
	}
	if f.pushOnly && namesModelFiles(g) {
		// as agent/launch/generic.go: a push node has no model sources
		f.refuse(w, agentproto.ReasonFileOutsideSources, "this node has no model sources (its model source is push)")
		return
	}
	port := g.Port
	var ln net.Listener
	if port == 0 {
		for p := f.portMin; p <= f.portMax && ln == nil; p++ {
			ln, err = net.Listen("tcp", net.JoinHostPort(f.addr, strconv.Itoa(p)))
		}
		if f.portMin == 0 && f.portMax == 0 {
			ln, err = net.Listen("tcp", net.JoinHostPort(f.addr, "0"))
		}
	} else {
		ln, err = net.Listen("tcp", net.JoinHostPort(f.addr, strconv.Itoa(port)))
	}
	if ln == nil {
		f.refuse(w, agentproto.ReasonPortInUse, "no port: %v", err)
		return
	}
	port = ln.Addr().(*net.TCPAddr).Port
	vals := placeholder.Values{Port: strconv.Itoa(port), Bind: f.addr, Models: "/models", Key: g.APIKey,
		KeyFile: "/run/potluck/launch/" + req.LaunchID + ".key", EngineDir: "/fake/engines/" + g.Engine + "/" + g.Build + "/files",
		FilePath: func(rel string) (string, error) { return "/models/" + rel, nil }}
	if g.APIKey == "" {
		vals.KeyFile, vals.KeyWhy = "", "the launch has no api_key"
	}
	if setDir != "" {
		vals.EngineDir = setDir
	}
	head := g.Program
	if g.Runtime == agentproto.RuntimeContainer {
		head = g.Image
	}
	cmd := []string{head}
	for _, a := range g.Args {
		x, err := placeholder.Expand(a, vals, true)
		if err != nil {
			ln.Close()
			f.refuse(w, agentproto.ReasonBadPlaceholder, "%v", err)
			return
		}
		cmd = append(cmd, x)
	}
	health := orDefault(g.HealthPath, "/health")
	key := g.APIKey
	if setDir != "" {
		// programs.go: the set's own program on the port
		ln.Close()
		env := map[string]string{}
		for k, v := range g.Env {
			x, err := placeholder.Expand(v, vals, false)
			if err != nil {
				f.refuse(w, agentproto.ReasonBadPlaceholder, "%v", err)
				return
			}
			env[k] = x
		}
		argv := []string{g.Program} // the real arguments: the key itself, not "{key}"
		for _, a := range g.Args {
			x, err := placeholder.Expand(a, vals, false)
			if err != nil {
				f.refuse(w, agentproto.ReasonBadPlaceholder, "%v", err)
				return
			}
			argv = append(argv, x)
		}
		run := &engineRun{req: req, state: agentproto.StateStarting, port: port, command: cmd, started: time.Now()}
		fmt.Fprintf(&run.log, "fake agent: engine launch %s of %s/%s runs %s on port %d\n", req.LaunchID, g.Engine, g.Build, g.Program, port)
		if _, fails := env["FAKE_START_FAILS"]; fails {
			// As the real agent on a bare node when systemd-run cannot exec:
			// the launch is accepted and ends start_failed, its message
			// quoting the whole command line, env included, with only the
			// launch's own key masked (agent/launch/generic.go redactKey).
			var b strings.Builder
			b.WriteString("could not start: systemd-run --unit=potluck-launch-" + req.LaunchID)
			for _, k := range slices.Sorted(maps.Keys(env)) {
				b.WriteString(" --setenv=" + k + "=" + env[k])
			}
			b.WriteString(" " + strings.Join(argv, " ") + ": exec format error")
			msg := strings.ReplaceAll(b.String(), g.APIKey, "{key}")
			run.log.WriteString(msg + "\n")
			code := 1
			run.state = agentproto.StateExited
			run.exit = &agentproto.ExitInfo{Code: &code, Reason: agentproto.ExitStartFailed, Message: msg, LogTail: []string{msg}}
			fmt.Printf("fake agent %s: engine launch %s ended (%s)\n", f.agent.Name, req.LaunchID, agentproto.ExitStartFailed)
			f.cur, f.engine = run, true
			f.launches = append(f.launches, req)
			writeJSON(w, http.StatusAccepted, f.stateLocked())
			return
		}
		// the real agent's readiness: the launch's own health path, or
		// without one its port taking a connection (agent contract 6.17)
		if err := f.startProgram(run, setDir, argv, env, g.HealthPath); err != nil {
			f.refuse(w, agentproto.ReasonInvalidRequest, "start %s: %v", g.Program, err)
			return
		}
		f.cur, f.engine = run, true
		f.launches = append(f.launches, req)
		writeJSON(w, http.StatusAccepted, f.stateLocked())
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+health, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			writeJSON(w, 401, map[string]any{"error": map[string]any{"message": "Invalid API Key"}})
			return
		}
		n := f.inflight.Add(1)
		defer f.inflight.Add(-1)
		var in struct {
			DelayMS int `json:"fake_delay_ms"`
			N       int `json:"n"`
			// a streamed chat answer of StreamTokens token events, TokenMS
			// apart, then a usage event with OpenAI's counts and no rates
			// (as most OpenAI-style servers send)
			StreamTokens int `json:"fake_stream_tokens"`
			TokenMS      int `json:"fake_token_ms"`
			Cached       int `json:"fake_cached_tokens"`
			// the stream's usage event says whether the request asked for
			// it (fake_include_usage), so a test sees a request default
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		json.Unmarshal(raw, &in)
		// the body as it arrived, for a test that compares what the engine
		// received (request defaults): base64 in a response header
		w.Header().Set("X-Fake-Request-Body", base64.StdEncoding.EncodeToString(raw))
		if in.DelayMS > 0 {
			time.Sleep(time.Duration(min(in.DelayMS, 30000)) * time.Millisecond)
		}
		if r.URL.Path == "/v1/chat/completions" && in.StreamTokens > 0 {
			streamChat(w, g.Engine, min(in.StreamTokens, 4096), min(max(in.TokenMS, 0), 1000), in.Cached, in.StreamOptions.IncludeUsage)
			return
		}
		out := map[string]any{"fake_engine": g.Engine, "build": g.Build, "path": r.URL.Path, "concurrent": n}
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/images/"):
			// an OpenAI images answer: one entry per image asked for
			var data []any
			for i := 0; i < max(in.N, 1); i++ {
				data = append(data, map[string]any{"b64_json": "ZmFrZQ=="})
			}
			out["created"], out["data"] = time.Now().Unix(), data
		case r.URL.Path == "/v1/chat/completions":
			out["object"], out["model"] = "chat.completion", g.Engine
			out["choices"] = []any{map[string]any{"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "fake answer from " + g.Engine + "/" + g.Build}}}
			out["usage"] = map[string]any{"prompt_tokens": 3, "completion_tokens": 5, "total_tokens": 8}
		}
		writeJSON(w, 200, out)
	})
	run := &engineRun{req: req, state: agentproto.StateStarting, port: port, command: cmd, ln: ln, srv: &http.Server{Handler: mux}, started: time.Now()}
	go run.srv.Serve(ln)
	fmt.Fprintf(&run.log, "fake agent: engine launch %s of %s/%s on port %d\n", req.LaunchID, g.Engine, g.Build, port)
	f.cur, f.engine = run, true
	f.launches = append(f.launches, req)
	go func() {
		time.Sleep(100 * time.Millisecond)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.cur == run && run.state == agentproto.StateStarting {
			run.state = agentproto.StateReady
		}
	}()
	writeJSON(w, http.StatusAccepted, f.stateLocked())
}

func orDefault(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (f *genericFront) endLocked(reason string) {
	c := f.cur
	if c == nil || c.state == agentproto.StateExited {
		return
	}
	// One line per ended engine launch on stdout, in the order they end (a
	// test of a multi-role plan reads which role was stopped first).
	fmt.Printf("fake agent %s: engine launch %s ended (%s)\n", f.agent.Name, c.req.LaunchID, reason)
	if c.cmd != nil { // programs.go
		c.stopping = reason
		if c.cmd.Process != nil {
			c.cmd.Process.Kill()
		}
	} else {
		c.srv.Close()
	}
	code := 0
	c.state = agentproto.StateExited
	c.exit = &agentproto.ExitInfo{Code: &code, Reason: reason, LogTail: strings.Split(strings.TrimSpace(c.log.String()), "\n")}
}

func (f *genericFront) stateLocked() agentproto.LaunchState {
	c := f.cur
	st := agentproto.LaunchState{LaunchID: c.req.LaunchID, Role: agentproto.RoleEngine, State: c.state, Port: c.port,
		Command: c.command, Build: c.req.Generic.Build, UptimeS: time.Since(c.started).Seconds(), Exit: c.exit}
	if c.state != agentproto.StateExited {
		ttl := c.req.LeaseTTLS
		st.LeaseExpiresInS = &ttl
	}
	return st
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) { s.code = code; s.ResponseWriter.WriteHeader(code) }

// namesModelFiles: the launch names a model file (files, {file:<rel>}) or
// the models folder ({models}), which a push node cannot give it.
func namesModelFiles(g *agentproto.GenericSpec) bool {
	if len(g.Files) > 0 {
		return true
	}
	texts := append([]string(nil), g.Args...)
	for _, v := range g.Env {
		texts = append(texts, v)
	}
	for _, t := range texts {
		u, _ := placeholder.Scan(t)
		if len(u.Files) > 0 || strings.Contains(t, "{"+placeholder.Models+"}") {
			return true
		}
	}
	return false
}

// streamChat writes a streamed chat answer: tokens content events tokenMS
// apart, a usage event (prompt 300 tokens, cached of them reused,
// completion tokens; no rates) and [DONE].
// streamPromptTokens is the prompt every streamed answer reports (the
// e2e derived-rates test reads it back as tokens_in).
const streamPromptTokens = 300

func streamChat(w http.ResponseWriter, engine string, tokens, tokenMS, cached int, includeUsage bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	for i := 0; i < tokens; i++ {
		if i > 0 && tokenMS > 0 {
			time.Sleep(time.Duration(tokenMS) * time.Millisecond)
		}
		send(map[string]any{"object": "chat.completion.chunk", "model": engine,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "tok "}}}})
	}
	last := map[string]any{"object": "chat.completion.chunk", "model": engine, "choices": []any{},
		"usage": map[string]any{"prompt_tokens": streamPromptTokens, "completion_tokens": tokens, "total_tokens": streamPromptTokens + tokens,
			"prompt_tokens_details": map[string]any{"cached_tokens": cached}}}
	if includeUsage {
		last["fake_include_usage"] = true
	}
	send(last)
	io.WriteString(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}
