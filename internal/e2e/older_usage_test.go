package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/usage"
)

// TestOlderSchedulerServesOnNewUsageDB: the previous scheduler (an
// llm-scheduler built from the last release's code, given in
// POTLUCK_OLDER_SCHEDULER; scripts/usage-older-check.sh builds it from a
// git ref) starts on a usage.db this build wrote, with the rates_derived
// column and a derived row in it. Its request log must stay on, list the
// derived row, and record a request it serves; this build then reads both
// rows, the derived marks kept, the older row unmarked, the ledgers where
// the older build expects them. A migration that is not rollback-safe
// (a newer ledger, a column the older insert cannot fill) fails it.
func TestOlderSchedulerServesOnNewUsageDB(t *testing.T) {
	older := os.Getenv("POTLUCK_OLDER_SCHEDULER")
	if older == "" {
		t.Skip("POTLUCK_OLDER_SCHEDULER is not set: run scripts/usage-older-check.sh")
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. this build writes a derived row
	st := usage.Open(usage.Options{Dir: dataDir})
	if !st.On() {
		t.Fatal("this build's store is off")
	}
	rec := usage.NewRecorder(st)
	tr := rec.Queued(usage.Begin{Kind: usage.KindV1, Path: "/v1/chat/completions", Stream: true, Profile: "vllm", Requested: "vllm",
		Caller: "anonymous", CallerKind: "default"})
	tr.Started(usage.Placement{}, nil)
	tr.Ended(usage.End{Status: usage.StatusDone, HTTPStatus: 200, TokensIn: 300, Reused: 100, TokensOut: 41, PrefillTPS: 650, DecodeTPS: 38.5,
		PrefillMS: -1, DecodeMS: -1, Stream: true, DerivedDecode: true, DerivedPrefill: true})
	if err := rec.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	derivedID := tr.ID()
	st.Close()

	// 2. the older scheduler starts on it and serves
	saved := schedBin
	schedBin = older
	o := options{profiles: profilesCommand, topLevel: "data_dir: \"" + filepath.ToSlash(dataDir) + "\"\n"}
	o.members = append(o.members, smallNode(psA, "pod-a", "192.0.2.2"))
	c := startCluster(t, o)
	schedBin = saved
	type page struct {
		On       bool             `json:"on"`
		Requests []map[string]any `json:"requests"`
	}
	list := func() page {
		var p page
		_, b := c.get("/api/requests?limit=50")
		if err := json.Unmarshal([]byte(b), &p); err != nil {
			t.Fatalf("/api/requests: %v %s", err, b)
		}
		return p
	}
	if p := list(); !p.On || len(p.Requests) != 1 || int64(p.Requests[0]["id"].(float64)) != derivedID {
		t.Fatalf("the older scheduler's request log on %v with %d rows, want on with the derived row: %v", p.On, len(p.Requests), p.Requests)
	}
	if status, body := c.chat("tiny:2k", true); status != 200 {
		t.Fatalf("the older scheduler did not serve: %d %s", status, body)
	}
	var olderID int64
	c.waitFor("the older scheduler's own row", 15*time.Second, func() bool {
		for _, r := range list().Requests {
			if r["profile"] == "tiny:2k" && r["status"] == "done" {
				olderID = int64(r["id"].(float64))
				return true
			}
		}
		return false
	})
	// stopped as the cluster's cleanup stops it, so it closes usage.db
	if err := interrupt(c.cmd); err != nil {
		killTree(c.cmd)
	}
	select {
	case <-c.done:
	case <-time.After(15 * time.Second):
		killTree(c.cmd)
		<-c.done
	}

	// 3. this build reads both
	st2 := usage.Open(usage.Options{Dir: dataDir})
	defer st2.Close()
	if !st2.On() {
		t.Fatal("this build's store is off after the older scheduler ran")
	}
	r2 := usage.NewRecorder(st2)
	d, err := r2.Get(derivedID)
	if err != nil || !d.DecodeDerived || !d.PrefillDerived || d.DecodeTPS == nil || *d.DecodeTPS != 38.5 {
		t.Errorf("the derived row after the older scheduler: %+v %v", d, err)
	}
	old, err := r2.Get(olderID)
	if err != nil || old.DecodeDerived || old.PrefillDerived || old.Profile != "tiny:2k" {
		t.Errorf("the older scheduler's row: %+v %v", old, err)
	}
	var mig, ext int
	st2.DB().QueryRow(`SELECT MAX(version) FROM usage_migrations`).Scan(&mig)
	st2.DB().QueryRow(`SELECT MAX(version) FROM usage_ext_migrations`).Scan(&ext)
	if mig != usage.SchemaVersion() || ext != usage.ExtVersion() {
		t.Errorf("ledgers %d and %d, want %d and %d", mig, ext, usage.SchemaVersion(), usage.ExtVersion())
	}
	t.Logf("older scheduler %s: store on, listed the derived row %d, served and wrote row %d; this build read both; ledgers %d and %d",
		older, derivedID, olderID, mig, ext)
}
