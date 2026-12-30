# Release scripts

Run on the machine that runs Potluck, from a clean clone of this repository
at the release commit. Each script prints `date -u` times for the record.

| Script | What it does |
|---|---|
| `build.sh <commit> <label> <base image>` | Clean clone at the commit; scheduler image `llm-scheduler:<label>-<short>`; agent binary; the served release folder copied with only `agent/` changed. Starts nothing. `FROM_REL=<release>` for a commit that raises the release number (no served folder of its own yet): the copy is made of `programs/<FROM_REL>`, `release.json` gets the new `"release"`, every other non-agent file is checked equal to `<FROM_REL>`'s, and `programs/<FROM_REL>/release.json` is kept beside it in the staged root. Prints the staged `builds.llama`; `EXPECT_LLAMA=<build>` stops when it is another. |
| `stage-llama.sh <dist> <full llama commit> <out>` | A new llama build staged into a copy of the served release folder: `llama-server` and `rpc-server` of every platform, `SHA256SUMS`, `builds.llama`; agent folder and exporters checked unchanged. Copy the result to `programs/<release>.next`. |
| `llama-engine-package.sh [--fit-params F [--fit-params-sha256 HEX]] <release folder> <archive>` | The `llama/<builds.llama>` engine package from a release folder: per platform of `release.json`, the `llama-server`, `rpc-server` and `*.so*` files its `SHA256SUMS` lists, checked against the sums; `lib/llama.star`; the scheduler image's `llama-fit-params` as a tool. Every program must carry the first 9 characters of `builds.llama`. A `llama-fit-params` built from a shallow checkout carries only 7: it is taken only with `--fit-params-sha256`, the sha256 of the tool in the image known to hold this build. Needs bash, jq, coreutils, diff and the `llm-scheduler` binary (`--llm-scheduler`), checked first; run it on the machine, not in the scheduler image (no jq there). Writes only the archive; import it with `llm-scheduler engine import` ([releases](../../../docs/releases.md), "After a programs refresh: the llama engine package"). |
| `readiness.sh <image> <programs root> <src>` | The candidate on a copy of live (databases, history, fake agents mirrored from `/api/nodes`), internal network, no host port; served UI check (`ui-served.sh`); removed at the end. |
| `project-accept.sh <image> <programs root> <src>` | Placement acceptance on a copy of live with real projections: live's plans (today) against the copy's after a pre-warm (`POST /api/projection`) of each production profile; `WIPE=1` deletes every learned figure in the copy first; `EXTRA_PROFILES` adds profiles. Refuses unless live is idle and no hand test runs on the seed nodes. |
| `project-seed.sh check\|start\|stop` | The real rpc-servers behind the copy's projections: per fake node, an rpc-server of its class (`SEEDS`: name glob, `sudo` or `docker:<container>`, ssh target, program path) on that class's seed node, run in place from the agent's own programs on ports from 50108, stopped by pid; a forwarder on the copy's network reaches only them. `project-seed-fit.sh` is the copy's `fit_params_bin`. |
| `docker-agent-update.sh <ssh target> <binary> <tag>` | New agent binary into a Docker agent node: its running image plus the binary; old container kept stopped. Refuses while the container runs anything besides the agent. `FROM_REL=<release>` when the binary is of a new release: the node's `~/potluck-agent-run-<FROM_REL>.sh` is the template. `--dry-run` (or `DRY_RUN=1`): only the reads run (on the node: run script, container processes, image and args, the new run script printed); the mkdir, scp and the whole node script are printed, not run. |
| `plan-profiles.sh <profile>...` | One plan line per profile (action, host, why it waits); observes only. Run before and after a switch: a profile that starts before and waits after needs one load to measure on the new llama build. |
| `switch.sh <old image> <new image> <staged release> <tag>` | Live switch of image and release folder together; refuses while anything is loaded or queued; keeps the old image, folder, override and a copy of `data/`. A staged release with no folder in `programs/` yet (0.1.13 over 0.1.12) is added beside the others; the served folders are never moved then. `--dry-run` (or `DRY_RUN=1`): every check that only reads runs (a failed one is reported and the next still runs; exit 1), every command that changes something is printed, not run. |

Bare and RAM-only agents need no script: they fetch a served agent binary with
another sha256 by themselves while idle (agent contract 5.4). They never go
back to an older release by themselves: a bare node is put back with
`deploy/agent/potluck-agent-downgrade` (run on the node as root, `--dry-run`
first), a RAM-only node by a reboot or by stopping its unit, removing
`/dev/shm/potluck` and running the starter.

A release that raises the number (0.1.12 to 0.1.13), in order:
`FROM_REL=0.1.12 build.sh ...`, `readiness.sh` on the staged root (it holds
`0.1.13/` and the bare `0.1.12/release.json`), `switch.sh` with the staged
`0.1.13` folder, then `FROM_REL=0.1.12 docker-agent-update.sh` per Docker agent
node. `programs/0.1.12/` stays on disk untouched: the old image serves it, and
stored needs measured under 0.1.12 are trusted through its `release.json`.
