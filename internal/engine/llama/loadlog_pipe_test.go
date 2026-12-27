package llama_test

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// Copies of the internal tests' helpers.
func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func devByName(s engine.LoadStats, name string) (engine.DeviceMem, bool) {
	for _, d := range s.Devices {
		if d.Name == name {
			return d, true
		}
	}
	return engine.DeviceMem{}, false
}

// stdout and stderr feed one LoadLog through separate writers, concurrently.
func TestLoadLogInterleavedStreams(t *testing.T) {
	l := llama.NewLoadLog()
	var wg sync.WaitGroup
	for s := 0; s < 4; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			w := instance.NewLineWriter(l.Feed)
			for i := 0; i < 200; i++ {
				fmt.Fprintf(w, "noise %d\nllama_kv_cache: CUDA0 KV buffer size = 1.00 MiB\n", i)
			}
			w.Close()
		}(s)
	}
	wg.Wait()
	if got := l.Snapshot().Devices[0].KVMiB; !near(got, 800) {
		t.Fatalf("KV = %v want 800", got)
	}
}

// readFixture feeds a testdata log through a LineWriter in odd-sized chunks,
// as a child's pipe would deliver it.
func readFixture(t *testing.T, name string) engine.LoadStats {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	l := llama.NewLoadLog()
	w := instance.NewLineWriter(l.Feed)
	for len(b) > 0 {
		n := min(37, len(b))
		w.Write(b[:n])
		b = b[n:]
	}
	w.Close()
	return l.Snapshot()
}

// Real lines (with llama.cpp's "0.01.119.248 I " prefix) from the first
// hardware test, run with -lv 4.
func TestLoadLogRealFixturesWithTimestampPrefix(t *testing.T) {
	s := readFixture(t, "llama-lv4-ps5-aw-pool.log")
	a, ok1 := devByName(s, "RPC0[192.0.2.122:50052]")
	b, ok2 := devByName(s, "RPC0[192.0.2.3:50052]")
	c, ok3 := devByName(s, "CPU_Mapped")
	if !ok1 || !ok2 || !ok3 || !near(a.ModelMiB, 4257.94) || !near(b.ModelMiB, 2518.93) || !c.Host || !near(c.ModelMiB, 540) {
		t.Fatalf("devices = %+v", s.Devices)
	}
	if !near(s.TotalMiB(), 4257.94+2518.93) || !near(s.HostMiB(), 540) {
		t.Errorf("total %v host %v", s.TotalMiB(), s.HostMiB())
	}

	s = readFixture(t, "llama-lv4-ps5-single.log")
	if d, ok := devByName(s, "RPC0[192.0.2.101:50052]"); !ok || !near(d.ModelMiB, 6776.84) {
		t.Fatalf("devices = %+v", s.Devices)
	}

	// An OOM tail has no buffer-size lines and must not invent any.
	if s := readFixture(t, "llama-lv4-local-oom.log"); len(s.Devices) != 0 {
		t.Fatalf("devices from an error tail: %+v", s.Devices)
	}
}

// Model, KV (two sliding-window buffers per device) and compute lines
// together reproduce the figures /api/status showed for the run.
func TestLoadLogGemmaTwoDeviceFixture(t *testing.T) {
	s := readFixture(t, "llama-lv4-gemma-aw-local.log")
	rpc, _ := devByName(s, "RPC0[192.0.2.3:50052]")
	cuda, _ := devByName(s, "CUDA0")
	if !near(rpc.TotalMiB(), 3679.04) || !near(cuda.TotalMiB(), 4151.53) {
		t.Fatalf("rpc %+v cuda %+v", rpc, cuda)
	}
	if !near(s.TotalMiB(), 7830.57) || !near(s.HostMiB(), 540+113.11) {
		t.Errorf("total %v host %v", s.TotalMiB(), s.HostMiB())
	}
}
