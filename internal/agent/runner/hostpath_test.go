package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const ownID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// A Docker container's mountinfo: overlay root, the bind of /models, a named
// volume, a tmpfs and the three files Docker binds from containers/<id>/.
var mountinfo = `1001 980 0:300 / / rw,relatime master:500 - overlay overlay rw,lowerdir=/x
1002 1001 0:310 / /proc rw,nosuid - proc proc rw
1010 1001 8:1 /home/user/models /models ro,relatime - ext4 /dev/sda1 rw
1011 1001 8:1 /var/lib/docker/volumes/potluck-agent-data/_data /var/lib/potluck-agent rw - ext4 /dev/sda1 rw
1012 1001 0:320 / /run/potluck rw - tmpfs tmpfs rw
1013 1001 8:1 /var/lib/docker/containers/` + ownID + `/resolv.conf /etc/resolv.conf rw - ext4 /dev/sda1 rw
1014 1001 8:1 /var/lib/docker/containers/` + ownID + `/hostname /etc/hostname rw - ext4 /dev/sda1 rw
1015 1001 8:1 /var/lib/docker/containers/` + ownID + `/hosts /etc/hosts rw - ext4 /dev/sda1 rw
`

func writeMountinfo(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "mountinfo")
	os.WriteFile(p, []byte(body), 0o644)
	return p
}

func TestOwnContainerID(t *testing.T) {
	id, err := OwnContainerID(writeMountinfo(t, mountinfo))
	if err != nil || id != ownID {
		t.Fatal(id, err)
	}
	if _, err := OwnContainerID(writeMountinfo(t, "1 0 8:1 / / rw - ext4 /dev/sda1 rw\n")); err == nil {
		t.Fatal("a host's mountinfo has no container id")
	}
}

func TestHostPaths(t *testing.T) {
	asked := ""
	h := &HostPaths{InContainer: true, MountInfo: writeMountinfo(t, mountinfo),
		Map: []PathPair{{Inner: "/models/special", Outer: "/mnt/fast"}},
		Mounts: func(_ context.Context, id string) ([]MountPoint, error) {
			asked = id
			return []MountPoint{
				{Type: "bind", Source: "/home/user/models", Destination: "/models"},
				{Type: "volume", Name: "potluck-agent-data", Source: "/var/lib/docker/volumes/potluck-agent-data/_data", Destination: "/var/lib/potluck-agent"},
				{Type: "tmpfs", Destination: "/run/potluck"},
			}, nil
		}}
	ctx := context.Background()
	for in, want := range map[string]string{
		"/models":                        "/home/user/models",
		"/models/flux/a.gguf":            "/home/user/models/flux/a.gguf",
		"/models/special/x":              "/mnt/fast/x", // the explicit map first
		"/var/lib/potluck-agent/engines": "/var/lib/docker/volumes/potluck-agent-data/_data/engines",
	} {
		got, err := h.HostPath(ctx, in)
		if err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
	if asked != ownID {
		t.Fatal("asked for", asked)
	}
	for in, want := range map[string]string{
		"/run/potluck/launch/ln-1.key": "tmpfs mount",
		"/srv/elsewhere":               "on no bind mount or volume",
		"/modelsX":                     "on no bind mount or volume",
	} {
		if _, err := h.HostPath(ctx, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
	// Outside a container a path is its own host path.
	out := &HostPaths{}
	if got, _ := out.HostPath(ctx, "/models"); got != "/models" {
		t.Fatal(got)
	}
	var none *HostPaths
	if got, _ := none.HostPath(ctx, "/models"); got != "/models" {
		t.Fatal(got)
	}
	// In a container whose mounts cannot be read, only the map works.
	blind := &HostPaths{InContainer: true, MountInfo: writeMountinfo(t, mountinfo), Map: []PathPair{{Inner: "/models", Outer: "/srv/m"}},
		Mounts: func(context.Context, string) ([]MountPoint, error) { return nil, errors.New("permission denied") }}
	if got, err := blind.HostPath(ctx, "/models/a"); err != nil || got != "/srv/m/a" {
		t.Fatal(got, err)
	}
	if _, err := blind.HostPath(ctx, "/data/x"); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatal(err)
	}
}

func TestParsePathPair(t *testing.T) {
	p, err := ParsePathPair("/models/=/srv/models")
	if err != nil || p != (PathPair{Inner: "/models", Outer: "/srv/models"}) {
		t.Fatal(p, err)
	}
	for _, bad := range []string{"/models", "models=/srv", "/models=srv", ""} {
		if _, err := ParsePathPair(bad); err == nil {
			t.Error(bad)
		}
	}
}

// Sweep removes this node's containers that no launch names, and never
// another node's, a foreign one, the kept one or one this process watches.
func TestContainerSweep(t *testing.T) {
	e := newFakeEngine()
	c := NewContainer(e, false, nil)
	if _, err := c.Sweep(context.Background(), ""); err == nil {
		t.Fatal("no sweep before the node is known")
	}
	c.SetNode("node-a")
	dir := t.TempDir()
	// A container this process started and watches.
	p, err := c.Start(context.Background(), cspec(dir, "potluck-launch-live"))
	if err != nil {
		t.Fatal(err)
	}
	if got := e.created[0].Labels[LabelNode]; got != "node-a" {
		t.Fatal("node label", got)
	}
	add := func(unit, node string, running bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.next++
		id := "o" + unit
		l := map[string]string{LabelUnit: unit}
		if node != "" {
			l[LabelNode] = node
		}
		e.cs[id] = &fakeCtr{st: ContainerState{ID: id, Name: ContainerName(unit), Labels: l, Running: running}, done: make(chan struct{})}
	}
	add("potluck-launch-orphan", "node-a", true)
	add("potluck-launch-stopped", "node-a", false)
	add("potluck-launch-kept", "node-a", true)
	add("potluck-launch-other", "node-b", true)
	add("potluck-launch-old", "", true)
	e.addForeign("potluck-something")
	units, _ := c.List(context.Background(), "potluck-launch-")
	if strings.Join(sortedCopy(units), ",") != "potluck-launch-kept,potluck-launch-live,potluck-launch-orphan" {
		t.Fatal("list sees only this node's running containers:", units)
	}
	removed, err := c.Sweep(context.Background(), "potluck-launch-kept")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(sortedCopy(removed), ",") != "potluck-launch-orphan,potluck-launch-stopped" {
		t.Fatal(removed)
	}
	for _, name := range []string{"potluck-kept", "potluck-other", "potluck-old", "potluck-something", "potluck-live"} {
		if _, err := e.Inspect(context.Background(), name); err != nil {
			t.Errorf("%s was removed", name)
		}
	}
	select {
	case <-p.Done():
		t.Fatal("the watched launch ended")
	default:
	}
	c.Stop(context.Background(), "potluck-launch-live")
	waitDone(t, p)
}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// Docker Desktop on Windows reports a bind's source as the Windows path.
func TestHostPathsDesktopSource(t *testing.T) {
	h := &HostPaths{InContainer: true, MountInfo: writeMountinfo(t, mountinfo),
		Mounts: func(context.Context, string) ([]MountPoint, error) {
			return []MountPoint{{Type: "bind", Source: `C:\Users\x\models`, Destination: "/inner-models"}}, nil
		}}
	for in, want := range map[string]string{"/inner-models": `C:\Users\x\models`, "/inner-models/sub/m.gguf": `C:\Users\x\models\sub\m.gguf`} {
		if got, err := h.HostPath(context.Background(), in); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
}

// slowStartEngine blocks the engine's Start: the container exists (Create
// returned) but the runner does not watch it yet.
type slowStartEngine struct {
	*fakeEngine
	entered, release chan struct{}
}

func (s *slowStartEngine) Start(ctx context.Context, id string) error {
	close(s.entered)
	<-s.release
	return s.fakeEngine.Start(ctx, id)
}

// A sweep (the retry after a failed first one, at a later registration) that
// runs while a launch's container is between Create and watch must not
// remove it: it waits for the start, then sees the container as watched.
func TestContainerSweepSparesAStartingContainer(t *testing.T) {
	e := &slowStartEngine{fakeEngine: newFakeEngine(), entered: make(chan struct{}), release: make(chan struct{})}
	c := NewContainer(e, false, nil)
	c.SetNode("node-a")
	dir := t.TempDir()
	started := make(chan Proc, 1)
	go func() {
		p, err := c.Start(context.Background(), cspec(dir, "potluck-launch-new"))
		if err != nil {
			t.Error(err)
		}
		started <- p
	}()
	<-e.entered
	if cs, _ := e.List(context.Background(), LabelUnit); len(cs) != 1 {
		t.Fatal("the created container is listed by the engine:", cs)
	}
	swept := make(chan []string, 1)
	go func() {
		removed, err := c.Sweep(context.Background(), "")
		if err != nil {
			t.Error(err)
		}
		swept <- removed
	}()
	select {
	case r := <-swept:
		t.Fatal("the sweep ran while a container was being started:", r)
	case <-time.After(200 * time.Millisecond):
	}
	close(e.release)
	p := <-started
	if r := <-swept; len(r) != 0 {
		t.Fatal("the starting container was swept:", r)
	}
	if _, err := e.Inspect(context.Background(), "potluck-new"); err != nil {
		t.Fatal("the new container is gone:", err)
	}
	select {
	case <-p.Done():
		t.Fatal("the new launch ended")
	default:
	}
	c.Stop(context.Background(), "potluck-launch-new")
	waitDone(t, p)
}
