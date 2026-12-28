package main

import (
	"os"
	"path/filepath"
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
	return &Capture{Format: captureFormat, Profile: profile, Kind: "node", Source: "node", NotExposed: []string{}, Roles: roles}
}

// compareAndRecord writes a and b, compares them with the tool and
// records alpha from that answer.
func compareAndRecord(t *testing.T, url string, a, b *Capture) (Record, CompareOut) {
	t.Helper()
	dir := t.TempDir()
	fa, fb, cmp := filepath.Join(dir, "a.cap"), filepath.Join(dir, "b.cap"), filepath.Join(dir, "cmp.json")
	writeJSON(t, fa, a)
	writeJSON(t, fb, b)
	_, out, _ := tool(t, "compare", "--a", fa, "--b", fb)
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
