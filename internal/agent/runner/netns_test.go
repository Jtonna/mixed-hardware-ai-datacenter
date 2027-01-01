package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const selfMode = "container:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// In the shared namespace mode the create body joins the agent's network
// namespace and publishes nothing, even when a caller passes ports; GPU,
// memory, shm, binds and labels are as in publish mode.
func TestCreateBodySharedNetns(t *testing.T) {
	s := publishSpec()
	s.NetworkMode = selfMode
	b, err := json.Marshal(CreateBody(s))
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	for _, absent := range []string{"PortBindings", "ExposedPorts", "HostIp", "198.51.100.7"} {
		if strings.Contains(body, absent) {
			t.Errorf("body holds %s: %s", absent, body)
		}
	}
	for _, want := range []string{`"NetworkMode":"` + selfMode + `"`,
		`"DeviceRequests":[{"Driver":"nvidia","Count":-1,"Capabilities":[["gpu"]]}]`,
		`"Memory":6316621824,"MemorySwap":6316621824`, `"ShmSize":1073741824`, `"Binds":["/srv/models:/srv/models:ro"]`,
		`"potluck.launch_unit":"potluck-ln-g1"`, `"Init":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %s: %s", want, body)
		}
	}
	// Publish mode sends no NetworkMode at all (the golden holds the rest).
	b, _ = json.Marshal(CreateBody(publishSpec()))
	if strings.Contains(string(b), "NetworkMode") {
		t.Fatalf("publish mode sends a NetworkMode: %s", b)
	}
}

// The runner refuses a spec that asks for both (a caller bug), and passes
// the mode through to the engine.
func TestContainerStartNetworkMode(t *testing.T) {
	e := newFakeEngine()
	c := NewContainer(e, true, nil)
	s := cspec(t.TempDir(), "potluck-launch-ln-n1")
	s.NetworkMode = selfMode
	if _, err := c.Start(context.Background(), s); err == nil || !strings.Contains(err.Error(), "publishes nothing") {
		t.Fatalf("ports with a network mode: %v", err)
	}
	if len(e.created) != 0 {
		t.Fatal("a container was created")
	}
	s.Ports, s.BindAddr = nil, ""
	p, err := c.Start(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	got := e.created[0]
	if got.NetworkMode != selfMode || len(got.Ports) != 0 || got.BindAddr != "" || !got.GPU || got.MemoryBytes != 2<<30 {
		t.Fatalf("%+v", got)
	}
	_ = c.Stop(context.Background(), s.Unit)
	waitDone(t, p)
}

// After an agent restart in the shared namespace mode, an engine container
// still running is in the namespace of the agent container's earlier run:
// nothing can reach it. Adopt removes it and the launch ends unknown; the
// publish mode keeps adopting as before.
func TestContainerAdoptInSharedNetnsRemoves(t *testing.T) {
	for _, mode := range []string{selfMode, ""} {
		e := newFakeEngine()
		dir := t.TempDir()
		prev := cspec(dir, "potluck-launch-ln-n2")
		id, err := e.Create(context.Background(), ContainerSpec{Name: ContainerName(prev.Unit), Image: prev.Image,
			Labels: map[string]string{LabelUnit: prev.Unit}, MemoryBytes: prev.MemoryLimitBytes, NetworkMode: mode})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Start(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		c := NewContainer(e, true, nil)
		c.NetworkMode = mode
		p, err := c.Adopt(context.Background(), prev.Unit, prev.ExitPath)
		if err != nil || p == nil {
			t.Fatalf("mode %q: %v %v", mode, p, err)
		}
		if mode == "" {
			if _, err := e.Inspect(context.Background(), id); err != nil {
				t.Fatal("publish mode: the adopted container was removed")
			}
			_ = c.Stop(context.Background(), prev.Unit)
			waitDone(t, p)
			continue
		}
		ex := waitDone(t, p)
		if ex.Known {
			t.Fatalf("exit %+v, want unknown", ex)
		}
		if _, err := e.Inspect(context.Background(), id); !errors.Is(err, ErrNoContainer) {
			t.Fatal("the container in the old namespace is still there")
		}
		if len(e.kills) == 0 || !strings.HasSuffix(e.kills[0], ":KILL") {
			t.Fatalf("kills %v", e.kills)
		}
	}
}
