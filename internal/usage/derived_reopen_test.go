package usage

import (
	"testing"
	"time"
)

// The derived marks come back from usage.db itself: after the store is
// closed and opened again, a new Recorder (as after a scheduler restart,
// with nothing in memory) reads them from the rates_derived column, by id,
// in a list, and in a raw scan of the table (first review, must-fix 1:
// deleting the column's read in scanRows passed every test).
func TestDerivedMarksReadBackAfterReopen(t *testing.T) {
	dir := t.TempDir()
	c := &clock{t: time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)}
	r, st := recorderT(t, dir, c)
	type want struct{ prefill, decode, fromData bool }
	cases := []want{{false, true, false}, {true, false, false}, {true, true, true}, {false, false, false}}
	ids := make([]int64, len(cases))
	for i, w := range cases {
		tr := r.Queued(begin("m"))
		tr.Started(Placement{}, &fakeLive{})
		e := done(900, 100, 300)
		e.DerivedPrefill, e.DerivedDecode, e.FirstTokenFromData = w.prefill, w.decode, w.fromData
		tr.Ended(e)
		ids[i] = tr.ID()
	}
	if err := r.Flush(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2 := openT(t, Options{Dir: dir, Now: c.now})
	r2 := NewRecorder(st2)
	check := func(how string, id int64, got Request) {
		t.Helper()
		w := cases[indexOf(ids, id)]
		if got.PrefillDerived != w.prefill || got.DecodeDerived != w.decode || got.FirstTokenFromData != w.fromData {
			t.Errorf("%s, row %d: prefill %v decode %v first_data %v, want %+v", how, id,
				got.PrefillDerived, got.DecodeDerived, got.FirstTokenFromData, w)
		}
	}
	for _, id := range ids {
		g, err := r2.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		check("Get after a reopen", id, g)
	}
	page, err := r2.List(Filter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Requests) != len(ids) {
		t.Fatalf("listed %d rows, want %d", len(page.Requests), len(ids))
	}
	for _, row := range page.Requests {
		check("List after a reopen", row.ID, row)
	}
	rows, err := st2.DB().Query(`SELECT ` + readColumns + ` FROM client_requests ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := scanRows(rows)
	if err != nil || len(got) != len(ids) {
		t.Fatal(err, len(got))
	}
	for _, row := range got {
		check("a scan of the table", row.ID, row)
	}
}

func indexOf(ids []int64, id int64) int {
	for i, v := range ids {
		if v == id {
			return i
		}
	}
	panic("unknown id")
}
