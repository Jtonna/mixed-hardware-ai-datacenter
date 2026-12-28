package launch

import (
	"context"
	"sync"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

const testNetMode = "container:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// --container-network self: a container launch joins the agent's own
// namespace and publishes nothing; the port is still one of the agent's
// range, checked free in that namespace (the node's address and 0.0.0.0,
// never a publish address), and readiness is asked at the node's address.
// GPU, memory limit and key file are as in publish mode.
func TestGenericContainerSharedNetns(t *testing.T) {
	for _, mode := range []string{testNetMode, ""} {
		g := newGeneric(t, false)
		g.env.cfg.ContainerNetworkMode = mode
		g.env.cfg.ContainerPublishIP = "203.0.113.9" // ignored in the shared namespace
		var mu sync.Mutex
		var asked []string
		g.portBusy = func(addr string, port int) error {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, addr)
			return nil
		}
		g.m = g.newManager(g.ctr)
		g.run()
		r := engineReq("ln-n1")
		r.Generic.Engine, r.Generic.Build, r.Generic.Runtime, r.Generic.Program, r.Generic.Image = "ctr", "c1", agentproto.RuntimeContainer, "", testImage
		r.Generic.Args = []string{"--host", "{bind}", "--port", "{port}", "--api-key-file", "{keyfile}"}
		r.Generic.Files = nil
		st, ref := g.m.Start(context.Background(), r)
		if ref != nil {
			t.Fatal(ref)
		}
		sp := g.ctr.lastSpec()
		mu.Lock()
		addrs := append([]string(nil), asked...)
		mu.Unlock()
		publishAsked := false
		for _, a := range addrs {
			if a == "203.0.113.9" {
				publishAsked = true
			}
		}
		if mode != "" {
			if sp.NetworkMode != mode || len(sp.Ports) != 0 || sp.BindAddr != "" {
				t.Fatalf("shared netns spec %+v", sp)
			}
			if publishAsked {
				t.Fatalf("the publish address was checked in the shared namespace: %v", addrs)
			}
		} else {
			// Publish mode exactly as before the flag.
			if sp.NetworkMode != "" || len(sp.Ports) != 1 || sp.Ports[0] != st.Port || sp.BindAddr != "203.0.113.9" {
				t.Fatalf("publish spec %+v", sp)
			}
			if !publishAsked {
				t.Fatalf("publish mode did not check the publish address: %v", addrs)
			}
		}
		if st.Port < 50100 || st.Port > 50109 || sp.Args[1] != "0.0.0.0" || sp.Args[3] == "{port}" {
			t.Fatalf("port %d args %v", st.Port, sp.Args)
		}
		if !sp.GPU || sp.MemoryLimitBytes <= 0 || len(sp.Files) != 1 || sp.Args[5] != ContainerKeyPath {
			t.Fatalf("%+v", sp)
		}
	}
}
