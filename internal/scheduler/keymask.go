package scheduler

import (
	"errors"
	"sort"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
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
	names := make([]string, 0, len(keys))
	for n, k := range keys {
		if len(k) >= 8 {
			names = append(names, n)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if len(keys[names[i]]) != len(keys[names[j]]) {
			return len(keys[names[i]]) > len(keys[names[j]])
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		s = strings.ReplaceAll(s, keys[n], "{key:"+n+"}")
	}
	return s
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
