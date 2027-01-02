#!/bin/bash
# Put a new agent binary into a Docker agent node, run from the machine that
# runs Potluck. The new image is the node's running image with only
# /usr/local/bin/potluck-agent replaced, so nothing else changes. The old
# container is kept, stopped, with restart "no", as
# potluck-agent-pre-<image tag>-<UTC time>, so a tag used before works again.
# The script removes no older container or image: that is done by hand.
# Any failed step on the node ends the script with exit 1 and no "done".
#
#   usage: docker-agent-update.sh [--dry-run] <ssh target> <agent binary> <image tag>
#   e.g.   docker-agent-update.sh admin@192.0.2.4 ~/potluck-build-v110-abc1234.out/potluck-agent-linux-amd64 0.1.13-abc1234
#
# --dry-run (or DRY_RUN=1): runs only what reads (the binary's release and
# sha256 here; on the node over ssh: the run script exists, the processes of
# the container, its image and args, and the new run script as sed would
# write it, printed to the terminal) and PRINTS the commands that would change
# something: the mkdir and scp, and the whole script the real run sends to the
# node. Nothing is copied, built, renamed, stopped or started.
#
# The node must have ~/potluck-agent-run-<release>.sh, the `docker run` of its
# agent with the image potluck-agent:<release> (as potluck-agent-setup --docker
# runs it). When the new binary is of a new release (0.1.12 -> 0.1.13) the node
# has the script of the release it runs, not of the new one: say which with
#   FROM_REL=0.1.12 docker-agent-update.sh ...
# and the script ~/potluck-agent-run-<FROM_REL>.sh is the template (its image
# tag becomes <image tag>); the new script is ~/potluck-agent-run-<image tag>.sh
# as always. Without FROM_REL the release of the binary is used, as before.
# Refuses when the container runs anything besides the agent and its
# exporters (a launch or a hand-started program).
#
# Going back on the node (docker ps -a lists the kept containers):
#   docker rm -f potluck-agent;
#   docker rename potluck-agent-pre-<image tag>-<UTC time> potluck-agent;
#   docker update --restart unless-stopped potluck-agent; docker start potluck-agent
set -u
DRY=${DRY_RUN:-0}
if [ "${1:-}" = --dry-run ]; then DRY=1; shift; fi
fail() { echo "error: $1" >&2; exit 1; }
T=${1:?ssh target}; BIN=${2:?agent binary}; NEWTAG=${3:?image tag}
REL=$("$BIN" version | head -1); RUNREL=${FROM_REL:-$REL}; SUM=$(sha256sum "$BIN" | cut -c1-64)
SSH="ssh -o BatchMode=yes -o ConnectTimeout=10 $T"
date -u +"start %FT%TZ $T release $REL (run script of $RUNREL) sha256 $SUM"
[ "$DRY" = 1 ] && echo "DRY RUN: only reads run; every command that changes something is printed, not run"
$SSH "test -f ~/potluck-agent-run-$RUNREL.sh" || fail "no ~/potluck-agent-run-$RUNREL.sh on $T (or ssh failed): stop"
TOP=$($SSH "docker top potluck-agent -eo pid,comm") || fail "cannot list the processes of potluck-agent on $T: stop"
PROCS=$(printf '%s\n' "$TOP" | tail -n +2 | awk '{print $2}' | sort | uniq -c)
echo "$PROCS"
echo "$PROCS" | grep -v -E ' (potluck-agent|node_exporter|nvidia_gpu_expo|nvidia-smi|docker-init)$' | grep -q . \
  && fail "the container runs something besides the agent: stop"
# The run script of the new tag: the template's image tag replaced.
SEDX="s#potluck-agent:$RUNREL\\([[:space:]]\\)#potluck-agent:$NEWTAG\\1#"
# The name the old container is kept under: new in every run.
KEPT=potluck-agent-pre-$NEWTAG-$(date -u +%Y%m%dT%H%M%SZ)
REMOTE="set -eu
cd ~/potluck-agent-$NEWTAG
echo '$SUM  potluck-agent-linux-amd64' | sha256sum -c --quiet
CUR=\$(docker inspect potluck-agent --format '{{.Config.Image}}')
ARGS=\$(docker inspect potluck-agent --format '{{json .Args}}')
echo \"running image \$CUR, args \$ARGS\"
printf 'FROM %s\nCOPY potluck-agent-linux-amd64 /usr/local/bin/potluck-agent\n' \"\$CUR\" > Dockerfile
docker build -q -t potluck-agent:$NEWTAG . </dev/null
VER=\$(docker run --rm --entrypoint /usr/local/bin/potluck-agent potluck-agent:$NEWTAG version)
echo \"\$VER\" | head -1
# The run script is made, checked and written while the old agent still runs.
# Read before writing: the template and the new script can be the same file.
NEW=\$(sed '$SEDX' ~/potluck-agent-run-$RUNREL.sh)
printf '%s\n' \"\$NEW\" | grep -q 'potluck-agent:$NEWTAG' || { echo 'the new run script would not name potluck-agent:$NEWTAG' >&2; exit 1; }
printf '%s\n' \"\$NEW\" > ~/potluck-agent-run-$NEWTAG.sh
docker rename potluck-agent $KEPT
docker update --restart no $KEPT >/dev/null
docker stop $KEPT >/dev/null
sh ~/potluck-agent-run-$NEWTAG.sh </dev/null
ARGS=\$(docker inspect potluck-agent --format '{{json .Args}}')
echo \"new args \$ARGS\"
docker ps --filter name=potluck-agent --format '{{.Names}} {{.Image}} {{.Status}}'"
if [ "$DRY" = 1 ]; then
  $SSH "CUR=\$(docker inspect potluck-agent --format '{{.Config.Image}}') && ARGS=\$(docker inspect potluck-agent --format '{{json .Args}}') && echo \"running image \$CUR, args \$ARGS\"" \
    || fail "cannot read the container potluck-agent on $T"
  NEW=$($SSH "sed '$SEDX' ~/potluck-agent-run-$RUNREL.sh") || fail "cannot read ~/potluck-agent-run-$RUNREL.sh on $T"
  echo "new run script ~/potluck-agent-run-$NEWTAG.sh would read:"
  printf '%s\n' "$NEW" | sed 's/^/  | /'
  printf '%s\n' "$NEW" | grep -q "potluck-agent:$NEWTAG" \
    || echo "the new run script would NOT name potluck-agent:$NEWTAG: the real run stops there"
  $SSH "f=~/potluck-agent-run-$NEWTAG.sh; [ ! -d \"\$f\" ] && { [ -w \"\$f\" ] || { [ ! -e \"\$f\" ] && [ -w ~ ]; }; }" \
    || echo "the new run script ~/potluck-agent-run-$NEWTAG.sh can NOT be written: the real run stops there"
  echo "would run: $SSH \"mkdir -p ~/potluck-agent-$NEWTAG\""
  echo "would run: scp -q -o BatchMode=yes $BIN $T:potluck-agent-$NEWTAG/potluck-agent-linux-amd64"
  echo "would run on $T:"
  printf '%s\n' "$REMOTE" | sed 's/^/  > /'
  date -u +"DRY RUN done %FT%TZ: nothing was changed"
  exit 0
fi
$SSH "mkdir -p ~/potluck-agent-$NEWTAG" || fail "cannot make ~/potluck-agent-$NEWTAG on $T: nothing was changed"
scp -q -o BatchMode=yes "$BIN" "$T:potluck-agent-$NEWTAG/potluck-agent-linux-amd64" || fail "cannot copy the binary to $T: the container was not touched"
$SSH "$REMOTE" || fail "the update failed on $T: look at 'docker ps -a' there (the old container may be stopped as $KEPT)"
date -u +"done %FT%TZ"
