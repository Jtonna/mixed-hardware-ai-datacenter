package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/release"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/fakeagent"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/ports"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// The nodes of the real server: one in-process fake agent per machine that is
// not the scheduler's own, registering with the real pool.
//
// Every fake agent listens on 127.0.0.1 and registers under the address of
// fixtures.go, which is what the pages show: a small server in front of the
// real one writes that address into the registration, and the pool's dialer
// (dial) maps it back to the agent's listener. Nothing off this machine is
// ever dialled.
type fakeNodes struct {
	agents []*fakeagent.Agent
	addr   map[string]string // agent id -> the address it registers with
	to     map[string]string // that address with the agent port -> its listener
	front  *http.Server      // the registration rewrite
}

// fakeRelease writes the program release the pool serves to its nodes.
func fakeRelease(tb *tbShim, dir string) (*release.Release, error) {
	files := map[string][]byte{"llama-server": []byte("L"), "rpc-server": []byte("R")}
	root := progtree.Write(tb, filepath.Join(dir, "programs"), progtree.Tree{Release: agentproto.Release, Llama: "a01665d30",
		Folders: map[string]map[string][]byte{
			"agent":              {"potluck-agent-linux-amd64": []byte("AGENT")},
			"linux-amd64-vulkan": files,
			"linux-amd64-cuda":   files,
		}})
	return release.Load(root, agentproto.Release)
}

// newFakeNodes makes the agents (not yet started) for the machines of
// agentHosts. floorMiB is the watchdog floor the pool keeps free on a
// shared-memory node: such a node reports that much more than its free figure.
func newFakeNodes(floorMiB int) (*fakeNodes, error) {
	f := &fakeNodes{addr: map[string]string{}, to: map[string]string{}}
	for _, n := range agentHosts {
		port, err := ports.FreeOn("127.0.0.1")
		if err != nil {
			return nil, err
		}
		worker, err := ports.FreeOn("127.0.0.1")
		if err != nil {
			return nil, err
		}
		a := &fakeagent.Agent{ID: n.ID, Name: n.Host, Addr: "127.0.0.1", AgentPort: port, WorkerPort: worker,
			MemTotalMiB: 16384, HeartbeatEvery: time.Second}
		vendor, gpu, backend, free, shared := "amd", "AMD integrated GPU", agentproto.BackendVulkan, int64(n.TotalMiB), true
		a.MemAvail = free + int64(floorMiB)
		if n.ID == laptop.ID { // a card of its own, 0.4 GiB of it used
			vendor, gpu, backend, free, shared = "nvidia", "NVIDIA GeForce RTX 3070 Ti", agentproto.BackendCUDA, 7782, false
			a.MemAvail = 12288
		}
		a.Backends = []string{backend}
		a.GPUs = []agentproto.GPU{{Vendor: vendor, Model: gpu, Integrated: shared}}
		a.Devices = []agentproto.Device{{Name: gpu, Backend: backend, TotalMiB: int64(n.TotalMiB), FreeMiB: free, SharesSystemMemory: shared}}
		f.agents = append(f.agents, a)
		f.addr[n.ID] = n.IP
		f.to[net.JoinHostPort(n.IP, fmt.Sprint(agentproto.PortAgent))] = net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
	}
	return f, nil
}

// dial is the pool's dialer: it reaches the fake agents and nothing else.
func (f *fakeNodes) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	to, ok := f.to[addr]
	if !ok {
		return nil, fmt.Errorf("devcluster: no fake node at %s", addr)
	}
	return (&net.Dialer{}).DialContext(ctx, network, to)
}

// start starts the agents; they register with the real server behind root.
func (f *fakeNodes) start(root http.Handler) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	f.front = &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == agentproto.PathRegister {
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			id, _ := req["id"].(string)
			req["addr"] = f.addr[id]
			b, _ := json.Marshal(req)
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
		}
		root.ServeHTTP(w, r)
	})}
	go f.front.Serve(ln)
	for _, a := range f.agents {
		a.Potluck = "http://" + ln.Addr().String()
		if err := a.Start(); err != nil {
			return fmt.Errorf("the fake node %s: %w", a.Name, err)
		}
	}
	return nil
}

// close stops the agents that were started and the server in front.
func (f *fakeNodes) close() {
	for _, a := range f.agents {
		a.Close()
	}
	if f.front != nil {
		f.front.Close()
	}
}
