package llama

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
)

// Real-format lines at llama.cpp 330f0189 (see loadlog.go for source lines).
const sampleLoadLog = `llama_model_loader: loaded meta data with 35 key-value pairs
load_tensors: offloaded 49/49 layers to GPU
load_tensors:   CPU_Mapped model buffer size =   360.00 MiB
load_tensors:  RPC0[192.0.2.2:50052] model buffer size =  4000.50 MiB
load_tensors:  RPC0[192.0.2.3:50052] model buffer size =  3000.25 MiB
load_tensors:        CUDA0 model buffer size =  1000.00 MiB
llama_context: n_ctx         = 8192
llama_kv_cache:  RPC0[192.0.2.2:50052] KV buffer size =   200.00 MiB
llama_kv_cache:  RPC0[192.0.2.3:50052] KV buffer size =   150.00 MiB
llama_kv_cache:      CUDA0 KV buffer size =    50.00 MiB
llama_kv_cache:      CUDA0 rotation buffer size =     1.00 MiB
llama_context:  CUDA_Host  output buffer size =     0.98 MiB
llama_context: CUDA0 compute buffer size is 266.0000 MiB, matches expectation of 266.0000 MiB
llama_context:      CUDA0 compute buffer size =   266.00 MiB
llama_context:  RPC0[192.0.2.2:50052] compute buffer size =   100.00 MiB
llama_context:  RPC0[192.0.2.3:50052] compute buffer size =    90.00 MiB
llama_context:  CUDA_Host compute buffer size =    20.00 MiB
`

func feedAll(l *LoadLog, s string) {
	for _, line := range strings.Split(s, "\n") {
		l.Feed(line)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestLoadLogSample(t *testing.T) {
	l := NewLoadLog()
	feedAll(l, sampleLoadLog)
	s := l.Snapshot()

	want := map[string][3]float64{ // model, kv, compute
		"RPC0[192.0.2.2:50052]": {4000.50, 200, 100},
		"RPC0[192.0.2.3:50052]": {3000.25, 150, 90},
		"CUDA0":                 {1000, 50, 266},
	}
	got := map[string]engine.DeviceMem{}
	for _, d := range s.Devices {
		got[d.Name] = d
	}
	for name, w := range want {
		d, ok := got[name]
		if !ok {
			t.Fatalf("device %q missing; have %v", name, s.Devices)
		}
		if d.Host || !near(d.ModelMiB, w[0]) || !near(d.KVMiB, w[1]) || !near(d.ComputeMiB, w[2]) {
			t.Errorf("%s = %+v, want %v", name, d, w)
		}
	}
	if !near(got["CUDA0"].TotalMiB(), 1316) {
		t.Errorf("CUDA0 total = %v", got["CUDA0"].TotalMiB())
	}
	// grand sum counts devices only; host buffers are reported separately
	wantTotal := 4000.50 + 200 + 100 + 3000.25 + 150 + 90 + 1000 + 50 + 266
	if !near(s.TotalMiB(), wantTotal) {
		t.Errorf("TotalMiB = %v want %v", s.TotalMiB(), wantTotal)
	}
	if !near(s.HostMiB(), 360+20) {
		t.Errorf("HostMiB = %v want 380", s.HostMiB())
	}
	if len(s.Devices) != 5 { // 3 devices + CPU_Mapped + CUDA_Host
		t.Errorf("devices = %d: %+v", len(s.Devices), s.Devices)
	}
	// first-seen order is stable
	if s.Devices[0].Name != "CPU_Mapped" || s.Devices[1].Name != "RPC0[192.0.2.2:50052]" {
		t.Errorf("order: %+v", s.Devices)
	}
}

func TestLoadLogIgnoresNoise(t *testing.T) {
	l := NewLoadLog()
	for _, line := range []string{
		"", "   ", "garbage", "model buffer size =", "CUDA0 model buffer size = abc MiB",
		"CUDA0 model buffer size = 12.5 GiB", "\x00\x01\x02 binary", strings.Repeat("x", 100000),
		"CUDA0 output buffer size = 5.00 MiB", "CUDA0 rotation buffer size = 5.00 MiB",
		"CUDA0 compute buffer size is 5.0000 MiB, matches expectation of 5.0000 MiB",
		"CUDA0 compute buffer size of 5.0000 MiB, does not match expectation of 6.0000 MiB",
	} {
		l.Feed(line)
	}
	if s := l.Snapshot(); len(s.Devices) != 0 || s.TotalMiB() != 0 {
		t.Fatalf("expected nothing, got %+v", s)
	}
}

func TestLoadLogAccumulatesRepeatedKinds(t *testing.T) {
	// SWA models log two KV buffers per device.
	l := NewLoadLog()
	l.Feed("llama_kv_cache: CUDA0 KV buffer size = 100.00 MiB")
	l.Feed("llama_kv_cache: CUDA0 KV buffer size = 25.50 MiB")
	d := l.Snapshot().Devices[0]
	if !near(d.KVMiB, 125.5) {
		t.Fatalf("KV = %v", d.KVMiB)
	}
}

func TestLoadLogSnapshotIsACopy(t *testing.T) {
	l := NewLoadLog()
	l.Feed("CUDA0 model buffer size = 1.00 MiB")
	s := l.Snapshot()
	s.Devices[0].ModelMiB = 99
	l.Feed("CUDA0 model buffer size = 1.00 MiB")
	if got := l.Snapshot().Devices[0].ModelMiB; !near(got, 2) {
		t.Fatalf("got %v", got)
	}
}

func devByName(s engine.LoadStats, name string) (engine.DeviceMem, bool) {
	for _, d := range s.Devices {
		if d.Name == name {
			return d, true
		}
	}
	return engine.DeviceMem{}, false
}

func TestLoadStatsDeviceCountIgnoresHostRows(t *testing.T) {
	l := NewLoadLog()
	for _, line := range []string{
		"load_tensors:   CPU_Mapped model buffer size =   300.00 MiB",
		"load_tensors: RPC0[192.0.2.2:50052] model buffer size =  7000.00 MiB",
		"load_tensors:        CUDA0 model buffer size =  1000.00 MiB",
		"llama_context:        CPU compute buffer size =    20.00 MiB",
		"load_tensors:  CUDA_Host model buffer size =    10.00 MiB",
	} {
		l.Feed(line)
	}
	s := l.Snapshot()
	if got := s.DeviceCount(); got != 2 {
		t.Fatalf("DeviceCount = %d (%+v), want 2", got, s.Devices)
	}
}

// Real order of a desktop MTP load (CUDA0 plus two RPC workers): the target
// context reserves, the MTP draft context reserves twice, then the target
// re-reserves. Each reservation replaces its scheduler's previous one.
var mtpRounds = []string{
	"2.03.650.100 I llama_context: constructing llama_context",
	"2.03.650.101 I sched_reserve: reserving ...",
	"2.03.650.102 I sched_reserve: RPC0[10.0.0.101:50052] compute buffer size =   471.30 MiB",
	"2.03.650.103 I sched_reserve: RPC0[10.0.0.114:50052] compute buffer size =   467.29 MiB",
	"2.03.650.104 I sched_reserve:        CPU compute buffer size =   180.78 MiB",
	"2.03.650.105 I sched_reserve:      CUDA0 compute buffer size =   727.80 MiB",
	"2.03.650.106 I sched_reserve: graph: nodes = 6864, splits = 4, input objects = 6, input tensors = 20",
	"2.03.650.107 I sched_reserve: reserve took 555.08 ms, sched copies = 4",
	"2.03.650.108 I common_speculative_init_result: creating MTP draft context against the target model 'x'",
	"2.03.650.109 I llama_context: constructing llama_context",
	"2.03.650.110 I llama_kv_cache:      CUDA0 KV buffer size =   136.00 MiB",
	"2.03.650.111 I llama_kv_cache:      CUDA0 KV buffer size =    34.00 MiB",
	"2.03.650.112 I sched_reserve: reserving ...",
	"2.03.650.113 I sched_reserve:      CUDA0 compute buffer size =   738.26 MiB",
	"2.03.650.114 I sched_reserve:        CPU compute buffer size =   204.63 MiB",
	"2.03.650.115 I sched_reserve: graph: nodes = 176, splits = 2, input objects = 2",
	"2.03.650.116 I sched_reserve: reserve took 40.39 ms, sched copies = 4",
	"2.03.650.117 I spec common_specu: adding speculative implementation 'draft-mtp'",
	"2.03.650.118 I h_nextn_dev_alloc:      CUDA0 h_nextn buffer size =    64.03 MiB",
	"2.03.650.119 I sched_reserve: reserving ...",
	"2.03.650.120 I sched_reserve:      CUDA0 compute buffer size =   738.26 MiB",
	"2.03.650.121 I sched_reserve:        CPU compute buffer size =   204.63 MiB",
	"2.03.650.122 I sched_reserve: reserve took 23.08 ms, sched copies = 4",
	"2.03.650.123 I srv    load_model: speculative decoding context initialized",
	"2.03.650.124 I sched_reserve: reserving ...",
	"2.03.650.125 I sched_reserve: RPC0[10.0.0.101:50052] compute buffer size =   471.30 MiB",
	"2.03.650.126 I sched_reserve:      CUDA0 compute buffer size =   727.82 MiB",
	"2.03.650.127 I sched_reserve: RPC0[10.0.0.114:50052] compute buffer size =   467.29 MiB",
	"2.03.650.128 I sched_reserve:        CPU compute buffer size =   180.79 MiB",
	"2.03.650.129 I sched_reserve: graph: nodes = 6864, splits = 4, input objects = 6",
	"2.03.650.130 I sched_reserve: reserve took 177.09 ms, sched copies = 4",
}

// lineIndex returns the position of the n-th (1-based) line containing sub.
func lineIndex(lines []string, sub string, n int) int {
	for i, l := range lines {
		if strings.Contains(l, sub) {
			if n--; n == 0 {
				return i
			}
		}
	}
	panic(sub)
}

func TestLoadLogComputePerSchedulerRounds(t *testing.T) {
	type want struct{ compute, kv float64 }
	cases := []struct {
		name  string
		lines []string
		want  map[string]want
	}{
		{
			name:  "desktop MTP, full log",
			lines: mtpRounds,
			want: map[string]want{
				"CUDA0":                  {727.82 + 738.26, 170},
				"RPC0[10.0.0.101:50052]": {471.30, 0},
				"RPC0[10.0.0.114:50052]": {467.29, 0},
				"CPU":                    {180.79 + 204.63, 0},
			},
		},
		{
			name:  "mid-load after the third round",
			lines: mtpRounds[:lineIndex(mtpRounds, "reserve took", 3)+1],
			want: map[string]want{
				"CUDA0":                  {727.80 + 738.26, 170},
				"RPC0[10.0.0.101:50052]": {471.30, 0},
				"CPU":                    {180.78 + 204.63, 0},
			},
		},
		{
			// The open fourth round has only two of its names so far.
			name:  "mid-load inside the target re-reserve",
			lines: mtpRounds[:lineIndex(mtpRounds, "727.82", 1)+1],
			want: map[string]want{
				"CUDA0":                  {727.82 + 738.26, 170},
				"RPC0[10.0.0.101:50052]": {471.30, 0},
				"RPC0[10.0.0.114:50052]": {467.29, 0},
			},
		},
		{
			name: "no MTP, one context re-reserved twice",
			lines: []string{
				"llama_context: constructing llama_context",
				"sched_reserve: reserving ...",
				"sched_reserve:      CUDA0 compute buffer size =   500.00 MiB",
				"sched_reserve:        CPU compute buffer size =    20.00 MiB",
				"sched_reserve: reserve took 100.00 ms, sched copies = 4",
				"sched_reserve: reserving ...",
				"sched_reserve:      CUDA0 compute buffer size =   510.00 MiB",
				"sched_reserve:        CPU compute buffer size =    19.00 MiB",
				"sched_reserve: reserve took 50.00 ms, sched copies = 4",
				"sched_reserve: reserving ...",
				"sched_reserve:      CUDA0 compute buffer size =   505.00 MiB",
				"sched_reserve:        CPU compute buffer size =    21.00 MiB",
				"sched_reserve: reserve took 50.00 ms, sched copies = 4",
			},
			want: map[string]want{"CUDA0": {510, 0}, "CPU": {21, 0}},
		},
		{
			name: "old format, no reserving lines, one reservation",
			lines: []string{
				"llama_kv_cache:      CUDA0 KV buffer size =    50.00 MiB",
				"llama_context:      CUDA0 compute buffer size =   266.00 MiB",
				"llama_context:  RPC0[192.0.2.2:50052] compute buffer size =   100.00 MiB",
				"llama_context:  CUDA_Host compute buffer size =    20.00 MiB",
				"llama_context: graph nodes  = 1000",
			},
			want: map[string]want{"CUDA0": {266, 50}, "RPC0[192.0.2.2:50052]": {100, 0}, "CUDA_Host": {20, 0}},
		},
		{
			// Target and draft share {CUDA0, CPU}: the target's re-reserve
			// folds into the draft scheduler (the documented limit).
			name: "single-device MTP",
			lines: []string{
				"llama_context: constructing llama_context",
				"sched_reserve: reserving ...",
				"sched_reserve:      CUDA0 compute buffer size =   727.80 MiB",
				"sched_reserve:        CPU compute buffer size =   180.78 MiB",
				"sched_reserve: reserve took 500.00 ms, sched copies = 4",
				"llama_context: constructing llama_context",
				"sched_reserve: reserving ...",
				"sched_reserve:      CUDA0 compute buffer size =   738.26 MiB",
				"sched_reserve:        CPU compute buffer size =   204.63 MiB",
				"sched_reserve: reserve took 40.00 ms, sched copies = 4",
				"sched_reserve: reserving ...",
				"sched_reserve:      CUDA0 compute buffer size =   738.26 MiB",
				"sched_reserve:        CPU compute buffer size =   204.63 MiB",
				"sched_reserve: reserve took 20.00 ms, sched copies = 4",
				"sched_reserve: reserving ...",
				"sched_reserve:      CUDA0 compute buffer size =   727.82 MiB",
				"sched_reserve:        CPU compute buffer size =   180.79 MiB",
				"sched_reserve: reserve took 170.00 ms, sched copies = 4",
			},
			// The target's 727.82 folds into the draft's 738.26, so the
			// target row keeps 727.80: 0.02 MiB under the true 1466.08.
			want: map[string]want{"CUDA0": {727.80 + 738.26, 0}, "CPU": {180.78 + 204.63, 0}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := NewLoadLog()
			for _, line := range tc.lines {
				l.Feed(line)
			}
			s := l.Snapshot()
			for name, w := range tc.want {
				d, ok := devByName(s, name)
				if !ok {
					t.Fatalf("%s missing: %+v", name, s.Devices)
				}
				if math.Abs(d.ComputeMiB-w.compute) > 1e-6 || math.Abs(d.KVMiB-w.kv) > 1e-6 {
					t.Errorf("%s compute %v kv %v, want %v %v", name, d.ComputeMiB, d.KVMiB, w.compute, w.kv)
				}
			}
			// Snapshot must not change state: a second one agrees.
			if s2 := l.Snapshot(); fmt.Sprint(s2) != fmt.Sprint(s) {
				t.Errorf("second snapshot differs: %+v vs %+v", s2, s)
			}
		})
	}
}
