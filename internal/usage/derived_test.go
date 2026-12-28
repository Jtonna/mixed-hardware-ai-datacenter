package usage

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A rate the proxy derived from its own timing (the engine reported none)
// is stored in the same column as a reported one, and marked by the row's
// message (no schema change: an older scheduler opening the file reads the
// rate and shows the message as text). The row read back, and its JSON,
// say which rate is derived; a reported rate carries no mark, and a row
// whose first token time is the stream's first data event says so.
func TestDerivedRatesAreMarked(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)}
	r, _ := recorderT(t, t.TempDir(), c)

	derived := r.Queued(begin("vllm-model"))
	derived.Started(Placement{}, &fakeLive{})
	e := done(900, 100, 300)
	e.DerivedDecode, e.DerivedPrefill, e.FirstTokenFromData = true, true, true
	derived.Ended(e)

	onlyDecode := r.Queued(begin("vllm-model"))
	onlyDecode.Started(Placement{}, &fakeLive{})
	e = done(900, 100, 300)
	e.DerivedDecode = true
	onlyDecode.Ended(e)

	reported := r.Queued(begin("llama-model"))
	reported.Started(Placement{}, &fakeLive{})
	e = done(900, 100, 300)
	e.FirstTokenFromData = true // no derived rate: the first-token note is not stored
	reported.Ended(e)

	if err := r.Flush(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	get := func(id int64) Request {
		t.Helper()
		g, err := r.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	d, o, p := get(derived.ID()), get(onlyDecode.ID()), get(reported.ID())
	if !d.DecodeDerived || !d.PrefillDerived || !d.FirstTokenFromData || *d.DecodeTPS != 14 || *d.PrefillTPS != 400 {
		t.Errorf("derived row %+v", d)
	}
	for _, want := range []string{MessageDecodeDerived, MessagePrefillDerived, MessageFirstTokenFromData} {
		if !strings.Contains(d.Message, want) {
			t.Errorf("derived row's message %q lacks %q", d.Message, want)
		}
	}
	if !o.DecodeDerived || o.PrefillDerived || o.FirstTokenFromData || o.Message != MessageDecodeDerived {
		t.Errorf("decode-only row %+v", o)
	}
	if p.DecodeDerived || p.PrefillDerived || p.FirstTokenFromData || p.Message != "" {
		t.Errorf("reported row %+v", p)
	}
	b, _ := json.Marshal(d)
	for _, k := range []string{`"decode_tps_derived":true`, `"prefill_tps_derived":true`, `"first_token_from_data":true`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("derived row's JSON lacks %s: %s", k, b)
		}
	}
	b, _ = json.Marshal(p)
	for _, k := range []string{"_derived", "first_token_from_data"} {
		if strings.Contains(string(b), k) {
			t.Errorf("reported row's JSON has %s: %s", k, b)
		}
	}
	// the ended row the log sink gets carries the marks too
	var ended Request
	r2, _ := recorderT(t, t.TempDir(), c)
	r2.SetSink(func(row Request) { ended = row })
	tr := r2.Queued(begin("vllm-model"))
	tr.Started(Placement{}, &fakeLive{})
	e = done(10, 0, 50)
	e.DerivedDecode = true
	tr.Ended(e)
	if !ended.DecodeDerived {
		t.Errorf("the ended row sent live is not marked: %+v", ended)
	}
}

// A failed or cut row is never marked derived: the proxy derives only for
// an answer that ended well.
func TestDerivedMarkOnlyOnDoneRows(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)}
	r, _ := recorderT(t, t.TempDir(), c)
	tr := r.Queued(begin("vllm-model"))
	tr.Started(Placement{}, &fakeLive{})
	tr.Ended(End{Status: StatusFailed, Reason: "stall", Message: "the model stopped sending", TokensIn: -1, Reused: -1, TokensOut: -1,
		PrefillTPS: -1, DecodeTPS: -1, DerivedDecode: true})
	if err := r.Flush(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	g, _ := r.Get(tr.ID())
	if g.DecodeDerived || strings.Contains(g.Message, MessageDecodeDerived) {
		t.Errorf("failed row marked derived: %+v", g)
	}
}

// Only a finished row is marked, even when a cancelled or failed one has
// rates (counted from the stream) and its End says derived: the status
// check is what holds it (first review, mutation M6 survived the test
// above, whose rates were unknown).
func TestDerivedMarkNeedsAFinishedRow(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)}
	r, st := recorderT(t, t.TempDir(), c)
	for _, e := range []End{
		{Status: StatusCancelled, Reason: "client_left", HTTPStatus: 200, TokensIn: 900, Reused: 100, TokensOut: 40,
			PrefillTPS: 400, DecodeTPS: 20, PrefillMS: -1, DecodeMS: -1, DerivedDecode: true, DerivedPrefill: true, FirstTokenFromData: true},
		{Status: StatusFailed, Reason: "aborted", HTTPStatus: 200, TokensIn: 900, Reused: 100, TokensOut: 40,
			PrefillTPS: 400, DecodeTPS: 20, PrefillMS: -1, DecodeMS: -1, DerivedDecode: true, DerivedPrefill: true, FirstTokenFromData: true},
	} {
		tr := r.Queued(begin("vllm-model"))
		tr.Started(Placement{}, &fakeLive{})
		tr.Ended(e)
		if err := r.Flush(ctxT(t)); err != nil {
			t.Fatal(err)
		}
		g, _ := r.Get(tr.ID())
		var col *string
		st.DB().QueryRow(`SELECT rates_derived FROM client_requests WHERE id = ?`, tr.ID()).Scan(&col)
		if g.DecodeTPS == nil || g.DecodeDerived || g.PrefillDerived || g.FirstTokenFromData || col != nil ||
			strings.Contains(g.Message, MessageDecodeDerived) || strings.Contains(g.Message, MessagePrefillDerived) {
			t.Errorf("%s row: decode %v, marks %v %v %v, column %v, message %q", e.Status, g.DecodeTPS,
				g.PrefillDerived, g.DecodeDerived, g.FirstTokenFromData, col, g.Message)
		}
	}
}
