package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/benchspec"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Bootstrap holds the deployment facts that stay outside the database: they
// are set by flags or environment, not by scheduler policy.
type Bootstrap struct {
	Listen      string
	ModelsDir   string
	DataDir     string
	HistoryDir  string
	ChildLogDir string
	ProgramsDir string
	// LocalProbeCmd is local_probe_cmd (startonly.go); nil: the built-in one; empty: no probe.
	LocalProbeCmd *string
}

// Document is the stored configuration (one per revision). Settings holds
// only the keys that were set explicitly; every other key has its default.
type Document struct {
	Settings      map[string]any              `json:"settings"`
	Tiers         []TierSpec                  `json:"tiers"`
	Profiles      map[string]*ProfileSpec     `json:"profiles"`
	ExcludeNodes  []string                    `json:"exclude_nodes"`
	NoAutoNodes   []string                    `json:"no_auto_nodes"`
	NodeOverrides map[string]NodeOverrideSpec `json:"node_overrides"`
	Recovery      map[string]any              `json:"recovery"`
	Fleet         map[string]any              `json:"fleet"`
	// EngineSettings is engine_settings (enginesettings.go). A document
	// stored before the section existed has none, which is the same as an
	// empty section. An empty section is not written (omitempty), so a
	// configuration that uses none is stored and exported exactly as before
	// the section existed, and an older image takes it without an unknown
	// field (docs/script-profiles.md, "Going back").
	EngineSettings map[string]map[string]any `json:"engine_settings,omitempty"`
}

// NewDocument is an empty configuration: the defaults, no profiles, no tiers.
func NewDocument() *Document {
	return &Document{Settings: map[string]any{}, Tiers: []TierSpec{}, Profiles: map[string]*ProfileSpec{},
		ExcludeNodes: []string{}, NoAutoNodes: []string{}, NodeOverrides: map[string]NodeOverrideSpec{}, Recovery: map[string]any{}, Fleet: map[string]any{},
		EngineSettings: map[string]map[string]any{}}
}

// Normalize replaces nil collections with empty ones (stable JSON).
func (d *Document) Normalize() {
	if d.Settings == nil {
		d.Settings = map[string]any{}
	}
	if d.Tiers == nil {
		d.Tiers = []TierSpec{}
	}
	if d.Profiles == nil {
		d.Profiles = map[string]*ProfileSpec{}
	}
	if d.ExcludeNodes == nil {
		d.ExcludeNodes = []string{}
	}
	if d.NoAutoNodes == nil {
		d.NoAutoNodes = []string{}
	}
	if d.NodeOverrides == nil {
		d.NodeOverrides = map[string]NodeOverrideSpec{}
	}
	if d.Recovery == nil {
		d.Recovery = map[string]any{}
	}
	if d.Fleet == nil {
		d.Fleet = map[string]any{}
	}
	if d.EngineSettings == nil {
		d.EngineSettings = map[string]map[string]any{}
	}
	for e, m := range d.EngineSettings {
		if m == nil {
			d.EngineSettings[e] = map[string]any{}
		}
	}
}

// Clone is a deep copy: d as it would be stored and read back. It fails for a
// document that cannot be stored (a number that is not finite, for one).
func (d *Document) Clone() (*Document, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return nil, fmt.Errorf("the configuration cannot be stored: %w", err)
	}
	out := NewDocument()
	if err := json.Unmarshal(b, out); err != nil {
		return nil, fmt.Errorf("the configuration cannot be read back: %w", err)
	}
	out.Normalize()
	return out, nil
}

func retiredNote(where, key string) string {
	return fmt.Sprintf("%s: %s is not used any more and was left out", where, key)
}

// ParseDocument decodes an imported JSON document, rejecting unknown fields.
// Retired settings and profile fields (RetiredSettings) are dropped, so an
// export of an older version can be imported; notes names them.
func ParseDocument(b []byte) (d *Document, notes []string, err error) {
	d = NewDocument()
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(d); err != nil {
		return nil, nil, fmt.Errorf("configuration document: %w", err)
	}
	for _, k := range slices.Sorted(maps.Keys(d.Settings)) {
		if RetiredSettings[k] != "" {
			delete(d.Settings, k)
			notes = append(notes, retiredNote("settings", k))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(d.Profiles)) {
		for _, k := range d.Profiles[id].dropRetired() {
			notes = append(notes, retiredNote(fmt.Sprintf("profile %q", id), k))
		}
		if err := d.Profiles[id].UnknownFields(); err != nil {
			return nil, nil, fmt.Errorf("configuration document: profile %q: %w", id, err)
		}
	}
	d.Normalize()
	return d, notes, nil
}

func newBase(b Bootstrap) *Config {
	listen := b.Listen
	if listen == "" {
		listen = ":8080"
	}
	models := b.ModelsDir
	if models == "" {
		models = "/models"
	}
	return &Config{
		Listen: listen, ModelsDir: models, DataDir: b.DataDir, HistoryDir: b.HistoryDir, ChildLogDir: b.ChildLogDir, ProgramsDir: b.ProgramsDir,
		Fleet:        Fleet{StaleAfter: 60 * time.Second},
		ChildLogKeep: DefaultChildLogKeep, HistoryMaxFileMiB: DefaultHistoryMaxFileMiB, HistoryKeepFiles: DefaultHistoryKeepFiles,
		HistoryMemoryEvents: DefaultHistoryMemoryEvents, UsageRequestDays: DefaultUsageRequestDays, UsageHourlyDays: DefaultUsageHourlyDays, LocalProbeCmd: b.localProbeCmd(), WSMaxClients: DefaultWSMaxClients, LoopStepWarnMs: DefaultLoopStepWarnMs, ModelTrashDays: DefaultModelTrashDays,
		DefaultUserName: DefaultDefaultUserName,
		Bench:           Bench{EnabledSetting: true, RegressLoadPct: DefaultRegressLoadPct, RegressDecodePct: DefaultRegressDecodePct, MaxRunMinutes: DefaultMaxRunMinutes, RetentionDays: DefaultBenchRetentionDays},
		Defaults:        DefaultDefaults(),
		Recovery:        DefaultRecovery(),
		Logs:            DefaultLogs(),
		NodeOverrides:   map[string]NodeOverride{},
		Profiles:        map[string]*core.Profile{},
		Unsupported:     map[string]*KeptProfile{},
	}
}

// Build turns a document into a validated Config. Validation is the same as
// for the old YAML file; every violation is reported, joined.
func Build(doc *Document, b Bootstrap, o Options) (*Config, error) {
	if doc == nil {
		doc = NewDocument()
	}
	c := newBase(b)
	var errs []error
	apply := func(scope string, vals map[string]any) {
		keys := make([]string, 0, len(vals))
		for k := range vals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if StartOnly(scope, k) {
				continue // newBase has it from b; a document's value has no effect
			}
			v, err := CoerceSetting(scope, k, vals[k])
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %v", scope, err))
				continue
			}
			f, _ := findField(scope, k)
			applyValue(f, c, v)
		}
	}
	apply(ScopeSettings, doc.Settings)
	apply(ScopeRecovery, doc.Recovery)
	apply(ScopeFleet, doc.Fleet)
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	c.Bench.Enabled = c.DataDir != "" && c.Bench.EnabledSetting
	for _, t := range doc.Tiers {
		c.Tiers = append(c.Tiers, TierRule{
			Match: Match{Hostname: t.Match.Hostname, Role: t.Match.Role, Source: t.Match.Source, Local: t.Match.Local,
				Platform: t.Match.Platform, Device: t.Match.Device},
			Tier: core.Tier{Priority: t.Priority, HeadroomMiB: t.HeadroomMiB, SharedMemory: t.SharedMemory,
				LinkMBs: t.LinkMBs, Settle: time.Duration(t.Settle)},
		})
	}
	for k, v := range doc.NodeOverrides {
		c.NodeOverrides[k] = NodeOverride{RPC: v.RPC}
	}
	c.ExcludeNodes = trimAll(doc.ExcludeNodes)
	c.NoAutoNodes = trimAll(doc.NoAutoNodes)
	c.EngineSettings, c.engineSettingsProblems = engineSettingsOf(doc.EngineSettings)
	c.Recovery.Actions = trimAll(c.Recovery.Actions)
	raws, refused := c.addProfiles(doc.Profiles, o)
	if err := errors.Join(c.validate(raws), errors.Join(refused...)); err != nil {
		return nil, err
	}
	c.Configured = true
	return c, nil
}

// Import is the result of reading a YAML file for the import command.
type Import struct {
	Doc        *Document
	Config     *Config
	Benchmarks []*benchspec.Benchmark
	Suites     []*benchspec.Suite
	// Notes lists YAML keys that now come from flags or environment and were ignored.
	Notes []string
}

// ParseYAMLImport reads a file in the old YAML format into a Document. The
// bootstrap values win over the file's listen, models_dir, data_dir,
// history_dir and child_log_dir (which are not stored); a zero bootstrap
// value falls back to the file's. The result is validated with Build.
func ParseYAMLImport(data []byte, b Bootstrap, o Options) (*Import, error) {
	loose := o
	loose.KeepUnsupported = KeepAllUnsupported // Build below decides
	loose.dropGoneBench = true
	c, raw, rawProfiles, err := parseYAML(data, loose)
	if err != nil {
		return nil, err
	}
	imp := &Import{Benchmarks: raw.Bench.Benchmarks, Suites: raw.Bench.Suites}
	pick := func(flagVal, yamlVal, name, builtin string) string {
		if yamlVal != "" && yamlVal != builtin && flagVal != "" && flagVal != yamlVal {
			imp.Notes = append(imp.Notes, fmt.Sprintf("%s: the file says %q, using %q from the flags", name, yamlVal, flagVal))
		}
		if flagVal != "" {
			return flagVal
		}
		return yamlVal
	}
	imp.Notes = append(imp.Notes, raw.Bench.gone...)
	b.ModelsDir = pick(b.ModelsDir, raw.ModelsDir, "models_dir", "/models")
	b.Listen = pick(b.Listen, raw.Listen, "listen", ":8080")
	b.DataDir = pick(b.DataDir, raw.DataDir, "data_dir", "")
	b.HistoryDir = pick(b.HistoryDir, raw.HistoryDir, "history_dir", "")
	b.ChildLogDir = pick(b.ChildLogDir, raw.ChildLogDir, "child_log_dir", "")

	if raw.RetiredLiveTimings != nil { // top level in the file, unlike the keys of the defaults block
		imp.Notes = append(imp.Notes, retiredNote("settings", "requests_live_timings"))
	}
	for _, k := range raw.Defaults.retired {
		imp.Notes = append(imp.Notes, retiredNote("defaults", k))
	}
	for _, id := range slices.Sorted(maps.Keys(rawProfiles)) {
		if p := rawProfiles[id]; p != nil {
			for _, k := range p.retired {
				imp.Notes = append(imp.Notes, retiredNote(fmt.Sprintf("profile %q", id), k))
			}
		}
	}

	doc := NewDocument()
	base := newBase(b)
	for _, f := range settingFields {
		if s := startOnlyByKey(f.Scope, f.Key); s != nil {
			// not in the document; named when the file sets another value
			if v := SettingValue(c, f.Scope, f.Key); v != f.Default && CheckStartOnly(b, f.Key, v) != nil {
				imp.Notes = append(imp.Notes, s.note())
			}
			continue
		}
		cur, def := SettingValue(c, f.Scope, f.Key), SettingValue(base, f.Scope, f.Key)
		if reflect.DeepEqual(cur, def) {
			continue
		}
		switch f.Scope {
		case ScopeSettings:
			doc.Settings[f.Key] = cur
		case ScopeRecovery:
			doc.Recovery[f.Key] = cur
		case ScopeFleet:
			doc.Fleet[f.Key] = cur
		}
	}
	doc.Tiers = append(doc.Tiers, raw.Tiers...)
	for k, v := range raw.NodeOverrides {
		doc.NodeOverrides[k] = v
	}
	for e, m := range raw.EngineSettings {
		kv := map[string]any{}
		for k, v := range m {
			kv[k] = v
		}
		doc.EngineSettings[e] = kv
	}
	doc.ExcludeNodes = append(doc.ExcludeNodes, trimAll(raw.ExcludeNodes)...)
	doc.NoAutoNodes = append(doc.NoAutoNodes, trimAll(raw.NoAutoNodes)...)
	for k, v := range rawProfiles {
		doc.Profiles[k] = v
	}
	cfg, err := Build(doc, b, o)
	if err != nil {
		return nil, err
	}
	imp.Doc, imp.Config = doc, cfg
	return imp, nil
}
