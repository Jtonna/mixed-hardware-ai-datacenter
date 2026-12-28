package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Allowed are the only calls a recording makes: reads, and the plan check
// (POST /api/plan computes a plan and changes nothing). Anything else is
// refused before it leaves the process. GET /api/debug/plan-inputs is read
// when the scheduler has it; an older one answers 404 and the recording
// goes on without it.
var Allowed = []string{"GET /api/config/export", "GET /api/status", "POST /api/plan", PlanInputsPath}

// PlanInputsPath is the read-only route with the figures no other read
// shows (tier settings per node, held figures, last files, base needs).
const PlanInputsPath = "GET /api/debug/plan-inputs"

// errAbsent: the route is not there (or not readable with this key).
var errAbsent = errors.New("not available")

// ErrRefused is the error of a call outside Allowed.
var ErrRefused = errors.New("refused: a recording only reads (" + strings.Join(Allowed, ", ") + ")")

// readOnly is a transport that lets only Allowed through.
type readOnly struct{ next http.RoundTripper }

func (t readOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	call := r.Method + " " + r.URL.Path
	for _, a := range Allowed {
		if call == a {
			return t.next.RoundTrip(r)
		}
	}
	return nil, fmt.Errorf("%s: %w", call, ErrRefused)
}

// Recorder records one snapshot from a scheduler's API.
type Recorder struct {
	Base       string   // the API base URL, say http://127.0.0.1:8080
	Token      string   // a bearer token, or ""
	ModelsRoot string   // paths under it become /models/... (default /models)
	Redact     []string // words the tool cannot know (user names): name-N
	Transport  http.RoundTripper
	Now        func() time.Time
	Tool       string // Source.Tool (default plan-snapshot)
}

// Missing are the inputs a recording without GET /api/debug/plan-inputs
// cannot read; a replay that does not reproduce names them.
var Missing = []string{
	"nodes.shared_memory: not in any GET",
	"nodes.link_mbs and nodes.settle_ms: not in any GET",
	"nodes.headroom_mib: derived as free_mib - live_budget_mib (exact only on an idle discrete node)",
	"needs: the provider's base figure (the plan shows the effective need only)",
	"held figures (steady split) and last files per node",
	"agent facts (platform, devices, engine sets)",
}

// MissingWithInputs are the inputs a recording cannot read even with
// GET /api/debug/plan-inputs.
var MissingWithInputs = []string{
	"held figures, last files and base needs: recorded, not yet fed to the replay (R7.7)",
	"agent facts (platform, devices, engine sets)",
}

// Record reads the configuration, the status and the plan of every
// kind: llama profile, and returns the anonymized snapshot and its
// private mapping.
func (r *Recorder) Record(ctx context.Context) (*Snapshot, *Mapping, error) {
	base, err := url.Parse(strings.TrimSuffix(r.Base, "/"))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, nil, fmt.Errorf("base URL %q: want http(s)://host[:port]", r.Base)
	}
	next := r.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	cl := &http.Client{Transport: readOnly{next}, Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("refused: a redirect") }}
	call := func(method, path string, body any, out any) error {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, base.String()+path, rd)
		if err != nil {
			return err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if r.Token != "" {
			req.Header.Set("Authorization", "Bearer "+r.Token)
		}
		resp, err := cl.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		if err != nil {
			return err
		}
		if path == "/api/debug/plan-inputs" && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden) {
			return fmt.Errorf("%s %s: %s: %w", method, path, resp.Status, errAbsent)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s %s: %s: %.300s", method, path, resp.Status, b)
		}
		return json.Unmarshal(b, out)
	}

	var doc map[string]any
	if err := call("GET", "/api/config/export", nil, &doc); err != nil {
		return nil, nil, err
	}
	rev, _ := doc["revision"].(float64)
	for _, k := range []string{"format", "revision", "exported_at"} {
		delete(doc, k)
	}
	var st statusView
	if err := call("GET", "/api/status", nil, &st); err != nil {
		return nil, nil, err
	}
	plans := map[string]any{}
	for _, name := range llamaProfiles(doc) {
		var p map[string]any
		if err := call("POST", "/api/plan", map[string]string{"model": name}, &p); err != nil {
			return nil, nil, err
		}
		plans[name] = p
	}
	// after the plans: a plan check sizes the profile's base need
	var in *planInputsView
	var v planInputsView
	switch err := call("GET", "/api/debug/plan-inputs", nil, &v); {
	case err == nil:
		in = &v
	case !errors.Is(err, errAbsent):
		return nil, nil, err
	}

	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	tool := r.Tool
	if tool == "" {
		tool = "plan-snapshot"
	}
	root := r.ModelsRoot
	if root == "" {
		root = "/models"
	}
	snap, m := build(st, doc, plans, root, in, r.Redact...)
	snap.Source = Source{RecordedAt: now().UTC().Format(time.RFC3339), ConfigRevision: int64(rev), Tool: tool}
	snap.Missing = append([]string{}, Missing...)
	if in != nil {
		snap.Missing = append([]string{}, MissingWithInputs...)
	}
	return snap, m, nil
}

// statusView is the part of GET /api/status a snapshot reads.
type statusView struct {
	Instances []struct {
		Profile     string   `json:"profile"`
		State       string   `json:"state"`
		ReadySince  string   `json:"ready_since"`
		LastUsed    string   `json:"last_used"`
		InFlight    int      `json:"in_flight"`
		PinnedNodes []string `json:"pinned_nodes"`
		Nodes       []struct {
			ID        string `json:"id"`
			BudgetMiB int    `json:"budget_mib"`
			Role      string `json:"role"`
		} `json:"nodes"`
	} `json:"instances"`
	Queue []struct {
		Profile string `json:"profile"`
	} `json:"queue"`
	View struct {
		Nodes []struct {
			ID            string `json:"id"`
			Hostname      string `json:"hostname"`
			Addr          string `json:"addr"`
			Local         bool   `json:"local"`
			Online        bool   `json:"online"`
			Priority      int    `json:"priority"`
			TotalMiB      int    `json:"total_mib"`
			FreeMiB       int    `json:"free_mib"`
			FreeAvgMiB    *int   `json:"free_avg_mib"`
			LiveBudgetMiB int    `json:"live_budget_mib"`
		} `json:"nodes"`
	} `json:"view"`
}

// planInputsView is the part of GET /api/debug/plan-inputs a snapshot
// reads.
type planInputsView struct {
	Nodes []struct {
		ID           string  `json:"id"`
		HeadroomMiB  int     `json:"headroom_mib"`
		SharedMemory bool    `json:"shared_memory"`
		LinkMBs      float64 `json:"link_mbs"`
		SettleMS     int64   `json:"settle_ms"`
		HeldMiB      *int    `json:"held_mib"`
		LastFile     string  `json:"last_file"`
	} `json:"nodes"`
	Needs []struct {
		Profile   string `json:"profile"`
		BaseMiB   int    `json:"base_mib"`
		Measured  bool   `json:"measured"`
		DeviceMiB int    `json:"device_mib"`
	} `json:"needs"`
}

// llamaProfiles are the document's kind: llama profiles, sorted.
func llamaProfiles(doc map[string]any) []string {
	ps, _ := doc["profiles"].(map[string]any)
	var out []string
	for name, v := range ps {
		p, _ := v.(map[string]any)
		if k, _ := p["kind"].(string); k == "" || k == "llama" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// build anonymizes what was read into a snapshot.
func build(st statusView, doc map[string]any, plans map[string]any, modelsRoot string, in *planInputsView, redact ...string) (*Snapshot, *Mapping) {
	var raw []rawNode
	for _, n := range st.View.Nodes {
		raw = append(raw, rawNode{ID: n.ID, Hostname: n.Hostname, Addr: n.Addr, Priority: n.Priority})
	}
	a := newAnonymizer(raw, modelsRoot, redact...)
	snap := &Snapshot{Format: Format, Plans: map[string]json.RawMessage{}, Busy: []string{}, Missing: []string{}}
	for _, n := range st.View.Nodes {
		snap.Nodes = append(snap.Nodes, Node{ID: a.str(n.ID), Hostname: a.str(n.Hostname), Addr: a.str(n.Addr), Local: n.Local, Online: n.Online,
			Priority: n.Priority, TotalMiB: n.TotalMiB, FreeMiB: n.FreeMiB, FreeAvgMiB: n.FreeAvgMiB,
			HeadroomMiB: max(n.FreeMiB-n.LiveBudgetMiB, 0), Derived: []string{"headroom_mib"}})
	}
	if in != nil {
		byID := map[string]int{}
		for i, n := range snap.Nodes {
			byID[n.ID] = i
		}
		for _, f := range in.Nodes {
			i, ok := byID[a.str(f.ID)]
			if !ok {
				continue
			}
			n := &snap.Nodes[i]
			n.HeadroomMiB, n.SharedMemory, n.LinkMBs, n.SettleMS, n.Derived = f.HeadroomMiB, f.SharedMemory, f.LinkMBs, f.SettleMS, nil
			n.HeldMiB, n.LastFile = f.HeldMiB, a.str(f.LastFile)
		}
		for _, f := range in.Needs {
			if snap.Needs == nil {
				snap.Needs = map[string]BaseNeed{}
			}
			snap.Needs[a.str(f.Profile)] = BaseNeed{MiB: f.BaseMiB, Measured: f.Measured, DeviceMiB: f.DeviceMiB}
		}
	}
	sort.SliceStable(snap.Nodes, func(i, j int) bool { return snap.Nodes[i].ID < snap.Nodes[j].ID })
	cfg, _ := json.Marshal(a.value(doc))
	snap.Config = cfg
	names := make([]string, 0, len(plans))
	for k := range plans {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		b, _ := json.Marshal(a.value(plans[k]))
		snap.Plans[a.str(k)] = b
	}
	busy, queued := map[string]bool{}, map[string]bool{}
	for _, in := range st.Instances {
		busy[a.str(in.Profile)] = true
		if in.State != "ready" {
			continue
		}
		ri := Instance{Profile: a.str(in.Profile), ReadySince: in.ReadySince, LastUsed: in.LastUsed, InFlight: in.InFlight, Nodes: []PlacedNode{}}
		for _, p := range in.PinnedNodes {
			ri.PinnedNodes = append(ri.PinnedNodes, a.str(p))
		}
		for _, n := range in.Nodes {
			ri.Nodes = append(ri.Nodes, PlacedNode{ID: a.str(n.ID), BudgetMiB: n.BudgetMiB, Role: n.Role})
		}
		snap.Instances = append(snap.Instances, ri)
	}
	sort.SliceStable(snap.Instances, func(i, j int) bool { return snap.Instances[i].ReadySince < snap.Instances[j].ReadySince })
	for _, q := range st.Queue {
		busy[a.str(q.Profile)] = true
		queued[a.str(q.Profile)] = true
	}
	for k := range queued {
		snap.Queued = append(snap.Queued, k)
	}
	sort.Strings(snap.Queued)
	for k := range busy {
		snap.Busy = append(snap.Busy, k)
	}
	sort.Strings(snap.Busy)
	return snap, &Mapping{Format: MappingFormat, Names: a.mapping}
}
