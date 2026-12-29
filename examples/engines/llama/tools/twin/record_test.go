package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- what record accepts from compare ----

// capRole is a node-captured role with every part measured.
func capRole(role, node, program string) CaptureRole {
	return CaptureRole{Role: role, Node: node, Program: program, Argv: []string{"--port", normPort, "-m", "/models/example.gguf"},
		Removed: map[string]string{}, Env: map[string]string{"PATH": "/usr/bin"}, ExeSHA256: sha(program)}
}

// nodeCapture is profile's node capture with roles.
func nodeCapture(profile string, roles ...CaptureRole) *Capture {
	return &Capture{Format: captureFormat, Profile: profile, Kind: "node", Source: "node", NotExposed: []string{}, Roles: roles, Checked: true}
}

// bodiesNow is the stamp of alpha's pair in the fake as it is now: what a
// capture made now carries.
func bodiesNow(t *testing.T, url string) *BodyStamp {
	t.Helper()
	ex, err := (&Client{Base: url}).Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return stampOf(ex, "alpha")
}

// clNow is the CL table check a capture of profile made now carries.
func clNow(t *testing.T, url, profile string) *CLCheck {
	t.Helper()
	chk, err := clCheckNow(context.Background(), &Client{Base: url}, profile)
	if err != nil {
		t.Fatal(err)
	}
	return chk
}

// compareAndRecord writes a and b, compares them with the tool and
// records alpha from that answer.
func compareAndRecord(t *testing.T, url string, a, b *Capture) (Record, CompareOut) {
	t.Helper()
	dir := t.TempDir()
	fa, fb, cmp := filepath.Join(dir, "a.cap"), filepath.Join(dir, "b.cap"), filepath.Join(dir, "cmp.json")
	a.Bodies, b.Bodies = bodiesNow(t, url), bodiesNow(t, url)
	if b.CL == nil {
		b.CL = clNow(t, url, b.Profile)
	}
	writeJSON(t, fa, a)
	writeJSON(t, fb, b)
	_, out, _ := tool(t, "compare", "--api", url, "--a", fa, "--b", fb)
	co := decode[CompareOut](t, out)
	if err := os.WriteFile(cmp, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := tool(t, "record", "--api", url, "--file", filepath.Join(dir, "r.jsonl"), "--profile", "alpha", "--compare", cmp)
	if code != 0 {
		t.Fatalf("record: exit %d: %s", code, errs)
	}
	return decode[Record](t, out), co
}

// TestRecordPassesOnlyAnEqualCompare (review M1): argv, env and programs
// pass only on compare's result "equal"; a compare that found any
// difference fails all three, also when the parts it did compare match.
func TestRecordPassesOnlyAnEqualCompare(t *testing.T) {
	_, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	host, worker := capRole("host", "node-1", "llama-server"), capRole("worker", "node-2", "rpc-server")
	a := nodeCapture("alpha", host, worker)

	r, co := compareAndRecord(t, url, a, nodeCapture("alpha--script", host, worker))
	for _, n := range []string{"argv", "env", "programs"} {
		if co.Result != "equal" || r.Proofs[n].Status != "pass" {
			t.Fatalf("equal captures: compare %s, %s %+v", co.Result, n, r.Proofs[n])
		}
	}

	moved := worker
	moved.Node = "node-3"
	other := host
	other.Program, other.ExeSHA256 = "llama-cli", sha("llama-server")
	api := nodeCapture("alpha--script", host, worker)
	api.Source = "api"
	for _, c := range []struct {
		name string
		b    *Capture
	}{
		{"a worker missing in B", nodeCapture("alpha--script", host)},
		{"an extra role in B", nodeCapture("alpha--script", host, worker, capRole("worker", "node-4", "rpc-server"))},
		{"a role on another node", nodeCapture("alpha--script", host, moved)},
		{"another program", nodeCapture("alpha--script", other, worker)},
		{"another source", api},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, co := compareAndRecord(t, url, a, c.b)
			if co.Result != "differ" {
				t.Fatalf("compare %s: %+v", co.Result, co)
			}
			for _, n := range []string{"argv", "env", "programs"} {
				if r.Proofs[n].Status != "fail" {
					t.Errorf("%s %+v, want fail (compare: %v)", n, r.Proofs[n], co.Differences)
				}
			}
			if r.Pass {
				t.Error("the record passes")
			}
		})
	}
}

// TestRecordRefusesAnotherCompare (review M2): record takes a compare
// answer only when it compared P's capture (A) with its twin's (B), two
// different files, both checked against the loaded instance, and both
// files are still as compare read them.
func TestRecordRefusesAnotherCompare(t *testing.T) {
	_, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	host := capRole("host", "node-1", "llama-server")
	dir := t.TempDir()
	file := func(name string, c *Capture) string {
		p := filepath.Join(dir, name)
		c.Bodies = bodiesNow(t, url)
		if c.CL == nil && c.Profile == "alpha"+TwinSuffix {
			c.CL = clNow(t, url, c.Profile)
		}
		writeJSON(t, p, c)
		return p
	}
	noCL := filepath.Join(dir, "nocl.cap")
	nc := nodeCapture("alpha--script", host)
	nc.Bodies = bodiesNow(t, url)
	writeJSON(t, noCL, nc)
	a, b := file("a.cap", nodeCapture("alpha", host)), file("b.cap", nodeCapture("alpha--script", host))
	unchecked := nodeCapture("alpha--script", host)
	unchecked.Checked = false
	sameAsA := file("a-copy.cap", nodeCapture("alpha", host))
	record := func(fa, fb string, edit func(cmp string)) (int, string) {
		_, out, _ := tool(t, "compare", "--api", url, "--a", fa, "--b", fb)
		cmp := filepath.Join(t.TempDir(), "cmp.json")
		if err := os.WriteFile(cmp, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(cmp)
		}
		code, _, errs := tool(t, "record", "--api", url, "--file", filepath.Join(t.TempDir(), "r.jsonl"), "--profile", "alpha", "--compare", cmp)
		return code, errs
	}
	if code, errs := record(a, b, nil); code != 0 {
		t.Fatalf("P against its twin: exit %d: %s", code, errs)
	}
	for _, c := range []struct {
		name   string
		fa, fb string
		edit   func(cmp string)
		says   string
	}{
		{"a capture with itself", a, a, nil, "compared \"alpha\" with \"alpha\""},
		{"the twin as A", b, a, nil, "compared \"alpha--script\" with \"alpha\""},
		{"P twice in two files", a, sameAsA, nil, "compared \"alpha\" with \"alpha\""},
		{"the same bytes under both names", a, b, func(cmp string) {
			co := decode[CompareOut](t, readFile(t, cmp))
			co.B.SHA256 = co.A.SHA256
			writeJSON(t, cmp, co)
		}, "a capture file with itself"},
		{"B edited after the compare", a, b, func(string) {
			writeJSON(t, b, nodeCapture("alpha--script", host, host))
		}, "changed after the compare"},
		{"B not checked against its instance", a, file("u.cap", unchecked), nil, "not checked against its loaded instance"},
		{"B without a CL table check (an older tool's capture)", a, noCL, nil, "carries no check of its CL table"},
		{"an answer without files", a, b, func(cmp string) {
			co := decode[CompareOut](t, readFile(t, cmp))
			co.A, co.B = CompareSide{Profile: "alpha", Checked: true}, CompareSide{Profile: "alpha--script", Checked: true}
			writeJSON(t, cmp, co)
		}, "names no capture files"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if code, errs := record(c.fa, c.fb, c.edit); code != 1 || !strings.Contains(errs, c.says) {
				t.Fatalf("exit %d: %s", code, errs)
			}
		})
	}
}

func readFile(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
