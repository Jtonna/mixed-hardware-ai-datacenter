// Command plan-snapshot records one anonymized plan snapshot from a running
// scheduler's API, for the offline replay of llama placement (R7), or
// checks that a snapshot file names no machine.
//
// It lives beside the llama example, not under cmd/: it is a developer tool
// for proving the llama script library against the Go placement, it knows
// the llama profiles' plan reports, and it is never shipped or linked into
// the scheduler or the agent.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/snapshot"
)

const usage = `plan-snapshot records what a scheduler decided its llama plans from.

  plan-snapshot --api http://HOST:PORT --out SNAPSHOT.json --mapping PRIVATE.json [--token-file FILE] [--models-root /models]
  plan-snapshot --check SNAPSHOT.json [--mapping PRIVATE.json]

Recording reads GET /api/config/export, GET /api/status, for every
kind: llama profile POST /api/plan (the plan check: it computes a plan and
changes nothing), then GET /api/debug/plan-inputs when the scheduler has it
(exact tier settings, held figures, last files, base needs; without it the
snapshot lists them as missing). It refuses every other call, before it is
sent.

The snapshot is anonymized: nodes become node-a, node-b, ... (by priority,
then id), addresses addr-N, MAC-like ids mac-N, URL hosts host-N, paths
outside the model root path-N, secret fields "redacted"; machine names
inside other strings are replaced too. It is checked clean before it is
written. The mapping (what each generic name stands for) is private: it is
refused inside a git checkout.

--check exits 1 and lists every string that looks like an address, a MAC,
a private host name, a home directory, key material, an unredacted secret
field, or (with --mapping) a name the recording replaced.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("plan-snapshot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	api := fs.String("api", "", "the scheduler's API base URL")
	out := fs.String("out", "", "the snapshot file to write")
	mapping := fs.String("mapping", "", "the private mapping file (write when recording, read with --check)")
	tokenFile := fs.String("token-file", "", "a file holding the API bearer token")
	modelsRoot := fs.String("models-root", "/models", "paths under it are kept")
	check := fs.String("check", "", "check a snapshot file instead of recording")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if *check != "" {
		return runCheck(*check, *mapping, stdout, stderr)
	}
	if *api == "" || *out == "" || *mapping == "" {
		fs.Usage()
		return 2
	}
	token := ""
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		token = strings.TrimSpace(string(b))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rec := &snapshot.Recorder{Base: *api, Token: token, ModelsRoot: *modelsRoot}
	s, m, err := rec.Record(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := snapshot.WriteFiles(s, m, *out, *mapping); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s (%d nodes, %d llama plans, %d busy) and the private mapping %s\n", *out, len(s.Nodes), len(s.Plans), len(s.Busy), *mapping)
	return 0
}

func runCheck(path, mapping string, stdout, stderr io.Writer) int {
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var real []string
	if mapping != "" {
		m, err := snapshot.ReadMapping(mapping)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		real = m.Real()
	}
	found, err := snapshot.Check(b, real)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, f := range found {
		fmt.Fprintln(stdout, f)
	}
	if len(found) > 0 {
		fmt.Fprintf(stderr, "%s: %d findings\n", path, len(found))
		return 1
	}
	fmt.Fprintf(stdout, "%s: clean\n", path)
	return 0
}
