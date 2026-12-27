//go:build dockerit

// Command dockere2e is a fake Potluck and a driver for the real
// potluck-agent running in a container (build tag dockerit, so it is not
// part of any normal build). It serves registration, heartbeats and two
// engine sets from the engine store routes, then launches a generic program
// engine and a generic container engine on the agent and checks the
// contract's promises: state, port, a request through the per-launch key,
// lease expiry, stop, and that the key is nowhere the agent reports.
//
//	go run -tags dockerit ./cmd/potluck-fake-agents/dockere2e \
//	    --listen 127.0.0.1:18080 --agent 127.0.0.1:50060 --image busybox@sha256:... \
//	    --socket /var/run/docker.sock
//
// It prints one PASS or FAIL line per check and exits 1 on any FAIL. It
// builds a tiny static Go HTTP server (the program engine) with the Go
// toolchain it runs under.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

const tinySrc = `package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "")
	keyFile := flag.String("key-file", "", "")
	flag.String("tag", "", "")
	flag.Parse()
	b, err := os.ReadFile(*keyFile)
	if err != nil {
		fmt.Println("no key file:", err)
		os.Exit(3)
	}
	key := strings.TrimSpace(string(b))
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	http.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "no key", 401)
			return
		}
		fmt.Fprint(w, "pong")
	})
	fmt.Println("tiny engine listening on", *listen)
	fmt.Println(http.ListenAndServe(*listen, nil))
	os.Exit(1)
}
`

var nodeHost = "127.0.0.1"

var (
	fails int
	mu    sync.Mutex
	beats []agentproto.Heartbeat
	regs  []agentproto.RegisterRequest
)

func check(ok bool, format string, a ...any) {
	if ok {
		fmt.Printf("PASS %s\n", fmt.Sprintf(format, a...))
		return
	}
	fails++
	fmt.Printf("FAIL %s\n", fmt.Sprintf(format, a...))
}

func must(err error) {
	if err != nil {
		fmt.Println("FATAL:", err)
		os.Exit(2)
	}
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func main() {
	listen := flag.String("listen", "127.0.0.1:18080", "fake Potluck address")
	agent := flag.String("agent", "127.0.0.1:50060", "agent API address")
	image := flag.String("image", "", "container image by digest")
	socket := flag.String("socket", "/var/run/docker.sock", "docker socket")
	platform := flag.String("platform", "linux-amd64-vulkan", "platform the fake Potluck gives the agent")
	skipContainer := flag.Bool("skip-container", false, "program engine only")
	vllm := flag.String("vllm", "", "run only the vLLM check, with this image by digest (needs a GPU on the node)")
	vllmShm := flag.Int64("vllm-shm-mib", 0, "shm_mib of the vLLM launch (0: not sent)")
	keyvis := flag.Bool("keyvis", false, "also launch a program with {key} on its command line and wait 15 s (to look at the process list)")
	hostpaths := flag.Int("hostpaths", 0, "1: the agent runs in a container with its model folder bound at --model-inner (another path than on the host): a container launch reads --model-rel through the host-side bind and the key written into it; then leaves an orphan and a decoy running. 2: after the agent was replaced, the orphan is swept and the decoy kept")
	modelInner := flag.String("model-inner", "/inner-models", "the agent's model folder inside its container (--hostpaths)")
	modelRel := flag.String("model-rel", "sub/m.gguf", "a model file under it (--hostpaths)")
	modelContent := flag.String("model-content", "", "the first line of that file (--hostpaths)")
	flag.Parse()

	// Build the tiny program engine.
	tmp, err := os.MkdirTemp("", "tiny")
	must(err)
	defer os.RemoveAll(tmp)
	os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module tiny\n\ngo 1.25\n"), 0o644)
	os.WriteFile(filepath.Join(tmp, "main.go"), []byte(tinySrc), 0o644)
	cmd := exec.Command("go", "build", "-o", filepath.Join(tmp, "serve"), ".")
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-buildvcs=false")
	out, err := cmd.CombinedOutput()
	if err != nil {
		must(fmt.Errorf("build tiny engine: %v: %s", err, out))
	}
	prog, _ := os.ReadFile(filepath.Join(tmp, "serve"))
	progMan, _ := json.Marshal(agentproto.EngineManifest{Schema: 1, Engine: "tiny", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Platforms: map[string]agentproto.EngineFileSet{*platform: {Files: []agentproto.EngineFile{
			{Path: "bin/serve", SHA256: sha(prog), Size: int64(len(prog)), Mode: "0755"}}}}})
	ctrMan, _ := json.Marshal(agentproto.EngineManifest{Schema: 1, Engine: "tinyc", Build: "b1", Runtime: agentproto.RuntimeContainer,
		Image: &agentproto.EngineImage{Ref: *image}})
	vllmMan, _ := json.Marshal(agentproto.EngineManifest{Schema: 1, Engine: "vllm", Build: "b1", Runtime: agentproto.RuntimeContainer,
		Image: &agentproto.EngineImage{Ref: *vllm}})
	filePath := agentproto.EngineFilePath("tiny", "b1", *platform, "bin/serve")

	mux := http.NewServeMux()
	mux.HandleFunc(agentproto.PathRegister, func(w http.ResponseWriter, r *http.Request) {
		var req agentproto.RegisterRequest
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		regs = append(regs, req)
		mu.Unlock()
		json.NewEncoder(w).Encode(agentproto.RegisterAnswer{Accepted: true, Release: agentproto.Release, Platform: *platform, HeartbeatEveryS: 1})
	})
	mux.HandleFunc("/api/pool/nodes/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/heartbeat") {
			var hb agentproto.Heartbeat
			json.NewDecoder(r.Body).Decode(&hb)
			mu.Lock()
			beats = append(beats, hb)
			mu.Unlock()
			json.NewEncoder(w).Encode(agentproto.HeartbeatAnswer{Release: agentproto.Release})
			return
		}
		w.WriteHeader(200)
		io.WriteString(w, `{"left":true}`)
	})
	mux.HandleFunc(agentproto.EngineManifestPath("tiny", "b1"), func(w http.ResponseWriter, r *http.Request) { w.Write(progMan) })
	mux.HandleFunc(agentproto.EngineManifestPath("vllm", "b1"), func(w http.ResponseWriter, r *http.Request) { w.Write(vllmMan) })
	mux.HandleFunc(agentproto.EngineManifestPath("tinyc", "b1"), func(w http.ResponseWriter, r *http.Request) { w.Write(ctrMan) })
	mux.HandleFunc(filePath, func(w http.ResponseWriter, r *http.Request) { w.Write(prog) })
	srv := &http.Server{Addr: *listen, Handler: logRequests(mux)}
	ln, err := net.Listen("tcp", *listen)
	must(err)
	go srv.Serve(ln)
	defer srv.Close()
	fmt.Println("fake Potluck on", *listen, "waiting for the agent to register")

	deadline := time.Now().Add(120 * time.Second)
	for {
		mu.Lock()
		n, nb := len(regs), len(beats)
		mu.Unlock()
		if n > 0 && nb > 0 {
			break
		}
		if time.Now().After(deadline) {
			must(fmt.Errorf("the agent did not register in 120 s"))
		}
		time.Sleep(500 * time.Millisecond)
	}
	mu.Lock()
	reg := regs[len(regs)-1]
	mu.Unlock()
	check(true, "agent registered: id=%s addr=%s install=%s capabilities=%v", reg.ID, reg.Addr, reg.Install, reg.Capabilities)
	check(reg.HasCapability(agentproto.CapGenericLaunch), "capability generic_launch advertised")
	hasContainer := reg.HasCapability(agentproto.CapContainerLaunch)
	if !*skipContainer {
		check(hasContainer, "capability container_launch advertised (socket mounted, switch on)")
	}

	nodeHost, _, _ = net.SplitHostPort(*agent)
	c := &client{agent: *agent}
	if *hostpaths != 0 {
		runHostPaths(c, reg, *image, *socket, *modelInner, *modelRel, *modelContent, *hostpaths)
		if fails > 0 {
			fmt.Printf("%d check(s) FAILED\n", fails)
			os.Exit(1)
		}
		fmt.Println("all checks passed")
		return
	}
	if *vllm != "" {
		runVLLM(c, *vllm, *vllmShm, *socket)
		if fails > 0 {
			fmt.Printf("%d check(s) FAILED\n", fails)
			os.Exit(1)
		}
		fmt.Println("all checks passed")
		return
	}
	runProgram(c, &mux2{}, *platform)
	if *keyvis {
		runKeyVis(c)
	}
	if !*skipContainer && hasContainer {
		runContainer(c, *image, *socket)
	}
	if fails > 0 {
		fmt.Printf("%d check(s) FAILED\n", fails)
		os.Exit(1)
	}
	fmt.Println("all checks passed")
}

type mux2 struct{}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/heartbeat") {
			fmt.Println("potluck <-", r.Method, r.URL.Path)
		}
		h.ServeHTTP(w, r)
	})
}

type client struct{ agent string }

func (c *client) do(method, path string, body any) (int, []byte) {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://"+c.agent+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (c *client) state() agentproto.LaunchState {
	_, b := c.do("GET", agentproto.PathLaunch, nil)
	var st agentproto.LaunchState
	json.Unmarshal(b, &st)
	return st
}

func (c *client) waitState(want string, d time.Duration) agentproto.LaunchState {
	end := time.Now().Add(d)
	var st agentproto.LaunchState
	for time.Now().Before(end) {
		st = c.state()
		if st.State == want {
			return st
		}
		time.Sleep(300 * time.Millisecond)
	}
	return st
}

func httpGet(url, bearer, basicUser string) (int, string) {
	req, _ := http.NewRequest("GET", url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if basicUser != "" {
		req.SetBasicAuth(basicUser, bearer)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func portOpen(port int) bool {
	cn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", nodeHost, port), time.Second)
	if err == nil {
		cn.Close()
		return true
	}
	return false
}

// keyNowhere checks the state, the launch log and the status the agent serves.
func keyNowhere(c *client, name, key string) {
	for _, p := range []string{agentproto.PathLaunch, agentproto.PathLaunchLog, agentproto.PathLaunchLog + "?since=0", agentproto.PathStatus} {
		code, b := c.do("GET", p, nil)
		check(!strings.Contains(string(b), key), "%s: the key is not in GET %s (HTTP %d, %d bytes)", name, p, code, len(b))
	}
	mu.Lock()
	hb, _ := json.Marshal(beats)
	rg, _ := json.Marshal(regs)
	mu.Unlock()
	check(!bytes.Contains(hb, []byte(key)) && !bytes.Contains(rg, []byte(key)), "%s: the key is not in a heartbeat or registration", name)
}

func launchReq(id string, g agentproto.GenericSpec) agentproto.LaunchRequest {
	return agentproto.LaunchRequest{LaunchID: id, Role: agentproto.RoleEngine, Release: agentproto.Release, Label: "dockere2e",
		LeaseTTLS: 8, MinMemAvailableMiB: 100, Generic: &g}
}

func runProgram(c *client, _ *mux2, platform string) {
	const key = "program-key-0123456789abcdef"
	req := launchReq("ln-prog1", agentproto.GenericSpec{Engine: "tiny", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Program: "bin/serve", Args: []string{"--listen", "{bind}:{port}", "--key-file", "{keyfile}"},
		HealthPath: "/health", ExpectRAMMiB: 50, APIKey: key})
	code, body := c.do("POST", agentproto.PathLaunch, req)
	check(code == 202, "program: POST /launch accepted (HTTP %d %.200s)", code, body)
	if code != 202 {
		return
	}
	st := c.waitState(agentproto.StateReady, 60*time.Second)
	check(st.State == agentproto.StateReady, "program: launch ready (state %s)", st.State)
	check(st.Role == agentproto.RoleEngine && st.Build == "b1" && st.Port >= 50100 && st.Port <= 50199, "program: role engine, build b1, port %d in range", st.Port)
	check(strings.Contains(strings.Join(st.Command, " "), "{keyfile}") || strings.Contains(strings.Join(st.Command, " "), ".key"), "program: command shown without key: %v", st.Command)
	code, b := httpGet(fmt.Sprintf("http://%s:%d/echo", nodeHost, st.Port), "", "")
	check(code == 401, "program: request without key refused (HTTP %d)", code)
	code, b = httpGet(fmt.Sprintf("http://%s:%d/echo", nodeHost, st.Port), key, "")
	check(code == 200 && b == "pong", "program: request with the per-launch key answered (HTTP %d %q)", code, b)
	keyNowhere(c, "program", key)
	time.Sleep(2 * time.Second)
	mu.Lock()
	var sets []agentproto.EngineSet
	if len(beats) > 0 {
		sets = beats[len(beats)-1].EngineSets
	}
	mu.Unlock()
	check(len(sets) == 1 && sets[0].Engine == "tiny", "program: engine_sets in the heartbeat: %v", sets)
	for i := 0; i < 3; i++ {
		code, _ = c.do("POST", "/launch/ln-prog1/lease", nil)
		time.Sleep(3 * time.Second)
	}
	check(code == 204, "program: lease renewed past the first TTL (HTTP %d)", code)
	check(c.state().State == agentproto.StateReady, "program: still ready while the lease is renewed")
	// Lease expiry.
	port := st.Port
	st = c.waitState(agentproto.StateExited, 40*time.Second)
	check(st.State == agentproto.StateExited && st.Exit != nil && st.Exit.Reason == agentproto.ExitLeaseExpired, "program: lease expiry ends the launch (state %s exit %+v)", st.State, st.Exit)
	time.Sleep(time.Second)
	check(!portOpen(port), "program: port %d closed after lease expiry", port)
	// Stop.
	req.LaunchID = "ln-prog2"
	code, body = c.do("POST", agentproto.PathLaunch, req)
	check(code == 202, "program 2: POST /launch accepted (HTTP %d %.200s)", code, body)
	st = c.waitState(agentproto.StateReady, 60*time.Second)
	check(st.State == agentproto.StateReady && portOpen(st.Port), "program 2: ready and port open (state %s port %d)", st.State, st.Port)
	port = st.Port
	code, body = c.do("DELETE", "/launch/ln-prog2", nil)
	check(code == 200, "program 2: DELETE accepted (HTTP %d %.200s)", code, body)
	st = c.waitState(agentproto.StateExited, 30*time.Second)
	check(st.Exit != nil && st.Exit.Reason == agentproto.ExitStopped, "program 2: stopped (exit %+v)", st.Exit)
	time.Sleep(time.Second)
	check(!portOpen(port), "program 2: port closed after DELETE")
	// Refusals through the real stack.
	req.LaunchID = "ln-prog3"
	req.Generic.Engine = "nothere"
	code, body = c.do("POST", agentproto.PathLaunch, req)
	check(code == 424 && strings.Contains(string(body), agentproto.ReasonEngineNotHeld), "program: unknown set refused engine_not_held (HTTP %d %.120s)", code, body)
	req.Generic.Engine = "tiny"
	req.Generic.Args = []string{"{nope}"}
	code, body = c.do("POST", agentproto.PathLaunch, req)
	check(code == 400 && strings.Contains(string(body), agentproto.ReasonBadPlaceholder), "program: bad placeholder refused (HTTP %d %.120s)", code, body)
}

func runContainer(c *client, image, socket string) {
	const key = "container-key-0123456789abcdef"
	eng := runner.NewDockerEngine(socket)
	script := `echo "/:plk:$(cat "$1")" > /tmp/h.conf; mkdir -p /www; echo pong > /www/echo; echo started-container; exec httpd -f -p "$2" -h /www -c /tmp/h.conf`
	req := launchReq("ln-ctr1", agentproto.GenericSpec{Engine: "tinyc", Build: "b1", Runtime: agentproto.RuntimeContainer, Image: image,
		Args: []string{"sh", "-c", script, "sh", "{keyfile}", "{port}"}, ExpectRAMMiB: 50, APIKey: key})
	code, body := c.do("POST", agentproto.PathLaunch, req)
	check(code == 202, "container: POST /launch accepted (HTTP %d %.300s)", code, body)
	if code != 202 {
		return
	}
	st := c.waitState(agentproto.StateReady, 90*time.Second)
	check(st.State == agentproto.StateReady, "container: launch ready on TCP accept (state %s)", st.State)
	in, err := eng.Inspect(context.Background(), "potluck-ln-ctr1")
	check(err == nil && in.Running && in.Labels[runner.LabelUnit] == "potluck-launch-ln-ctr1", "container: potluck-ln-ctr1 runs with the label (%+v %v)", in.Labels, err)
	var raw struct {
		HostConfig struct {
			Memory, MemorySwap int64
			PortBindings       map[string][]struct{ HostIp, HostPort string }
		}
		Config struct{ Cmd, Env []string }
	}
	rb := dockerGet(socket, "/containers/potluck-ln-ctr1/json")
	json.Unmarshal(rb, &raw)
	check(raw.HostConfig.Memory == (50+1024)<<20 && raw.HostConfig.MemorySwap == raw.HostConfig.Memory, "container: hard memory limit %d MiB, swap equal", raw.HostConfig.Memory>>20)
	check(len(raw.HostConfig.PortBindings) == 1, "container: one published port %v", raw.HostConfig.PortBindings)
	check(!strings.Contains(string(rb), key), "container: the key is not in docker inspect (the key file is mounted)")
	code, b := httpGet(fmt.Sprintf("http://%s:%d/echo", nodeHost, st.Port), "wrong-key", "plk")
	check(code == 401, "container: wrong key refused (HTTP %d)", code)
	code, b = httpGet(fmt.Sprintf("http://%s:%d/echo", nodeHost, st.Port), key, "plk")
	check(code == 200 && b == "pong", "container: request with the per-launch key answered (HTTP %d %q)", code, b)
	_, lg := c.do("GET", agentproto.PathLaunchLog, nil)
	check(strings.Contains(string(lg), "started-container"), "container: container output relayed to the launch log")
	keyNowhere(c, "container", key)
	// Lease expiry.
	port := st.Port
	st = c.waitState(agentproto.StateExited, 40*time.Second)
	check(st.State == agentproto.StateExited && st.Exit != nil && st.Exit.Reason == agentproto.ExitLeaseExpired, "container: lease expiry ends the launch (state %s exit %+v)", st.State, st.Exit)
	time.Sleep(time.Second)
	_, err = eng.Inspect(context.Background(), "potluck-ln-ctr1")
	check(err != nil, "container: removed after lease expiry (inspect: %v)", err)
	check(!portOpen(port), "container: port closed after lease expiry")
	// DELETE.
	req.LaunchID = "ln-ctr2"
	code, body = c.do("POST", agentproto.PathLaunch, req)
	check(code == 202, "container 2: POST /launch accepted (HTTP %d %.300s)", code, body)
	st = c.waitState(agentproto.StateReady, 90*time.Second)
	check(st.State == agentproto.StateReady, "container 2: ready (state %s)", st.State)
	code, body = c.do("DELETE", "/launch/ln-ctr2", nil)
	check(code == 200, "container 2: DELETE accepted (HTTP %d %.200s)", code, body)
	st = c.waitState(agentproto.StateExited, 30*time.Second)
	check(st.Exit != nil && st.Exit.Reason == agentproto.ExitStopped, "container 2: stopped (exit %+v)", st.Exit)
	_, err = eng.Inspect(context.Background(), "potluck-ln-ctr2")
	check(err != nil, "container 2: gone after DELETE (inspect: %v)", err)
	// A tag is refused by the agent.
	req.LaunchID = "ln-ctr3"
	req.Generic.Image = "busybox:1.37"
	code, body = c.do("POST", agentproto.PathLaunch, req)
	check(code == 400, "container: an image by tag is refused (HTTP %d %.160s)", code, body)
}

func dockerGet(socket, path string) []byte {
	eng := runner.NewDockerEngine(socket)
	resp, err := eng.HTTP.Get("http://docker/v1.41" + path)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return b
}

var _ = url.PathEscape

// runKeyVis starts a program with {key} on its command line and leaves it up
// for 15 s so that the caller can look at the node's process list.
func runKeyVis(c *client) {
	const key = "visible-key-0123456789abcdef"
	req := launchReq("ln-vis", agentproto.GenericSpec{Engine: "tiny", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Program: "bin/serve", Args: []string{"--listen", "{bind}:{port}", "--key-file", "{keyfile}", "--tag", "{key}"},
		HealthPath: "/health", ExpectRAMMiB: 50, APIKey: key})
	code, body := c.do("POST", agentproto.PathLaunch, req)
	check(code == 202, "keyvis: POST /launch accepted (HTTP %d %.100s)", code, body)
	st := c.waitState(agentproto.StateReady, 30*time.Second)
	check(strings.Contains(strings.Join(st.Command, " "), "--tag {key}"), "keyvis: state shows {key} unexpanded: %v", st.Command)
	keyNowhere(c, "keyvis", key)
	fmt.Println("KEYVIS-LAUNCHED")
	time.Sleep(15 * time.Second)
	c.do("DELETE", "/launch/ln-vis", nil)
	c.waitState(agentproto.StateExited, 20*time.Second)
}

// runVLLM launches vLLM (a container engine on the GPU) and asks it for a
// chat completion with the per-launch key.
func runVLLM(c *client, image string, shmMiB int64, socket string) {
	const key = "vllm-key-0123456789abcdef"
	eng := runner.NewDockerEngine(socket)
	g := agentproto.GenericSpec{Engine: "vllm", Build: "b1", Runtime: agentproto.RuntimeContainer, Image: image,
		Args: []string{"--model", "TinyLlama/TinyLlama-1.1B-Chat-v1.0", "--served-model-name", "tinyllama",
			"--gpu-memory-utilization", "0.5", "--max-model-len", "2048", "--enforce-eager", "--port", "{port}"},
		Env: map[string]string{"VLLM_API_KEY": "{key}"}, HealthPath: "/health", ExpectRAMMiB: 5000, ExpectMiB: 4200,
		ShmMiB: shmMiB, APIKey: key}
	req := launchReq("ln-vllm", g)
	req.LeaseTTLS = 20
	t0 := time.Now()
	code, body := c.do("POST", agentproto.PathLaunch, req)
	check(code == 202, "vllm: POST /launch accepted after %.1fs (HTTP %d %.300s)", time.Since(t0).Seconds(), code, body)
	if code != 202 {
		return
	}
	stop := make(chan struct{})
	go func() { // the lease, renewed as Potluck would
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Second):
				c.do("POST", "/launch/ln-vllm/lease", nil)
			}
		}
	}()
	defer close(stop)
	var st agentproto.LaunchState
	end := time.Now().Add(15 * time.Minute)
	for time.Now().Before(end) {
		st = c.state()
		if st.State == agentproto.StateReady || st.State == agentproto.StateExited {
			break
		}
		time.Sleep(2 * time.Second)
	}
	check(st.State == agentproto.StateReady, "vllm: ready after %.0fs (state %s, port %d, exit %+v)", time.Since(t0).Seconds(), st.State, st.Port, st.Exit)
	if st.State != agentproto.StateReady {
		_, lg := c.do("GET", agentproto.PathLaunchLog, nil)
		fmt.Printf("---- launch log tail\n%s\n", tail(string(lg), 3000))
		return
	}
	rb := dockerGet(socket, "/containers/potluck-ln-vllm/json")
	var raw struct {
		HostConfig struct {
			Memory, MemorySwap, ShmSize int64
			IpcMode                     string
			DeviceRequests              []struct{ Driver string }
		}
	}
	json.Unmarshal(rb, &raw)
	fmt.Printf("INFO vllm: memory limit %d MiB, swap %d MiB, shm %d MiB, ipc %q, devices %v\n", raw.HostConfig.Memory>>20,
		raw.HostConfig.MemorySwap>>20, raw.HostConfig.ShmSize>>20, raw.HostConfig.IpcMode, raw.HostConfig.DeviceRequests)
	check(raw.HostConfig.Memory == (5000+1024)<<20, "vllm: hard memory limit %d MiB", raw.HostConfig.Memory>>20)
	check(len(raw.HostConfig.DeviceRequests) == 1 && raw.HostConfig.DeviceRequests[0].Driver == "nvidia", "vllm: GPU requested from the nvidia runtime")
	fmt.Printf("INFO vllm: the key is in docker inspect (VLLM_API_KEY={key} was asked for as an env value): %v\n", strings.Contains(string(rb), key))
	check(shmMiB == 0 || raw.HostConfig.ShmSize == shmMiB<<20, "vllm: /dev/shm is %d MiB (asked %d)", raw.HostConfig.ShmSize>>20, shmMiB)
	hu := fmt.Sprintf("http://%s:%d", nodeHost, st.Port)
	code, _ = httpGet(hu+"/health", "", "")
	check(code == 200, "vllm: /health open without a key (HTTP %d)", code)
	code, _ = httpGet(hu+"/v1/models", "", "")
	check(code == 401, "vllm: /v1/models without the key refused (HTTP %d)", code)
	payload := `{"model":"tinyllama","messages":[{"role":"user","content":"Say hello in five words."}],"max_tokens":24,"temperature":0}`
	for _, withKey := range []bool{false, true} {
		req, _ := http.NewRequest("POST", hu+"/v1/chat/completions", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if withKey {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		t1 := time.Now()
		resp, err := (&http.Client{Timeout: 120 * time.Second}).Do(req)
		if err != nil {
			check(false, "vllm: chat completion (key=%v): %v", withKey, err)
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !withKey {
			check(resp.StatusCode == 401, "vllm: chat completion without the key refused (HTTP %d)", resp.StatusCode)
			continue
		}
		var out struct {
			Choices []struct{ Message struct{ Content string } }
		}
		json.Unmarshal(b, &out)
		ok := resp.StatusCode == 200 && len(out.Choices) == 1 && strings.TrimSpace(out.Choices[0].Message.Content) != ""
		check(ok, "vllm: chat completion with the key answered in %.1fs (HTTP %d): %.200s", time.Since(t1).Seconds(), resp.StatusCode, b)
	}
	var stats struct {
		MemoryStats struct {
			Usage, Limit int64
			Stats        map[string]int64
		} `json:"memory_stats"`
	}
	json.Unmarshal(dockerGet(socket, "/containers/potluck-ln-vllm/stats?stream=false"), &stats)
	fmt.Printf("INFO vllm: container memory usage %d MiB (cache %d MiB) of limit %d MiB\n", stats.MemoryStats.Usage>>20, stats.MemoryStats.Stats["file"]>>20, stats.MemoryStats.Limit>>20)
	// What the container holds, as the daemon sees it.
	if o, err := exec.Command("nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader").Output(); err == nil {
		fmt.Printf("INFO vllm: GPU memory in use (nvidia-smi inside this container): %s", o)
	}
	keyNowhere(c, "vllm", key)
	_, lg := c.do("GET", agentproto.PathLaunchLog, nil)
	fmt.Printf("---- launch log tail\n%s\n", tail(string(lg), 1200))
	code, body = c.do("DELETE", "/launch/ln-vllm", nil)
	check(code == 200, "vllm: DELETE accepted (HTTP %d)", code)
	st = c.waitState(agentproto.StateExited, 60*time.Second)
	check(st.Exit != nil && st.Exit.Reason == agentproto.ExitStopped, "vllm: stopped (exit %+v)", st.Exit)
	_, err := eng.Inspect(context.Background(), "potluck-ln-vllm")
	check(err != nil, "vllm: container gone after DELETE (inspect: %v)", err)
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
