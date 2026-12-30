package main

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
)

// The launch of a one-node twin against Go's, without a load. The twin's
// side is what the scheduler planned: the plan of a script profile carries
// each role's arguments and environment. Go's plan does not carry the
// command line of a kind: llama profile, so the tool renders it from the
// profile and the settings now: llama.HostLaunchArgs, the function the
// scheduler builds a host launch with, behind the fixed arguments the agent
// puts first (internal/agent/launch, manager.go). TestGoLaunchIsTheAgents
// holds the rendering to the scheduler's own host spec launched through the
// real agent launch manager. It is the Go code of this tool's commit.
//
// Each profile is compared with its OWN Go launch, so nothing may differ:
// a profile's context size and thinking switch are on both sides.

// goEnvFileLoad is the environment variable of a host launch the scheduler
// decides. The agent adds its own to both kinds of launch alike.
const goEnvFileLoad = "LLAMA_RPC_FILE_LOAD"

// goLaunch is Go's host launch of the one-node kind: llama profile p with
// ctx per slot under settings, in a script plan's placeholders.
func goLaunch(p map[string]any, ctx int64, settings map[string]any) ([]string, map[string]string, error) {
	var bad error
	whole := func(key string) int {
		n, ok := num(settings[key])
		if !ok && bad == nil {
			bad = fmt.Errorf("the setting %s is not a whole number (%v)", key, settings[key])
		}
		return int(n)
	}
	yes := func(key string) bool {
		b, ok := settings[key].(bool)
		if !ok && bad == nil {
			bad = fmt.Errorf("the setting %s is not true or false (%v)", key, settings[key])
		}
		return b
	}
	o := engine.HostOptions{NoMmap: yes("host_no_mmap"), CacheRAMMiB: whole("node_host_cache_ram_mib"), CtxCheckpoints: whole("ctx_checkpoints"),
		Checkpoints: engine.CheckpointOptions{NearMinStep: whole("checkpoint_near_min_step"), Device: whole("ctx_checkpoints_device")}}
	fileLoad := "0"
	if yes("worker_model_dir") {
		fileLoad = "required"
	}
	if bad != nil {
		return nil, nil, bad
	}
	parallel, _ := num(p["parallel"])
	parallel = max(parallel, 1)
	flash, _ := p["flash_attn"].(bool)
	cp := core.Profile{Model: str(p["model"]), Ctx: int(ctx), Parallel: int(parallel), KVQuant: str(p["kv_quant"]), FlashAttn: flash}
	for _, a := range list(p["extra_args"]) {
		cp.ExtraArgs = append(cp.ExtraArgs, str(a))
	}
	args := []string{"--host", "{bind}", "--port", "{port}", "-m", "{file:" + cp.Model + "}",
		"-c", strconv.FormatInt(ctx*parallel, 10), "--parallel", strconv.FormatInt(parallel, 10), "--api-key-file", "{keyfile}"}
	return append(args, llama.HostLaunchArgs(cp, o)...), map[string]string{goEnvFileLoad: fileLoad}, nil
}

// launchDiffs compares the launch in the twin's plan tp with Go's of p.
func launchDiffs(p, gp, tp, settings map[string]any) []PlanDiff {
	roles := list(obj(tp["script"])["roles"])
	if fn := len(list(p["force_nodes"])); len(roles) != 1 || fn > 1 || (fn == 0 && len(list(obj(gp["memory"])["nodes"])) != 1) {
		return []PlanDiff{{"launch (compared without a load for a one-node twin only, or a group twin: prove this one with twin record)", len(list(p["force_nodes"])), len(roles)}}
	}
	ctx, ok := num(gp["ctx"]) // what Go launches with
	if !ok {
		ctx, _ = num(p["ctx"])
	}
	args, env, err := goLaunch(p, ctx, settings)
	if err != nil {
		return []PlanDiff{{"launch (Go's)", err.Error(), "not compared"}}
	}
	return roleDiffs("launch ", agentproto.ProgramLlamaServer, args, env, obj(roles[0]))
}

// roleDiffs compares a role of a script plan with the program, arguments
// and environment Go launches; what starts each difference's name.
func roleDiffs(what, program string, args []string, env map[string]string, role map[string]any) []PlanDiff {
	var out []PlanDiff
	if t := str(role["program"]); program != t {
		out = append(out, PlanDiff{what + "program", program, t})
	}
	var targs []string
	for _, a := range list(role["args"]) {
		targs = append(targs, str(a))
	}
	if !slices.Equal(args, targs) {
		// the values shown are redacted as a capture's are; the comparison
		// is of the real ones
		ga, ta := redactArgv(args), redactArgv(targs)
		for i := 0; i < max(len(args), len(targs)); i++ {
			if at(args, i) != at(targs, i) || (i < len(args)) != (i < len(targs)) {
				out = append(out, PlanDiff{fmt.Sprintf("%sargv[%d]", what, i+1), at(ga, i), at(ta, i)})
			}
		}
	}
	tenv := map[string]string{}
	for k, v := range obj(role["env"]) {
		tenv[k] = str(v)
	}
	for _, k := range unionKeys(env, tenv) {
		g, gok := env[k]
		t, tok := tenv[k]
		if g != t || gok != tok {
			if secretFlag("-" + k) {
				g, t = redacted, redacted
			}
			out = append(out, PlanDiff{what + "env " + k, g, t})
		}
	}
	return out
}
