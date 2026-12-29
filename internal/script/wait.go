package script

import "go.starlark.net/starlark"

// fleet.wait(msg): the script's "not now" without a node to name. It ends the run
// as naming a node that takes no new load now does (a KindNotNow error,
// with Node ""), and the scheduler answers it on the same path: the request
// waits, held with msg, the script runs again on newer facts (at least
// every 5 s), and queue_timeout answers it. A script says it when
// fleet.place answers no_fit or forced_unavailable (memory frees, a node
// comes back), as Go queues then; exceeds_capacity is a fail: no wait helps.
func wait(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var msg string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &msg); err != nil {
		return nil, invalidf("%v", err)
	}
	return nil, &notNowError{msg: msg}
}
