package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
)

// import-config seeds the benchmarks and suites of a file, --check none.
func TestImportSeedsBenchmarksAndSuites(t *testing.T) {
	const yaml = `local_node: host-1
defaults: {membership: agents}
exclude_nodes: ["02:00:00:00:00:31"]
profiles:
  m-a: {kind: command, cmd: "engine --port ${PORT}", needs_mib: 100}
  m-b: {kind: command, cmd: "engine --port ${PORT}", needs_mib: 100}
bench:
  benchmarks:
    - {id: a-step, profile: m-a, requests: [{prompt: hi, max_tokens: 4}]}
    - {id: b-step, profile: m-b, requests: [{prompt: hi, max_tokens: 4}]}
  suites:
    - {id: both, benchmarks: [a-step, b-step]}
`
	dir := t.TempDir()
	file := filepath.Join(dir, "seed.yaml")
	if err := os.WriteFile(file, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	for _, args := range [][]string{
		{"import-config", "--check", "--data-dir", data, file},
		{"import-config", "--data-dir", data, file},
	} {
		var out, errb bytes.Buffer
		if code := realMain(args, &out, &errb); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, errb.String())
		}
		if strings.Contains(out.String(), "is excluded by exclude_nodes entry") {
			t.Fatalf("%v: a warning for a profile that forces no node:\n%s", args, out.String())
		}
	}
	st, err := bench.OpenStore(data)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, id := range []string{"a-step", "b-step"} {
		if b, err := st.GetBenchmark(id); err != nil || b == nil {
			t.Fatalf("benchmark %s not seeded: %v", id, err)
		}
	}
	if s, err := st.GetSuite("both"); err != nil || s == nil {
		t.Fatalf("suite not seeded: %v", err)
	}
}

// A script option that is not a finite number is refused by the check and by
// the import, and what is stored stays.
func TestImportRefusesAnOptionThatIsNotFinite(t *testing.T) {
	const head = "local_node: host-1\ndefaults: {membership: agents}\nprofiles:\n"
	const good = head + "  m-a: {kind: command, cmd: \"engine --port ${PORT}\", needs_mib: 100}\n"
	const bad = head + "  s: {kind: script, script: \"def plan(req, fleet):\\n  return None\\n\", options: {a: .nan}}\n"
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	run := func(yaml string, args ...string) (int, string) {
		file := filepath.Join(dir, "c.yaml")
		if err := os.WriteFile(file, []byte(yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		code := realMain(append(append([]string{"import-config"}, args...), "--data-dir", data, file), &out, &errb)
		return code, out.String() + errb.String()
	}
	if code, said := run(good); code != 0 {
		t.Fatalf("exit %d: %s", code, said)
	}
	for _, flag := range []string{"--check", "--replace"} {
		if code, said := run(bad, flag); code != 1 || !strings.Contains(said, "finite") {
			t.Errorf("%s: exit %d: %s", flag, code, said)
		}
	}
	if code, said := run(good, "--replace"); code != 0 || !strings.Contains(said, "already holds exactly this configuration (revision 1)") {
		t.Errorf("the stored configuration changed: exit %d: %s", code, said)
	}
}
