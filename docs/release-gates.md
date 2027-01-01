# How a release is judged

A candidate build replaces the live scheduler only after its tests and three programs have run on a **copy** of the live data folder. The programs make the copy themselves. Each database is copied with SQLite (`VACUUM INTO` from a read-only connection), so the copy is consistent even while the live scheduler writes the database. The programs live in this repository, so a gate can be run again from a clean clone at a commit. Nothing about one deployment is built in: the data folder, the models folder, the program release, the fake fleet and the builds are all flags. The examples use 192.0.2.x addresses and made-up names.

The first two programs are subcommands of `potluck-gate` (`cmd/potluck-gate`). A build is a binary, or `image:NAME` for an image run with `docker run --network host`. Each program copies `--data` (and `--history`, the event history folder, when given) into its own work folder and never writes the source.

1. **Readiness and crash test.** It loops configuration writes on one build while reader goroutines read the listings without a pause (`--readers`, by default three on `/api/profiles` and one on `/v1/models`). A cycle takes one gate profile from absent back to absent: create, change, delete. It kills the build at random moments within a write and starts it again.

   ```sh
   go build -o bin/potluck-gate ./cmd/potluck-gate
   bin/potluck-gate crash --scheduler image:potluck:candidate --data /srv/copy/data --models /srv/models \
       --programs /srv/programs --duration 5m --kills 40 --out gate/crash.json
   ```

   It passes when all of these hold:
   - every read answers 200 and parses, the readers' too;
   - every acknowledged write is stored whole, and a write cut by a kill is stored whole or not at all;
   - the configuration revision never goes back;
   - `/api/profiles`, `/api/config/profiles` and the model catalog list the same number of profiles (one the catalog has under several files counts once);
     a stored profile the build does not run is not in the catalog, and is counted apart (`not_run_profiles`);
   - the log has no panic and no `ERROR` line. `--allow-log` names an error the caller expects;
   - after the last stop, every database of the copy passes SQLite's integrity check.

   Output: one line with the cycles, the writes, the kills, the readers' reads by kind (`listings{list models}`), the bad reads, the bad writes and the listing counts, plus the JSON file. Exit 0 PASS, 1 FAIL.

   An earlier readiness test ran 40 seconds of create-and-delete pairs beside the same readers, with no kill and no read-back. `--duration 40s --change=false --kills 0 --verify cycle` runs the same cycles, so its figures compare with that test's.

2. **Plan rows of two builds.** OLD and NEW run, one after the other, on the same copy, each with the same fake fleet (`potluck-fake-agents --nodes FILE`, built from `cmd/potluck-fake-agents`; `nodes.sample.json` shows the format).

   ```sh
   bin/potluck-gate plans --old image:potluck:live --new image:potluck:candidate --data /srv/copy/data \
       --models /srv/models --programs /srv/programs --nodes gate/nodes.json --fake-agents bin/potluck-fake-agents --out gate/plans
   ```

   Each run dumps every profile's need and every field of its plan, including each node's memory row (`will_take_mib`, `basis`, `margin_mib`, ...). It then runs OLD again on the data NEW touched, and NEW again: **the way back**. Both re-runs must match their first dumps. Each comparison prints the number of profiles whose plan differs and the rows (profile, field, old, new); `plans.json` has them all. Each run also gets one line: the build's version, the plan actions counted, the memory rows, that run's panic and `ERROR` lines, and, after its stop, the integrity check of each database with its need tables and migrations ledgers. The exit status is 0, unless `--fail-on` names what the caller expects: `old-new` (the builds plan alike), `way-back` (both re-runs equal) and `runs` (every run clean).

   **For the release that stops running built-in profiles, do not use `--fail-on old-new`.** It fails whenever such a profile is stored: OLD plans it, NEW answers why it does not run it. Run with `--fail-on way-back,runs`, then list the differing rows of the profiles NEW does run. The list must be empty, or each row explained:

   ```sh
   jq -n --slurpfile p gate/plans/plans.json --slurpfile n gate/plans/new-1.json \
       '[$p[0].old_new.rows[] | select(($n[0][.id]["plan.reason"] // "") | contains("It is kept as stored") | not)]'
   ```

   The nodes file can mirror a running scheduler's fleet without its addresses: `potluck-fake-agents --from-status http://192.0.2.20:3122/api/nodes --print > gate/nodes.json`.

3. **Every page drawn.** `scripts/gate/pages.mjs` draws every route of the web UI of a running scheduler, at 1536 and 1280 px wide by default, as full-page PNGs. Start the candidate on a copy first. The harness never checks that the address is not live: pointing it at a copy is the caller's job.

   It sends no write. Every request that is not a GET is aborted in the browser; `--allow-post /api/plan` lets a named dry-run POST through. The routes come from three places:
   - every view of the UI: a list of its addresses, which a test checks against the views the UI registers;
   - the detail routes built from the API's answers. These are the first hand-made profile, model, deleted model and zone, and the first three groups. Of the runs, it takes the newest, a failed one, a group's, a direct benchmark's and a pinned or noted one, with their reports. No id is fixed in the script;
   - every link on a drawn page whose shape is new. A view of a page (`?show=`, `?tab=`) counts as a shape of its own.

   Pages are drawn in a light theme, with motion reduced and animations off, in en-US and UTC, so two runs give the same pictures.

   For each page it reports whether the page scrolls sideways, the squeezed texts, the overlapping texts, and the console errors. A text is squeezed when it is clipped (a clip with the full text in a `title` is counted apart). A long text is also squeezed when it wraps onto three lines or more in a box narrower than `--min-chars` characters. Screen-reader-only text is not judged.

   Two texts overlap when they sit in different cells of one row and are painted over each other: their visible line boxes intersect by more than 1 px both ways. A row is a table row, or an element laid out as a grid or as a flex row; its children are the cells. Each line box comes from `Range.getClientRects()` on the text node, so a text that runs out of its cell is measured where it is painted. The part an ancestor's overflow cuts off does not count. Text that is placed absolutely or fixed inside its cell (a badge, a tooltip, a menu), hidden for screen readers, or not shown is not judged. `--strict` fails on any of these findings. The rules are in `pages-lib.mjs`; `pages-fixture.test.mjs` checks the overlap rule in Chromium on a fixture page when Playwright is installed.

   ```sh
   cd scripts/gate && npm install && npx playwright install chromium
   node pages.mjs --base http://192.0.2.20:3122 --out ../../gate/pages
   ```

   Playwright is a dev dependency of `scripts/gate` alone, pinned in its `package.json`. It lives there beside the other UI scripts, and the scheduler itself does not use node. In the Playwright container image of the same version, no install is needed. On Git Bash for Windows, set `MSYS_NO_PATHCONV=1`, or `/api/plan` is rewritten to a Windows path.

The tests of the build come first, with `potluck-gate tests`. It runs `go test -json` in stages given by flags. It keeps every stage's whole output in `<out>/<stage>.log`, and it names each failing test (subtests too, with the log line where its output starts), each package that did not build, and each data race and panic with its test:

```sh
bin/potluck-gate tests --out gate/tests --stage "unit=-count=1 -timeout 40m -p 1 ./..." \
    --stage "race=-race -count=1 -timeout 40m -p 1 ./..." --env CGO_ENABLED=1
```

Why `-timeout 40m -p 1`: see [CONTRIBUTING](../CONTRIBUTING.md#build-and-test).

**The image and the skips.** Counted runs use the image of `scripts/gate/Dockerfile`, with `POTLUCK_GATE=1` and `-v`, and the record names every skipped test. As root there are 15 expected skips:

- No Chrome in the image (3): `TestUILayoutNoOverlap`, `TestUIOverviewHeaderLayout`, `TestZonesColumnsLineUp`.
- Only when asked for, `POTLUCK_MEASURE` (2): `TestCostAttribution`, `TestPageOpenCostAcrossARestart`.
- Only with an older scheduler, `POTLUCK_OLDER_SCHEDULER` (4), run by the older-scheduler checks below and by `scripts/engines-older-check.sh`: `TestOlderSchedulerServesOnNewUsageDB`, `TestOlderSchedulerServesOnNewSchedulerDB`, `TestOlderSchedulerLoadsTheBuiltinProfilesThisBuildKept`, `TestOlderSchedulerServesOnAStoreAfterALastBuildRemoval`.
- Only with something the image does not have (3): `TestEngineImportRealPackages` (real package zips), `TestLocalLaunch_RealLlamaServerRunAs` (a real engine folder and model), `TestDedupeOnTmpfs` (two tmpfs mounts).
- Not as root (3): `TestReadOnlyRealFolder`, `TestRemoveTrashedRealReadOnly`, `TestProbe_RefusedWithoutSandboxOrSwitch`.

**The layout tests in a browser.** Every release that touches the web UI (`internal/api/ui`) also runs the three tests that need Chrome, in a container that has one; all three must pass, and none may skip. The image is the Playwright one of the version `scripts/gate/package.json` pins, with the Go of the gate image:

```sh
docker build -t potluck-gate-tests scripts/gate
docker build -t potluck-gate-browser - <<'EOF'
FROM mcr.microsoft.com/playwright:v1.52.0-noble
COPY --from=potluck-gate-tests /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH GOPATH=/go GOFLAGS=-buildvcs=false
RUN printf '#!/bin/sh\nexec /ms-playwright/chromium-*/chrome-linux/chrome --no-sandbox "$@"\n' > /usr/bin/chromium && chmod 755 /usr/bin/chromium
EOF
docker run --init --rm --shm-size 1g -v <clean clone>:/src:ro -w /src -e POTLUCK_GATE=1 potluck-gate-browser \
    go test -v -count=1 -timeout 40m -run 'TestUILayoutNoOverlap|TestUIOverviewHeaderLayout|TestZonesColumnsLineUp' ./internal/api
```

It takes about five minutes. Chrome does not start as root without `--no-sandbox`. Keep `--shm-size`: with Docker's default of 64 MB the first test has been seen to stop without an answer. On Git Bash for Windows, set `MSYS_NO_PATHCONV=1`.

The three tests that skip as root get a second pass of `./internal/modelfiles` and `./internal/scheduler` as another user (`-u 1000:1000 -e HOME=/tmp/h -e GOCACHE=/tmp/gc`), and must pass there. In that pass `TestLocalLaunch_RealLlamaServerRunAs` and the tests that say "needs root" skip instead. Any other skip fails the count.

A docs-only commit runs the tests that read docs files:

```sh
go test -count=1 -run 'TestFirstTokenReleaseNamed|TestDerivedRatesDocumented|TestRouteScopes_DocsTable|TestInsertableKeysDocumented|TestScriptSettingsDocumented|TestGeneric' \
    ./internal/proxy/ ./internal/usage/ ./internal/api/ ./internal/wiremap/ ./cmd/llm-scheduler/ ./internal/genericguard/
```

The twin tool's `capture-proc.sh` must run under sh, bash, busybox alone, mawk and gawk, and the plain golang image has none of busybox, mawk or gawk, so `go test` skips those runs there. The image of `scripts/gate/Dockerfile` has all three, so they run in it. A release that touches the twin tool also runs `deploy/scripts/release/twin-script-tests.sh <clean clone>`: it installs `busybox-static`, `mawk` and `gawk` in a golang container and runs the tool's tests with `POTLUCK_GATE=1`, under which a missing one fails the tests instead of skipping. Every test must pass, and the log line "capture-proc.sh runs 5 ways" must appear.

**The older scheduler on the new usage.db.** No CI runs it, so a release runs it by hand: `scripts/usage-older-check.sh <ref>`, with `<ref>` the commit of the release this one replaces (not `origin/main` once the candidate is merged), or `OLDER_TREE=<dir>` for a checkout of it. It builds that scheduler and runs `TestOlderSchedulerServesOnNewUsageDB`: the older build starts on a usage.db this build wrote, lists its rows, serves a request and records it, and this build then reads both rows. It must print PASS; the gate record names the ref ([script profiles](script-profiles.md), "Older schedulers").

**The older scheduler on the new scheduler.db.** The same, for the scheduler database: `scripts/scheduler-db-older-check.sh [<ref>]` (or `OLDER_TREE=<dir>`; without a ref, the last commit whose scheduler runs built-in profiles, and a later one fails the second test) runs `TestOlderSchedulerServesOnNewSchedulerDB` and `TestOlderSchedulerLoadsTheBuiltinProfilesThisBuildKept` (the older scheduler gets back, field by field, a built-in profile this build kept without running it, and loads it). This build serves script profiles that write measurements (a twin made from the llama package's `single.star` among them), so the file holds `script_measurements` with rows and the stored configuration holds those scripts; the older build starts on that file and configuration without an import, stays healthy, serves a plain script and the twin, and refuses a script that passes the new `plan()` keywords without testing for them with a clean 503; this build then reads its rows back. It must print PASS; the gate record names the ref.

**A llama build change: no profile on figures of another build.** Required for every release that pins script profiles to another llama package build, after their figures are measured on it (`twin figures <profile> --build <build> --apply`): `twin plan --figures` (the llama package's `tools/twin`) must exit 0. It reads only the API (the configuration export and `GET /api/engines`) and exits 1 naming each profile whose recorded figures build is not the build it would launch. No release script runs it: `switch.sh` moves the scheduler's own programs and never a profile's pin or an engine build, so the step is run by hand and its output kept with the gate record.

**The older scheduler on an engine store after a last-build removal.** The gate runs it by hand for every scheduler release, like the one above: `scripts/engines-older-check.sh <ref>` (or `OLDER_TREE=<dir>`), with `<ref>` the tag or commit of the release this one replaces. The ref is required (no default: `origin/main` is the candidate itself once merged), and the gate record names it. It runs `TestOlderSchedulerServesOnAStoreAfterALastBuildRemoval`: this build removes an engine's last build, and the older build starts on that store, lists it, serves, and imports the removed engine again. It must print PASS ([engine packages](engine-packages.md#an-engines-last-build), "Going back").

Each program has `--help` and a `--dry-run` that starts nothing. `go test ./cmd/potluck-gate` checks them all in about 30 seconds:
- the crash test and the plan comparison run against a fake build that loses writes or changes plans;
- the same two run against the real scheduler with a fake fleet;
- `tests` runs a small module with failing tests, a panic and a package that does not build;
- the harness's rules run under `node --test`.
