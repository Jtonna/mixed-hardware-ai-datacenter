# twin: move kind: llama profiles to script profiles, a batch at a time

`twin` makes a script twin `P--script` of a `kind: llama` profile `P`,
proves the two equal, and then swaps their names in one config import.
After the swap, `P` runs the twin's body and the old body stays as
`P--llama` (stage test), which is the way back.

- It talks only to the scheduler API at `--api` (default
  `http://127.0.0.1:3122`), over the fixed list of routes that `twin help`
  prints. The code refuses any other route.
- It changes nothing without `--apply`. Without it, `make`, `swap` and
  `unswap` run a dry-run import.
- The API key comes from `$POTLUCK_API_KEY` or `--key-file`.
- It is not part of the scheduler or the agent: neither binary links it.

Build it with `go build ./examples/engines/llama/tools/twin`.

## What a twin is

`make` writes `P--script` as `kind: script`, stage `test`, pinned to the
llama engine build `--build` (`engines: {llama: <build>}`). Its script
depends on how `P` is placed:
- a profile forced to one node gets `profiles/single.star`;
- an automatic placement (no `force_nodes`) and a forced split get
  `profiles/group-split.star`, a *group twin*: any free nodes of a
  platform take the parts ("Group twins", below);
- an automatic placement that Go puts on one node with its own GPU gets
  `profiles/single.star` on that node: the twin names it, where Go would
  choose at every load;
- a forced split whose workers are on nodes of different platforms, with a
  `tensor_split` and hosted on its first node (`host: node`), gets
  `profiles/split.star`. llama-server runs on the first node and
  rpc-server on the others, in the forced order.

Each script has its CL table set to the settings in force
(`GET /api/config/settings`), written by `cltable`:
- The keys are the script's own CL table, in its order. The tool keeps no
  list of keys.
- `make` refuses, naming the key:
  - a cluster setting that the script reads, or that the library code it
    reaches reads, when the table lacks it;
  - a table key that nothing reads;
  - a key the settings do not have, in the table or read by that code. A
    key the code computes itself would be named in `computedKeys`
    (`cltable`); today there is none;
  - a value of another type than the table's default.
- "Reads" means `_opt(cl, "<key>", ...)`, `cl.get`, `_dict(cl).get` or
  `cl[...]`, including keys bound by a comprehension over a list of
  strings. "The library code it reaches" means the library's top-level
  statements, the functions the script loads, and every library function
  those name, to the end. A computed key is refused.
- Any other use of the table is refused too, naming the line, because a
  read there would not be seen: another name for it (`c = dict(cl)`,
  `g = cl.get`), a loop over it, a write, a keyword argument, a function
  that takes it as a parameter not named `cl`, or code of a second `.star`
  module. Write new library code with `cl` passed on by position as `cl`.
- The library read is the one the tool is built with
  (`examples/engines/llama/lib/llama.star` at the tool's commit). The twin
  runs the copy in the build it pins, so the two must be the same file:
  `GET /api/engines/llama/{build}` gives the sha256 of the build's copy,
  and `make`, `plan`, `compare`, `record`, `test` and `swap` refuse, naming both
  digests, when it is not the tool's. Build the tool and the engine
  package from the same commit. For a twin pinned to an older library, use
  the tool of that library's commit, or make the twin again on a build of
  this one. `unswap` is not held back: it only notes that the plans were
  not compared.

The table a `single.star` twin runs on is its CL table with
`engine_settings.llama` laid over it key by key (the library's
`cluster_settings`). A `split.star` twin runs on its CL table as it is:
that script does not read the engine settings. The tool sees which of the
two a script does, reads the engine settings from the same export as the
profiles, and compares that effective table with the settings, never the
CL table alone:
- `make` refuses a twin when an engine setting lays another value, or a
  value of another type, over a key of its table;
- the checks below report it as a difference: "engine_settings.llama sets
  it over the twin's table". An engine setting equal to the setting, or
  one the table does not hold, changes nothing.

The table is frozen at make time. When a setting changes on live, Go
follows it and the twin does not. So these fail parity while the twin's
effective table is not the settings now:
- `twin plan`, which also covers swap's recheck and the drift check after
  the swap;
- `twin compare`, on both counts: the check each capture of a twin
  records when it is made, and the same check made again now. It reads the
  configuration for that, so give it `--api` and the key like the other
  commands. A capture of a twin without a check (made by an older tool) is
  a difference: capture it again;
- `record`, which makes the check now too and refuses, whatever its input
  files say.

Make the twin again after a settings change.

Its options come from `P` and from P's Go plan:

| Twin option | From |
|---|---|
| model, ctx, parallel, kv_quant, flash_attn | the profile (only the ones it sets) |
| extra_arg_1 ... extra_arg_N | extra_args, byte for byte, in order |
| node (single) | force_nodes[0] (the node id) |
| device_mib (single) | the Go plan's `will_take_mib` on that node |
| buffers_mib, buffers_device_mib (single) | the Go plan row's buffers in force: `projected_model_mib + projected_context_mib + projected_compute_mib`, which are the logged figures once a load's log disagreed with the projection (`memory.projection.self_check: failed`); buffers_device_mib is the device figure a logged one replaces (`projected_self_mib`, else the buffers, less `projected_output_mib`; the logged buffers themselves when marked). Left out, with a note, when the row is not projected; then `swap` refuses the twin. A draft model (`-md`) is refused: its buffers are not in the rows |
| ckpt_family, ckpt_cell_mib, ckpt_unknown (single) | the Go plan's `host_memory` (family, cell_mib, size_unknown), always, whatever `count_host_memory` says now: the twin reads that setting when it plans. A size the scheduler read from a log this run is written as unknown (Go forgets it at a restart; the twin learns it from its own loads) |
| node_1 ... node_N (split) | force_nodes, in order, the host first |
| weight_1 ... weight_N (split) | tensor_split, in the same order |
| device_mib_1 ... device_mib_N (split) | the Go plan's `will_take_mib` per node |
| n_layer (split) | `--n-layer P=<GGUF block_count>`; 0 when the host's share is above one half (any layer count gives the same device order then) |
| host_from_group (group) | true when the Go plan's host is of the workers' kind: a shared-memory node of their platform |
| host (group) | otherwise: the Go plan's host, by its node id |
| group_platform, group_shared_memory (group) | the platform of the Go plan's workers (`GET /api/nodes`), and whether their device memory is system RAM |
| workers (group) | the Go plan's nodes (its memory rows) less the host; 0 when it uses one |
| weight_1 ... weight_N (group) | forced nodes: tensor_split, the host's weight moved to the front with its node. Automatic: the split of the projection run the Go plan names (below) |
| ram_mib (single), ram_mib_1 ... ram_mib_N (group) | only when Go chooses the host at load and the plan's host has device memory of its own: the system RAM Go wants free there before it lets it host. That is the host line of the projection run (the part read from the mapped file at most `host_lazy_resident_mib`), `host_overhead_mib` and a reserve of 4096 MiB. More with `--host-ram P=<MiB>`, which is required for a draft in the model (`--spec-type draft-...`) or a context kept in host memory: their part of the figure is in no route |
| device_mib_1 ... device_mib_N (group) | the Go plan's `will_take_mib` of each part |
| n_layer (group) | as for a split |
| ready_timeout_s | load_timeout, or `--ready-timeout P=<s>` (see below) |

- `ttl` and `stall_timeout` are copied onto the twin.
- `aliases`, `display_name` and `description` belong to the name and move
  at the swap.
- `needs_mib` is not carried: the Go plan's figure stands in for it.
- split.star names the host's device last only when the host's agent
  advertises `host_device_last`. It reads the agent's capabilities from
  the node, the same gate Go uses.

### Group twins

A group twin copies the *shape* of the Go plan at make time: how many
nodes, each part's share and need, and the kind of host. It does not copy
which nodes. At each load the script picks free nodes of the platform for
the parts, for the host's too when the Go plan's host is of the same kind;
a host with its own GPU stays the named one.
- The nodes, their order and their needs come from the plan's memory rows,
  the host first. The plan's `placement` is the placer's answer from before
  the host is chosen: the host may stand anywhere in it or be missing, and
  it may hold more nodes than the load uses.
- The plan of a `kind: llama` profile does not say how the layers are
  split. For an automatic placement the plan names the projection run its
  needs come from (`memory.projection.measured_at`), and `GET /api/needs`
  lists that run with its command line: its `--tensor-split` is the split
  the load will use. The run must be of the plan's model and context and
  have the plan's figures, device by device. Its node names are not
  compared: a run is kept by device kind and may be of other nodes.
- How the layers are split is not compared after `make`: "plan parity not
  required (owner's rule)". The weights are Go's split when the twin was
  made, and the model's one live test per host platform is their proof.
  `test` and `swap` keep the twin's own weights when Go would split
  otherwise now, and still want equal needs. `make --refresh` writes Go's
  weights now together with the needs Go states for them.
- `twin plan` compares part by part: the worker count, and for each part
  its platform, shared memory and need. The host is compared by
  name when the twin names it, by kind otherwise. The ids of the group's
  nodes are not compared, but no node may be used twice.
- The need a part states is Go's, exactly. What it reserves may be more:
  the script raises it to the highest peak of any node of the group, where
  Go reads the peaks of the nodes it picked. It only goes up and there is
  no cap, so `twin plan` and `swap` print it for each part: the need
  reserved, the need stated and the difference. A need below Go's is a
  difference.
- The launch is compared for every part: the host's command line with its
  `--rpc`, `--device` and `--tensor-split` (Go's command line for the
  twin's weights), and each worker's.
- When Go's automatic placement changes its shape (another node count,
  other needs), `twin plan` shows it and `swap` refuses: remove the twin
  and make it again.
- `max_nodes` is met by the copied shape. `allow_tiers` is refused: a
  group is a platform, not a list of tiers.

`make` refuses a profile, naming the reason, when the scripts cannot run
it the way Go does:
- `host: server`, or a Go plan hosted by the scheduler's machine: no
  script places a role there. Name a node as the host in the profile, or
  keep it `kind: llama`;
- a profile that needs more than 5 nodes of a group (a named host beside
  them is not counted): it stays `kind: llama` until its
  owner decides on a smaller shape;
- for a group twin: workers of more than one kind in an automatic
  placement, a node whose platform or device `GET /api/nodes` does not
  give, a host whose agent cannot host (`host_launch`), a forced split
  without one `tensor_split` weight per node, and an automatic placement
  whose projection run is not listed or is not the plan's;
- a split over workers of different platforms with an empty host word: Go
  chooses the host at load time among the forced nodes (`hostauto.go`
  chooseHostAs). That choice needs figures no script can see yet:
  - each node's memory rows when it hosts;
  - host RAM on a discrete GPU;
  - the fallback hosts.

  A twin would fix one choice and lose Go's fallback;
- such a split without one `tensor_split` weight per node: Go then splits
  by budgets or the steady split, which is live state;
- `max_nodes` (but in a group twin or an automatic placement), `allow_tiers`, `host_device_first`, `load_stall_timeout`,
  `ctx_above_trained` or any other setting it does not know;
- a draft model (`-md`) in a group twin: its buffers are in Go's self-check
  but not in the memory rows;
- a host RAM figure that no route gives whole, without `--host-ram`;
- `margin_refuses` on: Go then keeps a margin above `will_take_mib`, and a
  script does not (`plan`, `test` and `swap` refuse it too);
- a Go plan without a projection. The refusal names the call that makes
  one, which loads nothing: `POST /api/projection` with
  `{"model": "<profile>"}`. It answers 200 even when it can make none: read
  `result`;
- a generated profile;
- a Go plan that is not `start`, that evicts, or that is not hosted on the
  first of its nodes (for forced nodes: all of them, in order);
- a Go plan ctx that differs from the profile's (a trained-context cap);
- host memory counted by Go (`count_host_memory`), but for a group twin
  hosted on a shared-memory node, where the term is in the host's need, and
  only when its size is known;
- a split whose host share is at most one half, given without
  `--n-layer`;
- a `P--script` that exists with another body;
- a profile that is already swapped.

One refusal stops the whole batch: nothing is imported.

**The load timeout.** Go computes a load timeout as 120 s + 2 × file bytes
× share / link speed. No route on the list gives the file size, so the
tool cannot compute it. For a profile without `load_timeout`, compute it
once and pass `--ready-timeout P=<seconds>`.

**The needs are a snapshot.** The device needs are Go's figures at make
time. Go's figures can move on later: a load learns a higher need, a kill
raises one, or a setting or the build changes.
- `twin plan` compares them again, and `swap` runs the same comparison
  itself just before its import.
- After the swap, `twin plan --profiles P` compares `P--llama`'s Go plan
  with P's. That is the drift check.
- `swap` refuses a twin with a role on a shared-memory node unless its
  script loads the library's learned-need function (`learned_need`, step
  R5) and every node option has its buffers (`buffers_mib`, or
  `buffers_mib_N` for `node_N`, above 0), or `--accept-static-needs` names
  that profile. Without them the twin keeps its copied figures, where Go
  plans with what its loads log (the self-check) and, with the fill
  reserve on, the peaks its nodes give up; a load that takes more than
  copied is then reserved too little. (A kill for memory raises nothing on
  either path.) Make a twin of before this check again with `make`. Name a
  profile there only with the release reviewer's agreement for that
  profile: the flag takes names (`--accept-static-needs alpha,beta`), never
  the whole batch. The script is parsed: a `load` of `learned_need` in a
  comment does not count. A group twin passes without buffers: it names no
  nodes, and `group-split.star` raises every part to the peaks of the
  group. That holds for the script as `make` writes it only (any CL
  table): a group twin with an edited script is refused.
- `swap` refuses every `split.star` twin while the fill reserve is on
  (`fill_reserve_kib_per_token` above 0, as `engine_settings.llama` lays it
  over the cluster settings, or in the cluster settings themselves, which
  Go reads). Go then raises each node's reservation to the peaks it
  observed, and `split.star` has no code for that: the twin would keep its
  copied `device_mib_N`, on shared and dedicated memory alike, and the
  plans would still compare equal until a peak moved Go's. No flag lifts
  this, `--accept-static-needs` included. It holds until `split.star` has
  the peak code; until then such a profile stays `kind: llama`.
- `device_mib` and the buffers are a snapshot of the build's projection,
  and of the mark a disagreeing log left on it, so they hold for that
  build's programs only. `make` records the build and its programs'
  digest per platform with the pin (`figures_build`, `figures_digests`,
  read from `GET /api/engines`). `single.star` and `split.star` refuse a
  load whose build runs other programs on a node of the twin: "the
  twin's figures were made for build X (...), this load uses build Y
  (...): make the twin again". A build that differs only in its library
  (a `-lib` build) runs the same programs and loads. A twin made before
  the record refuses the same way. The refusal is the guard: a twin never
  reserves an old build's figures for new programs.

**A llama build change: the scheduler's llama first, then `make
--refresh`.** The figures `make` copies are the Go plan's, and Go projects
with the scheduler's own llama programs (`memory.projection.llama_build`),
not with the package a twin pins. So `make` (and `make --refresh`) refuse
unless the plan was projected with the llama of `--build`: "the scheduler
projects with llama build X; figures for build Y (llama Y) cannot be made
yet". The comparison is by name, because the plan names no digest of the
programs it projected with: the llama commit a package build is named
after (`builds.llama`, a library release's `-lib<commit>` cut off, which
the package script checks every program against) against the
projection's commit, one a prefix of the other.

The order (releases.md, "llama build change"):
1. import the new package build B2; activate nothing;
2. move the scheduler's llama programs to B2's llama (`stage-llama.sh`,
   `switch.sh`);
3. `make --refresh --profiles ... --build B2`, a dry run, then
   `--apply`: for each twin, swapped (P, from P--llama's plan) or not
   (P--script, from P's), it rewrites only the figures (a group twin's
   weights with them), `figures_build`, `figures_digests` and the pin, in
   one configuration import. It refuses
   when anything else would change (the script and its CL table, the
   model, the arguments): unswap, remove the twin, `make`, prove and swap
   again;
4. `plan --figures` exits 0 (it exits 1 and names every twin whose
   recorded build is not the build it would launch: its pin, else
   `--build`, else the active one). Before the swap a twin's name is
   P--script: `--figures --profiles P` says so and exits 1;
5. then B2 may become active, and B1 be removed once nothing pins it.

**Or measure them: `twin figures`.** `twin figures P --build B2` measures
one profile's figures on B2 with B2's own tools, and with `--apply` writes
them, `figures_for` and the pin. It needs no `kind: llama` original, no Go
plan and none of the order above ([how it works](../../README.md#measuring-a-profiles-figures-twin-figures)).
It exits 0 with the figures as JSON, and 1 with the reason; the profile is
then as it was.

- A profile whose script is from before `figures_for` gets its figures
  without that option (it would refuse an unknown one), and a note.
- `make --refresh` refuses such a twin, as after every change of the
  scripts: "the script would change too". `twin figures` works on it.

Between 2 and 3 every twin still pinned to B1 loads on B1 with B1's
figures (the record matches what it launches), as long as B1 stays in the
store, and the store refuses to remove a pinned build. A twin re-pinned by
hand without step 3 refuses its loads (a clean 503 per profile, never a
reservation too small).

## Which profiles can have a twin

This table counts the production shapes from a survey of the 70 `kind:
llama` profiles that are not at stage test (28 Dec 2026). The last column
is the step a shape still needs before the tool can twin it.

| Shape | Profiles | Script | Needs |
|---|---|---|---|
| one forced node, `host: node` | 0 | single.star | nothing: today |
| forced split, a forced node hosts, workers of one kind | 8 with the next row | group-split.star | nothing: today, up to 5 nodes |
| forced split with tensor_split, workers of different platforms | with the row above | split.star | `host: node` |
| forced split, no node can host now (the scheduler's machine hosts) | 1 | (refused) | a named host in the profile |
| `host: server`, forced nodes (a tensor_split when two or more) | 8 | (refused) | a named host in the profile |
| `host: server`, no forced nodes | 1 | (refused) | a named host in the profile |
| automatic placement, a node hosts | 34 | group-split.star, or single.star on a node with its own GPU | nothing: today, up to 5 nodes |
| automatic placement, no node has room to host | 4 | (refused) | a named host in the profile |
| automatic placement, queued for a projection of its hosted layout | 3 | (refused until it starts) | a plan that starts |
| forces a node that is offline | 11 | (refused) | cannot be proven while the node is offline |

Three of the `host: server` profiles with forced nodes were queued at the
survey, because the scheduler's machine was switched off. `make` needs a
Go plan that starts.

Every one of the 70 profiles has a role on a shared-memory node. The swap
therefore needs the library's learned needs (R5) or the profile named in
`--accept-static-needs`, and for a `split.star` twin the fill reserve off
as well. Group twins need neither.

## Two ways to a swap

| | `swap --model-test F` | `swap --record F` |
|---|---|---|
| Live proof | one passed `twin test` per model file, llama build and platform | six proofs per profile ("The proof", below) |
| For | one-node twins | any twin |
| Checked for every profile, without a load | everything in "What is checked without a load" | the plans, the settings table and the library |

`swap` takes one of the two files, never both.

## The model test

`twin test P --file F --apply` tests the model file of `P` on the llama
build `P--script` pins:

1. It makes every check that needs no load (next section). One that fails
   stops it here.
2. It refuses when something is loaded on the twin's node, or when
   anything is queued. It never evicts and does not wait for the node: run
   it again when the node is free.
3. It loads `P--script` and sends one message, the same for every model.
   The request holds the model, the message, `stream: false` and
   `max_tokens` 4096, and no sampling field.
4. The answer must end with `finish_reason` `stop`, name the word the
   message asks for, have at least 3 words, and not repeat one word for
   more than half of its length.
5. It unloads its own instance ("Nothing stays loaded", below).
6. In the scheduler's event history (`GET /api/history`) the load must
   have finished `ready` on the nodes of the plan and have been unloaded
   by this test, ending normally, with no warning or error event for that
   instance, but for one ("A learned need", below). A scheduler that keeps no history is refused before the load.
7. The twin, the build's programs and library, and the model file must not
   have changed during the test.

It adds one line to F, passed or not, and exits 1 when it did not pass. A
test stopped before its load adds no line. Read the answer too: the tool
prints it, and it only checks what step 4 says.

| Field of a line | What it holds |
|---|---|
| `format` | `twin-model-test/1` |
| `twin`, `at`, `revision` | the profile loaded, when, and the configuration revision |
| `model` | `file`, `size_bytes`, `modified_ms` |
| `build`, `programs` | the llama build, and its programs' digest per platform |
| `platform` | the platform of the node it ran on |
| `library_sha256` | the library of the tool, which is the build's |
| `twin_sha256` | the twin's body |
| `nodes`, `instance` | where the plan put it, and the instance loaded |
| `answer` | `content`, `finish_reason`, `completion_tokens`, `decode_tok_per_s` |
| `learned` | only when the load taught the twin a higher need: `node`, `build`, `logged_mib`, `projected_mib`, `replaced_mib`, `delta_mib` and the `event` |
| `pass`, `why` | the verdict, and every reason it did not pass |

`swap --model-test F` uses the newest line of a profile's model file,
build and platform. The line must have passed. It stops counting when the
build, its programs, the library, or the model file changes: test again
then.

- **Another platform is refused.** The build has other programs there, and
  the test did not run them. Test one profile of the model per platform.
- **Another node of the same platform is a warning.** The swap prints the
  tested node and platform for each profile, and a `WARNING` line for one
  planned on another node: its first load is the first there. A twin whose
  host may be any node of the group gets no such line.
- **A model tested on one node only is a warning for its group twins with
  workers**: no rpc-server ran in that test. Test the widest twin of the
  model instead: it covers the others without a warning.
- For a group twin the platform is the host's.

### A learned need

After a load, the script compares the buffers in the load log with the
projected ones. When they differ by more than the tolerance it plans its
next loads with the logged figure, as Go does for a `kind: llama` profile,
and the scheduler records a `learnedNeed` warning. The built-in profile
has not loaded, so it keeps the projection, and from then on the twin
needs more than Go. For a `single.star` twin that is a note:

- `test` passes when the warning is this event of its own load, on the
  node of the load, and the logged figure is the HIGHER one. A lower one
  fails the test, and so does any other warning.
- `plan --model-test F` and `swap --model-test F` accept a twin that needs
  more than Go on that node by exactly `delta_mib`: the logged figure less
  the twin's `buffers_device_mib`, which is what the logged figure takes
  the place of. One MiB more or less is a difference.
- `delta_mib` is not the difference the event prints. The event compares
  with `buffers_mib`, the projection's parts each rounded up;
  `buffers_device_mib` is llama.cpp's own sum, which may be lower. Example:
  5194 logged, 5029 projected (+165), 5027 replaced: the need rises by
  167, from 6436 to 6603.
- It counts for the twin that was tested only, and while the twin runs the
  same llama programs (by digest): the scheduler keeps the learned figure
  as long, so a later test of that twin gives no warning. Keep the file.
  The line of an older tool that failed on this event is read too, for the
  figure only.
- `swap` then also wants that twin's own newest test to have passed. The
  passed test of another profile of the same model file does not carry it.

`swap` prints the figures per profile. Only a `single.star` twin learns: a
twin of another script fails its test on this warning, on one node too,
and no line of the file raises its need.

### What is checked without a load

`test` checks its own profile, and `swap --model-test` checks every
profile of the call, tested or not. No flag skips a check, and
`--accept-static-needs` is refused beside `--model-test`.

- **The twin is what `make` writes now**: its script with the settings in
  force, every option, and Go's figures (a figure that moved: run
  `make --refresh`).
- **The library** of the pinned build is the tool's.
- **The plans are equal**, as in `twin plan`, but for a learned need.
- **The launch is equal**: the command line and environment in the twin's
  plan against those Go launches for the same profile. Nothing may differ.
  Context size and thinking switch are in both, because each twin is
  compared with its own profile. A `split.star` twin's launch is not
  compared here, so a model test never covers it.
- **The swap's own gates**: split twins, static needs, nothing loaded or
  queued.

### Nothing stays loaded

However a test ends once its load request was sent, it makes sure that
the twin is neither loaded nor queued: a load that never gets ready or
still waits in the queue, a lost answer, a request that fails, a status
that cannot be read, an unload that fails, or an interrupt (Ctrl-C).
- It withdraws a queued load. A loading instance it lets finish, for up to
  `--wait` more, and then unloads it. It reads the status until the twin is
  gone.
- It never cuts another client's request. It never sends `force`: the
  scheduler itself refuses a plain unload while the twin is loading or
  busy.
- Once its queued load is withdrawn, a twin that is loaded or queued is
  another client's, and stays.
- It can unload another client's idle copy of the same twin, because it
  cannot always tell that copy from its own:
  - the answer to its load request was lost, or was a server error;
  - the answer to its unload was lost;
  - the other client's load arrived between the last check and the test's
    own load;
  - its own load failed between two status reads, and the other client's
    load came next.
- Another person's queued load (`POST /api/load`) of the same twin is
  withdrawn together with the test's: the scheduler does not tell them
  apart. A client's queued request stays.
- In all of these no request is cut. The cost is one more load of a test
  profile.
- A twin still in use after 5 minutes, or still loading after `--wait`,
  stays loaded. The tool then says so, gives the call to unload it by hand,
  and exits with an error.
- After an interrupt it can therefore take as long as the load does. A
  second interrupt ends the tool at once, and may leave the twin loaded.

### What a model test does not show

- **Go's command line is worked out, not read.** The plan of a
  `kind: llama` profile has no command line, so the tool renders it with
  the scheduler's own function, as of the tool's commit. A test holds that
  to the scheduler's host launch through the agent's launch code. The
  tool does not check which commit the scheduler runs. Compare the version
  in `GET /api/about`, which a release build ends with its commit, with the
  tool's commit by hand. When they differ, go on only if `git diff` shows
  that the code that builds the launch arguments is the same in both. The
  scheduler then needs no new release for this tool.
- **The model file is known by size and modification time**, as the
  scheduler's catalog gives them. No route gives a hash of its content.
- **An untested profile is not loaded before its swap.** Its memory peak
  at its own context size, its answers and its speed are not measured. The
  six proofs measure tokens and memory for each profile.
- **The node is the tested profile's.** A profile on another node of the
  same platform is taken on the same test, with a warning.
- **Twins on the scheduler's own node are refused.** `GET /api/nodes` gives
  that node no platform, so no model test can count for it. The six proofs
  (`swap --record`) still work.
- **`split.star` twins are not covered**: use the six proofs. Group twins
  are.
- **A group's other nodes are not loaded.** The test ran on the nodes that
  were free then.

## The proof

The proof has six parts, and the record keeps one line per profile:

| Proof | How | Source |
|---|---|---|
| plan | `twin plan`: both plans start now with no victims, Go's has memory rows; nodes in order, role, share, host, need per node, the twin's roles on Go's nodes only, pinned build. Go's plan says no role and no share: the role is taken from its `host_node`, the share is 1 on one node, else the `tensor_split` weight | tool |
| argv | node captures of each (below), then `twin compare`: every role byte-identical except the port, the key-file path and the program's folder | tool |
| env | the same node captures: every role's environment | tool |
| programs | the same node captures: sha256 of every role's program and of each library it maps | tool |
| tokens | `twin ask` on each: one seeded request, sent twice, of the agreed prompt (`record --prompt-file`) with the same `--max-tokens`, at least 256 or none | tool |
| memory | measured peaks: medians within max(2 %, twice Go's spread), none above the stated need | tool, from `--peaks-a/--peaks-b/--need` |

- **What the API does not expose.** `GET /api/status` gives the serving
  role's real command (the agent-reported argv). No route gives:
  - a launched process's environment;
  - the argv of RPC workers.

  That evidence comes from the nodes (next section), not from the API.
  `twin capture` without node files still works, from the status. Its
  compare ends "incomplete" (exit 3), and env and programs must then be
  stated with evidence (`--proof env=pass:<how>`). `record` refuses a
  statement for a proof the tool measured.
- **"Not comparable".** `ask` sends the same request twice. If the two
  answers differ, the profile's own settings are not deterministic, and
  the result is "not comparable". The tool never changes a sampling
  setting: the request carries only the model, the messages, the seed,
  `stream: false` and, if given, `max_tokens`.
- **Every measurement names the bodies it measured.** The plan
  comparison, each capture and each ask carry `bodies`: the sha256 of `P`'s
  and `P--script`'s bodies and the configuration revision, read when the
  measurement was made. `record` refuses a measurement unless both bodies
  are still the ones it names: a profile edited after its capture (a flag
  added to `extra_args`, say) would otherwise be swapped for the twin of
  its old body, and the edit dropped. A capture, a node read-in and an ask
  refuse an instance the status marks `stale_profile` (it started before
  its profile was changed, so it runs the old body).
- **What record takes from compare.** record uses a compare answer only
  for the names and hashes of its two capture files: it compares the
  captures again itself, and refuses when the answer's verdict is not the
  one the captures give. argv, env and programs pass only when there is
  no difference (result "equal", or "incomplete" for the stated gaps):
  missing or extra roles, a node or role mismatch, another program or
  another source fail all three. record refuses unless A is `P` and B
  `P--script`, the files differ and still hash as compared, and both
  captures were checked against their instance.
- **Swap safety.** `swap --record` needs the newest record line of each profile to
  pass all six proofs. The line must also have been made on the bodies of
  `P` and `P--script` in force now (sha256 in the line). Just before its
  import, `swap` compares the plans again on the revision it read and
  refuses on any difference (Go's need may have risen since the record).
  `swap` and `unswap` refuse while `P`, `P--script` or `P--llama` is
  loaded, loading or queued, and unload nothing. `unswap` reports a plan
  difference in its notes and goes ahead: a difference is a reason to
  unswap. A swap takes effect at `P`'s next load; a running instance
  keeps the body it started with.

## Node captures

`capture-proc.sh` (in this folder) runs on a node while a profile is
loaded. It prints one JSON document with, per process:
- the argv (`/proc/<pid>/cmdline`);
- the environment (`/proc/<pid>/environ`);
- the sha256 of the program (`/proc/<pid>/exe`) and of every shared
  library file it maps (`/proc/<pid>/maps`);
- the path and size of every model file (`*.gguf`) it maps. compare
  checks both exactly when both captures have them.

A value that may be a secret is replaced by `hmac:<hex>`, its
HMAC-SHA256 under the batch's salt:
- every environment value, but for a list of names shown in clear (PATH,
  LD_LIBRARY_PATH, HOME, LC_*, and GGML_*, CUDA_*, HIP_*, HSA_*, ROCR_*,
  VK_*, LLAMA_*, OMP_*, MESA_*, RADV_*, NVIDIA_*, MALLOC_* among others,
  the script's header has the list), and an empty value;
- even in clear, a name with key, token, secret, pass, auth or credential,
  and any value holding a URL (`://`: a token can sit in its user part,
  query, fragment or path);
- in argv, the value of a flag whose name has token, key, secret or pass
  (not `*-file`), and of `-hft`; any argument with URL credentials; the
  query and fragment of any other URL (`-mu`, `--model-url`).

**The salt.** One per batch: 32 random bytes as 64 hex digits, made on the
operator's machine and readable by the operator only (`(umask 077; od -An
-N32 -tx1 /dev/urandom | tr -d ' \n' > batch.salt)`). Every node capture of the batch, `P`'s and its twin's, gets
the same salt (`-s batch.salt`, or `-s -` to read it from stdin so it is
never copied to the node). Equal values then give equal HMACs, so compare
still sees a difference, and a short secret cannot be found by hashing
guesses without the salt. The document carries only `salt_id` (the
first 16 hex digits of the salt's sha256), never the salt; compare
reports two captures under different salts as a difference. API
captures hide the same flags, URL credentials and URL queries as
`{redacted}`. The folder's `.gitignore` keeps captures, node files, salts
and records out of git, and the tool writes its captures, markers and
records readable by the operator only (0600).

It is read-only and needs nothing but a POSIX shell and awk: dash, bash
and busybox sh, with mawk, gawk or busybox awk, all run it, and it is
shellcheck clean. Run it as the processes' user or root. A process whose
maps cannot be read gets `maps_error`, and compare then reports its
programs as not measured.

```sh
# on each node of the profile (copy the script over; it writes only to stdout)
sh capture-proc.sh -s batch.salt -l <node id> -n 'llama-server' > host.json  # the host's node
sh capture-proc.sh -s batch.salt -l <node id> -n 'rpc-server'   > w1.json    # each worker's node
sh capture-proc.sh -s - -l <node id> 4242 4243 < batch.salt     > n.json     # or by process id, the salt on stdin
```

- Use the scheduler's node id as the label (`-l`), as `GET /api/status`
  shows it.
- `twin capture --from-node-file` reads the files in, one per node, one
  role per process.
- Read the files in while the profile is still loaded: the capture is
  then checked against the status and marked so. The instance must run
  the current body (not `stale_profile`), the nodes must be the
  instance's, each node's processes exactly the roles the status reports
  there (a script's roles; for `P`, llama-server on the host and one
  rpc-server on every other node), and the host's argv the status
  command. `record` takes only checked captures.
- The capture normalizes only what differs by design between the two
  launches:
  - the program's folder (`{folder}`): as the start of a library's path
    (each library still compares by its sha256), and in argv and the
    environment only where it stands as a whole value or list element (as
    in LD_LIBRARY_PATH). A path under the folder, such as a model file
    there, keeps its full path, so two different files never compare
    equal;
  - the ports, of `--port` and of each `--rpc` worker address
    (`{port}`);
  - the key-file path (`{keyfile}`).
- Each normalized value is kept, so compare lists it as an allowed
  difference.

## One batch on model tests, step by step

Up to 8 profiles in a call, one-node and group twins. Test the profile of
the model with the most nodes. A split whose host has at most half of the
layers needs `--n-layer P=<GGUF block_count>` at `make`.

```sh
# refused for want of a projection: POST /api/projection {"model": "<profile>"}, then again
twin make --profiles $P --build $B > make-dry.json            # look at it
twin make --profiles $P --build $B --apply > make.json
twin test alpha --file tests.jsonl --apply                    # one profile per model file and platform; must exit 0
twin swap --profiles $P --model-test tests.jsonl              # dry run: every check, every profile
twin swap --profiles $P --model-test tests.jsonl --apply
twin plan --profiles $P --model-test tests.jsonl              # the drift check
twin unswap --profiles $p --apply                             # the way back
```

## One batch on the six proofs, step by step

Up to 8 profiles. The fleet must be idle on their nodes for the loads.
`load` and `--load` refuse when anything is queued, or loaded on the nodes
the plan takes; the tool never evicts. `load` writes the instance it
started to a marker file, and `unload` stops only that instance, once no
request is in flight, waiting or queued for it; `--load` unloads its own
instance by the same rules.

```sh
B=<llama engine build, the full name>        # as GET /api/engines lists it
P=alpha,beta                                 # the batch
export POTLUCK_API_KEY=...                   # or --key-file
(umask 077; od -An -N32 -tx1 /dev/urandom | tr -d ' \n' > batch.salt)   # the batch's salt, on this machine only

# 1. the twins: look at the dry run, then import (one revision)
twin make --profiles $P --build $B [--n-layer p=N,...] > make-dry.json
twin make --profiles $P --build $B [--n-layer p=N,...] --apply > make.json

# 2. per profile p of the batch:
twin plan --profiles $p > $p.plan.json                       # must exit 0

twin load --profile $p --marker $p.a.load.json --apply
#    on every node of p: sh capture-proc.sh -s - -l <node id> -n '*-server' < batch.salt > <node>.a.node.json
twin capture --profile $p --out $p.a.cap --from-node-file <node>.a.node.json ...   # while p is loaded
twin unload --marker $p.a.load.json --apply

twin load --profile $p--script --marker $p.b.load.json --apply
#    on every node again, the same salt:  ... > <node>.b.node.json
twin capture --profile $p--script --out $p.b.cap --from-node-file <node>.b.node.json ...
twin unload --marker $p.b.load.json --apply

twin compare --a $p.a.cap --b $p.b.cap > $p.cmp.json         # must exit 0
twin ask --profile $p         --seed 42 --prompt-file prompt.txt --max-tokens 512 --load --apply > $p.ask-a.json
twin ask --profile $p--script --seed 42 --prompt-file prompt.txt --max-tokens 512 --load --apply > $p.ask-b.json
twin record --file batch.jsonl --profile $p \
    --plan $p.plan.json --compare $p.cmp.json --ask-a $p.ask-a.json --ask-b $p.ask-b.json --prompt-file prompt.txt \
    --peaks-a <Go peaks, MiB> --peaks-b <twin peaks, MiB> --need <the twin's device_mib>

# 3. the swap: a dry run, then one import for the batch (each compares the
#    plans again and refuses while any of the names is loaded or queued);
#    a twin with static needs on a shared-memory node swaps only when named:
#    --accept-static-needs alpha (the release reviewer's agreement for alpha)
twin swap --profiles $P --record batch.jsonl
twin swap --profiles $P --record batch.jsonl --apply

# after the swap: the drift check (P--llama's Go plan against P), now and then
twin plan --profiles $P

# a llama build change, once the scheduler's llama programs are on B2:
twin make --refresh --profiles $P --build <B2>                # dry run; then --apply
twin plan --figures                                           # must exit 0

# the way back, for any of them
twin unswap --profiles $p --apply
```

- **Revision conflict.** If anything else changes the configuration
  between the tool's read and its import, the import is refused (If-Match
  on the revision read) and nothing is written. Run the step again.
- **Re-runs.** Every step is safe to run again:
  - `make` reports a twin with the same body as `unchanged`;
  - `swap` refuses a profile that is already swapped;
  - `record` appends a newer line, and a swap reads the newest.
- **A profile edited during the batch.** Every measurement of `p` made
  before the edit is refused by `record`: make the twin again if needed
  and measure again.

## Tests

`twin_test.go` runs every command against a fake API (`fakeapi_test.go`,
`httptest`). It covers the refusal paths too:
- a revision conflict;
- a profile already swapped;
- a twin whose plan differs, also only at the swap; two queued plans; an
  extra twin role;
- something else loaded or queued on the nodes; a swap while a name is
  loaded or queued;
- a compare with differences, of the wrong profiles, of one file with
  itself, or of a file changed since;
- an unload of an instance the tool did not load, or with requests in
  flight;
- an eviction;
- a record that does not pass, or that was made on other bodies;
- a capture or ask of a body edited since (MF1), and an instance loaded
  before an edit (`stale_profile`);
- a compare answer whose verdict the captures do not give;
- more than 8 profiles;
- a route off the list.

`modeltest_test.go` and `launch_test.go` cover the model test: every way a
test fails, is refused or stops counting, the checks of an untested
profile, and Go's rendered command line against the scheduler's host
launch through the agent's launch code. `cleanup_test.go` and
`interrupt_unix_test.go` cover every way out of a test after its load
request, and `platform_test.go` the platform.

`measure_test.go` covers `figures` over the API's routes. The run itself
is tested in `../../figures`, and against a real scheduler with simulated
nodes in `internal/e2e/script_figures_test.go`.

`group_test.go` covers the group twins on a fake fleet whose plans the
twin's own script gives: what each placement becomes, every refusal, every
way a plan or a launch may stray from Go's, the peaks, and the swap of a
model's profiles on one test. Go's launch of a split is held to the
scheduler's host spec through the agent's launch code, as for one node.

`nodecapture_test.go` covers the node captures:
- It runs `capture-proc.sh` with sh and bash (with the system's awk),
  with busybox alone (a PATH holding only busybox's applets, so its sh,
  awk and the rest are busybox's), and with mawk and with gawk as awk,
  each when installed. For busybox, set `TWIN_TEST_BUSYBOX` to a busybox
  binary, or put one on PATH. With `POTLUCK_GATE=1` a missing busybox,
  mawk or gawk fails the tests instead of skipping that run; the
  release's `deploy/scripts/release/twin-script-tests.sh` installs all
  three and sets it. (`busybox sh` alone would run the PATH's
  awk, not busybox's: that is how a script busybox awk refuses passed
  before.)
- The script runs over `/proc` fixtures shaped like a split launch. The
  fixtures hold quotes, a tab, a newline, bytes above 0x7f, secrets in the
  environment and in argv, a library mapped twice and one deleted on disk.
  A second fixture holds every leak the review found (`--hf-token`, a
  database URL password, `DB_PASS`, a webhook URL, `PGPASSWORD`); the test
  checks each is an HMAC equal to Go's under the test salt, never in
  clear or as a plain sha256, and that the salt is not printed.
- It also runs over a real child process.
- It reads the files in and compares them, with these refusals: other
  nodes than the instance's, a node's processes other than its roles, a
  host that is not the instance's, two hosts on one node, no label, a
  statement in place of a measurement.
