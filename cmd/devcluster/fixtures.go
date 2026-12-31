package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The cluster the harness pretends to be: three PS5s, an excluded laptop and
// the local host machine GPU, with about a dozen profiles. Everything scripted (status,
// history, benchmark results) refers to these.

type nodeDef struct {
	ID       string
	Host     string
	IP       string
	Local    bool
	Priority int
	TotalMiB int
	Headroom int
}

func (n nodeDef) Addr() string {
	if n.Local {
		return ""
	}
	return n.IP + ":50052"
}

func (n nodeDef) Budget() int { return n.TotalMiB - n.Headroom }

const ps5TotalMiB = 13722 // 13.4 GiB usable RAM per PS5 as the fleet reports it

var (
	consoleA = nodeDef{ID: "02:00:00:00:01:01", Host: "console-1", IP: "192.0.2.21", Priority: 1, TotalMiB: ps5TotalMiB, Headroom: 1024}
	consoleB = nodeDef{ID: "02:00:00:00:01:02", Host: "console-2", IP: "192.0.2.22", Priority: 1, TotalMiB: ps5TotalMiB, Headroom: 1024}
	consoleC = nodeDef{ID: "02:00:00:00:01:03", Host: "console-3", IP: "192.0.2.23", Priority: 1, TotalMiB: ps5TotalMiB, Headroom: 1024}
	laptop   = nodeDef{ID: "02:00:00:00:00:12", Host: "laptop-2", IP: "192.0.2.3", Priority: 2, TotalMiB: 8192, Headroom: 256}
	hostNode = nodeDef{ID: "host-1", Host: "host-1", Local: true, Priority: 3, TotalMiB: 8151, Headroom: 450}
)

// allNodes is the order of view.nodes in the scripted status.
var allNodes = []nodeDef{consoleA, consoleB, consoleC, laptop, hostNode}

func nodeByHost(h string) (nodeDef, bool) {
	for _, n := range allNodes {
		if n.Host == h || n.ID == h {
			return n, true
		}
	}
	return nodeDef{}, false
}

type profileDef struct {
	ID          string
	Model       string
	Ctx         int
	Parallel    int
	NeedsMiB    int
	Aliases     []string
	ForceNodes  []string
	TensorSplit []int
	Generated   *bool
}

const (
	fileGemma    = "gemma-4-12b-it-Q4_K_M.gguf"
	fileQwen4    = "Qwen_Qwen3.5-4B-Q4_K_M.gguf"
	fileDevstral = "Devstral-Small-2-24B-Instruct-2512-Q3_K_M.gguf"
	fileQwen27   = "Qwen_Qwen3.8-27B-Q4_K_M.gguf"
	fileKimi     = "Kimi-Dev-72B-IQ2_S.gguf"
	fileLlama70  = "Llama-3.3-70B-Instruct-Q2_K.gguf"
)

// modelBytes is the size each model file pretends to have (for load bytes).
var modelBytes = map[string]int64{
	fileGemma: 7_300_000_000, fileQwen4: 2_740_000_000, fileDevstral: 11_470_000_000,
	fileQwen27: 16_480_000_000, fileKimi: 25_520_000_000, fileLlama70: 26_380_000_000,
}

var profiles = []profileDef{
	{ID: "gemma-4-12b", Model: fileGemma, Ctx: 8192, NeedsMiB: 7900, Aliases: []string{"gemma-4-12b-1pool-8k", "gemma-4-12b-2pool-8k"}},
	{ID: "gemma-4-12b:48k", Model: fileGemma, Ctx: 49152, NeedsMiB: 8250, Aliases: []string{"gemma-4-12b-2pool-48k"}},
	{ID: "qwen3.5-4b", Model: fileQwen4, Ctx: 16384, Parallel: 4, NeedsMiB: 3400},
	{ID: "devstral-24b", Model: fileDevstral, Ctx: 8192, NeedsMiB: 12100, Aliases: []string{"devstral-24b-q3"}},
	{ID: "qwen3.8-27b", Model: fileQwen27, Ctx: 16384, Parallel: 2, NeedsMiB: 19600, Aliases: []string{"qwen-27b"}},
	{ID: "kimi-dev-72b-iq2s", Model: fileKimi, Ctx: 8192, NeedsMiB: 26800, Aliases: []string{"kimi-dev-72b"}},
	{ID: "llama33-70b-q2", Model: fileLlama70, Ctx: 131072, NeedsMiB: 47800},
	{ID: "bench-gemma-12b-1w", Model: fileGemma, Ctx: 8192, NeedsMiB: 7900, ForceNodes: []string{consoleA.Host}},
	{ID: "bench-gemma-12b-2w", Model: fileGemma, Ctx: 8192, NeedsMiB: 7900, ForceNodes: []string{consoleA.Host, consoleB.Host}, TensorSplit: []int{50, 50}},
	{ID: "bench-gemma-12b-3w", Model: fileGemma, Ctx: 8192, NeedsMiB: 7900, ForceNodes: []string{consoleA.Host, consoleB.Host, consoleC.Host}, TensorSplit: []int{34, 33, 33}},
	{ID: "bench-devstral-24b", Model: fileDevstral, Ctx: 8192, NeedsMiB: 12100},
	{ID: "bench-kimi-72b-3w", Model: fileKimi, Ctx: 8192, NeedsMiB: 26800, ForceNodes: []string{consoleA.Host, consoleB.Host, consoleC.Host}, TensorSplit: []int{34, 33, 33}},
}

// liveProfiles, when set, lists the profiles of the configuration in force
// (the real configuration service); the scripted status, plans and profile
// list use it, so a profile created in the UI appears and a deleted one goes.
var liveProfiles func() []profileDef

// currentProfiles is the profile list in force: the real configuration's,
// else the fixtures above.
func currentProfiles() []profileDef {
	if liveProfiles != nil {
		if ps := liveProfiles(); ps != nil {
			return ps
		}
	}
	return profiles
}

// profileDefs converts the real configuration's profiles.
func (c *cluster) profileDefs() []profileDef {
	cfg := c.svc.Config()
	if cfg == nil || !cfg.Configured {
		return []profileDef{}
	}
	out := []profileDef{}
	for name, p := range cfg.Profiles {
		d := scriptDef(p.Script)
		d.ID, d.Aliases, d.Generated = name, p.Aliases, p.Generated
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func profileByID(id string) (profileDef, bool) {
	for _, p := range currentProfiles() {
		if p.ID == id {
			return p, true
		}
		for _, a := range p.Aliases {
			if a == id {
				return p, true
			}
		}
	}
	return profileDef{}, false
}

func modelFileOf(profile string) string {
	if p, ok := profileByID(profile); ok {
		return p.Model
	}
	return ""
}

// scriptOf is the placement script of a fixture: its facts as constants, a
// serving role on the first node and a helper on each other one. Nothing runs
// it (the status and the plans are scripted); scriptDef reads the constants
// back, also from a script edited in the UI.
func scriptOf(p profileDef) string {
	hosts := p.ForceNodes
	if len(hosts) == 0 {
		hosts = []string{consoleA.Host}
	}
	split := make([]string, len(p.TensorSplit))
	for i, v := range p.TensorSplit {
		split[i] = strconv.Itoa(v)
	}
	return fmt.Sprintf(`MODEL = %q
CTX = %d
SLOTS = %d
NEEDS_MIB = %d
NODES = %s
SPLIT = [%s]
PINNED = %s

def plan(req, fleet):
    e = engine("demo")
    share = NEEDS_MIB // len(NODES)
    roles = [role(NODES[0], e, program = "server", args = ["--port", PORT, "--model", MODEL, "--ctx-size", str(CTX * SLOTS)],
                  needs = mem(device_mib = share), name = "host", serves = True)]
    for i, n in enumerate(NODES[1:]):
        roles.append(role(n, e, program = "worker", args = ["--port", PORT], needs = mem(device_mib = share), name = "w%%d" %% (i + 1)))
    return plan(roles, api = "chat")
`, p.Model, p.Ctx, max(p.Parallel, 1), p.NeedsMiB, quoted(hosts), strings.Join(split, ", "), map[bool]string{true: "True", false: "False"}[len(p.ForceNodes) > 0])
}

var (
	scriptConst  = regexp.MustCompile(`(?m)^([A-Z_]+) = (.*)$`)
	scriptString = regexp.MustCompile(`"([^"]*)"`)
	scriptNumber = regexp.MustCompile(`\d+`)
)

// scriptDef is the fixture a script of scriptOf's shape stands for.
func scriptDef(script string) profileDef {
	c := map[string]string{}
	for _, m := range scriptConst.FindAllStringSubmatch(script, -1) {
		c[m[1]] = m[2]
	}
	num := func(k string) int { n, _ := strconv.Atoi(c[k]); return n }
	d := profileDef{Model: strings.Trim(c["MODEL"], `"`), Ctx: num("CTX"), Parallel: num("SLOTS"), NeedsMiB: num("NEEDS_MIB")}
	if c["PINNED"] == "True" {
		for _, m := range scriptString.FindAllStringSubmatch(c["NODES"], -1) {
			d.ForceNodes = append(d.ForceNodes, m[1])
		}
	}
	for _, v := range scriptNumber.FindAllString(c["SPLIT"], -1) {
		n, _ := strconv.Atoi(v)
		d.TensorSplit = append(d.TensorSplit, n)
	}
	return d
}

// quoted is a list of strings as YAML and as a script write it.
func quoted(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// profilesYAML is the profiles: block of the generated config.
func profilesYAML() string {
	var b strings.Builder
	ps := append([]profileDef(nil), profiles...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].ID < ps[j].ID })
	for _, p := range ps {
		fmt.Fprintf(&b, "  %q:\n    kind: script\n    script: |\n", p.ID)
		for line := range strings.Lines(scriptOf(p)) {
			b.WriteString("      " + line)
		}
		if len(p.Aliases) > 0 {
			fmt.Fprintf(&b, "    aliases: %s\n", quoted(p.Aliases))
		}
	}
	return b.String()
}
