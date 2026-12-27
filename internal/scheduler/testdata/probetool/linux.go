//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// platformMode runs the Linux modes probe_sandbox_linux_test.go uses. Each
// prints one JSON object; "err" is the failure the mode was after, if any.
func platformMode(mode string, args []string) bool {
	out := map[string]any{}
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	mib := func(i int) int {
		n, _ := strconv.Atoi(arg(i))
		return n << 20
	}
	setErr := func(err error) {
		if err != nil {
			out["err"] = err.Error()
		}
	}
	switch mode {
	case "id":
		out["uid"], out["euid"], out["gid"], out["egid"] = os.Getuid(), os.Geteuid(), os.Getgid(), os.Getegid()
		g, _ := os.Getgroups()
		out["groups"] = g
		out["pid"], out["pgid"] = os.Getpid(), syscall.Getpgrp()
		var sig int
		unix.Prctl(unix.PR_GET_PDEATHSIG, uintptr(unsafe.Pointer(&sig)), 0, 0, 0)
		out["pdeathsig"] = sig
		status := map[string]string{}
		b, _ := os.ReadFile("/proc/self/status")
		for _, line := range strings.Split(string(b), "\n") {
			k, v, _ := strings.Cut(line, ":")
			switch k {
			case "NoNewPrivs", "CapInh", "CapPrm", "CapEff", "CapAmb", "CapBnd", "Seccomp":
				status[k] = strings.TrimSpace(v)
			}
		}
		out["status"] = status
		lim := map[string][2]uint64{}
		for name, r := range map[string]int{"data": unix.RLIMIT_DATA, "fsize": unix.RLIMIT_FSIZE, "nproc": unix.RLIMIT_NPROC,
			"nofile": unix.RLIMIT_NOFILE, "stack": unix.RLIMIT_STACK, "core": unix.RLIMIT_CORE, "memlock": unix.RLIMIT_MEMLOCK,
			"msgqueue": unix.RLIMIT_MSGQUEUE, "as": unix.RLIMIT_AS} {
			var l syscall.Rlimit
			syscall.Getrlimit(r, &l)
			lim[name] = [2]uint64{l.Cur, l.Max}
		}
		out["limits"] = lim
		out["setuid0"] = fmt.Sprint(syscall.Setuid(0))
		oom, _ := os.ReadFile("/proc/self/oom_score_adj")
		out["oom_score_adj"] = strings.TrimSpace(string(oom))
		child, _ := exec.Command("/proc/self/exe", "oomself").Output()
		out["child_oom_score_adj"] = strings.TrimSpace(string(child))
	case "oomself": // print the own oom_score_adj (a child of "id")
		oom, _ := os.ReadFile("/proc/self/oom_score_adj")
		os.Stdout.Write(oom)
		return true
	case "oomfloor": // lower the own oom_score_adj as far as the kernel lets it
		lowest := 1001
		for v := 1000; v >= -1000; v-- {
			if os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(v)), 0) != nil {
				break
			}
			lowest = v
		}
		out["lowest"] = lowest
	case "litter": // leave files in the temporary folders, named by the argument
		for _, d := range []string{"/tmp", "/var/tmp", "/dev/shm"} {
			dir := d + "/" + arg(0)
			os.Mkdir(dir, 0o777)
			os.WriteFile(dir+"/f", []byte("x"), 0o644)
			os.WriteFile(d+"/"+arg(0)+".file", []byte("x"), 0o644)
		}
		setErr(os.Symlink("/etc/passwd", "/tmp/"+arg(0)+".link"))
	case "write": // write a small file at path
		setErr(os.WriteFile(arg(0), []byte("x"), 0o644))
	case "mapro": // map a file read-only, read a byte every 16 MiB
		f, err := os.Open(arg(0))
		if err != nil {
			setErr(err)
			break
		}
		st, _ := f.Stat()
		m, err := unix.Mmap(int(f.Fd()), 0, int(st.Size()), unix.PROT_READ, unix.MAP_SHARED)
		if err != nil {
			setErr(err)
			break
		}
		var sum byte
		for i := 0; i < len(m); i += 16 << 20 {
			sum += m[i]
		}
		out["mapped"], out["sum"] = len(m), sum
	case "privw": // map a file private and writable (copy on write)
		f, err := os.Open(arg(0))
		if err != nil {
			setErr(err)
			break
		}
		st, _ := f.Stat()
		_, err = unix.Mmap(int(f.Fd()), 0, int(st.Size()), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE)
		setErr(err)
	case "anon", "shanon": // map and touch anonymous memory, private or shared
		flags := unix.MAP_PRIVATE | unix.MAP_ANON
		if mode == "shanon" {
			flags = unix.MAP_SHARED | unix.MAP_ANON
		}
		m, err := unix.Mmap(-1, 0, mib(0), unix.PROT_READ|unix.PROT_WRITE, flags)
		if err != nil {
			setErr(err)
			break
		}
		for i := 0; i < len(m); i += 4096 {
			m[i] = 1
		}
		out["touched"] = len(m)
	case "heap": // allocate through the Go heap
		b := make([]byte, mib(0))
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		out["touched"] = len(b)
	case "mlock": // map a file read-only and lock it in memory
		f, err := os.Open(arg(0))
		if err != nil {
			setErr(err)
			break
		}
		m, err := unix.Mmap(int(f.Fd()), 0, 1<<20, unix.PROT_READ, unix.MAP_SHARED)
		if err != nil {
			setErr(err)
			break
		}
		setErr(unix.Mlock(m))
	case "bigfile": // write a file of N MiB in the working folder
		f, err := os.Create("big")
		if err != nil {
			setErr(err)
			break
		}
		buf := make([]byte, 1<<20)
		n := 0
		for ; n < mib(0); n += len(buf) {
			if _, err = f.Write(buf); err != nil {
				break
			}
		}
		out["written"] = n
		setErr(err)
	case "setsid": // leave a descendant in a new session holding stdout
		c := exec.Command("/proc/self/exe", "sleep")
		c.Stdout = os.Stdout
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		setErr(c.Start())
		if c.Process != nil {
			out["child"] = c.Process.Pid
		}
	case "pidsleep": // write the pid to a file, then sleep
		setErr(os.WriteFile(arg(0), []byte(strconv.Itoa(os.Getpid())), 0o644))
		time.Sleep(time.Minute)
	case "unshare": // can an unprivileged user and mount namespace be made?
		setErr(unix.Unshare(unix.CLONE_NEWUSER | unix.CLONE_NEWNS))
	default:
		return false
	}
	json.NewEncoder(os.Stdout).Encode(out)
	return true
}
