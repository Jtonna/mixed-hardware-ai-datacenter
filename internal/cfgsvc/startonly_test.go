package cfgsvc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/audit"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// Settings that name a program can only be set in the start configuration.

const startProbe = "start-probe --once"

// other is a document that names other programs than the start configuration.
func other(t *testing.T) *config.Document {
	t.Helper()
	d := config.NewDocument()
	d.Settings["local_probe_cmd"], d.Settings["server_bin"], d.Settings["ws_max_clients"] = "other-probe", "other-server", 9.0
	return d
}

// startEnv is a service with startProbe as its start configuration, over a
// store whose revision 1 (when stored is not nil) was written as it is.
func startEnv(t *testing.T, stored *config.Document) (*env, *bytes.Buffer) {
	t.Helper()
	e := newEnv(t)
	if stored != nil {
		if _, _, err := e.cs.Commit(context.Background(), cfgstore.Change{Doc: stored, Origin: audit.Origin{Source: audit.SourceSystem, Actor: "x"}}); err != nil {
			t.Fatal(err)
		}
	}
	probe, log := startProbe, &bytes.Buffer{}
	e.svc = New(context.Background(), Options{Store: e.cs, Boot: config.Bootstrap{LocalProbeCmd: &probe},
		Apply: func(c *config.Config) { e.applied = append(e.applied, c) }, Logger: slog.New(slog.NewTextHandler(log, nil))})
	return e, log
}

// inForce checks the running values, those read back, and that the document
// (what is stored and exported) names neither setting.
func (e *env) inForce() {
	e.t.Helper()
	cfgs := append([]*config.Config{e.svc.Config()}, e.applied...)
	for _, c := range cfgs {
		if c.LocalProbeCmd != startProbe || c.Defaults.ServerBin != config.DefaultServerBin {
			e.t.Errorf("in force: %q, %q", c.LocalProbeCmd, c.Defaults.ServerBin)
		}
	}
	v := e.svc.View()
	if v.Settings["local_probe_cmd"] != startProbe || v.Settings["server_bin"] != config.DefaultServerBin {
		e.t.Errorf("read back: %v, %v", v.Settings["local_probe_cmd"], v.Settings["server_bin"])
	}
	for _, k := range []string{"local_probe_cmd", "server_bin"} {
		if _, ok := e.svc.Document().Settings[k]; ok {
			e.t.Errorf("the document names %s", k)
		}
	}
}

func named(list []string) int {
	n := 0
	for _, w := range list {
		if strings.Contains(w, "local_probe_cmd") || strings.Contains(w, "server_bin") {
			n++
		}
	}
	return n
}

func TestStartOnlySettingsRefuseAnotherValue(t *testing.T) {
	e, _ := startEnv(t, nil)
	ctx := context.Background()
	for _, p := range []map[string]any{
		{"local_probe_cmd": "other-probe"}, {"local_probe_cmd": ""}, {"local_probe_cmd": 3.0},
		{"local_probe_cmd": nil}, // back to the default: another value than the start configuration's
		{"server_bin": "other-server"},
		{"ws_max_clients": 9.0, "server_bin": "other-server"}, // refused whole
	} {
		for _, dry := range []bool{true, false} {
			o := ui("a")
			o.DryRun = dry
			_, err := e.svc.PatchSettings(ctx, o, p)
			var ve *ValidationError
			if !errors.As(err, &ve) || named(ve.Messages) != 1 {
				t.Errorf("%v: %v", p, err)
			}
		}
	}
	if e.svc.Revision() != 0 {
		t.Errorf("a refused write made revision %d", e.svc.Revision())
	}
	_, err := e.svc.PatchSettings(ctx, ui("a"), map[string]any{"local_probe_cmd": "other-probe"})
	if err == nil || !strings.Contains(err.Error(), "can only be set in the start configuration") {
		t.Errorf("the refusal does not say where to set it: %v", err)
	}
	e.inForce()

	// the values in force may be written, alone and beside another setting
	same := map[string]any{"local_probe_cmd": " " + startProbe, "server_bin": config.DefaultServerBin}
	if res, err := e.svc.PatchSettings(ctx, ui("a"), same); err != nil || res.Changed {
		t.Errorf("the same values: %+v %v", res, err)
	}
	if res, err := e.svc.PatchSettings(ctx, ui("a"), map[string]any{"server_bin": nil}); err != nil || res.Changed {
		t.Errorf("server_bin back to its default: %+v %v", res, err)
	}
	same["ws_max_clients"] = 9.0
	if res, err := e.svc.PatchSettings(ctx, ui("a"), same); err != nil || !res.Changed || len(res.Diff) != 1 {
		t.Errorf("the same values and another setting: %+v %v", res, err)
	}
	e.inForce()
}

func TestStartOnlySettingsOfAnImportAreNotUsed(t *testing.T) {
	e, _ := startEnv(t, nil)
	ctx := context.Background()
	res, err := e.svc.Import(ctx, ui("a"), other(t), false)
	if err != nil || named(res.Warnings) != 2 || len(res.Diff) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if e.svc.Config().WSMaxClients != 9 {
		t.Error("the rest of the import is not in force")
	}
	e.inForce()

	// an export is taken back as it is, and one that carries the values in force too
	exp := e.svc.Document()
	if res, err := e.svc.Import(ctx, ui("a"), exp, true); err != nil || res.Changed || named(res.Warnings) != 0 {
		t.Errorf("round trip: %+v %v", res, err)
	}
	exp.Settings["local_probe_cmd"], exp.Settings["server_bin"] = startProbe, config.DefaultServerBin
	if res, err := e.svc.Import(ctx, ui("a"), exp, true); err != nil || res.Changed || named(res.Warnings) != 0 {
		t.Errorf("an export with the values in force: %+v %v", res, err)
	}
	e.inForce()
}

func TestStartOnlySettingsOfStoredRevisionsAreNotUsed(t *testing.T) {
	e, log := startEnv(t, other(t)) // revision 1, as an older version stored it
	ctx := context.Background()
	if e.svc.LoadError() != "" || e.svc.Config().WSMaxClients != 9 {
		t.Fatalf("the start: %q, %+v", e.svc.LoadError(), e.svc.Config())
	}
	for _, k := range []string{"local_probe_cmd", "server_bin"} {
		if n := strings.Count(log.String(), "value of "+k+" is not used"); n != 1 {
			t.Errorf("%d warnings about %s:\n%s", n, k, log)
		}
	}
	if strings.Contains(log.String(), "other-probe") {
		t.Error("the warning quotes the value")
	}
	e.inForce()

	// the next write stores the document without them
	if res, err := e.svc.PatchSettings(ctx, ui("a"), map[string]any{"ws_max_clients": 8.0}); err != nil || len(res.Diff) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if r, err := e.cs.Latest(ctx); err != nil || r.Revision != 2 || len(r.Doc.Settings) != 1 {
		t.Errorf("stored: %+v %v", r, err)
	}

	// a rollback to the revision that names others
	res, err := e.svc.Rollback(ctx, ui("a"), 1)
	if err != nil || !res.Changed || named(res.Warnings) != 2 {
		t.Fatalf("rollback: %+v %v", res, err)
	}
	if e.svc.Config().WSMaxClients != 9 {
		t.Error("the rest of the rollback is not in force")
	}
	e.inForce()
	again := New(ctx, Options{Store: e.cs, Logger: slog.New(slog.NewTextHandler(log, nil))})
	if c := again.Config(); c.LocalProbeCmd != config.DefaultLocalProbeCmd || c.Defaults.ServerBin != config.DefaultServerBin {
		t.Errorf("without a start value the built-in one is in force: %q %q", c.LocalProbeCmd, c.Defaults.ServerBin)
	}
}

// Stored values that are the ones in force need no word.
func TestStartOnlySettingsStoredWithTheSameValue(t *testing.T) {
	d := config.NewDocument()
	d.Settings["local_probe_cmd"], d.Settings["server_bin"] = startProbe, config.DefaultServerBin
	e, log := startEnv(t, d)
	if strings.Contains(log.String(), "WARN") {
		t.Error(log)
	}
	e.inForce()
}
