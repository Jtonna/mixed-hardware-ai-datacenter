# Engine packages

An engine package is a versioned set of files Potluck stores and hands to agents: programs for each platform, or a container image reference, plus an optional script library and tools. Potluck's core does not know what the engine is; it stores, verifies and serves the package.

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

`Dir.Import(folder)` (package `internal/enginestore`) copies a package folder into a staging folder inside the store, verifies every file there, and moves it into place with one rename, so readers never see a half-written package. A build that already exists is refused (`ErrExists`); import it under a new build name. The first build imported for an engine becomes its active build; later ones do not change it. Other sources (a GitHub release) implement the `Source` interface; none exists yet.

Every file is hashed in full at import. That full check leaves a stamp at `<store>/.verified/<engine>/<build>.json`: for each program and tool file, the size and modification time it had when its sha256 matched, and the sha256 of the `engine.json` it was checked against. When the store is opened (every scheduler start) a file whose size and modification time still match its stamp, under the same `engine.json`, is trusted without reading it, so a start does not read the whole store. Any other file is hashed again; a package with a file that fails is refused whole and listed with the reason, and its stamp is removed. A missing or unreadable stamp means a full check, which writes a new one. Everything else (the `engine.json` rules, file types, no unlisted file, the `lib` files, which are small) is checked at every open.

A stamp guards against what a store suffers in practice (a truncated copy, a replaced file, a restore from elsewhere); it is not a defence against someone who can write the store folder, who could rewrite `engine.json` as well. Agents check every file's sha256 again when they fetch it, whatever the store trusted. A file changed on disk since it was verified is not served (409).

## The active build

Each engine has at most one active build, the one a profile gets when it asks for the engine without naming a build. It is kept in `<store>/.active.json` and survives a restart. If it names a build that is gone or broken, the engine has no active build until one is set.

## API

| Route | Auth | Does |
|---|---|---|
| `GET /api/engines` | observe | Engines, builds, active build, platforms, runtime, and `problems`. |
| `POST /api/engines/{engine}/active` | settings | Body `{"build": "...", "comment": "..."}`. Audited in section `engines`. 404 for an unknown build. |
| `GET /api/pool/engines/{engine}/{build}/manifest` | agents (no key) | Runtime, image and the platform files with sha256, size and mode. |
| `GET /api/pool/engines/{engine}/{build}/files/{platform}/{path...}` | agents (no key) | One verified file. 404 for an unknown platform or unlisted path. |

The four routes answer 503 only when the server has no store at all, which Potluck never does by default (the store is always configured, at `<data-dir>/engines` unless `LLM_SCHEDULER_ENGINES_DIR` says otherwise). With a store that is missing or empty, `GET /api/engines` answers 200 with an empty list, the two `/api/pool/engines/...` routes answer 404 for an unknown engine or build, and `POST /api/engines/{engine}/active` answers 404 for an unknown engine or build and 500 only when the store has no root directory at all (a valid switch cannot be saved).
