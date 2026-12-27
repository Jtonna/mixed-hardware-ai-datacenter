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

## How a load runs

1. A request (or `POST /api/load`) for the profile queues an entry. The script runs in the background against a copy of the facts the scheduler holds: the usable agent nodes in the placer's order (tier priority, then free memory), each with its platform, tier, free device memory and RAM as the placer counts them, its capabilities, the engine sets its agent reports, and whether its GPU shares system memory. While the entry waits, the plan is refreshed every 5 s.
2. A script error (`fail()`, a runtime error, the step or time limit, an invalid plan) refuses every waiting request with `503 script refused` and the script's message and position. The refusal is in the event history (`requestRefused`) and, for a `/v1` request, in the audit log as `load_refused` (section runtime).
3. The plan's serving role names one node. It is refused (`503`) when the plan has more than one role (**multi-role plans, helpers reached through `addr()`, are not supported yet**), when the node is the scheduler's own machine, when the node's agent does not advertise `generic_launch` (or `container_launch` for a container engine; reason `node not capable`), or when the role can never fit that node even with nothing of ours on it (reason `does not fit`).
4. Fit: on a shared-memory node device and system memory are one pool, so `device_mib + ram_mib` must fit the node's budget (free memory less headroom and reservations, the figure the placer uses). On a discrete GPU, `device_mib` must fit the device budget and `ram_mib` the node's available memory above its watchdog floor. A node held by an idle model of ours is claimed and that model evicted (drained when busy), with the usual hold rules. Otherwise the request waits until `queue_timeout`.
5. The scheduler holds the node and sends the agent a generic launch: the role's engine, build, runtime, program or image, arguments and environment (placeholders filled in by the agent), the plan's health path, `expect_mib`/`expect_ram_mib` from the needs, `shm_mib` for a container, the plan's model files, and a new per-launch API key. The instance is ready when the agent reports ready and the scheduler's own `GET` of the health path answers (both GETs send the launch's key as `Authorization: Bearer <key>`, so the health path may be one the engine guards); it is failed (with backoff) after `ready_timeout_s`.
6. From then on the instance is like any other: leases, eviction, `ttl`, drain, node loss, failure backoff and forced unloads apply. `keep: "always"` is never unloaded by `ttl` (it can still be evicted or unloaded by hand).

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
