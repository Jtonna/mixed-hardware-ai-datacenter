package generic

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
)

// testOpts are llama options: a kind: command line ignores them.
var testOpts = engine.BuildOptions{
	ServerBin:   "llama-server-rpc",
	ModelsDir:   "/models",
	LocalDevice: "CUDA0",
	CacheRAMMiB: 2048, CtxCheckpoints: 32,
}

func local(budget int) core.PlacedNode {
	return core.PlacedNode{ID: "host-1", Local: true, BudgetMiB: budget}
}

func TestBuildArgsCommandKind(t *testing.T) {
	p := core.Profile{Name: "w", Kind: core.KindCommand,
		Cmd: `env -u LD_LIBRARY_PATH /opt/whisper/venv/bin/python /opt/whisper/server.py --host 127.0.0.1 --port ${PORT} --model large-v3-turbo`}
	argv, err := Engine{}.LaunchArgs(p, core.Placement{Nodes: []core.PlacedNode{local(5400)}}, 5802, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"env", "-u", "LD_LIBRARY_PATH", "/opt/whisper/venv/bin/python", "/opt/whisper/server.py", "--host", "127.0.0.1", "--port", "5802", "--model", "large-v3-turbo"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("got %q", argv)
	}
}

func TestExpandCommand(t *testing.T) {
	tests := []struct {
		name, in string
		want     []string
		wantErr  bool
	}{
		{"plain", "a b  c", []string{"a", "b", "c"}, false},
		{"port twice", "x --port ${PORT} --u http://h:${PORT}/", []string{"x", "--port", "7", "--u", "http://h:7/"}, false},
		{"double quotes keep spaces", `a "b c" d`, []string{"a", "b c", "d"}, false},
		{"single quotes literal", `a 'b "c" $d' e`, []string{"a", `b "c" $d`, "e"}, false},
		{"backslash space", `a b\ c`, []string{"a", "b c"}, false},
		{"escaped quote in double quotes", `a "b\"c"`, []string{"a", `b"c`}, false},
		{"backslash literal in double quotes", `a "b\nc"`, []string{"a", `b\nc`}, false},
		{"adjacent quoted pieces join", `a"b c"'d e'f`, []string{"ab cd ef"}, false},
		{"empty quoted arg kept", `a "" b`, []string{"a", "", "b"}, false},
		{"tabs and newlines separate", "a\tb\nc", []string{"a", "b", "c"}, false},
		{"unterminated double", `a "b`, nil, true},
		{"unterminated single", `a 'b`, nil, true},
		{"trailing backslash", `a b\`, nil, true},
		{"empty", "   ", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExpandCommand(tc.in, 7)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

// kind: command profiles get exactly the expanded command: no verbosity flag.
func TestBuildArgsCommandKindHasNoVerbosityFlag(t *testing.T) {
	p := core.Profile{Name: "c", Kind: core.KindCommand, Cmd: "sd-server --port ${PORT}"}
	argv, err := Engine{}.LaunchArgs(p, core.Placement{Nodes: []core.PlacedNode{local(1)}}, 7, testOpts)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(argv, " "); got != "sd-server --port 7" {
		t.Fatalf("argv = %q", got)
	}
}

// A kind: command child's environment is never touched (it was the kind:
// command case of instance's TestChildEnvOverrides).
func TestChildEnvCommandUnaffected(t *testing.T) {
	remoteOnly := core.Placement{Nodes: []core.PlacedNode{{ID: "a", Addr: "192.0.2.2:50052", BudgetMiB: 1}, {ID: "b", Addr: "192.0.2.3:50052", BudgetMiB: 1}}}
	cmdProf := core.Profile{Name: "c", Kind: core.KindCommand, Cmd: "x ${PORT}"}
	if got := (Engine{}).ChildEnv(cmdProf, remoteOnly); len(got) != 0 {
		t.Errorf("kind: command must be unaffected: %q", got)
	}
}
