// Package llama holds an example llama.cpp engine package's script library
// (lib/llama.star) and its tests. The library is what Potluck's own Go code
// once did to run llama profiles, written for profile scripts. That Go code
// is gone; its answers are kept in testdata/go-answers and the tests hold
// the library to them (go_answers_test.go):
//
//   - lib_diff_test.go: every library function (command line, environment,
//     device order, split, projections, host launch arguments) over every
//     profile of testdata/cases.json and every placement of cases_test.go.
//   - plan_diff_test.go: a kind: script profile using the library, run
//     through the real agent launch manager: the programs, argv and
//     environment it would start on each node must be what the Go code
//     started there. single_test.go, split_test.go, group_split_test.go and
//     group_host_test.go do the same for the scripts in profiles/.
//   - draft_test.go: profiles with a draft model or MTP in extra_args: the
//     flags reach every command line byte for byte and in order, and no
//     managed flag takes them.
//
// Nothing here is used by Potluck itself.
package llama
