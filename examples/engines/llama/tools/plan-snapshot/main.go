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

  plan-snapshot --api http://HOST:PORT --out SNAPSHOT.json --mapping PRIVATE.json [--token-file FILE] [--models-root /models] [--redact WORD]...
  plan-snapshot --check SNAPSHOT.json [--mapping PRIVATE.json]

Recording reads GET /api/config/export, GET /api/status, for every
kind: llama profile POST /api/plan (the plan check: it computes a plan and
changes nothing). It refuses every other call, before it is sent. What it
does not read (tier settings per node, held figures, last files, base
needs) the snapshot lists as missing.

The snapshot is anonymized: nodes become node-a, node-b, ... (by priority,
then id), addresses addr-N, MAC-like ids mac-N, hosts of URLs, UNC paths
and host:port host-N, e-mail addresses email-N, the model root /models,
other paths path-N, each --redact WORD (a user name, say) name-N. Machine
names inside other strings (profile and benchmark names, aliases, messages)
are replaced too, and so are the words of a node's name, common words such
as desktop or gpu left out. Secrets become "redacted":
everything under a secret-looking field, the argument of a secret-looking
flag (--api-key X, --hf-token=X), URL users and passwords, strings with a
key prefix (sk-, hf_, ghp_ ...). It is checked as --check does before it is
written, and not written when the check finds something.
The mapping (what each generic name stands for) is private: it is refused
inside a git checkout.

Read a recording before you commit it: script source, descriptions and
messages are free text, and no pattern knows every name.

--check exits 1 and lists every string that looks like an address, a MAC,
a private host name, a UNC host, host:port, a URL user and password, an
e-mail address, a home directory, key material or a key prefix, an
unredacted secret field or flag argument, a name that is not generic in a
field that names nodes (force_nodes and the like), or (with --mapping) a
name the recording replaced or a word of one.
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
	modelsRoot := fs.String("models-root", "/models", "the model root: written as /models")
	var redact []string
	fs.Func("redact", "a word to replace wherever it appears (repeatable)", func(w string) error {
		if strings.TrimSpace(w) == "" {
			return fmt.Errorf("an empty word")
		}
		redact = append(redact, w)
		return nil
	})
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
	rec := &snapshot.Recorder{Base: *api, Token: token, ModelsRoot: *modelsRoot, Redact: redact}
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
