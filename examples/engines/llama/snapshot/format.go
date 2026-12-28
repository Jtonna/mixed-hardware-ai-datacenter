// Package snapshot records what the scheduler decided a llama placement
// from, so the decision can be re-run offline (package replay) and compared
// with a script library's (R7). One snapshot is one JSON file: the fleet's
// nodes as the scheduler saw them, the configuration, and the plan report
// of every kind: llama profile. Snapshots are anonymized when recorded
// (anon.go); the names they replaced go to a separate private mapping file
// that never belongs in a repository.
//
// Nothing here is used by Potluck itself, and nothing here is linked into
// the scheduler or the agent.
package snapshot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

// Format is the snapshot format this package writes and reads.
const Format = "potluck-plan-snapshot/1"

// MappingFormat is the private mapping file's format.
const MappingFormat = "potluck-plan-snapshot-mapping/1"

// Snapshot is one recording.
type Snapshot struct {
	Format string `json:"format"`
	Source Source `json:"source"`
	// Config is the configuration document (GET /api/config/export without
	// its format, revision and exported_at), anonymized.
	Config json.RawMessage `json:"config"`
	// Nodes are the scheduler-side node facts, in the snapshot's order
	// (node-a, node-b, ...).
	Nodes []Node `json:"nodes"`
	// Plans are the POST /api/plan answers, by profile.
	Plans map[string]json.RawMessage `json:"plans"`
	// Busy names the profiles that had an instance or a queue entry when
	// recorded.
	Busy []string `json:"busy"`
	// Instances are the ready instances when recorded, and Queued the
	// profiles with a queue entry. The replay loads each instance on its
	// nodes and uses it at its last use (R7.6), so a busy fleet replays
	// with the same instances; Unreplayable names what it cannot rebuild.
	Instances []Instance `json:"instances,omitempty"`
	Queued    []string   `json:"queued,omitempty"`
	// Missing lists the inputs the recording could not read: a replay
	// that does not reproduce a plan names them.
	Missing []string `json:"missing"`
	// Needs are the providers' base needs by profile, when the scheduler
	// has GET /api/debug/plan-inputs (only profiles it had sized).
	Needs map[string]BaseNeed `json:"needs,omitempty"`
}

// Instance is one ready instance as GET /api/status showed it.
type Instance struct {
	Profile    string `json:"profile"`
	ReadySince string `json:"ready_since"` // RFC 3339
	LastUsed   string `json:"last_used"`   // RFC 3339
	InFlight   int    `json:"in_flight"`
	// PinnedNodes: loaded by a one-off load on these nodes (POST /api/load
	// with nodes), not by the profile's own placement.
	PinnedNodes []string     `json:"pinned_nodes,omitempty"`
	Nodes       []PlacedNode `json:"nodes"`
}

// PlacedNode is one node of an instance and the budget it holds there.
type PlacedNode struct {
	ID        string `json:"id"`
	BudgetMiB int    `json:"budget_mib"`
	Role      string `json:"role,omitempty"`
}

// Unreplayable names the busy profiles a replay cannot rebuild: a queue
// entry, or an instance that was not ready (starting, draining,
// stopping). Their snapshots are not replayed.
func (s *Snapshot) Unreplayable() []string {
	ready := map[string]bool{}
	for _, in := range s.Instances {
		ready[in.Profile] = true
	}
	queued := map[string]bool{}
	for _, q := range s.Queued {
		queued[q] = true
	}
	var out []string
	for _, b := range s.Busy {
		if queued[b] || !ready[b] {
			out = append(out, b)
		}
	}
	return out
}

// BaseNeed is a profile's need as its provider gave it, before the
// estimate margin and learned figures.
type BaseNeed struct {
	MiB       int  `json:"mib"`
	Measured  bool `json:"measured"`
	DeviceMiB int  `json:"device_mib"`
}

// Source says where and when a snapshot was recorded.
type Source struct {
	RecordedAt     string `json:"recorded_at"` // RFC 3339, UTC
	ConfigRevision int64  `json:"config_revision"`
	Tool           string `json:"tool"`      // plan-snapshot, or synthetic
	Synthetic      bool   `json:"synthetic"` // built from the test fixtures, not recorded
}

// Node is one node's facts as the scheduler's placement reads them
// (core.Node). Derived marks the fields worked out from other figures.
type Node struct {
	ID           string  `json:"id"`
	Hostname     string  `json:"hostname"`
	Addr         string  `json:"addr"`
	Local        bool    `json:"local"`
	Online       bool    `json:"online"`
	Priority     int     `json:"priority"`
	TotalMiB     int     `json:"total_mib"`
	FreeMiB      int     `json:"free_mib"`
	FreeAvgMiB   *int    `json:"free_avg_mib"`
	HeadroomMiB  int     `json:"headroom_mib"`
	SharedMemory bool    `json:"shared_memory"`
	LinkMBs      float64 `json:"link_mbs"`
	SettleMS     int64   `json:"settle_ms"`
	// Derived lists the fields above that were not read but worked out
	// (say headroom_mib: free less the live budget).
	Derived []string `json:"derived,omitempty"`
	// HeldMiB (the stable order's held figure) and LastFile (the model
	// file of the last ready load) come from GET /api/debug/plan-inputs.
	HeldMiB  *int   `json:"held_mib,omitempty"`
	LastFile string `json:"last_file,omitempty"`
}

// Mapping is the private side of a recording: what every generic name in
// the snapshot stands for. It is written beside the snapshot, never into
// a repository (the tool refuses a path inside a git checkout).
type Mapping struct {
	Format   string            `json:"format"`
	Snapshot string            `json:"snapshot"` // the snapshot file it belongs to
	Names    map[string]string `json:"names"`    // generic name -> what it replaced
}

// Real lists the replaced strings, longest first (for --check --mapping).
func (m Mapping) Real() []string {
	var out []string
	for _, r := range m.Names {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// Read reads a snapshot file and checks its format.
func Read(path string) (*Snapshot, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse reads a snapshot and checks its format; unknown fields are refused.
func Parse(b []byte) (*Snapshot, error) {
	var s Snapshot
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	if s.Format != Format {
		return nil, fmt.Errorf("snapshot: format %q, this reads %s", s.Format, Format)
	}
	return &s, nil
}

// Encode is the snapshot's file content: indented JSON, keys sorted, a
// final newline (stable bytes for the same recording).
func (s *Snapshot) Encode() ([]byte, error) {
	return encode(s)
}

func encode(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	// through a generic value: map keys sorted, raw messages re-indented
	var g any
	if err := json.Unmarshal(b, &g); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(g); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
