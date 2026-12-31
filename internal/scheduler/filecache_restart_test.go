package scheduler

import (
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
)

// memLastFileStore is a NeedStore with last-file rows, in memory.
type memLastFileStore struct {
	last map[string]needstore.LastFile
}

func (m *memLastFileStore) All() ([]needstore.Record, []needstore.Skipped, error) {
	return nil, nil, nil
}
func (m *memLastFileStore) Put(needstore.Record) error { return nil }
func (m *memLastFileStore) Delete(string) error        { return nil }

func (m *memLastFileStore) AllLastFile() ([]needstore.LastFile, error) {
	var out []needstore.LastFile
	for _, r := range m.last {
		out = append(out, r)
	}
	return out, nil
}

func (m *memLastFileStore) PutLastFile(r needstore.LastFile) error {
	if m.last == nil {
		m.last = map[string]needstore.LastFile{}
	}
	m.last[r.Node] = r
	return nil
}

// fcrPair has two like nodes, a and b, with an optional store restored and
// b's boot id set. Profiles m and other fit either; with no history they go
// to a.
func fcrPair(t *testing.T, st NeedStore, boot string) *harness {
	t.Helper()
	h := fleetHarness(t).nodes(ps5("a", 2, 13000), ps5("b", 4, 13000))
	h.placed("m", 3000)
	h.placed("other", 3000)
	if st != nil {
		h.c.restoreNeeds(st)
	}
	h.view.modify("b", func(n *core.Node) { n.BootID = boot })
	h.viewChanged()
	return h
}

// firstChoice is the node fleet.place gives profile now.
func (h *harness) firstChoice(profile string) string {
	h.t.Helper()
	res := h.placeNow(profile)
	if !res.OK || len(res.Nodes) != 1 {
		h.t.Fatalf("fleet.place for %s: %+v", profile, res)
	}
	return res.Nodes[0].ID
}

// fcrLoad loads profile on node b until ready, then unloads it.
func fcrLoad(h *harness, profile string) {
	h.t.Helper()
	p := *h.cfg.Profiles[profile]
	named := p
	named.Options = map[string]string{optNodes: "b", optNeed: p.Options[optNeed], optReady: p.Options[optReady]}
	h.cfg.Profiles[profile] = &named
	h.release(h.ready(profile))
	h.wantNodes(profile, "b")
	if err := h.c.unload(profile, false); err != nil {
		h.t.Fatalf("unload %s: %v", profile, err)
	}
	h.step(evTick{})
	h.wantState(profile, "absent")
	h.advance(4 * time.Second)
	h.cfg.Profiles[profile] = &p
}

func storedOnB(boot string) *memLastFileStore {
	return &memLastFileStore{last: map[string]needstore.LastFile{"b": {Node: "b", File: "script profile m", BootID: boot}}}
}

// A load that becomes ready with a store attached queues one row for its
// node with the profile and the node's boot id.
func TestFileCacheRestartReadyLoadQueuesRow(t *testing.T) {
	st := &memLastFileStore{}
	h := fcrPair(t, st, "b1")
	fcrLoad(h, "m")
	ops := h.c.takeNeedOps()
	var got []needOp
	for _, op := range ops {
		if op.lastFile != nil {
			got = append(got, op)
		}
	}
	if len(got) != 1 {
		t.Fatalf("last-file ops %+v", got)
	}
	op := got[0]
	if op.lastFile.Node != "b" || op.lastFile.File != "script profile m" || op.lastFile.BootID != "b1" || op.lastFile.At.IsZero() ||
		op.shapeDelete() || op.key() != "\x00lastfile\x00b" {
		t.Fatalf("op %+v key %q", *op.lastFile, op.key())
	}
	applyNeedOps(st, ops, nil)
	if st.last["b"].File != "script profile m" {
		t.Fatalf("stored %+v", st.last)
	}
}

// Without a store nothing is queued and the scheduler still knows the load.
func TestFileCacheRestartNoStoreNoRow(t *testing.T) {
	h := fcrPair(t, nil, "b1")
	fcrLoad(h, "m")
	for _, op := range h.c.takeNeedOps() {
		if op.lastFile != nil {
			t.Fatalf("queued without a store: %+v", *op.lastFile)
		}
	}
	if got := h.c.lastFileOn("b"); got != "script profile m" {
		t.Fatalf("last load on b %q", got)
	}
}

// After a restart on the same boot the stored row is used: m prefers b.
func TestFileCacheRestartSameBootRestored(t *testing.T) {
	if n := fcrPair(t, nil, "b1").firstChoice("m"); n != "a" {
		t.Fatalf("with no history m goes to %s, want a", n)
	}
	h := fcrPair(t, storedOnB("b1"), "b1")
	if got := h.c.lastFileOn("b"); got != "script profile m" {
		t.Fatalf("last load on b %q", got)
	}
	if n := h.firstChoice("m"); n != "b" {
		t.Fatalf("m goes to %s, want the node that holds it", n)
	}
	if n := h.firstChoice("other"); n != "a" {
		t.Fatalf("other goes to %s, want a", n)
	}
	h.request("m")
	h.wantNodes("m", "b")
}

// The node rebooted (another boot id): the stored row is not used.
func TestFileCacheRestartOtherBootIgnored(t *testing.T) {
	h := fcrPair(t, storedOnB("b1"), "b2")
	if got := h.c.lastFileOn("b"); got != "" {
		t.Fatalf("last load on b %q", got)
	}
	if n := h.firstChoice("m"); n != "a" {
		t.Fatalf("m goes to %s: warm on another boot", n)
	}
}

// An unknown boot id on either side: not used.
func TestFileCacheRestartUnknownBootIgnored(t *testing.T) {
	for _, stored := range []string{"b1", ""} {
		h := fcrPair(t, storedOnB(stored), "")
		if got := h.c.lastFileOn("b"); got != "" {
			t.Fatalf("stored boot %q: last load on b %q", stored, got)
		}
		if n := h.firstChoice("m"); n != "a" {
			t.Fatalf("stored boot %q: warm", stored)
		}
	}
}

// A load that becomes ready in the new run replaces the restored row.
func TestFileCacheRestartLiveLoadWins(t *testing.T) {
	h := fcrPair(t, storedOnB("b1"), "b1")
	fcrLoad(h, "other")
	if got := h.c.lastFileOn("b"); got != "script profile other" {
		t.Fatalf("last load on b %q", got)
	}
	if h.firstChoice("m") != "a" || h.firstChoice("other") != "b" {
		t.Fatalf("m goes to %s and other to %s, want a and b", h.firstChoice("m"), h.firstChoice("other"))
	}
	if _, ok := h.c.restoredLast["b"]; ok {
		t.Fatal("restored row kept")
	}
}

// Restored facts never change any profile's plan action, and a warm node
// that is short of memory is still not chosen.
func TestFileCacheRestartNeverChangesAction(t *testing.T) {
	ids := []string{"a", "b", "c", "d", "e", "f"}
	build := func(st NeedStore) *harness {
		h := fleetHarness(t)
		var ns []core.Node
		for i, id := range ids {
			n := ps5(id, 10+i, 13000)
			n.BootID = "boot-" + id
			ns = append(ns, n)
		}
		ns[1].FreeMiB = 4500 // short for small
		h.nodes(ns...)
		h.placed("small", 4000)
		h.placed("mid", 16000)
		h.placed("big", 30000)
		h.placed("huge", 200000)
		h.placed("named", 16000, onNodes("e", "c"))
		if st != nil {
			h.c.restoreNeeds(st)
		}
		h.viewChanged()
		return h
	}
	rows := map[string]needstore.LastFile{}
	for _, id := range ids {
		file := "script profile mid"
		if id == "b" {
			file = "script profile small"
		}
		rows[id] = needstore.LastFile{Node: id, File: file, BootID: "boot-" + id}
	}
	plain, restored := build(nil), build(&memLastFileStore{last: rows})
	if restored.c.lastFileOn("b") != "script profile small" {
		t.Fatal("the restored row is not used")
	}
	for name := range plain.cfg.Profiles {
		if a, b := plain.plan(name).Action, restored.plan(name).Action; a != b {
			t.Fatalf("%s: action %s without restored facts, %s with them", name, a, b)
		}
	}
	if n := restored.firstChoice("small"); n == "b" {
		t.Fatal("the short warm node was chosen")
	}
}
