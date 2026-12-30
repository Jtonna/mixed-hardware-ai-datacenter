// Package forkcheck tests that a download of a program neither blocks the
// process's forks nor leaves the file open for a forked child to inherit.
package forkcheck

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Program is a shell script of 3 MiB that prints out.
func Program(out string) []byte {
	head := "#!/bin/sh\necho '" + out + "'\nexit 0\n"
	return []byte(head + strings.Repeat("# pad\n", (3<<20)/6))
}

// ServeWithForks sends body and pauses after two thirds of it. In the pause
// it waits until part of the file has reached dir (its name must hold
// "prog"), checks that no file under dir is open for writing, and starts a
// program, which must run at once: the rest is sent only afterwards, so a
// lock held for the whole download would block both.
func ServeWithForks(t testing.TB, w http.ResponseWriter, body []byte, dir string) {
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	cut := len(body) / 3 * 2
	w.Write(body[:cut])
	w.(http.Flusher).Flush()
	for end := time.Now().Add(10 * time.Second); size(dir) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Error("nothing of the download reached the folder")
			break
		}
	}
	// A piece may be under way right now; between two pieces the file is
	// closed. A writer that keeps it open never gets there: the download
	// ends only after this wait.
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		open := openForWriting(dir)
		if len(open) == 0 {
			break
		}
		if time.Now().After(end) {
			t.Errorf("open for writing while the download waits for the network: %v", open)
			break
		}
	}
	ran := make(chan error, 1)
	go func() { ran <- exec.Command("/bin/true").Run() }()
	select {
	case err := <-ran:
		if err != nil {
			t.Errorf("a start during the download: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("a start during the download is blocked by it")
	}
	w.Write(body[cut:])
}

func size(dir string) (n int64) {
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.Contains(d.Name(), "prog") {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// openForWriting lists this process's descriptors on files under dir that
// are open for writing (the access mode in /proc/self/fdinfo).
func openForWriting(dir string) (out []string) {
	fds, _ := os.ReadDir("/proc/self/fd")
	for _, fd := range fds {
		p, err := os.Readlink("/proc/self/fd/" + fd.Name())
		if err != nil || !strings.HasPrefix(p, dir+"/") {
			continue
		}
		info, _ := os.ReadFile("/proc/self/fdinfo/" + fd.Name())
		for _, l := range strings.Split(string(info), "\n") {
			if v, ok := strings.CutPrefix(l, "flags:"); ok {
				if fl, err := strconv.ParseInt(strings.TrimSpace(v), 8, 64); err == nil && fl&3 != 0 {
					out = append(out, p)
				}
			}
		}
	}
	return out
}
