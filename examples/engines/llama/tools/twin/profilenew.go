package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
)

// twin profile new: the first profile of a model. It fills the template
// (../../profiles/template.json) with the flags and the script, and creates
// it at stage test with one POST /api/config/profiles. The body has no
// memory figures: its script refuses every load until twin figures --apply
// has measured and written them.

// NewProfile is what twin profile new is asked for.
type NewProfile struct {
	Name, Build, Model string
	Ctx, Parallel      int64
	KVQuant            string
	FlashAttn          bool
	Args               []string // extra llama arguments, in order
	// Host is the node that runs llama-server; HostFromGroup any node of the
	// group in its place. With Host and no Platform the whole model is there.
	Host          string
	HostFromGroup bool
	Platform      string  // of the workers' nodes
	SharedMemory  string  // "", "true" or "false"
	Workers       int64   // -1: not given
	Shares        []int64 // the host's first
	NLayer        int64   // -1: not given
	RAM           []int64 // host RAM per part, the host's first
	Apply         bool
}

// NewProfileOut is the answer.
type NewProfileOut struct {
	Profile     string         `json:"profile"`
	Body        map[string]any `json:"body"`
	Revision    int64          `json:"revision_read"`
	NewRevision int64          `json:"new_revision,omitempty"`
	Applied     bool           `json:"applied"`
	Warnings    []string       `json:"warnings,omitempty"`
	Next        []string       `json:"next"`
}

// options are the profile's options and the template and script it takes.
func (n NewProfile) options() (template, script string, opts map[string]any, err error) {
	switch {
	case n.Name == "" || n.Build == "" || n.Model == "" || n.Ctx <= 0:
		return "", "", nil, errors.New("want: twin profile new <name> --build B --model F.gguf --ctx N and --host H, or --group-platform P with --workers K and --shares a,b,...")
	case (n.Host != "") == n.HostFromGroup:
		return "", "", nil, errors.New("give --host or --host-from-group, one of the two")
	case n.Parallel < 1:
		return "", "", nil, errors.New("--parallel must be 1 or more")
	}
	opts = map[string]any{"model": n.Model, "ctx": n.Ctx}
	if n.Parallel > 1 {
		opts["parallel"] = n.Parallel
	}
	if n.KVQuant != "" {
		opts["kv_quant"] = n.KVQuant
	}
	if n.FlashAttn {
		opts["flash_attn"] = true
	}
	for i, a := range n.Args {
		opts[fmt.Sprintf("extra_arg_%d", i+1)] = a
	}
	if n.Platform == "" {
		if n.HostFromGroup || n.Workers > 0 || len(n.Shares) > 0 || n.SharedMemory != "" || n.NLayer >= 0 {
			return "", "", nil, errors.New("--host-from-group, --workers, --shares, --shared-memory and --n-layer are for a group: give --group-platform")
		}
		if len(n.RAM) > 1 {
			return "", "", nil, errors.New("--ram-mib: one figure for the one node")
		}
		opts["node"] = n.Host
		if len(n.RAM) == 1 {
			opts["ram_mib"] = n.RAM[0]
		}
		return "one_node", profiles.Single, opts, nil
	}

	least := int64(1)
	if n.HostFromGroup {
		least = 0
	}
	if n.Workers < least {
		return "", "", nil, fmt.Errorf("--workers: how many nodes of the group work for the host, %d or more", least)
	}
	parts := int(n.Workers) + 1
	if len(n.Shares) != parts {
		return "", "", nil, fmt.Errorf("--shares: %d figure(s), want %d: the host's share of the layers first, then one per worker", len(n.Shares), parts)
	}
	if len(n.RAM) != 0 && len(n.RAM) != parts {
		return "", "", nil, fmt.Errorf("--ram-mib: %d figure(s), want %d, the host's first, or none", len(n.RAM), parts)
	}
	var total int64
	for _, s := range n.Shares {
		total += s
	}
	if total <= 0 {
		return "", "", nil, errors.New("--shares add up to 0")
	}
	// the order of the devices needs the layer count unless the host has more
	// than one half (as in group.go)
	switch {
	case n.NLayer >= 0:
		opts["n_layer"] = n.NLayer
	case 2*n.Shares[0] > total:
		opts["n_layer"] = int64(0)
	default:
		return "", "", nil, fmt.Errorf("--n-layer: the host's share %d/%d is at most one half, so the order of the devices depends on the model's layer count: give it (the GGUF block_count)", n.Shares[0], total)
	}
	opts["group_platform"], opts["workers"] = n.Platform, n.Workers
	if n.HostFromGroup {
		opts["host_from_group"] = true
	} else {
		opts["host"] = n.Host
	}
	if n.SharedMemory != "" {
		opts["group_shared_memory"] = n.SharedMemory == "true"
	}
	for i := range n.Shares {
		opts[fmt.Sprintf("weight_%d", i+1)] = n.Shares[i]
		if len(n.RAM) > 0 {
			opts[fmt.Sprintf("ram_mib_%d", i+1)] = n.RAM[i]
		}
	}
	return "group", profiles.GroupSplit, opts, nil
}

// CreateNewProfile checks what can be checked without a load, and creates
// the profile, or without Apply asks for a dry run of it.
func CreateNewProfile(ctx context.Context, c *Client, n NewProfile) (*NewProfileOut, error) {
	template, script, opts, err := n.options()
	if err != nil {
		return nil, err
	}
	cfg, err := c.ConfigNow(ctx)
	if err != nil {
		return nil, err
	}
	if cfg.Profiles[n.Name] != nil {
		return nil, refuse("profile %s is there already", n.Name)
	}
	eng, err := c.Engines(ctx, "llama")
	if err != nil {
		return nil, err
	}
	programs := eng.Builds[n.Build]
	if len(programs) == 0 {
		return nil, refuse("llama build %s is not in the engine store with programs (GET /api/engines)", n.Build)
	}
	if err := sameLibrary(ctx, c, n.Build); err != nil {
		return nil, err
	}
	if _, err := c.ModelFile(ctx, n.Model); err != nil {
		return nil, err
	}
	if n.Platform != "" && programs[n.Platform] == "" {
		return nil, refuse("llama build %s has no programs for platform %s (it has %s)", n.Build, n.Platform, strings.Join(slices.Sorted(maps.Keys(programs)), ", "))
	}
	if n.Host != "" {
		if err := knownNode(ctx, c, n.Host, n.Build, programs); err != nil {
			return nil, err
		}
	}
	src, err := cltable.ForTwin(script, lib.Llama, cfg.Settings, cfg.EngineSettings)
	if err != nil {
		return nil, refuse("%v", err)
	}
	var templates map[string]map[string]any
	if err := json.Unmarshal([]byte(profiles.Template), &templates); err != nil {
		return nil, fmt.Errorf("the template: %w", err)
	}
	body := templates[template]
	body["script"], body["options"], body["engines"] = src, opts, map[string]any{"llama": n.Build}
	body["description"] = n.Model + ". Made by twin profile new."

	out := &NewProfileOut{Profile: n.Name, Body: body, Revision: cfg.Revision, Next: []string{
		"twin figures " + n.Name + " --apply",
		"twin test " + n.Name + " --file tests.jsonl --apply",
		"POST /api/config/profiles/" + n.Name + "/promote {\"comment\": \"...\"}",
	}}
	res, err := c.CreateProfile(ctx, n.Name, body, cfg.Revision, !n.Apply)
	if err != nil {
		return nil, err
	}
	out.Warnings = res.Warnings
	if n.Apply {
		out.Applied, out.NewRevision = true, res.Revision
	}
	return out, nil
}

// knownNode refuses a host that is no node, or whose platform the build has
// no programs for.
func knownNode(ctx context.Context, c *Client, host, build string, programs map[string]string) error {
	var v struct {
		Nodes []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Platform string `json:"platform"`
		} `json:"nodes"`
	}
	if err := c.Do(ctx, "GET", "/api/nodes", nil, nil, nil, &v); err != nil {
		return fmt.Errorf("the nodes: %w", err)
	}
	for _, x := range v.Nodes {
		if x.ID == host || x.Name == host {
			if programs[x.Platform] == "" {
				return refuse("llama build %s has no programs for node %s (platform %q)", build, host, x.Platform)
			}
			return nil
		}
	}
	return refuse("no node %s (GET /api/nodes)", host)
}

// CreateProfile is POST /api/config/profiles, If-Match ifMatch.
func (c *Client) CreateProfile(ctx context.Context, name string, spec map[string]any, ifMatch int64, dryRun bool) (*ImportResult, error) {
	body := map[string]any{"id": name, "comment": "twin profile new " + name}
	for k, v := range spec {
		body[k] = v
	}
	q := url.Values{}
	if dryRun {
		q.Set("dry_run", "1")
	}
	var r ImportResult
	err := c.Do(ctx, "POST", "/api/config/profiles", q, map[string]string{"If-Match": strconv.FormatInt(ifMatch, 10)}, body, &r)
	if ae, ok := err.(*APIError); ok && ae.Type() == "stale_revision" {
		return nil, staleRevision(ifMatch)
	}
	return &r, err
}

// runProfile is the command line of twin profile new.
func runProfile(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const cmd = "profile new"
	if len(args) < 2 || args[0] != "new" || strings.HasPrefix(args[1], "-") {
		return usageErr(stderr, "profile", errors.New("want: twin profile new <name> --build B --model F.gguf --ctx N ... (twin help)"))
	}
	n := NewProfile{Name: args[1]}
	var cm common
	var shares, ram string
	var extra multi
	fs := flag.NewFlagSet("twin "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cm.add(fs)
	fs.StringVar(&n.Build, "build", "", "the llama engine build the profile pins")
	fs.StringVar(&n.Model, "model", "", "the model file, as the models folder has it")
	fs.Int64Var(&n.Ctx, "ctx", 0, "context per slot, in tokens")
	fs.Int64Var(&n.Parallel, "parallel", 1, "slots")
	fs.StringVar(&n.KVQuant, "kv-quant", "", "KV cache type, e.g. q8_0")
	fs.BoolVar(&n.FlashAttn, "flash-attn", false, "flash attention on")
	fs.Var(&extra, "arg", "one extra llama argument (repeatable, kept in order): --arg=-t --arg=6")
	fs.StringVar(&n.Host, "host", "", "the node that runs llama-server; without --group-platform it takes the whole model")
	fs.BoolVar(&n.HostFromGroup, "host-from-group", false, "any node of the group hosts, in place of --host")
	fs.StringVar(&n.Platform, "group-platform", "", "split over free nodes of this platform")
	fs.StringVar(&n.SharedMemory, "shared-memory", "", "true or false: only nodes of the group whose device memory is, or is not, system memory")
	fs.Int64Var(&n.Workers, "workers", -1, "how many nodes of the group work for the host")
	fs.StringVar(&shares, "shares", "", "the parts' shares of the layers, the host's first: 5,3,3")
	fs.Int64Var(&n.NLayer, "n-layer", -1, "the model's layer count (GGUF block_count); needed when the host's share is at most one half")
	fs.StringVar(&ram, "ram-mib", "", "system memory in MiB the parts need beside the device, the host's first")
	if err := fs.Parse(args[2:]); err != nil {
		return exitUsage
	}
	var err error
	switch {
	case fs.NArg() > 0:
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case n.SharedMemory != "" && n.SharedMemory != "true" && n.SharedMemory != "false":
		err = fmt.Errorf("--shared-memory %q: want true or false", n.SharedMemory)
	default:
		if n.Shares, err = wholes("--shares", shares); err == nil {
			n.RAM, err = wholes("--ram-mib", ram)
		}
	}
	n.Args, n.Apply = extra, cm.apply
	if err == nil {
		_, _, _, err = n.options()
	}
	if err != nil {
		return usageErr(stderr, cmd, err)
	}
	c, err := cm.client()
	if err != nil {
		return fail(stderr, cmd, err)
	}
	out, err := CreateNewProfile(ctx, c, n)
	if err != nil {
		return fail(stderr, cmd, err)
	}
	emit(stdout, out)
	for _, x := range out.Warnings {
		fmt.Fprintf(stderr, "  warning: %s\n", x)
	}
	if !out.Applied {
		fmt.Fprintf(stderr, "twin profile new: %s would be created at stage test (dry run on revision %d; --apply to create it)\n", n.Name, out.Revision)
		return exitOK
	}
	fmt.Fprintf(stderr, "twin profile new: %s created at stage test, revision %d. It does not load before its figures are measured: %s\n", n.Name, out.NewRevision, out.Next[0])
	return exitOK
}

// wholes reads n,n,... of 0 or more.
func wholes(flag, s string) ([]int64, error) {
	var out []int64
	for _, p := range splitList(s) {
		x, err := strconv.ParseInt(p, 10, 64)
		if err != nil || x < 0 {
			return nil, fmt.Errorf("%s %q: want whole numbers of 0 or more", flag, p)
		}
		out = append(out, x)
	}
	return out, nil
}
