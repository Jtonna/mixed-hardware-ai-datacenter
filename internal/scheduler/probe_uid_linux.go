//go:build linux

package scheduler

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// uidProc is a process of the sandbox uid as /proc shows it to anyone
// (stat and status are world-readable; environ and cwd are not, without
// CAP_SYS_PTRACE, which the container does not have).
type uidProc struct {
	pid, pgid, sid int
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
				// after ")": state ppid pgrp session ...
				if f := strings.Fields(s[i+1:]); len(f) >= 4 {
					p.pgid, _ = strconv.Atoi(f[2])
					p.sid, _ = strconv.Atoi(f[3])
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

// strangersOfUID are the processes of uid that are not ours: ours are in
// the scheduler's own session (every helper and tool the scheduler starts
// stays in it unless it calls setsid) or in the tool's process group
// toolPgid (0: none). A process started any other way as that uid, and a
// tool's descendant that called setsid, is a stranger.
func strangersOfUID(uid, toolPgid int) ([]uidProc, error) {
	procs, err := sandboxUIDProcs(uid)
	if err != nil {
		return nil, err
	}
	sid, err := unix.Getsid(0)
	if err != nil {
		return nil, err
	}
	var out []uidProc
	for _, p := range procs {
		if p.sid == sid || (toolPgid > 0 && p.pgid == toolPgid) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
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
