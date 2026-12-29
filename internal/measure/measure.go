// Package measure keeps what the scheduler measured about the processes of
// script profiles, in the scheduler database, so that a profile script can
// read it back (fleet.measured(key, node, engine)) and the figures survive a
// restart.
//
// A row is keyed by the plan's measure key (chosen by the script, or
// "profile:<name>"), the node, the engine and the digest of what the
// process runs (the engine's files for the node's platform, or its
// image): what one process of those bytes took on that node. Not the
// build's name: a new build that differs only in its name or its script
// library runs the same bytes and reads the same rows. It holds the need the role
// stated, the highest memory the node gave up for it after it was ready,
// what the script's log reducer made of its load log, and the last memory
// kills. The package stores and reads rows; it knows no engine and decides
// nothing: the profile's script library decides what a figure means.
package measure

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"
	"unicode/utf8"
)

// Bounds of the store.
const (
	// MaxKills is how many kill events a row keeps (the newest).
	MaxKills = 8
	// MaxEndWriters is how many profiles' own on_end results a row keeps
	// (Row.EndOf).
	MaxEndWriters = 4
	// MaxFloorKeys and MaxFloorKeyBytes bound a row's floor (Row.EndFloor).
	MaxFloorKeys     = 16
	MaxFloorKeyBytes = 64
	// MaxReducedBytes is the largest reducer result a row keeps, as JSON.
	MaxReducedBytes = 16 << 10
	// MaxTextBytes bounds every text field of a row: the reducers' error
	// texts, a kill's reason, and the names (key, node, engine, digest,
	// build, profile, role, node kind). Error texts and reasons are cut to it
	// (Cut); a row with a longer text is refused (Check).
	MaxTextBytes = 512
	// MaxRowsPerKey and MaxRows bound the table; past them the rows
	// updated longest ago go first.
	MaxRowsPerKey = 64
	MaxRows       = 4096
	// MaxAge: a row not updated for this long is dropped when the store
	// opens.
	MaxAge = 180 * 24 * time.Hour
)

// Schema is the version of the row document this build writes and reads.
// A row of another version is skipped (and replaced by the next write).
const Schema = 1

// DB is what the store needs from the scheduler database (bench.Store).
type DB interface {
	DB() *sql.DB
	Write(fn func(*sql.Tx) error) error
}

// ID names one row. Digest is what the process runs (script.Engine
// DigestFor): enginestore.PlatformDigest of the engine's files for the
// node's platform, or the image digest of a container engine.
type ID struct {
	Key    string `json:"key"`
	Node   string `json:"node"`
	Engine string `json:"engine"`
	Digest string `json:"digest"`
}

func (id ID) String() string { return id.Key + "|" + id.Node + "|" + id.Engine + "@" + id.Digest }

// Need is a memory need in MiB.
type Need struct {
	DeviceMiB int64 `json:"device_mib"`
	RAMMiB    int64 `json:"ram_mib"`
}

// Kill is one memory kill of the row's process.
type Kill struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
	// Need is what the role stated when it was killed.
	Need Need `json:"need"`
}

// Row is one stored measurement. Every field but ID is in the document.
type Row struct {
	ID `json:"-"`

	Schema int `json:"schema"`
	// Profile, Role and Serves say which process measured it last;
	// NodeKind is the node's kind then (for the plan's known peak).
	Profile  string `json:"profile"`
	Role     string `json:"role"`
	Serves   bool   `json:"serves"`
	NodeKind string `json:"node_kind,omitempty"`
	// Build is the name of the engine build that wrote the row last (for
	// people: the row is keyed by Digest).
	Build string `json:"build,omitempty"`

	// Need is what the role stated at its last ready load; Loads counts
	// the loads of this row that became ready.
	Need    Need      `json:"need"`
	Loads   int       `json:"loads"`
	ReadyAt time.Time `json:"ready_at,omitzero"`

	// PeakMiB is the most the node gave up for the process after it was
	// ready, over every cycle of this row; LastPeakMiB the last cycle's.
	PeakMiB     int       `json:"peak_mib,omitempty"`
	LastPeakMiB int       `json:"last_peak_mib,omitempty"`
	PeakAt      time.Time `json:"peak_at,omitzero"`

	// CyclePeakMiB is the peak by the rule the scheduler keeps its own
	// profiles' peaks by (kind llama, reserve.go endPeakCycle), so that a
	// script can follow it: a cycle that ends normally (an unload, a ttl,
	// an eviction, a shutdown) sets it to that cycle's peak, one that ends
	// otherwise only raises it, and a memory kill of the instance clears
	// it on every node of the instance (the cycle the kill ends adds
	// nothing). CyclePeakAt is when it was set.
	CyclePeakMiB int       `json:"cycle_peak_mib,omitempty"`
	CyclePeakAt  time.Time `json:"cycle_peak_at,omitzero"`
	// PeaksFrom is the digest a row's peaks came from when the row was
	// made for other bytes (PeaksOnly).
	PeaksFrom string `json:"peaks_from,omitempty"`

	// Reduced is the last result of the script's log reducer (a JSON
	// object), ReduceError the last failure (the result before it stays).
	// Lines and LinesDropped are the log lines the filter kept and dropped
	// for the last reduction.
	Reduced      json.RawMessage `json:"reduced,omitempty"`
	ReducedAt    time.Time       `json:"reduced_at,omitzero"`
	ReducedBy    string          `json:"reduced_by,omitempty"` // the profile whose on_ready wrote Reduced
	ReduceError  string          `json:"reduce_error,omitempty"`
	Lines        int             `json:"lines,omitempty"`
	LinesDropped int             `json:"lines_dropped,omitempty"`

	// Kills are the newest memory kills, oldest first (at most MaxKills).
	Kills []Kill `json:"kills,omitempty"`

	// ReducedEnd is the last result of the script's on_end over the lines
	// logged after ready (a JSON object), ReduceEndError its last failure
	// (the result before it stays); EndLines and EndLinesDropped are the
	// lines it was given and the older ones that gave way.
	ReducedEnd   json.RawMessage `json:"reduced_end,omitempty"`
	ReducedEndAt time.Time       `json:"reduced_end_at,omitzero"`
	ReducedEndBy string          `json:"reduced_end_by,omitempty"` // the profile whose on_end wrote ReducedEnd
	// EndOf is each profile's own last on_end result on the row (at most
	// MaxEndWriters, the oldest writer gives way), so a profile sharing
	// the key replaces ReducedEnd but never another profile's own result.
	EndOf []EndResult `json:"end_of,omitempty"`
	// EndFloor is, for every name an on_end result's "floor" object gave
	// a number, the largest ever stored on the row by any profile: no
	// later result, other writer or eviction from EndOf lowers it. A new
	// name past MaxFloorKeys is not kept.
	EndFloor        map[string]float64 `json:"end_floor,omitempty"`
	ReduceEndError  string             `json:"reduce_end_error,omitempty"`
	EndLines        int                `json:"end_lines,omitempty"`
	EndLinesDropped int                `json:"end_lines_dropped,omitempty"`

	UpdatedAt time.Time `json:"updated_at"`
}

// EndResult is one profile's last on_end result on a row.
type EndResult struct {
	Profile string          `json:"profile"`
	At      time.Time       `json:"at"`
	Result  json.RawMessage `json:"result"`
}

// SetReducedEnd stores profile's on_end result res, made at at: as the
// row's latest (ReducedEnd, ReducedEndBy) and as that profile's own in
// EndOf, newest last.
func (r *Row) SetReducedEnd(profile string, res json.RawMessage, at time.Time) {
	r.ReducedEnd, r.ReducedEndAt, r.ReducedEndBy = res, at, profile
	of := make([]EndResult, 0, len(r.EndOf)+1)
	for _, e := range r.EndOf {
		if e.Profile != profile {
			of = append(of, e)
		}
	}
	of = append(of, EndResult{Profile: profile, At: at, Result: res})
	if n := len(of) - MaxEndWriters; n > 0 {
		of = of[n:]
	}
	r.EndOf = of
	r.raiseFloor(res)
}

// raiseFloor raises EndFloor by res's "floor" object: each name to the
// larger of its stored figure and res's number. Values that are not
// numbers, names longer than MaxFloorKeyBytes and new names past
// MaxFloorKeys are left out.
func (r *Row) raiseFloor(res json.RawMessage) {
	var doc struct {
		Floor map[string]json.RawMessage `json:"floor"`
	}
	if json.Unmarshal(res, &doc) != nil || len(doc.Floor) == 0 {
		return
	}
	floor := maps.Clone(r.EndFloor)
	if floor == nil {
		floor = map[string]float64{}
	}
	for _, k := range slices.Sorted(maps.Keys(doc.Floor)) {
		var v float64
		if len(k) > MaxFloorKeyBytes || json.Unmarshal(doc.Floor[k], &v) != nil {
			continue
		}
		old, ok := floor[k]
		switch {
		case !ok && len(floor) >= MaxFloorKeys:
		case !ok || v > old:
			floor[k] = v
		}
	}
	r.EndFloor = floor
}

// AddKill appends k, keeping the newest MaxKills.
func (r *Row) AddKill(k Kill) {
	r.Kills = append(append([]Kill(nil), r.Kills...), k)
	if n := len(r.Kills) - MaxKills; n > 0 {
		r.Kills = r.Kills[n:]
	}
}

// PeaksOnly is a new row for id that keeps r's peaks and nothing else:
// the start of a row for other bytes (a build whose programs differ) of
// r's key, node and engine. The peaks carry over a build change as the
// scheduler's own do; the log results and kills belong to r's bytes and
// start empty.
func (r Row) PeaksOnly(id ID) Row {
	return Row{ID: id, PeakMiB: r.PeakMiB, LastPeakMiB: r.LastPeakMiB, PeakAt: r.PeakAt,
		CyclePeakMiB: r.CyclePeakMiB, CyclePeakAt: r.CyclePeakAt, PeaksFrom: r.Digest}
}

// ScriptDoc is the row as a profile script reads it: a JSON object whose
// keys keep this order, times as RFC 3339 strings ("" when not set).
func (r Row) ScriptDoc() []byte {
	type kill struct {
		Reason    string `json:"reason"`
		At        string `json:"at"`
		DeviceMiB int64  `json:"device_mib"`
		RAMMiB    int64  `json:"ram_mib"`
	}
	kills := make([]kill, 0, len(r.Kills))
	for _, k := range r.Kills {
		kills = append(kills, kill{Reason: k.Reason, At: stamp(k.At), DeviceMiB: k.Need.DeviceMiB, RAMMiB: k.Need.RAMMiB})
	}
	floor := maps.Clone(r.EndFloor)
	if floor == nil {
		floor = map[string]float64{}
	}
	endOf := map[string]json.RawMessage{}
	for _, e := range r.EndOf {
		endOf[e.Profile] = e.Result
	}
	reduced, reducedEnd := r.Reduced, r.ReducedEnd
	if len(reduced) == 0 {
		reduced = json.RawMessage(`{}`)
	}
	if len(reducedEnd) == 0 {
		reducedEnd = json.RawMessage(`{}`)
	}
	doc := struct {
		Key         string `json:"key"`
		Node        string `json:"node"`
		Engine      string `json:"engine"`
		Digest      string `json:"digest"`
		Build       string `json:"build"`
		Profile     string `json:"profile"`
		Role        string `json:"role"`
		Need        Need   `json:"need"`
		Loads       int    `json:"loads"`
		ReadyAt     string `json:"ready_at"`
		PeakMiB     int    `json:"peak_mib"`
		LastPeakMiB int    `json:"last_peak_mib"`
		PeakAt      string `json:"peak_at"`
		// the peak by the scheduler's rule, and the digest peaks came from
		CyclePeakMiB int             `json:"cycle_peak_mib"`
		CyclePeakAt  string          `json:"cycle_peak_at"`
		PeaksFrom    string          `json:"peaks_from"`
		Reduced      json.RawMessage `json:"reduced"`
		ReducedAt    string          `json:"reduced_at"`
		ReduceError  string          `json:"reduce_error"`
		Lines        int             `json:"lines"`
		LinesDropped int             `json:"lines_dropped"`
		Kills        []kill          `json:"kills"`
		// the end reduction (on_end)
		ReducedEnd      json.RawMessage `json:"reduced_end"`
		ReducedEndAt    string          `json:"reduced_end_at"`
		ReduceEndError  string          `json:"reduce_end_error"`
		EndLines        int             `json:"end_lines"`
		EndLinesDropped int             `json:"end_lines_dropped"`
		// who wrote the results: the core sets them, a script cannot
		ReducedBy    string `json:"reduced_by"`
		ReducedEndBy string `json:"reduced_end_by"`
		// each profile's own last on_end result: profile -> result
		ReducedEndOf map[string]json.RawMessage `json:"reduced_end_of"`
		// the floor: each name's largest figure ever stored on the row
		ReducedEndFloor map[string]float64 `json:"reduced_end_floor"`
	}{r.Key, r.Node, r.Engine, r.Digest, r.Build, r.Profile, r.Role, r.Need, r.Loads, stamp(r.ReadyAt), r.PeakMiB, r.LastPeakMiB, stamp(r.PeakAt),
		r.CyclePeakMiB, stamp(r.CyclePeakAt), r.PeaksFrom,
		reduced, stamp(r.ReducedAt), r.ReduceError, r.Lines, r.LinesDropped, kills,
		reducedEnd, stamp(r.ReducedEndAt), r.ReduceEndError, r.EndLines, r.EndLinesDropped, r.ReducedBy, r.ReducedEndBy, endOf, floor}
	b, err := json.Marshal(doc)
	if err != nil { // only a Reduced that is not JSON, which Put refuses
		return []byte(`{}`)
	}
	return b
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Skipped is a stored row that could not be used, and why.
type Skipped struct {
	ID     ID
	Reason string
}

var migrations = []func(*sql.Tx) error{
	func(tx *sql.Tx) error {
		_, err := tx.Exec(`
CREATE TABLE script_measurements (
  key        TEXT NOT NULL,
  node       TEXT NOT NULL,
  engine     TEXT NOT NULL,
  digest     TEXT NOT NULL,
  updated_at INTEGER NOT NULL,
  doc        TEXT NOT NULL,
  PRIMARY KEY (key, node, engine, digest)
);
CREATE INDEX script_measurements_updated ON script_measurements (updated_at);
`)
		return err
	},
}

// Store keeps the rows in the scheduler database.
type Store struct {
	db  DB
	now func() time.Time
	// perKey and total are MaxRowsPerKey and MaxRows (smaller in tests).
	perKey, total int
}

// Open applies the migrations (ledger script_measure_migrations) and drops the
// rows not updated within MaxAge.
func Open(db DB) (*Store, error) {
	s := &Store{db: db, now: time.Now, perKey: MaxRowsPerKey, total: MaxRows}
	err := db.Write(func(tx *sql.Tx) error {
		if err := migrate(tx); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM script_measurements WHERE updated_at < ?`, s.now().Add(-MaxAge).UnixMilli())
		return err
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

func migrate(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS script_measure_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	var have int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version),0) FROM script_measure_migrations`).Scan(&have); err != nil {
		return err
	}
	if have > len(migrations) {
		return fmt.Errorf("the measurement table is at version %d but this build knows %d", have, len(migrations))
	}
	for i := have; i < len(migrations); i++ {
		if err := migrations[i](tx); err != nil {
			return fmt.Errorf("measurement migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(`INSERT INTO script_measure_migrations (version, applied_at) VALUES (?,?)`, i+1, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

// Check says why r cannot be stored, or nil.
func Check(r Row) error {
	switch {
	case r.Key == "" || r.Node == "" || r.Engine == "" || r.Digest == "":
		return fmt.Errorf("measurement %s: key, node, engine and digest are required", r.ID)
	case len(r.Reduced) > MaxReducedBytes:
		return fmt.Errorf("measurement %s: the reduced result is %d bytes, more than %d", r.ID, len(r.Reduced), MaxReducedBytes)
	case len(r.Reduced) > 0 && !json.Valid(r.Reduced):
		return fmt.Errorf("measurement %s: the reduced result is not JSON", r.ID)
	case len(r.ReducedEnd) > MaxReducedBytes:
		return fmt.Errorf("measurement %s: the end result is %d bytes, more than %d", r.ID, len(r.ReducedEnd), MaxReducedBytes)
	case len(r.ReducedEnd) > 0 && !json.Valid(r.ReducedEnd):
		return fmt.Errorf("measurement %s: the end result is not JSON", r.ID)
	case len(r.Kills) > MaxKills:
		return fmt.Errorf("measurement %s: %d kills, at most %d", r.ID, len(r.Kills), MaxKills)
	case len(r.EndOf) > MaxEndWriters:
		return fmt.Errorf("measurement %s: end results of %d profiles, at most %d", r.ID, len(r.EndOf), MaxEndWriters)
	case len(r.EndFloor) > MaxFloorKeys:
		return fmt.Errorf("measurement %s: a floor of %d names, at most %d", r.ID, len(r.EndFloor), MaxFloorKeys)
	}
	for _, e := range r.EndOf {
		if len(e.Result) > MaxReducedBytes || !json.Valid(e.Result) {
			return fmt.Errorf("measurement %s: the end result of %s is not JSON of at most %d bytes", r.ID, Cut(e.Profile), MaxReducedBytes)
		}
	}
	texts := []struct{ name, v string }{{"key", r.Key}, {"node", r.Node}, {"engine", r.Engine}, {"digest", r.Digest}, {"build", r.Build},
		{"profile", r.Profile}, {"reduced_by", r.ReducedBy}, {"reduced_end_by", r.ReducedEndBy}, {"role", r.Role}, {"node_kind", r.NodeKind}, {"reduce_error", r.ReduceError}, {"reduce_end_error", r.ReduceEndError}}
	for _, k := range r.Kills {
		texts = append(texts, struct{ name, v string }{"kill reason", k.Reason})
	}
	for _, e := range r.EndOf {
		texts = append(texts, struct{ name, v string }{"end result's profile", e.Profile})
	}
	for k := range r.EndFloor {
		if len(k) > MaxFloorKeyBytes {
			return fmt.Errorf("measurement %s: a floor name of %d bytes, more than %d", r.ID, len(k), MaxFloorKeyBytes)
		}
	}
	for _, t := range texts {
		if len(t.v) > MaxTextBytes {
			return fmt.Errorf("measurement %s: %s is %d bytes, more than %d", r.ID, t.name, len(t.v), MaxTextBytes)
		}
	}
	return nil
}

// Cut returns s cut to at most MaxTextBytes, on a UTF-8 boundary, with
// " ..." at the end when it was cut.
func Cut(s string) string {
	if len(s) <= MaxTextBytes {
		return s
	}
	const more = " ..."
	n := MaxTextBytes - len(more)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + more
}

// Put stores r, replacing its row, then drops the oldest rows past
// MaxRowsPerKey for its key and past MaxRows in all.
func (s *Store) Put(r Row) error {
	if err := Check(r); err != nil {
		return err
	}
	r.Schema = Schema
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = s.now()
	}
	doc, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.db.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO script_measurements (key, node, engine, digest, updated_at, doc) VALUES (?,?,?,?,?,?)
			ON CONFLICT(key, node, engine, digest) DO UPDATE SET updated_at = excluded.updated_at, doc = excluded.doc`,
			r.Key, r.Node, r.Engine, r.Digest, r.UpdatedAt.UnixMilli(), string(doc)); err != nil {
			return err
		}
		if err := s.prune(tx, r.ID, `WHERE key = ?`, s.perKey, r.Key); err != nil {
			return err
		}
		return s.prune(tx, r.ID, `WHERE 1`, s.total)
	})
}

// prune drops the rows of where past the newest keep, never the row just
// written (kept): its updated_at is the writer's clock, which may be
// behind the rows already there. The count is read first, so a write
// below the bound deletes nothing.
func (s *Store) prune(tx *sql.Tx, kept ID, where string, keep int, args ...any) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM script_measurements `+where, args...).Scan(&n); err != nil || n <= keep {
		return err
	}
	args = append(args, kept.Key, kept.Node, kept.Engine, kept.Digest, n-keep)
	_, err := tx.Exec(`DELETE FROM script_measurements WHERE rowid IN
		(SELECT rowid FROM script_measurements `+where+` AND NOT (key = ? AND node = ? AND engine = ? AND digest = ?)
		 ORDER BY updated_at, rowid LIMIT ?)`, args...)
	return err
}

// All returns every usable row, ordered by key, node, engine and digest, and
// the rows it skipped (left in place): unreadable, another version, or
// refused by Check (the next Put of the same id replaces such a row).
func (s *Store) All() ([]Row, []Skipped, error) {
	rows, err := s.db.DB().Query(`SELECT key, node, engine, digest, doc FROM script_measurements ORDER BY key, node, engine, digest`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []Row
	var skipped []Skipped
	for rows.Next() {
		var id ID
		var doc string
		if err := rows.Scan(&id.Key, &id.Node, &id.Engine, &id.Digest, &doc); err != nil {
			return nil, nil, err
		}
		var r Row
		switch err := json.Unmarshal([]byte(doc), &r); {
		case err != nil:
			skipped = append(skipped, Skipped{ID: id, Reason: "unreadable: " + err.Error()})
			continue
		case r.Schema != Schema:
			skipped = append(skipped, Skipped{ID: id, Reason: fmt.Sprintf("row version %d, this build reads %d", r.Schema, Schema)})
			continue
		}
		r.ID = id
		if err := Check(r); err != nil {
			// a row Put would refuse: used, it could never be written
			// again (it would freeze); skipped, the next write replaces it
			skipped = append(skipped, Skipped{ID: id, Reason: "breaks the store's bounds: " + err.Error()})
			continue
		}
		out = append(out, r)
	}
	return out, skipped, rows.Err()
}
