# twin: make, measure and test the engine's script profiles

`twin` is the command-line tool of this engine package. It makes the first
profile of a model, measures its memory figures and tests it.

- It talks only to the scheduler API at `--api` (default
  `http://127.0.0.1:3122`), over the fixed list of routes that `twin help`
  prints. The code refuses any other route.
- `profile new` changes nothing without `--apply` (a dry run), and `test`,
  `load` and `unload` refuse without it. `figures` makes and removes a
  temporary profile also without `--apply`, and loads no model.
- The API key comes from `$POTLUCK_API_KEY` or `--key-file`.
- It is not part of the scheduler or the agent: neither binary links it.

Build it with `go build ./examples/engines/llama/tools/twin`.

**What it no longer does.** The tool was written to move `kind: llama`
profiles to script profiles ("twins"), which it proved equal and swapped.
Potluck no longer runs `kind: llama` profiles, so `make`, `plan` without
`--figures`, `compare`, `record`, `swap` and `unswap` refuse with that
reason. To go back to a swapped profile's `kind: llama` body, start the older
scheduler and use the older tool's `twin unswap` there.

## A new model, step by step

```sh
B=<engine build, the full name>              # as GET /api/engines lists it
export POTLUCK_API_KEY=...                   # or --key-file

# 1. the profile, at stage test: a dry run, then for real
twin profile new my-model --build $B --model my-model.gguf --ctx 32768 --host gpu-node-1
twin profile new my-model --build $B --model my-model.gguf --ctx 32768 --host gpu-node-1 --apply

# 2. its memory figures; without them its script refuses every load
twin figures my-model --apply

# 3. one load, one request, one unload; must exit 0
twin test my-model --file tests.jsonl --apply

# 4. in use
curl -s -X POST $H/api/config/profiles/my-model/promote -d '{"comment":"tested"}'
```

`profile new` picks the script from the flags:

| Flags | Script | Where the model runs |
|---|---|---|
| `--host H` | `single.star` | the whole model on node H |
| `--host H --group-platform P --workers K --shares h,a,b...` | `group-split.star` | H hosts, any K free nodes of platform P work for it |
| `--host-from-group --group-platform P --workers K --shares h,a,b...` | `group-split.star` | any K + 1 free nodes of platform P, one of them hosts |

- **`--shares`** are the parts' shares of the layers, the host's first. Only
  their ratio counts.
- **`--n-layer`** is the model's layer count (the GGUF `block_count`). It is
  needed when the host's share is at most one half; no route gives it.
- **The model:** `--parallel`, `--kv-quant`, `--flash-attn`, and `--arg` once
  per extra argument (`--arg=-t --arg=6`).
- **The group:** `--shared-memory true|false` takes only nodes whose device
  memory is, or is not, system memory. `figures` refuses a group of unlike
  nodes.
- **`--ram-mib`** is system memory the parts need beside the device, the
  host's first. `figures` prints what the host process takes there.
- It refuses, before it writes: a name that is taken; a build that the store
  lacks, that carries another library than the tool's, or that has no
  programs for the node or the platform; a model file or a host the scheduler
  does not know; and a configuration that changed meanwhile.
- The script's `CL` table gets the values of `engine_settings.llama`, and for a
  key that is not there the cluster setting of the same name; a key in neither
  keeps Potluck's default. The script reads `engine_settings.llama` itself at
  every load, so a value changed there later counts too.
- For a fixed split over nodes of different platforms (`split.star`), or any
  other shape, write the profile by hand from
  [the template](../../profiles/template.json) ([how](../../README.md#add-a-model)).

## A new engine build

`twin figures P --build B2 --apply` measures P's figures with B2's tools and
moves the pin in the same revision. Until then P stays on its old build.
Before B2 becomes the active build, `twin plan --figures --build B2` must exit
0: it names every profile whose recorded figures are not those of the
programs it would launch.

**Changed settings.** `twin plan --figures` also warns, between two lines of
`!`, of each value of `engine_settings.llama` that is not the one in a
profile's own `CL` table. It does so for profiles without the option
`figures_for`: their figures do not say which values they were measured with,
so no load refuses. The JSON has the same under `changed_settings`. The exit
code does not change. What to do:

| The warning says | Do |
|---|---|
| it loads with the values of `engine_settings.llama` | `twin figures P --apply`. It also writes `figures_for`: from then on a load refuses when a setting in the figures changed |
| its script is from before `figures_for` | replace the script first, **and the pin in the same save** when the warning says so (below), then `twin figures P --apply`. Without the new script the run measures, but writes no `figures_for`: later loads stay unchecked and the warning stays |
| its script does not read `engine_settings.llama` | replace the script, and the pin with it when the warning says so (below), or put the wanted value in its `CL` table; then `twin figures P --apply` |
| the library refuses every load | correct the value's type in `engine_settings.llama` |

A key **taken out** of `engine_settings.llama` is not listed: the profile falls
back to its own `CL` table, and the tool cannot know the old value. Run `twin
figures P --apply` for the profiles that used it.

**Replacing a profile's script with the committed one.** The committed `CL`
table holds Potluck's defaults, so a tuned value that stands only in the old
table is lost without a word. Compare the two first:

```sh
curl -s $H/api/config/export > cfg.json
jq -r '.profiles["P"].script' cfg.json | sed -n '/^CL = {/,/^}/p'   # the old table
jq '.engine_settings.llama' cfg.json                               # must have every key of it
```

1. For a key that is missing in the second, put the old value in
   `engine_settings.llama` (it then counts for every profile that reads it) or
   in the new script's `CL` table (for P alone).
2. Where both have the key, the value of `engine_settings.llama` counts from
   now on.
3. **In ONE save, put in the committed script AND pin a build with this tool's
   library.** The script is `single.star`, `split.star` or `group-split.star`,
   the one P has; the pin is `engines: {llama: <build>}`. Remove an old
   `build` option. Use Check in the script editor before saving.
4. `twin figures P --apply`.

A profile that pins no build needs `twin figures P --build <build> --apply`,
which writes the pin too.

**Why the pin too.** The committed scripts load `figures_for` from the library
of the build P pins, and an older library does not have it. With only the
script replaced, every load of P fails, and `twin figures P --apply` refuses
the old build. `twin plan --figures` names each profile it warns about whose
build has another library than the tool's. To see it yourself, compare the two
sha256; they must be equal:

```sh
curl -s $H/api/engines/llama/<build> | jq -r '.lib[] | select(.path == "llama.star") | .sha256'
sha256sum examples/engines/llama/lib/llama.star    # of the commit the tool was built from
```

`GET /api/engines` lists the builds. When none has the library, make and import
a package first ([how](../../README.md#putting-it-in-an-engine-package)).

**Between steps 3 and 4** P keeps loading if the new build differs from the old
one only in its library: the programs' digests are the same, so the old figures
still hold. With other programs its loads are refused until step 4 is done.

`margin_measured_mib` can be both a cluster setting and a key of
`engine_settings.llama`. The scheduler uses its own copy. A profile script and
this tool use `engine_settings.llama` where it has the key. Change both
together. `worker_model_dir` is only a key of `engine_settings.llama`.

## The live test

`twin test P --file F --apply` tests the script profile `P`:

1. It checks what needs no load: `P` pins a build, that build carries the
   tool's library, and `P`'s figures were measured on its programs. One that
   fails stops it here.
2. It refuses when something is loaded on the nodes of `P`'s plan, or when
   anything is queued. It never evicts and does not wait for a node: run it
   again when the node is free.
3. It loads `P` and sends one message, the same for every model. The request
   holds the model, the message, `stream: false` and `max_tokens` 4096, and
   no sampling field.
4. The answer must end with `finish_reason` `stop`, name the word the
   message asks for, have at least 3 words, and not repeat one word for
   more than half of its length.
5. It unloads its own instance ("Nothing stays loaded", below).
6. In the scheduler's event history (`GET /api/history`) the load must
   have finished `ready` on the nodes of the plan and have been unloaded
   by this test, ending normally, with no warning or error event for that
   instance, but for one: the load log's figure is higher than the
   projected one and the profile learned it (`learned` in the line; one node
   only). A scheduler that keeps no history is refused before the load.
7. The profile, the build's programs and library, and the model file must not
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
| `twin_sha256` | the profile's body |
| `nodes`, `instance` | where the plan put it, and the instance loaded |
| `answer` | `content`, `finish_reason`, `completion_tokens`, `decode_tok_per_s` |
| `learned` | only when the load taught the profile a higher need: `node`, `build`, `logged_mib`, `projected_mib`, `replaced_mib`, `delta_mib` and the `event` |
| `pass`, `why` | the verdict, and every reason it did not pass |

### Nothing stays loaded

However a test ends once its load request was sent, it makes sure that
the profile is neither loaded nor queued: a load that never gets ready or
still waits in the queue, a lost answer, a request that fails, a status
that cannot be read, an unload that fails, or an interrupt (Ctrl-C).
- It withdraws a queued load. A loading instance it lets finish, for up to
  `--wait` more, and then unloads it. It reads the status until it is
  gone.
- It never cuts another client's request. It never sends `force`: the
  scheduler itself refuses a plain unload while it is loading or
  busy.
- Once its queued load is withdrawn, a profile that is loaded or queued is
  another client's, and stays.
- It can unload another client's idle copy of the same profile, because it
  cannot always tell that copy from its own:
  - the answer to its load request was lost, or was a server error;
  - the answer to its unload was lost;
  - the other client's load arrived between the last check and the test's
    own load;
  - its own load failed between two status reads, and the other client's
    load came next.
- Another person's queued load (`POST /api/load`) of the same profile is
  withdrawn together with the test's: the scheduler does not tell them
  apart. A client's queued request stays.
- In all of these no request is cut. The cost is one more load of a test
  profile.
- A profile still in use after 5 minutes, or still loading after `--wait`,
  stays loaded. The tool then says so, gives the call to unload it by hand,
  and exits with an error.
- After an interrupt it can therefore take as long as the load does. A
  second interrupt ends the tool at once, and may leave it loaded.

### What a test does not show

- **The model file is known by size and modification time**, as the
  scheduler's catalog gives them. No route gives a hash of its content.
- **Other nodes of a group are not loaded.** The test ran on the nodes that
  were free then.
- **Speed and answers in depth.** `twin ask` sends one seeded request twice
  and prints the output's hash, token counts and speed.

## Node captures

`capture-proc.sh` (in this folder) runs on a node while a profile is
loaded. It prints one JSON document with, per process:
- the argv (`/proc/<pid>/cmdline`);
- the environment (`/proc/<pid>/environ`);
- the sha256 of the program (`/proc/<pid>/exe`) and of every shared
  library file it maps (`/proc/<pid>/maps`);
- the path and size of every model file (`*.gguf`) it maps.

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
-N32 -tx1 /dev/urandom | tr -d ' \n' > batch.salt)`). Every node capture of the batch gets
the same salt (`-s batch.salt`, or `-s -` to read it from stdin so it is
never copied to the node). Equal values then give equal HMACs, so two captures
still show a difference, and a short secret cannot be found by hashing
guesses without the salt. The document carries only `salt_id` (the
first 16 hex digits of the salt's sha256), never the salt. API
captures hide the same flags, URL credentials and URL queries as
`{redacted}`. The folder's `.gitignore` keeps captures, node files, salts
and records out of git, and the tool writes its captures, markers and
records readable by the operator only (0600).

It is read-only and needs nothing but a POSIX shell and awk: dash, bash
and busybox sh, with mawk, gawk or busybox awk, all run it, and it is
shellcheck clean. Run it as the processes' user or root. A process whose
maps cannot be read gets `maps_error`, and its programs
count as not measured.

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
  there, and the host's argv the status
  command.
- The capture normalizes only what differs by design between two
  launches:
  - the program's folder (`{folder}`): as the start of a library's path
    (each library still compares by its sha256), and in argv and the
    environment only where it stands as a whole value or list element (as
    in LD_LIBRARY_PATH). A path under the folder, such as a model file
    there, keeps its full path, so two different files never look
    equal;
  - the ports, of `--port` and of each `--rpc` worker address
    (`{port}`);
  - the key-file path (`{keyfile}`).
- Each normalized value is kept beside it.

## Tests

- `profilenew_test.go`: `profile new` and its refusals, the test of a profile
  without an original, and the refusals of the removed commands. The run with
  a real scheduler and simulated nodes (new, figures, test, promote, load) is
  in `internal/e2e/script_figures_test.go`.
- `measure_test.go` covers `figures` over the API's routes; the run itself is
  tested in `../../figures`.
- `modeltest_test.go`, `cleanup_test.go` and `interrupt_unix_test.go`: every
  way a test fails or ends after its load request.
- `twin_test.go` covers the routes, `capture`, `ask`, `load` and `unload`;
  `figures_test.go` covers `plan --figures`.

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
- It reads the files in, with these refusals: other
  nodes than the instance's, a node's processes other than its roles, a
  host that is not the instance's, two hosts on one node, no label, a
  statement in place of a measurement.
