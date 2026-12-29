package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// The proofs of the "same commands" class, all of which must pass before
// a swap.
var proofNames = []string{"plan", "argv", "env", "programs", "tokens", "memory"}

// operatorProofs are the proofs an operator may state with evidence
// (--proof) when the tool did not measure them: env and programs without
// node captures, memory without --peaks-a/--peaks-b.
var operatorProofs = []string{"env", "programs", "memory"}

// Proof is one proof's result.
type Proof struct {
	Status   string `json:"status"` // pass, fail, missing, not exposed, not comparable
	Evidence string `json:"evidence"`
	Source   string `json:"source"` // tool or operator
}

// Record is one line of the record file.
type Record struct {
	Format        string           `json:"format"`
	Profile       string           `json:"profile"`
	Twin          string           `json:"twin"`
	At            string           `json:"at"`
	Revision      int64            `json:"revision"`
	ProfileSHA256 string           `json:"profile_sha256"`
	TwinSHA256    string           `json:"twin_sha256"`
	Proofs        map[string]Proof `json:"proofs"`
	Pass          bool             `json:"pass"`
	// Class is P's proof class on these bodies (class.go). LoadProof says
	// which load proofs the line passes on: "own", or "class": those of
	// Carrier's line recorded at CarrierAt on the same class ("" when the
	// line does not pass).
	Class     *ProofClass `json:"class,omitempty"`
	LoadProof string      `json:"load_proof,omitempty"`
	Carrier   string      `json:"carrier,omitempty"`
	CarrierAt string      `json:"carrier_at,omitempty"`
	// ModelFiles are the model files the compared node captures saw mapped
	// (both sides): the evidence of which file the class's model name named
	// when its load proofs were made.
	ModelFiles []ModelFile `json:"model_files,omitempty"`
}

// ModelFile is one model file a captured role mapped.
type ModelFile struct {
	Node string `json:"node"`
	Path string `json:"path"`
	Size int64  `json:"size"` // -1: not read
}

const recordFormat = "twin-record/1"

// RecordIn is what record reads besides the configuration.
type RecordIn struct {
	Profile          string
	PlanFile         string
	CompareFile      string
	AskA, AskB       string
	PromptFile       string // the agreed prompt both asks must have sent
	PeaksA, PeaksB   []float64
	NeedMiB          float64
	OperatorEvidence map[string]Proof
	// Prior is the newest line per profile of the record file the line is
	// appended to: where a class member finds its carrier.
	Prior map[string]Record
}

// MakeRecord builds a profile's record line from the tool's outputs. Every
// output must carry the bodies of P and its twin as they are now (MF1):
// a measurement of an earlier body is refused, so a swap never puts the
// twin of an old P in place of an edited one.
func MakeRecord(ctx context.Context, c *Client, in RecordIn, now time.Time) (*Record, error) {
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
	p, ok := ex.Profiles[in.Profile]
	t, tok := ex.Profiles[in.Profile+TwinSuffix]
	if !ok || !tok {
		return nil, fmt.Errorf("refused: %s and %s%s must both exist to be recorded", in.Profile, in.Profile, TwinSuffix)
	}
	ph, th := bodyHash(p), bodyHash(t)
	r := &Record{Format: recordFormat, Profile: in.Profile, Twin: in.Profile + TwinSuffix, At: now.UTC().Format(time.RFC3339),
		Revision: ex.Revision, ProfileSHA256: ph, TwinSHA256: th, Proofs: map[string]Proof{}}
	for _, n := range proofNames {
		r.Proofs[n] = Proof{Status: "missing", Source: "tool"}
	}
	measured := map[string]bool{}
	tool := func(name, status, ev string) {
		r.Proofs[name] = Proof{Status: status, Evidence: ev, Source: "tool"}
		measured[name] = status != "not exposed" && status != "not measured"
	}

	if in.PlanFile != "" {
		var po PlanOut
		if err := readJSON(in.PlanFile, &po); err != nil {
			return nil, err
		}
		found := false
		for _, pc := range po.Profiles {
			if pc.Profile == in.Profile {
				found = true
				if err := pc.Bodies.checkBodies("--plan "+in.PlanFile, in.Profile, ph, th); err != nil {
					return nil, err
				}
				if pc.Equal {
					tool("plan", "pass", fmt.Sprintf("%d fields equal", pc.Compared))
				} else {
					tool("plan", "fail", fmt.Sprintf("%d of %d fields differ", len(pc.Differences), pc.Compared))
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("%s has no plan comparison of %s", in.PlanFile, in.Profile)
		}
	}
	if in.CompareFile != "" {
		var co CompareOut
		if err := readJSON(in.CompareFile, &co); err != nil {
			return nil, err
		}
		fresh, caps, err := compareAgain(co, in.Profile, ph, th)
		if err != nil {
			return nil, err
		}
		r.ModelFiles = modelFilesOf(caps)
		compareProofs(fresh, tool)
	}
	if in.AskA != "" || in.AskB != "" {
		var a, b AskOut
		if err := readJSON(in.AskA, &a); err != nil {
			return nil, err
		}
		if err := readJSON(in.AskB, &b); err != nil {
			return nil, err
		}
		if a.Profile != in.Profile || b.Profile != in.Profile+TwinSuffix {
			return nil, fmt.Errorf("refused: --ask-a must be %s's record and --ask-b %s%s's (got %s and %s)", in.Profile, in.Profile, TwinSuffix, a.Profile, b.Profile)
		}
		for _, x := range []struct {
			flag, file string
			b          *BodyStamp
		}{{"--ask-a", in.AskA, a.Bodies}, {"--ask-b", in.AskB, b.Bodies}} {
			if err := x.b.checkBodies(x.flag+" "+x.file, in.Profile, ph, th); err != nil {
				return nil, err
			}
		}
		if in.PromptFile == "" {
			return nil, fmt.Errorf("refused: --ask-a and --ask-b need --prompt-file, the agreed prompt both asks must have sent")
		}
		prompt, err := fileSHA256(in.PromptFile)
		if err != nil {
			return nil, err
		}
		st, ev := tokensProof(&a, &b, prompt)
		tool("tokens", st, ev)
	}
	if len(in.PeaksA) > 0 || len(in.PeaksB) > 0 {
		st, ev := memoryProof(in.PeaksA, in.PeaksB, in.NeedMiB)
		tool("memory", st, ev)
	}
	names := make([]string, 0, len(in.OperatorEvidence))
	for n := range in.OperatorEvidence {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !slices.Contains(operatorProofs, n) {
			return nil, fmt.Errorf("refused: --proof %s: the tool measures that proof itself; only %s are stated by the operator", n, strings.Join(operatorProofs, ", "))
		}
		if measured[n] {
			return nil, fmt.Errorf("refused: --proof %s: the tool measured it (%s); a statement cannot replace a measurement", n, r.Proofs[n].Status)
		}
		r.Proofs[n] = in.OperatorEvidence[n]
	}
	class, err := classOf(p, t)
	if err != nil {
		return nil, fmt.Errorf("the proof class of %s: %w", in.Profile, err)
	}
	r.Class = &class
	r.passOn(in.Prior, ex)
	if r.LoadProof == "class" {
		eng, err := c.Engines(ctx, "llama")
		if err != nil {
			return nil, err
		}
		if err := classUsable(class, eng); err != nil {
			return nil, fmt.Errorf("refused: %s cannot pass on a class proof: %v", in.Profile, err)
		}
		if err := remadeUnchanged(ctx, c, ex, in.Profile); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// passOn decides whether r passes, and on which load proofs: its own when
// all five pass; else, when none of them was given at all (a measured
// failure is never replaced), those of the class's carrier in prior. The
// plan comparison is always the profile's own.
func (r *Record) passOn(prior map[string]Record, ex *Export) {
	own, none := true, true
	for _, n := range loadProofs {
		own = own && r.Proofs[n].Status == "pass"
		none = none && r.Proofs[n].Status == "missing"
	}
	if r.Proofs["plan"].Status != "pass" {
		return
	}
	switch c, ok := carrierOf(prior, r.Class.Key, r.Profile, ex); {
	case own:
		r.Pass, r.LoadProof = true, "own"
	case none && ok:
		r.Pass, r.LoadProof, r.Carrier, r.CarrierAt = true, "class", c.Profile, c.At
	}
}

// loadProofSays is how a line names the load proofs it passes on.
func (r *Record) loadProofSays() string {
	switch {
	case r.LoadProof == "own":
		return "own"
	case r.LoadProof == "class":
		return fmt.Sprintf("class %s, carried by %s (record %s)", short(r.Class.Key), r.Carrier, r.CarrierAt)
	case r.Class != nil:
		return fmt.Sprintf("none: no own load proofs, and class %s has no passing load proof of another profile in the record", short(r.Class.Key))
	}
	return "none"
}

// compareOfTwin refuses a compare answer that is not of P's capture (A)
// and its twin's (B), both held against the loaded instance, from two
// different files that are still as compare read them.
func compareOfTwin(co CompareOut, p string) error {
	switch {
	case co.A.Profile != p || co.B.Profile != p+TwinSuffix:
		return fmt.Errorf("refused: --compare compared %q with %q; it must compare %s's capture (--a) with %s%s's (--b)", co.A.Profile, co.B.Profile, p, p, TwinSuffix)
	case co.A.SHA256 == "" || co.B.SHA256 == "":
		return fmt.Errorf("refused: --compare names no capture files and hashes (made by an older twin compare?): compare again")
	case co.A.SHA256 == co.B.SHA256:
		return fmt.Errorf("refused: --compare compared a capture file with itself (sha256 %s)", short(co.A.SHA256))
	case !co.A.Checked || !co.B.Checked:
		return fmt.Errorf("refused: a capture of the comparison was not checked against its loaded instance (A %v, B %v): read node files in while the profile is loaded", co.A.Checked, co.B.Checked)
	}
	for _, s := range []CompareSide{co.A, co.B} {
		h, err := fileSHA256(s.File)
		if err != nil {
			return fmt.Errorf("refused: the capture %s compared: %v", s.File, err)
		}
		if h != s.SHA256 {
			return fmt.Errorf("refused: the capture %s changed after the compare (sha256 %s, compared %s)", s.File, short(h), short(s.SHA256))
		}
	}
	return nil
}

// compareAgain takes a compare answer only as the names of the two
// capture files: it compares the captures itself and uses that result,
// never the answer's own verdict fields, which nothing authenticates
// (release review SF3). The answer must be of P's capture and its twin's
// (compareOfTwin), the files unchanged since, both captures made on the
// bodies of P and its twin as they are now, and the answer's result the
// one the captures give.
func compareAgain(co CompareOut, p, ph, th string) (CompareOut, [2]*Capture, error) {
	var caps [2]*Capture
	if err := compareOfTwin(co, p); err != nil {
		return CompareOut{}, caps, err
	}
	for i, s := range []CompareSide{co.A, co.B} {
		c, err := readCapture(s.File)
		if err != nil {
			return CompareOut{}, caps, fmt.Errorf("refused: the capture %s compared: %v", s.File, err)
		}
		if err := c.Bodies.checkBodies("the capture "+s.File, p, ph, th); err != nil {
			return CompareOut{}, caps, err
		}
		caps[i] = c
	}
	fresh := compareCaptures(caps[0], caps[1])
	fresh.A.File, fresh.A.SHA256, fresh.B.File, fresh.B.SHA256 = co.A.File, co.A.SHA256, co.B.File, co.B.SHA256
	if err := compareOfTwin(fresh, p); err != nil {
		return CompareOut{}, caps, err
	}
	if fresh.Result != co.Result || fresh.Argv != co.Argv || fresh.Env != co.Env || fresh.Programs != co.Programs || fresh.Program != co.Program {
		return CompareOut{}, caps, fmt.Errorf("refused: --compare says %s (argv %s, env %s, programs %s), the captures it names compare %s (argv %s, env %s, programs %s): compare again",
			co.Result, co.Argv, co.Env, co.Programs, fresh.Result, fresh.Argv, fresh.Env, fresh.Programs)
	}
	return fresh, caps, nil
}

// modelFilesOf is every model file the captures' roles mapped, per node,
// once, in order.
func modelFilesOf(caps [2]*Capture) []ModelFile {
	var out []ModelFile
	for _, c := range caps {
		for _, r := range c.Roles {
			for _, f := range r.Files {
				m := ModelFile{Node: r.Node, Path: f.Path, Size: f.Size}
				if !slices.Contains(out, m) {
					out = append(out, m)
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b ModelFile) int { return strings.Compare(a.Node+"\x00"+a.Path, b.Node+"\x00"+b.Path) })
	return out
}

// compareProofs turns a compare answer into the argv, env and programs
// proofs. Only an answer without differences can pass any of them: missing
// or extra roles, a node or role mismatch, another program or another
// capture source fail all three, since the parts compare did measure may
// then belong to other processes.
func compareProofs(co CompareOut, tool func(name, status, ev string)) {
	if co.Result != "equal" && co.Result != "incomplete" {
		ev := strings.Join(co.Differences, "; ")
		if co.Result != "differ" {
			ev = fmt.Sprintf("compare's result is %q, not equal or incomplete", co.Result)
		}
		for _, n := range []string{"argv", "env", "programs"} {
			tool(n, "fail", ev)
		}
		return
	}
	switch {
	case co.Argv != "equal" || co.Program != "equal":
		tool("argv", "fail", strings.Join(co.Differences, "; "))
	case slices.Contains(co.NotExposed, gapWorkers):
		tool("argv", "not exposed", "the host's argv is equal; "+gapWorkers+": capture the nodes")
	default:
		tool("argv", "pass", fmt.Sprintf("byte-identical apart from %d allowed difference(s)", len(co.Allowed)))
	}
	switch co.Env {
	case "equal":
		tool("env", "pass", "every role's environment equal in the node captures")
	case "not exposed":
		tool("env", "not exposed", gapEnv)
	default:
		tool("env", "fail", "the environments differ")
	}
	switch co.Programs {
	case "equal":
		tool("programs", "pass", "every role's program and library sha256 equal in the node captures")
	case "not measured":
		tool("programs", "not measured", "no node capture hashed every program and library")
	default:
		tool("programs", "fail", "a program or library sha256 differs")
	}
}

// memoryProof: the twin's peak (B) against Go's (A): the medians within
// max(2 %, twice A's spread), and no B peak above the stated need.
func memoryProof(a, b []float64, need float64) (string, string) {
	if len(a) == 0 || len(b) == 0 || need <= 0 {
		return "fail", "give --peaks-a, --peaks-b and --need"
	}
	ma, mb := median(a), median(b)
	spread := slices.Max(a) - slices.Min(a)
	band := math.Max(0.02*ma, 2*spread)
	ev := fmt.Sprintf("median %.0f vs %.0f MiB (band %.0f), highest %.0f, need %.0f", ma, mb, band, slices.Max(b), need)
	switch {
	case math.Abs(mb-ma) > band:
		return "fail", ev + ": outside the band"
	case slices.Max(b) > need:
		return "fail", ev + ": above the stated need"
	}
	return "pass", ev
}

func median(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// parseProof reads --proof name=status:evidence.
func parseProof(s string) (string, Proof, error) {
	name, rest, ok := strings.Cut(s, "=")
	status, ev, _ := strings.Cut(rest, ":")
	if !ok || (status != "pass" && status != "fail") || strings.TrimSpace(ev) == "" {
		return "", Proof{}, fmt.Errorf("--proof %q: want name=pass:<evidence> or name=fail:<evidence>", s)
	}
	return name, Proof{Status: status, Evidence: strings.TrimSpace(ev), Source: "operator"}, nil
}

// appendRecord adds one line to the record file.
func appendRecord(file string, r *Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// latestRecords is the newest line per profile of a record file.
func latestRecords(file string) (map[string]Record, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]Record{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for line := 1; sc.Scan(); line++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var r Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil || r.Format != recordFormat {
			return nil, fmt.Errorf("%s:%d: not a record line", file, line)
		}
		out[r.Profile] = r
	}
	return out, sc.Err()
}

func readJSON(file string, v any) error {
	if file == "" {
		return fmt.Errorf("a file is required")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %v", file, err)
	}
	return nil
}
