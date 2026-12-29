package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// GET /api/measurements lists the rows (none here) with its bounds, and
// refuses a bad limit or key; there is no write route beside it.
func TestMeasurementsListIsReadOnlyAndBounded(t *testing.T) {
	e, _, _ := cfgEnv(t)
	code, got := e.cdo("GET", "/api/measurements", "", nil)
	if code != 200 {
		t.Fatalf("list: %d %v", code, got)
	}
	if rows, ok := got["measurements"].([]any); !ok || len(rows) != 0 || got["total"] != float64(0) || got["limit"] != float64(100) {
		t.Fatalf("answer %v", got)
	}
	if code, got := e.cdo("GET", "/api/measurements?key=llama/x&limit=99999", "", nil); code != 200 || got["limit"] != float64(4096) || got["key"] != "llama/x" {
		t.Fatalf("clamped: %d %v", code, got)
	}
	for _, q := range []string{"?limit=0", "?limit=x", "?key=" + strings.Repeat("k", 201)} {
		if code, _ := e.cdo("GET", "/api/measurements"+q, "", nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, code)
		}
	}
	for _, m := range []string{"POST", "PUT", "DELETE"} {
		if code, _ := e.cdo(m, "/api/measurements", "{}", nil); code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
			t.Errorf("%s: %d, want no such route", m, code)
		}
	}
}

// The row's JSON names.
func TestMeasurementViewShape(t *testing.T) {
	at := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	v := scheduler.MeasurementView{Key: "k", Node: "n", Engine: "e", Digest: "files:d", Build: "b", Loads: 2, NeedDeviceMiB: 4000, PeakMiB: 4100,
		Reduced: `{"x":1}`, Kills: 1, LastKill: "oom_kill at ...", UpdatedAt: at, EndFloor: `{"f":2}`}
	b, _ := json.Marshal(jsonView(v))
	var m map[string]any
	json.Unmarshal(b, &m)
	for k, want := range map[string]any{"key": "k", "digest": "files:d", "build": "b", "loads": float64(2), "need_device_mib": float64(4000), "peak_mib": float64(4100),
		"reduced": `{"x":1}`, "kills": float64(1), "last_kill": "oom_kill at ...", "end_floor": `{"f":2}`} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v (%s)", k, m[k], want, b)
		}
	}
}
