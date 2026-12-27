# Script profiles (`kind: script`)

A script profile does not name an engine. It carries a small Starlark program, the profile script, that turns the request and the fleet's current facts into a launch plan: which engine build runs on which node, with which arguments, and how much memory it needs there. Potluck checks the plan's memory against the node, launches it through the node's agent (a generic launch, [agent contract 6.17](agent-contract.md)), waits for its health path, and routes requests to it by model name. Engine builds come from the engine store ([engine-packages.md](engine-packages.md)). The language and its built-ins are documented in `internal/script/doc.go`.

```yaml
profiles:
  sd-xl:
    kind: script
    ttl: 600s
    options: {steps: 30}
    script: |
      def plan(req, fleet):
          sd = engine("sdcpp")
          model = files.path("sdxl/sdxl.safetensors")
          need = mem(device_mib = model.size_mib + 2048, ram_mib = 1024)
          nodes = fleet.nodes(can_run = sd, fits = need)
          if not nodes:
              fail("no node has room for %d MiB" % need.device_mib)
          r = role(nodes[0], sd, program = "sd-server",
                   args = ["--model", model, "--listen-ip", BIND, "--listen-port", PORT, "--steps", req.options["steps"]],
                   env = {"API_KEY_FILE": KEYFILE}, needs = need)
          return plan([r], api = "images", ready_timeout_s = 300)
```

## Fields

| Field | Rule |
|---|---|
| `kind` | `script`. |
| `script` | Required, at most 256 KiB. Checked with the script runtime on every write (syntax, one `def plan(req, fleet)`, the dialect's rules); a bad script is refused with its line and column. |
| `options` | Optional map of names to strings, numbers or booleans; the script reads them as strings in `req.options`. |
| `ttl`, `stall_timeout`, `aliases`, `description`, `stage` | As for any profile. |

**Keys.** Every launch gets a new API key, and the scheduler sends it to the engine as `Authorization: Bearer <key>`. Give it to the engine by file (`KEYFILE`, for example `args = ["--api-key-file", KEYFILE]`) or by environment (`env = {"VLLM_API_KEY": KEY}`), never on the command line: a node's process list shows every command line to every user. The script runtime refuses `KEY` (or `{key}`) inside `args`, with a message saying so. Note that a container's environment is visible to anyone who can run `docker inspect` on the node.

**Containers.** `role(..., shm_mib = N)` (container engines only) sizes the container's `/dev/shm`. Use it for engines that share tensors between processes, such as vLLM with several GPUs. It is carved out of the container's memory limit, not added to it, so count it in `ram_mib`. A container cannot mount a writable cache: the engine must read its models from the read-only model folder (`MODELS`, `files.path`).

The llama and command fields (`model`, `ctx`, `parallel`, `force_nodes`, `tensor_split`, `extra_args`, `cmd`, `check_endpoint`, `needs_mib`, `load_timeout`, `engine`, ...) are refused: the script decides those things.

**Versions.** A script profile is configuration like any other: it lives in `scheduler.db`, and every create, update or delete is a numbered revision with an audit entry (who, from where, before and after). `GET /api/config/revisions` lists them and `POST /api/config/revisions/{n}/rollback` brings an old script back.

**Who may write a script.** The profile routes (`POST /api/config/profiles`, `PUT /api/config/profiles/{id}`, the MCP `create_profile` and `update_profile` tools, `POST /api/config/import`) need the `settings` permission, the same as every profile edit. Give it only to people you would let run programs on the scheduler machine: a script may run its engines' `tools/` programs there (`probe`). The script runtime bounds a run's steps and wall-clock time but **not its memory**; a hostile script can make the scheduler allocate. The run happens off the scheduler's event loop, so a slow script never stalls scheduling.

## What runs on the scheduler machine

The script itself runs inside the scheduler (Starlark: no file, network or clock access; bounded steps and wall-clock time; `load` only of `@<engine>//<file>` from the store). The one way a script makes the scheduler machine run a program is `probe(engine, tool, args)`, used for example to read a model file's layout before planning. A probe (`internal/scheduler/probe.go`):

- runs only a tool that the package's `engine.json` lists under `tools` for the scheduler machine's tools platform (`LLM_SCHEDULER_TOOLS_PLATFORM`, default this machine's `<os>-<arch>`, e.g. `linux-x86_64`). A node program, a tool of another platform or an unlisted name is refused;
- copies the tool's bytes out of the store into a new private folder (mode 0700), hashing them as they are written, and runs the copy only when its size and sha256 are the ones `engine.json` lists. The bytes that run are the bytes that were checked, and the store's verification stamp is not trusted for this;
- starts the program directly, with its arguments as a list: no shell, nothing in the arguments is interpreted except `{file:<rel>}`. Windows scripts (`.cmd`, `.bat`), which the OS runs through `cmd.exe`, are refused;
- resolves `{file:<rel>}` only to a regular file under the models folder, by a clean relative path (no absolute path, no `..`, no backslash); anything else refuses the probe;
- gives the tool an environment with nothing of the scheduler's: only `HOME`, `TMPDIR` (and on Windows `TMP`, `TEMP`, `USERPROFILE`) pointing at its own working folder, `LC_ALL=C`, and on Windows `SystemRoot`. No keys, tokens or `PATH` reach it;
- runs it in a fresh temporary working folder that is removed afterwards, with empty stdin;
- kills it after 30 s or at the script run's own deadline (10 s by default), whichever comes first. On Linux the tool leads its own process group and the whole group is killed, also anything the tool left running after it exits; the kernel also kills the tool if the scheduler dies;
- keeps at most 1 MiB of stdout (the tool is killed and the probe fails when it writes more) and the first 4 KiB of stderr for the error message;
- runs at most 2 probes at once on the scheduler machine;
- caches the parsed answer by (engine, build, tool, arguments) for the life of the scheduler process, so a tool runs once per distinct call.

A probe is reachable only from a script that a person with the `settings` permission wrote into a `kind: script` profile. A request names a model; it never carries script text or probe arguments (the script sees `req.profile`, `req.model`, which is the profile's name, and `req.options` from the profile). `POST /api/plan` (observe permission) runs the profile's script, and so may run its probes, but only those the script's author wrote.

Not bounded: the tool's memory and CPU use, and what it reads from the file system as the scheduler's user. Only package tools you would run by hand on the scheduler machine belong in an engine package.

## How a load runs

1. A request (or `POST /api/load`) for the profile queues an entry. The script runs in the background against a copy of the facts the scheduler holds: the usable agent nodes in the placer's order (tier priority, then free memory), each with its platform, tier, free device memory and RAM as the placer counts them, its capabilities, the engine sets its agent reports, and whether its GPU shares system memory. While the entry waits, the plan is refreshed every 5 s.
2. A script error (`fail()`, a runtime error, the step or time limit, an invalid plan) refuses every waiting request with `503 script refused` and the script's message and position. The refusal is in the event history (`requestRefused`) and, for a `/v1` request, in the audit log as `load_refused` (section runtime).
3. Each role names one node. The plan is refused (`503`) when two roles name the same node, when a role that does not serve uses `addr()` (see "Several roles"), when a node is the scheduler's own machine, when a node's agent does not advertise `generic_launch` (or `container_launch` for a container engine; reason `node not capable`), or when a role can never fit its node even with nothing of ours on it (reason `does not fit`, naming the role).
4. Fit, for every role on its node: on a shared-memory node device and system memory are one pool, so `device_mib + ram_mib` must fit the node's budget (free memory less headroom and reservations, the figure the placer uses). On a discrete GPU, `device_mib` must fit the device budget and `ram_mib` the node's available memory above its watchdog floor. All roles fit or nothing starts: when every node is free and every role fits, all nodes are held at once; when every node is free and fitting or held by an idle model of ours, all of them are claimed together and those models evicted (drained when busy), with the usual hold rules. Otherwise nothing is held and the request waits until `queue_timeout`.
5. The scheduler sends each node's agent a generic launch: the role's engine, build, runtime, program or image, arguments and environment (placeholders filled in by the agent), its health path, `expect_mib`/`expect_ram_mib` from the needs, `shm_mib` for a container, the plan's model files, and a new per-launch API key. The serving role's health path is its own `role(health=)`, else the plan's `health`. The instance is ready when the serving role's agent reports ready and the scheduler's own `GET` of that health path answers; it is failed (with backoff) after `ready_timeout_s`.
6. From then on the instance is like any other, over all its nodes: leases, eviction, `ttl`, drain, node loss, failure backoff and forced unloads apply to every role. `keep: "always"` is never unloaded by `ttl` (it can still be evicted or unloaded by hand).

## Several roles

A model split over several machines is a plan with several roles: one serving role, which takes the requests, and the roles it needs (RPC workers, shards), each on its own node.

```python
def plan(req, fleet):
    e = engine("llama")
    model = files.path("models/big.gguf")
    w1 = role(fleet.node("box-b"), e, program = "rpc-server", name = "w1",
              args = ["--host", BIND, "--port", PORT], needs = mem(device_mib = 9000))
    w2 = role(fleet.node("box-c"), e, program = "rpc-server", name = "w2",
              args = ["--host", BIND, "--port", PORT], needs = mem(device_mib = 9000))
    host = role(fleet.node("box-a"), e, program = "llama-server", name = "host", serves = True,
                args = ["-m", model, "--host", BIND, "--port", PORT, "--api-key-file", KEYFILE,
                        "--rpc", addr("w1") + "," + addr("w2")],
                needs = mem(device_mib = 6000))
    return plan([w1, w2, host], api = "chat", ready_timeout_s = 300)
```

- **Order.** The roles that do not serve start first, together. A role is ready when its agent says so: when its `role(health=)` path answers 2xx, or, without one, when its port takes a connection. Then `addr("<role>")` in the serving role's args and env becomes that role's address as its agent reported it (the agent's address and the role's port), and the serving role starts. Only the serving role may use `addr()`.
- **One role per node.** An agent runs one launch at a time, so two roles on one node are refused.
- **Time.** The roles that do not serve must be ready within `ready_timeout_s`; the serving role then has `ready_timeout_s` of its own.
- **Failure.** A role that is refused, fails to start, or exits (while loading or while serving) ends the whole instance: every other role is stopped, the waiting requests get the failure, and a failed load backs off as any failed load. A role's node that is lost ends the instance at once, as for any load.
- **Unload.** The serving role is stopped first; the others once it has exited. Eviction, `ttl`, drain and a force unload of any of the nodes do the same.
- **Keys.** Each role gets its own per-launch key (`KEY`, `KEYFILE`). The scheduler only talks to the serving role.
- **Seeing it.** `POST /api/plan` lists every role with its node's free figures and whether it fits; `GET /running` lists every role and, for the roles that do not serve, the address they reported (`addr`); the lease's nodes are the serving node (`host`) and the others (`helper`).

A script profile cannot be loaded on chosen nodes (`POST /api/load` with `nodes`): its script chooses them; it may read a node name from `req.options`.

## API families

The plan's `api` says which `/v1` routes the instance serves; any other `/v1` route is refused with `400` before it reaches the engine.

| Family | Routes | Notes |
|---|---|---|
| `chat` | every `/v1` route except `/v1/images/*` and `/v1/audio/*` | Usage from the answer's OpenAI `usage` object. Nothing llama-specific is added (no `timings_per_token`, no `/props`). |
| `images` | `/v1/images/generations`, `/v1/images/edits` | One request at a time per instance; the others wait in the profile's queue. No stall rule (the answer is not streamed); each request is bounded by `defaults.images_request_timeout` (0, the default, means 30 minutes). The request log records kind `images` with the number of images as `tokens_out`. |
| `audio` | `/v1/audio/*` | Passed through. |

`GET /v1/models` adds `family` to each script profile's entry (`unknown` until its script has run once).

## Seeing it

- `POST /api/plan {"model": ...}` runs the script and shows `script`: the plan's roles (engine, build, runtime, node, args, `device_mib`, `ram_mib`, and the node's free figures with the fit check), or the script's error with its position. The action is `start`, `evict`, `queue` or `reject` as for any profile.
- `GET /running` and `GET /api/status` show `script` for a loaded script instance: engine, build, runtime, node and needs, and `measured_peak_mib`, the most the node gave up for it after it was ready (kept for this run of the scheduler only, per profile, node kind and build; shown, never used in place of the stated need).

## Settings and environment

| Name | Default | Does |
|---|---|---|
| `defaults.images_request_timeout` | `0` (30 min) | Longest time one images request may run. |
| `LLM_SCHEDULER_ENGINES_DIR` | `<data-dir>/engines` | The engine store. Opened before the scheduler starts. |
| `LLM_SCHEDULER_TOOLS_PLATFORM` | this machine's, e.g. `linux-x86_64` | Which `tools/<platform>/` of a package `probe` runs. |
