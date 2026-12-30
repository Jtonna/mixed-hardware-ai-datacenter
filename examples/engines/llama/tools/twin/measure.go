package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/figures"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// twin figures: the package figures measures; here are its flags' meaning,
// the checks on the build, and the scheduler as it sees it (figuresAPI).

// MeasureFigures measures the figures of the script profile name on build
// ("": its pin) and, with apply, writes them.
func MeasureFigures(ctx context.Context, c *Client, l Loader, name, build string, apply bool) (*figures.Out, error) {
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
	if p := ex.Profiles[name]; build == "" && p != nil {
		if build = launchBuild(p); build == "" {
			return nil, refuse("%s pins no llama build: give --build", name)
		}
	}
	eng, err := c.Engines(ctx, "llama")
	if err != nil {
		return nil, err
	}
	d := eng.Builds[build]
	if ex.Profiles[name] != nil { // else figures.Run says that it is not there
		if len(d) == 0 {
			return nil, refuse("llama build %s is not in the engine store with programs (GET /api/engines)", build)
		}
		if err := sameLibrary(ctx, c, build); err != nil {
			return nil, err
		}
	}
	return figures.Run(ctx, figuresAPI{l}, figures.In{Profile: name, Build: build, Digests: figuresDigests(d), Apply: apply,
		Wait: l.Wait, Poll: l.Poll, Say: l.Say})
}

func orNone(v any) any {
	if v == nil {
		return "(none)"
	}
	return v
}

// figuresAPI is figures.API over the tool's client.
type figuresAPI struct{ l Loader }

func (a figuresAPI) Config(ctx context.Context) (*figures.Config, error) {
	c, err := a.l.C.ConfigNow(ctx)
	if err != nil {
		return nil, err
	}
	return &figures.Config{Revision: c.Revision, Profiles: c.Profiles, Settings: c.Settings, EngineSettings: c.EngineSettings, Doc: c.Export}, nil
}

func (a figuresAPI) Import(ctx context.Context, c *figures.Config, profiles map[string]map[string]any, comment string) (int64, error) {
	res, err := a.l.C.Import(ctx, c.Doc.(*Export).Body(profiles, comment), c.Revision, false)
	var stale staleRevision
	if errors.As(err, &stale) {
		return 0, fmt.Errorf("%w: %w", err, figures.ErrConflict)
	}
	if err != nil {
		return 0, err
	}
	return res.Revision, nil
}

func (a figuresAPI) Plan(ctx context.Context, profile string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, callWait)
	defer cancel()
	return a.l.C.Plan(ctx, profile)
}

func (a figuresAPI) Status(ctx context.Context) (map[string]any, error) { return a.l.status(ctx) }

func (a figuresAPI) Load(ctx context.Context, profile string) (bool, error) {
	return a.l.send(ctx, profile)
}

func (a figuresAPI) Withdraw(ctx context.Context, profile string) error {
	_, err := a.l.unloadOnce(ctx, profile)
	return err
}

func (a figuresAPI) Nodes(ctx context.Context) ([]figures.Node, error) {
	ex, err := a.l.C.Export(ctx)
	if err != nil {
		return nil, err
	}
	var cfg config.Config
	if raw, ok := ex.Doc["no_auto_nodes"]; ok {
		if err := json.Unmarshal(raw, &cfg.NoAutoNodes); err != nil {
			return nil, fmt.Errorf("export: no_auto_nodes: %v", err)
		}
	}
	var v struct {
		Nodes []struct {
			ID           string              `json:"id"`
			Name         string              `json:"name"`
			Local        bool                `json:"local"`
			State        string              `json:"state"`
			Platform     string              `json:"platform"`
			Paused       bool                `json:"paused"`
			Excluded     bool                `json:"excluded"`
			Unplaced     string              `json:"unplaced"`
			Capabilities []string            `json:"capabilities"`
			Devices      []agentproto.Device `json:"devices"`
		} `json:"nodes"`
	}
	if err := a.l.C.Do(ctx, "GET", "/api/nodes", nil, nil, nil, &v); err != nil {
		return nil, fmt.Errorf("the nodes: %w", err)
	}
	var out []figures.Node
	for _, n := range v.Nodes {
		if n.Local || n.State != "active" { // the scheduler's machine is no node of a group; one that left reports no device
			continue
		}
		f := figures.Node{ID: n.ID, Name: n.Name, Platform: n.Platform, Hosts: slices.Contains(n.Capabilities, agentproto.CapHostLaunch),
			HostLast: slices.Contains(n.Capabilities, agentproto.CapHostDeviceLast),
			Takes: !n.Paused && !n.Excluded && n.Unplaced == "" && !cfg.NoAuto(core.NodeID(n.ID), n.Name) &&
				slices.Contains(n.Capabilities, agentproto.CapGenericLaunch)}
		if len(n.Devices) > 0 {
			d := n.Devices[0]
			f.Device, f.Backend, f.DeviceMiB, f.Shared = d.Name, string(d.Backend), d.TotalMiB, d.SharesSystemMemory
		}
		out = append(out, f)
	}
	return out, nil
}
