package scheduler

import (
	"fmt"
	"reflect"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// staleProfile reports that an instance runs with a profile definition that has since changed or been deleted.
func (c *schedCore) staleProfile(in *inst) bool {
	p := c.cfg.Profiles[in.prof.Name]
	return p == nil || loadChanged(*p, *in.prof)
}

// loadChanged reports that two definitions of a profile load differently:
// they differ in anything but the fields for people. It is the one notion
// of "the profile changed" for a loaded instance (staleProfile) and for a
// script plan made for a queued request (applyConfig).
func loadChanged(a, b core.Profile) bool {
	a.Description, b.Description = "", "" // words for people, not the load
	a.Stage, b.Stage = "", ""             // marks for people and lists, not the load
	a.DisplayName, b.DisplayName = "", ""
	return !reflect.DeepEqual(a, b)
}

// applyConfig swaps in a new snapshot (live apply: a change takes effect without a restart).
//   - Loaded instances keep the profile they started with (inst.prof); they are
//     reported stale and are replaced at their next load.
//   - Queue entries take the new definition; those of a deleted profile fail.
//   - Tier, exclusion and timing settings are read from c.cfg at each decision,
//     so they apply from the next one.
func (c *schedCore) applyConfig(nc *config.Config) {
	old := c.cfg
	c.cfg = nc
	for name, e := range c.entries {
		np := nc.Profiles[name]

		if np == nil {
			ws := append([]*waiter(nil), e.waiters...)
			c.occRefused(e, "refused: profile removed") // occupied.go
			e.endEntry(StepRefused, "the profile was removed", ws)
			c.deleteEntry(e)
			for _, w := range ws {
				if in := c.insts[name]; in != nil {
					in.waiters = removeWaiter(in.waiters, w)
				}
			}
			err := errUnknown(nc, name)
			if nc.Unsupported[name] == nil {
				err.Message = fmt.Sprintf("profile %q was deleted by a configuration change", name)
			}
			c.failAll(ws, err)
			continue
		}
		if op := old.Profiles[name]; e.script != nil && (op == nil || loadChanged(*op, *np) || settingsChanged(e.script, old, nc) || linkChanged(e.script, old, nc)) {
			// a script plan, cached or still being made, belongs to the old
			// definition (its script, options and engines pins): drop it, so
			// the next pass runs the new script and a late result of the old
			// run is ignored (scriptPlanned: no run to match)
			e.script = nil
			c.changed = true
		}

		e.prof = np
	}
	c.log.Info("configuration applied", "revision", nc.Revision, "profiles", len(nc.Profiles))
	c.changed = true
}

// settingsChanged reports that a script plan, cached or still being made,
// may depend on engine settings that changed between two snapshots: a
// finished plan when an engine whose engine_settings() it read changed
// (script.Plan.SettingsRead); a run still under way, or one that failed,
// when any engine's settings changed (what it reads is not known yet).
// A run under way may sit beside a cached plan (scriptPlan runs a waiting
// entry again and keeps the old plan until the new one comes): what the old
// plan read says nothing about what the new run reads, so it counts as
// under way.
// Loaded instances are not marked stale by it, the same as for a change of
// the other settings: staleProfile compares the profile only.
func settingsChanged(r *scriptRun, old, nc *config.Config) bool {
	if r == nil {
		return false
	}
	if r.plan == nil || r.running {
		for _, e := range engineNames(old, nc) {
			if !sameSettings(old.EngineSettings[e], nc.EngineSettings[e]) {
				return true
			}
		}
		return false
	}
	for _, e := range r.plan.SettingsRead {
		if !sameSettings(old.EngineSettings[e], nc.EngineSettings[e]) {
			return true
		}
	}
	return false
}

// linkChanged reports that a script plan, cached or still being made, may
// depend on a node link speed (link_mbs, its tier's link_mb_s) that changed
// between two snapshots: a finished plan that read link_mbs
// (script.Plan.LinkRead), or a run still under way or failed (what it reads
// is not known yet), when the tiers that give nodes their link may give
// another one. A loaded instance is not touched, as for settingsChanged.
func linkChanged(r *scriptRun, old, nc *config.Config) bool {
	if r == nil || !tierLinksChanged(old.Tiers, nc.Tiers) {
		return false
	}
	return r.plan == nil || r.running || r.plan.LinkRead
}

// tierLinksChanged: a node's link is the link_mb_s of the first tier whose
// match clause it meets (config.MatchTierNode), so a change of any tier's
// match or link, or of their number or order, may change it.
func tierLinksChanged(a, b []config.TierRule) bool {
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i].LinkMBs != b[i].LinkMBs || !reflect.DeepEqual(a[i].Match, b[i].Match) {
			return true
		}
	}
	return false
}

// sameSettings: none and an empty map are the same (engine_settings(name)
// returns an empty dict for both).
func sameSettings(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func engineNames(a, b *config.Config) []string {
	var out []string
	for e := range a.EngineSettings {
		out = append(out, e)
	}
	for e := range b.EngineSettings {
		if _, ok := a.EngineSettings[e]; !ok {
			out = append(out, e)
		}
	}
	return out
}

func removeWaiter(ws []*waiter, w *waiter) []*waiter {
	out := ws[:0]
	for _, x := range ws {
		if x != w {
			out = append(out, x)
		}
	}
	return out
}
