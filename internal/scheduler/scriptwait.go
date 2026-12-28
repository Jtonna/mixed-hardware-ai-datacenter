package scheduler

import (
	"errors"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// scriptWaits: the run ended in wait(msg), the script's "not now" (script
// wait.go). The entry then waits as any request that finds no room does: it
// is held with the script's words, queue_timeout answers it, and the script
// runs again on newer facts after scriptReplan. A plan check reports it as
// queue, as it does for a Go-placed profile that finds no room.
func scriptWaits(err error) (string, bool) {
	var se *script.Error
	if !errors.As(err, &se) || se.Kind != script.KindWait {
		return "", false
	}
	return "the script waits: " + se.Msg, true
}
