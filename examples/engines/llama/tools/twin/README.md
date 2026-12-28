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
- a profile with `force_nodes` and a `tensor_split`, hosted on its first
  node (`host: node`), gets `profiles/split.star`. llama-server runs on
  the first node and rpc-server on the others, in the forced order;
- a profile with `host: server` and `force_nodes` (with a `tensor_split`
  when it has two nodes or more) gets `profiles/server_hosted.star`.
  llama-server runs on the scheduler's machine (`fleet.local()`, RAM only)
  and rpc-server on the forced nodes, in order. That machine must allow
  the build (its local-launch allowlist, step R4).

Each script has its CL table set to the settings in force: every entry
that is a literal is a copy of the setting of the same name. `make`
refuses a profile when the configuration's `engine_settings.llama` sets
one of those keys to another value, because the scripts read
engine_settings over their table and Go does not. Its options
come from `P` and from P's Go plan:

| Twin option | From |
|---|---|
| model, ctx, parallel, kv_quant, flash_attn | the profile (only the ones it sets) |
| extra_arg_1 ... extra_arg_N | extra_args, byte for byte, in order |
| node (single) | force_nodes[0] (the node id) |
| device_mib (single) | the Go plan's `will_take_mib` on that node |
| node_1 ... node_N (split, server) | force_nodes, in order (split: the host first) |
| weight_1 ... weight_N (split, server) | tensor_split, in the same order; make checks the Go plan's shares against them; none for one node |
| device_mib_1 ... device_mib_N (split, server) | the Go plan's `will_take_mib` per node |
| host_ram_mib (server) | the Go plan's `host_room.this_mib`: what Go's budget on the scheduler's machine counts for the profile; 0 when it counts nothing |
| n_layer (split) | `--n-layer P=<GGUF block_count>`; 0 when the host's share is above one half (any layer count gives the same device order then) |
| ready_timeout_s | load_timeout, or `--ready-timeout P=<s>` (see below); left out for server_hosted.star, which then computes Go's timeout itself |

- `ttl` and `stall_timeout` are copied onto the twin.
- `aliases`, `display_name` and `description` belong to the name and move
  at the swap.
- `needs_mib` is not carried: the Go plan's figure stands in for it.
- split.star names the host's device last only when the host's agent
  advertises `host_device_last`. It reads the agent's capabilities from
  the node, the same gate Go uses.

`make` refuses a profile, naming the reason, when the scripts cannot run
it the way Go does:
- `host: server` when the Go plan does not host there, or places layers
  on the scheduler's machine (`local_device`);
- `host: server` while the Go plan's `host_memory.size_unknown` is true:
  Go's host figure rises once a load logs the checkpoint size, and the
  twin would keep the low one. Load P once under Go, then make;
- no force_nodes: the placer chooses the nodes (step R7);
- a split with an empty host word: Go chooses the host at load time among
  the forced nodes (`hostauto.go` chooseHostAs). That choice needs figures
  no script can see yet:
  - each node's memory rows when it hosts;
  - host RAM on a discrete GPU;
  - the fallback hosts.

  A twin would fix one choice and lose Go's fallback;
- a split without one `tensor_split` weight per node: Go then splits by
  budgets or the steady split, which is live state;
- `max_nodes`, `allow_tiers`, `host_device_first`, `load_stall_timeout`,
  `ctx_above_trained` or any other setting it does not know;
- a generated profile;
- a Go plan that is not `start` on the forced nodes in order, hosted on
  the first, or that evicts;
- a Go plan whose shares are not the tensor_split weights;
- a Go plan ctx that differs from the profile's (a trained-context cap);
- host memory counted by Go (`count_host_memory`);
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
  R5), or `--accept-static-needs` names that profile. Static needs never
  rise, so a role on a shared-memory node killed for memory would fail the
  same way at every load. Name a profile there only with the release
  reviewer's agreement for that profile: the flag takes names
  (`--accept-static-needs alpha,beta`), never the whole batch. The script
  is parsed: a `load` of `learned_need` in a comment does not count.

## Which profiles can have a twin

This table counts the production shapes from a survey of the 70 `kind:
llama` profiles that are not at stage test (28 Dec 2026). The last column
is the step a shape still needs before the tool can twin it.

| Shape | Profiles | Script | Needs |
|---|---|---|---|
| one forced node, `host: node` | 0 | single.star | nothing: today |
| forced split with tensor_split, `host: node` | 0 | split.star | nothing: today |
| forced split with tensor_split, host chosen at load time, a forced node hosts | 8 | (refused) | R5 and R6: the script projects each candidate's need itself |
| forced split, host chosen at load time, no node can host now (the scheduler's machine hosts) | 1 | (refused) | R5, R6 and R7 |
| `host: server`, forced nodes (a tensor_split when two or more) | 8 | server_hosted.star | R4 live (this branch builds on it) |
| `host: server`, no forced nodes | 1 | (refused) | R7: library placement |
| automatic placement, a node hosts | 36 | (refused) | R7 |
| automatic placement, no node can host (the scheduler's machine hosts) | 5 | (refused) | R7 |
| forces a node that is offline | 11 | (refused) | cannot be proven while the node is offline |

Three of the `host: server` profiles with forced nodes were queued at the
survey, because the scheduler's machine was switched off. `make` needs a
Go plan that starts.

Every one of the 70 profiles has a role on a shared-memory node. The swap
therefore needs the library's learned needs (R5) or the profile named in
`--accept-static-needs`.

## The proof

The proof has six parts, and the record keeps one line per profile:

| Proof | How | Source |
|---|---|---|
| plan | `twin plan`: both plans start now with no victims, Go's has memory rows; nodes in order, role, share, host, need per node, the twin's roles on Go's nodes only, pinned build | tool |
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
- **Swap safety.** `swap` needs the newest record line of each profile to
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
  shows it. For a `host: server` profile, run it on the scheduler's
  machine too, for llama-server, labelled with that machine's node id (the
  status view's node marked `local`, the node of the twin's local role).
  A Go instance hosted there lists only its workers; the capture adds the
  local node for its host, so compare measures the host's environment and
  programs as well.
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

## One batch, step by step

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

`split_test.go` and `server_test.go` cover the split and `host: server`
twins: the options make writes, the plan comparison, the refusals, and
the static-needs gate on swap (shared-memory nodes, and the RAM-only host
on the scheduler's machine).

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
