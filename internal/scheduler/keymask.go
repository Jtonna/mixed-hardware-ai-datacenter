package scheduler

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Masking a script instance's launch keys out of agent text.
//
// The serving role of a multi-role plan carries other roles' keys in its
// env (role_key). An agent masks only its launch's own key, and a failed
// start on a bare node can quote the whole systemd-run command line, env
// included. So every refusal, exit or error text of an instance's launches
// is masked here, where it enters the scheduler (handle: maskLaunchEvent;
// failLoadMode: the child's tail), before it is logged, stored, audited or
// answered: each key of the instance (every role's) becomes {key:<role>}.

// MaskKeys replaces every key value of keys (role name to key) in s with
// {key:<role>}. Longer keys first, so a key that holds another is masked
// whole. Keys shorter than 8 characters are left alone (never ours).
func MaskKeys(s string, keys map[string]string) string {
	if s == "" || len(keys) == 0 {
		return s
	}
	return maskPairs(s, keyPairs(keys))
}

// keyPair is one key and the role it is masked as.
type keyPair struct{ key, role string }

// keyPairs are keys (role to key) as pairs, longest key first, without the
// keys shorter than 8 characters.
func keyPairs(keys map[string]string) []keyPair {
	ps := make([]keyPair, 0, len(keys))
	for n, k := range keys {
		if len(k) >= 8 {
			ps = append(ps, keyPair{k, n})
		}
	}
	sortPairs(ps)
	return ps
}

func sortPairs(ps []keyPair) {
	sort.Slice(ps, func(i, j int) bool {
		if len(ps[i].key) != len(ps[j].key) {
			return len(ps[i].key) > len(ps[j].key)
		}
		return ps[i].role < ps[j].role
	})
}

func maskPairs(s string, ps []keyPair) string {
	for _, p := range ps {
		s = strings.ReplaceAll(s, p.key, "{key:"+p.role+"}")
	}
	return s
}

// The mask set: the launch keys of the script instances, for text that
// reaches the scheduler outside the loop (the log relay: an agent's own
// log lines and its launches' output, LaunchKeyMasker). An instance's keys
// are added as its launches are sent and kept for keyMaskGrace after the
// instance ends, since a failed launch's lines can arrive after its
// teardown (an agent sends its log in batches, and again after the store
// was away). At most keyMaskRetired ended instances are kept; the oldest
// goes first. After that the key is a dead credential: it was made for one
// launch, and that launch has ended. The set never logs, shows or returns
// its keys; only masked text leaves it.
const (
	keyMaskGrace   = 15 * time.Minute
	keyMaskRetired = 512
)

type keySet struct {
	mu      sync.Mutex
	live    map[uint64]map[string]string // iid: role -> key
	retired []retiredKeys                // ended instances, oldest first
}

type retiredKeys struct {
	until time.Time
	keys  map[string]string
}

func newKeySet() *keySet { return &keySet{live: map[uint64]map[string]string{}} }

// put records role's key of instance iid.
func (s *keySet) put(iid uint64, role, key string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	defer supervise.Unlocked("scheduler", s.mu.Unlock)
	if s.live[iid] == nil {
		s.live[iid] = map[string]string{}
	}
	s.live[iid][role] = key
}

// retire moves instance iid's keys to the ended ones, kept until now+grace.
func (s *keySet) retire(iid uint64, now time.Time) {
	s.mu.Lock()
	defer supervise.Unlocked("scheduler", s.mu.Unlock)
	ks, ok := s.live[iid]
	if !ok {
		return
	}
	delete(s.live, iid)
	s.retired = append(s.retired, retiredKeys{until: now.Add(keyMaskGrace), keys: ks})
	if n := len(s.retired) - keyMaskRetired; n > 0 {
		s.retired = append([]retiredKeys{}, s.retired[n:]...)
	}
}

// pairs is every key to mask at now, nil for none.
func (s *keySet) pairs(now time.Time) []keyPair {
	s.mu.Lock()
	defer supervise.Unlocked("scheduler", s.mu.Unlock)
	i := 0
	for i < len(s.retired) && !now.Before(s.retired[i].until) {
		i++
	}
	if i > 0 {
		s.retired = append([]retiredKeys{}, s.retired[i:]...)
	}
	var ps []keyPair
	for _, ks := range s.live {
		ps = append(ps, keyPairs(ks)...)
	}
	for _, r := range s.retired {
		ps = append(ps, keyPairs(r.keys)...)
	}
	if len(ps) == 0 {
		return nil
	}
	sortPairs(ps)
	return ps
}

// LaunchKeyMasker returns a function that masks the launch keys of the
// script instances that run now, or ended less than keyMaskGrace ago, as
// {key:<role>}; nil when there are none (nothing to mask). The function
// holds the keys of the moment it was made: take one per batch of text.
// Safe from any goroutine.
func (s *Scheduler) LaunchKeyMasker() func(string) string {
	ps := s.core.keys.pairs(s.opts.Clock.Now())
	if ps == nil {
		return nil
	}
	return func(t string) string { return maskPairs(t, ps) }
}

// launchKeys are the keys of in's launches by role, nil when it has none
// to mask (not a script instance, or before its launches).
func launchKeys(in *inst) map[string]string {
	if in == nil || in.script == nil {
		return nil
	}
	return in.script.keys
}

func maskLines(lines []string, keys map[string]string) []string {
	if len(keys) == 0 || lines == nil {
		return lines
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = MaskKeys(l, keys)
	}
	return out
}

func maskErr(err error, keys map[string]string) error {
	if err == nil || len(keys) == 0 {
		return err
	}
	if m := MaskKeys(err.Error(), keys); m != err.Error() {
		return errors.New(m)
	}
	return err
}

func maskExit(ex *agentproto.ExitInfo, keys map[string]string) *agentproto.ExitInfo {
	if ex == nil || len(keys) == 0 {
		return ex
	}
	cp := *ex
	cp.Reason, cp.Message, cp.LogTail = MaskKeys(ex.Reason, keys), MaskKeys(ex.Message, keys), maskLines(ex.LogTail, keys)
	return &cp
}

func maskReports(rs []WorkerReport, keys map[string]string) []WorkerReport {
	if len(keys) == 0 || rs == nil {
		return rs
	}
	out := make([]WorkerReport, len(rs))
	for i, r := range rs {
		r.Exit = maskExit(r.Exit, keys)
		out[i] = r
	}
	return out
}

// maskLaunchEvent masks the instance's keys out of the agent text an event
// carries (see the top of this file).
func (c *schedCore) maskLaunchEvent(ev event) event {
	switch e := ev.(type) {
	case evChildStarted:
		if keys := launchKeys(c.instByIID(e.iid)); keys != nil {
			e.err = maskErr(e.err, keys)
			return e
		}
	case evHealthy:
		if keys := launchKeys(c.instByIID(e.iid)); keys != nil {
			e.err = maskErr(e.err, keys)
			return e
		}
	case evExited:
		if keys := launchKeys(c.instByIID(e.iid)); keys != nil {
			e.status.Tail = maskLines(e.status.Tail, keys)
			e.status.Reason = MaskKeys(e.status.Reason, keys)
			e.status.Err = maskErr(e.status.Err, keys)
			e.workers = maskReports(e.workers, keys)
			return e
		}
	case evWorkersLaunched:
		if keys := launchKeys(c.instByIID(e.iid)); keys != nil {
			e.res.Message = MaskKeys(e.res.Message, keys)
			e.res.Exit = maskExit(e.res.Exit, keys)
			return e
		}
	case evWorkerReport:
		if keys := launchKeys(c.instByIID(e.r.IID)); keys != nil {
			e.r.Exit = maskExit(e.r.Exit, keys)
			return e
		}
	}
	return ev
}
