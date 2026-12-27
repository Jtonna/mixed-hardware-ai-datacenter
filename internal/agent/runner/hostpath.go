package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// The container engine resolves a bind mount's source on its own machine,
// not inside the agent. When the agent itself runs in a container, a path the
// agent sees (its /models, its state dir) is not a path of the Docker host:
// bound as it is, Docker would create an empty root-owned folder at that path
// on the host and give the engine that. HostPaths turns a path inside the
// agent's container into the host-side source of the mount it lies on, and
// refuses a path that is on no bind mount or volume.

// Bind is one read-only bind mount of a container launch: Source is a path
// of the container engine's machine, Target the path inside the container.
type Bind struct {
	Source, Target string
}

// MountPoint is one mount of a container as the engine reports it
// (GET /containers/{id}/json, Mounts).
type MountPoint struct {
	Type        string // bind, volume, tmpfs, ...
	Source      string // the engine machine's path (a volume: its data folder)
	Destination string
	Name        string // a volume's name
}

// PathPair is one explicit translation: a path prefix inside the agent's
// container and the host path it is (--container-host-path-map inner=outer).
type PathPair struct {
	Inner, Outer string
}

// ParsePathPair parses "inner=outer"; both must be absolute.
func ParsePathPair(s string) (PathPair, error) {
	in, out, ok := strings.Cut(s, "=")
	if !ok || !strings.HasPrefix(in, "/") || !strings.HasPrefix(out, "/") {
		return PathPair{}, fmt.Errorf("%q: want <path in the agent's container>=<host path>, both absolute", s)
	}
	return PathPair{Inner: path.Clean(in), Outer: path.Clean(out)}, nil
}

// HostPaths translates the agent's paths into host paths.
type HostPaths struct {
	// Map are explicit translations; they come before anything learned.
	Map []PathPair
	// InContainer: the agent runs in a container (Docker install, or
	// /.dockerenv, or a container id found in MountInfo). Outside one every
	// path is its own host path.
	InContainer bool
	// MountInfo is /proc/self/mountinfo (tests: another file).
	MountInfo string
	// Mounts reads the mounts of a container by id (DockerEngine.Mounts);
	// nil: only Map is used.
	Mounts func(ctx context.Context, id string) ([]MountPoint, error)

	mu     sync.Mutex
	loaded bool
	mounts []MountPoint
	why    string // why no mounts are known
}

// within reports whether p is base or below it, and the rest.
func within(p, base string) (string, bool) {
	if p == base {
		return "", true
	}
	if base == "/" {
		return strings.TrimPrefix(p, "/"), true
	}
	if strings.HasPrefix(p, base+"/") {
		return p[len(base)+1:], true
	}
	return "", false
}

// joinSource joins a mount source and the rest of a path. Docker Desktop on
// Windows reports a bind's source as the Windows path it was given
// (C:\Users\...), and takes it back the same way.
func joinSource(src, rest string) string {
	if len(src) >= 2 && src[1] == ':' {
		if rest == "" {
			return src
		}
		return strings.TrimRight(src, `\`) + `\` + strings.ReplaceAll(rest, "/", `\`)
	}
	return join(src, rest)
}

func join(base, rest string) string {
	if rest == "" {
		return base
	}
	return path.Join(base, rest)
}

// HostPath returns the host path of p, the agent's own path.
func (h *HostPaths) HostPath(ctx context.Context, p string) (string, error) {
	if h == nil || (!h.InContainer && len(h.Map) == 0) {
		return p, nil
	}
	p = path.Clean(p)
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%s is not an absolute path", p)
	}
	best, bestLen := "", -1
	for _, m := range h.Map {
		if rest, ok := within(p, m.Inner); ok && len(m.Inner) > bestLen {
			best, bestLen = join(m.Outer, rest), len(m.Inner)
		}
	}
	if bestLen >= 0 {
		return best, nil
	}
	if !h.InContainer {
		return p, nil
	}
	mounts, why := h.load(ctx)
	var hit *MountPoint
	rest := ""
	for i := range mounts {
		m := &mounts[i]
		if r, ok := within(p, path.Clean(m.Destination)); ok && (hit == nil || len(m.Destination) > len(hit.Destination)) {
			hit, rest = m, r
		}
	}
	switch {
	case hit == nil && why != "":
		return "", fmt.Errorf("%s: the agent runs in a container and its mounts are not known (%s); give --container-host-path-map %s=<host path>", p, why, p)
	case hit == nil:
		return "", fmt.Errorf("%s is inside the agent's container on no bind mount or volume, so the container engine cannot see it; mount it from the host or give --container-host-path-map %s=<host path>", p, p)
	case (hit.Type == "bind" || hit.Type == "volume") && hit.Source != "":
		return joinSource(hit.Source, rest), nil
	}
	return "", fmt.Errorf("%s is on a %s mount of the agent's container (%s), which has no host-side source; mount it from the host or give --container-host-path-map", p, hit.Type, hit.Destination)
}

// load reads the agent's own container's mounts once (again after a failure).
func (h *HostPaths) load(ctx context.Context) ([]MountPoint, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.loaded {
		return h.mounts, h.why
	}
	if h.Mounts == nil {
		return nil, "no container engine to ask"
	}
	id, err := OwnContainerID(h.MountInfo)
	if err != nil {
		return nil, err.Error()
	}
	ms, err := h.Mounts(ctx, id)
	if err != nil {
		return nil, fmt.Sprintf("inspect of the agent's container %.12s: %v", id, err)
	}
	h.mounts, h.why, h.loaded = ms, "", true
	return ms, ""
}

var containerIDRE = regexp.MustCompile(`/containers/([0-9a-f]{64})/`)

// OwnContainerID finds the id of the container the agent runs in from its
// mountinfo: Docker binds /etc/hostname, /etc/hosts and /etc/resolv.conf from
// <docker root>/containers/<id>/.
func OwnContainerID(mountinfo string) (string, error) {
	if mountinfo == "" {
		mountinfo = "/proc/self/mountinfo"
	}
	f, err := os.Open(mountinfo)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return ownContainerID(f)
}

func ownContainerID(r io.Reader) (string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	count := map[string]int{}
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < 5 {
			continue
		}
		switch fs[4] {
		case "/etc/hostname", "/etc/hosts", "/etc/resolv.conf":
			if m := containerIDRE.FindStringSubmatch(fs[3]); m != nil {
				count[m[1]]++
			}
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	ids := make([]string, 0, len(count))
	for id := range count {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) != 1 {
		return "", errors.New("no single container id in the agent's mountinfo (not a Docker container?)")
	}
	return ids[0], nil
}

// InDockerContainer reports whether /.dockerenv exists.
func InDockerContainer() bool {
	_, err := os.Stat("/.dockerenv")
	return err == nil
}
