#!/bin/bash
# Build one release candidate from a clean clone at one commit, on the machine
# that runs Potluck. Starts nothing and changes nothing live.
#
#   usage: build.sh <commit> <label> <base image>
#   e.g.   build.sh 56d1db54de9c39cf4298714b52f3660eebacff73 v110 potluck-base:llama-cd0148a-fit
#
# Makes, next to the clone ~/potluck-build-<label>-<short>:
#   - the scheduler image llm-scheduler:<label>-<short>;
#   - <clone>.out/potluck-agent-linux-amd64, the agent binary;
#   - <clone>.out/programs/<release>/, a copy of the served release folder
#     with only agent/ changed (new agent, the starter of the commit, new
#     SHA256SUMS). Every other file is checked to be unchanged.
#
# A commit that raises the release number (the agent says 0.1.13, the served
# folder is 0.1.12) has no served folder of its own yet. Say which release the
# programs come from with FROM_REL:
#   FROM_REL=0.1.12 build.sh <commit> <label> <base image>
# Then, when programs/<release> does not exist, the copy is made of
# programs/<FROM_REL>: agent/ changes as above, release.json gets
# "release": "<release>" (the one field that changes) and every other file is
# checked to be unchanged against programs/<FROM_REL>. The staged root also
# keeps programs/<FROM_REL>/release.json alone, so a readiness run on the root
# trusts stored needs measured under <FROM_REL> as live does. When
# programs/<release> exists, FROM_REL is ignored (the behaviour without it).
# Nothing is staged by hand.
#
# env: REPO (clone URL), POTLUCK_ROOT (default /srv/potluck), FROM_REL (above),
#      EXPECT_LLAMA (the llama build live serves, e.g. bec9b8e0e: the staged
#      release.json must name it; it is printed either way).
# REPO stays https: this script runs on a build machine with no GitHub SSH key,
# cloning a public repo. The SSH-only rule is for the owner's desktop, where an
# https clone can open a login window; it does not apply here.
set -euo pipefail
S=${1:?commit}; LABEL=${2:?label}; BASE=${3:?base image}
REPO=${REPO:-https://github.com/Jtonna/mixed-hardware-ai-datacenter.git}
ROOT=${POTLUCK_ROOT:-/srv/potluck}
D=$HOME/potluck-build-$LABEL-${S:0:7}; O=$D.out
rm -rf "$D" "$O"
git clone -q "$REPO" "$D" </dev/null
git -C "$D" checkout -q --detach "$S" </dev/null
s=$(git -C "$D" rev-parse --short=7 HEAD)
C=$(git -C "$D" rev-parse --short=12 HEAD) # the agent's main.Commit
[ -z "$(git -C "$D" status --porcelain)" ] || { echo "dirty tree: stop"; exit 1; }
mkdir -p "$O"
date -u +"start %FT%TZ commit $(git -C "$D" rev-parse HEAD)"

IMG=llm-scheduler:$LABEL-$s
docker image inspect "$BASE" >/dev/null || { echo "no base image $BASE: stop"; exit 1; }
nice -n 19 docker build -q -f "$D/deploy/Dockerfile" --build-arg BASE_IMAGE="$BASE" \
  --build-arg VERSION="$LABEL-$s" -t "$IMG" "$D" </dev/null
docker image inspect "$IMG" --format "scheduler image $IMG {{.Id}}"

docker run --rm -v "$D":/src:ro -v "$O":/out -v potluck-gocache:/root/.cache -v potluck-gomod:/go/pkg/mod \
  -w /src -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false golang:1.25 \
  go build -ldflags "-s -w -X main.Commit=$C" \
  -o /out/potluck-agent-linux-amd64 ./cmd/potluck-agent </dev/null
REL=$("$O/potluck-agent-linux-amd64" version | head -1)
echo "agent release $REL sha256 $(sha256sum "$O/potluck-agent-linux-amd64" | cut -c1-64)"

P=$ROOT/programs; N=$O/programs
SRC=$REL # the served folder the copy is made of
if [ ! -d "$P/$REL" ]; then
  FROM=${FROM_REL:-}
  case $FROM in ""|*/*|.|..|"$REL") FROM= ;; esac
  [ -n "$FROM" ] && [ -d "$P/$FROM" ] || { echo "no served release folder $P/$REL (FROM_REL=${FROM_REL:-unset}): stop"; exit 1; }
  SRC=$FROM
  echo "release $REL has no folder yet: staged from $P/$SRC"
fi
mkdir -p "$N" && cp -a "$P/$SRC" "$N/$REL"
if [ "$SRC" != "$REL" ]; then
  sed -i "s/\"release\": *\"$SRC\"/\"release\": \"$REL\"/" "$N/$REL/release.json"
  [ "$(jq -r .release "$N/$REL/release.json")" = "$REL" ] || { echo "release.json release not set to $REL: stop"; exit 1; }
  [ "$(jq -S 'del(.release)' "$P/$SRC/release.json")" = "$(jq -S 'del(.release)' "$N/$REL/release.json")" ] \
    || { echo "release.json differs from $SRC in more than release: stop"; exit 1; }
  mkdir -p "$N/$SRC" && cp -a "$P/$SRC/release.json" "$N/$SRC/release.json"
fi
cp "$O/potluck-agent-linux-amd64" "$N/$REL/agent/"
cp "$D/deploy/agent/potluck-starter.sh" "$N/$REL/agent/"
chmod 755 "$N/$REL/agent/potluck-agent-linux-amd64" "$N/$REL/agent/potluck-starter.sh"
(cd "$N/$REL/agent" && sha256sum potluck-agent-linux-amd64 potluck-starter.sh > SHA256SUMS && cat SHA256SUMS)
for d in "$N/$REL"/*/; do (cd "$d" && sha256sum -c --quiet SHA256SUMS) || { echo "BAD sums in $d: stop"; exit 1; }; done
# From another release, release.json is the one file that must differ (checked above).
if [ "$SRC" = "$REL" ]; then SKIP='./agent/*'; else SKIP='./release.json'; fi
diff <(cd "$P/$SRC" && find . -type f ! -path './agent/*' ! -path "$SKIP" -exec sha256sum {} + | sort -k2) \
     <(cd "$N/$REL" && find . -type f ! -path './agent/*' ! -path "$SKIP" -exec sha256sum {} + | sort -k2) >/dev/null \
  || { echo "non-agent files differ from the served release: stop"; exit 1; }
cmp -s "$P/$SRC/agent/potluck-starter.sh" "$N/$REL/agent/potluck-starter.sh" && echo "starter unchanged" || echo "starter CHANGED"
echo "programs staged in $N/$REL (llama and exporters identical to the served release $SRC)"
LB=$(jq -r '.builds.llama // "none"' "$N/$REL/release.json")
echo "llama build $LB in the staged release.json (the served $SRC names $(jq -r '.builds.llama // "none"' "$P/$SRC/release.json"))"
if [ -n "${EXPECT_LLAMA:-}" ] && [ "$LB" != "$EXPECT_LLAMA" ]; then echo "llama build $LB is not EXPECT_LLAMA=$EXPECT_LLAMA: stop"; exit 1; fi
date -u +"built %FT%TZ"
