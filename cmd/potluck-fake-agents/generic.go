package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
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
// launch state shows {key}, never the key. Engine sets are not fetched and
// the heartbeat carries no engine_sets (the fake agent sends it).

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
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+health, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			writeJSON(w, 401, map[string]any{"error": map[string]any{"message": "Invalid API Key"}})
			return
		}
		writeJSON(w, 200, map[string]any{"fake_engine": g.Engine, "build": g.Build, "path": r.URL.Path})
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
	c.srv.Close()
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
