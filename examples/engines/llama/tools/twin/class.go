package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// A proof class is the profiles of one model on the same machines that the
// same script runs on the same build. One profile of a class, the carrier,
// carries the load proofs (argv, env, programs, tokens, memory: a load, an
// answer, an unload); the others need their own plan comparison only (plan
// parity) before they may swap. The tool computes the class from the
// bodies of P and its twin, never from a flag.
//
// Everything in the two bodies is part of the class except:
//   - the settings of classMayDiffer: context size, and thinking on or off
//     (the owner's waiver, nothing more);
//   - the figures make copies from each member's own Go plan (classFigure),
//     which follow from those settings; the device needs among them are
//     what plan parity compares;
//   - the fields of the name (nameFields, stage), and P's needs_mib, which
//     a twin does not carry.
//
// So the model file, the build (its pin, figures_build and the platform
// digests), the nodes in order, the host word and tensor_split, the script
// with its CL table, every other option, ttl, stall_timeout and the
// timeouts, and every other extra arg in order (-ncmoe and
// --ctx-checkpoints-device among them: what is placed where, which a load
// can fail on) all are the class. A load proof made on one class never
// stands for another: a new build, other programs under the build's name,
// or other machines are another class, and its members need a new carrier.
//
// The model file is the class's by its name, as the scheduler resolves it
// on the class's nodes, not by its content: no route gives a model file's
// sha256. The carrier's line keeps the model files its node captures saw
// mapped (path and size) as evidence.

// classKeyVersion is the format of the hashed class object: 2 since P's
// whole body (less what may differ) is in it. A line of another version
// never carries.
var classKeyVersion = 2

// ProofClass is a profile's class: its key and the parts of it a reader
// checks.
type ProofClass struct {
	Key            string   `json:"key"` // sha256 of everything in the class
	Model          string   `json:"model"`
	Build          string   `json:"build"`
	FiguresDigests string   `json:"figures_digests"`
	Nodes          []string `json:"nodes"` // the twin's nodes, host first
	Shape          string   `json:"shape"` // single, or split <w1>:<w2>:...
}

// classFigure: the twin options make copies from the member's own Go plan.
var classFigure = regexp.MustCompile(`^(device_mib|buffers_mib|buffers_device_mib)(_[1-9][0-9]*)?$|^ckpt_cell_mib$`)

// classMayDiffer is what two profiles of one class may differ in: each
// entry's options, and its extra-arg flags, each with exactly one value of
// the form given. Widening the class is one entry here, and needs the
// release lead's decision.
var classMayDiffer = []struct {
	What    string
	Options []string
	Flags   map[string]func(string) bool
}{
	{What: "context size", Options: []string{"ctx"}},
	{What: "thinking on or off", Flags: map[string]func(string) bool{
		"--chat-template-kwargs": thinkingOnly,
		"--reasoning-budget":     func(v string) bool { return v == "0" || v == "-1" },
	}},
}

// mayDifferFlag is the value check of an extra-arg flag of classMayDiffer
// (nil: the flag is part of the class).
func mayDifferFlag(flag string) func(string) bool {
	for _, d := range classMayDiffer {
		if ok := d.Flags[flag]; ok != nil {
			return ok
		}
	}
	return nil
}

// mayDifferOption: an option of classMayDiffer.
func mayDifferOption(k string) bool {
	for _, d := range classMayDiffer {
		for _, o := range d.Options {
			if o == k {
				return true
			}
		}
	}
	return false
}

// thinkingOnly: a JSON object with enable_thinking (true or false) and no
// other key.
func thinkingOnly(v string) bool {
	var m map[string]any
	if err := json.Unmarshal([]byte(v), &m); err != nil || len(m) != 1 {
		return false
	}
	_, ok := m["enable_thinking"].(bool)
	return ok
}

// classArgs is a twin's extra args less the ones that may differ.
func classArgs(opts map[string]any) []string {
	var args []string
	for i := 1; ; i++ {
		v, ok := opts[fmt.Sprintf("extra_arg_%d", i)]
		if !ok {
			break
		}
		args = append(args, str(v))
	}
	return lessMayDiffer(args)
}

// lessMayDiffer is args less the flags (and their one value) that may
// differ. It does not know which flags take a value: a token equal to an
// exempt flag's name that is really another flag's value (-a
// --reasoning-budget 0) is dropped with the token after it. llama refuses
// such a command line, so the class never hides a launch that runs.
func lessMayDiffer(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if flag, v, eq := strings.Cut(a, "="); eq && strings.HasPrefix(flag, "-") {
			if ok := mayDifferFlag(flag); ok != nil && ok(v) {
				continue
			}
		} else if ok := mayDifferFlag(a); ok != nil && i+1 < len(args) && ok(args[i+1]) {
			i++
			continue
		}
		out = append(out, a)
	}
	return out
}

// classOf is the class of P (the kind: llama body, or P--llama once
// swapped) and its twin.
func classOf(p, twin map[string]any) (ProofClass, error) {
	if kindOf(twin) != "script" {
		return ProofClass{}, fmt.Errorf("the twin is kind %s, not script", kindOf(twin))
	}
	t := canon(twin).(map[string]any)
	for _, f := range append([]string{"stage"}, nameFields...) {
		delete(t, f)
	}
	opts := obj(t["options"])
	pc := ProofClass{Model: str(opts["model"]), Build: str(obj(t["engines"])["llama"]), FiguresDigests: str(opts["figures_digests"]), Shape: "single"}
	if n := str(opts["node"]); n != "" {
		pc.Nodes = []string{n}
	}
	weights, _ := twinWeights(opts)
	for i := range weights {
		pc.Nodes = append(pc.Nodes, str(opts[fmt.Sprintf("node_%d", i+1)]))
	}
	if len(weights) > 0 {
		var w []string
		for _, x := range weights {
			w = append(w, strconv.FormatInt(x, 10))
		}
		pc.Shape = "split " + strings.Join(w, ":")
	}
	args := classArgs(opts)
	for k := range opts {
		if mayDifferOption(k) || classFigure.MatchString(k) || strings.HasPrefix(k, "extra_arg_") {
			delete(opts, k)
		}
	}
	// P's body, less what may differ (ctx, the thinking args), the name
	// fields, stage and needs_mib (review M1: every other field of P is the
	// class's, so a P edited after make never keeps its twin in a class)
	pb := canon(p).(map[string]any)
	for _, f := range append([]string{"stage", "needs_mib"}, nameFields...) {
		delete(pb, f)
	}
	for k := range pb {
		if mayDifferOption(k) {
			delete(pb, k)
		}
	}
	var pargs []string
	for _, a := range list(pb["extra_args"]) {
		pargs = append(pargs, str(a))
	}
	delete(pb, "extra_args")
	// v: the key's format, so a key of an older classOf never equals one of
	// this (review S4)
	whole := map[string]any{"v": classKeyVersion, "twin": t, "extra_args": args, "p": pb, "p_extra_args": lessMayDiffer(pargs)}
	b, err := json.Marshal(canon(whole))
	if err != nil {
		return ProofClass{}, err
	}
	s := sha256.Sum256(b)
	pc.Key = hex.EncodeToString(s[:])
	return pc, nil
}

// ClassGroup is one class among the profiles twin plan compared.
type ClassGroup struct {
	ProofClass
	Members []string `json:"members"`
}

// groupClasses groups the compared profiles by class, in their order.
func groupClasses(pcs []PlanCompare) []ClassGroup {
	out := []ClassGroup{}
	at := map[string]int{}
	for _, pc := range pcs {
		if pc.Class == nil {
			continue
		}
		i, ok := at[pc.Class.Key]
		if !ok {
			i, at[pc.Class.Key] = len(out), len(out)
			out = append(out, ClassGroup{ProofClass: *pc.Class})
		}
		out[i].Members = append(out[i].Members, pc.Profile)
	}
	return out
}

// loadProofs are the proofs a carrier's load gives (all but plan).
var loadProofs = proofNames[1:]

// carrierOf is the line in prior that carries class key for profile: the
// newest line of another profile, passing on its own load proofs, made on
// the same class, on the carrier's bodies as they are in ex now
// (carrierCurrent). Of several, the earliest: At is always RFC3339 in UTC
// (MakeRecord), so comparing the strings orders them in time.
func carrierOf(prior map[string]Record, key, profile string, ex *Export) (Record, bool) {
	var best Record
	found := false
	for _, r := range prior {
		if r.Profile == profile || !carries(r, key) || !carrierCurrent(ex, r) {
			continue
		}
		if !found || r.At < best.At || (r.At == best.At && r.Profile < best.Profile) {
			best, found = r, true
		}
	}
	return best, found
}

// carrierCurrent: the carrier's bodies are the ones its line r was made on
// (review S3: a carrier edited after its proof carries nothing). Before
// its swap, P's and its twin's body hashes are the line's. After it, P is
// the twin with P's name fields and P--llama the old P at stage test, so
// the line's hashes no longer apply: then the two must still be r's class
// (classOf leaves out stage and the name fields). An edit within what may
// differ (ctx, thinking) of a carrier after its own swap is not seen; its
// swap already held its bodies to its line.
func carrierCurrent(ex *Export, r Record) bool {
	p, pok := ex.Profiles[r.Profile]
	if l, ok := ex.Profiles[r.Profile+LlamaSuffix]; ok && pok && kindOf(p) == "script" {
		cl, err := classOf(l, p)
		return err == nil && r.Class != nil && cl.Key == r.Class.Key
	}
	t, tok := ex.Profiles[r.Profile+TwinSuffix]
	return pok && tok && bodyHash(p) == r.ProfileSHA256 && bodyHash(t) == r.TwinSHA256
}

// carries: r is a passing line on its own load proofs, made on class key.
func carries(r Record, key string) bool {
	return r.Pass && r.LoadProof == "own" && r.Class != nil && r.Class.Key == key
}

// remadeUnchanged refuses a class member whose twin is not exactly what
// make makes from its P now: a dry make of the member, on the twin's pin,
// ready timeout and n_layer, must say "unchanged" (review M1, the
// stricter of its two fixes, and S1). That holds the member's P and twin
// to each other in what may differ (a ctx or thinking flag edited on one
// side only), and its copied figures (device_mib, the buffers,
// ckpt_cell_mib) to its Go plan now, which neither the class key nor plan
// parity's device need comparison covers.
func remadeUnchanged(ctx context.Context, c *Client, ex *Export, name string) error {
	twin := ex.Profiles[name+TwinSuffix]
	opts := obj(twin["options"])
	in := MakeIn{Build: str(obj(twin["engines"])["llama"]), NLayer: -1}
	if t, ok := num(opts["ready_timeout_s"]); ok && str(ex.Profiles[name]["load_timeout"]) == "" {
		in.TimeoutS = t
	}
	if n, ok := num(opts["n_layer"]); ok {
		in.NLayer = n
	}
	settings, err := c.Settings(ctx)
	if err != nil {
		return err
	}
	eng, err := c.Engines(ctx, "llama")
	if err != nil {
		return err
	}
	res, err := makeOne(ctx, c, ex, settings, eng, name, in)
	switch {
	case err != nil:
		return fmt.Errorf("refused: %s cannot pass on a class proof: a dry make of it now is refused (%v)", name, err)
	case res.action != "unchanged":
		return fmt.Errorf("refused: %s cannot pass on a class proof: its twin is not what make makes from %s now (dry make: %s)", name, name, res.action)
	}
	return nil
}

// classUsable refuses a class whose build's programs cannot be checked:
// no pinned build, no programs digests recorded (a twin made by an older
// twin tool), or a build the engine store does not hold. figuresHold
// passes on an empty digest list, so without this a class proof would
// never expire on a rebuild of the build's programs (review M2).
func classUsable(class ProofClass, eng Engines) error {
	switch d, ok := eng.Builds[class.Build]; {
	case class.Build == "":
		return fmt.Errorf("the class pins no build: make the twins again")
	case strings.TrimSpace(class.FiguresDigests) == "":
		return fmt.Errorf("the class records no programs digests (twins made by an older twin tool): make the twins again")
	case !ok || len(d) == 0:
		return fmt.Errorf("the class's build %s is not in the engine store with programs (GET /api/engines)", class.Build)
	}
	return nil
}
