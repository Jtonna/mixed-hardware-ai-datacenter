package llama_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// With R5, single.star's plans also carry what the measurements need:
// log_match (the library's LOG_MATCH), measure_key (measure_key's
// "llama/<model file>/c<ctx>/<hash>"), on_end (load_log_on_end bound) and
// reduce_args (the checkpoint, parallel, placement and live arguments), and
// each role carries the digest of the programs it runs (Role.Digest, the
// measurement rows' key, review M6). The
// golden plans were written before these fields existed: each plan is
// checked for them here and they are cleared, so the rest must still equal
// the golden unchanged (the roles' needs included: with nothing measured,
// learned_need gives the stated figure).
type r5Fields struct{ logMatch string }

// check checks and clears pl's R5 fields; key names the case.
func (f *r5Fields) check(t *testing.T, key string, pl *script.Plan) {
	t.Helper()
	m := map[string]any{"log_match": pl.LogMatch, "measure_key": pl.MeasureKey, "on_end": pl.OnEnd, "reduce_args": pl.ReduceArgs}
	f.checkMap(t, key, m)
	pl.LogMatch, pl.MeasureKey, pl.OnEnd, pl.ReduceArgs = nil, "", false, ""
	for i := range pl.Roles {
		f.checkDigest(t, key, pl.Roles[i].Digest)
		pl.Roles[i].Digest = ""
	}
}

func (f *r5Fields) checkDigest(t *testing.T, key, d string) {
	t.Helper()
	if !strings.HasPrefix(d, "files:") && !strings.HasPrefix(d, "image:") && !strings.HasPrefix(d, "build:") {
		t.Errorf("%s: role digest %q, want files:, image: or build:", key, d)
	}
}

// checkMap is check on a plan decoded from JSON; it deletes the keys.
func (f *r5Fields) checkMap(t *testing.T, key string, m map[string]any) {
	t.Helper()
	lm, _ := json.Marshal(m["log_match"])
	if f.logMatch == "" {
		f.logMatch = string(lm)
	}
	if string(lm) != f.logMatch || !strings.Contains(f.logMatch, "buffer size") {
		t.Errorf("%s: log_match %s, want the library's LOG_MATCH (%s)", key, lm, f.logMatch)
	}
	if k, _ := m["measure_key"].(string); !strings.HasPrefix(k, "llama/") || strings.Count(k, "/") < 3 {
		t.Errorf("%s: measure_key %q, want llama/<model>/c<ctx>/<hash>", key, k)
	}
	if on, _ := m["on_end"].(bool); !on {
		t.Errorf("%s: no on_end", key)
	}
	var ra map[string]any
	if s, _ := m["reduce_args"].(string); json.Unmarshal([]byte(s), &ra) != nil || ra["placement"] == nil || ra["live"] == nil {
		t.Errorf("%s: reduce_args %q, want the placement and live arguments", key, m["reduce_args"])
	}
	for _, k := range []string{"log_match", "measure_key", "on_end", "reduce_args"} {
		delete(m, k)
	}
	roles, _ := m["roles"].([]any)
	for _, r := range roles {
		if rm, ok := r.(map[string]any); ok {
			d, _ := rm["digest"].(string)
			f.checkDigest(t, key, d)
			delete(rm, "digest")
		}
	}
}
