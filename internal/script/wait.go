package script

import "go.starlark.net/starlark"

// wait(msg): the script's "not now". The run ends without a plan, as with
// fail, but the load is not refused: the request waits in its queue, as a
// request for a profile placed by Go waits while the fleet has no room,
// and the script runs again on newer facts (until queue_timeout answers
// it). A script says it when fleet.place answers no_fit or
// forced_unavailable (memory frees, a forced node comes back), as Go queues
// then; exceeds_capacity is a fail: no wait helps.
func wait(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var msg string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &msg); err != nil {
		return nil, invalidf("%v", err)
	}
	return nil, &waitError{msg: msg}
}

type waitError struct{ msg string }

func (e *waitError) Error() string { return e.msg }
