#!/bin/bash
# Is the scheduler-machine platform of an engine build still the scheduler
# image's own llama-server? Run at each release's readiness, on the machine
# that runs Potluck, for every build an allowlist entry names
# (LLM_SCHEDULER_LOCAL_ENGINES). Reads only: the image is opened with docker
# create/cp (never run, except one `ldd` in a --rm --network none container),
# the engine store is read through the scheduler's API only (never its data
# folder), and the work folder is removed at the end.
#
#   usage: scheduler-platform-check.sh [options] <image> <scheduler URL> <engine>/<build>...
#   e.g.   scheduler-platform-check.sh llm-scheduler:v120-abc1234 http://127.0.0.1:3122 \
#              llama/bec9b8e0e69968f3625ffa74bb84ba968a9df383-lib1a2b3c4
#
# The store is read from one route: GET <scheduler URL>/api/pool/engines/{engine}/{build}/manifest
# (internal/api/engines.go:140-159, scope agents). It answers every platform's
# files with path, size, sha256 and mode; this script uses the platform's
# path and sha256. An unreachable scheduler, a non-200 answer (an unknown
# build is 404) or an answer that is not a manifest is ERROR, never CURRENT.
# env: POTLUCK_KEY, an API key with the agents scope, when the scheduler wants one.
#      It reaches curl only through a mode-600 header file in the work folder
#      (curl -H @file), never on a command line.
#
# Fail closed: any parse problem, unexpected shape or tool failure is ERROR
# (exit 2), never CURRENT. Before any comparison the manifest must have
# schema 1, and the platform (when present) a non-empty files array whose
# every entry has a string path (not empty, not absolute, no ".." segment,
# no control character) and a sha256 of 64 lower-case hex digits. The file
# list is written by jq into a file whose exit status is checked (no process
# substitution), and the number of files compared must equal the number
# listed. Build refs must be <engine>/<build>, each the store's name rule
# [a-z0-9][a-z0-9._-]{0,63}, checked before any container or request.
#
# For each build, the platform's files are
# compared with the image's: "llama-server" with the image's server binary
# (--server-bin), every other file with the file of the same name in the
# server binary's folder. A library that the binary loads from its own folder
# (ldd: resolved inside that folder, or not found, except the GPU driver's
# libcuda.so.1, which the container runtime injects) must be in the platform:
# a role there gets LD_LIBRARY_PATH set to its own folder only. Libraries
# that resolve to the image's system or CUDA paths are listed, not compared:
# the role loads the image's own copies.
#
# One line per build, then the verdict line:
#   VERDICT: CURRENT   every build's platform equals the image (exit 0)
#   VERDICT: STALE     some file differs or is missing, or the build has no such
#                      platform (exit 1): cut a new build
#                      from this image before the switch, or keep the old image
# Exit 2: the check could not run (no image, no build, no tool).
# ldd runs in the image under the role's environment (env -i, LD_LIBRARY_PATH =
# the server's folder), so what it resolves is what a local role resolves.
#
# Containers: each run makes a run id (12 hex, printed as "run id ...") and at
# most two containers, both named with it and labelled potluck.schedcheck=<run id>:
#   plk-schedcheck-<run id>-c     docker create of the image (never started; files are copied out)
#   plk-schedcheck-<run id>-ldd   docker run --rm --network none --memory 256m --memory-swap 256m
#                                 --pids-limit 64 --cpus 1, running only ldd
# On every exit (normal, error, INT/TERM/HUP) the trap removes exactly those
# two names, each only if its label carries this run id. It never removes
# a container it did not make, e.g. one left by another run.
#
# options:
#   --platform KEY      the scheduler's platform key (default scheduler-linux-x86_64,
#                       LLM_SCHEDULER_LOCAL_PLATFORM's default)
#   --server-bin PATH   the server binary inside the image (default /usr/local/bin/llama-server-rpc,
#                       where examples/engines/llama/build/rpc-build.Dockerfile installs it)
set -uo pipefail

PLATFORM=scheduler-linux-x86_64; SERVER_BIN=/usr/local/bin/llama-server-rpc
usage() { echo "usage: scheduler-platform-check.sh [--platform KEY] [--server-bin PATH] <image> <scheduler URL> <engine>/<build>..." >&2; exit 2; }
while [ $# -gt 0 ]; do
  case $1 in
    --platform) PLATFORM=${2:?--platform needs a key}; shift 2 ;;
    --server-bin) SERVER_BIN=${2:?--server-bin needs a path}; shift 2 ;;
    -h|--help) usage ;;
    --) shift; break ;;
    -*) echo "unknown option $1" >&2; usage ;;
    *) break ;;
  esac
done
[ $# -ge 3 ] || usage
IMG=$1; API=${2%/}; shift 2
fail() { echo "scheduler-platform-check: $*" >&2; echo "VERDICT: ERROR"; exit 2; }
NAME_RE='^[a-z0-9][a-z0-9._-]{0,63}$'
for ref in "$@"; do
  [[ $ref == */* ]] || fail "build '$ref' is not <engine>/<build>"
  e=${ref%%/*}; b=${ref#*/}
  [[ $e =~ $NAME_RE && $b =~ $NAME_RE ]] || fail "build '$ref': engine and build must each match the store's name rule [a-z0-9][a-z0-9._-]{0,63}"
done
if [ -n "${POTLUCK_KEY:-}" ]; then
  [[ $POTLUCK_KEY =~ ^[!-~]+$ ]] || fail "POTLUCK_KEY holds a character a header cannot carry"
fi
for tool in docker curl jq sha256sum awk mktemp; do command -v "$tool" >/dev/null || fail "$tool is not on PATH"; done
case $API in http://?*|https://?*) ;; *) fail "the scheduler URL must be http(s)://host[:port], not '$API'" ;; esac
case $SERVER_BIN in /*) ;; *) fail "--server-bin must be an absolute path in the image" ;; esac

ID=$(docker image inspect --format '{{.Id}}' "$IMG" 2>/dev/null) || fail "no image $IMG"
[ -n "$ID" ] || fail "no image $IMG"
RD=$(docker image inspect --format '{{json .RepoDigests}}' "$ID" 2>/dev/null) || fail "docker image inspect $ID failed"
echo "image $IMG id $ID repo digests $RD"

RUNID=$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n')
[[ $RUNID =~ ^[0-9a-f]{12}$ ]] || fail "no run id"
LABEL=potluck.schedcheck=$RUNID
C=plk-schedcheck-$RUNID-c; L=plk-schedcheck-$RUNID-ldd
echo "run id $RUNID (containers $C, $L; label $LABEL)"
WORK=$(mktemp -d "${TMPDIR:-/tmp}/sched-platform-check.XXXXXX") || fail "no work folder"
# cleanup removes this run's two containers by name, each only if its label is this run's.
# shellcheck disable=SC2317 # run by the traps
cleanup() {
  local n
  for n in "$C" "$L"; do
    if [ "$(docker container inspect --format '{{index .Config.Labels "potluck.schedcheck"}}' "$n" 2>/dev/null)" = "$RUNID" ]; then
      docker rm -f -v "$n" >/dev/null 2>&1
    fi
  done
  rm -rf -- "$WORK"
}
trap cleanup EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM
docker create --name "$C" --label "$LABEL" "$ID" >/dev/null || fail "docker create $ID failed"
DIR=$(dirname -- "$SERVER_BIN")
docker cp -L "$C:$SERVER_BIN" "$WORK/llama-server" >/dev/null || fail "the image has no $SERVER_BIN"
# sha_of prints a file's sha256, or fails (the caller must check its status).
sha_of() {
  local out
  out=$(sha256sum -- "$1") || return 1
  out=${out%% *}
  [[ $out =~ ^[0-9a-f]{64}$ ]] || return 1
  printf '%s\n' "$out"
}
SERVER_SHA=$(sha_of "$WORK/llama-server") || fail "sha256sum of the image's llama-server failed"
echo "image llama-server $SERVER_BIN sha256 $SERVER_SHA"

# The libraries the binary loads, and which of them it must find in its own folder.
# ldd runs with the environment a local role gets (R4: nothing inherited, LD_LIBRARY_PATH
# only the program's own folder), so a library found only through the image's
# LD_LIBRARY_PATH (nvidia/cuda images set one) shows as "not found": the platform must carry it.
LDD=$(docker run --rm --name "$L" --label "$LABEL" --network none --memory 256m --memory-swap 256m --pids-limit 64 --cpus 1 \
  --entrypoint env "$ID" -i PATH=/usr/sbin:/usr/bin:/sbin:/bin LD_LIBRARY_PATH="$DIR" ldd "$SERVER_BIN" 2>&1) || case $LDD in
  *"not a dynamic executable"*) LDD= ; echo "library: none ($SERVER_BIN is static)" ;;
  *) fail "ldd of $SERVER_BIN in the image failed: $LDD" ;;
esac
OWN=()
while read -r name arrow where _; do
  [ -n "$name" ] || continue
  [ "$arrow" = "=>" ] || where=
  case $where in
    "$DIR"/*) OWN+=("${where##*/}"); echo "library $name => $where (the program's folder: must be in the platform)" ;;
    not) if [ "$name" = libcuda.so.1 ]; then echo "library $name: not found here (the GPU driver's, injected by the container runtime; never packed)"
         else OWN+=("$name"); echo "library $name: not found in the image (must be in the platform)"; fi ;;
    "") echo "library $name (no path: the loader or vdso)" ;;
    *) echo "library $name => $where (the image's own system or CUDA library: loaded from the image, not packed)" ;;
  esac
done <<< "$LDD"

# The manifest's shape, checked before anything is compared. Prints
# "absent" or "present" for the platform; exit status non-zero otherwise.
# shellcheck disable=SC2016 # a jq program: $p and \(...) are jq's, not the shell's
VALID='
  def okpath: type == "string" and length > 0 and (startswith("/") | not)
    and (test("(^|/)\\.\\.(/|$)") | not) and (explode | all(.[]; . >= 32 and . != 127));
  def oksum: type == "string" and test("^[0-9a-f]{64}$");
  if .schema != 1 then error("schema is \(.schema | tojson), not 1")
  elif (.platforms | type) != "object" then error("platforms is not an object")
  elif .platforms[$p] == null then "absent"
  elif (.platforms[$p] | type) != "object" then error("platform \($p) is not an object")
  elif (.platforms[$p].files | type) != "array" then error("platform \($p) files is not an array")
  elif (.platforms[$p].files | length) == 0 then error("platform \($p) lists no files")
  elif all(.platforms[$p].files[]; type == "object" and (.path | okpath) and (.sha256 | oksum)) | not
    then error("platform \($p) has a file entry without a safe string path and a 64 lower-case hex sha256")
  else "present" end'

stale=0
for ref in "$@"; do
  m=$WORK/manifest.json
  auth=()
  if [ -n "${POTLUCK_KEY:-}" ]; then
    ( umask 077; printf 'Authorization: Bearer %s\n' "$POTLUCK_KEY" > "$WORK/auth" ) || fail "no header file"
    auth=(-H "@$WORK/auth")
  fi
  code=$(curl -sS --max-time 30 "${auth[@]+"${auth[@]}"}" -o "$m" -w '%{http_code}' "$API/api/pool/engines/$ref/manifest") || fail "the scheduler at $API did not answer"
  [ "$code" = 200 ] || fail "GET $API/api/pool/engines/$ref/manifest answered $code (is $ref in the store?)"
  shape=$(jq -r --arg p "$PLATFORM" "$VALID" "$m" 2>&1) || fail "the manifest of $ref is not a valid manifest: $shape"
  case $shape in
    absent)
      stale=1; echo "$ref: STALE"; echo "  $PLATFORM: not in the build's manifest (a local role of this build cannot start on the scheduler's machine)"
      continue ;;
    present) ;;
    *) fail "the manifest check of $ref said '$shape'" ;;
  esac
  list=$WORK/files.tsv
  jq -r --arg p "$PLATFORM" '.platforms[$p].files[] | "\(.path)\t\(.sha256)"' "$m" > "$list" || fail "jq could not list the files of $ref"
  listed=$(jq -r --arg p "$PLATFORM" '.platforms[$p].files | length' "$m") || fail "jq could not count the files of $ref"
  [[ $listed =~ ^[1-9][0-9]*$ ]] || fail "the file count of $ref is '$listed'"
  bad=(); compared=0; n=0
  declare -A have=()
  while IFS=$'\t' read -r path sum; do
    n=$((n + 1)); have[$path]=1
    if [ "$path" = llama-server ]; then src=$WORK/llama-server
    else
      src=$WORK/f-$n
      if ! docker cp -L "$C:$DIR/$path" "$src" >/dev/null 2>&1; then
        bad+=("$path: not in the image's $DIR"); compared=$((compared + 1)); continue
      fi
    fi
    got=$(sha_of "$src") || fail "sha256sum of $path failed"
    [ "$got" = "$sum" ] || bad+=("$path: image $got, platform $sum")
    compared=$((compared + 1))
  done < "$list"
  [ "$compared" = "$listed" ] || fail "$ref: compared $compared files, the manifest lists $listed"
  [ -n "${have[llama-server]:-}" ] || bad+=("llama-server: not in the platform")
  for lib in "${OWN[@]+"${OWN[@]}"}"; do
    [ -n "${have[$lib]:-}" ] || bad+=("$lib: the binary needs it from its own folder, the platform lacks it")
  done
  unset have
  if [ ${#bad[@]} = 0 ]; then echo "$ref: CURRENT ($PLATFORM equals the image's llama-server and its own libraries)"
  else stale=1; echo "$ref: STALE"; printf '  %s\n' "${bad[@]}"; fi
done
if [ $stale = 0 ]; then echo "VERDICT: CURRENT"; exit 0; fi
echo "VERDICT: STALE (cut a new build from this image's llama-server, or keep the old image)"
exit 1
