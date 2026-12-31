package config

import (
	"strings"
	"testing"
)

// A kind: script profile's engines field: parsed into the profile, its
// names checked for shape only (the store is not consulted), refused on
// every other kind.
func TestScriptProfileEnginePins(t *testing.T) {
	c := mustParse(t, scriptProf("    engines:\n      llama: bec9b8e0e69968f3625ffa74bb84ba968a9df383\n      sdcpp: master-1339\n"))
	p := c.Profiles["s"]
	if p.Engines["llama"] != "bec9b8e0e69968f3625ffa74bb84ba968a9df383" || p.Engines["sdcpp"] != "master-1339" || len(p.Engines) != 2 {
		t.Fatalf("engines = %v", p.Engines)
	}
	if c := mustParse(t, scriptProf("")); c.Profiles["s"].Engines != nil {
		t.Fatalf("no engines field: %v", c.Profiles["s"].Engines)
	}
	for _, tc := range []struct{ name, yaml, want string }{
		{"upper-case engine", scriptProf("    engines:\n      Llama: b1\n"), `engines: "Llama" is not an engine name`},
		{"build with a slash", scriptProf("    engines:\n      llama: b/1\n"), `engines: llama: "b/1" is not a build name`},
		{"empty build", scriptProf("    engines:\n      llama: \"\"\n"), `engines: llama: "" is not a build name`},
		{"not a map of strings", scriptProf("    engines: [llama]\n"), "cannot unmarshal !!seq into map[string]string"},
		{"on a command profile", prof("  l:\n    kind: command\n    cmd: run ${PORT}\n    needs_mib: 1\n    engines:\n      llama: b1\n"), "engines: only valid with kind: script"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := parseErr(tc.yaml, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error naming %q, got %v", tc.want, err)
			}
		})
	}
}
