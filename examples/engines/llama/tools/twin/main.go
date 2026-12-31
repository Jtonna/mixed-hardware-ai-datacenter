// Command twin makes, measures and tests kind: script profiles of the llama
// engine (README.md). It talks only to the scheduler API at --api, over the
// routes listed in its help, and changes nothing without --apply.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
)

// Exit codes.
const (
	exitOK         = 0
	exitDiffers    = 1 // a difference, a refusal or an error
	exitUsage      = 2
	exitIncomplete = 3 // ask: the output varies, so it cannot be compared
)

const usageHead = `twin: make, measure and test kind: script profiles of the llama engine.

Usage: twin <command> [flags]

Commands (each prints JSON on stdout and one line on stderr; each is safe to re-run):
  profile new <name> --build B --model F.gguf --ctx N [--parallel N] [--kv-quant T] [--flash-attn] [--arg=A ...]
           --host H                                    the whole model on one node, or
           --host H | --host-from-group, --group-platform P --workers K --shares a,b,... [--n-layer N] [--shared-memory true|false]
                                                       split over free nodes of a platform
           [--ram-mib a,...] [--apply]
           create a profile for a model at stage test (dry run without
           --apply). It does not load before its figures are measured:
           figures --apply, then test, then promote it
  figures  P [--build B] [--wait D] [--apply]
           measure P's memory figures with build B's own tools (P's pin when
           left out) and print them beside those P has. P is a kind script
           profile of single.star, group-split.star or split.star. Even
           without --apply this writes two configuration revisions (a
           temporary profile P--figures comes and goes; it never loads a
           model), starts rpc-server on free nodes for the measurement,
           evicting nothing, and leaves one refused load in the history.
           --apply also writes the figures and the pin to P, in one revision
  plan     --figures [--profiles a,b] [--build B]
           check that every such profile (or those named) records the figures
           build of the programs it would launch: its pin, else B (the build
           about to become active), else the active one; exit 1 names each
           profile to measure again (the pre-check before a build change).
           It also warns of each value of engine_settings.llama that is not
           the one in a profile's own CL table, for every profile whose
           figures do not record their inputs (no option figures_for). No
           load refuses those; the exit code stays the same
  test     P --file F --apply
           the live test of a profile: load P, send one message, check the
           answer, unload, check the event history for a clean load on the
           planned node and a clean unload, and append the result to F;
           however it ends, Ctrl-C included, it unloads or withdraws what it
           loaded and checks that it is gone, or says what to unload by hand;
           it lets a load finish first, and never cuts another client's request;
           refused before the load while the node is busy, or when a check
           that needs no load fails; never evicts
  capture  --profile P --out F [--load --apply]
           write P's launched command (from GET /api/status) to F
  capture  --profile P --out F --from-node-file N1 [--from-node-file N2 ...]
           write P's roles as capture-proc.sh read them on each node (argv,
           environment, program and library sha256) to F, checked against
           the status when P is loaded
  ask      --profile P --seed N --prompt-file F [--max-tokens N] [--load --apply]
           one seeded request (sent twice), output hash, token counts, tok/s
  load     --profile P --marker F --apply
           load P and wait until ready (for capture-proc.sh on the nodes),
           writing the instance to F; same refusals as --load; never evicts
  unload   --marker F --apply   unload the instance load wrote to F, once no
                                request is in flight; never another instance
  help     this text

Removed with the kind: llama profiles they worked on, each refuses with the
reason: make, plan (without --figures), compare, record, swap, unswap.
Common flags: --api URL (default http://127.0.0.1:3122); the API key is read
from $POTLUCK_API_KEY or --key-file, never from a flag value.

Exit codes: 0 done, 1 differs or refused, 2 usage, 3 ask: not comparable.

The only routes the tool calls (any other is refused in code):
`

func usage(w io.Writer) {
	fmt.Fprint(w, usageHead)
	for _, r := range Routes {
		fmt.Fprintf(w, "  %-5s %-27s %s\n", r.Method, r.Path, r.Why)
	}
	fmt.Fprintf(w, "\n--load never evicts: it refuses when anything is queued or loaded on the nodes\n"+
		"the plan takes, and unloads only the instance it loaded, once no request is in flight.\n")
}

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, time.Now))
}

// common are the flags every command takes.
type common struct {
	api, keyFile string
	apply        bool
}

func (c *common) add(fs *flag.FlagSet) {
	fs.StringVar(&c.api, "api", "http://127.0.0.1:3122", "the scheduler API's base URL")
	fs.StringVar(&c.keyFile, "key-file", "", "file holding the API key (else $POTLUCK_API_KEY)")
	fs.BoolVar(&c.apply, "apply", false, "write: import the change, or load and unload with --load")
}

func (c *common) client() (*Client, error) {
	key := os.Getenv("POTLUCK_API_KEY")
	if c.keyFile != "" {
		b, err := os.ReadFile(c.keyFile)
		if err != nil {
			return nil, err
		}
		key = strings.TrimSpace(string(b))
	}
	return &Client{Base: c.api, Key: key}, nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, now func() time.Time) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		usage(stdout)
		if len(args) == 0 {
			return exitUsage
		}
		return exitOK
	}
	cmd, rest := args[0], args[1:]
	if cmd == "profile" {
		return runProfile(ctx, rest, stdout, stderr)
	}
	if removed(cmd, rest) {
		return fail(stderr, cmd, removedErr(cmd))
	}
	fs := flag.NewFlagSet("twin "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cm common
	cm.add(fs)
	testP := "" // test and figures take their profile as an argument, before the flags
	if (cmd == "test" || cmd == "figures") && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		testP, rest = rest[0], rest[1:]
	}
	var (
		profilesF, profileF, build, out, promptFile, file, marker string
		seed, maxTokens                                           int64
		load, figures                                             bool
		nodeFiles                                                 multi
		wait                                                      time.Duration
	)
	fs.StringVar(&profilesF, "profiles", "", "comma-separated profile names")
	fs.StringVar(&profileF, "profile", "", "one profile name")
	fs.StringVar(&build, "build", "", "figures: the llama build to measure on; plan --figures: the build about to become active")
	fs.StringVar(&out, "out", "", "the capture file to write")
	fs.Var(&nodeFiles, "from-node-file", "a capture-proc.sh document of one node (repeatable: one per node)")
	fs.StringVar(&promptFile, "prompt-file", "", "the prompt: text, or a JSON array of chat messages")
	fs.Int64Var(&seed, "seed", -1, "the request's seed")
	fs.Int64Var(&maxTokens, "max-tokens", 0, "cap on the output length (0: not sent); not a sampling field")
	fs.BoolVar(&load, "load", false, "load the profile for this command and unload it after (needs --apply)")
	fs.BoolVar(&figures, "figures", false, "plan: check each profile's recorded figures build against the build it would launch")
	fs.DurationVar(&wait, "wait", 20*time.Minute, "how long a load or unload may take")
	fs.StringVar(&file, "file", "", "test: the model test file (one JSON line per test)")
	fs.StringVar(&marker, "marker", "", "load: the file to write the loaded instance to; unload: the file load wrote")
	if err := fs.Parse(rest); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "twin %s: unexpected argument %q\n", cmd, fs.Arg(0))
		return exitUsage
	}
	c, err := cm.client()
	if err != nil {
		return fail(stderr, cmd, err)
	}
	names := splitList(profilesF)
	ld := Loader{C: c, Wait: wait, Poll: pollEvery, Say: func(s string) { fmt.Fprintf(stderr, "twin %s: %s\n", cmd, s) }}
	if load && !cm.apply {
		return fail(stderr, cmd, errors.New("refused: --load loads and unloads a model: give --apply too"))
	}

	switch cmd {
	case "plan": // --figures
		res, err := Figures(ctx, c, names, build)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, res)
		settingsWarning(stderr, res)
		bad := 0
		for _, p := range res.Profiles {
			if !p.OK {
				bad++
				fmt.Fprintf(stderr, "  %s: %s\n", p.Profile, p.Why)
			}
		}
		fmt.Fprintf(stderr, "twin plan --figures: %d profile(s), %d to measure again\n", len(res.Profiles), bad)
		if !res.OK {
			return exitDiffers
		}
		return exitOK
	case "capture":
		if profileF == "" || out == "" {
			return usageErr(stderr, cmd, errors.New("--profile and --out are required"))
		}
		var capt *Capture
		var err error
		if len(nodeFiles) > 0 {
			if load {
				return usageErr(stderr, cmd, errors.New("--from-node-file reads files made while the profile was loaded: --load does not go with it"))
			}
			// the body first, then the status: an edit in between makes the
			// instance stale (refused)
			var bodies *BodyStamp
			if bodies, err = stampNow(ctx, c, profileF); err == nil {
				capt, err = captureFromNodes(profileF, nodeFiles, now())
			}
			if err == nil {
				capt.CL, err = clCheckNow(ctx, c, profileF)
			}
			if err == nil {
				capt.Bodies = bodies
				var st map[string]any
				if st, err = c.Status(ctx); err == nil {
					in := instanceOf(st, profileF)
					if in != nil && str(in["state"]) != "ready" {
						in = nil
					}
					err = crossCheck(capt, in)
				}
			}
		} else {
			var bodies *BodyStamp
			if bodies, err = stampNow(ctx, c, profileF); err == nil {
				err = ld.With(ctx, profileF, load, func(in map[string]any) error {
					var err error
					if capt, err = captureFrom(profileF, in, now()); err == nil {
						capt.Bodies = bodies
						capt.CL, err = clCheckNow(ctx, c, profileF)
					}
					return err
				})
			}
		}
		if err != nil {
			return fail(stderr, cmd, err)
		}
		bs, _ := json.MarshalIndent(capt, "", "  ")
		if err := os.WriteFile(out, append(bs, '\n'), 0o600); err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, capt)
		for _, x := range capt.CL.differences() {
			fmt.Fprintf(stderr, "  %s\n", x)
		}
		ne := strings.Join(capt.NotExposed, "; ")
		if ne == "" {
			ne = "nothing"
		}
		fmt.Fprintf(stderr, "twin capture: %s (%d role(s), from the %s) written to %s; not exposed: %s\n", profileF, len(capt.Roles), capt.Source, out, ne)
		return exitOK
	case "ask":
		if profileF == "" || promptFile == "" || seed < 0 {
			return usageErr(stderr, cmd, errors.New("--profile, --seed and --prompt-file are required"))
		}
		msgs, promptSHA, err := readPrompt(promptFile)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		bodies, err := stampNow(ctx, c, profileF)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		var res *AskOut
		err = ld.With(ctx, profileF, load, func(in map[string]any) error {
			if err := notStale(profileF, in); err != nil {
				return err
			}
			var err error
			if res, err = Ask(ctx, c, profileF, msgs, promptSHA, seed, maxTokens); err == nil {
				res.Bodies = bodies
			}
			return err
		})
		if err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, res)
		r := res.Runs[0]
		fmt.Fprintf(stderr, "twin ask: %s seed %d: %s, output %s, %d in / %d out\n", profileF, seed, res.Result, short(res.OutputSHA256), r.PromptTokens, r.CompletionTokens)
		if !res.Comparable {
			return exitIncomplete
		}
		return exitOK
	case "test":
		if testP == "" || file == "" || profileF != "" || profilesF != "" {
			return usageErr(stderr, cmd, errors.New("want: twin test <profile> --file <model test file> --apply"))
		}
		if !cm.apply {
			return fail(stderr, cmd, errors.New("refused: test loads and unloads a model: give --apply"))
		}
		// the first interrupt ends the test and cleans up; from then on
		// an interrupt ends the tool as usual
		tctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		context.AfterFunc(tctx, stop)
		if _, err := readModelTests(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail(stderr, cmd, err)
		}
		mt, err := RunModelTest(tctx, c, ld, testP, now)
		if err != nil {
			return fail(stderr, cmd, fmt.Errorf("%w (nothing recorded)", err))
		}
		if err := appendRecord(file, mt); err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, mt)
		if mt.Learned != nil {
			fmt.Fprintf(stderr, "  note: %s\n", mt.Learned)
		}
		if !mt.Pass {
			for _, w := range mt.Why {
				fmt.Fprintf(stderr, "  %s\n", w)
			}
			fmt.Fprintf(stderr, "twin test: %s did not pass, recorded in %s\n", mt.Twin, file)
			return exitDiffers
		}
		fmt.Fprintf(stderr, "twin test: %s passed on %v (platform %s), appended to %s; read the answer: %q\n", mt.Twin, mt.Nodes, mt.Platform, file, mt.Answer.Content)
		return exitOK
	case "figures":
		if testP == "" || profileF != "" || profilesF != "" {
			return usageErr(stderr, cmd, errors.New("want: twin figures <profile> [--build B] [--apply]"))
		}
		// an interrupt ends the wait; the temporary profile is still removed
		fctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		context.AfterFunc(fctx, stop)
		res, err := MeasureFigures(fctx, c, ld, testP, build, cm.apply)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, res)
		for _, x := range res.Options {
			fmt.Fprintf(stderr, "  %-20s %v -> %v\n", x.Option, orNone(x.Old), orNone(x.New))
		}
		fmt.Fprintf(stderr, "  the host process takes %d MiB of its machine's memory beside the device (projected); the profile states %d MiB of host RAM\n", res.HostProcessMiB, res.HostRAMMiB)
		for _, x := range res.Notes {
			fmt.Fprintf(stderr, "  note: %s\n", x)
		}
		switch {
		case res.Applied:
			fmt.Fprintf(stderr, "twin figures: %s: %d option(s) changed, measured on llama build %s, revision %d\n", testP, res.Changed, short(res.Build), res.Revision)
		case cm.apply:
			fmt.Fprintf(stderr, "twin figures: %s has these figures and this pin already\n", testP)
		default:
			fmt.Fprintf(stderr, "twin figures: %s: %d option(s) would change (--apply to write them)\n", testP, res.Changed)
		}
		return exitOK
	case "load":
		if profileF == "" || marker == "" {
			return usageErr(stderr, cmd, errors.New("--profile and --marker are required"))
		}
		if !cm.apply {
			return fail(stderr, cmd, errors.New("refused: load changes what runs on the fleet: give --apply"))
		}
		if _, err := os.Stat(marker); err == nil {
			return fail(stderr, cmd, fmt.Errorf("refused: %s exists: an earlier twin load was not unloaded (twin unload --marker %s)", marker, marker))
		}
		_, id, err := ld.Load(ctx, profileF)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		m := LoadMarker{Format: loadMarkerFormat, Profile: profileF, Instance: id, API: cm.api, LoadedAt: now().UTC().Format(time.RFC3339)}
		bs, _ := json.MarshalIndent(m, "", "  ")
		if err := os.WriteFile(marker, append(bs, '\n'), 0o600); err != nil {
			return fail(stderr, cmd, fmt.Errorf("%s is loaded (%s) but the marker could not be written: %v", profileF, id, err))
		}
		emit(stdout, m)
		fmt.Fprintf(stderr, "twin load: %s loaded (%s), marker %s\n", profileF, id, marker)
		return exitOK
	case "unload":
		if marker == "" {
			return usageErr(stderr, cmd, errors.New("--marker is required: unload stops only the instance twin load started"))
		}
		if !cm.apply {
			return fail(stderr, cmd, errors.New("refused: unload changes what runs on the fleet: give --apply"))
		}
		var m LoadMarker
		if err := readJSON(marker, &m); err != nil {
			return fail(stderr, cmd, err)
		}
		switch {
		case m.Format != loadMarkerFormat || m.Profile == "" || m.Instance == "":
			return fail(stderr, cmd, fmt.Errorf("refused: %s is not a twin load marker", marker))
		case profileF != "" && profileF != m.Profile:
			return fail(stderr, cmd, fmt.Errorf("refused: %s marks a load of %s, not %s", marker, m.Profile, profileF))
		case m.API != cm.api:
			return fail(stderr, cmd, fmt.Errorf("refused: %s marks a load through %s, not %s", marker, m.API, cm.api))
		}
		if err := ld.Unload(ctx, m.Profile, m.Instance); err != nil {
			return fail(stderr, cmd, fmt.Errorf("%w; the marker stays: run twin unload again when it is idle", err))
		}
		if err := os.Remove(marker); err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, map[string]any{"profile": m.Profile, "instance": m.Instance, "unloaded": true})
		fmt.Fprintf(stderr, "twin unload: %s (%s) unloaded, marker removed\n", m.Profile, m.Instance)
		return exitOK
	}
	fmt.Fprintf(stderr, "twin: unknown command %q (twin help)\n", cmd)
	return exitUsage
}

// settingsWarning lists the changed values of engine_settings.llama that no
// load refuses (FiguresCheck.Settings).
func settingsWarning(w io.Writer, res *FiguresOut) {
	n := 0
	for _, p := range res.Profiles {
		if p.SettingsWhy != "" {
			n++
		}
	}
	if n == 0 {
		return
	}
	bar := strings.Repeat("!", 72)
	fmt.Fprintf(w, "%s\nWARNING: engine_settings.llama is not what %d profile(s) without figures_for have in\ntheir CL table. No load refuses this, unless it says so below. Check each one:\n", bar, n)
	for _, p := range res.Profiles {
		if p.SettingsWhy == "" {
			continue
		}
		fmt.Fprintf(w, "  %s: %s\n", p.Profile, p.SettingsWhy)
		for _, d := range p.Settings {
			twin, _ := json.Marshal(d.Twin) // as JSON: 8 and "8" differ
			now, _ := json.Marshal(d.Settings)
			why := ""
			if d.Why != cltable.OtherValue {
				why = " (" + d.Why + ")"
			}
			fmt.Fprintf(w, "    %s: %s in the profile's CL table, %s in engine_settings.llama%s\n", d.Key, twin, now, why)
		}
	}
	fmt.Fprintf(w, "%s\n", bar)
}

func emit(w io.Writer, v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Fprintln(w, string(b))
}

func fail(w io.Writer, cmd string, err error) int {
	fmt.Fprintf(w, "twin %s: %v\n", cmd, err)
	return exitDiffers
}

func usageErr(w io.Writer, cmd string, err error) int {
	fmt.Fprintf(w, "twin %s: %v\n", cmd, err)
	return exitUsage
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }
