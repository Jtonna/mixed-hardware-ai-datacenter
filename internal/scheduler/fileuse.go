package scheduler

import (
	"context"
	"slices"
)

// QueuedFiles is, for each queued request's script plan, the catalog files
// the plan names, by profile. An instance's are in its status
// (InstanceStatus.Script.Files). A model file delete reads both.
func (s *Scheduler) QueuedFiles(ctx context.Context) (map[string][]string, error) {
	return askRead(s, ctx, "files of queued plans", func(c *schedCore) map[string][]string { return c.queuedFiles() })
}

func (c *schedCore) queuedFiles() map[string][]string {
	out := map[string][]string{}
	for name, e := range c.entries {
		if e != nil && e.script != nil && e.script.plan != nil {
			out[name] = slices.Clone(e.script.plan.Files)
		}
	}
	return out
}
