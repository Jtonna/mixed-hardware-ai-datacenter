# llama engine package: launch logic as a script library

`lib/llama.star` is Potluck's built-in llama.cpp launch logic written as a
Starlark library. Put it in an engine package (`engine.json` `lib` entry)
and a `kind: script` profile loads it with
`load("@llama//llama.star", ...)`.

- `profiles/split3.star`: an example profile that splits a model over
  three nodes (llama-server on the first, rpc-server on the others).
- `hosted_roles(...)`: the roles of a host on a node and its RPC workers,
  with the argv and environment the agent's own host launch would use.
- `host_launch_args`, `build_args`, `project_args`, `split_fractions`,
  `device_order` and the rest: ports of the Go functions in
  `internal/engine/llama`, `internal/llamaflags` and `internal/modelpath`.

## Tests

- `lib_diff_test.go`: every library function against its Go counterpart,
  over the golden fixture, `testdata/profiles.json` and many placements.
- `plan_diff_test.go`: whole plans. The Go host and worker launches and
  the script's roles both go through the real agent launch manager
  (`internal/testutil/agentrender`), which compares program, argv and
  environment per node.
- `internal/e2e/script_llama_test.go`: the real scheduler and fake agents
  run a `kind: llama` profile and the same model as a script profile. The
  launches are identical.

Set `POTLUCK_GOLDEN_PROFILES` to an exported profile file to run the
differential tests over your own profiles as well. Nothing from it is
written anywhere.

## What the library does not do

The library does not choose nodes. It takes the placement as data.
`placement_from_fleet` is only a simple stand-in for the scheduler's
placer. Memory projections (llama-fit-params) and the GGUF layer count
are also inputs. Cluster settings are copied into the script as literals,
because a script cannot read them.
