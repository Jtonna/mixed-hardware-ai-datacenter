package pool

import (
	"strings"
	"testing"
)

// programs_status is optional: the feed shows it when the agent sends it,
// is empty for an agent that does not (any build before it), and a
// value of the wrong type is dropped without failing the heartbeat.
func TestFeedProgramsStatus(t *testing.T) {
	const base = `"agent_start_id":"s1","seq":1,"uptime_s":3,"role":"idle","launch_id":null,"programs_ready":false,"programs_error":null,
		"model_source":{"kind":"push"},"mem_available_mib":9000,"devices":[]`
	for _, c := range []struct{ name, extra, want string }{
		{"sent", `,"programs_status":"downloading llama-server (file 1 of 2): 112 of 250 MiB, attempt 1 of 3"`, "downloading llama-server (file 1 of 2): 112 of 250 MiB, attempt 1 of 3"},
		{"older agent", ``, ""},
		{"wrong type", `,"programs_status":42`, ""},
		{"too long", `,"programs_status":"` + strings.Repeat("a", 1000) + `"`, strings.Repeat("a", maxProgramsStatus)},
		// é is 2 bytes and straddles byte 300: the cut goes before it, not through it.
		{"cut on a character", `,"programs_status":"` + strings.Repeat("a", maxProgramsStatus-1) + "é" + `"`, strings.Repeat("a", maxProgramsStatus-1)},
	} {
		r := newRig(t)
		r.p.Register(regReq("02:00:00:00:00:74"))
		if res := r.p.Heartbeat("02:00:00:00:00:74", []byte("{"+base+c.extra+"}")); res.Status != 200 {
			t.Fatalf("%s: heartbeat %+v", c.name, res)
		}
		if got := r.p.Facts()[0].ProgramsStatus; got != c.want {
			t.Errorf("%s: programs_status %q, want %q", c.name, got, c.want)
		}
	}
}
