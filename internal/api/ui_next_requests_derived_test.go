package api

import (
	"testing"
	"time"
)

// A rate Potluck derived from its own timing (the row's
// decode_tps_derived / prefill_tps_derived, docs/script-profiles.md, "Derived rates") is
// drawn like a reported one, with a title on its cell that says it is
// derived; a reported rate has no such title. A row whose first token time
// is the stream's first data event says that too.
func TestUIDerivedRatesTitled(t *testing.T) {
	now := time.Now()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	row := func(id int, extra map[string]any) map[string]any {
		r := map[string]any{"id": id, "kind": "v1", "profile": "alpha", "status": "done", "caller": "anonymous", "source_addr": "192.0.2.40",
			"queued_at": ms(-time.Duration(id) * time.Minute), "started_at": ms(-time.Duration(id) * time.Minute), "duration_ms": 3900,
			"tokens_in": 320, "tokens_reused": 0, "prefill_tps": 53.3, "tokens_out": 160, "decode_tps": 48.0,
			"nodes": []any{map[string]any{"id": "02:00:00:00:02:01", "name": "console-01", "role": "host"}}}
		for k, v := range extra {
			r[k] = v
		}
		return r
	}
	rows := []any{
		row(51, map[string]any{"decode_tps_derived": true, "prefill_tps_derived": true}),
		row(52, nil),
		row(53, map[string]any{"decode_tps_derived": true, "first_token_from_data": true}),
	}
	const derived = "Derived" // the fake DOM's selectors take no space inside a value
	cases := []any{map[string]any{"name": "requests: derived rates", "route": "#/requests", "status": ovStatus(now), "width": 1536,
		"expect": []string{"48", "53.3"},
		"has": []string{
			`tr[data-req='51'] td.num[title^='` + derived + `']`,
			`tr[data-req='53'] td.num[title*='recognised']`,
		},
		"count": map[string]int{
			`tr[data-req='51'] td.num[title^='` + derived + `']`: 2,
			`tr[data-req='53'] td.num[title^='` + derived + `']`: 1,
		},
		"none": []string{`tr[data-req='52'] td.num[title^='` + derived + `']`, `tr[data-req='51'] td.num[title*='recognised']`},
	}}
	uiExec(t, map[string]any{"shell": "next", "app": true, "fetch": ovFetch(now, rows, true), "cases": cases})
}
