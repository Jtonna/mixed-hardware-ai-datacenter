# llama engine package: launch logic as a script library

`lib/llama.star` is Potluck's built-in llama.cpp launch logic written as a
Starlark library. Put it in an engine package (`engine.json` `lib` entry)
and a `kind: script` profile loads it with
`load("@llama//llama.star", ...)`.

- `profiles/single.star`: one model on one named node, llama-server
  hosting itself there, driven by the profile's options. This is the
  script twin of a `kind: llama` profile on one node (below).
- `profiles/split3.star`: an example profile that splits a model over
  three nodes (llama-server on the first, rpc-server on the others).
- `hosted_roles(...)`: the roles of a host on a node and its RPC workers,
  with the argv and environment the agent's own host launch would use.
- Part 1 of the file is `hosted_roles`, `placement_from_fleet` and what
  they call (`split_weights`, `host_launch_args`, ...): what a script can
  use today.
- Part 2 is the rest of the ports of `internal/engine/llama`,
  `internal/llamaflags` and `internal/modelpath` (`build_args`,
  `project_args`, `device_order`, ...): llama on the scheduler's own
  machine and memory projections, which no script role can run yet. They
  are tested and kept for the next steps.

## Putting it in an engine package

This folder is not a package itself (it has no `engine.json`, and Go tests
sit beside `lib/`).

### From the release programs (the production way)

`deploy/scripts/release/llama-engine-package.sh` builds the package from
a release folder (`programs/<release>/`), so that it holds the same bytes
the agents run today:

```sh
deploy/scripts/release/llama-engine-package.sh --fit-params ./llama-fit-params \
    /srv/potluck/programs/<release> llama-<build>.tgz
llm-scheduler engine import llama-<build>.tgz
```

- Engine `llama`. The build is the release's `builds.llama`.
- One platform per platform in `release.json`, under the same key the agent
  of such a node is given (`linux-amd64-vulkan`, `linux-amd64-cuda`). Each
  holds that folder's `llama-server`, `rpc-server` and shared libraries,
  each equal to its `SHA256SUMS` entry.
- `lib/llama.star` from this folder.
- `tools/linux-x86_64/llama-fit-params`, the scheduler image's own tool,
  when `--fit-params` is given.

The script only writes the archive. Import is a separate command, and
nothing reaches a node until a profile names the build. The exact
runbook, and what this step (R0) leaves for later, is in
[releases](../../../docs/releases.md) ("After a programs refresh: the llama
engine package"). One later piece is the scheduler's own `llama-server` as a
platform of its own, which waits for script roles on the scheduler's machine.

### By hand (any build)

Make one from the library and the llama.cpp programs of one build
([engine packages](../../../docs/engine-packages.md)):

```sh
mkdir -p llama-pkg/lib llama-pkg/linux-amd64-vulkan
cp lib/llama.star llama-pkg/lib/
cp <your build>/llama-server <your build>/rpc-server <your build>/*.so* llama-pkg/linux-amd64-vulkan/
llm-scheduler engine manifest llama-pkg --engine llama --build <build> \
    --exec llama-server --exec rpc-server --exec '*.so*'
llm-scheduler engine pack llama-pkg -o llama-<build>.tgz
llm-scheduler engine import llama-<build>.tgz
llm-scheduler engine activate llama <build>
```

Then add a `kind: script` profile whose `script` is
`profiles/split3.star` (or your own). Other platforms of the same build go
in with `engine import --merge`.

## Running one profile as a script twin

A twin is a `kind: script` profile that runs the same model with the same
command as an existing `kind: llama` profile hosted on one node. It lets
the two be compared before one replaces the other. Its `script` is
`profiles/single.star`, and everything about the profile is in its
`options`:

```yaml
profiles:
  example-model--script:
    kind: script
    stage: test
    script: |
      <the contents of profiles/single.star>
    engines:
      llama: <40-character commit> # the engine build, pinned: the full name
    options:
      model: example-model.gguf    # the llama profile's model, ctx, kv_quant, ...
      ctx: 65536
      kv_quant: q4_0
      flash_attn: true
      extra_arg_1: --no-op-offload # the llama profile's extra_args, one per key, in order
      extra_arg_2: -t
      extra_arg_3: "6"
      node: gpu-node-1             # the node's name or id
      device_mib: 6841             # the Go plan's reserved figure there, with nothing learned
      buffers_mib: 6100            # the projection's model + context + compute there
      ready_timeout_s: 435         # the Go load timeout for that placement
```

- **`engines: {llama: <build>}`.** A package made by
  `llama-engine-package.sh` is named by the release's `builds.llama`, the
  full 40-character llama commit, and the twin pins that full name: a short
  commit is not the same build name. `engine list` shows the names the
  store has; a pinned build the store lacks fails the plan as `no build
  "<name>" of engine "llama"` (the script cannot list the store's builds
  itself). While the profile pins a build, the store refuses to remove it.
- **The old `build` option.** Twins made before profile pins set
  `options: {build: <build>}` and still work, but then their library comes
  from llama's active build (below). To move one, put the build under
  `engines: {llama: ...}` and drop the option. A `build` option next to a
  pin must equal it. A twin with neither is refused (`pin the llama
  build: ...`), so it never follows the active build silently.
- **`ram_mib`.** Add it only when the Go plan counts host RAM for this
  placement, so that the twin counts exactly what Go counts.
- **Cluster settings.** Set the `CL` table at the top of the script to the
  live settings of the same names. Every twin made from that copy shares
  them.
- **The pin decides the library and the programs.** For a twin that pins
  build B (`engines: {llama: B}`), `load("@llama//llama.star", ...)` reads
  B's library and `engine("llama")` returns B, whichever build is active.
  Activating another build changes neither, so the twin keeps comparing the
  same package. With only
  the old `build` option, the programs are that build's but the library is
  the active build's, because `load` runs before the script's options are
  read. With no active build that load fails (`no engine "llama"`).

  Activating a llama build changes nothing for `kind: llama` profiles: they
  never use the store.
- **Refusals.** The script never evicts. It refuses the load, with the
  reason, when the node is unknown, cannot run the build, holds another of
  Potluck's instances, or lacks room now. An unknown option or a gap in the
  `extra_arg_<n>` numbers is refused too.

`single_test.go` shows that for every profile of the committed fixtures,
under both settings variants, the launch the script renders on a one-node
placement is the Go host launch: the same program, argv and environment
through the real agent launch manager. The extra arguments stay in order,
and a managed flag given in `extra_args`, once or twice, is handled as Go
handles it.

## Tests

- `lib_diff_test.go`: every library function against its Go counterpart,
  over the golden fixture, `testdata/profiles.json` and many placements.
- `plan_diff_test.go`: whole plans. The Go host and worker launches and
  the script's roles both go through the real agent launch manager
  (`internal/testutil/agentrender`), which compares program, argv and
  environment per node.
- `loadlog_diff_test.go`: `load_log_reduce` against the scheduler's
  `LoadLog`, at every prefix of the engine's fixture logs, its round and
  checkpoint cases and 150 seeded generated logs, with the lines first
  passed through the scheduler's log filter with `LOG_MATCH` (about 200 000
  comparisons, no difference allowed); `self_check`, `learned_need` and an
  `on_ready` run in the script runtime.
- `measurekey_test.go`: `measure_key` over the fixture profiles under
  several names (one key per settings, never the name), FNV-1a against
  Go's, and the twin's need from stored records (the floor, a peak, the
  logged total, a kill, a refusal when the node has no room).
- `internal/e2e/script_llama_test.go`: the real scheduler and fake agents
  run a `kind: llama` profile and the same model as a script profile. Each
  node starts the same program with the same arguments and environment
  (worker addresses compared by node, since their ports differ; see below).

- `draft_test.go`: profiles with speculative decoding (below).

Set `POTLUCK_GOLDEN_PROFILES` to an exported profile file to run the
differential tests over your own profiles as well. Nothing from it is
written anywhere. To see one case of the plan test in full, set
`LLAMA_DIFF_SHOW=<placement>/<profile>/<variant>` (for example
`4-host-node-rpc/plain/configured`) and run it with `-v`: it logs both
paths' program, argv and environment per node.

## Draft models and MTP

A `kind: llama` profile has no field for speculative decoding. It turns it
on through `extra_args` only: a draft model (`-md`, `--spec-draft-model`,
`-ngld`, `-cd`, `-devd`, ...) or the model's own multi-token prediction
head (`--spec-type draft-mtp`, `--spec-draft-n-max`, `-ctkd`, `-ctvd`,
...). The Go path has no launch logic of its own for these flags, and
neither has the library:

- They reach the command line byte for byte and in order, after the
  managed flags, on the host on a node, on the scheduler's machine and in
  the projection (there without the server-only flags). Workers get none
  of them.
- No managed flag takes them: the profile's `kv_quant` still gives one
  `-ctk` and one `-ctv`, beside the draft's own `-ctkd` and `-ctvd`.
- A profile that loads a separate draft model file gets no memory
  projection, on both paths, with the same message.
- `n_layer` (for `host_device_last`) is the model's
  `<arch>.block_count`, MTP blocks included, as the scheduler reads it.

`testdata/profiles.json` has profiles of these shapes (`mtp-*`,
`draft-model-*`). `draft_test.go` checks the rules above on both paths,
and the differential tests compare them like every other profile.

What stays with the scheduler: the memory of the draft (the projection's
draft figures, and the MTP draft context in the load log) is not computed
by the library. A script copies the Go plan's need, as `single.star`
does. A draft model file is not counted, checked or sent by the Go path
either: the host reads it by the path in `extra_args`.

## How it differs from a `kind: llama` profile

What the tests show to be identical is the rendered launch: on every node,
the program, its arguments and its environment, as the agent would start
them. Around that launch, a script profile behaves differently:

- **Ports.** Every role is a generic launch, so it gets a port from the
  agent's engine range (50100-50199), not the fixed worker (50052) and host
  (50061) ports. A firewall that allows only the fixed ports between nodes
  blocks the split: let the serving node reach the engine range of the
  other nodes. `rpc-server` has no authentication, so keep that range
  reachable from the serving node only.
- **The model file goes to every role.** Each worker's agent must be able
  to read the model, and a node whose model source is `push` refuses the
  role. A `kind: llama` worker needs no model file unless
  `worker_model_dir` is on.
- **Load handling.** The load log is read by the library's reducer at
  ready ([below](#measurements)), not by the scheduler while the load
  runs: there is no load progress, no slot context check, and fixed
  ready timeouts (the plan's `ready_timeout_s`, or a role's own) in place
  of load timeouts sized by each node's link speed.

## Measurements

Part 3 of the library reads what a load measured ([script profiles:
measurements](../../../docs/script-profiles.md#measurements)) and plans
with it as the scheduler reserves a `kind: llama` profile
(`reserve.go reservedShares`), node by node. `profiles/single.star` is
the full use; the core of it:

```python
load("@llama//llama.star", "LOG_MATCH", "learned_need", "load_log_on_ready", "log_placement", "peaks_in_use")

on_ready = load_log_on_ready

def plan(req, fleet):
    e = engine("llama")
    n = fleet.node("gpu-node-1")
    args = {"placement": log_placement([{"node": n.id, "endpoint": "", "buffers_mib": 7000}], n.id)}
    m = measured("my-model", n, e)
    need = mem(device_mib = learned_need(7812, m, args, peaks_in_use(CL)))
    ...
    return plan(roles, api = "chat", log_match = LOG_MATCH, measure_key = "my-model", reduce_args = args)
```

Every reader of a stored row is defensive: a row of another version
(results carry `"v": 1`) or shape, a figure of the wrong type, counts as
nothing; the plan goes on with the stated figure and the next load's
reducer warns once that it replaced a result that was not this
library's. A strange row never makes a profile unplaceable.

- `load_log_reduce(lines)`: the devices (`name`, `host`, `model_mib`,
  `kv_mib`, `compute_mib`, first seen first) and `host_mem` (recurrent
  state and context checkpoints) of a llama-server load log, as the
  scheduler's `LoadLog` reads it.
- `log_placement(nodes, host)`: the placement the reducers need, for
  `reduce_args["placement"]`: each node's id, its worker's endpoint
  (`""`: the host node, or the address its role reports), and the
  projected buffers (`buffers_mib`, model + context + compute, what the
  scheduler's self-check compares) and the part of the stated figure
  they make up (`device_mib`, by default the same).
- `logged_by_node(reduced, nodes, host)`: the log's buffers per node and
  kind, as `memfit.go loadPartsByNode` sums them (a worker's devices by
  its endpoint, the rest the host node's) and `selfcheck.go` rounds them.
- `self_check(logged, all_seen, in_force, nodes)`: the scheduler's
  self-check: on any node off by more than max(1 % of the figure in
  force, 32 MiB), the logged figures replace the projected ones on every
  node; a log that does not name every node is not checked.
- `load_log_on_ready(lines, need, info)`: ready to bind as `on_ready`:
  the reduction, and the self-check mark and its figures, kept across
  loads as the scheduler keeps its mark. It warns only when a load
  disagrees with the figures in force, and fails (keeping the last
  result) on a log that names no device or was cut.
- `peaks_in_use(cl)`: whether the scheduler uses stored peaks (the fill
  reserve on: `fill_reserve_kib_per_token` above 0).
- `learned_needs(stated, rows, log_row, args, peaks)` and the one-node
  `learned_need(stated_mib, m, args, peaks)`: per node, the stated figure
  with the logged buffers in place of the projected once the self-check
  is marked, then, with peaks in use and a cycle peak on every node, a
  peak above that whole. The cycle peak (`cycle_peak_mib`) is kept by the
  scheduler's rule: a normal end sets it, other ends only raise it, a
  memory kill clears it. Kills raise nothing (no fit of the scheduler
  uses its kill raise).
- `load_log_on_end(lines, need, info)`: ready to bind as `on_end`: the
  context checkpoints logged after ready, merged with the stored figures
  so that none goes down by itself (`largest_checkpoint_mib` the largest
  ever, `first_checkpoint_mib` the first ever), and the scheduler's
  checkpoint drift warnings (`checkpoint_warnings`) for `args = {"ckpt":
  ..., "parallel": ...}`. Called while the instance serves, with
  `args["live"] = live_args(role, stated_mib, prof, cl, peaks)`, it also
  gives the host role's need now, so the serving instance's reservation
  grows with the checkpoints as the scheduler's does.
- `host_memory_term(prof, cl, ck, m, on_node)`: the host process's
  context checkpoints and prompt cache in MiB, as the scheduler's host
  memory check counts them on the host node (`counted_mib`); a
  checkpoint size the scheduler has no rule for is the largest logged
  (`m.reduced_end`), 0 until one is. `host_memory_raise_mib(prof, cl,
  ck, m)` is what the measured checkpoints add to a need stated before
  they were known.
- `measure_key(prof, pl, cl, model_mib, argv)`: the key to plan with,
  `llama/<model file>/c<ctx>/<hash>`, the hash over what decides the
  memory (model and its file size, ctx, parallel, kv_quant, flash_attn,
  extra_args, the node count, and on more than one node the split and
  device order; from `cl` ctx_checkpoints_device and host_no_mmap; and
  llama-server's arguments, `hosted_args`). It never holds the profile's
  name, so a twin and the profile it later replaces keep the same figures
  through a swap of names, nor the library's version, so a library-only
  release reads the same rows; a library that launches llama-server
  differently starts a new key.

`profiles/single.star` uses all of it, with the options `device_mib`
(the stated figure: the Go plan's reserved total with nothing learned)
and `buffers_mib` (the projected model + context + compute). With the
options `ckpt_family`, `ckpt_cell_mib` and `ckpt_unknown` (the plan
check's `host_memory` of the profile it copies) and host memory
counted, a checkpoint size the scheduler did not know adds the largest
one its loads logged. The policy is compared with the scheduler's own
path in `internal/scheduler/r5_policy_diff_test.go` (the figure reserved
at the next load, per node, after every event) and
`r5_midlife_diff_test.go` (while the instance serves).

**Profiles that share a key share their figures.** Two profiles of the
same load under one key learn together, which is the point, but each
one's loads change what the other plans with: a normal end of either
sets the cycle peak (so a light run of one can lower a peak the other
set, as a light run lowers a `kind: llama` profile's own), and a
heavier run of either raises it for both. Give a profile its own key
(another `measure_key`) when its load differs.

### Switch day

The twin plans from its `device_mib` and `buffers_mib` options, copied
from the Go plan check of the profile it replaces (`POST /api/plan`):
the reserved total of its node with nothing learned (basis `projected`:
projection, host buffers and fill reserve) and the projection's model +
context + compute. What the `kind: llama` profile learned does not move:
its self-check mark comes back on the twin's first load (the same log
gives the same mark), but a stored peak (basis `peak`, only with the
fill reserve on) does not, and the twin's first load reserves the
projected figure until a cycle of its own ends. A kill leaves nothing
to copy: in Go it clears the learned peaks and its raise reaches no fit.
So, just before the swap, read the plan check again; if its basis is
`peak` and the twin must not start below it, set `device_mib` to that
figure for the first loads and back to the projected one after a normal
end. `GET /api/measurements?key=<key>` and the twin's plan check show
the twin's records.

**After a new llama build.** A row is keyed by the digest of the files
the role runs, so re-pinning to a build that only changes the library
keeps everything. A build with other binaries starts new rows: its
peaks carry over (as Go keeps a profile's learned peaks across builds),
its load log and self-check mark start again with its first load, as
Go's projection rows and self-check marks do for a new build.

## What the library does not do

The library does not choose nodes. It takes the placement as data.
`placement_from_fleet` is only a simple stand-in for the scheduler's
placer. Memory projections (llama-fit-params) and the GGUF layer count
are also inputs. Cluster settings are copied into the script as literals,
because a script cannot read them.
