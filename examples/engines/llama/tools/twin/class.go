package main

import (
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
// Everything in the two bodies is part of the class except what may differ
// within one:
//   - ctx;
//   - the figures make copies from each member's own Go plan (classFigure);
//     the device needs among them are what plan parity compares;
//   - the fields of the name (nameFields, stage), and P's needs_mib, which
//     a twin does not carry;
//   - in the extra args, thinking on or off and the sampling-free flags
//     (classFreeFlag): each with exactly the one value of the allowed form.
//
// The rest of the extra args must be equal, in order. So the model file,
// the build (its pin, figures_build and the platform digests), the nodes
// in order, the host word and tensor_split, the script with its CL table,
// the other options and ttl, stall_timeout and the timeouts all are the
// class. A load proof made on one class never stands for another: a new
// build, other programs under the build's name, or other machines are
// another class, and its members need a new carrier.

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

// classFreeFlag: the extra args that may differ within a class, each with
// the form of its one value. Thinking: on or off only. Sampling-free: how
// many MoE layers stay on the CPU and the device of the context
// checkpoints, which ctx moves; they change no token, and the device need
// they lead to is the member's own figure, compared by plan parity.
var classFreeFlag = map[string]func(string) bool{
	"--chat-template-kwargs":   thinkingOnly,
	"--reasoning-budget":       func(v string) bool { return v == "0" || v == "-1" },
	"-ncmoe":                   wholeNumber,
	"--n-cpu-moe":              wholeNumber,
	"--ctx-checkpoints-device": wholeNumber,
}

func wholeNumber(v string) bool {
	n, err := strconv.ParseUint(v, 10, 32)
	return err == nil && strconv.FormatUint(n, 10) == v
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
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if flag, v, eq := strings.Cut(a, "="); eq && strings.HasPrefix(flag, "-") {
			if ok := classFreeFlag[flag]; ok != nil && ok(v) {
				continue
			}
		} else if ok := classFreeFlag[a]; ok != nil && i+1 < len(args) && ok(args[i+1]) {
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
		if k == "ctx" || classFigure.MatchString(k) || strings.HasPrefix(k, "extra_arg_") {
			delete(opts, k)
		}
	}
	whole := map[string]any{"twin": t, "extra_args": args,
		"p": map[string]any{"model": p["model"], "force_nodes": p["force_nodes"], "host": p["host"], "tensor_split": p["tensor_split"]}}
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
// the same class. Of several, the earliest.
func carrierOf(prior map[string]Record, key, profile string) (Record, bool) {
	var best Record
	found := false
	for _, r := range prior {
		if r.Profile == profile || !carries(r, key) {
			continue
		}
		if !found || r.At < best.At || (r.At == best.At && r.Profile < best.Profile) {
			best, found = r, true
		}
	}
	return best, found
}

// carries: r is a passing line on its own load proofs, made on class key.
func carries(r Record, key string) bool {
	return r.Pass && r.LoadProof == "own" && r.Class != nil && r.Class.Key == key
}
