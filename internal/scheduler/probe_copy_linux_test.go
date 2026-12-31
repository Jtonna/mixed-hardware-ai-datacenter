package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/forkcheck"
)

func copyTool(t *testing.T) (src string, f enginestore.File) {
	t.Helper()
	body := forkcheck.Program("ok")
	src = filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(src, body, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	return src, enginestore.File{Path: "tools/tool", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}

// The copy of a tool is opened only while no fork is under way.
func TestToolCopyWaitsForAFork(t *testing.T) {
	src, f := copyTool(t)
	dir := filepath.Join(t.TempDir(), "bin")
	syscall.ForkLock.Lock() // as a fork does
	done := make(chan error, 1)
	go func() {
		_, err := copyVerified(src, dir, f)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	_, serr := os.Stat(filepath.Join(dir, "tool"))
	syscall.ForkLock.Unlock()
	if !os.IsNotExist(serr) {
		t.Errorf("the copy was opened during a fork: %v", serr)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A tool just copied starts while other programs are started all the time:
// none of their children holds it open ("text file busy").
func TestCopiedToolStartsWhileOthersFork(t *testing.T) {
	src, f := copyTool(t)
	root := t.TempDir()
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				exec.Command("/bin/true").Run()
			}
		})
	}
	defer wg.Wait()
	defer stop.Store(true)
	for i := range 150 {
		dir := filepath.Join(root, fmt.Sprint(i))
		bin, err := copyVerified(src, dir, f)
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.Command(bin).Run(); err != nil {
			t.Errorf("start %d: %v", i, err)
		}
		os.RemoveAll(dir)
	}
}
