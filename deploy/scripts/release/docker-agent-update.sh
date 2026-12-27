#!/bin/bash
# Put a new agent binary into a Docker agent node, run from the machine that
# runs Potluck. The new image is the node's running image with only
# /usr/local/bin/potluck-agent replaced, so nothing else changes. The old
# container is kept, stopped, with restart "no".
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
# Going back on the node: docker rm -f potluck-agent;
#   docker rename potluck-agent-pre-<image tag> potluck-agent;
#   docker update --restart unless-stopped potluck-agent; docker start potluck-agent
set -u
DRY=${DRY_RUN:-0}
if [ "${1:-}" = --dry-run ]; then DRY=1; shift; fi
T=${1:?ssh target}; BIN=${2:?agent binary}; NEWTAG=${3:?image tag}
REL=$("$BIN" version | head -1); RUNREL=${FROM_REL:-$REL}; SUM=$(sha256sum "$BIN" | cut -c1-64)
SSH="ssh -o BatchMode=yes -o ConnectTimeout=10 $T"
date -u +"start %FT%TZ $T release $REL (run script of $RUNREL) sha256 $SUM"
[ "$DRY" = 1 ] && echo "DRY RUN: only reads run; every command that changes something is printed, not run"
$SSH "test -f ~/potluck-agent-run-$RUNREL.sh" || { echo "no ~/potluck-agent-run-$RUNREL.sh on $T: stop"; exit 1; }
PROCS=$($SSH "docker top potluck-agent -eo pid,comm" | tail -n +2 | awk '{print $2}' | sort | uniq -c)
echo "$PROCS"
echo "$PROCS" | grep -v -E ' (potluck-agent|node_exporter|nvidia_gpu_expo|nvidia-smi|docker-init)$' | grep -q . \
  && { echo "the container runs something besides the agent: stop"; exit 1; }
# The run script of the new tag: the template's image tag replaced.
SEDX="s#potluck-agent:$RUNREL\\([[:space:]]\\)#potluck-agent:$NEWTAG\\1#"
REMOTE="set -eu
cd ~/potluck-agent-$NEWTAG
echo '$SUM  potluck-agent-linux-amd64' | sha256sum -c --quiet
CUR=\$(docker inspect potluck-agent --format '{{.Config.Image}}')
echo \"running image \$CUR, args \$(docker inspect potluck-agent --format '{{json .Args}}')\"
printf 'FROM %s\nCOPY potluck-agent-linux-amd64 /usr/local/bin/potluck-agent\n' \"\$CUR\" > Dockerfile
docker build -q -t potluck-agent:$NEWTAG . </dev/null
docker run --rm --entrypoint /usr/local/bin/potluck-agent potluck-agent:$NEWTAG version | head -1
docker rename potluck-agent potluck-agent-pre-$NEWTAG
docker update --restart no potluck-agent-pre-$NEWTAG >/dev/null
docker stop potluck-agent-pre-$NEWTAG >/dev/null
sed '$SEDX' ~/potluck-agent-run-$RUNREL.sh > ~/potluck-agent-run-$NEWTAG.sh
grep -q 'potluck-agent:$NEWTAG' ~/potluck-agent-run-$NEWTAG.sh
sh ~/potluck-agent-run-$NEWTAG.sh </dev/null
echo \"new args \$(docker inspect potluck-agent --format '{{json .Args}}')\"
docker ps --filter name=potluck-agent --format '{{.Names}} {{.Image}} {{.Status}}'"
if [ "$DRY" = 1 ]; then
  $SSH "echo \"running image \$(docker inspect potluck-agent --format '{{.Config.Image}}'), args \$(docker inspect potluck-agent --format '{{json .Args}}')\""
  echo "new run script ~/potluck-agent-run-$NEWTAG.sh would read:"
  $SSH "sed '$SEDX' ~/potluck-agent-run-$RUNREL.sh" | sed 's/^/  | /'
  $SSH "sed '$SEDX' ~/potluck-agent-run-$RUNREL.sh | grep -q 'potluck-agent:$NEWTAG'" \
    || echo "the new run script would NOT name potluck-agent:$NEWTAG: the real run stops there"
  echo "would run: $SSH \"mkdir -p ~/potluck-agent-$NEWTAG\""
  echo "would run: scp -q -o BatchMode=yes $BIN $T:potluck-agent-$NEWTAG/potluck-agent-linux-amd64"
  echo "would run on $T:"
  printf '%s\n' "$REMOTE" | sed 's/^/  > /'
  date -u +"DRY RUN done %FT%TZ: nothing was changed"
  exit 0
fi
$SSH "mkdir -p ~/potluck-agent-$NEWTAG" && scp -q -o BatchMode=yes "$BIN" "$T:potluck-agent-$NEWTAG/potluck-agent-linux-amd64" || exit 1
$SSH "$REMOTE"
date -u +"done %FT%TZ"
