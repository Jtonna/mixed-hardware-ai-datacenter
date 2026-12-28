package e2e

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestEngineImportRealPackages runs the worked example of
// docs/engine-packages.md ("Example: an upstream release to a served
// package") as written, with the real upstream sd.cpp zips, against a
// running llm-scheduler whose toy-chat instance keeps serving meanwhile. It
// measures each import (time, the scheduler's memory, the store's disk) and
// checks that the one build carries both platforms on the pool's manifest
// route. It needs the zips and unzip, so it runs only when asked:
//
//	PLK_REAL_VULKAN_ZIP  sd-master-75c49f8-bin-Linux-Ubuntu-24.04-x86_64-vulkan.zip
//	PLK_REAL_CUDA_ZIP    sd-master-75c49f8-bin-Linux-Ubuntu-24.04-x86_64-cuda12.zip
//	PLK_REAL_OUT         optional: a JSON file the measurements are written to
//	PLK_REAL_WORK        optional: the operator's folder (default: a temp dir)
//
// The doc's `export LLM_SCHEDULER_URL=http://<scheduler>:<port>` line is the
// only one replaced (by this scheduler's URL); `llm-scheduler` is on PATH.
func TestEngineImportRealPackages(t *testing.T) {
	vk, cu := os.Getenv("PLK_REAL_VULKAN_ZIP"), os.Getenv("PLK_REAL_CUDA_ZIP")
	if vk == "" || cu == "" {
		t.Skip("PLK_REAL_VULKAN_ZIP and PLK_REAL_CUDA_ZIP are not set")
	}
	if _, err := exec.LookPath("unzip"); err != nil {
		t.Skip("no unzip")
	}
	script := docExample(t)
	ec := startEngineCluster(t)
	c := ec.c

	work := os.Getenv("PLK_REAL_WORK")
	if work == "" {
		work = t.TempDir()
	}
	// the zips under the names the doc uses
	for name, src := range map[string]string{
		"sd-master-75c49f8-bin-Linux-Ubuntu-24.04-x86_64-vulkan.zip": vk,
		"sd-master-75c49f8-bin-Linux-Ubuntu-24.04-x86_64-cuda12.zip": cu,
	} {
		if err := os.Symlink(src, filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	if err := os.Symlink(schedBin, filepath.Join(bin, "llm-scheduler")); err != nil {
		t.Fatal(err)
	}
	urlLine := regexp.MustCompile(`(?m)^export LLM_SCHEDULER_URL=.*$`)
	if !urlLine.MatchString(script) {
		t.Fatal("the example has no export LLM_SCHEDULER_URL line")
	}
	script = urlLine.ReplaceAllString(script, "export LLM_SCHEDULER_URL="+c.url)

	pid := c.cmd.Process.Pid
	rssBefore := procKiB(pid, "VmRSS")
	// samplers: the scheduler's memory, the store's bytes on disk, toy-chat
	var stop atomic.Bool
	var wg sync.WaitGroup
	type sample struct {
		At        float64 `json:"t_s"`
		RSSKiB    int64   `json:"rss_kib"`
		StoreDisk int64   `json:"store_bytes"`
	}
	var smu sync.Mutex
	var samples []sample
	t0 := time.Now()
	wg.Add(2)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			s := sample{At: time.Since(t0).Seconds(), RSSKiB: procKiB(pid, "VmRSS"), StoreDisk: diskBytes(ec.store)}
			smu.Lock()
			samples = append(samples, s)
			smu.Unlock()
			time.Sleep(200 * time.Millisecond)
		}
	}()
	var chats, chatFails atomic.Int64
	var failMsg atomic.Value
	go func() {
		defer wg.Done()
		cl := &http.Client{Timeout: 10 * time.Second}
		for !stop.Load() {
			resp, err := cl.Post(c.url+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"toy-chat","messages":[{"role":"user","content":"hi"}]}`))
			chats.Add(1)
			if err != nil {
				chatFails.Add(1)
				failMsg.Store(err.Error())
			} else {
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					chatFails.Add(1)
					failMsg.Store(fmt.Sprintf("%d %s", resp.StatusCode, b))
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
	}()

	sh := exec.Command("bash", "-euo", "pipefail", "-c", script)
	sh.Dir = work
	sh.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, err := sh.CombinedOutput()
	took := time.Since(t0)
	stop.Store(true)
	wg.Wait()
	t.Logf("the example's output:\n%s", out)
	if err != nil {
		t.Fatalf("the example failed after %s: %v", took.Round(time.Second), err)
	}

	// what the scheduler logged for each import
	imports := regexp.MustCompile(`msg="engine package imported" engine=(\S+) build=(\S+) created=(\S+) unchanged=\S+ added=(\S*) files=(\d+) bytes=(\d+) .*took=(\S+)`).
		FindAllStringSubmatch(c.stderr.String(), -1)
	var peakRSS, peakDisk int64
	for _, s := range samples {
		peakRSS, peakDisk = max(peakRSS, s.RSSKiB), max(peakDisk, s.StoreDisk)
	}
	finalDisk := diskBytes(ec.store)
	hwm := procKiB(pid, "VmHWM")

	// one build, both platforms, served by the pool's manifest route
	man := c.jsonGet("/api/pool/engines/sdcpp/75c49f8/manifest")
	plats := man["platforms"].(map[string]any)
	var names []string
	for p := range plats {
		names = append(names, p)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "linux-amd64-cuda,linux-amd64-vulkan" {
		t.Fatalf("manifest platforms: %v", names)
	}
	served := map[string]string{}
	for _, p := range names {
		var want string
		for _, f := range plats[p].(map[string]any)["files"].([]any) {
			if fv := f.(map[string]any); fv["path"] == "sd-server" {
				want = fv["sha256"].(string)
			}
		}
		resp, err := http.Get(c.url + "/api/pool/engines/sdcpp/75c49f8/files/" + p + "/sd-server")
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		io.Copy(h, resp.Body)
		resp.Body.Close()
		got := hex.EncodeToString(h.Sum(nil))
		if resp.StatusCode != 200 || got != want {
			t.Fatalf("%s/sd-server: %d sha %s, manifest %s", p, resp.StatusCode, got, want)
		}
		served[p] = got
	}
	if active, _, problems := c.engineBuildsOf("sdcpp"); active != "75c49f8" || len(problems) != 0 {
		t.Fatalf("sdcpp: active %q problems %v", active, problems)
	}
	// toy-chat served throughout, by the same instance
	now := c.runningEntryOf("toy-chat")
	if chatFails.Load() != 0 || now == nil || now["cmd"] != ec.before["cmd"] ||
		strings.Count(c.stderr.String(), `msg="instance ready" profile=toy-chat `) != 1 {
		t.Fatalf("toy-chat: %d of %d chats failed (%v); now %v", chatFails.Load(), chats.Load(), failMsg.Load(), now)
	}

	rep := map[string]any{"example_s": took.Seconds(), "rss_before_kib": rssBefore, "rss_peak_kib": peakRSS, "vm_hwm_kib": hwm,
		"store_peak_bytes": peakDisk, "store_final_bytes": finalDisk, "chats": chats.Load(), "chat_failures": chatFails.Load(),
		"sd_server_sha256": served, "samples": samples}
	var imps []map[string]any
	for _, m := range imports {
		files, _ := strconv.Atoi(m[5])
		bytes, _ := strconv.ParseInt(m[6], 10, 64)
		imps = append(imps, map[string]any{"engine": m[1], "build": m[2], "created": m[3], "added": m[4], "files": files, "bytes": bytes, "took": m[7]})
		t.Logf("import %s/%s created=%s added=%q files=%d bytes=%d took=%s", m[1], m[2], m[3], m[4], files, bytes, m[7])
	}
	rep["imports"] = imps
	rep["manifest"] = man
	t.Logf("example %s; scheduler RSS %d KiB before, %d KiB peak (VmHWM %d KiB); store %d bytes peak, %d final; %d chats, 0 failed",
		took.Round(time.Second), rssBefore, peakRSS, hwm, peakDisk, finalDisk, chats.Load())
	if p := os.Getenv("PLK_REAL_OUT"); p != "" {
		b, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if len(imps) != 2 {
		t.Fatalf("want 2 imports logged, got %d", len(imps))
	}
}

// docExample is the sh block of docs/engine-packages.md under "### Example:
// an upstream release to a served package".
func docExample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "engine-packages.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	i := strings.Index(doc, "### Example: an upstream release to a served package")
	if i < 0 {
		t.Fatal("no example in docs/engine-packages.md")
	}
	rest := doc[i:]
	j := strings.Index(rest, "```sh\n")
	k := strings.Index(rest[j+6:], "```")
	if j < 0 || k < 0 {
		t.Fatal("the example has no sh block")
	}
	return rest[j+6 : j+6+k]
}

// procKiB reads a field of /proc/<pid>/status in KiB (0 when it cannot).
func procKiB(pid int, field string) int64 {
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), field+":"); ok {
			n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			return n
		}
	}
	return 0
}

// diskBytes is the size of the regular files under dir, each hard-linked
// file counted once.
func diskBytes(dir string) int64 {
	var n int64
	seen := map[uint64]bool{}
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if ino, ok := inode(fi); ok {
			if seen[ino] {
				return nil
			}
			seen[ino] = true
		}
		n += fi.Size()
		return nil
	})
	return n
}
