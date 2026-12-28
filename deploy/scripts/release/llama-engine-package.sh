#!/bin/bash
# Build the llama engine package from a release-programs folder. Runs on any
# Linux machine with bash, jq, coreutils, diffutils and the llm-scheduler
# binary (not inside the scheduler image, which has no jq).
# Changes nothing live and talks to no scheduler: it writes one archive.
# Importing and activating are separate commands (docs/releases.md, "After a
# programs refresh: the llama engine package").
#
#   usage: llama-engine-package.sh [options] <release folder> <archive>
#   e.g.   llama-engine-package.sh --fit-params ./llama-fit-params \
#              /srv/potluck/programs/0.1.13 llama-0.1.13.tgz
#
# <release folder> is programs/<release>: release.json and one folder per
# platform, each with its SHA256SUMS. The package gets:
#   - engine "llama", build = release.json builds.llama;
#   - one platform per platform release.json names, under the same key (the
#     key an agent is given at registration: release.ChoosePlatform), holding
#     the llama-server, rpc-server and shared libraries (*.so*) that the
#     folder's SHA256SUMS lists. Exporters and other files stay out;
#   - lib/llama.star from examples/engines/llama/lib of this repository;
#   - with --fit-params: tools/<tools platform>/llama-fit-params;
#   - with --scheduler-server: the scheduler image's own llama-server as
#     <scheduler platform>/llama-server.
# Every program is checked against its SHA256SUMS entry before the copy, after
# the copy and in the written engine.json. llama-server and rpc-server of
# every platform, and the two optional files, must carry the build's commit.
#
# options:
#   --platform NAME            package only this platform (repeat; default: all)
#   --fit-params FILE          the scheduler image's llama-fit-params
#   --tools-platform NAME      the scheduler machine's tools platform
#                              (default linux-x86_64)
#   --scheduler-server FILE    the scheduler image's llama-server (server_bin)
#   --scheduler-platform NAME  the package platform for it; required with
#                              --scheduler-server, must not be a node platform
#   --llm-scheduler BIN        default: llm-scheduler on PATH
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
usage: llama-engine-package.sh [options] <release folder> <archive>
  --platform NAME            package only this platform (repeat; default: all)
  --fit-params FILE          the scheduler image's llama-fit-params
  --tools-platform NAME      the scheduler machine's tools platform (default linux-x86_64)
  --scheduler-server FILE    the scheduler image's llama-server (server_bin)
  --scheduler-platform NAME  the package platform for it (required with --scheduler-server)
  --llm-scheduler BIN        default: llm-scheduler on PATH
EOF
  exit 2
}
die() { echo "$*: stop" >&2; exit 1; }

PLATFORMS=(); FIT=; TOOLS_PLATFORM=linux-x86_64; SCHED_SERVER=; SCHED_PLATFORM=; LLMS=llm-scheduler
while [ $# -gt 0 ]; do
  case $1 in
    --platform) PLATFORMS+=("${2:?--platform needs a name}"); shift 2 ;;
    --fit-params) FIT=${2:?--fit-params needs a file}; shift 2 ;;
    --tools-platform) TOOLS_PLATFORM=${2:?--tools-platform needs a name}; shift 2 ;;
    --scheduler-server) SCHED_SERVER=${2:?--scheduler-server needs a file}; shift 2 ;;
    --scheduler-platform) SCHED_PLATFORM=${2:?--scheduler-platform needs a name}; shift 2 ;;
    --llm-scheduler) LLMS=${2:?--llm-scheduler needs a program}; shift 2 ;;
    -h|--help) usage ;;
    --) shift; break ;;
    -*) echo "unknown option $1" >&2; usage ;;
    *) break ;;
  esac
done
[ $# = 2 ] || usage
REL=$1; OUT=$2

# Everything the script runs, checked before anything is read or written.
# jq reads release.json and checks the written engine.json; the archive is
# written by llm-scheduler itself, so tar is not needed.
missing=()
for tool in jq sha256sum awk grep sort diff mktemp cp basename dirname "$LLMS"; do
  command -v "$tool" >/dev/null || missing+=("$tool")
done
[ ${#missing[@]} = 0 ] || die "missing on PATH: ${missing[*]} (this script needs bash, jq, coreutils, diffutils and the llm-scheduler binary; the scheduler image has no jq, so run it on the machine, with llm-scheduler copied out of the image or built from the clone)"
LIB=$(cd -- "$(dirname -- "$0")/../../.." && pwd)/examples/engines/llama/lib/llama.star
[ -f "$LIB" ] || die "no $LIB"
[ -f "$REL/release.json" ] || die "no $REL/release.json"

valid_name() { [[ $1 =~ ^[a-z0-9][a-z0-9._-]{0,63}$ ]] && [ "$1" != lib ] && [ "$1" != tools ]; }
sha_of() { sha256sum -- "$1" | awk '{print $1}'; }

BUILD=$(jq -r '.builds.llama // empty' "$REL/release.json")
[ -n "$BUILD" ] || die "$REL/release.json has no builds.llama"
valid_name "$BUILD" || die "builds.llama '$BUILD' is not a valid package build name"
COMMIT=${BUILD:0:9}

mapfile -t ALL < <(jq -r '.platforms // {} | keys[]' "$REL/release.json")
[ ${#ALL[@]} -gt 0 ] || die "$REL/release.json names no platforms"
[ ${#PLATFORMS[@]} -gt 0 ] || PLATFORMS=("${ALL[@]}")
for p in "${PLATFORMS[@]}"; do
  printf '%s\n' "${ALL[@]}" | grep -qxF -- "$p" || die "platform $p is not in $REL/release.json"
  valid_name "$p" || die "platform $p is not a valid package platform name"
done
if [ -n "$SCHED_SERVER" ] || [ -n "$SCHED_PLATFORM" ]; then
  if [ -z "$SCHED_SERVER" ] || [ -z "$SCHED_PLATFORM" ]; then
    die "--scheduler-server and --scheduler-platform go together"
  fi
  valid_name "$SCHED_PLATFORM" || die "--scheduler-platform $SCHED_PLATFORM is not a valid platform name"
  if printf '%s\n' "${ALL[@]}" | grep -qxF -- "$SCHED_PLATFORM"; then
    die "--scheduler-platform $SCHED_PLATFORM is a node platform; the scheduler's llama-server is another binary and needs its own key"
  fi
fi
valid_name "$TOOLS_PLATFORM" || die "--tools-platform $TOOLS_PLATFORM is not a valid platform name"

carries_build() { grep -a -q -F -- "$COMMIT" "$1" || die "$1 does not carry llama build $COMMIT"; }

WORK=$(mktemp -d "${TMPDIR:-/tmp}/llama-engine-package.XXXXXX")
if [ -z "$WORK" ] || [ ! -d "$WORK" ]; then die "no work folder"; fi
trap 'rm -rf -- "$WORK"' EXIT
PKG=$WORK/llama-$BUILD
date -u +"start %FT%TZ llama build $BUILD from $REL"

# expected[<platform>/<file>] = sha256 the package must hold
declare -A EXPECTED

# A platform folder: the llama programs and libraries its SHA256SUMS lists.
for p in "${PLATFORMS[@]}"; do
  src=$REL/$p; sums=$src/SHA256SUMS
  [ -f "$sums" ] || die "no $sums"
  mkdir -p -- "$PKG/$p"
  n=0
  while read -r sum name; do
    name=${name#\*}; sum=${sum,,}
    case $name in llama-server|rpc-server|*.so|*.so.*) ;; *) continue ;; esac
    [ "$name" = "$(basename -- "$name")" ] || die "$sums: '$name' is not a plain file name"
    [ "$(sha_of "$src/$name")" = "$sum" ] || die "$src/$name does not match its SHA256SUMS entry"
    cp -- "$src/$name" "$PKG/$p/$name"
    [ "$(sha_of "$PKG/$p/$name")" = "$sum" ] || die "$p/$name changed while copied"
    EXPECTED[$p/$name]=$sum; n=$((n + 1))
  done < <(grep -v '^[[:space:]]*\(#\|$\)' -- "$sums")
  for prog in llama-server rpc-server; do
    [ -n "${EXPECTED[$p/$prog]:-}" ] || die "$sums lists no $prog"
    carries_build "$PKG/$p/$prog"
  done
  echo "== $p: $n files"
done

if [ -n "$SCHED_SERVER" ]; then
  carries_build "$SCHED_SERVER"
  mkdir -p -- "$PKG/$SCHED_PLATFORM"
  cp -- "$SCHED_SERVER" "$PKG/$SCHED_PLATFORM/llama-server"
  EXPECTED[$SCHED_PLATFORM/llama-server]=$(sha_of "$SCHED_SERVER")
  echo "== $SCHED_PLATFORM: llama-server from $SCHED_SERVER (${EXPECTED[$SCHED_PLATFORM/llama-server]})"
fi
if [ -n "$FIT" ]; then
  carries_build "$FIT"
  mkdir -p -- "$PKG/tools/$TOOLS_PLATFORM"
  cp -- "$FIT" "$PKG/tools/$TOOLS_PLATFORM/llama-fit-params"
  EXPECTED[tools/$TOOLS_PLATFORM/llama-fit-params]=$(sha_of "$FIT")
  echo "== tools/$TOOLS_PLATFORM: llama-fit-params from $FIT"
fi
mkdir -p -- "$PKG/lib"
cp -- "$LIB" "$PKG/lib/llama.star"

"$LLMS" engine manifest "$PKG" --engine llama --build "$BUILD" \
  --exec llama-server --exec rpc-server --exec llama-fit-params --exec '*.so*'

# The manifest must list exactly the expected files with the expected sums.
listed=$(jq -r '(.platforms // {} | to_entries[] | .key as $p | .value.files[] | "\($p)/\(.path) \(.sha256)"),
                (.tools // {} | to_entries[] | .key as $p | .value.files[] | "tools/\($p)/\(.path) \(.sha256)")' \
  "$PKG/engine.json" | sort)
want=$(for k in "${!EXPECTED[@]}"; do echo "$k ${EXPECTED[$k]}"; done | sort)
[ "$listed" = "$want" ] || die "engine.json does not list the expected files:
$(diff <(echo "$want") <(echo "$listed") || true)"
[ "$(jq -r '.lib[0].sha256' "$PKG/engine.json")" = "$(sha_of "$LIB")" ] || die "engine.json lib/llama.star differs from $LIB"

"$LLMS" engine pack "$PKG" -o "$OUT"
date -u +"packed %FT%TZ $OUT (llama/$BUILD, sha256 $(sha_of "$OUT"))"
echo "next: llm-scheduler engine import $OUT --comment 'llama $BUILD'   (never activates)"
