package measure

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
)

func openDB(t *testing.T) *bench.Store {
	t.Helper()
	db, err := bench.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func row(key, node string, at time.Time) Row {
	return Row{ID: ID{Key: key, Node: node, Engine: "e", Digest: "b1"}, Profile: "p", Role: "main", Serves: true,
		Need: Need{DeviceMiB: 1000, RAMMiB: 200}, Loads: 1, ReadyAt: at, UpdatedAt: at}
}

// A row comes back as written, after the store is opened again.
func TestStoreRoundTripAcrossOpen(t *testing.T) {
	db := openDB(t)
	st, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	r := row("k", "n1", t0)
	r.PeakMiB, r.LastPeakMiB, r.PeakAt = 1300, 1250, t0.Add(time.Minute)
	r.Reduced, r.ReducedAt, r.Lines = json.RawMessage(`{"total_mib":1234.5}`), t0, 7
	r.AddKill(Kill{Reason: "oom_kill", At: t0, Need: Need{DeviceMiB: 900}})
	st.now = func() time.Time { return t0.Add(time.Hour) }
	if err := st.Put(r); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	st2.now = st.now
	got, skipped, err := st2.All()
	if err != nil || len(skipped) > 0 || len(got) != 1 {
		t.Fatalf("all: %+v %+v %v", got, skipped, err)
	}
	g := got[0]
	r.Schema = Schema
	if g.ID != r.ID || g.PeakMiB != 1300 || string(g.Reduced) != `{"total_mib":1234.5}` || len(g.Kills) != 1 || !g.Kills[0].At.Equal(t0) ||
		!g.UpdatedAt.Equal(t0) || g.Need != r.Need || g.Lines != 7 {
		t.Fatalf("got %+v\nwant %+v", g, r)
	}
}

// The script's view keeps a fixed key order and gives "" for unset times
// and {} for no reducer result.
func TestScriptDoc(t *testing.T) {
	r := row("k", "n1", t0)
	r.AddKill(Kill{Reason: "watchdog", At: t0, Need: Need{DeviceMiB: 900, RAMMiB: 10}})
	got := string(r.ScriptDoc())
	want := `{"key":"k","node":"n1","engine":"e","digest":"b1","build":"","profile":"p","role":"main","need":{"device_mib":1000,"ram_mib":200},` +
		`"loads":1,"ready_at":"2026-12-01T10:00:00Z","peak_mib":0,"last_peak_mib":0,"peak_at":"","cycle_peak_mib":0,"cycle_peak_at":"","peaks_from":"","reduced":{},"reduced_at":"",` +
		`"reduce_error":"","lines":0,"lines_dropped":0,"kills":[{"reason":"watchdog","at":"2026-12-01T10:00:00Z","device_mib":900,"ram_mib":10}],` +
		`"reduced_end":{},"reduced_end_at":"","reduce_end_error":"","end_lines":0,"end_lines_dropped":0,"reduced_by":"","reduced_end_by":"","reduced_end_of":{},"reduced_end_floor":{}}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestAddKillKeepsTheNewest(t *testing.T) {
	var r Row
	for i := 0; i < MaxKills+3; i++ {
		r.AddKill(Kill{Reason: fmt.Sprint(i)})
	}
	if len(r.Kills) != MaxKills || r.Kills[0].Reason != "3" || r.Kills[MaxKills-1].Reason != fmt.Sprint(MaxKills+2) {
		t.Fatalf("%+v", r.Kills)
	}
}

func TestPutRefusesBadRows(t *testing.T) {
	st, err := Open(openDB(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]Row{
		"no key":     {ID: ID{Node: "n", Engine: "e", Digest: "b"}},
		"not json":   {ID: ID{Key: "k", Node: "n", Engine: "e", Digest: "b"}, Reduced: json.RawMessage(`{`)},
		"too large":  {ID: ID{Key: "k", Node: "n", Engine: "e", Digest: "b"}, Reduced: json.RawMessage(`"` + strings.Repeat("x", MaxReducedBytes) + `"`)},
		"many kills": {ID: ID{Key: "k", Node: "n", Engine: "e", Digest: "b"}, Kills: make([]Kill, MaxKills+1)},
	} {
		if err := st.Put(r); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
}

// Past MaxRowsPerKey a key loses its oldest rows; other keys keep theirs.
func TestRowsPerKeyBound(t *testing.T) {
	st, err := Open(openDB(t))
	if err != nil {
		t.Fatal(err)
	}
	if st.perKey != MaxRowsPerKey || st.total != MaxRows {
		t.Fatalf("bounds %d %d", st.perKey, st.total)
	}
	if err := st.Put(row("other", "n", t0)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxRowsPerKey+5; i++ {
		if err := st.Put(row("k", fmt.Sprintf("n%03d", i), t0.Add(time.Duration(i+1)*time.Minute))); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := st.All()
	if err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, r := range got {
		n[r.Key]++
		if r.Key == "k" && r.Node < "n005" {
			t.Fatalf("old row %s kept", r.ID)
		}
	}
	if n["k"] != MaxRowsPerKey || n["other"] != 1 {
		t.Fatalf("rows %v", n)
	}
}

// Past MaxRows in all, the rows updated longest ago go.
func TestTotalRowsBound(t *testing.T) {
	st, err := Open(openDB(t))
	if err != nil {
		t.Fatal(err)
	}
	st.total = 40 // MaxRows, scaled down: the rule is the same
	for i := 0; i < st.total+10; i++ {
		if err := st.Put(row(fmt.Sprintf("k%05d", i), "n", t0.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := st.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != st.total || got[0].Key != "k00010" {
		t.Fatalf("%d rows, first %s", len(got), got[0].Key)
	}
}

// A row not updated within MaxAge is dropped when the store opens.
func TestOldRowsDroppedAtOpen(t *testing.T) {
	db := openDB(t)
	st, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, r := range []Row{row("old", "n", now.Add(-MaxAge-time.Hour)), row("new", "n", now.Add(-MaxAge+time.Hour))} {
		if err := st.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	st2, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := st2.All()
	if err != nil || len(got) != 1 || got[0].Key != "new" {
		t.Fatalf("%+v %v", got, err)
	}
}

// A row of another version or that cannot be read is skipped, not fatal.
func TestUnusableRowsAreSkipped(t *testing.T) {
	db := openDB(t)
	st, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(row("good", "n", t0)); err != nil {
		t.Fatal(err)
	}
	for _, doc := range []string{`{"schema":99}`, `not json`} {
		if _, err := db.DB().Exec(`INSERT INTO script_measurements (key, node, engine, digest, updated_at, doc) VALUES (?, 'n', 'e', 'b', 1, ?)`, doc, doc); err != nil {
			t.Fatal(err)
		}
	}
	// release review S1: a row Check refuses (here 17 kills, at most 8) is
	// skipped too, with Check's reason, or it would freeze: every later
	// write of it is refused
	bad := row("bad", "n", t0)
	bad.Schema = Schema
	for i := 0; i <= MaxKills; i++ {
		bad.Kills = append(bad.Kills, Kill{Reason: "oom_kill", At: t0})
	}
	doc, _ := json.Marshal(bad)
	if _, err := db.DB().Exec(`INSERT INTO script_measurements (key, node, engine, digest, updated_at, doc) VALUES ('bad', 'n', 'e', 'b', 1, ?)`, string(doc)); err != nil {
		t.Fatal(err)
	}
	got, skipped, err := st.All()
	if err != nil || len(got) != 1 || len(skipped) != 3 {
		t.Fatalf("got %+v skipped %+v err %v", got, skipped, err)
	}
	var reasons []string
	for _, s := range skipped {
		reasons = append(reasons, s.ID.Key+": "+s.Reason)
	}
	if !slices.ContainsFunc(reasons, func(r string) bool {
		return strings.HasPrefix(r, "bad: breaks the store's bounds: ") && strings.Contains(r, "kill")
	}) {
		t.Fatalf("reasons %q", reasons)
	}
}

func TestFilter(t *testing.T) {
	f := NewFilter([]*regexp.Regexp{regexp.MustCompile(`buffer size`), regexp.MustCompile(`^ready$`)})
	f.Feed("x model buffer size = 1 MiB")
	f.Feed("noise")
	f.Feed("ready")
	f.Feed(strings.Repeat("y", MaxLineBytes) + " buffer size") // the match is past the cut
	long := "buffer size " + strings.Repeat("z", 2*MaxLineBytes)
	f.Feed(long)
	lines, dropped := f.Take()
	if len(lines) != 3 || lines[1] != "ready" || len(lines[2]) != MaxLineBytes || dropped != 0 {
		t.Fatalf("%q %d", lines, dropped)
	}
	f.Feed("after buffer size")
	if l, d := f.Take(); len(l) != 0 || d != 0 {
		t.Fatalf("fed after take: %q %d", l, d)
	}
}

func TestFilterKeepsAtMostMaxLines(t *testing.T) {
	f := NewFilter([]*regexp.Regexp{regexp.MustCompile(`.`)})
	for i := 0; i < MaxLines+7; i++ {
		f.Feed(fmt.Sprint(i))
	}
	lines, dropped := f.Take()
	if len(lines) != MaxLines || dropped != 7 || lines[0] != "0" {
		t.Fatalf("%d lines, %d dropped", len(lines), dropped)
	}
}

// Review N1 (second round): a row written with a clock behind the rows
// already there is the oldest by updated_at, and still kept: the prune
// takes the others.
func TestPruneKeepsTheRowJustWritten(t *testing.T) {
	st, err := Open(openDB(t))
	if err != nil {
		t.Fatal(err)
	}
	st.perKey = 3
	for i := 0; i < 3; i++ {
		if err := st.Put(row("k", fmt.Sprintf("n%d", i), t0.Add(time.Duration(i+1)*time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Put(row("k", "late", t0)); err != nil { // a clock an hour behind them all
		t.Fatal(err)
	}
	got, _, err := st.All()
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]bool{}
	for _, r := range got {
		nodes[r.Node] = true
	}
	if len(got) != 3 || !nodes["late"] || nodes["n0"] {
		t.Fatalf("rows %v: want the row just written kept and n0 dropped", nodes)
	}
}

// Each profile's own end result stays when another profile on the key
// writes one; the latest is ReducedEnd; the oldest writer gives way past
// MaxEndWriters; the script reads them by profile.
func TestSetReducedEndKeepsEachProfilesOwn(t *testing.T) {
	r := row("k", "n1", t0)
	r.SetReducedEnd("A", json.RawMessage(`{"x":8}`), t0)
	r.SetReducedEnd("B", json.RawMessage(`{"x":0}`), t0.Add(time.Minute))
	if string(r.ReducedEnd) != `{"x":0}` || r.ReducedEndBy != "B" || len(r.EndOf) != 2 || string(r.EndOf[0].Result) != `{"x":8}` {
		t.Fatalf("%s by %s, of %+v", r.ReducedEnd, r.ReducedEndBy, r.EndOf)
	}
	r.SetReducedEnd("A", json.RawMessage(`{"x":9}`), t0.Add(2*time.Minute))
	if len(r.EndOf) != 2 || r.EndOf[0].Profile != "B" || string(r.EndOf[1].Result) != `{"x":9}` {
		t.Fatalf("of %+v", r.EndOf)
	}
	if !strings.Contains(string(r.ScriptDoc()), `"reduced_end_of":{"A":{"x":9},"B":{"x":0}}`) {
		t.Fatalf("doc %s", r.ScriptDoc())
	}
	for i := 0; i < MaxEndWriters; i++ {
		r.SetReducedEnd(fmt.Sprint("P", i), json.RawMessage(`{}`), t0)
	}
	if len(r.EndOf) != MaxEndWriters || r.EndOf[0].Profile != "P0" {
		t.Fatalf("of %+v", r.EndOf)
	}
	if err := Check(r); err != nil {
		t.Fatal(err)
	}
	r.EndOf = append(r.EndOf, EndResult{Profile: "Q", Result: json.RawMessage(`{}`)})
	if err := Check(r); err == nil {
		t.Fatal("too many end results stored")
	}
}

// The floor keeps each name's largest number from any profile's result,
// past the eviction of that profile's own; other values and new names past
// the bound are left out.
func TestSetReducedEndKeepsTheFloor(t *testing.T) {
	r := row("k", "n1", t0)
	r.SetReducedEnd("A", json.RawMessage(`{"floor":{"x":50,"s":"no"}}`), t0)
	for i := 0; i < MaxEndWriters; i++ {
		r.SetReducedEnd(fmt.Sprint("B", i), json.RawMessage(`{"floor":{"x":0.01}}`), t0)
	}
	if r.EndFloor["x"] != 50 || len(r.EndFloor) != 1 || slices.ContainsFunc(r.EndOf, func(e EndResult) bool { return e.Profile == "A" }) {
		t.Fatalf("floor %v, of %+v", r.EndFloor, r.EndOf)
	}
	if !strings.Contains(string(r.ScriptDoc()), `"reduced_end_floor":{"x":50}`) {
		t.Fatalf("doc %s", r.ScriptDoc())
	}
	keys := map[string]any{}
	for i := 0; i < MaxFloorKeys+3; i++ {
		keys[fmt.Sprintf("k%02d", i)] = i
	}
	b, _ := json.Marshal(map[string]any{"floor": keys})
	r.SetReducedEnd("C", b, t0)
	if len(r.EndFloor) != MaxFloorKeys || r.EndFloor["x"] != 50 {
		t.Fatalf("floor %v", r.EndFloor)
	}
	if err := Check(r); err != nil {
		t.Fatal(err)
	}
}
