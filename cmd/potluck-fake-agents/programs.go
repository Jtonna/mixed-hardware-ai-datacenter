package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// --run-programs: a generic launch of runtime program runs the engine set's
// real program instead of the in-process fake engine. The front fetches the
// set from the scheduler (GET /api/pool/engines/<engine>/<build>/manifest
// and .../files/<platform>/<path>), verifies the sha256 of every file,
// keeps it under --engine-cache, and starts the program with the launch's
// arguments and environment, placeholders expanded. The node's platform
// key is the one the node registers with (linux-amd64-vulkan by default),
// so a test package lists its program under that key whatever the machine
// the fake agents run on: the program must run HERE. Ready is the first
// 2xx answer of the launch's health path, or without one the first
// connection its port takes, as on a real agent; the end is the process's
// exit. This is a test tool: no sandbox, no memory limit.

// fetchSet makes sure the engine set's files for platform are under dir and
// returns the folder that holds them.
func fetchSet(ctx context.Context, potluck, cache, engine, build, platform string) (string, error) {
	var m agentproto.EngineManifest
	base := strings.TrimRight(potluck, "/") + "/api/pool/engines/" + url.PathEscape(engine) + "/" + url.PathEscape(build)
	if err := getJSON(ctx, base+"/manifest", &m); err != nil {
		return "", fmt.Errorf("manifest of %s/%s: %w", engine, build, err)
	}
	set, ok := m.Platforms[platform]
	if !ok {
		return "", fmt.Errorf("%s/%s has no files for platform %s", engine, build, platform)
	}
	dir := filepath.Join(cache, engine, build, platform)
	for _, f := range set.Files {
		dst := filepath.Join(dir, filepath.FromSlash(f.Path))
		if b, err := os.ReadFile(dst); err == nil && sha(b) == f.SHA256 {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", err
		}
		u := base + "/files/" + url.PathEscape(platform) + "/" + escapePath(f.Path)
		b, err := getBytes(ctx, u)
		if err != nil {
			return "", err
		}
		if sha(b) != f.SHA256 {
			return "", fmt.Errorf("%s: sha256 does not match the manifest", f.Path)
		}
		if err := writeProgram(dst, b); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// writeProgram writes a program file that is started next, with no fork of
// this process while it is open. The fake nodes share one process: a child
// forked for one node holds a copy of every open descriptor until it execs,
// also of another node's program still open for writing, and Linux refuses to
// start a file that anyone holds so ("text file busy"). The refusal is about
// the file, not its name, so writing elsewhere and renaming does not help.
func writeProgram(dst string, b []byte) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(dst, b, 0o755)
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return path.Join(parts...)
}

func getBytes(ctx context.Context, u string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", u, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// logWriter appends a process's output to its run's log under the front's lock.
type logWriter struct {
	f   *genericFront
	run *engineRun
}

func (w logWriter) Write(p []byte) (int, error) {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	w.run.log.Write(p)
	return len(p), nil
}

// startProgram starts run's program from dir with argv (expanded) and env,
// and follows it: ready on the first 2xx of health (health "": the first
// connection to its port), exited when it ends.
func (f *genericFront) startProgram(run *engineRun, dir string, argv []string, env map[string]string, health string) error {
	prog := filepath.Join(dir, filepath.FromSlash(argv[0]))
	cmd := exec.Command(prog, argv[1:]...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	lw := logWriter{f: f, run: run}
	cmd.Stdout, cmd.Stderr = lw, lw
	if err := cmd.Start(); err != nil {
		return err
	}
	run.cmd = cmd
	done := make(chan struct{})
	go func() {
		err := cmd.Wait()
		close(done)
		f.mu.Lock()
		defer f.mu.Unlock()
		if run.state == agentproto.StateExited {
			return
		}
		code := 0
		reason := agentproto.ExitCrashed
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err == nil {
			reason = agentproto.ExitStopped
		}
		if run.stopping != "" {
			reason = run.stopping
		}
		run.state = agentproto.StateExited
		run.exit = &agentproto.ExitInfo{Code: &code, Reason: reason, LogTail: strings.Split(strings.TrimSpace(run.log.String()), "\n")}
	}()
	go func() {
		hostPort := net.JoinHostPort(f.addr, fmt.Sprint(run.port))
		url := "http://" + hostPort + health
		for {
			select {
			case <-done:
				return
			case <-time.After(100 * time.Millisecond):
			}
			ok := false
			if health == "" {
				if conn, err := net.DialTimeout("tcp", hostPort, time.Second); err == nil {
					conn.Close()
					ok = true
				}
			} else if resp, err := http.Get(url); err == nil {
				resp.Body.Close()
				ok = resp.StatusCode/100 == 2
			}
			if ok {
				f.mu.Lock()
				if run.state == agentproto.StateStarting {
					run.state = agentproto.StateReady
				}
				f.mu.Unlock()
				return
			}
		}
	}()
	return nil
}

// heldSets is what the node's cache folder holds, for the heartbeat's
// engine_sets: every <engine>/<build> with a folder for platform, sorted by
// engine then build (os.ReadDir sorts), with the bytes of its files.
func heldSets(cache, platform string) []agentproto.EngineSet {
	var out []agentproto.EngineSet
	engines, _ := os.ReadDir(cache)
	for _, e := range engines {
		if !e.IsDir() || !agentproto.ValidEngineName(e.Name()) {
			continue
		}
		builds, _ := os.ReadDir(filepath.Join(cache, e.Name()))
		for _, b := range builds {
			dir := filepath.Join(cache, e.Name(), b.Name(), platform)
			if !b.IsDir() || !agentproto.ValidEngineName(b.Name()) {
				continue
			}
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				continue
			}
			var n int64
			filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					if fi, err := d.Info(); err == nil {
						n += fi.Size()
					}
				}
				return nil
			})
			out = append(out, agentproto.EngineSet{Engine: e.Name(), Build: b.Name(), Bytes: n})
		}
	}
	return out
}
