package cfgsvc

import (
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// A profile put back exactly as it was stored (a model restored from the
// trash, a delete undone, a rollback to a revision) is checked as a stored
// profile, never as a new write: one of a kind this version does not run
// (config.Supported) is kept, the whole profile unchanged
// (Options.KeepUnsupported); it cannot be used. It holds only while the
// profile stays as stored; an ordinary write (create, update, import) may
// not add one.

// storedWarnings says which stored profiles carry something a new write
// would refuse; the profiles are written all the same. A profile the
// configuration before already held unchanged is not named again.
func (s *Service) storedWarnings(before, after *config.Document, m mutation) []string {
	if len(m.stored) == 0 {
		return nil
	}
	ps := map[string]*config.ProfileSpec{}
	for id := range m.stored {
		ps[id] = after.Profiles[id]
	}
	return storedNotes(ps, before)
}

// StoredNotes says, for profiles as they are stored now (the delete's dry
// run: the profiles a later restore puts back), what a new write would
// refuse in them; nil when nothing.
func (s *Service) StoredNotes(ps map[string]*config.ProfileSpec) []string {
	return storedNotes(ps, nil)
}

func storedNotes(ps map[string]*config.ProfileSpec, before *config.Document) []string {
	var out []string
	for _, id := range sortedKeys(keysOf(ps)) {
		p := ps[id]
		if p == nil || config.Supported(p.Kind) || before != nil && config.SameSpec(before.Profiles[id], p) {
			continue
		}
		out = append(out, config.UnsupportedText(id, core.Kind(p.Kind)))
	}
	return out
}
