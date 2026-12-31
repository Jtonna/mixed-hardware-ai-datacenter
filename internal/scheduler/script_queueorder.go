package scheduler

import "time"

// The order of waiting script loads (see #117). An entry is judged on its
// script's last answer, which can be up to scriptReplan old. When a hold ends
// or a node comes free between two runs, a younger entry whose answer is newer,
// or names the node, would take it first. So before an entry starts or claims,
// the scripts of the older entries run again, once, on the facts of now; the
// entry goes on when none of them could use them.

// olderScriptsFirst reports whether e, which could start or claim now, waits
// for the script of an older entry. It asks each older entry once per time e
// gets its chance, so an older entry that still waits does not keep e back.
// turn is when this chance began (zero: now); it is kept in e.turnAt while e
// waits.
func (c *schedCore) olderScriptsFirst(e *entry, turn time.Time) bool {
	if turn.IsZero() {
		turn = c.now
	}
	wait := false
	for _, o := range c.orderedEntries() {
		if o == e {
			break
		}
		r := o.script
		if r == nil || o.claimed() || len(o.waiters) == 0 || c.insts[o.prof.Name] != nil || c.meas.endPending[o.prof.Name] > 0 {
			continue // no script load that is waiting for a place
		}
		if !r.from.Before(turn) && !r.running {
			continue // it answered on the facts of now, and still waits
		}
		wait = true
		if !r.running {
			r.at = timeZero // older than scriptReplan: run it again
			c.scriptPlan(o)
		}
	}
	if wait {
		e.turnAt = turn
	}
	return wait
}
