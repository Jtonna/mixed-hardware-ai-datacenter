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
- `profiles/group-split.star`: one model split over any free nodes of one
  platform, its host among them or named by the profile, with fixed shares
  and needs per slot ([below](#splitting-over-any-free-nodes-of-a-group)).
- `profiles/split3.star`: an example profile that splits a model over
  three nodes (llama-server on the first, rpc-server on the others).
- `profiles/template.json`: the profile bodies around `single.star` and
  `group-split.star` ([Add a model](#add-a-model)).
- `tools/twin`: the command-line tool that makes the first profile of a
  model, measures its memory figures and tests it
  ([its README](tools/twin/README.md)).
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

## Add a model

With this package in the engine store and the model file in the models folder,
three commands of `tools/twin` make a profile that loads
([step by step](tools/twin/README.md#a-new-model-step-by-step)):

```sh
twin profile new my-model --build <engine build> --model my-model.gguf --ctx 32768 --host <node> --apply
twin figures my-model --apply
twin test my-model --file tests.jsonl --apply
```

By hand, for a shape the tool has no flags for:

1. Take a body of `profiles/template.json` and fill in every `<...>`:
   `one_node` for `single.star`, `group` for `group-split.star`. For
   `split.star`, take `one_node` with that script and its own options
   (`node_1`, `weight_1` ...; the head of each script lists them).
2. Put the script's text in `script`. Its `CL` table holds Potluck's
   defaults; a cluster setting you changed goes into the configuration's
   `engine_settings.llama` (for `split.star`, into its `CL` table).
3. Create it: `POST /api/config/profiles?dry_run=1` with `"id": "<name>"`
   added, then without `dry_run`.
4. Leave the memory figures out (`device_mib` ...): `twin figures <name>
   --apply` writes them. Until then the script refuses every load.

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
command as a `kind: llama` profile hosted on one node did. **Potluck no
longer runs `kind: llama` profiles, and nothing makes new twins:** for a new
model see [Add a model](#add-a-model). This section describes the options of
`profiles/single.star`, which twins and new profiles share, and how a twin's
figures relate to the original's. Everything about the profile is in its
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
  `checkpoint_near_min_step`, `ctx_checkpoints_device`,
  `fill_reserve_kib_per_token`, `device_overhead_mib` or `host_overhead_mib`
  (0 is allowed for each), a `fill_reserve_kib_per_token` above 1024, or a
  `host_overhead_mib` above 16384. That holds for every script whose `CL`
  table has the key. Other keys under `engine_settings.llama` are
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
- **The figures hold for one build's programs.** `device_mib` and the
  buffers are the Go plan's figures for the programs of the build the twin
  was made on, which the twin tool records with the pin
  (`figures_build`, `figures_digests`: the programs' digest per platform).
  `check_figures` (in `lib/llama.star`, called by `single.star` and
  `split.star`) refuses a load whose build runs other programs on the
  node, naming both builds ("make the twin again"), and so does a twin
  without the record. A build that differs only in its library loads.
  A script has no projection of its own to fall back to, so failing
  closed is the only safe answer. **For a llama build change** run `twin
  figures <profile> --build <new build> --apply` for each profile: it
  measures the figures on the new build and moves the pin in one revision
  ([below](#measuring-a-profiles-figures-twin-figures)). Then `twin plan
  --figures` must pass. Profiles on the old pin keep loading on the old build
  meanwhile. (The library's refusal still says "make the twin again (twin
  make ...)": run `twin figures`.)
- **And for one set of inputs.** `figures_for`, when the options have it, is
  a hash of what else the figures depend on:
  - the model's name and size, `ctx`, `parallel`, `kv_quant`, `flash_attn`,
    the platforms, the weights and `n_layer`, and whether the host's device
    memory is system memory;
  - the extra arguments, and the size of every file of the models folder that
    they name (a draft model, a projector, an adapter). There is no list of
    options: any value that is such a file counts, also an alias that merely
    equals a file's name (a needless but safe refusal once that file changes
    its size). At most 256 file lookups are made for a profile. One that has
    `figures_for` and needs more is refused, naming the cap, and so is a
    `twin figures` run on it;
  - what the cluster settings put into the figures: the fill reserve, the
    device checkpoints, `device_overhead_mib`, `host_no_mmap`, the device
    order, and on a shared-memory host `host_overhead_mib` and, for a split,
    the counted host memory. For one node the counted host memory is left
    out, because `single.star` adds it when it plans.

  `figures_for()` in the library refuses a load when one of them changed,
  naming the way out ("run twin figures <profile> --apply"). `twin figures`
  writes the option; without it nothing is checked. The hash does not look
  into the model: for one without context checkpoints a change of
  `ctx_checkpoints_device` (or, in a split, of the counted host memory)
  refuses the load too, though the figures would be the same; a new `twin
  figures` run settles it.

  A script sees a cluster setting in its own `CL` table and in
  `engine_settings.llama`, not in the scheduler's `defaults`. A change there
  alone does not refuse a load, and nothing finds it. Running `twin figures` again does not
  help: it measures with the profile's own table, so with the old value. Put
  the new value in `engine_settings.llama` too (for `split.star`, which does
  not read that: in its `CL` table), then run `twin figures`.
`single_test.go` shows that for every profile of the committed fixtures,
under both settings variants, the launch the script renders on a one-node
placement is the Go host launch: the same program, argv and environment
through the real agent launch manager. The extra arguments stay in order,
and a managed flag given in `extra_args`, once or twice, is handled as Go
handles it.

## Splitting over any free nodes of a group

`profiles/group-split.star` runs rpc-server on K nodes of one platform,
whichever can take a part when the model loads, and llama-server on the node
the profile names or on one more node of that platform. Use it when the
machines of a group are interchangeable. The script names no node: a named
host is in the profile's options, the rest is found by platform.

```yaml
profiles:
  example-9b-split:
    kind: script
    script: |
      <the contents of profiles/group-split.star>
    engines:
      llama: <build>                        # the exact engine build, pinned
    options:
      model: example-9b.gguf                # ctx, kv_quant, flash_attn, extra_arg_<n>:
      ctx: 32768                            # as in single.star
      host: gpu-node-1                      # slot 1: llama-server
      group_platform: linux-amd64-vulkan    # the workers' platform
      workers: 2                            # slots 2 and 3: any two free nodes of it
      weight_1: 20                          # each slot's share of the layers
      weight_2: 40
      weight_3: 40
      device_mib_1: 3900                    # what each slot takes on its node
      device_mib_2: 7200
      device_mib_3: 7000
      n_layer: 48                           # the GGUF block_count
      figures_build: <build>                # the build the needs hold for
      figures_digests: linux-amd64-cuda=<digest>,linux-amd64-vulkan=<digest>
```

1. **Pin the build** and record it: `figures_build` is the pinned build,
   `figures_digests` its programs' digest for the host's platform and the
   group's (`platform_digests` in `GET /api/engines`). A load of other
   programs is refused until the needs are checked again.
2. **Choose the shares.** Give interchangeable workers equal weights. The
   shares are fixed: they never follow the free memory of the day.
3. **State each slot's need.** `device_mib_<n>` is everything the part takes
   on its node, with the room its context needs to grow; the scheduler
   adds no margin of its own to a script's need. For a split that exists as
   a `kind: llama` profile, copy each node's `will_take_mib` from
   `POST /api/plan`. Add `ram_mib_<n>` (all slots or none) where the part
   takes host RAM besides.
4. **To host in the group too,** give `host_from_group: true` instead of
   `host`. Slot 1 keeps its own share and need, and its node is one whose
   agent can host. `figures_digests` then names the group's platform only.
   With `workers: 0` the whole model runs on any one node of the group.
5. **Optional:** `group_shared_memory: true` or `false` narrows the group to
   nodes whose device memory is, or is not, system RAM. `ready_timeout_s`
   replaces the timeout worked out from the model's size and the links.

**Which nodes.** `pick_nodes` in the library takes free members of the group
first, those with room for the slot, in a stable order (tier, then id), so
the same nodes are used again while they are free. When too few are free, it
takes held ones too, as few models as possible, through the scheduler's
normal eviction, which waits for busy ones and evicts only idle ones. It is
never a forced unload. A script cannot see which of them is idle, so a
request may wait for a busy model while another could go. A paused, held
back, excluded or `no_auto` node never gets a part, nor does a full one.

**When the group is short.** With fewer than K nodes that have room, even
without the models on them, the split never shrinks and no part is squeezed
in. The request waits (`fleet.wait`, through the library's `fleet_wait`), with
the shortage as its reason, and the script runs again until enough nodes have
room or `queue_timeout` ends it. A scheduler from before `fleet.wait` refuses
the load at once instead (`503 script refused`, with Retry-After). A group
that can never fill, such as a misspelt platform the build has programs for,
waits the same way: a script cannot tell a missing node from a paused one.
A host that takes no new load is handled as any named node.

**Needs follow observed peaks.** The peak a worker left on any listed node of
the group raises every worker slot whose share is at least that worker's. The
host's slot follows the named host's own peak, or with `host_from_group` the
peak of any listed node that hosted this split. The fill reserve need not be
on. So a node that never ran the part is reserved what the others needed. A
peak never lowers a need, and the load log is not read. A paused node's peaks
are not seen while it is paused.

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
- `group_split_test.go`, `group_host_test.go`: `group-split.star`: which nodes `pick_nodes` takes
  and never takes, the same plan on every pair of free nodes, the needs
  from peaks, the refusals, and its launches against the Go split path's for
  the same shares. `internal/scheduler/groupsplit_test.go` runs it in the
  scheduler: node states, waiting for a busy model, evicting an idle one.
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
- `snapshot_test.go`: placement. It replays the plan snapshots in
  `testdata/snapshots` offline and checks two things. First, the Go
  placement must reproduce every plan in them. Second, `fleet.place` in a
  script profile must get the same nodes, budgets and victims as the Go
  plan (with tight fits off, as in these snapshots; with them on the Go
  path tries the margin first and fleet.place does not): 18 placements
  (4 forced, 14 automatic), a count the test pins,
  with a named list of skips (the profiles whose own instance runs). One
  snapshot is of a busy fleet: its ready instances are loaded again on
  their nodes, in the order they became ready, and used at their last use,
  so plans meet the same instances, idle times and runs in flight (a
  snapshot with a queued or not-ready profile is not replayed). The
  snapshots are synthetic, so this is a self-consistency check, not a
  reproduction of recorded live plans. It becomes one when a snapshot
  recorded from a live fleet is added.

To record a snapshot of a running scheduler:

```
go run ./examples/engines/llama/tools/plan-snapshot --api http://HOST:PORT \
    --out snapshot.json --mapping /private/place/mapping.json
```

- The tool only reads: it calls GET /api/config/export, GET /api/status and
  the plan check, and refuses any other call.
- It writes the snapshot anonymized. It also writes a private mapping,
  which shows what each generic name stands for. The tool refuses to put
  the mapping inside a git checkout.
- A node gets one generic name everywhere, inside profile, benchmark and
  display names, aliases and messages too. The nodes are the status's,
  removed agents included, and those only the configuration names
  (`force_nodes` and the like). The words of a node's name are replaced as
  well: with a node `tower-llm`, `s1-tower-alone` becomes `s1-node-c-alone`.
  A word several nodes share becomes `name-N`.
- Not replaced: common words (`desktop`, `gpu`, `server`; the list is in
  `snapshot/names.go`), numbers, and words under 3 characters. A word of 3
  or 4 characters is replaced only where it stands alone, not inside a
  longer word.
- `--check snapshot.json` lists anything in a snapshot that still looks
  like an address, a MAC, a machine name, an e-mail address or a secret,
  and any field that names nodes with something other than a generic name.
  Give it `--mapping` too: only then can it find a machine word left in a
  profile or benchmark name. The tool runs the same check, with the
  mapping, before it writes, and writes nothing when it finds something.
- `--redact WORD` (repeatable) replaces a word the tool cannot know, such
  as a user name or a machine the scheduler no longer knows, wherever it
  appears. The model root is written as `/models`.
- Read a recording before you commit it. Script source, descriptions and
  messages are free text, and no pattern knows every name.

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
- **The model file goes to every role.** Each worker's agent must be able
  to read the model, and a node whose model source is `push` refuses the
  role. A `kind: llama` worker needs no model file unless
  `worker_model_dir` is on.
- **Load handling.** The load log is read by the library's reducer at
  ready ([below](#measurements)), not by the scheduler while the load
  runs: there is no load progress and no slot context check. The ready
  timeout is the plan's `ready_timeout_s` (or a role's own), fixed when
  the script runs; `load_timeout_s` sizes it as Go does, from the nodes'
  link speeds, when the script asks for it.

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
    m = fleet.measured("my-model", n, e)
    need = mem(device_mib = learned_need(7812, m, args, peaks_in_use(CL), req.profile))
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
- `learned_needs(stated, rows, log_row, args, peaks, reader)` and the
  one-node `learned_need(stated_mib, m, args, peaks, reader)`: per node,
  the stated figure
  with the logged buffers in place of the projected once the self-check
  is marked, then, with peaks in use and a cycle peak on every node, a
  peak above that whole. The cycle peak (`cycle_peak_mib`) is kept by the
  scheduler's rule: a normal end sets it, other ends only raise it, a
  memory kill clears it. Kills raise nothing (no fit of the scheduler
  uses its kill raise). With `reader` (the planning profile,
  `req.profile`), a mark that would lower the figure counts only when
  that profile's own load wrote it (the row's `reduced_by`, set by the
  scheduler): another profile on a shared key can raise this one's
  reservation, never lower it.
- `load_log_on_end(lines, need, info)`: ready to bind as `on_end`: the
  context checkpoints logged after ready, merged with the stored figures
  so that none goes down by itself (`largest_checkpoint_mib` the largest
  ever, `first_checkpoint_mib` the first ever), and the scheduler's
  checkpoint drift warnings (`checkpoint_warnings`) for `args = {"ckpt":
  ..., "parallel": ...}`. Called while the instance serves, with
  `args["live"] = live_args(role, stated_mib, prof, cl, peaks)`, it also
  gives the host role's need now, so the serving instance's reservation
  grows with the checkpoints as the scheduler's does. The largest also
  goes to the record's floor (`llama_largest_checkpoint_mib`), which only
  rises: one oversized checkpoint keeps the term high until the record is
  cleared by hand (docs/script-profiles.md, "Measurements": stop, delete
  the row, start); Go forgets its figure at every restart.
- `host_memory_term(prof, cl, ck, m, on_node)`: the host process's
  context checkpoints and prompt cache in MiB, as the scheduler's host
  memory check counts them on the host node (`counted_mib`); a
  checkpoint size the scheduler has no rule for is the largest logged
  (`m.reduced_end`), 0 until one is. `host_memory_raise_mib(prof, cl,
  ck, m)` is what the measured checkpoints add to a need stated before
  they were known.
- `measure_key(prof, pl, cl, model_size, argv)`: the key to plan with,
  `llama/<model file>/c<ctx>/<hash>`, the hash over what decides the
  memory (model and its size in bytes, every shard's: `model_bytes`, ctx, parallel, kv_quant, flash_attn,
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

How a twin made by an earlier version got its figures; nothing makes new
twins now. The tool copied from the Go plan check of the profile it replaces
(`POST /api/plan`) the figures in force: `device_mib` is the node's
`will_take_mib` and `buffers_mib` (with `buffers_device_mib`) the same
row's model + context + compute buffers, and `ckpt_*` the model's
checkpoint (written whatever `count_host_memory` says now; the twin reads
that setting when it plans). In force matters: once a load's log disagreed
with the projection, Go's total already holds the logged buffers, and so do
the row's buffers. A twin given that total with the projection's own
buffers (as `GET /api/needs` lists them) would find its first log
disagreeing again and replace buffers its total no longer holds: the
figure would move twice, lower when the log was below. With the figures
in force the twin's first log agrees and its need is Go's.

What else the `kind: llama` profile learned does not move: a stored peak
(basis `peak`, only with the fill reserve on) does not, and the twin's
first load reserves the copied figure until a cycle of its own ends. A
kill leaves nothing to copy: in Go it clears the learned peaks and its
raise reaches no fit. So, just before the swap, read the plan check again;
if its basis is `peak` and the twin must not start below it, set
`device_mib` to that figure for the first loads and back to the copied one
after a normal end. `GET /api/measurements?key=<key>` and the twin's plan
check show the twin's records.

**After a new llama build.** A row is keyed by the digest of the files
the role runs, so re-pinning to a build that only changes the library
keeps everything. A build with other binaries starts new rows: its
peaks carry over (as Go keeps a profile's learned peaks across builds),
its load log and self-check mark start again with its first load, as
Go's projection rows and self-check marks do for a new build. The twin's
`device_mib` and buffers are the old build's (and its mark's): `twin figures
<profile> --build <new build> --apply` measures them again with the pin.

## Measuring a load's memory: `probe_needs`

`probe_needs(eng, fleet, prof, cl, pl, terms = {}, n_layer = 0)` gives each
node of `pl` (one or more, hosted on the first) the need the scheduler's
projection pass gives it, without that pass. It runs `llama-fit-params` as a
[probe with helpers](../../../docs/script-profiles.md#probes-with-helpers-asynchronous-probes)
against one `rpc-server` per node and launches nothing itself. It returns
`None` while the probe runs, then `(needs, shares)` in placement order:
`needs[i]["total_mib"]` is the node's device need, `shares[i]` what it is
made of. `profiles/figures.star` uses it (next section).

- The engine package must hold `llama-fit-params` as a tool
  (`--fit-params` when packing), of a build with the JSON output.
- `cl` also needs `device_overhead_mib`, `host_overhead_mib` and
  `margin_measured_mib`.
- `terms` carries what only the scheduler knows today: measured runtime,
  logged buffers, stored peaks, the counted host memory, checkpoints and the
  dequant cell. One left out takes the scheduler's figure for "nothing
  measured".
- A profile the tool cannot project (a second model file, its own `--fit`
  flags) is refused with the scheduler's own reason.

Each step is compared with the Go code: the tool's arguments over every
hosted run of the scheduler's tests, the shares and the needs over every
reservation there, and the result with the plan check's memory rows.

## Measuring a profile's figures: `twin figures`

```sh
twin figures <profile>                          # old and new figures side by side
twin figures <profile> --build <B2> --apply     # measure on B2, write the figures and the pin
```

It measures `device_mib`, the buffers and the checkpoint options of a
profile of `single.star`, `group-split.star` or `split.star`, with the llama
build's own tools and without a `kind: llama` original.

1. The tool writes a temporary profile, `<profile>--figures`: the same
   options, the script `profiles/figures.star`, the pin on the build.
2. It asks for one load of it. The script starts one `rpc-server` per part,
   runs `gguf-facts` and `llama-fit-params`, and ends in `fail()` with the
   figures as its message. **It never gives a plan, so it never loads a
   model.** The request stays in the history as refused.
3. The tool reads the figures from the plan check, removes the temporary
   profile, and with `--apply` writes the options and the pin in the same
   import. A profile changed in the meantime is not written over.

What to know:

- **The package needs both tools:** `--fit-params` and `--gguf-facts` when
  packing ([releases](../../../docs/releases.md)). Its library must be the
  tool's own.
- **It takes free nodes only** and evicts nothing. While a node is taken it
  waits and says why (`--wait`). At most two measurements of one profile,
  and six in all, start in 10 minutes. `queue_timeout` must be longer than
  `worker_start_timeout` + 195 s, as the default is.
- **The tool names the nodes** (`figures_node_1` ... in the temporary
  profile). For a group it takes any free ones, and refuses when the group's
  nodes differ in device kind, or in size by more than 10 %.
- **After a run that died** the temporary profile may be left. It can never
  load a model. The next `twin figures` of any profile removes it, also when
  another version of the tool left it: it is known by its name, `stage:
  test` and the first line of its script. While a request for it is still
  queued (at most `queue_timeout`), it stays: a run for the same profile
  stops and says so, a run for another profile goes on and notes it. Run
  the tool again when that request has ended. Until then `/v1/models` lists it,
  and a client that names it gets a refusal; at worst that request starts
  the measuring `rpc-server`s once more, on free nodes only.
- **Not for a profile with a second model file.** `twin figures` cannot
  measure one whose extra arguments load a draft model, a projector or an
  adapter: the projection refuses those options. For such a profile the file
  sizes in `figures_for` are only prepared.
- **`ram_mib` is not touched.** The answer shows what the llama-server
  process is projected to take (`host_process_mib`) beside what the options
  state.
- **A part takes `device_overhead_mib` (128)** for the driver's own memory,
  where a figure copied from a Go plan has the measured one.
- **A figure does not go down for the same load.** Where a part's old need is
  higher than the measured one, and the build's programs and the inputs are
  the same as far as the options record them, the higher one stays and the
  output says "stays"; the buffers of a single node stay with it. After a
  change of programs or inputs the measured need is written, and the output
  says "goes DOWN by <n> MiB" with both values. To take the lower one all the
  same, remove the old `device_mib` option first.

The code is in `figures/`; `tools/twin` only reads the flags and prints.

## The saved answers

What the scheduler's own llama code answers for this library's functions and
plans is saved as test data, so that it stays checked without that code:
`internal/testutil/llamalib/testdata/answers-*.json.gz` (each distinct call
of the comparison tests) and `testdata/saved_plans.json.gz` (one in seven of
the compared plans). `answers-planner.json.gz` is fixed: no run writes it.
For the others, after a wanted change of an answer, or for new cases,
write them again; nothing is written unless every comparison passes:

```sh
go test ./examples/engines/llama ./internal/scheduler ./internal/fitparams -args -update-library-answers
```

## What the library does not do

The library does not choose nodes. It takes the placement as data.
`placement_from_fleet` is only a simple stand-in for the scheduler's
placer. Memory projections (llama-fit-params) and the GGUF layer count
are also inputs. Cluster settings come from `engine_settings.llama`, with
the script's own table as the fallback: a script cannot read the
scheduler's `defaults` settings themselves.
