package agent

import (
	"errors"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// --container-network self: the agent finds its own container and every
// container launch joins its namespace; when it cannot find it,
// container_launch is never advertised, even with an engine that answers.
// Publish (the default) sets no network mode.
func TestContainerNetworkSelf(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	e := newTenvWith(t, func(o *Options, d *Deps) {
		o.ContainerLaunch, o.ContainerNetwork, d.ContainerEngine = true, ContainerNetworkSelf, &pingEngine{}
		d.OwnContainerID = func() (string, error) { return id, nil }
	})
	if e.a.Container.NetworkMode != "container:"+id {
		t.Fatalf("network mode %q", e.a.Container.NetworkMode)
	}
	if !hasCap(e.a, agentproto.CapContainerLaunch) {
		t.Fatal("container_launch not advertised in self mode")
	}

	e = newTenvWith(t, func(o *Options, d *Deps) {
		o.ContainerLaunch, o.ContainerNetwork, d.ContainerEngine = true, ContainerNetworkSelf, &pingEngine{}
		d.OwnContainerID = func() (string, error) { return "", errors.New("not a Docker container") }
	})
	if hasCap(e.a, agentproto.CapContainerLaunch) {
		t.Fatal("container_launch advertised without the agent's own container")
	}
	if e.a.Container.NetworkMode != "" {
		t.Fatalf("network mode %q", e.a.Container.NetworkMode)
	}

	for _, mode := range []string{"", ContainerNetworkPublish} {
		e = newTenvWith(t, func(o *Options, d *Deps) {
			o.ContainerLaunch, o.ContainerNetwork, d.ContainerEngine = true, mode, &pingEngine{}
			d.OwnContainerID = func() (string, error) { t.Fatal("publish mode looked for its container"); return "", nil }
		})
		if e.a.Container.NetworkMode != "" || !hasCap(e.a, agentproto.CapContainerLaunch) {
			t.Fatalf("mode %q: network mode %q", mode, e.a.Container.NetworkMode)
		}
	}
}

func TestCheckContainerNetwork(t *testing.T) {
	for _, c := range []struct {
		mode, ip string
		ok       bool
	}{{"", "", true}, {"publish", "0.0.0.0", true}, {"self", "", true}, {"self", "127.0.0.1", false}, {"bridge", "", false}} {
		if err := CheckContainerNetwork(c.mode, c.ip); (err == nil) != c.ok {
			t.Errorf("%q %q: %v", c.mode, c.ip, err)
		}
	}
}
