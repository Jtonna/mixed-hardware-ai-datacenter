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
| `engines` | Optional map of engine name to build, the builds this profile pins, for example `engines: {llama: <build>}`. See "Pinning a build" below. |
| `ttl`, `stall_timeout`, `aliases`, `description`, `stage` | As for any profile. |

**Pinning a build.** For an engine named in `engines`, the profile's script gets that build in two places: `load("@<engine>//<file>.star")` reads the file from that build's library, and `engine("<engine>")` returns that build. Both happen whichever build is active. An `engine("<engine>", build="<other>")` that names another build is an error, so a profile always runs the programs of the same package its library came from. An engine left out of `engines` gets its active build, as before, for both `load` and `engine()`. Without a pin, a script that names a build only in `engine(name, build=...)` still reads its library from the active build: `load` is resolved before `def plan` runs, so the pin has to sit on the profile, where it is known before the script starts. A write checks only the names' shape. A build that is missing from the store fails the profile's plan with `no build "<b>" of engine "<e>"`. A pinned build counts as in use, and the store refuses to remove it while the profile pins it ([engine-packages.md](engine-packages.md#rescan-and-removal)). `POST /api/plan` shows the pin as `script.engines`, and the script reads it as `req.engines` (a dict of engine to build), so it can insist on one.

**Keys.** Every launch gets a new API key, and the scheduler sends it to the engine as `Authorization: Bearer <key>`. Give it to the engine by file (`KEYFILE`, for example `args = ["--api-key-file", KEYFILE]`) or by environment (`env = {"VLLM_API_KEY": KEY}`), never on the command line: a node's process list shows every command line to every user. The script runtime refuses `KEY` (or `{key}`) inside `args`, with a message saying so. Note that a container's environment is visible to anyone who can run `docker inspect` on the node, and that on a bare node (the systemd runner) a launch's environment is visible to `systemctl show` on its unit and, for the moment of the start, on the `systemd-run` command line (`--setenv=NAME=value`), which the process list shows. In a container `KEYFILE` is `/potluck-launch/key`, a file (mode 0444) the agent writes into the container before it starts, not a bind mount; `KEY` in a container role's `args` is refused by the script runtime as for any role (and by the agent, `bad_placeholder`), so a container engine takes its key from `KEYFILE` or from env (visible in `docker inspect`).

**Containers.** `role(..., shm_mib = N)` (container engines only) sizes the container's `/dev/shm`. Use it for engines that share tensors between processes, such as vLLM with several GPUs. It is carved out of the container's memory limit, not added to it, so count it in `ram_mib`. A container cannot mount a writable cache: the engine must read its models from the read-only model folder (`MODELS`, `files.path`).

The llama and command fields (`model`, `ctx`, `parallel`, `force_nodes`, `tensor_split`, `extra_args`, `cmd`, `check_endpoint`, `needs_mib`, `load_timeout`, `engine`, ...) are refused: the script decides those things.

**Versions.** A script profile is configuration like any other: it lives in `scheduler.db`, and every create, update or delete is a numbered revision with an audit entry (who, from where, before and after). `GET /api/config/revisions` lists them and `POST /api/config/revisions/{n}/rollback` brings an old script back.

**Who may write a script.** The profile routes (`POST /api/config/profiles`, `PUT /api/config/profiles/{id}`, the MCP `create_profile` and `update_profile` tools, `POST /api/config/import`) need the `settings` permission, the same as every profile edit. Give it only to people you would let run programs on the scheduler machine: a script may run its engines' `tools/` programs there (`probe`). The script runtime bounds a run's steps and wall-clock time but **not its memory**; a hostile script can make the scheduler allocate. The run happens off the scheduler's event loop, so a slow script never stalls scheduling.

## What runs on the scheduler machine

The script itself runs inside the scheduler (Starlark: no file, network or clock access; bounded steps and wall-clock time; `load` only of `@<engine>//<file>` from the store). The one way a script makes the scheduler machine run a program is `probe(engine, tool, args)`, used for example to read a model file's layout before planning. A probe (`internal/scheduler/probe.go`, `probe_sandbox.go`, `probe_helper_linux.go`):

- runs only a tool that the package's `engine.json` lists under `tools` for the scheduler machine's tools platform (`LLM_SCHEDULER_TOOLS_PLATFORM`, default this machine's `<os>-<arch>`, e.g. `linux-x86_64`). A node program, a tool of another platform or an unlisted name is refused (`probe.go:184`);
- copies the tool's bytes out of the store into a new private folder, hashing them as they are written, and runs the copy only when its size and sha256 are the ones `engine.json` lists (`probe.go:252`, `copyVerified` at `probe.go:385`). The bytes that run are the bytes that were checked, and the store's verification stamp is not trusted for this;
- starts the program with its arguments as a list: no shell, nothing in the arguments is interpreted except `{file:<rel>}`. Windows scripts (`.cmd`, `.bat`), which the OS runs through `cmd.exe`, are refused (`probe.go:188`);
- resolves `{file:<rel>}` only to a regular file inside the models folder: a clean relative path (no absolute path, no `..`, no backslash), with every symbolic link resolved and the result still inside the (resolved) models folder, so a link pointing out of it is refused (`cmd/llm-scheduler/scripts.go:55`, `probe.go:355`);
- gives the tool an environment with nothing of the scheduler's: only `HOME`, `TMPDIR` (and on Windows `TMP`, `TEMP`, `USERPROFILE`) pointing at its own working folder, `LC_ALL=C`, and on Windows `SystemRoot` (`probe.go:420`). No keys, tokens or `PATH` reach it;
- runs it in a fresh temporary working folder that is removed afterwards, with empty stdin (`probe.go:243`);
- kills it after 30 s or at the script run's own deadline (10 s by default), whichever comes first; the tool leads its own process group and the whole group is killed (`probe.go:213`, `probe.go:303`);
- keeps at most 1 MiB of stdout (the tool is killed and the probe fails when it writes more) and the first 4 KiB of stderr for the error message (`probe.go:289`);
- stops waiting for the tool's output pipes 3 s after the tool is gone (`probe.go:294`), so a process that left the group (`setsid`) and keeps stdout open cannot hold the probe slot, the script profiles behind it or shutdown; such a probe fails;
- runs one probe at a time on the scheduler machine (`probe.go:72`);
- caches the parsed answer by (engine, build, tool, arguments) for the life of the scheduler process, so a tool runs once per distinct call (`internal/script/cache.go`). A **failed** probe is answered with its failure, without running, for 5 minutes per (asking script, engine, build, tool, listed sha256, arguments) (`probe.go:205`, `probe.go:234`, the script from `withProbeScope` at `script.go:1130`): an edited profile script, a new active build or a re-imported package is a different key and runs at once, while other configuration changes keep the backoff.

**The sandbox (Linux, scheduler running as root, as in the production container).** The tool is started through a helper: the scheduler binary re-executed as `llm-scheduler __potluck-probe-helper` (dispatched in `cmd/llm-scheduler/main.go:87` before anything else). It takes no other argument and reads its parameters as JSON from a pipe on file descriptor 3 (`probe_helper_linux.go:131`), checks their fixed form (`probe_helper_linux.go:157`), and refuses (exit 125) unless its parent is the scheduler that wrote them and it leads its own process group (`probe_helper_linux.go:57`, `:60`). It then only:

1. sets resource limits, soft and hard alike so the tool cannot raise them (`probe_helper_linux.go:71`): `RLIMIT_DATA` = the memory cap (`LLM_SCHEDULER_PROBE_MEMORY_MIB`, default 2048), `RLIMIT_FSIZE` 64 MiB, `RLIMIT_NPROC` 64 (processes and threads of the sandbox uid), `RLIMIT_NOFILE` 256, `RLIMIT_STACK` 8 MiB, `RLIMIT_CORE` 0, `RLIMIT_MEMLOCK` 0 (no locking of model pages into memory), `RLIMIT_MSGQUEUE` 0; and, still as root, `oom_score_adj` 1000 (`probe_helper_linux.go:82`), so an out-of-memory kill in the container takes the tool before the scheduler. The value is kept after the uid drop and in the tool's children (`TestProbeSandbox_IdentityAndLimits`). The container has no `CAP_SYS_RESOURCE`, so the floor is not raised: the tool may lower its own score back down to the scheduler's own (0 in a default container), never below it (`TestProbeSandbox_OOMFloor`). A tool that does that competes with the scheduler on memory size alone;
2. drops privileges, in this order: `setgroups([])`, `setgid`, `setuid` to `LLM_SCHEDULER_PROBE_GID` / `LLM_SCHEDULER_PROBE_UID` (default 64999 / 64999), and verifies real, effective and saved ids, the empty group list, that `setuid(0)` now fails, and that no capability is left (`probe_helper_linux.go:234`);
3. sets the parent-death signal again (a uid change clears it) and checks the scheduler is still its parent, then `no_new_privs` (`probe_helper_linux.go:92`, `:94`);
4. closes fd 3, changes to the working folder and execs the tool (`probe_helper_linux.go:117`). It opens no file for the tool: the kernel opens the tool's copy at exec, as the sandbox uid.

The probe's folder is root-owned and only traversable (0711), the tool's copy root-owned and read/execute only (0555), the working folder owned by the sandbox uid (0700) (`probe_sandbox.go:506`). **The sandbox uid must be used by nothing else on the machine**, and this is enforced. Before every probe, inside the probe slot, probe is refused, naming pid and command, while any process runs as the sandbox uid (`probe_uid_linux.go:201`, called at `probe.go:225`). The probe's baseline is the helper's own start time, read from `/proc/<pid>/stat` (clock ticks after boot) while the helper waits for its parameters, so both sides of the comparison come from the same clock (`probe.go:281`, `procStartTicks` at `probe_uid_linux.go:89`). After the tool ends or times out, its process group is killed. Then every process of the uid that started at or after the baseline belongs to this probe, including a descendant that called `setsid`, and is killed (`kill(-1, SIGKILL)` through the helper as that uid). A process of the uid that started before the baseline is a stranger: then nothing is killed or removed and the probe is refused (`probe_sandbox.go:456`, called at `probe.go:315`). Once no process of the uid is left, the files, links (not their targets) and emptied folders that uid owns under `/tmp`, `/var/tmp` and `/dev/shm` are removed, without following links, without leaving each folder's file system, and never touching another owner's entry; every step is relative to an open folder (`openat` with `O_NOFOLLOW`, `fstatat`, `unlinkat`), so a path part swapped for a link cannot redirect it (`cleanUIDFiles`, `probe_uid_linux.go:131`). Limits: only world-readable `/proc` files are read (the container lacks `CAP_SYS_PTRACE`); a process of that uid that someone else starts during the probe's own seconds would count as the probe's; and the start time has a granularity of one clock tick (10 ms). The scheduler starts the helper on an OS thread it keeps locked until the tool is reaped (`probe_sandbox.go:273`): on Linux the parent-death signal follows the thread that forked, not the process.

**The sandbox check.** Before the first probe, and again at most every 10 minutes, the scheduler lists (as root) the protected folders, everything in them and their parent folders (a sticky parent such as `/tmp` is left out: there only an entry's owner can rename it), and the helper, dropped to the sandbox uid exactly as for a tool, asks the kernel for each path whether it may write to it (`access(W_OK)`, so mode bits, ACLs and read-only mounts all count) (`probe_sandbox.go:311`, `:409`, `probe_helper_linux.go:278`). The protected folders are the data folder (`scheduler.db`), the history folder, the child-log folder, the models folder, the engine store and the programs folder. When any path is writable, every probe is refused with `probe refused: as uid 64999 the tool could write to <paths>`, and the error log says so. The mode is logged at start-up (`probe sandbox mode=...`) and when the check first passes (`probe sandbox active`).

**Memory.** `RLIMIT_DATA` counts private writable memory: `brk`, anonymous private maps (malloc, the Go heap, thread stacks) and private *writable* maps of files, which are counted at their whole size when mapped. Read-only maps of files do not count, so a tool may map a multi-GB model read-only and read it (tested with a sparse file four times the cap). Measured on Linux (kernel 6.6 under Docker, `probe_sandbox_linux_test.go` `TestProbeSandbox_MemoryCap`): read-only map of a file 4x the cap works; 64 MiB of private memory under the cap works; private anonymous memory past the cap fails with `ENOMEM`; the Go heap past the cap ends the tool (`runtime: cannot allocate memory`); a `MAP_PRIVATE|PROT_WRITE` map of the big file fails with `ENOMEM` at map time; `mlock` fails (`EPERM`). **Not counted, so not capped:** shared memory, that is `MAP_SHARED|MAP_ANONYMOUS` (the test pins that 2x the cap succeeds), `memfd_create`, System V shared memory, shared maps of `/dev/zero`, and files the tool writes to a tmpfs (`/dev/shm`, Docker's default 64 MiB, or `/tmp` if it is a tmpfs). Page cache from reading model files is not counted either, but it is reclaimable (and cannot be locked: `RLIMIT_MEMLOCK` 0). So the cap holds against a tool's ordinary allocations, which is what an argument can drive in a listed tool; it does not hold against a tool written to use shared memory. A per-probe cgroup would close this, but `/sys/fs/cgroup` is read-only in the production container. The cap is also per process: up to 64 processes may each use it. So the real bound is a memory limit on the scheduler container itself (`docker run --memory`, or `mem_limit` in compose), which the deployment must set; `deploy/docker-compose.yml` sets `mem_limit: ${POTLUCK_MEM_LIMIT:-8g}` on the `potluck` service (raise it when the scheduler machine hosts model layers in RAM). Without one, the tool can still take the whole machine. Inside the limit, `oom_score_adj` 1000 makes the tool the OOM killer's first choice, unless the tool lowers it (to the scheduler's own score at most, see above).

**Not used: user and mount namespaces.** Inside the sandbox `unshare(CLONE_NEWUSER|CLONE_NEWNS)` fails with `EPERM` under Docker's default seccomp profile (measured in `TestProbeSandbox_UserNamespaceInfo`), and a mount namespace needs `CAP_SYS_ADMIN`, which the container does not have. The sandbox does not depend on either.

**Elsewhere** (Windows, macOS, or Linux with the scheduler not running as root) probe is **refused** with the reason, unless the development switch `LLM_SCHEDULER_PROBE_UNSANDBOXED_DEV=1` is set: then the tool runs as the scheduler's own user (on Linux still through the helper, with the limits and `no_new_privs` but no uid drop), every probe logs a warning, and so does start-up. Never set it on a shared machine (`probe_sandbox.go:134`).

| Name | Default | Does |
|---|---|---|
| `LLM_SCHEDULER_PROBE_UID`, `LLM_SCHEDULER_PROBE_GID` | `64999` | The uid and gid probe tools run as. Above 0; unused on the whole host (see below). |
| `LLM_SCHEDULER_PROBE_MEMORY_MIB` | `2048` | The tool's `RLIMIT_DATA` in MiB. |
| `LLM_SCHEDULER_PROBE_UNSANDBOXED_DEV` | off | `1` lets probe run where the sandbox is not available (development machines only). |

**The sandbox uid must be unused on the whole host, not only in the container.** `RLIMIT_NPROC` counts every process and thread of the real uid across the host, Docker runs the scheduler without a user-namespace remap (uid 64999 in the container is uid 64999 on the host), and the scheduler's own check for strangers of the uid (`sandboxUIDFree`) sees only the container's processes. A host service running as the same uid would make probes fail with `EAGAIN` once it has 64 threads, and could share the uid's files in `/dev/shm`. The default 64999 is a dedicated id that no distribution assigns (65534 is `nobody`, which host services use). Before each release, on the host:

```sh
ps -eLo uid | awk '$1==64999' | wc -l   # must print 0
```

If it does not, pick another unused id with `LLM_SCHEDULER_PROBE_UID` / `LLM_SCHEDULER_PROBE_GID` and run the check for that id.

**Release steps for the sandbox** (also in [releases](releases.md), "Next scheduler release"):
- Before a release, on the scheduler's host: the uid check above prints 0; and the probe memory-cap test runs on that host's kernel, as root in a golang container, from a clean clone at the release commit: `docker run --rm --name plk-probe-sandbox -v <clone>:/src:ro -w /src -e GOFLAGS=-buildvcs=false -e GOCACHE=/tmp/gocache golang:1.25 go test ./internal/scheduler/ -run TestProbeSandbox -count=1 -v`. Every test of the set must PASS and none may SKIP; a SKIP means they did not run as root.
- After the switch: `docker inspect --format '{{.HostConfig.Memory}}' potluck` prints a non-zero byte count (the container's memory limit, `mem_limit` in `deploy/docker-compose.yml`); 0 means no limit.

**What a probe tool can still do** (residual risk, also with the sandbox): read any file that is readable by every user (world-readable) and return it in its stdout, which reaches the script and through `fail()` messages and plan reports the API; write to world-writable places outside the protected folders (what it owns in `/tmp`, `/var/tmp` and `/dev/shm` is removed after the probe; elsewhere it stays); use the network as the sandbox uid, including the scheduler's own keyless API on the LAN; use CPU (all cores) for up to 30 s per probe; use shared memory past the cap (above); fill the disk under `/tmp` with files of up to 64 MiB each for up to 30 s (its working folder is removed afterwards, files elsewhere are not); and send signals to other processes of the sandbox uid (only probes, one at a time).

## Threat model

**Who can reach what.** The scheduler's API is keyless on the LAN by design (`internal/access`: a request without a key acts as the default user with full access). So, in a deployment without API keys, **anyone who can reach the scheduler's port can write profiles**, including `kind: script` profiles, and therefore choose a script's probes (which listed tool, which arguments) and its launch plans. The `settings` permission described above only matters once API keys are in use. Since the engine import routes, **the API adds programs**: `POST /api/engines/import` writes a new engine package into the store, `DELETE /api/engines/{engine}/{build}` removes one, and `POST /api/engines/rescan` reloads the folder ([engine-packages.md](engine-packages.md#import)); they need `settings`, which a keyless request has. The switch `LLM_SCHEDULER_ENGINE_IMPORT=off`, an environment setting of the scheduler's machine that the API cannot change, turns all three off. (`llm-scheduler engine import` is a client of that route; no command writes into a running scheduler's store.) No route writes new file content into the models folder.

**The trust boundary today is the LAN, not the script.** What a keyless LAN user can cause to run *on the scheduler's machine*, in the scheduler's container and therefore as root there (from the code; production's own configuration was not read):

- **A `kind: command` profile.** Its `cmd` is split into an argv without a shell (`internal/engine/generic/command.go`) and placed only on the *local node* (`internal/scheduler/state.go:793` `localOnly`). It runs as a child of the scheduler itself through the instance launcher (`internal/scheduler/runner.go:479`), never through an agent, with the scheduler's environment less `LLAMA_ARG_*` (`internal/instance/proc.go`) and only its own process group as isolation (`internal/instance/proc_unix.go`). The argv can be any program, `sh -c ...` included. With membership agents the local node exists only while this machine's memory probe works and some tier matches its name (`internal/pool/view.go:179-184`). If no tier matches, a command profile never has a node to run on. If an `exclude_nodes` entry names the local node, every command profile is refused (`internal/scheduler/request.go:149-157`).
- **A `kind: llama` profile hosted by the scheduler's machine.** The `server_bin` program, with the profile's `extra_args` (managed flags excluded) and other options, runs as a local child (`internal/scheduler/lifecycle.go:300`) when the placement uses the local node, or when the host falls back to "the scheduler's machine" (`host: server`, or no node can host: `internal/scheduler/hostauto.go:142`). When the local node is excluded or paused, the server counts as switched off and such loads are refused (`internal/scheduler/hostoff.go:23-41`, `:49-56`). Note that `serverOff` is false when the local node is not in the view at all (`hostoff.go:31`). With no tier matching the scheduler's machine, a server-hosted llama load is therefore not refused by this rule.
- **The `server_bin` and `fit_params_bin` settings.** These are runtime settings, writable through `PATCH /api/config/settings` (`internal/api/config.go:41`), that need a restart (`internal/config/schema.go:91-92`, `:168`). At start-up, with membership agents, both programs are run on the scheduler's machine with `--version` to read their build (`cmd/llm-scheduler/agents.go:77`, `:82`; `internal/release/version.go:62-69`, which splits the setting on spaces into program and arguments). `fit_params_bin` is also run on every memory projection (`internal/scheduler/projection.go:205`). **No node exclusion stops this.** A keyless user who sets `server_bin` to a program of their choosing gets it run as root at the next restart of the scheduler, whatever the cause: a deploy, a crash, or an OOM restart.
- **Probe**, sandboxed as described above.

Configurations:

- **Default** (the local node matches a tier and is not excluded): a keyless LAN user can run **any program as root, at once**, through a command profile. A llama profile's `extra_args` also reach a local `llama-server`.
- **Scheduler's machine excluded** (`exclude_nodes` names the local node): command profiles and llama loads that need the scheduler's machine are refused. Probe is then the only path that runs a program on that machine **immediately**. Two other paths remain, and probe is the weaker of all three:
  - `server_bin` / `fit_params_bin`, at the next restart, as root;
  - reverting the exclusion, because `exclude_nodes` is configuration that the same keyless user can change (`PUT /api/config/exclude-nodes`, `internal/api/config.go:43`).

So writing a script profile is as trusted as writing a command profile or a setting: **anyone on the LAN is trusted with root in the scheduler container**. Keep the scheduler's port off untrusted networks, or turn on API keys.

**What engine import adds** (with `engine_import` on, the default). Before it, a keyless LAN client could already run any program as root on the scheduler's machine at once (a command profile, in the default configuration) or at the next restart (`server_bin`, in every configuration), and could make every node run, as the agent's user, only programs of the engine sets the admin had placed in the store, with arguments of its choosing. Import adds three things, and only these:

1. **New programs on every node, at once.** A client imports a package whose program is anything it likes, names it in a script profile (or activates it for the profiles that name the engine), and the next load makes each chosen node fetch it and run it as the agent's user, root on some nodes. Before, reaching that took root on the scheduler plus a restart (write the store folder, restart, as the operator had to); or nothing, where the scheduler's machine was excluded and `server_bin` was never restarted into. This is the main addition: **with import on, anyone who can reach the scheduler's port can run code as root on every node at once**, which is the scheduler's own boundary (above) extended to the nodes.
2. **New tools in the probe sandbox.** A package's `tools/` programs can be run on the scheduler's machine by a script's `probe`, as the sandbox uid with its limits (above). A merge (`?merge=platform`) can add `tools/<scheduler platform>` to a build an existing profile already probes, and that profile's next plan runs it, with no profile edit. No new reach: a command profile already runs as root there.
3. **Disk use and removal.** Each import may write up to its limits (16 GiB of files by default) into the store, and imports of new build names add up; an import that would leave less than `LLM_SCHEDULER_ENGINE_IMPORT_MIN_FREE_BYTES` (1 GiB) free is refused, so the database's disk is not filled, but the store can still use the rest of it. Imports run one at a time (a second gets 429), so two imports cannot both pass the reserve check, and a client that stalls is cut off after the idle timeout (2 minutes), a slow one after the whole-upload timeout (60 minutes); while one import runs, others wait, so a slow client can hold the store's import slot for up to that long. There is no rate limit. A client can also remove builds that are not active, not in use and not held by any node (offline and not-yet-reported nodes count as holding), and change the active build (as before).
4. **A merge into a build in use acts like an activation.** Merging a platform into the active build (or one a profile names) ships its programs to the nodes of that platform at their next placement, with no `engine activate` and no profile edit ([engine-packages.md](engine-packages.md#adding-a-platform-to-a-build-merge)).

5. **Tags and notes on builds** (`PATCH /api/engines/{engine}/{build}`) are unauthenticated like the rest (a keyless request has `settings`) and work with `engine_import` off; they are labels only: nothing resolves a build from a tag, so a tag moved by anyone changes nothing that runs ([engine-packages.md](engine-packages.md#tags-and-notes)).

What import does **not** add: it cannot overwrite a build or a file the store holds (an existing build is refused unless the content is the same, and a merge only adds platforms); it writes nothing outside `<store>/.staging-*` and then the build's own folder (no absolute names, `..`, links or devices are taken, `internal/enginestore/archive.go`); it never activates a build; every import, refusal and removal is in the audit log with the caller, the archive's sha256 and size; and the agents still check every file's sha256 against the manifest they fetch.

**The guard, and why it defaults to on.** `LLM_SCHEDULER_ENGINE_IMPORT=off` turns the three routes off (403); it is read from the scheduler's environment, not from the configuration, because the keyless API can change the configuration. The default is **on**: on a private LAN without API keys, whoever can reach the port is already trusted with root on the scheduler (above), and import is the supported way to add builds without a restart that ends every model. Turn it off on a network you do not trust and import only while you turn it on, or turn on API keys, which make the three routes need the `settings` permission.

**What a script can make nodes run.** A script's plan is launched through each node's agent as a generic launch ([agent contract 6.17](agent-contract.md)): only a program (a relative path) inside an engine set in the store (imported through the API: see above) (the node fetches it from the scheduler and checks every file's size and sha256), or a container image by digest that must equal the package's `image.ref`; with **arguments and environment variables chosen by the script** (the agent fills placeholders and checks `{file:}` paths and names, but does not filter variables such as `LD_PRELOAD`); running **as whatever user the node agent runs as** (often root), with the agent's watchdog and memory checks but no other sandbox. A script cannot make a node run a program that is not in an imported engine set, but a program that takes a plugin, script or output path as an argument does what its arguments tell it. This is the same trust as writing a command profile, extended to every node.

**What the sandbox is for.** It bounds a *benign tool used badly*: arguments chosen to make a listed tool write, allocate, run long or leave processes behind. It does not contain a *malicious package*. A tool still has the network as the sandbox uid, and can call the scheduler's keyless config API, for example to set `server_bin` to a program of its choosing, which then runs as root at the next restart (see above). That is the LAN boundary that already exists, not a new one: whoever can add a package can already reach the API. Only import engine packages you would run as root.

**What probe guarantees, and does not.** Guaranteed on Linux as root (each tested as root in a container, `internal/scheduler/probe_sandbox_linux_test.go`): only listed, hash-checked tools run; no shell; the tool runs as 64999:64999 with no supplementary groups, no capabilities, `no_new_privs`, and cannot take uid 0 back (`TestProbeSandbox_IdentityAndLimits`); it cannot write to the protected folders, and probe is refused when it could (`TestProbeSandbox_Writes`, `TestProbeSandbox_RefusesWritableProtectedPaths`); private memory, file size, processes, open files, stack, core dumps, locked memory and message queues are limited (`TestProbeSandbox_MemoryCap`, `TestProbeSandbox_Writes`); it is killed at the timeout, with the scheduler (`TestProbeSandbox_DiesWithScheduler`), anything it started is killed after it, also after `setsid`, and the next probe runs (`TestProbeSandbox_EscapedDescendant`); a process of the sandbox uid that started before the probe refuses probe and is never killed (`TestProbeSandbox_StrangerOfTheUID`); what it left in the temporary folders is removed, and only that (`TestProbeSandbox_LeftoversRemoved`, `TestCleanUIDFiles_OnlyTheUIDs`); the helper refuses any other invocation (`TestProbeHelper_RefusesOtherInvocations`). Not guaranteed: everything under "What a probe tool can still do" above; memory used through shared mappings; confidentiality of world-readable files; and anything when the development switch is on.

**Running the Linux tests.** As root in a container, with the worktree mounted read-only: `docker run --rm -v <worktree>:/src:ro -w /src -e GOFLAGS=-buildvcs=false golang:1.25 go test ./internal/scheduler/ -run 'TestProbe' -count=1 -v`. As another user the tests run in the limits-only mode and the uid-drop tests skip with the reason.

## How a load runs

1. A request (or `POST /api/load`) for the profile queues an entry. The script runs in the background against a copy of the facts the scheduler holds: the usable agent nodes in the placer's order (tier priority, then free memory), each with its platform, tier, memory figures (below), its capabilities, the engine sets its agent reports, and whether its GPU shares system memory. While the entry waits, the plan is refreshed every 5 s.

   Memory a script sees, per node (device figures are the placer's budget: free memory less headroom and reservations; system memory on a discrete GPU is MemAvailable above the watchdog floor, `-1` when not known):
   - `free_device_mib`, `free_ram_mib`: **free now**, after everything on the node, Potluck's own loaded models and reservations included.
   - `held_by`: the profile of Potluck's instance on the node (holding or claiming it), `""` when none.
   - `free_device_mib_if_evicted`, `free_ram_mib_if_evicted`: **free if Potluck's instance there were evicted** (the node with nothing of ours on it). A load may evict it, under the hold rules, so it may wait for it. Equal to the free-now figures when `held_by` is `""`.

   Each node also shows `link_mbs`, the link speed of its tier (`link_mb_s`) in MB/s (10^6 bytes per second) as a float, the figure the scheduler sizes a `kind: llama` load timeout with; `0.0` when the tier gives none (unknown). The llama library's `load_timeout_s` uses it. An edit of the tiers that may change a node's link (a tier's `link_mb_s` or match, or the tiers' order) drops a waiting request's plan that read `link_mbs`, and any run still under way, so the script runs again with the new speed; a loaded model is not touched.

   `held_by`'s instance is evicted only when that frees enough: the if-evicted system memory is MemAvailable above the floor plus what our instance there uses (a script role's `ram_mib`; not known, so 0, for other instances), never the machine's whole memory, because memory used by something that is not ours stays used.

   A node in `no_auto_nodes` is not listed by `fleet.nodes()` (field `no_auto`): a script uses it only by naming it (`fleet.node("<name>")` or the name or id as a role's node), as a profile names one in `force_nodes`. A role on an automatic node never evicts an instance that runs on a no_auto node; a role on a named no_auto node may.

   **A named node that takes no new load now.** `fleet.nodes()` lists only nodes that take new load. `fleet.node("<name>")`, and a role's node given by name or id, also find every other remote node the scheduler knows, and the machines of its previous run whose agents have not registered again since a restart. Naming such a node does not return it: the run ends with a `not_now` error that names the node and its state, and the scheduler decides what happens to the request:

   | The node's state | What the request gets |
   |---|---|
   | Takes new load: in a projection pass, holding or claimed by an instance of ours, settling (`settle`) | the node is returned with its figures and `held_by`; the plan waits, evicts or starts as for any node |
   | Settling after a projection pass (its figures are read again after the pass's launch ended), held for a few seconds after a refused or unconfirmed launch there, quarantined, its settle check failed, its unpause not yet at its agent, unplaced for a reason that passes (`programs_not_ready`, `model_source_unreachable`, `orphan_launch`, `silent`, `agent_unreachable`), no address or no active agent yet, or a stale node view | **waits** in the queue, as a request for a busy placement does. The script runs again as soon as the node's state changes, and at least every 5 s; once the node takes load the plan runs and the load starts. The wait ends at `queue_timeout` (`503 cluster_busy`, the message names the node and its state), or at once with `no node` if the node is removed meanwhile |
| Offline (its agent lost), or a machine of the previous run whose agent has not registered again since the restart | **waits** as above, but no longer than `defaults.forced_node_grace` (30 s) of the node being offline or absent in a live view, the timer of a node in a kind llama profile's `force_nodes`: then `503 forced_unavailable` with Retry-After, "node <name> named by the script is offline in the pool (for 30s); profile <p> cannot start until it is back...", recorded as a refusal in the history. A node back within the grace is used. A machine of the previous run counts only when it was last seen within 10 minutes of that run's end; one lost long before is `no node` at once. The grace runs from the scheduler's start, and 30 s is shorter than the 65 s an agent may take to register again after a restart, so in the first minute after a restart a request can be refused for a machine on its way back: kind llama has the same rule for a forced node |
   | Paused by an operator | as a node in a kind llama profile's `force_nodes`: a request that arrives while the node is paused is refused at once, `503 forced_unavailable` with Retry-After, "...takes no new load: paused by an operator"; a request that was already waiting when the node was paused keeps waiting and is served after the unpause (a roll-out canary pauses a node for minutes), up to `queue_timeout`. A pause does not stop the offline or absent grace: a node that is paused and also offline or absent fails a waiting request at `forced_node_grace` from when it went, whichever came first, as kind llama's fail-fast ignores a pause; a new request for such a node is refused "paused" at once, as kind llama's |
   | Excluded by `exclude_nodes` | refused at once: `503 node_excluded`, no Retry-After |
   | Matches no tier (`no_tier_match`), or its agent reports a bad watchdog floor (`bad_floor`) | refused at once: `503 forced_unavailable`, no Retry-After |
   | Left the fleet in the last hour: removed by the owner, or its agent left | as an absent node in a kind llama profile's `force_nodes`: waits until `forced_node_grace` from when it left (or from when it went offline or absent, if it was already), then `503 forced_unavailable` with Retry-After, "node <name> named by the script is absent from the pool (for 30s)..."; a node back within the grace is used. Never "the script failed (invalid)" for a node that existed |
   | Not known: never registered, left more than an hour ago, or a machine of the previous run lost more than 10 minutes before that run ended | `fleet.node: no node "<name>"` (`invalid`), refused at once |

   A usable node wins a name it shares with a node that takes no new load. Among same-named nodes that all take no new load, one that is online and in the view wins over one that is offline or absent (a reinstalled machine registered under its old name beside its old entry), and a tie among equals waits on the first by id: never `ambiguous`, which is kept for two usable nodes of one name. `POST /api/plan` gives the answer a request arriving now would get (`queue`, or `reject` for a paused, excluded or tierless node and for one gone past the grace), never "the script failed" for these states; when the node changed state while the script ran, it answers `queue` (a request runs the script again). Before this, a known node in any state of the second row was missing from the script's facts, so naming it gave `no node` and an `invalid` refusal.

   `fleet.nodes(fits = mem(...))` compares with the if-evicted figures by default (`evict = True`), because the scheduler evicts to make room; `evict = False` keeps only nodes where the need fits free now. The node order uses the if-evicted device figure. The scheduler's own fit check (step 4) is what decides.

   `evict = False` alone does not mean nothing is evicted: a node runs one script instance at a time ([below](#one-script-instance-per-node)), so a node that already holds one of our instances (`held_by != ""`) is evicted when a script role lands on it, even when the memory beside that instance would fit. A script that must never evict anything also requires `held_by == ""`:

   ```python
   def plan(req, fleet):
       sd = engine("sdcpp")
       need = mem(device_mib = 6144, ram_mib = 1024)
       nodes = [n for n in fleet.nodes(can_run = sd, fits = need, evict = False) if n.held_by == ""]
       if not nodes:
           fail("no free node has room; not evicting anything")
       r = role(nodes[0], sd, program = "sd-server",
           args = ["--listen-ip", BIND, "--listen-port", PORT], needs = need)
       return plan([r], api = "images")
   ```
2. A script error (`fail()`, a runtime error, the step or time limit, an invalid plan) refuses every waiting request with `503 script refused` and the script's message and position. The refusal is in the event history (`requestRefused`) and, for a `/v1` request, in the audit log as `load_refused` (section runtime).
3. Each role names one node. The plan is refused (`503`) when two roles name the same node, when a role that does not serve uses `addr()` (see "Several roles"), when a node is the scheduler's own machine, when a node's agent does not advertise `generic_launch` (or `container_launch` for a container engine; reason `node not capable`), or when a role can never fit its node even with nothing of ours on it (reason `does not fit`, naming the role).
4. Fit, for every role on its node: on a shared-memory node device and system memory are one pool, so `device_mib + ram_mib` must fit the node's budget (free memory less headroom and reservations, the figure the placer uses). On a discrete GPU, `device_mib` must fit the device budget and `ram_mib` the node's available memory above its watchdog floor. All roles fit or nothing starts: when every node is free and every role fits, all nodes are held at once; when every node is free and fitting or held by an idle model of ours, all of them are claimed together and those models evicted (drained when busy), with the usual hold rules. Otherwise nothing is held and the request waits until `queue_timeout`.
5. The scheduler sends each node's agent a generic launch: the role's engine, build, runtime, program or image, arguments and environment (placeholders filled in by the agent), its health path, `expect_mib`/`expect_ram_mib` from the needs, `shm_mib` for a container, the plan's model files (or the role's own, `role(files=)`), and a new per-launch API key. The serving role's health path is its own `role(health=)`, else the plan's `health`. The instance is ready when the serving role's agent reports ready and the scheduler's own `GET` of that health path answers (both GETs send the launch's key as `Authorization: Bearer <key>`, so the health path may be one the engine guards; an agent checking a helper role's `health=` path sends that role's key the same way); it is failed (with backoff) after `ready_timeout_s` (the serving role's own `role(ready_timeout_s=)` when it has one).
6. From then on the instance is like any other, over all its nodes: leases, eviction, `ttl`, drain, node loss, failure backoff and forced unloads apply to every role. `keep: "always"` is never unloaded by `ttl` (it can still be evicted or unloaded by hand).

## Several roles

A model split over several machines is a plan with several roles: one serving role, which takes the requests, and the roles it needs (RPC workers, shards), each on its own node.

```python
def plan(req, fleet):
    e = engine("llama")
    model = files.path("models/big.gguf")
    w1 = role(fleet.node("box-b"), e, program = "rpc-server", name = "w1", files = [],
              args = ["--host", BIND, "--port", PORT], needs = mem(device_mib = 9000))
    w2 = role(fleet.node("box-c"), e, program = "rpc-server", name = "w2", files = [],
              args = ["--host", BIND, "--port", PORT], needs = mem(device_mib = 9000),
              ready_timeout_s = 120)
    host = role(fleet.node("box-a"), e, program = "llama-server", name = "host", serves = True,
                args = ["-m", model, "--host", BIND, "--port", PORT, "--api-key-file", KEYFILE,
                        "--rpc", addr("w1") + "," + addr("w2")],
                needs = mem(device_mib = 6000))
    return plan([w1, w2, host], api = "chat", ready_timeout_s = 300)
```

- **Order.** The roles that do not serve start first, together. A role is ready when its agent says so: when its `role(health=)` path answers 2xx, or, without one, when its port takes a connection. Then `addr("<role>")` in the serving role's args and env becomes that role's address as its agent reported it (the agent's address and the role's port), and the serving role starts. Only the serving role may use `addr()`.
- **One role per node.** An agent runs one launch at a time, so two roles on one node are refused.
- **Time.** The roles that do not serve must be ready within `ready_timeout_s`; the serving role then has `ready_timeout_s` of its own. A role can set its own, `role(..., ready_timeout_s = N)` (1 to 9223372036 seconds, as for the plan: the longest wait the scheduler holds, so a script can return any timeout the Go path computes): the role wins, whether its value is longer or shorter than the plan's. Each role that does not serve is held to its own limit (or the plan's), counted from when the launches were sent; the serving role's counts from its own start. A role that does not serve and misses its limit fails the load with `role <name> on <node> was not ready within <limit> (the role's ready_timeout_s)` (or `(the plan's ready_timeout_s)`). The serving role that misses its limit fails the load with `load timeout (<limit>) passed`, the message of any load past its deadline: it names neither the role nor whose limit it was (the serving role's own, else the plan's). There is no ceiling below that bound, as for the Go load timeout: while any instance is starting, every queue clock stops (queue_timeout does not count, design 8.3), so a plan with a very long timeout whose engine hangs without exiting holds its nodes and suspends queue_timeout for every profile until the timeout or an unload. Keep a script's timeout to what its load needs (the llama library's `load_timeout_s` is the Go formula). A plan whose longest ready timeout (the plan's or a role's own) passes a day (86400 s) gets one WARN line, `script plan ready timeout is over a day`, per profile entry and value; the plan is still used as returned. That is a warning and not a cap on purpose: the Go load timeout has the same gap, and a cap would break parity with it.
- **File facts.** `files.path(rel)` gives the file's `size_bytes` (exact) and `size_mib` (rounded up). `files.stat(rel)` gives a frozen struct with `size_bytes`, or `None` when the catalog has no such file, under the same name and path rules, and the file does **not** join the plan's files: use it to size something by files the launch does not name, such as the other shards of a model. At most 1024 `files.stat` calls per run. Both are read when the script runs; a file that changes on disk does not make a plan stale (a waiting plan runs again every few seconds anyway, and a loaded model keeps its plan), as for `files.path`. Nothing watches model files: the Go path keeps a profile's file size from its first plan until the next configuration change, so a script sees a changed file sooner, at its next run.
- **Files.** Every role's launch is sent the plan's model files (every `files.path()` the script named) unless the role names its own: `role(..., files = [model])` sends only those, and `files = []` sends none. A node whose model source is `push`, or that has no model source, refuses a launch that names a file, so give a role that does not read the model, such as an RPC worker, `files = []`. A `{file:<rel>}` or `MODELS` in the role's own args or env still needs the model source, whatever `files` says. Leaving `files` out keeps the plan's files, as before. `POST /api/plan` and `GET /running` show each role's `files` and `ready_timeout_s`, after the role's own values are applied.
- **Failure.** A role that is refused, fails to start, or exits (while loading or while serving) ends the whole instance: every other role is stopped, the waiting requests get the failure, and a failed load backs off as any failed load. A role's node that is lost ends the instance at once, as for any load.
- **Unload.** The serving role is stopped first; the others once it has exited. Eviction, `ttl`, drain and a force unload of any of the nodes do the same.
- **Keys.** Each role gets its own per-launch key (`KEY`, `KEYFILE`). The scheduler only talks to the serving role. A role the serving role calls can want its key: give the serving role that key with `role_key("<role>")` (the token `{key:<role>}`), **only in the serving role's `env`**, for example `env = {"API_KEY": KEY, "RPC_KEYS": role_key("w1") + "," + role_key("w2")}` with `env = {"API_KEY": KEY}` on each worker. The scheduler fills it in when it sends the serving role's launch, after the other roles were launched; views, logs and `GET /running` keep the token. It is refused in `args` (by the runtime and again by the scheduler), in a role that does not serve, for the role's own key (use `KEY`), and for a role the plan does not have. Exposure is that of `KEY` in env: on a bare node env is visible to `systemctl show` and briefly on the `systemd-run` command line, and in a container it is in `docker inspect`. The agent masks only a launch's own key in its texts, so an agent error that quotes the serving role's env (a failed `systemd-run` quotes every argument) holds the other roles' keys: the scheduler masks every key of the instance (as `{key:<role>}`) in every refusal, exit and log text of its launches before it logs, stores or answers it, and the log relay masks the same keys in the agent, journal and launch lines nodes push to central logging before they are stored. The relay keeps an instance's keys for 15 minutes after the instance ends (at most 512 ended instances), since a failed launch's lines can arrive after its teardown; after that the key is a dead credential, made for one launch that has ended. A line that reaches the relay more than 15 minutes after its instance ended is stored unmasked: for example a line an agent held back while the log store was unreachable (the relay answers 503 and the agent sends its buffer again later). So is a late line after the scheduler has restarted, since the key set is kept in memory only. The keys in such lines belonged to launches that are gone. Launch logs are masked one complete line at a time, so a key split between two reads is masked whole. Only the agent's local log on the node stays unmasked, readable by that node's root; the next agent release fixes that by masking every env value of a generic launch in its error text. There is no `KEYFILE` for another role's key (it would need an agent contract change).
- **Seeing it.** `POST /api/plan` lists every role with its node's free figures and whether it fits; `GET /running` lists every role and, for the roles that do not serve, the address they reported (`addr`); the lease's nodes are the serving node (`host`) and the others (`helper`). The plan's `need_mib` is what counts against the device budgets: device and system memory together on a shared-memory node (one pool), device memory only on a discrete GPU, whose system memory need is shown per role (`ram_mib` beside `free_ram_mib`).
- **Network.** Who connects to what while a multi-role instance runs:
  - the scheduler to every node's agent (50060), as for any load;
  - each agent to its own launch's port, for the readiness check (local);
  - the scheduler to the serving role's port (generic range 50100-50199 on the serving node): its health path and every request;
  - **the serving role's node to each other role's port** (generic range 50100-50199 on that node), at the address its agent reported: this is the one connection a single-role plan does not have. A firewall that lets only the scheduler reach the generic range must also let the serving node in, for the time the instance runs;
  - anything else the engine needs between its roles (a helper calling back, helpers talking to each other) is the engine's protocol, which Potluck does not know: the script's author must say so.
  A role that wants its key (its program reads `KEY`/`KEYFILE` and checks it) is usable only by whoever has that key: the serving role, through `role_key()`. **An engine whose helper protocol has no authentication** (llama's `rpc-server`, for one) cannot take a key at all: while it runs, whoever reaches its port can use it, and only the firewall protects it. Keep such ports reachable from the serving node only.

## One script instance per node

A node runs at most one script instance at a time, even when a second plan's needs fit beside the first: a script load whose role names a node held by another instance of ours evicts it (or waits for it under the hold rules), and a plan never puts two roles on one node. The reasons:
- The agent runs one launch at a time (one `/launch`; a second is refused `busy`), so two programs on one node would need a second agent launch slot, a change to the agent contract.
- The scheduler's node bookkeeping has one holder per node (holds, claims, eviction, drain, node loss and the memory measurements that size the next load), as for llama and command profiles. Sharing a node would make every one of these per-instance.

Lifting it for generic launches is therefore not a small change; it stays for this release.

A script profile cannot be loaded on chosen nodes (`POST /api/load` with `nodes`): its script chooses them; it may read a node name from `req.options`.

## API families

The plan's `api` says which `/v1` routes the instance serves; any other `/v1` route is refused with `400` before it reaches the engine.

| Family | Routes | Notes |
|---|---|---|
| `chat` | every `/v1` route except `/v1/images/*` and `/v1/audio/*` | The request log's figures come from the answer as the plan's `usage` says (below). The request gets only the plan's `request_defaults`, nothing else (no `/props` read). |
| `images` | `/v1/images/generations`, `/v1/images/edits` | One request at a time per instance; the others wait in the profile's queue. No stall rule (the answer is not streamed); each request is bounded by `defaults.images_request_timeout` (0, the default, means 30 minutes). The request log records kind `images` with the number of images as `tokens_out`. |
| `audio` | `/v1/audio/*` | Passed through. |

`GET /v1/models` adds `family` to each script profile's entry (`unknown` until its script has run once).

## Engine settings

`engine_settings` is a configuration section of values for an engine's scripts: per engine, keys to plain values.

```yaml
engine_settings:
  llama:
    ctx_checkpoints: 32
    host_no_mmap: true
```

- **Shape only.** An engine name is spelled as in the engine store; a key is a lower-case letter then lower-case letters, digits or `_` (at most 64 characters, 64 keys per engine); a value is a string (one line, at most 1024 bytes), a number or a boolean. Lists, objects and `null` are refused. Potluck never reads a key: what it means is up to the scripts.
- **Read here, changed by import.** It lives in the stored configuration and shows in `GET /api/config`, `GET /api/config/engine-settings` (read-only: there is no route that writes it alone) and the export. To change it, export the configuration, edit its `engine_settings`, and import it back with the export's revision in `If-Match`, so a change made meanwhile is not overwritten (the import needs the `settings` permission). Every import that changes it is a revision with one audit entry per engine whose settings changed (section `engine_settings`, action `import`), and it rolls back with the rest. A bad shape is refused at import and nothing is written.

  ```sh
  curl -s $H/api/config/export > cfg.json
  rev=$(jq .revision cfg.json)
  jq '.engine_settings.llama = {"ctx_checkpoints": 32, "host_no_mmap": true}' cfg.json > new.json
  curl -s -X POST "$H/api/config/import?replace=1" -H "If-Match: $rev" \
       -H "X-Comment: llama settings for the twins" -d @new.json
  ```
- **In a script.** `engine_settings("<engine>")` returns that engine's settings as a frozen dict in key order, `{}` when there are none. A whole number is an `int` however it was written, other numbers are `float`s: a setting written `1.0` arrives as the `int` `1`, so `str(v)` is `"1"`, not `"1.0"` (a library that prints a setting for an engine flag gets the whole number). A library loaded with `load()` can call it too.
- **A change re-runs waiting plans only.** A waiting request's plan that read the changed engine's settings is dropped and the script runs again with the new ones, as after a profile edit; a run still under way when any engine's settings change is run again too (what it will read is not known yet). A model that is already loaded is **not** marked stale and is **not** reloaded: it keeps running with the plan it was launched with. This is the same as for a `kind: llama` instance when the `defaults` settings change today (the stale mark compares the profile only). To apply new settings to a loaded model, unload it (`POST /api/unload`) and load it again.
- **Going back to an image without engine settings.** An empty section is not written: a configuration that never set `engine_settings` is stored and exported exactly as before, and an older image reads it as before. With the section set, an older image ignores it, lists it under `stored_config.unknown_fields` in `GET /api/system` (one WARN at start), and answers every configuration write with `409 unknown_stored_fields` until a write is forced (`?force=1`), which drops the settings; its strict import also refuses an export that carries the section. Its scripts have no `engine_settings()` and no node `link_mbs`, so the plan of a profile whose script or library uses either fails (`undefined: engine_settings`, or no `.link_mbs` field). So, on the newer image before switching: export the configuration, delete its `engine_settings` key and import it back with the export's revision in `If-Match`; and give each such profile a script and a library that do not use them. For the llama twins that is the `single.star` of before this step, with the settings back in its `CL` table and `ready_timeout_s` set in its options, and an `engines` pin on a llama build whose `lib/llama.star` predates `cluster_settings`.

## Request defaults and usage

Two optional arguments of `plan()` tell the proxy how to talk to the engine about token figures. Both are checked when the plan is made, so a bad one refuses the load with its reason, and `POST /api/plan` shows both under `script`.

```python
return plan(roles, api = "chat",
            request_defaults = {"/stream_options/include_usage": True},
            usage = {"tokens_reused": "/usage/prompt_tokens_details/cached_tokens"})
```

**`request_defaults`** maps a JSON pointer to `True`. The proxy inserts the key into a request body that does not have it. Rules:
- **Allowlist.** Only keys from a fixed list in core (`internal/wiremap`, `Insertable`) are accepted, and only with the value `True`. Each key only asks the engine to report more: `/stream_options/include_usage` (OpenAI's final usage event of a stream) and `/timings_per_token` (llama-server's timings on every event). Anything else is refused. That includes every sampling or output setting (temperature, seed, min_p and so on), so a profile can never change what a client gets through this argument.
- **Never overrides.** A key the client sent stays exactly as sent, whatever its value.
- **What the client sees.** Neither key changes the generated text, but both change what the client receives:
  - `/stream_options/include_usage` makes the engine send one more event at the end of the stream, after the last text and before `[DONE]`: `"choices": []` with the `usage` object. A profile that sets it hands that event to every streaming client that did not ask for it. A client that reads `choices[0]` of every event without checking fails on it. Clients that want a stream's token counts already send the key themselves, and for them nothing changes: an OpenAI SDK caller passing `stream_options={"include_usage": True}`, or LangChain's `ChatOpenAI(stream_usage=True)`. A client that sent `false` keeps `false` and gets no extra event.
  - `/timings_per_token` adds a `timings` object to each event the client receives. The events and their text are otherwise the same.
- **Only when they apply.** A key is inserted only in these cases:
  - into a JSON object with `"stream": true`;
  - on `/v1/chat/completions` and `/v1/completions`;
  - not for a benchmark's requests (`X-Bench-Run`);
  - when `requests_live_timings` is on, the same switch and the same requests as the built-in rewrite of a `kind: llama` profile.
- **Families.** Only an `api = "chat"` plan may have request defaults. The images and audio families have no streamed text to report on, and audio bodies are multipart, which is never rewritten.
- **Byte for byte.** The key goes in right after the opening brace of its object, and every other byte stays. A nested key whose parent is missing gets that parent (`"stream_options":{"include_usage":true}`). A parent that is not an object is left alone.
- **Plain bodies only.** A body is passed on unchanged when the object an insert decides on (the top level, or the parent of a nested key) names a key twice or spells a key with an escape (`"stre\u0061m"`): which member an engine reads is then its own choice, so no insert is safe. A body with a byte-order mark, or anything but one JSON object (JSON whitespace around it is fine), is passed on unchanged too.

**`usage`** maps a request-log field to where the answer keeps it:
- **Fields.** `tokens_in`, `tokens_reused`, `tokens_out`, `prefill_tps`, `decode_tps`, `prefill_ms` and `decode_ms`.
- **Values.**
  - A JSON pointer, or a list of them: the first one that gives a number wins.
  - For a token count, a sum such as `"/timings/prompt_n + /timings/cache_n"`. The first term must be there; each further term is added when it is.
  - An empty list leaves the field unread.
- **The OpenAI default.** A field the mapping does not name is read from the OpenAI `usage` object: `prompt_tokens`/`input_tokens`, `completion_tokens`/`output_tokens`, and `prompt_tokens_details`/`input_tokens_details.cached_tokens`. Rates and times have no OpenAI place.
- **How a pointer is read.** The first segment names an object key. The object read is the last complete one under that key at the end of the answer, then the pointer walks into it. A stream's end holds many events, so the pointer is not anchored at one document's root. A pointer therefore has at least two segments, for example `/usage/prompt_tokens`. A digit-only segment indexes an array (on an object it is a key). A segment that could only be a bad index is refused: `-` alone, a signed number such as `-1`, or a leading zero such as `01`.
- **Bounds.** Segments use letters, digits, `_` and `-`. At most 128 bytes and 8 segments per pointer, 4 alternatives per field, 3 terms per sum.

**A plan without `usage`** gets the built-in reader. It reads the OpenAI `usage` object and llama-server's `timings`, as for a `kind: llama` profile. **A plan without `request_defaults`** gets nothing inserted. The llama library's `REQUEST_DEFAULTS` and `USAGE` reproduce the built-in handling exactly ([examples/engines/llama](../examples/engines/llama/README.md)); a later step makes the OpenAI mapping the default and moves the llama one out of core.

The live figures of a running request are still read the built-in way: prompt progress, and the timings of each event when the request asked for them.

### First token

This applies to every profile, of any kind. The request log's `first_token_at` is when the first token arrived:
- **In an event stream:** the first `data:` event that carries generated text, in one of the recognised shapes. These shapes are the contract (`internal/proxy/firsttoken.go`):
  - OpenAI chat and completions: a choice's `delta` with `content`, `reasoning_content`, `reasoning`, `tool_calls`, the legacy `function_call`, `refusal` or `audio`; a completion choice's `text`.
  - The Responses API: a `response.*.delta` event with a `delta`, or a partial image.
  - Anthropic messages: a `content_block_delta` with `text`, `thinking` or `partial_json`.
  - llama-server's native completion: `content`. Ollama's shape: `message.content`, `thinking` or `tool_calls`, or `response`.
  - Audio and images: `speech.audio.delta`, `transcript.text.delta`, and `image_generation.*` or `image_edit.*` events with an image.
- **Event framing.** Lines end in LF, CRLF or a bare CR. An event's data may span several `data:` lines. A last line with no line end still counts when the stream ends.
- **Not tokens:** comment lines (the keep-alives a server sends while it reads a long prompt), role-only events, prompt-progress events, error events, events that only end the answer (a finish or stop reason, usage) and `[DONE]`.
- **A stream of no recognised shape** (another engine's events): once it ends, or has sent 8 such data events, `first_token_at` is the time of its first data event, never of a comment. That is the first data, not proof of a token. The request log has no column to mark it; the proxy knows it (`Live.FirstTokenIsFirstData`). It is never set by a stream that has any recognised event.
- **For a JSON answer:** its first byte.
- **No generated text at all** in a recognised stream (an empty completion, an error before any token): the row has no `first_token_at`, whatever keep-alives came first.

The field keeps its name everywhere (the `first_token_at` column of `usage.db`, `/api/requests`, the observability record's `ttft_ms` and `ttft_from_queued_ms`); only what it measures changes. This holds from the release that carries this change, v119.5 (see [releases.md](releases.md), "First token is the first generated text"; see the release record for the switch time). Medians or charts over the request log across the v119.5 release mix first-byte and first-text figures. Rows written before that release keep the old meaning: the time of the first byte of the stream, so a prompt read for longer than about 30 s shows about 30 s (the first keep-alive; issue #31). From that release on:
- `first_token_at`, and the `ttft_ms` and `ttft_from_queued_ms` derived from it, give the real prefill time on such requests.
- The decode rate counted from the stream since the first token is higher for them. That is a live row's `decode_tps`, and the stored `decode_tps` of a request cut short before the server's own figure came.
- A stream that ends with no generated text no longer gets a first-token time (before, the first event of any kind set one).
- Nothing else changes: the server's own figures (`tokens_*`, `prefill_tps`, a finished request's `decode_tps`) are read as before.

## Seeing it

- `POST /api/plan {"model": ...}` runs the script and shows `script`: the plan's roles (engine, build, runtime, node, args, `device_mib`, `ram_mib`, and the node's free figures with the fit check), or the script's error with its position. The action is `start`, `evict`, `queue` or `reject` as for any profile.
- `GET /running` and `GET /api/status` show `script` for a loaded script instance: engine, build, runtime, node and needs, and `measured_peak_mib`, the most the node gave up for it after it was ready (kept for this run of the scheduler only, per profile, node kind and build; shown, never used in place of the stated need).

## Settings and environment

| Name | Default | Does |
|---|---|---|
| `defaults.images_request_timeout` | `0` (30 min) | Longest time one images request may run. |
| `engine_settings.<engine>.<key>` | none | Values for an engine's scripts, read with `engine_settings("<engine>")` (above). |
| `LLM_SCHEDULER_ENGINES_DIR` | `<data-dir>/engines` | The engine store. Opened before the scheduler starts. |
| `LLM_SCHEDULER_TOOLS_PLATFORM` | this machine's, e.g. `linux-x86_64` | Which `tools/<platform>/` of a package `probe` runs. |
| `LLM_SCHEDULER_ENGINE_IMPORT` | `on` | `off` turns `POST /api/engines/import`, `POST /api/engines/rescan` and `DELETE /api/engines/{engine}/{build}` off (403). Any other value is off. |
| `LLM_SCHEDULER_ENGINE_IMPORT_MAX_BYTES`, `_MAX_FILES`, `_MAX_FILE_BYTES`, `_MIN_FREE_BYTES` | 16 GiB, 10,000, 8 GiB, 1 GiB | The limits of one import ([engine-packages.md](engine-packages.md#import)). |
