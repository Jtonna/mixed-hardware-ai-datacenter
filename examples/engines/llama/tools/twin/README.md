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
llama engine build `--build` (`engines: {llama: <build>}`). Its script is
`profiles/single.star`, with the CL table set to the settings in force.
Its options come from `P` and from P's Go plan:

| Twin option | From |
|---|---|
| model, ctx, parallel, kv_quant, flash_attn | the profile (only the ones it sets) |
| extra_arg_1 ... extra_arg_N | extra_args, byte for byte, in order |
| node | force_nodes[0] (the node id) |
| device_mib | the Go plan's `will_take_mib` on that node |
| ready_timeout_s | load_timeout, or `--ready-timeout P=<s>` (see below) |

- `ttl` and `stall_timeout` are copied onto the twin.
- `aliases`, `display_name` and `description` belong to the name and move
  at the swap.
- `needs_mib` is not carried: the Go plan's figure stands in for it.

`make` refuses a profile, naming the reason, when single.star cannot run
it the way Go does:
- a host other than `node`;
- force_nodes other than exactly one node;
- `tensor_split`, `max_nodes`, `allow_tiers`, `host_device_first`,
  `load_stall_timeout`, `ctx_above_trained` or any other setting it does
  not know;
- a generated profile;
- a Go plan that is not `start` on that one node alone, or that evicts;
- a Go plan ctx that differs from the profile's (a trained-context cap);
- host memory counted by Go (`count_host_memory`);
- a `P--script` that exists with another body;
- a profile that is already swapped.

One refusal stops the whole batch: nothing is imported.

**The load timeout.** Go computes a load timeout as 120 s + 2 × file bytes
× share / link speed. No route on the list gives the file size, so the
tool cannot compute it. For a profile without `load_timeout`, compute it
once and pass `--ready-timeout P=<seconds>`.

## The proof

The proof has six parts, and the record keeps one line per profile:

| Proof | How | Source |
|---|---|---|
| plan | `twin plan`: action, nodes in order, role, share, host, need per node, pinned build | tool |
| argv | `twin capture` of each, then `twin compare`: byte-identical except the port, the key-file path and the program's folder | tool |
| env | not exposed by the API (below) | operator |
| programs | sha256 of each program and library: release programs against the engine build | operator |
| tokens | `twin ask` on each: one seeded request, sent twice | tool |
| memory | measured peaks: medians within max(2 %, twice Go's spread), none above the stated need | tool, from `--peaks-a/--peaks-b/--need` |

- **What the API does not expose.** `GET /api/status` gives the serving
  role's real command (the agent-reported argv). No route gives:
  - a launched process's environment;
  - the argv of RPC workers.

  So `compare` ends "incomplete" (exit 3) when the argv is equal. The
  environment proof must be stated with its evidence:
  `--proof env=pass:<how it was read>`. A single.star twin has no
  workers.
- **"Not comparable".** `ask` sends the same request twice. If the two
  answers differ, the profile's own settings are not deterministic, and
  the result is "not comparable". The tool never changes a sampling
  setting: the request carries only the model, the messages, the seed,
  `stream: false` and, if given, `max_tokens`.
- **Swap safety.** `swap` needs the newest record line of each profile to
  pass all six proofs. The line must also have been made on the bodies of
  `P` and `P--script` in force now (sha256 in the line).

## One batch, step by step

Up to 8 profiles. The fleet must be idle on their nodes for the loads.
Every load refuses when something is queued or loaded there, and the
tool never evicts.

```sh
B=<llama engine build, the full name>        # as GET /api/engines lists it
P=alpha,beta                                 # the batch
export POTLUCK_API_KEY=...                   # or --key-file

# 1. the twins: look at the dry run, then import (one revision)
twin make --profiles $P --build $B > make-dry.json
twin make --profiles $P --build $B --apply > make.json

# 2. per profile p of the batch:
twin plan --profiles $p > $p.plan.json                       # must exit 0
twin capture --profile $p          --out $p.a.cap --load --apply
twin capture --profile $p--script  --out $p.b.cap --load --apply
twin compare --a $p.a.cap --b $p.b.cap > $p.cmp.json         # exit 3: argv equal, env not exposed
twin ask --profile $p         --seed 42 --prompt-file prompt.txt --max-tokens 512 --load --apply > $p.ask-a.json
twin ask --profile $p--script --seed 42 --prompt-file prompt.txt --max-tokens 512 --load --apply > $p.ask-b.json
twin record --file batch.jsonl --profile $p \
    --plan $p.plan.json --compare $p.cmp.json --ask-a $p.ask-a.json --ask-b $p.ask-b.json \
    --peaks-a <Go peaks, MiB> --peaks-b <twin peaks, MiB> --need <the twin's device_mib> \
    --proof "env=pass:<how both environments were read and found equal>" \
    --proof "programs=pass:<the sha256 check of each program and library>"

# 3. the swap: dry run, then one import for the batch
twin swap --profiles $P --record batch.jsonl
twin swap --profiles $P --record batch.jsonl --apply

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

## Tests

`twin_test.go` runs every command against a fake API (`fakeapi_test.go`,
`httptest`). It covers the refusal paths too:
- a revision conflict;
- a profile already swapped;
- a twin whose plan differs;
- something else loaded or queued on the nodes;
- an eviction;
- a record that does not pass, or that was made on other bodies;
- more than 8 profiles;
- a route off the list.
