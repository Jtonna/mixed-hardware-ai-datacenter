// Package llama holds an example llama.cpp engine package's script library
// (lib/llama.star) and its tests. The library is Potluck's built-in llama
// launch logic (internal/engine/llama, the host and worker launch of
// scheduler/hostnode.go and agent/launch) written as a profile script
// library; the tests compare it with that Go code:
//
//   - lib_diff_test.go: every library function against its Go original
//     (command line, environment, device order, split, projections, host
//     launch arguments) over every profile of the fixtures and, with
//     POTLUCK_GOLDEN_PROFILES set, of a configuration export.
//   - plan_diff_test.go: a kind: script profile using the library against
//     a kind: llama profile hosted on a node: both run through the real
//     agent launch manager, and the programs, argv and environment it would
//     start on each node must be identical.
//   - snapshot_test.go: plan snapshots (package snapshot, recorded with
//     tools/plan-snapshot) replayed offline (snapshot/replay): the Go
//     placement must reproduce every recorded plan, and fleet.place in a
//     script profile must get the Go plan's nodes and budgets.
//   - draft_test.go: profiles with a draft model or MTP in extra_args: the
//     flags reach every command line byte for byte and in order, on both
//     paths, and no managed flag takes them.
//
// Nothing here is used by Potluck itself.
package llama
