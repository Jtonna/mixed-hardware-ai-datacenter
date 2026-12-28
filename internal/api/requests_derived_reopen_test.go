package api

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/usage"
)

type derivedLive struct{}

func (derivedLive) FirstToken() time.Time { return time.Now() }
func (derivedLive) Chunks() int64         { return 10 }

// GET /api/requests and /api/requests/{id} carry the derived marks of rows
// written before a restart: the scheduler opens usage.db again with a new
// Recorder (nothing in memory), and the flags come from the rates_derived
// column (first review, must-fix 1).
func TestRequests_DerivedMarksServedAfterReopen(t *testing.T) {
	dir := t.TempDir()
	o := usage.Options{Dir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	st := usage.Open(o)
	rec := usage.NewRecorder(st)
	write := func(prefill, decode, fromData bool) int64 {
		tr := rec.Queued(usage.Begin{Kind: usage.KindV1, Path: "/v1/chat/completions", Stream: true, Profile: "m", Requested: "m",
			Caller: "anonymous", CallerKind: "default"})
		tr.Started(usage.Placement{}, derivedLive{})
		tr.Ended(usage.End{Status: usage.StatusDone, HTTPStatus: 200, TokensIn: 900, Reused: 100, TokensOut: 300,
			PrefillTPS: 400, DecodeTPS: 14, PrefillMS: -1, DecodeMS: -1,
			DerivedPrefill: prefill, DerivedDecode: decode, FirstTokenFromData: fromData})
		return tr.ID()
	}
	both, decodeOnly, plain := write(true, true, true), write(false, true, false), write(false, false, false)
	flushT(t, st)
	st.Close()

	st2 := usage.Open(o)
	t.Cleanup(func() { st2.Close() })
	e := newEnv(t, chatOK, func(o *Options) { o.Requests = usage.NewRecorder(st2) })
	want := map[int64][3]bool{both: {true, true, true}, decodeOnly: {false, true, false}, plain: {}}
	flags := func(m map[string]any) [3]bool {
		b := func(k string) bool { v, _ := m[k].(bool); return v }
		return [3]bool{b("prefill_tps_derived"), b("decode_tps_derived"), b("first_token_from_data")}
	}
	var page struct {
		Requests []map[string]any `json:"requests"`
	}
	if err := json.Unmarshal([]byte(body(t, e.get("/api/requests?limit=10"))), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Requests) != 3 {
		t.Fatalf("listed %d rows after the reopen, want 3", len(page.Requests))
	}
	for _, row := range page.Requests {
		id := int64(row["id"].(float64))
		if got := flags(row); got != want[id] {
			t.Errorf("/api/requests row %d: prefill, decode, first_data %v, want %v", id, got, want[id])
		}
	}
	for id, w := range want {
		var one map[string]any
		if err := json.Unmarshal([]byte(body(t, e.get(fmt.Sprintf("/api/requests/%d", id)))), &one); err != nil {
			t.Fatal(err)
		}
		if r, ok := one["request"].(map[string]any); ok {
			one = r
		}
		if got := flags(one); got != w {
			t.Errorf("/api/requests/%d: prefill, decode, first_data %v, want %v", id, got, w)
		}
	}
}
