# Engine packages

An engine package is a versioned set of files Potluck stores and hands to agents: programs for each platform, or a container image reference, plus an optional script library and tools. Potluck's core does not know what the engine is; it stores, verifies and serves the package. Values a package's scripts need from the cluster (an engine's own settings) go in the configuration's `engine_settings.<engine>` section, which scripts read with `engine_settings("<engine>")`, not in the package ([script-profiles.md](script-profiles.md#engine-settings)).

## Where they live

The store directory is set by the environment variable `LLM_SCHEDULER_ENGINES_DIR`; the default is `<data-dir>/engines`. A missing or empty directory is normal: Potluck starts and lists nothing. A package that fails a check is skipped, never a start-up failure, and `GET /api/engines` lists it under `problems` with the reason.

```
<store>/<engine>/<build>/
  engine.json
  lib/*.star              optional script library
  tools/<platform>/...    optional programs the scheduler runs itself
  <platform>/...          programs for nodes, one folder per platform key
<store>/.active.json      which build is active per engine (written by Potluck)
```

`engine`, `build` and platform keys match `[a-z0-9][a-z0-9._-]{0,63}`. The platform keys `lib` and `tools` are reserved.

## engine.json

```json
{
  "schema": 1,
  "engine": "example",
  "build": "2026-12-01-a",
  "runtime": "program",
  "platforms": {
    "linux-x86_64-cuda": {"files": [
      {"path": "server", "sha256": "<64 hex>", "size": 123, "mode": "0755"}
    ]}
  },
  "tools":  {"linux-x86_64": {"files": [{"path": "probe", "sha256": "<64 hex>", "size": 45, "mode": "0755"}]}},
  "lib":    [{"path": "lib/plan.star", "sha256": "<64 hex>"}]
}
```

A container package has `"runtime": "container"` and `"image": {"ref": "registry/name@sha256:<64 hex>"}` instead of `platforms`.

| Field | Rule |
|---|---|
| `schema` | `1`. |
| `engine`, `build` | Must equal the folder names. |
| `runtime` | `program` (needs at least one platform, no image) or `container` (needs an image, no platforms). |
| `image.ref` | A digest reference. A tag is refused. |
| files `path` | Relative, forward slashes, no `..`, no leading `/`, no `:` or `\`. |
| files `sha256`, `size` | Required; checked against the file. |
| files `mode` | Octal, `0000` to `0777`; default `0644`. |
| `lib` | Paths are `lib/<name>.star`, 1 MiB at most each. |
| unknown fields | Refused. |

Every file under the package folder must be listed, must be a regular file (no links), and nothing unlisted may be present. A package that fails any check is refused whole.

Profiles of `kind: script` name engines from this store ([script-profiles.md](script-profiles.md)).

## Import

Potluck imports packages while it runs; nothing needs a restart and no running model is touched. A package build travels as **one archive**: a tar, or a gzip-compressed tar (`.tar.gz`, `.tgz`), whose root holds `engine.json` and the platform, `tools` and `lib` folders (or one top folder that holds them, as `tar -czf x.tgz mybuild/` makes). Zip is not taken: a zip is read from its end, so it cannot be checked as it streams in; `llm-scheduler engine pack` makes the tar from an unpacked folder.

`POST /api/engines/import` (or `llm-scheduler engine import`, below):

1. The archive is streamed into a staging folder **inside the store** (`<store>/.staging-*`), never held in memory. Each entry is checked as it arrives: only regular files and folders (a symbolic link, hard link, device or FIFO is refused with its name; replace a link by a copy of its target, which `engine pack --follow-links` does); names must be clean relative paths (no leading `/`, no `..`, no `\`, `:` or control characters; a leading `./` is dropped, nothing else is rewritten); a name may appear once; and the limits below hold.
2. The staged tree gets the **same full verification as at open**, every file hashed: the `engine.json` rules, every listed file present as a regular file with its size and sha256, and no unlisted file.
3. It is moved into `<store>/<engine>/<build>/` with one rename, its verification stamp is written, and it is listed by `GET /api/engines` at once.

Import **never changes the active build**: activation is always `POST /api/engines/{engine}/active` (`engine activate`). (The Go function `Dir.Import(folder)`, used by tests and tools, still makes the first build of an engine active.)

| Case | Answer |
|---|---|
| a new build | 201 |
| the build is in the store with exactly this content (same `engine.json` sha256; both were fully verified) | 200, `"unchanged": true`, nothing written |
| the build is in the store with other content | 409; import it under a new build name, or add platforms with merge |
| another import is under way (the store takes **one at a time**, so the free-space reserve is never raced past) | 429 with `Retry-After: 30`: "another engine import is under way" |
| the client sends nothing for the idle timeout, or the whole upload takes longer than its timeout | 408 with which limit ran out |
| the client's stream breaks off | 400 ("the archive's stream broke off") |
| an unsafe entry, not a tar, no `engine.json`, a failed check | 400 with the reason |
| over a limit | 413 |
| the store's disk would keep less than its reserve, or is full | 507 |
| `engine_import` is off | 403 |

A failed or cancelled import (a client that disconnects included) removes its staging folder; staging folders left by a crash are removed when the store is opened. A rescan does not touch the staging folder of an import that is under way.

**Limits** (environment of the scheduler, read at start, shown in `/api/system` under `engines.limits`):

| Variable | Default | Bounds |
|---|---|---|
| `LLM_SCHEDULER_ENGINE_IMPORT_MAX_BYTES` | 16 GiB | the sum of the files' sizes; the archive itself may be that plus tar's overhead (`max_archive_bytes`) |
| `LLM_SCHEDULER_ENGINE_IMPORT_MAX_FILES` | 10,000 | file entries |
| `LLM_SCHEDULER_ENGINE_IMPORT_MAX_FILE_BYTES` | 8 GiB | one file |
| `LLM_SCHEDULER_ENGINE_IMPORT_MIN_FREE_BYTES` | 1 GiB | free space the store's disk keeps: a file that would leave less is refused (507). Read with statfs, on Linux only |
| `LLM_SCHEDULER_ENGINE_IMPORT_TIMEOUT` | 60m | the whole upload, from the request to the archive's last byte (Go duration: `90s`, `30m`); 16 GiB at 11 MB/s takes about 26 minutes. Verifying what was received (every file hashed) may take 15 minutes more and stops if the client goes away; the whole import is bounded by this timeout plus those 15 minutes |
| `LLM_SCHEDULER_ENGINE_IMPORT_IDLE_TIMEOUT` | 2m | the longest wait for the client's next bytes |

A CUDA build of about 2 GB is well inside them.

### Adding a platform to a build (merge)

A script names one build of an engine, and every node it places a role on takes that build's folder for its own platform. So the Vulkan and CUDA programs of one upstream release belong under one build, even when they are packed at different times. `POST /api/engines/import?merge=platform` (`engine import --merge`) takes an archive that is a complete package on its own, with the same engine, build and `runtime: program`, and:

- adds the platforms and tools platforms the build does not have;
- accepts a platform the build already has only with exactly the same file list (path, size, sha256, mode), and leaves it alone;
- accepts a `lib` only if it is exactly the build's `lib`;
- refuses (409) anything that would change a file the build already holds.

The merged build is assembled beside the old one (the old files hard-linked, or copied where links are not possible after a check that the copy leaves the free-space reserve; never rewritten, and their modes never changed, since a link shares the live build's file), a merged `engine.json` is written, the **whole** build is verified again with every file hashed, and the new folder takes the old one's place in one step (`renameat2` with `RENAME_EXCHANGE` on Linux; two renames elsewhere). Where the two renames are used, the old build sits in `<store>/.staging-aside-*` between them: if the second rename and the way back both fail, the error says where it is, and the next rescan or start puts it back; after a crash between them the next start puts it back too. Until then the build is listed with no folder, and an import, merge or removal of it is refused (409, "rescan"), so a merge cannot build on a missing folder and drop the old platforms; a merge also checks, before it builds anything, that every file the build lists is in its folder at its listed size (409, "rescan", otherwise). Only a whole aside is ever put back: an old copy is deleted by renaming it to `.staging-removed-*` first, and a removal deletes any aside of its build first, so a build removed on purpose never comes back. The active build does not change. A merge of a build that is not in the store is a plain import.

**What a merge changes without an activate.** A merge into the build that is **active** (or that a profile names) ships the added platform's programs at once: the next placement on a node of that platform fetches and runs them, with no `engine activate` step and no profile edit; nodes of the platforms the build already had keep getting the same bytes. A merge can also add `tools/<platform>` for the scheduler's own platform to a build that a profile's script already calls `probe()` on: that profile's next plan then runs the new tool on the scheduler's machine (in the probe sandbox, [script-profiles.md](script-profiles.md#what-runs-on-the-scheduler-machine)), again with no profile edit. Treat a merge into a build in use like an activation.

### Rescan and removal

`POST /api/engines/rescan` (`engine rescan`) reads the store's folder again, for packages placed or removed by hand: a build that now passes is listed, a build that fails is listed under `problems` and not served, and the answer names what was added and removed. Files unchanged since their stamp are not hashed again. Loaded instances keep running; the active choice is read from `.active.json` as stored and never changed by a rescan.

`DELETE /api/engines/{engine}/{build}` (`engine rm`) removes a build. It is refused (409) while it is the active build of its engine and the engine has another build to make active (an engine's last build: below), and while anything uses it, which the answer lists under `uses`: an instance of a script profile whose plan names it (starting, ready or stopping), a queued request's plan that names it, a script profile that pins it in its `engines` field (`profile <name> (pinned by its engines field)`, read from the configuration, loaded or not, until the profile changes), a script profile that does not pin the engine and whose options or script name the build as a whole word (`script_mention` below; loaded or not, until the profile changes; the text of a library file it loads is not searched for the build's name), a profile script that is running (it may have picked the build already; the answer says to try again when it has planned), or a node that holds its engine set. A plan whose build was removed after its script ran is refused at the scheduler ("no longer in the engine store") before anything is sent to a node. The uses are read once before anything changes and again once the build is no longer listed (so no new plan can pick it in between); if the scheduler does not answer, the removal is refused. A refusal whose every reason passes by itself (a running script, a scheduler that did not answer) carries `Retry-After: 5`; one with any other reason (the active build, an instance, a queued plan, a node) does not. A refusal gives every reason that applies in one answer: `reasons` lists them, the active build first, then the uses (also under `uses`), and the message names them all.

Which nodes hold a set is what their agents report: every heartbeat of a 0.1.13 agent carries `engine_sets`, the sets it has fetched and keeps (agent contract 6.17), and the pool keeps each agent's last heartbeat (`pool.EngineSetHolders`). Removal fails closed on what it cannot know:

| Node | Counts as holding the build |
|---|---|
| Online, its last heartbeat lists the set | yes: `node <name> (holds the set)` |
| Lost (offline), its last heartbeat listed the set | yes: `node <name> (offline since <UTC>; its last report lists the set)`, until it comes back and reports otherwise, or is removed |
| Registered, no heartbeat yet (the first seconds) | yes, for every build: `node <name> (registered, no report yet: what it holds is not known)` |
| Known from the previous run, not registered since this start | yes, for every build: `node <name> (not back since the restart: what it holds is not known)` |
| Left the pool (its agent deregistered at uninstall), or removed by the owner | no |

A node lets go of a set by evicting it (the agent's LRU under its `--engine-budget-mib`); its next heartbeat says so and the removal goes ahead. For a machine that is gone for good, `DELETE /api/nodes/{id}` removes it from the pool, after which it no longer counts. In fleet membership (no agents) no node holds anything. An agent whose heartbeat has no `engine_sets` holds none. The folder is then renamed out of place in one step and deleted, with its stamp. A build that is on disk but failed its check can be removed too (if `.active.json` names it, that stale choice is dropped). A profile that names a removed build fails at its next plan with the script's error.

#### An engine's last build

Once a build of an engine is active (`POST /api/engines/{engine}/active`), no route clears the active choice, so an engine whose only build was active could not be removed before. `DELETE` of the engine's last build, the only one listed, is allowed even when it is active, and the engine leaves the store with it.

Since the engine itself goes, it is refused (409, every reason in `reasons`) while anything may still use the engine at all. That covers the build's own uses above (instances, queued plans, running scripts, a pin of this build, nodes that hold its set, an entry of the scheduler machine's allowlist that names it; a running local role is an instance), plus:

| Use | Reason in the answer |
|---|---|
| An engine the registry knows (`engine.Lookup`, the check that decides which engines a non-script profile may name; today `llama` and `generic`): a profile can name it without a script, and the built-in kinds move onto its package. Before this, the active-build rule kept it; this rule keeps it the same. | `engine <engine> is a registered engine (profiles may name it without a script): its last build is not removed through the API` |
| A profile, of any kind or stage (test profiles too), whose `engines` field pins the engine to another build | `profile <name> (stage <stage>): its engines field pins engine <engine> to build <build>; remove <engine> from its engines field, or delete the profile` |
| A `kind: script` profile whose script names the engine with a literal: `load("@<engine>//<file>.star")` or `engine("<engine>", ...)` | `profile <name> (stage <stage>): its script names engine <engine> at line 2: load("@<engine>//split.star"), line 6: engine("<engine>"); change or remove those lines, or delete the profile` |
| A `kind: script` profile whose script calls `engine()` with a name that is not a string literal: a module constant (`ROLE = "<engine>"` then `engine(ROLE)`), a variable, an expression. Which engine that is is known only when the script runs, so it counts for **every** engine's last build. | `profile <name> (stage <stage>): its script names its engine indirectly at line 3: engine(ROLE), so it cannot be proved not to use engine <engine>; write the engine's name there as a literal (engine("<name>")), or delete the profile, then remove the build again` |
| A library file the profile loads (from any listed build of each engine it loads from, and on through the loads in those files) that names the engine, names one indirectly, or does not parse | `profile <name> (stage <stage>): it loads from engine <lib-engine>, whose library file @<lib-engine>//pick.star (build <b>) names engine <engine> at line 2: engine("<engine>"); stop loading from <lib-engine>, remove that build of <lib-engine>, or delete the profile` (or `... names its engine indirectly at ...`) |
| A configuration write between the two reads of the uses (below) | `the configuration changed while the engine's last build was being removed (revision R, now R2); try again`, with `Retry-After: 5` |

**How the script check works.** It fails closed: a profile that cannot be shown not to name the engine counts. The script is read from its syntax tree, with the same Starlark dialect that runs it (`script.EngineMentions`). What counts:

- every `load` of `@<engine>//...`;
- every call `engine("<engine>", ...)` whose name is a string literal (positional or `name=`);
- every call of `engine()` whose name is **not** a string literal (`engine(ROLE)`, `engine(n)`, `engine("gam" + "ma")`, `engine()`), whatever engine is being removed;
- every other appearance of the built-in `engine` than called by its name, whatever engine is being removed: an alias (`E = engine`), an argument (`mk(engine)`), an element (`[engine][0]`, `{"e": engine}`), a default (`def f(e = engine)`), a lambda, a binding of the name (`def engine`, a parameter or loop variable named `engine`, `load(..., engine = "x")`), a load of a library symbol named `engine`. Starlark has no other way to reach a built-in (no `eval`, no `getattr` on the module), so the scan sees every use. Not counted: a keyword argument's name (`f(engine = 1)`) and an attribute (`x.engine`);
- the same in the library files the profile loads. A load reads the file from the build the profile pins, else from the active build; since either may change, every listed build of that engine is read, and the loads in those files are followed.

A comment or a string that is only data is not a mention, and neither is another engine whose name starts the same (`@<engine>ray//`).

**The way out of a refusal** is never a flag that skips the checks. It is what the reason says: write the engine's name as a literal in the script, stop loading the library (or remove the build of the other engine whose library names it), or delete the profile; then `DELETE` again.

A script that is changed after the removal to name the engine meets the script error `engine: no engine "<engine>" (or it has no active build)` at its next plan, or for a load `no engine "<engine>"`; the load is refused before anything is sent to a node.

**Atomic.** The uses are read under the store's import lock, so no import or removal runs at the same time and "last build" cannot change. The configuration is read as the configuration service has **committed** it, which is before the scheduler applies a write, and at one revision. The reads happen twice:

1. Once before anything changes.
2. Again once the build is no longer listed.

What that gives:

- A load that starts between the two reads is a running script at the second read, and puts the build back.
- A load that starts after the unlisting finds no engine.
- A configuration write committed between the two reads, even if not yet applied, refuses the removal. A write committed after the second read comes after the removal: like any profile that names an engine the store does not have, it fails at its next plan.
- A refusal at the second read lists the build again. For the moment it was unlisted (one read of the uses), a load resolving the engine got "no engine", which is a short false failure.

**After the removal.**

- `.active.json` no longer names the engine, and the answer and the audit entry say `"dropped_active": true, "last_build": true, "engine_removed": true`. `engine rm` prints that the engine is no longer in the store.
- If a folder of the engine that failed its check is still on disk, the engine is not gone. That folder is listed nowhere and resolves nothing, and `engine list` shows it under `problems`. The answer then says `"last_build": true, "engine_removed": false`, and `engine rm` says the folders are still there. Whether a folder is left is read by the store under its import lock, as part of the removal, so an import of the engine that comes right after cannot change the answer; a file in the engine's folder that is not a folder (a stray note) is not a build and does not count. Remove each with `DELETE` of its build.
- An engine with the same name can be imported again later. An import through the API never activates a build (as for any import, above), so the engine then has **no active build** until `POST /api/engines/{engine}/active` (`engine activate`); a profile asking for the engine without a build or pin gets `no engine "<engine>" (or it has no active build)` until then.
- If `.active.json` cannot be written (a disk error), the removal is still done: the answer is 200 with a `warning` saying so, the audit entry has `active_not_saved`, the scheduler logs it, and `engine rm` prints the warning. The file then still names the removed build, as it does after a crash between the folder's removal and the write. The store treats a choice that names a build neither listed nor on disk as no choice: the engine has no active build, `engine activate` sets one as for any engine, and the next write of `.active.json` leaves such a choice out (only the Go `Dir.Import(folder)` of tests and tools, which makes an engine's first build active, would otherwise have been held back by it). A choice naming a folder that is on disk but failed its check is kept.

**Why a removal is refused, for a tool.** Every 409 of `DELETE /api/engines/{engine}/{build}` that has reasons lists them three times: `reasons` (all of them, prose), `uses` (the uses, prose, as before) and `uses_detail`, one object per entry of `reasons`, in the same order, with the same text as `message`. A tool reads `kind` and the fields it names instead of matching the prose. The kinds are a fixed set; a new one is an API change and is added here.

| `kind` | Fields besides `message` | Means |
|---|---|---|
| `active` | | The engine's active build, and the engine has another build to make active |
| `instance` | `profile` | An instance of the profile runs on the build |
| `queued_plan` | `profile` | A queued plan of the profile names the build |
| `script_running` | `profile` | The profile's script is planning and may name any build; passes by itself (`Retry-After`) |
| `pin` | `profile` | The profile's `engines` field pins this build |
| `scheduler_unknown` | | The scheduler did not answer; passes by itself |
| `node` | `node` | The node holds the build's set, or may (offline, no report yet, not back since the restart) |
| `registered_engine` | | The engine is built in (last build only) |
| `profile_pin` | `profile`, `stage` | The profile pins another build of the engine (last build only) |
| `script_mention` | `profile`, `stage`, `line` | The profile's script names the engine; `line` is the first (last build only). For any other build: an option or a string of the script names the build as a whole word, and the script (or a library it loads) may use the engine; `line` is absent when an option names it. A profile whose `engines` field pins the engine counts by its pin only |
| `script_indirect` | `profile`, `stage`, `line` | The profile's script calls `engine()` with a name that is not a literal, or uses the built-in as a value (`E = engine`) (last build only) |
| `script_unreadable` | `profile`, `stage` | The profile's script does not parse (last build only) |
| `library_mention` | `profile`, `stage`, `library`, `line` | A library file the profile loads names the engine; `library` is `@<engine>//<file> (build <build>)` (last build only) |
| `library_indirect` | `profile`, `stage`, `library`, `line` | A library file the profile loads names an engine indirectly (a non-literal name, the built-in as a value), or does not parse (last build only) |
| `config_changed` | | The configuration changed while the last build was being removed; passes by itself |
| `local_allowlist` | `entry` | The scheduler machine's allowlist (`LLM_SCHEDULER_LOCAL_ENGINES`) names the build with the digest it has now: a local role may start from it at any plan. Remove the entry and restart the scheduler first. An entry that pins other content does not count (it cannot run; removing that build is how it is replaced) |

**Sets on nodes.** No node can still hold the set when the removal goes ahead: a node that reports it is a use.

- A RAM-only node drops a set as soon as no launch uses it (EvictIdle), so an idle set there never blocks the removal.
- A node with a disk folder keeps idle sets until its LRU budget evicts them. Until then it is named as holding the set, and the removal waits for it (or for `DELETE /api/nodes/{id}` of a machine that is gone).
- A node that left the pool and comes back with the set still on its disk holds files nothing can name any more: no plan can place a role on a removed build, and its LRU evicts them in time.

**Going back to an older scheduler image.** The previous image reads the store unchanged: the engine's folder is gone and `.active.json` simply has no entry for it (or, after a failed write, an entry for a build that is not there, which it ignores too). `scripts/engines-older-check.sh <ref>` checks it, with `<ref>` the release being replaced (required; the release gate runs it, [release gates](release-gates.md)): it builds the scheduler of `<ref>` and runs `TestOlderSchedulerServesOnAStoreAfterALastBuildRemoval`, in which this build removes an engine's last build, the store gets such a leftover entry, and the older scheduler starts on it, lists the other engine with no problems, serves a request, and imports and activates the removed engine again. The test is skipped in a plain `go test ./...`. Last run against main at 404efe0e: passed.

### Who may, and the switch

The three routes need the `settings` permission, as every other configuration write; a request without a key is the default user (the API is keyless on the LAN by design). **`LLM_SCHEDULER_ENGINE_IMPORT`** (`on`, the default by the owner's choice: keyless like the rest of the API, or `off`) turns all three off (403); any other value turns them off and logs why. It is an environment setting of the scheduler's machine on purpose: a switch the keyless API could flip would guard nothing. `GET /api/system` shows it as `engines.engine_import`, and `GET /api/engines` as `engine_import`. What import adds to what a LAN client could already do is in [script-profiles.md](script-profiles.md#threat-model).

Every import is audited in section `engines` (action `import`, target `engine:<engine>/<build>`): who, when, the platforms and tools after, what a merge added, file count, bytes, the archive's size and sha256, the `engine.json` sha256, the build's `digest` and `platform_digests` after the import ([digests](#digests)), and the comment (`?comment=` or `X-Comment`). A refused import is audited as `import_refused` with the reason and what was read of the archive. A removal is `delete`, with the removed build's digests (and its tags and note, if it had any) under `before`; an activation is `update` (target `engine:<engine>`) with the build and its digest before and after; a label change is `update` (target `engine:<engine>/<build>`) with the tags and note before and after and the build's digest; a rescan that changed the list is `update` (target `engines:rescan`). So a build removed and imported again under the same name with other bytes shows as two `import` entries with different digests. File contents are never logged.

## Verification stamps

Every file is hashed in full at import (and again by a merge). That full check leaves a stamp at `<store>/.verified/<engine>/<build>.json`: for each program and tool file, the size and modification time it had when its sha256 matched, and the sha256 of the `engine.json` it was checked against. When the store is opened (every scheduler start) a file whose size and modification time still match its stamp, under the same `engine.json`, is trusted without reading it, so a start does not read the whole store. Any other file is hashed again; a package with a file that fails is refused whole and listed with the reason, and its stamp is removed. A missing or unreadable stamp means a full check, which writes a new one. Everything else (the `engine.json` rules, file types, no unlisted file, the `lib` files, which are small) is checked at every open.

A stamp guards against what a store suffers in practice (a truncated copy, a replaced file, a restore from elsewhere); it is not a defence against someone who can write the store folder, who could rewrite `engine.json` as well. Agents check every file's sha256 again when they fetch it, whatever the store trusted. A file changed on disk since it was verified is not served (409).

## Making packages: `llm-scheduler engine`

The `llm-scheduler` binary makes packages on any machine and manages a running scheduler's store through its API. It never writes into a scheduler's data folder.

| Command | Does |
|---|---|
| `engine manifest <dir> [--engine E --build B] [--exec PATTERN]... [--follow-links] [--image REF]` | Writes `<dir>/engine.json`: every file under `<dir>/<platform>/`, `<dir>/tools/<platform>/` and `<dir>/lib/` with its sha256, size and mode. A file matching an `--exec` pattern (its path in the platform folder, or its base name; `path.Match` syntax) or with an executable bit gets `0755`, any other `0644`. Names and modes already in `engine.json` are kept unless a flag says otherwise, so it also refreshes a manifest after files changed. A file at the top other than `engine.json` is refused. `--image` makes a `runtime: container` manifest. |
| `engine pack <dir> -o <archive> [--manifest ...] [--follow-links]` | Writes `engine.json` first and then every listed file, each checked against its listed size and sha256 as it is written; an unlisted, missing or changed file is an error and no archive is left. `--follow-links` (for `manifest` and `pack`) takes a link as a copy of its target only when the target is inside the folder; a link to an absolute path or out of the folder is refused. `.tar.gz`/`.tgz` is gzip, `.tar` plain. `--manifest` runs `engine manifest` first (with the same flags). The same folder always gives the same archive. |
| `engine import <archive> [--merge] [--comment TEXT]` | `POST /api/engines/import` (`--merge`: `?merge=platform`). Prints what was imported and how to activate it. |
| `engine list [--tag T] [--json]` | `GET /api/engines` as a table: each build's digest (first 12 hex digits), tags, and each platform as `<platform>@<digest>`, then the problems. `--tag`: only the builds that carry the tag. |
| `engine show <engine>/<build> [--json]` | `GET /api/engines/{engine}/{build}`: the digests, tags, note, the profiles that pin it, and every file with its mode, size and sha256. |
| `engine tag <engine>/<build> [+TAG]... [-TAG]... [--note TEXT \| --clear-note] [--comment TEXT]` | `PATCH /api/engines/{engine}/{build}`: `+TAG` adds, `-TAG` removes. A tag named like one of the command's flags (`url`, `key`, `note`, `clear-note`, `comment`, `h`, `help`) goes after `--`. `--note ""` and `--clear-note` both clear the note. With no change it prints the build's tags and note. |
| `engine activate <engine> <build> [--comment TEXT]` | `POST /api/engines/{engine}/active`. |
| `engine rm <engine> <build>` | `DELETE /api/engines/{engine}/{build}`; a refusal lists the uses. It says so when it removed the engine's last build. |
| `engine rescan` | `POST /api/engines/rescan`. |

The API commands take `--url` (default `$LLM_SCHEDULER_URL`, else `http://127.0.0.1:8080`) and `--key` (default `$LLM_SCHEDULER_KEY`; needed only where access keys are in use).

### Example: an upstream release to a served package

sd.cpp publishes its builds as zips. On the operator's machine (any OS; on Windows the zip's files have no executable bit, which `--exec` supplies):

```sh
# 1. the Vulkan build: unpack its programs into the platform folder
mkdir -p sdcpp/linux-amd64-vulkan
unzip sd-master-75c49f8-bin-Linux-Ubuntu-24.04-x86_64-vulkan.zip -d sdcpp/linux-amd64-vulkan
rm sdcpp/linux-amd64-vulkan/start-server.bat sdcpp/linux-amd64-vulkan/sd-cli   # whatever the nodes do not need
# (if the zip holds one top folder, move its files up: the platform folder holds the programs)

# 2. the manifest and the archive
llm-scheduler engine manifest sdcpp --engine sdcpp --build 75c49f8 --exec sd-server --exec '*.so*' --exec '*.sh'
llm-scheduler engine pack sdcpp -o sdcpp-75c49f8-vulkan.tgz

# 3. import while Potluck runs, then make it the build scripts get from engine("sdcpp")
export LLM_SCHEDULER_URL=http://<scheduler>:<port>
llm-scheduler engine import sdcpp-75c49f8-vulkan.tgz --comment "sd.cpp 75c49f8, Vulkan"
llm-scheduler engine activate sdcpp 75c49f8

# 4. later, the CUDA build into the same build; its zip has symbolic links for the .so names
mkdir -p sdcpp-cuda/linux-amd64-cuda
unzip sd-master-75c49f8-bin-Linux-Ubuntu-24.04-x86_64-cuda12.zip -d sdcpp-cuda/linux-amd64-cuda
rm sdcpp-cuda/linux-amd64-cuda/start-server.bat sdcpp-cuda/linux-amd64-cuda/sd-cli
llm-scheduler engine pack sdcpp-cuda -o sdcpp-75c49f8-cuda.tgz --manifest --engine sdcpp --build 75c49f8 \
    --exec sd-server --exec '*.so*' --follow-links
llm-scheduler engine import sdcpp-75c49f8-cuda.tgz --merge
llm-scheduler engine list
#   ENGINE  BUILD    ACTIVE  DIGEST    TAGS  RUNTIME  PLATFORMS                                              TOOLS
#   sdcpp   75c49f8  yes     <12 hex>        program  linux-amd64-cuda@<12 hex>,linux-amd64-vulkan@<12 hex>
```

This block is run as written (only the `export` line set to a real scheduler) by `TestEngineImportRealPackages` in `internal/e2e` against the real upstream zips, while another instance keeps serving. Measured on 27 Dec 2026 in a Linux container (Docker Desktop, loopback): the Vulkan archive (38 MB, 30 files, 99 MiB) imported in 0.6 s; the CUDA archive (1.78 GB, 40 files, 2.36 GiB) merged in 17 s; the scheduler's memory stayed at 31 to 36 MiB throughout (the archive is streamed, never held); the store's disk use never went above its final size, 2.65 GB for the build with both platforms (the staging folder is inside the store and becomes the build; a merge hard-links the files the build already holds), so an import needs the package's size free plus the 1 GiB reserve. `--follow-links` stores each link as a copy of its target, so this CUDA build holds `libcublasLt` (752 MB) twice, as `libcublasLt.so.12` and `libcublasLt.so.12.8.5.5`: 2.36 GiB for a 1.67 GB zip, fetched in full by each CUDA node. The Vulkan manifest it writes equals the hand-built one of the script canary file for file (sha256, size and mode).

Without the CLI the import is one request: `curl --data-binary @sdcpp-75c49f8-vulkan.tgz -H 'Content-Type: application/gzip' "$LLM_SCHEDULER_URL/api/engines/import?comment=sd.cpp%2075c49f8"`. A profile then names the engine as in [script-profiles.md](script-profiles.md); a node fetches the files of its own platform from `/api/pool/engines/...` when a plan first places a role on it.

## The active build

Each engine has at most one active build, the one a profile gets when it asks for the engine without naming a build and does not pin one (a script profile's `engines` field, [script-profiles.md](script-profiles.md)). For an engine a profile does not pin, the active build also decides which library `load("@<engine>//...")` reads. Activation changes nothing for a profile that pins the engine. It is kept in `<store>/.active.json` and survives a restart. If it names a build that is gone or broken, the engine has no active build until one is set.

## Digests

Each build has one content digest, `enginestore.BuildDigest` (`internal/enginestore/digest.go`). It is the one value that names a build's bytes everywhere: `GET /api/engines`, the one-build route, `engine list` and `engine show`, the audit log, the label files, and the allowlist entries of roles on the scheduler's machine ([script-profiles.md](script-profiles.md)). Its form, as the code states it:

```
The input is a sequence of records, each the JSON array encoding
(encoding/json, no spaces) of a list of strings followed by "\n", in
this order:

	["potluck-engine-build-digest/1"]
	["package", <engine>, <build>, <runtime>, <image>]
	["platform", <key>, <path>, <sha256>, <size>, <mode>]   every platform key, sorted; its files sorted by path
	["tools", <key>, <path>, <sha256>, <size>, <mode>]      every tools key, sorted; its files sorted by path
	["lib", <path>, <sha256>]                               every lib file, sorted by path

sha256 is lower-case hex; size is decimal; mode is the octal permission
with four digits ("0755"; a mode engine.json leaves out is "0644", as
File.Perm reads it); a lib file's sha256 is that of its content. Keys
and paths sort as byte strings.
```

The digest is the sha256 of that input, as 64 lower-case hex digits. `TestBuildDigestCanonicalForm` pins it. A change of form gets a new first record (`BuildDigestVersion`), and so a new digest for every build.

The digest includes the engine and build names, so the same bytes under two names have two digests. Labels are not part of it. A build name does not pin bytes, but the digest does: a build that is not active and not in use can be removed and imported again with other content under its name, and then gets another digest. Every import, merge, removal and activation records the digest in the audit log.

Each platform (and each `tools/<platform>`) also has a digest of its own, `enginestore.PlatformDigest` (`platformdigest.go`). It is for people, to see which platforms a merge left alone. It leaves the names out and uses the same record form: `["potluck-engine-platform-digest/1"]`, then that platform's `["platform", <key>, <path>, <sha256>, <size>, <mode>]` records (`"tools"` for a tools platform), sorted by path. `TestPlatformDigestForm` pins it. It never stands for a build.

## Tags and notes

A build can carry up to 16 tags (each 1 to 32 of `a-z 0-9 . _ -`, starting with a letter or digit, so lower case only) and a note of one line: at most 200 bytes of UTF-8, with no control characters and no invisible or direction-changing ones. Refused are format characters (bidirectional overrides and isolates, zero-width characters, the byte-order mark), line and paragraph separators, private-use characters, and every space but the plain one. Tags are ASCII by their pattern, so none of these can be in a tag. They are kept at `<store>/.labels/<engine>/<build>.json`, beside the stamps and outside the package folder, together with the [build digest](#digests) of the build they were set on. Labels show only on a build with that digest. A build listed under the name with other bytes starts with none, and the stale file is removed when it is read. That covers a build removed and imported again by a scheduler from before labels, and a package folder put in by hand and rescanned. A rescan or restart of the same bytes keeps them. A merge keeps them on purpose: it rebinds them to the merged digest, and its audit entry lists them under `labels_carried`. A removal drops them. They are not part of any digest.

**Tags are labels for people, nothing else.** Nothing in the scheduler resolves a build from a tag: a profile's `engines` pin, `engine("<engine>", build = ...)` in a script and every plan name an exact build, and a pin that names a tag fails like a pin of a build that is not in the store (`no build "stable" of engine "llama"`; `TestEnginePin_ATagIsNotABuild`). Moving a tag from one build to another changes nothing that runs; to change what runs, activate a build or change the pin. A label change needs `settings`, is audited, and works with `engine_import` off, as activation does.

**Going back to a scheduler from before labels** needs nothing: `.active.json` and the stamps keep their format, and that scheduler's scan skips every name starting with a dot, so it lists the same builds and ignores `.labels`. A build it removes leaves its label file behind. That file never labels other bytes: a build it imports under the same name has another digest, so this code ignores and removes the file (`TestLabelsBoundToContent` runs those steps). Only the same bytes put back under the name by that scheduler or by hand get their labels again; an import by this code always starts a build with none.

## Engine builds API

Every route of the store, old and new. `observe`, `settings` and `agents` are the permissions of a key ([runbook](runbook.md)); a request without a key is the default user, which has all of them unless access keys are in use.

| Method | Path | Auth | Does | Refuses | CLI |
|---|---|---|---|---|---|
| GET | `/api/engines[?tag=T]` | observe | Engines with their active build, and each build's runtime, platforms, tools, lib, `digest`, `platform_digests`, `tags` and `note`; `problems`; `engine_import`. `?tag=` keeps only the builds that carry the tag (an engine with none is left out). | 400 for a `tag` that is not a valid tag | `engine list [--tag T]` |
| GET | `/api/engines/{engine}/{build}` | observe | One build: runtime, image, active or not, `digest`; `platforms` and `tools`, each with its digest and files (path, sha256, size, mode); `lib` (path, sha256, size); `tags`, `note`; `pinned_by`, the script profiles whose `engines` field names the build. Read-only. | 404 for a build the store does not list | `engine show` |
| PATCH | `/api/engines/{engine}/{build}` | settings | Body `{"tags": [...], "add": [...], "remove": [...], "note": "...", "comment": "..."}`, each optional: `tags` replaces the set, then `remove` and `add` apply; `note` replaces the note (`""` clears it). Answers the tags, note, digest and `changed`. Audited when it changes something; an edit that changes nothing answers `"changed": false` and is neither audited nor announced. | 400 for an invalid tag or note, more than 16 tags, an unknown field or an empty body (nothing changes); 404 for an unknown build; 501 for a store that keeps no labels (never the built-in store) | `engine tag` |
| POST | `/api/engines/{engine}/active` | settings | Body `{"build": "...", "comment": "..."}` makes the build active. Audited with the digests before and after. | 404 for an unknown build; 400 without `build`; 500 when the choice cannot be saved | `engine activate` |
| POST | `/api/engines/import[?merge=platform][&comment=...]` | settings | Body: one package archive (tar or tar.gz). See [Import](#import). Never activates. Answers and audits the build's digests. | 403 with `engine_import` off; 409 for other content under an existing name, a merge that would change what a build holds, or a folder not as last read; 400 for an unsafe or invalid archive; 413, 408, 429, 507 (limits, deadlines, one at a time, disk reserve) | `engine import [--merge]` |
| POST | `/api/engines/rescan` | settings | Reads the store's folder again; answers `packages`, `added`, `removed`, `problems`. | 403 with `engine_import` off | `engine rescan` |
| DELETE | `/api/engines/{engine}/{build}` | settings | Removes a build, its stamp and its labels. Audited with the removed build's digests and labels. An engine's last build may go while active, when nothing uses the engine; the engine then leaves the store (`last_build`, `engine_removed`; [An engine's last build](#an-engines-last-build)). | 403 with `engine_import` off; 404 for an unknown build; 409 while it is active and the engine has another build, in use, pinned or held by a node (with `uses`, `reasons` and `uses_detail`: [kinds](#an-engines-last-build)) | `engine rm` |
| GET | `/api/pool/engines/{engine}/{build}/manifest` | agents (no key) | Runtime, image and the platform files with sha256, size and mode. | 404 for an unknown build | (agents) |
| GET | `/api/pool/engines/{engine}/{build}/files/{platform}/{path...}` | agents (no key) | One verified file. | 404 for an unknown platform or unlisted path; 409 for a file changed on disk | (agents) |

The import, rescan and delete routes answer 403 while `engine_import` is off; the label route and activation do not. Every route answers 503 only when the server has no store at all, which Potluck never does by default (the store is always configured, at `<data-dir>/engines` unless `LLM_SCHEDULER_ENGINES_DIR` says otherwise; a missing folder is made at the first import). With a store that is missing or empty, `GET /api/engines` answers 200 with an empty list, the two `/api/pool/engines/...` routes answer 404 for an unknown engine or build, and `POST /api/engines/{engine}/active` answers 404 for an unknown engine or build and 500 only when the store has no root directory at all (a valid switch cannot be saved).
