# llama engine package: launch logic as a script library

`lib/llama.star` is Potluck's built-in llama.cpp launch logic written as a
Starlark library. Put it in an engine package (`engine.json` `lib` entry)
and a `kind: script` profile loads it with
`load("@llama//llama.star", ...)`.

- `profiles/single.star`: one model on one named node, llama-server
  hosting itself there, driven by the profile's options. This is the
  script twin of a `kind: llama` profile on one node (below).
- `profiles/split.star`: one model split over a fixed, named set of
  nodes in order: llama-server on the first, rpc-server on the others,
  the weights, needs and layer count from the profile's options. This is
  the script twin of a `kind: llama` profile with `force_nodes` and
  `tensor_split` hosted on its first node. `split_test.go` proves its
  launch equal to Go's over the production split shapes.
- `profiles/split3.star`: an example profile that splits a model over
  three nodes (llama-server on the first, rpc-server on the others).
- `tools/twin`: a command-line tool that makes `single.star` and
  `split.star` twins of
  `kind: llama` profiles, proves them equal and swaps the names, a
  batch at a time ([its README](tools/twin/README.md)).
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
- `lib/llama.star` from this folder. It calls `role(files=...)`, so a package
  built from this tree needs scheduler v119.3 (R2) or later: switch the
  image first, and before going back to an older image re-activate or
  re-pin the older package build ([releases](../../../docs/releases.md)).
- `tools/linux-x86_64/llama-fit-params`, the scheduler image's own tool,
  when `--fit-params` is given.

The script only writes the archive. Import is a separate command, and
nothing reaches a node until a profile names the build. The exact
runbook, and what this step (R0) leaves for later, is in
[releases](../../../docs/releases.md) ("After a programs refresh: the llama
engine package"). One later piece is the scheduler's own `llama-server` as a
platform of its own (`scheduler-<tools platform>`, the key script roles on
the scheduler's machine run from; see
[script profiles](../../../docs/script-profiles.md#roles-on-the-schedulers-machine)).
Pack it with `--scheduler-server <file> --scheduler-platform
scheduler-<tools platform>`. Packing it turns nothing on: local launches
are off until the scheduler's operator pins the build in
`LLM_SCHEDULER_LOCAL_ENGINES`. Only roles without device memory run there,
each fitted by that machine's own memory budget (shared with the llama
loads it hosts), so on a small scheduler machine read the memory rule in
that section first.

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
      device_mib: 6841             # the Go plan's device need on that node
      # ready_timeout_s: 435       # optional: left out, the Go formula is used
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
- **Cluster settings.** The script reads them from the configuration's
  `engine_settings.llama` (`engine_settings("llama")`, through the
  library's `cluster_settings`), key by key; a key that is not there takes
  the value of the `CL` table at the top of the script, which holds
  Potluck's defaults. A value of the wrong type (a string for a number, say)
  is refused, naming the key, and so is a value the Go settings refuse: a
  negative `node_host_cache_ram_mib`, `ctx_checkpoints`,
  `checkpoint_near_min_step` or `ctx_checkpoints_device` (0 is allowed for
  each). Other keys under `engine_settings.llama` are
  left for other scripts.
- **`ready_timeout_s`.** Optional. Left out, the twin's timeout is the Go
  path's for its node: `load_timeout_s`, 120 s plus twice the model's
  transfer time over the node's `link_mbs` (its tier's `link_mb_s`; 0,
  unknown, adds nothing), rounded up to a whole second. The model's size
  is `model_bytes`: exact bytes, and for a model stored as several shard
  files (`<base>-00001-of-0000N.gguf`, the library's `shard_names`, a port
  of `gguf.ShardPaths`) every shard the catalog has, as Go counts it. The
  other shards are only looked at (`files.stat`): the plan's files stay
  the one named file, as the Go path sends one model path. Given, it wins.

**Moving a live twin's settings.** A twin made before engine settings has
its cluster settings edited into its copy of `CL` and a `ready_timeout_s`
option copied from Go. Put each of the seven `CL` keys
(`node_host_cache_ram_mib`, `ctx_checkpoints`, `checkpoint_near_min_step`,
`ctx_checkpoints_device`, `host_no_mmap`, `worker_model_dir`,
`host_device_first`; the values are those of the settings of the same
names in `GET /api/config/settings`, with the same types) under
`engine_settings.llama`: export the configuration, add the section, import
it back with `If-Match` ([script-profiles.md](../../../docs/script-profiles.md#engine-settings)
shows the commands). Then replace the profile's script with the
committed `single.star`, whose `CL` is the defaults: the plan stays byte
for byte the same (`single_settings_test.go` shows it for every profile and
settings variant). The `ready_timeout_s` option becomes optional: drop it
to get Go's formula from the node's link speed, or keep it to go on using
the copied figure. Until the script is replaced, the old copy keeps its own
`CL` and the section changes nothing for it; `single_golden_test.go` pins
the plans of the committed script, as it was before engine settings, for
the fixtures. A twin that is loaded keeps its old plan: unload and load it
to start it with the new script and settings.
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
- `timeout_diff_test.go`: `remote_shares` and `load_timeout_s` against
  `instance.RemoteShares` and `LoadTimeoutFor` on every golden placement,
  several link speeds and model sizes in bytes (whole MiB and not).
- `shard_diff_test.go`: `shard_names` against `gguf.ShardPaths`, and
  `model_bytes` and single.star's timeout against the Go path's FileBytes
  and timeout on real models folders, sharded and not, a shard missing.
  Out of it: a folder named like a shard, or a shard that links out of the
  models folder, which Go counts and the catalog does not show.
- `single_settings_test.go`, `single_golden_test.go`: the twin with its
  settings in `engine_settings.llama` renders what Go renders, its default
  timeout is Go's, and the committed script plans as before
  (`testdata/single_plans.golden.json`).
- `server_render_test.go`: llama-server hosted on the scheduler's machine
  (`host: server`). `server_args` gives the role on `fleet.local()`, and
  the scheduler's local launcher renders it (placeholders expanded, the
  program a verified file of the store). The result is compared with the
  Go path's local child (`LaunchArgs`, `ChildEnv`) on every profile,
  variant and placement: the same argv after the program, the same env
  and the same errors.
- `plan_diff_test.go`: whole plans. The Go host and worker launches and
  the script's roles both go through the real agent launch manager
  (`internal/testutil/agentrender`), which compares program, argv and
  environment per node.
- `internal/e2e/script_llama_test.go`: the real scheduler and fake agents
  run a `kind: llama` profile and the same model as a script profile. Each
  node starts the same program with the same arguments and environment
  (worker addresses compared by node, since their ports differ; see below).
  With `requests_live_timings` off, the twin's plain, streamed and
  benchmark requests reach llama-server in the same bytes as the
  `kind: llama` profile's, and the request log reads the answer through
  `USAGE`.
- `wire_test.go`: the proxy side.
  - `REQUEST_DEFAULTS` is empty: `single.star`'s plan has no request
    defaults.
  - `LIVE_TIMINGS` rewrites every request body exactly as the scheduler's
    built-in live-timings rewrite does.
  - `USAGE` reads every recorded answer of `internal/testutil/tailreplay`
    (streamed and not, with and without timings, cached tokens, errors,
    truncated streams) into the same request-log figures as the built-in
    reader. The one exception is noted below.
  - `single.star`'s plans are unchanged from before it used the two, apart
    from the two themselves.
- `draft_test.go`: profiles with speculative decoding (below).

Set `POTLUCK_GOLDEN_PROFILES` to an exported profile file to run the
differential tests over your own profiles as well. Nothing from it is
written anywhere. To see one case of the plan test in full, set
`LLAMA_DIFF_SHOW=<placement>/<profile>/<variant>` (for example
`4-host-node-rpc/plain/configured`) and run it with `-v`: it logs both
paths' program, argv and environment per node.

## The proxy: `REQUEST_DEFAULTS` and `USAGE`

The library exports the two arguments a llama twin passes to `plan()`
(see [script-profiles.md](../../../docs/script-profiles.md#request-defaults-and-usage)).
`single.star` passes both.

- `REQUEST_DEFAULTS = {}`. The library inserts nothing, so with
  `requests_live_timings` off (the default) a twin's requests reach
  llama-server in the same bytes as a `kind: llama` profile's.
- The one difference left: with `requests_live_timings` on, a `kind: llama`
  profile's streamed requests get `"timings_per_token": true` from the
  built-in rewrite, and a twin's do not. That setting belongs to
  `kind: llama`. A script plan's `request_defaults` apply whatever it says,
  benchmark requests included.
- `LIVE_TIMINGS = {"/timings_per_token": True}`, for a profile that wants
  llama-server's timings on every streamed event (a running request then
  shows tokens in and the prefill rate). Pass
  `request_defaults = LIVE_TIMINGS`. A streamed chat or completion request
  without the key then gets it in the same bytes as the built-in rewrite,
  benchmark requests included, and the client sees a `timings` object on
  each event.
- `USAGE` maps each request-log field to where llama-server keeps it:
  usage's token counts first, then `timings` (`prompt_n + cache_n`,
  `predicted_n`, `cache_n`, the rates and the times).

One answer shape reads differently from the built-in reader: a `usage`
object with neither `prompt_tokens` nor `input_tokens`, beside `timings`
with `cache_n` above 0. The built-in reader takes `prompt_n` alone there,
`USAGE` takes `prompt_n + cache_n`. llama-server never sends that shape;
the test names it.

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
- **No load handling yet.** There is no reading of llama-server's load log
  (no load progress, no learned memory figures) and no slot context check.
  The ready timeout is the plan's `ready_timeout_s` (or a role's own),
  fixed when the script runs; `load_timeout_s` sizes it as Go does, from
  the nodes' link speeds, when the script asks for it.

## What the library does not do

The library does not choose nodes. It takes the placement as data.
`placement_from_fleet` is only a simple stand-in for the scheduler's
placer. Memory projections (llama-fit-params) and the GGUF layer count
are also inputs. Cluster settings come from `engine_settings.llama`, with
the script's own table as the fallback: a script cannot read the
scheduler's `defaults` settings themselves.
