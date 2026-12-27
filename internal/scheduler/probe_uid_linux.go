//go:build linux

package scheduler

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// uidProc is a process of the sandbox uid as /proc shows it to anyone
// (stat and status are world-readable; environ and cwd are not, without
// CAP_SYS_PTRACE, which the container does not have).
type uidProc struct {
	pid, pgid, sid int
	start          uint64 // starttime: clock ticks after boot (/proc/<pid>/stat field 22)
	cmd            string
}

func (p uidProc) String() string { return fmt.Sprintf("pid %d (%s)", p.pid, p.cmd) }

// sandboxUIDProcs lists the live processes whose real or saved uid is uid,
// the processes kill(-1) sent as that uid reaches. Zombies are left out:
// they run nothing and a signal does not reach them.
func sandboxUIDProcs(uid int) ([]uidProc, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []uidProc
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join("/proc", e.Name())
		st, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil {
			continue // gone
		}
		var ruid, suid = -1, -1
		zombie := false
		for _, line := range strings.Split(string(st), "\n") {
			if v, ok := strings.CutPrefix(line, "Uid:"); ok {
				if f := strings.Fields(v); len(f) >= 3 {
					ruid, _ = strconv.Atoi(f[0])
					suid, _ = strconv.Atoi(f[2])
				}
			}
			if v, ok := strings.CutPrefix(line, "State:"); ok {
				zombie = strings.HasPrefix(strings.TrimSpace(v), "Z")
			}
		}
		if zombie || (ruid != uid && suid != uid) {
			continue
		}
		p := uidProc{pid: pid}
		if b, err := os.ReadFile(filepath.Join(dir, "stat")); err == nil {
			s := string(b)
			if i := strings.LastIndexByte(s, ')'); i >= 0 {
				// after ")": state(3) ppid pgrp session ... starttime(22)
				if f := strings.Fields(s[i+1:]); len(f) >= 20 {
					p.pgid, _ = strconv.Atoi(f[2])
					p.sid, _ = strconv.Atoi(f[3])
					p.start, _ = strconv.ParseUint(f[19], 10, 64)
				}
			}
		}
		if b, err := os.ReadFile(filepath.Join(dir, "cmdline")); err == nil && len(b) > 0 {
			p.cmd = strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
		} else if b, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil {
			p.cmd = strings.TrimSpace(string(b))
		}
		if len(p.cmd) > 120 {
			p.cmd = p.cmd[:120] + "..."
		}
		out = append(out, p)
	}
	return out, nil
}

// procStartTicks is a process's starttime: clock ticks after boot, field
// 22 of /proc/<pid>/stat, the same clock sandboxUIDProcs reads.
func procStartTicks(pid int) (uint64, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, fmt.Errorf("pid %d: stat without a command", pid)
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return 0, fmt.Errorf("pid %d: stat too short", pid)
	}
	return strconv.ParseUint(f[19], 10, 64)
}

// waitUIDGone waits until no live process of uid is left, at most d, and
// returns those that are.
func waitUIDGone(uid int, d time.Duration) []uidProc {
	deadline := time.Now().Add(d)
	for {
		left, err := sandboxUIDProcs(uid)
		if err == nil && len(left) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return left
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// cleanUIDFiles removes what uid owns under each root: files, links (the
// link itself, never its target) and, once emptied, folders. Every step is
// relative to an open folder (openat with O_NOFOLLOW|O_DIRECTORY, fstatat
// and unlinkat with AT_SYMLINK_NOFOLLOW semantics), so a path component
// swapped for a link cannot lead it elsewhere; it never leaves a root's
// file system and never removes anything another uid owns (a folder of uid
// holding such an entry stays). It is called only once no process of uid
// is left (reapSandboxUID), so nothing of the tool can change the tree
// meanwhile. It returns the entries removed.
func cleanUIDFiles(uid int, roots ...string) (int, error) {
	removed, budget := 0, 200000
	var walk func(dirfd int, dev uint64) error
	walk = func(dirfd int, dev uint64) error {
		d := os.NewFile(uintptr(dirfd), "dir") // owns dirfd: closed below
		defer d.Close()
		names, err := d.Readdirnames(-1)
		if err != nil {
			return nil // unreadable: nothing of ours can be listed there
		}
		for _, name := range names {
			if budget--; budget <= 0 {
				return fmt.Errorf("more than 200000 entries under the temporary folders")
			}
			var st unix.Stat_t
			if unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
				continue
			}
			isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
			if isDir {
				if uint64(st.Dev) != dev {
					continue // another file system mounted here
				}
				fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if err != nil {
					continue
				}
				var dst unix.Stat_t
				if unix.Fstat(fd, &dst) != nil || dst.Ino != st.Ino || uint64(dst.Dev) != dev {
					unix.Close(fd) // changed between the stat and the open
					continue
				}
				if err := walk(fd, dev); err != nil {
					return err
				}
			}
			if int(st.Uid) != uid {
				continue
			}
			flags := 0
			if isDir {
				flags = unix.AT_REMOVEDIR // fails while it holds another owner's entry
			}
			if unix.Unlinkat(dirfd, name, flags) == nil {
				removed++
			}
		}
		return nil
	}
	for _, r := range roots {
		fd, err := unix.Open(r, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			continue // missing, or a link: not followed
		}
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil {
			unix.Close(fd)
			continue
		}
		if err := walk(fd, uint64(st.Dev)); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// sandboxUIDFree refuses probe while any process of the sandbox uid runs
// that is not one of ours: the sandbox kills every process of that uid
// after each probe, so the uid must belong to probes alone. Checked before
// every probe, inside the probe slot (so no probe of ours is running).
func sandboxUIDFree(sb ProbeSandbox) error {
	procs, err := sandboxUIDProcs(sb.UID)
	if err != nil {
		return fmt.Errorf("probe refused: cannot list the processes of uid %d: %v", sb.UID, err)
	}
	if len(procs) == 0 {
		return nil
	}
	return fmt.Errorf("probe refused: %s runs as uid %d, the sandbox uid, whose processes are all killed after every probe; "+
		"stop it, or give probes a uid nothing else uses (%s)", describeProcs(procs), sb.UID, envProbeUIDName)
}

func describeProcs(ps []uidProc) string {
	var s []string
	for i, p := range ps {
		if i == 5 {
			s = append(s, fmt.Sprintf("and %d more", len(ps)-i))
			break
		}
		s = append(s, p.String())
	}
	return strings.Join(s, ", ")
}
