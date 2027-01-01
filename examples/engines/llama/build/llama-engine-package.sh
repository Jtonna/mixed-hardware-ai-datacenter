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
#   - engine "llama", build = release.json builds.llama, or with --build the
#     name of a library release (below);
#   - one platform per platform release.json names, under the same key (the
#     key an agent is given at registration: release.ChoosePlatform), holding
#     the llama-server, rpc-server and shared libraries (*.so*) that the
#     folder's SHA256SUMS lists. Exporters and other files stay out;
#   - lib/llama.star from examples/engines/llama/lib of this repository;
#   - with --fit-params: tools/<tools platform>/llama-fit-params;
#   - with --gguf-facts: tools/<tools platform>/gguf-facts;
#   - with --scheduler-server: the scheduler image's own llama-server as
#     <scheduler platform>/llama-server.
# Every program is checked against its SHA256SUMS entry before the copy, after
# the copy and in the written engine.json. llama-server and rpc-server of
# every platform, and the two optional files, must carry the build's commit:
# its first 9 characters. llama-fit-params may carry only 7 (see
# --fit-params-sha256).
#
# One run packs every platform release.json names (or the --platform ones),
# the scheduler-machine platform (--scheduler-server) and the tools
# (--fit-params) together: a build that should never take a merge later gets
# them all here, in its first import.
#
# A library release: the same llama programs with a newer lib/llama.star get
# a build name of their own, because a stored build's lib never changes (a
# merge refuses another lib; an import under an existing name is refused).
# Cut it from `git archive <commit>` of the commit whose library it carries:
#   git archive <commit> examples/engines/llama/build/llama-engine-package.sh \
#       examples/engines/llama/lib/llama.star | tar -x -C <dir>
#   <dir>/examples/engines/llama/build/llama-engine-package.sh \
#       --build <builds.llama>-lib<first 7 of commit> [options] <release folder> <archive>
# The name must be release.json's builds.llama, "-lib" and 7 to 40 lower-case
# hex digits, and must pass the engine store's name rule
# (internal/enginestore/types.go nameRe, at most 64 characters), so a package
# can never claim llama programs it does not hold. Every check below runs as
# without --build: the programs must carry builds.llama's commit.
#
# options:
#   --build NAME               the package's build name: <builds.llama>-lib<7-40 hex>
#                              (default: builds.llama)
#   --platform NAME            package only this platform (repeat; default: all)
#   --fit-params FILE          the scheduler image's llama-fit-params
#   --fit-params-sha256 HEX    its sha256 (64 lower-case hex digits), taken from
#                              the image that is known to hold this build. Always
#                              compared when given. Required when the file carries
#                              only the first 7 characters of builds.llama: git
#                              shortens a commit to 7 in a shallow checkout, and 7
#                              alone cannot tell this build from every other one.
#   --gguf-facts FILE          potluck-gguf-facts built for the tools platform
#                              (go build ./examples/engines/llama/tools/gguf-facts
#                              at this commit)
#   --tools-platform NAME      the scheduler machine's tools platform
#                              (default linux-x86_64)
#   --scheduler-server FILE    the scheduler image's llama-server
#   --scheduler-platform NAME  the package platform for it; required with
#                              --scheduler-server, must not be a node platform
#   --scheduler-lib FILE       a shared library that llama-server loads from its
#                              own folder (repeat; needs --scheduler-server): a
#                              local role's LD_LIBRARY_PATH is only that folder.
#                              Packed under its own file name, a lib*.so* name.
#   --llm-scheduler BIN        default: llm-scheduler on PATH
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
usage: llama-engine-package.sh [options] <release folder> <archive>
  --build NAME               build name <builds.llama>-lib<7-40 hex> (default: builds.llama)
  --platform NAME            package only this platform (repeat; default: all)
  --fit-params FILE          the scheduler image's llama-fit-params
  --fit-params-sha256 HEX    its sha256; required when it carries only 7 characters of the commit
  --gguf-facts FILE          potluck-gguf-facts for the tools platform (tools/<platform>/gguf-facts)
  --tools-platform NAME      the scheduler machine's tools platform (default linux-x86_64)
  --scheduler-server FILE    the scheduler image's llama-server
  --scheduler-platform NAME  the package platform for it (required with --scheduler-server)
  --scheduler-lib FILE       a library llama-server loads from its own folder (repeat)
  --llm-scheduler BIN        default: llm-scheduler on PATH
EOF
  exit 2
}
die() { echo "$*: stop" >&2; exit 1; }

PLATFORMS=(); FIT=; FIT_SHA=; FACTS=; TOOLS_PLATFORM=linux-x86_64; SCHED_SERVER=; SCHED_PLATFORM=; LLMS=llm-scheduler; NAME=; SCHED_LIBS=()
while [ $# -gt 0 ]; do
  case $1 in
    --build) NAME=${2:?--build needs a name}; shift 2 ;;
    --platform) PLATFORMS+=("${2:?--platform needs a name}"); shift 2 ;;
    --fit-params) FIT=${2:?--fit-params needs a file}; shift 2 ;;
    --fit-params-sha256) FIT_SHA=${2:?--fit-params-sha256 needs a digest}; shift 2 ;;
    --gguf-facts) FACTS=${2:?--gguf-facts needs a file}; shift 2 ;;
    --tools-platform) TOOLS_PLATFORM=${2:?--tools-platform needs a name}; shift 2 ;;
    --scheduler-server) SCHED_SERVER=${2:?--scheduler-server needs a file}; shift 2 ;;
    --scheduler-platform) SCHED_PLATFORM=${2:?--scheduler-platform needs a name}; shift 2 ;;
    --scheduler-lib) SCHED_LIBS+=("${2:?--scheduler-lib needs a file}"); shift 2 ;;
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
LIB=$(cd -- "$(dirname -- "$0")/.." && pwd)/lib/llama.star
[ -f "$LIB" ] || die "no $LIB"
[ -f "$REL/release.json" ] || die "no $REL/release.json"

# The engine store's own name rule (internal/enginestore/types.go:88 nameRe),
# plus the two folder names a build cannot take.
valid_name() { [[ $1 =~ ^[a-z0-9][a-z0-9._-]{0,63}$ ]] && [ "$1" != lib ] && [ "$1" != tools ]; }
sha_of() { sha256sum -- "$1" | awk '{print $1}'; }

BUILD=$(jq -r '.builds.llama // empty' "$REL/release.json")
[ -n "$BUILD" ] || die "$REL/release.json has no builds.llama"
valid_name "$BUILD" || die "builds.llama '$BUILD' is not a valid package build name"
COMMIT=${BUILD:0:9}
# PKG_BUILD is the package's name; BUILD stays the llama build its programs
# must carry.
PKG_BUILD=$BUILD
if [ -n "$NAME" ]; then
  case $NAME in
    "$BUILD"-lib*) suffix=${NAME#"$BUILD"-lib} ;;
    *) die "--build $NAME does not start with this release's llama build $BUILD followed by -lib" ;;
  esac
  [[ $suffix =~ ^[0-9a-f]{7,40}$ ]] || die "--build $NAME: after $BUILD-lib must come 7 to 40 lower-case hex digits (the library's commit)"
  valid_name "$NAME" || die "--build $NAME is not a valid package build name (the engine store's rule: [a-z0-9][a-z0-9._-]{0,63}, at most 64 characters)"
  PKG_BUILD=$NAME
fi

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
if [ ${#SCHED_LIBS[@]} -gt 0 ]; then
  [ -n "$SCHED_SERVER" ] || die "--scheduler-lib needs --scheduler-server"
  declare -A seen_lib=()
  for l in "${SCHED_LIBS[@]}"; do
    [ -f "$l" ] || die "--scheduler-lib $l is not a file"
    b=$(basename -- "$l")
    case $b in lib*.so*) ;; *) die "--scheduler-lib $l: the file name must be lib*.so* (the name the loader looks for)" ;; esac
    valid_name "$b" || die "--scheduler-lib $l: $b is not a valid package file name"
    [ -z "${seen_lib[$b]:-}" ] || die "--scheduler-lib $b given twice"
    seen_lib[$b]=1
  done
fi
valid_name "$TOOLS_PLATFORM" || die "--tools-platform $TOOLS_PLATFORM is not a valid platform name"

if [ -n "$FIT_SHA" ]; then
  [ -n "$FIT" ] || die "--fit-params-sha256 needs --fit-params"
  [[ $FIT_SHA =~ ^[0-9a-f]{64}$ ]] || die "--fit-params-sha256 $FIT_SHA is not 64 lower-case hex digits"
fi

carries_build() { grep -a -q -F -- "$COMMIT" "$1" || die "$1 does not carry llama build $COMMIT"; }
# carries_short FILE: the first 7 characters of the commit as a whole id, with
# no hex digit on either side (so not the start or a part of another id).
carries_short() { LC_ALL=C grep -a -q -E -- "(^|[^0-9A-Fa-f])${BUILD:0:7}([^0-9A-Fa-f]|\$)" "$1"; }
# check_fit SUM: --fit-params is of this build. The digest, when given, must be
# SUM; 7 characters of the commit are enough only together with it.
check_fit() {
  if [ -n "$FIT_SHA" ] && [ "$1" != "$FIT_SHA" ]; then
    die "$FIT has sha256 $1, not the --fit-params-sha256 $FIT_SHA"
  fi
  if ! grep -a -q -F -- "$COMMIT" "$FIT" && carries_short "$FIT"; then
    [ -n "$FIT_SHA" ] || die "$FIT carries only ${BUILD:0:7} of llama build $COMMIT, which does not prove the build: give its --fit-params-sha256"
    return 0
  fi
  carries_build "$FIT"
}

WORK=$(mktemp -d "${TMPDIR:-/tmp}/llama-engine-package.XXXXXX")
if [ -z "$WORK" ] || [ ! -d "$WORK" ]; then die "no work folder"; fi
trap 'rm -rf -- "$WORK"' EXIT
PKG=$WORK/llama-$PKG_BUILD
date -u +"start %FT%TZ llama build $BUILD from $REL, package build $PKG_BUILD"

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
  for l in "${SCHED_LIBS[@]+"${SCHED_LIBS[@]}"}"; do
    b=$(basename -- "$l")
    cp -- "$l" "$PKG/$SCHED_PLATFORM/$b"
    EXPECTED[$SCHED_PLATFORM/$b]=$(sha_of "$l")
    echo "== $SCHED_PLATFORM: $b from $l (${EXPECTED[$SCHED_PLATFORM/$b]})"
  done
fi
if [ -n "$FIT" ]; then
  [ -f "$FIT" ] || die "--fit-params $FIT is not a file"
  sum=$(sha_of "$FIT")
  check_fit "$sum"
  mkdir -p -- "$PKG/tools/$TOOLS_PLATFORM"
  cp -- "$FIT" "$PKG/tools/$TOOLS_PLATFORM/llama-fit-params"
  EXPECTED[tools/$TOOLS_PLATFORM/llama-fit-params]=$sum
  echo "== tools/$TOOLS_PLATFORM: llama-fit-params from $FIT ($sum)"
fi
if [ -n "$FACTS" ]; then
  [ -f "$FACTS" ] || die "--gguf-facts $FACTS is not a file"
  mkdir -p -- "$PKG/tools/$TOOLS_PLATFORM"
  cp -- "$FACTS" "$PKG/tools/$TOOLS_PLATFORM/gguf-facts"
  EXPECTED[tools/$TOOLS_PLATFORM/gguf-facts]=$(sha_of "$FACTS")
  echo "== tools/$TOOLS_PLATFORM: gguf-facts from $FACTS"
fi
mkdir -p -- "$PKG/lib"
cp -- "$LIB" "$PKG/lib/llama.star"

"$LLMS" engine manifest "$PKG" --engine llama --build "$PKG_BUILD" \
  --exec llama-server --exec rpc-server --exec llama-fit-params --exec gguf-facts --exec '*.so*'

# The manifest must list exactly the expected files with the expected sums.
listed=$(jq -r '(.platforms // {} | to_entries[] | .key as $p | .value.files[] | "\($p)/\(.path) \(.sha256)"),
                (.tools // {} | to_entries[] | .key as $p | .value.files[] | "tools/\($p)/\(.path) \(.sha256)")' \
  "$PKG/engine.json" | sort)
want=$(for k in "${!EXPECTED[@]}"; do echo "$k ${EXPECTED[$k]}"; done | sort)
[ "$listed" = "$want" ] || die "engine.json does not list the expected files:
$(diff <(echo "$want") <(echo "$listed") || true)"
[ "$(jq -r '.lib[0].sha256' "$PKG/engine.json")" = "$(sha_of "$LIB")" ] || die "engine.json lib/llama.star differs from $LIB"
[ "$(jq -r '.build' "$PKG/engine.json")" = "$PKG_BUILD" ] || die "engine.json names build $(jq -r '.build' "$PKG/engine.json"), not $PKG_BUILD"

"$LLMS" engine pack "$PKG" -o "$OUT"
date -u +"packed %FT%TZ $OUT (llama/$PKG_BUILD, sha256 $(sha_of "$OUT"))"
echo "next: llm-scheduler engine import $OUT --comment 'llama $PKG_BUILD'   (never activates)"
