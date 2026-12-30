// Command twin proves kind: llama profiles equal to script twins and swaps
// their names, a batch at a time (README.md). It talks only to the
// scheduler API at --api, over the routes listed in its help, and changes
// nothing without --apply.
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
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Exit codes.
const (
	exitOK         = 0
	exitDiffers    = 1 // a difference, a refusal or an error
	exitUsage      = 2
	exitIncomplete = 3 // equal where compared, but a part could not be compared
)

const usageHead = `twin: prove kind: llama profiles equal to their script twins, then swap the names.

Usage: twin <command> [flags]

Commands (each prints JSON on stdout and one line on stderr; each is safe to re-run):
  make     --profiles a,b [--build B] [--ready-timeout a=S,...] [--n-layer a=N,...] [--host-ram a=MiB,...] [--apply]
           generate each P's twin P--script (kind script, stage test) from
           the kind: llama profile: single.star for one forced node,
           group-split.star for an automatic placement or a forced split
           (any free nodes of the workers' platform), split.star for a
           forced split over workers of different platforms; without
           --apply a dry-run import shows the change
  make     --refresh --profiles a,b --build B [--apply]
           a llama build change: make each existing twin's figures again on
           B (P--script, or P once swapped, from its kind: llama original's
           plan), changing only the figures, their build and the pin;
           refused while the scheduler still projects with another llama
  plan     --profiles a,b       compare the plan of P and P--script field by field
  plan     --figures [--profiles a,b] [--build B]
           check that every twin (or those named) records the figures build
           of the programs it would launch: its pin, else B (the build about
           to become active), else the active one; exit 1 names each twin
           to make again (the pre-check before a llama build change)
  figures  P [--build B] [--wait D] [--apply]
           measure P's memory figures with build B's own tools (P's pin when
           left out) and print them beside those P has. P is a kind script
           profile of single.star, group-split.star or split.star; it needs
           no kind: llama original. Even without --apply this writes two
           configuration revisions (a temporary profile P--figures comes and
           goes; it never loads a model), starts rpc-server on free nodes
           for the measurement, evicting nothing, and leaves one refused
           load in the history. --apply also writes the figures and the pin
           to P, in one revision
  capture  --profile P --out F [--load --apply]
           write P's launched command (from GET /api/status) to F
  capture  --profile P --out F --from-node-file N1 [--from-node-file N2 ...]
           write P's roles as capture-proc.sh read them on each node (argv,
           environment, program and library sha256) to F, checked against
           the status when P is loaded
  compare  --a F --b F          compare two captures (port, key file, program folder allowed),
                                and a twin's CL table with the settings now
  ask      --profile P --seed N --prompt-file F [--max-tokens N] [--load --apply]
           one seeded request (sent twice), output hash, token counts, tok/s
  record   --file F --profile P [--plan F] [--compare F] [--ask-a F --ask-b F --prompt-file F]
           [--peaks-a n,n --peaks-b n,n --need N]
           [--proof env|programs|memory=pass:<evidence>, only for what the tool did not measure]
           append P's proof line to the record file F; every input must be
           of P's and P--script's bodies as they are now
  load     --profile P --marker F --apply
           load P and wait until ready (for capture-proc.sh on the nodes),
           writing the instance to F; same refusals as --load; never evicts
  unload   --marker F --apply   unload the instance load wrote to F, once no
                                request is in flight; never another instance
  test     P --file F --apply
           the live test of a model: load P--script, send one message, check
           the answer, unload, check the event history for a clean load on
           the planned node and a clean unload, and append the result to F;
           however it ends, Ctrl-C included, it unloads or withdraws what it
           loaded and checks that it is gone, or says what to unload by hand;
           it lets a load finish first, and never cuts another client's request;
           refused before the load while the node is busy, or when a check
           that needs no load fails; never evicts
  swap     --profiles a,b --model-test F [--apply]
           the swap below, on one passed test per model file, llama build and
           platform instead of each profile's proofs; every check that needs
           no load is made for each profile, and no flag lifts one; a warning
           names each profile planned on another node than the tested one
  swap     --profiles a,b --record F [--apply] [--accept-static-needs a,...]
           P -> P--llama (stage test), P--script -> P; refuses a twin with
           static needs on a shared-memory node unless named, and any split
           twin while the fill reserve is on (see README)
  unswap   --profiles a,b [--apply]              the way back
  help     this text

Common flags: --api URL (default http://127.0.0.1:3122); the API key is read
from $POTLUCK_API_KEY or --key-file, never from a flag value.

Exit codes: 0 equal or done, 1 differs or refused, 2 usage, 3 incomplete.

The only routes the tool calls (any other is refused in code):
`

func usage(w io.Writer) {
	fmt.Fprint(w, usageHead)
	for _, r := range Routes {
		fmt.Fprintf(w, "  %-5s %-27s %s\n", r.Method, r.Path, r.Why)
	}
	fmt.Fprintf(w, "\nAt most %d profiles per make or swap (one config import, one revision). --load never evicts:\n"+
		"it refuses when anything is queued or loaded on the nodes the plan takes, and unloads only the instance\n"+
		"it loaded, once no request is in flight.\n", MaxBatch)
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
	fs := flag.NewFlagSet("twin "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cm common
	cm.add(fs)
	testP := "" // test and figures take their profile as an argument, before the flags
	if (cmd == "test" || cmd == "figures") && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		testP, rest = rest[0], rest[1:]
	}
	var (
		profilesF, profileF, build, timeoutsF, nLayersF, hostRAMF, out, a, b, promptFile, file string
		planF, compareF, askA, askB, peaksA, peaksB, recordF                                   string
		seed, maxTokens                                                                        int64
		need                                                                                   float64
		load, figures, refresh                                                                 bool
		marker, acceptStaticF, modelTestF                                                      string
		proofs, nodeFiles                                                                      multi
		wait                                                                                   time.Duration
	)
	fs.StringVar(&profilesF, "profiles", "", "comma-separated profile names")
	fs.StringVar(&profileF, "profile", "", "one profile name")
	fs.StringVar(&build, "build", "", "the llama engine build the twins pin")
	fs.StringVar(&timeoutsF, "ready-timeout", "", "P=seconds,...: the Go load timeout of a profile without load_timeout")
	fs.StringVar(&hostRAMF, "host-ram", "", "P=MiB,...: the system RAM the host needs free, for a host with memory of its own whose figure no route gives whole (a draft)")
	fs.StringVar(&nLayersF, "n-layer", "", "P=N,...: a split's model layer count (GGUF block_count), when the host's share is at most one half")
	fs.StringVar(&out, "out", "", "the capture file to write")
	fs.Var(&nodeFiles, "from-node-file", "a capture-proc.sh document of one node (repeatable: one per node)")
	fs.StringVar(&a, "a", "", "capture A")
	fs.StringVar(&b, "b", "", "capture B")
	fs.StringVar(&promptFile, "prompt-file", "", "the prompt: text, or a JSON array of chat messages")
	fs.Int64Var(&seed, "seed", -1, "the request's seed")
	fs.Int64Var(&maxTokens, "max-tokens", 0, "cap on the output length (0: not sent); not a sampling field")
	fs.BoolVar(&load, "load", false, "load the profile for this command and unload it after (needs --apply)")
	fs.BoolVar(&refresh, "refresh", false, "make: make existing twins' figures again on --build (swapped or not), changing only the figures, their build and the pin")
	fs.BoolVar(&figures, "figures", false, "plan: check each twin's recorded figures build against the build it would launch (--build: the build about to become active)")
	fs.DurationVar(&wait, "wait", 20*time.Minute, "how long a load or unload may take")
	fs.StringVar(&file, "file", "", "the record file (one JSON line per profile), or test's model test file (one line per test)")
	fs.StringVar(&planF, "plan", "", "output of twin plan")
	fs.StringVar(&compareF, "compare", "", "output of twin compare")
	fs.StringVar(&askA, "ask-a", "", "output of twin ask for P")
	fs.StringVar(&askB, "ask-b", "", "output of twin ask for P--script")
	fs.StringVar(&peaksA, "peaks-a", "", "measured peaks of P (MiB), comma-separated")
	fs.StringVar(&peaksB, "peaks-b", "", "measured peaks of P--script (MiB), comma-separated")
	fs.Float64Var(&need, "need", 0, "the twin's stated need (device_mib)")
	fs.StringVar(&marker, "marker", "", "load: the file to write the loaded instance to; unload: the file load wrote")
	fs.Var(&proofs, "proof", "name=pass:<evidence> for env, programs or memory (repeatable)")
	fs.StringVar(&recordF, "record", "", "the record file a swap reads")
	fs.StringVar(&modelTestF, "model-test", "", "swap: the file twin test wrote, in place of --record; plan: the same file, for what a test's load taught its twin")
	fs.StringVar(&acceptStaticF, "accept-static-needs", "", "P,...: the profiles whose twins may swap with static needs on a shared-memory node, each named (only with the release reviewer's agreement for that profile)")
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
	case "make":
		timeouts, err := parsePerProfile("--ready-timeout", timeoutsF, 1)
		if err != nil {
			return usageErr(stderr, cmd, err)
		}
		nLayers, err := parsePerProfile("--n-layer", nLayersF, 0)
		if err != nil {
			return usageErr(stderr, cmd, err)
		}
		hostRAMs, err := parsePerProfile("--host-ram", hostRAMF, 1)
		if err != nil {
			return usageErr(stderr, cmd, err)
		}
		res, err := Make(ctx, c, names, build, timeouts, nLayers, hostRAMs, refresh, cm.apply)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, res)
		n, refused := 0, 0
		for _, p := range res.Profiles {
			switch p.Action {
			case "create", "refresh":
				n++
			case "refused":
				refused++
				fmt.Fprintf(stderr, "  %s refused: %s\n", p.Profile, p.Refused)
			}
		}
		switch {
		case refused > 0:
			fmt.Fprintf(stderr, "twin make: %d refused; nothing imported (revision %d)\n", refused, res.Revision)
			return exitDiffers
		case res.Applied:
			fmt.Fprintf(stderr, "twin make: %d twin(s) imported, revision %d -> %d\n", n, res.Revision, res.NewRevision)
		case n == 0:
			fmt.Fprintf(stderr, "twin make: every twin exists already, unchanged (revision %d)\n", res.Revision)
		default:
			fmt.Fprintf(stderr, "twin make: %d twin(s) would be imported (dry run on revision %d; --apply to import)\n", n, res.Revision)
		}
		return exitOK
	case "plan":
		if figures {
			res, err := Figures(ctx, c, names, build)
			if err != nil {
				return fail(stderr, cmd, err)
			}
			emit(stdout, res)
			bad := 0
			for _, p := range res.Profiles {
				if !p.OK {
					bad++
					fmt.Fprintf(stderr, "  %s: %s\n", p.Profile, p.Why)
				}
			}
			fmt.Fprintf(stderr, "twin plan --figures: %d twin(s), %d to make again\n", len(res.Profiles), bad)
			if !res.OK {
				return exitDiffers
			}
			return exitOK
		}
		if err := batchSize(names); err != nil {
			return usageErr(stderr, cmd, err)
		}
		tests, err := earlierTests(modelTestF, false)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		res, err := Plans(ctx, c, names, tests)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, res)
		d := 0
		for _, p := range res.Profiles {
			d += len(p.Differences)
			for _, x := range p.Notes {
				fmt.Fprintf(stderr, "  %s: %s\n", p.Profile, x)
			}
			if p.NotCompared != "" {
				fmt.Fprintf(stderr, "  %s: %s\n", p.Profile, p.NotCompared)
			}
		}
		fmt.Fprintf(stderr, "twin plan: %d profile(s), %d difference(s)\n", len(res.Profiles), d)
		if !res.Equal {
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
			// the bodies first, then the status: an edit in between makes
			// the instance stale (refused) or the stamp old (record refuses)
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
		ne := strings.Join(capt.NotExposed, "; ")
		if ne == "" {
			ne = "nothing"
		}
		fmt.Fprintf(stderr, "twin capture: %s (%d role(s), from the %s) written to %s; not exposed: %s\n", profileF, len(capt.Roles), capt.Source, out, ne)
		return exitOK
	case "compare":
		ca, err := readCapture(a)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		cb, err := readCapture(b)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		res := compareCaptures(ca, cb)
		if err := res.compareSides(a, b); err != nil {
			return fail(stderr, cmd, err)
		}
		if err := clCompareNow(ctx, c, ca, cb, &res); err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, res)
		fmt.Fprintf(stderr, "twin compare: %s: argv %s, env %s, programs %s, %d difference(s), %d allowed\n", res.Result, res.Argv, res.Env, res.Programs, len(res.Differences), len(res.Allowed))
		switch res.Result {
		case "equal":
			return exitOK
		case "incomplete":
			return exitIncomplete
		}
		return exitDiffers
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
	case "record":
		if file == "" || profileF == "" {
			return usageErr(stderr, cmd, errors.New("--file and --profile are required"))
		}
		in := RecordIn{Profile: profileF, PlanFile: planF, CompareFile: compareF, AskA: askA, AskB: askB, PromptFile: promptFile, NeedMiB: need,
			OperatorEvidence: map[string]Proof{}}
		if in.PeaksA, err = floats(peaksA); err == nil {
			in.PeaksB, err = floats(peaksB)
		}
		if err != nil {
			return usageErr(stderr, cmd, err)
		}
		for _, p := range proofs {
			n, pr, err := parseProof(p)
			if err != nil {
				return usageErr(stderr, cmd, err)
			}
			in.OperatorEvidence[n] = pr
		}
		rec, err := MakeRecord(ctx, c, in, now())
		if err != nil {
			return fail(stderr, cmd, err)
		}
		if err := appendRecord(file, rec); err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, rec)
		var st []string
		for _, n := range proofNames {
			st = append(st, n+" "+rec.Proofs[n].Status)
		}
		fmt.Fprintf(stderr, "twin record: %s pass=%v (%s), appended to %s\n", profileF, rec.Pass, strings.Join(st, ", "), file)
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
		earlier, err := earlierTests(file, true)
		if err != nil {
			return fail(stderr, cmd, err)
		}
		mt, err := RunModelTest(tctx, c, ld, testP, now, earlier)
		if err != nil {
			return fail(stderr, cmd, fmt.Errorf("%w (nothing recorded)", err))
		}
		if err := appendRecord(file, mt); err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, mt)
		if mt.Learned != nil {
			fmt.Fprintf(stderr, "  note: %s; swap and plan accept exactly that with --model-test %s\n", mt.Learned, file)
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
	case "swap", "unswap":
		res, err := Swap(ctx, c, names, recordF, modelTestF, cmd == "unswap", cm.apply, splitList(acceptStaticF))
		if err != nil {
			return fail(stderr, cmd, err)
		}
		emit(stdout, res)
		refused := 0
		for _, p := range res.Profiles {
			if modelTestF != "" && len(p.Notes) > 0 {
				fmt.Fprintf(stderr, "  %s: %s\n", p.Profile, p.Notes[0]) // the test it is taken on
			}
			for _, x := range p.Notes {
				if strings.Contains(x, reservedMore) {
					fmt.Fprintf(stderr, "  %s: %s\n", p.Profile, x)
				}
			}
			if p.Learned != "" {
				fmt.Fprintf(stderr, "  %s: %s\n", p.Profile, p.Learned)
			}
			for _, w := range p.Warnings {
				fmt.Fprintf(stderr, "  WARNING: %s\n", w)
			}
			if p.Action == "refused" {
				refused++
				fmt.Fprintf(stderr, "  %s refused: %s\n", p.Profile, p.Refused)
			}
		}
		switch {
		case refused > 0:
			fmt.Fprintf(stderr, "twin %s: %d refused; nothing imported (revision %d)\n", cmd, refused, res.Revision)
			return exitDiffers
		case res.Applied:
			fmt.Fprintf(stderr, "twin %s: %d profile(s), revision %d -> %d\n", cmd, len(res.Profiles), res.Revision, res.NewRevision)
		default:
			fmt.Fprintf(stderr, "twin %s: %d profile(s) would change (dry run on revision %d; --apply to import)\n", cmd, len(res.Profiles), res.Revision)
		}
		return exitOK
	}
	fmt.Fprintf(stderr, "twin: unknown command %q (twin help)\n", cmd)
	return exitUsage
}

// earlierTests reads a model test file: none without a file, or, with
// absentOK, when it is not there yet.
func earlierTests(file string, absentOK bool) ([]ModelTest, error) {
	if file == "" {
		return nil, nil
	}
	ts, err := readModelTests(file)
	if absentOK && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return ts, err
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

// parsePerProfile reads P=N,... with every N at least least.
func parsePerProfile(flag, s string, least int64) (map[string]int64, error) {
	out := map[string]int64{}
	for _, p := range splitList(s) {
		n, v, ok := strings.Cut(p, "=")
		x, err := strconv.ParseInt(v, 10, 64)
		if !ok || n == "" || err != nil || x < least {
			return nil, fmt.Errorf("%s %q: want P=<whole number of %d or more>", flag, p, least)
		}
		out[n] = x
	}
	return out, nil
}

func floats(s string) ([]float64, error) {
	var out []float64
	for _, p := range splitList(s) {
		f, err := strconv.ParseFloat(p, 64)
		if err != nil || f <= 0 {
			return nil, fmt.Errorf("%q is not a positive number of MiB", p)
		}
		out = append(out, f)
	}
	return out, nil
}

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }
