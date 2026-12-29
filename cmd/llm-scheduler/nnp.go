package main

import (
	"log/slog"
	"os"
	"runtime"
	"strings"
)

// noNewPrivsFromStatus reads the NoNewPrivs line of a /proc/<pid>/status
// text: whether no_new_privs is set, and whether the line was there with a
// value of 0 or 1.
func noNewPrivsFromStatus(status string) (set, found bool) {
	for _, line := range strings.Split(status, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || k != "NoNewPrivs" {
			continue
		}
		switch strings.TrimSpace(v) {
		case "1":
			return true, true
		case "0":
			return false, true
		}
		return false, false
	}
	return false, false
}

// warnWithoutNoNewPrivs logs one warning at start when this process runs
// without no_new_privs (Linux only). Nothing is refused: roles on this
// machine get no_new_privs from the probe helper either way; the
// container option (docker-compose security_opt no-new-privileges) also
// covers kind llama children and everything else the scheduler starts.
func warnWithoutNoNewPrivs(log *slog.Logger) {
	if runtime.GOOS != "linux" {
		return
	}
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return
	}
	if set, found := noNewPrivsFromStatus(string(b)); found && !set {
		log.Warn("the scheduler runs without no_new_privs: a program it starts could gain privileges through a setuid file; run its container with security_opt no-new-privileges:true (deploy/docker-compose.yml)")
	}
}
