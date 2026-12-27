package agentproto

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGenericWire(t *testing.T) {
	r := LaunchRequest{LaunchID: "ln-1", Role: RoleEngine, Release: "0.1.12", Generic: &GenericSpec{Engine: "e", Build: "b",
		Runtime: RuntimeProgram, Program: "srv", Args: []string{"--port", "{port}"}, Env: map[string]string{"A": "{key}"},
		HealthPath: "/health", ExpectMiB: 1, ExpectRAMMiB: 2, APIKey: "k", Files: []string{"m.gguf"}}}
	b, _ := json.Marshal(r)
	for _, want := range []string{`"role":"engine"`, `"generic":{"engine":"e","build":"b","runtime":"program","program":"srv","args":["--port","{port}"],"env":{"A":"{key}"},"health_path":"/health","expect_mib":1,"expect_ram_mib":2,"api_key":"k","files":["m.gguf"]}`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
	// A worker request is unchanged: no generic key.
	b, _ = json.Marshal(LaunchRequest{LaunchID: "ln-1", Role: RoleWorker, Worker: &WorkerSpec{}})
	if strings.Contains(string(b), "generic") {
		t.Fatal(string(b))
	}
	b, _ = json.Marshal(Heartbeat{})
	if strings.Contains(string(b), "engine_sets") {
		t.Fatal("engine_sets is omitted when none are held")
	}
	b, _ = json.Marshal(Heartbeat{EngineSets: []EngineSet{{Engine: "e", Build: "b", Bytes: 3}}})
	if !strings.Contains(string(b), `"engine_sets":[{"engine":"e","build":"b","bytes":3}]`) {
		t.Fatal(string(b))
	}
}

func TestGenericRefusalStatuses(t *testing.T) {
	for k, v := range map[string]int{ReasonEngineNotHeld: 424, ReasonRuntimeUnsupported: 501, ReasonBadPlaceholder: 400, ReasonFileOutsideSources: 400} {
		if LaunchRefusalStatus[k] != v {
			t.Errorf("%s: %d", k, LaunchRefusalStatus[k])
		}
	}
}

func TestEngineNamesAndPaths(t *testing.T) {
	for _, ok := range []string{"sdcpp", "master-1339-75c49f8", "a.b_c-d", "0"} {
		if !ValidEngineName(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "..", "A", "-x", "x/y", "b.part", strings.Repeat("a", 65)} {
		if ValidEngineName(bad) {
			t.Errorf("%q taken", bad)
		}
	}
	if !ImageDigestRE.MatchString("docker.io/vllm/vllm-openai@sha256:"+strings.Repeat("0f", 32)) || ImageDigestRE.MatchString("docker.io/vllm/vllm-openai:latest") {
		t.Fatal("digest rule")
	}
	if EngineManifestPath("e", "b") != "/api/pool/engines/e/b/manifest" || EngineFilePath("e", "b", "p", "bin/x") != "/api/pool/engines/e/b/files/p/bin/x" {
		t.Fatal("paths")
	}
	for _, bad := range []string{"", "/abs", "a/../b", "a//b", `a\b`, "C:x", "./a"} {
		if CheckRelPath(bad) == nil {
			t.Errorf("%q taken", bad)
		}
	}
	if CheckRelPath("lib/x.so") != nil {
		t.Fatal("plain path refused")
	}
}
