package bench

import "time"

// The stored result of a load phase's cold option. This version does not empty
// file caches: a stored definition that asks for it runs, and the phase result
// says that it was not verified, and why. The other fields are those of runs an
// older version made.

// ColdFigures are the file and cache figures of one machine in a cold block.
type ColdFigures struct {
	FileBytes    int64  `json:"file_bytes"`
	CachedBefore int64  `json:"cached_before"`
	CachedAfter  int64  `json:"cached_after"`
	Error        string `json:"error,omitempty"`
}

// ColdNode is one node of a cold block.
type ColdNode struct {
	Node string `json:"node"`
	ID   string `json:"id"`
	ColdFigures
}

// ColdResult is the cold block of a load phase: whether the load could be
// made cold. Verified is true only when the scheduler's machine and every
// node the load used ended with under 1 % of the model file cached; Reason
// says why not.
type ColdResult struct {
	Requested bool         `json:"requested"`
	Verified  bool         `json:"verified"`
	Reason    string       `json:"reason,omitempty"`
	Local     *ColdFigures `json:"local,omitempty"`
	Nodes     []ColdNode   `json:"nodes"`
}

// coldNotDone is the reason of every cold block this version stores.
const coldNotDone = "this version does not empty file caches"

// DefaultUnloadGrace is ManagerOptions.UnloadGrace's default.
const DefaultUnloadGrace = 3 * time.Second

func orWord(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
