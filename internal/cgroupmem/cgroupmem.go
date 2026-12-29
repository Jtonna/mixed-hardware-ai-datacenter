// Package cgroupmem reads the memory limit and use of the process's own
// cgroup (v2, with a v1 fallback): the bound a container's processes
// share, which the host's MemAvailable does not show.
package cgroupmem

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Reading is one reading of a cgroup's memory.
type Reading struct {
	// Version is 2 or 1; Dir the cgroup folder read.
	Version int
	Dir     string
	// Unlimited: the cgroup has no limit ("max" in v2, the kernel's
	// no-limit value in v1); LimitMiB is then 0.
	Unlimited bool
	LimitMiB  int64
	// UsedMiB is what the cgroup holds that it cannot give back at once:
	// its usage less its inactive file cache (as `docker stats` counts it).
	UsedMiB int64
}

// AvailableMiB is the limit less the use (0 when unlimited).
func (r Reading) AvailableMiB() int64 {
	if r.Unlimited {
		return 0
	}
	return max(r.LimitMiB-r.UsedMiB, 0)
}

// v1Unlimited: a v1 limit at or above this is the kernel's "no limit"
// (PAGE_COUNTER_MAX pages, about 2^63 bytes).
const v1Unlimited = int64(1) << 62

// Read reads the cgroup of this process. root is the cgroup mount
// (/sys/fs/cgroup); selfCgroup the text of /proc/self/cgroup. A cgroup
// path that does not exist under root (a container with its own cgroup
// namespace or mount shows the host's path) falls back to root itself.
func Read(root, selfCgroup string) (Reading, error) {
	v2path, v1path, hasV1 := "", "", false
	sc := bufio.NewScanner(strings.NewReader(selfCgroup))
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			v2path = parts[2]
		}
		for _, c := range strings.Split(parts[1], ",") {
			if c == "memory" {
				v1path, hasV1 = parts[2], true
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err == nil {
		return readV2(pick(root, v2path, "memory.max"))
	}
	if hasV1 || dirExists(filepath.Join(root, "memory")) {
		return readV1(pick(filepath.Join(root, "memory"), v1path, "memory.limit_in_bytes"))
	}
	return Reading{}, errors.New("no cgroup memory controller under " + root)
}

// pick is base/path when its file exists there, else base.
func pick(base, path, file string) string {
	if path != "" && path != "/" {
		d := filepath.Join(base, filepath.FromSlash(strings.TrimPrefix(path, "/")))
		if _, err := os.Stat(filepath.Join(d, file)); err == nil {
			return d
		}
	}
	return base
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func readV2(dir string) (Reading, error) {
	r := Reading{Version: 2, Dir: dir}
	lim, err := readFirst(filepath.Join(dir, "memory.max"))
	if err != nil {
		return r, err
	}
	if lim == "max" {
		r.Unlimited = true
	} else {
		n, err := strconv.ParseInt(lim, 10, 64)
		if err != nil || n < 0 {
			return r, fmt.Errorf("%s: %q is not a byte count", filepath.Join(dir, "memory.max"), lim)
		}
		r.LimitMiB = n >> 20
	}
	return r, used(&r, filepath.Join(dir, "memory.current"), filepath.Join(dir, "memory.stat"), "inactive_file")
}

func readV1(dir string) (Reading, error) {
	r := Reading{Version: 1, Dir: dir}
	lim, err := readFirst(filepath.Join(dir, "memory.limit_in_bytes"))
	if err != nil {
		return r, err
	}
	n, err := strconv.ParseInt(lim, 10, 64)
	if err != nil {
		return r, fmt.Errorf("%s: %q is not a byte count", filepath.Join(dir, "memory.limit_in_bytes"), lim)
	}
	if n < 0 || n >= v1Unlimited {
		r.Unlimited = true
	} else {
		r.LimitMiB = n >> 20
	}
	return r, used(&r, filepath.Join(dir, "memory.usage_in_bytes"), filepath.Join(dir, "memory.stat"), "total_inactive_file")
}

// used sets r.UsedMiB from the usage file less the stat file's key.
func used(r *Reading, usageFile, statFile, key string) error {
	u, err := readFirst(usageFile)
	if err != nil {
		return err
	}
	usage, err := strconv.ParseInt(u, 10, 64)
	if err != nil || usage < 0 {
		return fmt.Errorf("%s: %q is not a byte count", usageFile, u)
	}
	var inactive int64
	if b, err := os.ReadFile(statFile); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, " ")
			if ok && k == key {
				inactive, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			}
		}
	}
	r.UsedMiB = max(usage-max(inactive, 0), 0) >> 20
	return nil
}

func readFirst(p string) (string, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}
