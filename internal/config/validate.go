package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/benchspec"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// validate checks every startup rule and returns all violations joined, in
// a deterministic order.
func (c *Config) validate(raw map[string]*ProfileSpec) error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	c.validateDefaults(add)
	c.validateRecovery(add)
	c.validateBench(add)
	c.validateLogs(add)
	if c.DefaultModelSource != "" && !ModelSourceRE.MatchString(c.DefaultModelSource) {
		add("default_model_source must be empty, share:<host>:/<path>, dir:/<path> or push, got %q", c.DefaultModelSource)
	}
	c.validateTiers(add)
	for _, p := range c.engineSettingsProblems {
		add("%s", p)
	}
	for _, l := range []struct {
		key  string
		list []string
	}{{"exclude_nodes", c.ExcludeNodes}, {"no_auto_nodes", c.NoAutoNodes}} {
		for i, e := range l.list {
			switch {
			case e == "":
				add("%s[%d]: entry must not be empty", l.key, i)
			default:
				if _, err := path.Match(e, ""); err != nil {
					add("%s[%d]: invalid glob %q", l.key, i, e)
				}
			}
		}
	}
	names := make([]string, 0, len(c.NodeOverrides))
	for n := range c.NodeOverrides {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		ap, err := netip.ParseAddrPort(c.NodeOverrides[n].RPC)
		if err != nil || !ap.Addr().Is4() || ap.Port() == 0 {
			add("node_overrides %q: rpc: %q is not a valid IPv4:port", n, c.NodeOverrides[n].RPC)
		}
	}

	pnames := make([]string, 0, len(c.Profiles)+len(c.Unsupported))
	for n := range c.Profiles {
		pnames = append(pnames, n)
	}
	for n := range c.Unsupported {
		pnames = append(pnames, n)
	}
	sort.Strings(pnames)
	aliasOwner := map[string]string{}
	for _, n := range pnames {
		p, inert := c.Profiles[n], c.Unsupported[n]
		if inert != nil {
			p = &inert.Profile // only its aliases are checked (unsupported.go)
		}
		pf := func(field, format string, a ...any) {
			add("profile %q: %s: %s", n, field, fmt.Sprintf(format, a...))
		}
		for _, a := range p.Aliases {
			switch {
			case c.Profiles[a] != nil || c.Unsupported[a] != nil:
				pf("aliases", "%q is already a profile name", a)
			case aliasOwner[a] != "":
				pf("aliases", "%q is already used as an alias of profile %q", a, aliasOwner[a])
			default:
				aliasOwner[a] = n
			}
		}
		if inert != nil {
			continue
		}
		if p.TTL != nil && *p.TTL < 0 {
			pf("ttl", "must not be negative")
		}
		if p.StallTimeout != nil && *p.StallTimeout < 0 {
			pf("stall_timeout", "must not be negative")
		}
		if p.LoadTimeout < 0 {
			pf("load_timeout", "must not be negative")
		}
		if p.NeedsMiB < 0 {
			pf("needs_mib", "must not be negative")
		}
		if d := p.Description; utf8.RuneCountInString(d) > MaxDescription {
			pf("description", "is %d characters; at most %d", utf8.RuneCountInString(d), MaxDescription)
		} else if strings.ContainsFunc(d, unicode.IsControl) {
			pf("description", "must be one line of text (no line breaks or control characters)")
		}
		c.validateStage(n, p, pf)
		validateEngine(p, pf)
		validateUnreadEngineFields(p.Kind, raw[n], pf)
		switch p.Kind {
		case core.KindCommand:
			validateCommand(p, pf)
		case core.KindScript:
			validateScript(p, raw[n], pf) // script.go
		default:
			pf("kind", "unknown kind %q (want script or command)", p.Kind)
		}
	}
	return errors.Join(errs...)
}

// commandEngine is the one value the engine field of a kind: command profile
// may have.
const commandEngine = "generic"

// validateEngine checks the profile's engine field.
func validateEngine(p *core.Profile, pf func(field, format string, a ...any)) {
	if p.Engine == "" || p.Kind == core.KindScript {
		return // a script profile's engine field is refused by validateScript
	}
	if p.Engine != commandEngine {
		pf("engine", "unknown engine %q (want %s)", p.Engine, commandEngine)
	}
}

// validateUnreadEngineFields refuses options and engines on a profile that
// is not kind: script (a script reads the options as req.options;
// validateScript checks their shape).
func validateUnreadEngineFields(kind core.Kind, r *ProfileSpec, pf func(field, format string, a ...any)) {
	if r == nil {
		return
	}
	if r.Options != nil && kind != core.KindScript {
		pf("options", "not supported yet (no engine reads it in this release)")
	}
	if r.Engines != nil && kind != core.KindScript {
		pf("engines", "only valid with kind: script (it pins the builds a profile script gets)")
	}
}

// MaxDescription is the longest profile description, in characters.
const MaxDescription = 500

func validateCommand(p *core.Profile, pf func(field, format string, a ...any)) {
	if p.Cmd == "" {
		pf("cmd", "is required for kind: command")
	} else if !strings.Contains(p.Cmd, "${PORT}") {
		pf("cmd", "must contain ${PORT}")
	}
	if p.NeedsMiB <= 0 {
		pf("needs_mib", "is required for kind: command and must be positive")
	}
}

func (c *Config) validateTiers(add func(string, ...any)) {
	for i, t := range c.Tiers {
		tf := func(field, format string, a ...any) {
			add("tiers[%d]: %s: %s", i, field, fmt.Sprintf(format, a...))
		}
		if t.Priority < 1 {
			tf("priority", "must be at least 1, got %d", t.Priority)
		}
		m := t.Match
		if m.Hostname == "" && m.Role == "" && m.Source == "" && m.Local == nil && m.Platform == "" && m.Device == "" {
			tf("match", "must set at least one of hostname, role, source, local, platform, device")
		}
		if _, err := path.Match(m.Hostname, ""); err != nil {
			tf("match.hostname", "invalid glob %q", m.Hostname)
		}
		if _, err := path.Match(m.Device, ""); err != nil {
			tf("match.device", "invalid glob %q", m.Device)
		}
		if t.HeadroomMiB < 0 {
			tf("headroom_mib", "must not be negative")
		}
		if t.LinkMBs < 0 {
			tf("link_mb_s", "must not be negative")
		}
		if t.Settle < 0 {
			tf("settle", "must not be negative")
		}
	}
}

func (c *Config) validateDefaults(add func(string, ...any)) {
	d := c.Defaults
	// ttl and stall_timeout may be 0 (never unload, check disabled).
	for _, x := range []struct {
		name string
		v    time.Duration
	}{{"ttl", d.TTL}, {"stall_timeout", d.StallTimeout}, {"images_request_timeout", d.ImagesRequestTimeout},
		{"worker_probe_interval", d.WorkerProbeInterval}, {"worker_silence", d.WorkerSilence}} {
		if x.v < 0 {
			add("defaults: %s: must not be negative", x.name)
		}
	}
	for _, x := range []struct {
		name string
		v    time.Duration
	}{
		{"min_hold", d.MinHold}, {"max_hold", d.MaxHold}, {"drain_after", d.DrainAfter},
		{"queue_timeout", d.QueueTimeout}, {"command_load_timeout", d.CommandLoadTimeout},
		{"shutdown_grace", d.ShutdownGrace}, {"forced_node_grace", d.ForcedNodeGrace},
	} {
		if x.v <= 0 {
			add("defaults: %s: must be positive, got %v", x.name, x.v)
		}
	}
	if d.WorkerSilence <= 0 {
		add("defaults: worker_silence: must be positive, got %v", d.WorkerSilence)
	}
	if d.MinHold > d.MaxHold {
		add("defaults: max_hold: must be at least min_hold (%v), got %v", d.MinHold, d.MaxHold)
	}
	switch d.Membership {
	case MembershipFleet, MembershipAgents:
	default:
		add("defaults: membership: must be %s or %s, got %q", MembershipFleet, MembershipAgents, d.Membership)
	}
	if d.WorkerStartTimeout <= 0 {
		add("defaults: worker_start_timeout: must be positive, got %v", d.WorkerStartTimeout)
	}
	if d.WatchdogFloorMiB < 0 {
		add("defaults: watchdog_floor_mib: must not be negative, got %d", d.WatchdogFloorMiB)
	}
	for _, x := range []struct {
		name string
		v    int
	}{{"min_share_mib", d.MinShareMiB}, {"load_memory_floor_mib", d.LoadMemoryFloorMiB}, {"reserved_drift_warn_mib", d.ReservedDriftWarnMiB}, {"margin_measured_mib", d.MarginMeasuredMiB},
		{"placement_tolerance_mib", d.PlacementToleranceMiB},
	} {
		if x.v < 0 {
			add("defaults: %s: must not be negative", x.name)
		}
	}
	if d.FreeAverageWindow < 0 {
		add("defaults: free_average_window: must not be negative, got %v", d.FreeAverageWindow)
	}
	if d.FreeAverageWindow > 10*time.Minute {
		add("defaults: free_average_window: must be at most 10m, got %v", d.FreeAverageWindow)
	}
	if c.ChildLogKeep < 1 {
		add("child_log_keep: must be at least 1, got %d", c.ChildLogKeep)
	}
	if c.HistoryMaxFileMiB < 1 {
		add("history_max_file_mib: must be at least 1, got %d", c.HistoryMaxFileMiB)
	}
	if c.HistoryKeepFiles < 1 {
		add("history_keep_files: must be at least 1, got %d", c.HistoryKeepFiles)
	}
	for _, u := range []struct {
		key string
		v   int
	}{{"usage_request_days", c.UsageRequestDays}, {"usage_hourly_days", c.UsageHourlyDays}} {
		if u.v < 1 || u.v > MaxUsageDays {
			add("%s: must be from 1 to %d, got %d", u.key, MaxUsageDays, u.v)
		}
	}
	if c.LoopStepWarnMs < 10 || c.LoopStepWarnMs > MaxLoopStepWarnMs {
		add("loop_step_warn_ms: must be from 10 to %d, got %d", MaxLoopStepWarnMs, c.LoopStepWarnMs)
	}
	if n := utf8.RuneCountInString(c.DefaultUserName); n < 1 || n > MaxDefaultUserName || strings.TrimSpace(c.DefaultUserName) != c.DefaultUserName ||
		strings.IndexFunc(c.DefaultUserName, unicode.IsControl) >= 0 {
		add("default_user_name: must be 1 to %d characters without control characters or surrounding spaces, got %q", MaxDefaultUserName, c.DefaultUserName)
	}
	if c.ModelTrashDays < 1 || c.ModelTrashDays > MaxModelTrashDays {
		add("model_trash_days: must be from 1 to %d, got %d", MaxModelTrashDays, c.ModelTrashDays)
	}
	if c.ModelsDiskBudgetGB < 0 {
		add("models_disk_budget_gb: must not be negative, got %d", c.ModelsDiskBudgetGB)
	}
	if c.HistoryMemoryEvents < 1 {
		add("history_memory_events: must be at least 1, got %d", c.HistoryMemoryEvents)
	} else if c.HistoryMemoryEvents > MaxHistoryMemoryEvents {
		add("history_memory_events: must be at most %d, got %d", MaxHistoryMemoryEvents, c.HistoryMemoryEvents)
	}
	if c.Fleet.StaleAfter <= 0 {
		add("fleet: stale_after: must be positive, got %v", c.Fleet.StaleAfter)
	}
}

// validateRecovery checks the recovery block whether or not it is enabled, so
// a mistake is found before the feature is switched on.
func (c *Config) validateRecovery(add func(string, ...any)) {
	r := c.Recovery
	if len(r.Actions) == 0 {
		add("recovery: actions: must list at least one of %s", strings.Join(RecoveryActions, ", "))
	}
	rank := map[string]int{}
	for i, a := range RecoveryActions {
		rank[a] = i
	}
	seen := map[string]bool{}
	last := -1
	for _, a := range r.Actions {
		i, ok := rank[a]
		switch {
		case !ok:
			add("recovery: actions: unknown action %q (allowed: %s)", a, strings.Join(RecoveryActions, ", "))
			continue
		case seen[a]:
			add("recovery: actions: %q is listed twice", a)
			continue
		case i < last:
			add("recovery: actions: %q must come before %q (order: %s)", a, RecoveryActions[last], strings.Join(RecoveryActions, ", "))
		}
		seen[a] = true
		last = max(last, i)
	}
	if r.MinInterval < 60*time.Second {
		add("recovery: min_interval: must be at least 60s, got %v", r.MinInterval)
	}
	if r.StepWait <= 0 {
		add("recovery: step_wait: must be positive, got %v", r.StepWait)
	}
	if r.RequestTTL <= 0 || r.RequestTTL > 60*time.Second {
		add("recovery: request_ttl: must be positive and at most 60s, got %v", r.RequestTTL)
	}
	if r.HTTPTimeout <= 0 {
		add("recovery: http_timeout: must be positive, got %v", r.HTTPTimeout)
	}
}

// validateBench checks data_dir, ws_max_clients and the bench block, including
// the seeded benchmarks and suites (profiles must exist, references must resolve).
func (c *Config) validateBench(add func(string, ...any)) {
	if c.WSMaxClients < 1 || c.WSMaxClients > MaxWSMaxClients {
		add("ws_max_clients must be 1 to %d, got %d", MaxWSMaxClients, c.WSMaxClients)
	}
	if c.benchEnabledSet != nil && *c.benchEnabledSet && c.DataDir == "" {
		add("bench.enabled is true but data_dir is empty: the benchmark feature stores its results under data_dir")
	}
	b := &c.Bench
	if b.RegressLoadPct <= 0 || b.RegressLoadPct > 1000 {
		add("bench.regress_load_pct must be above 0 and at most 1000, got %v", b.RegressLoadPct)
	}
	if b.RegressDecodePct <= 0 || b.RegressDecodePct > 100 {
		add("bench.regress_decode_pct must be above 0 and at most 100, got %v", b.RegressDecodePct)
	}
	if b.MaxRunMinutes < 1 || b.MaxRunMinutes > 10080 {
		add("bench.max_run_minutes must be 1 to 10080, got %d", b.MaxRunMinutes)
	}
	if b.RetentionDays < 0 || b.RetentionDays > MaxBenchRetentionDays {
		add("bench.retention_days must be 0 (off) to %d, got %d", MaxBenchRetentionDays, b.RetentionDays)
	}
	for i, id := range b.NotStartable {
		if strings.TrimSpace(id) == "" {
			add("bench_not_startable: entry %d is empty", i)
		}
	}
	profileOK := func(id string) bool { _, _, ok := c.Resolve(id); return ok }
	byID := map[string]*benchspec.Benchmark{}
	for i, bm := range b.Benchmarks {
		if bm == nil {
			add("bench.benchmarks[%d]: empty entry", i)
			continue
		}
		if err := bm.Validate(profileOK); err != nil {
			add("bench.benchmarks[%d] (%s): %v", i, bm.ID, err)
		}
		if byID[bm.ID] != nil {
			add("bench.benchmarks[%d]: duplicate id %q", i, bm.ID)
		}
		byID[bm.ID] = bm
	}
	for _, bm := range b.Benchmarks {
		if bm == nil || !bm.IsParallel() {
			continue
		}
		for _, m := range bm.Parallel {
			if mb, ok := byID[m]; !ok || mb.IsParallel() {
				add("bench.benchmarks (%s): parallel member %q is not a plain benchmark of this block", bm.ID, m)
			}
		}
	}
	look := func(id string) (*benchspec.Benchmark, bool) { bm, ok := byID[id]; return bm, ok }
	groups := func(id string) (*benchspec.Suite, bool) {
		for _, s := range b.Suites {
			if s != nil && s.ID == id {
				return s, true
			}
		}
		return nil, false
	}
	seen := map[string]bool{}
	for i, s := range b.Suites {
		if s == nil {
			add("bench.suites[%d]: empty entry", i)
			continue
		}
		if err := s.ValidateGroup(profileOK, look, groups); err != nil {
			add("bench.suites[%d] (%s): %v", i, s.ID, err)
		}
		if seen[s.ID] {
			add("bench.suites[%d]: duplicate id %q", i, s.ID)
		}
		seen[s.ID] = true
	}
}

// dropGoneBench takes out of the bench block of an imported file what an
// older version could write and this one refuses: recipes (inputs), group
// entries with inputs or a matrix, and the cold option of a load phase. What
// cannot stand without them goes too: a reference to a left-out recipe or
// group, a concurrent step left with one member and a group left empty. It
// answers one note for each.
func dropGoneBench(b *rawBench) (notes []string) {
	note := func(f string, a ...any) { notes = append(notes, fmt.Sprintf(f, a...)) }
	noCold := func(where string, bm *benchspec.Benchmark) {
		for i := range bm.Phases {
			if bm.Phases[i].Cold != nil {
				bm.Phases[i].Cold = nil
				note("%s: phases[%d]: cold left out (Potluck does not empty file caches)", where, i)
			}
		}
	}
	gone := map[string]bool{} // ids of benchmarks left out
	b.Benchmarks = slices.DeleteFunc(b.Benchmarks, func(bm *benchspec.Benchmark) bool {
		if bm == nil {
			return false
		}
		if bm.IsRecipe() {
			gone[bm.ID] = true
			note("bench benchmark %q left out: recipes are not supported any more", bm.ID)
			return true
		}
		noCold(fmt.Sprintf("bench benchmark %q", bm.ID), bm)
		return false
	})
	b.Benchmarks = slices.DeleteFunc(b.Benchmarks, func(bm *benchspec.Benchmark) bool {
		if bm == nil || !bm.IsParallel() {
			return false
		}
		n := len(bm.Parallel)
		bm.Parallel = slices.DeleteFunc(bm.Parallel, func(id string) bool { return gone[id] })
		switch {
		case len(bm.Parallel) == n:
			return false
		case len(bm.Parallel) < 2:
			gone[bm.ID] = true
			note("bench benchmark %q left out: it ran a recipe at the same time as another", bm.ID)
			return true
		}
		note("bench benchmark %q: its recipe members left out", bm.ID)
		return false
	})
	goneGroups := map[string]bool{}
	for changed := true; changed; {
		changed = false
		b.Suites = slices.DeleteFunc(b.Suites, func(s *benchspec.Suite) bool {
			if s == nil {
				return false
			}
			n, at := len(s.Benchmarks), 0
			s.Benchmarks = slices.DeleteFunc(s.Benchmarks, func(it benchspec.SuiteItem) bool {
				i := at
				at++
				switch {
				case goneGroups[it.Group]:
					note("bench group %q: entry for group %q left out with it", s.ID, it.Group)
				case it.Group == "" && (it.Inputs != nil || it.Matrix != nil):
					note("bench group %q: benchmarks[%d] left out: recipes and matrices are not supported any more", s.ID, i)
				case it.Inline != nil && it.Inline.IsRecipe():
					note("bench group %q: benchmarks[%d] left out: recipes are not supported any more", s.ID, i)
				case gone[it.Ref]:
					note("bench group %q: entry for benchmark %q left out with it", s.ID, it.Ref)
				default:
					if it.Inline != nil && it.Inline.IsParallel() {
						m := len(it.Inline.Parallel)
						it.Inline.Parallel = slices.DeleteFunc(it.Inline.Parallel, func(id string) bool { return gone[id] })
						switch {
						case len(it.Inline.Parallel) == m:
						case len(it.Inline.Parallel) < 2:
							note("bench group %q: benchmarks[%d] left out: it ran a recipe at the same time as another", s.ID, i)
							changed = true
							return true
						default:
							note("bench group %q: benchmarks[%d]: its recipe members left out", s.ID, i)
						}
					}
					if it.Inline != nil {
						noCold(fmt.Sprintf("bench group %q: benchmarks[%d]", s.ID, i), it.Inline)
					}
					return false
				}
				changed = true
				return true
			})
			if n > 0 && len(s.Benchmarks) == 0 && s.Status == "" {
				goneGroups[s.ID], changed = true, true
				note("bench group %q left out: nothing of it is left", s.ID)
				return true
			}
			return false
		})
	}
	return notes
}

// Bounds of the logging settings (sanity limits).
const (
	MaxLogsRetentionDays = 3650
	MaxLogsMaxDiskGiB    = 100000
)

// validateLogs checks the central logging settings (CR-10).
func (c *Config) validateLogs(add func(string, ...any)) {
	l := c.Logs
	if l.RetentionDays < 1 || l.RetentionDays > MaxLogsRetentionDays {
		add("logs_retention_days must be 1 to %d, got %d", MaxLogsRetentionDays, l.RetentionDays)
	}
	if l.MaxDiskGiB < 1 || l.MaxDiskGiB > MaxLogsMaxDiskGiB {
		add("logs_max_disk_gib must be 1 to %d, got %d", MaxLogsMaxDiskGiB, l.MaxDiskGiB)
	}
	if l.PushURL != "" {
		u, err := url.Parse(l.PushURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
			add("logs_push_url must be empty or an http:// or https:// address without a user or a fragment, got %q", l.PushURL)
		}
	}
}
