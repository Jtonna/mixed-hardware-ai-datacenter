#!/bin/bash
# Switch live Potluck to a new scheduler image and a staged release folder,
# together. Refuses to start while anything is loaded or queued. Keeps the
# way back on disk: the old image (checked to exist), the old release folder
# as <release>-pre-<tag>, the compose override as .pre-<tag> and a copy of
# data/ as data.bak-pre-<tag>.
#
#   usage: switch.sh [--dry-run] <old image> <new image> <staged release folder> <tag>
#   e.g.   switch.sh llm-scheduler:v109.4-0c6cfe2 llm-scheduler:v110-abc1234 ~/potluck-build-v110-abc1234.out/programs/0.1.13 v110
#
# --dry-run (or DRY_RUN=1): runs every check that only reads (release.json,
# both images, live's status, the override, the folders that must not exist,
# the staged sums) and PRINTS every command that would change something
# ("would run: ..."), running none of them. A failed check is reported and the
# dry run goes on to the next one; it exits 1 when any check failed. Nothing
# is stopped, copied, moved or edited.
#
# A staged folder of a release that has no folder in programs/ yet (0.1.13 over
# a served 0.1.12) is put in place beside the others: the served folders stay
# as they are, and nothing is set aside. Going back then: stop potluck,
# restore the .pre-<tag> override (the old image reads its own, unchanged
# folder), start, and remove programs/<release> only when it should not stay.
#
# Going back when the folder was replaced (nothing loaded or queued): stop
# potluck, move <release> aside and <release>-pre-<tag> back, restore the
# .pre-<tag> override, start.
#
# env: POTLUCK_ROOT (default /srv/potluck), LIVE (default http://127.0.0.1:3122),
#      DRY_RUN (1: as --dry-run).
set -u
DRY=${DRY_RUN:-0}
if [ "${1:-}" = --dry-run ]; then DRY=1; shift; fi
OLD=${1:?old image}; NEW=${2:?new image}; STAGED=${3:?staged release folder}; TAG=${4:?tag}
ROOT=${POTLUCK_ROOT:-/srv/potluck}; H=${LIVE:-http://127.0.0.1:3122}; P=$ROOT/programs
REL=$(basename "$STAGED")
FAILED=0
# stop_ MSG: a failed check. A real run ends here; a dry run notes it and goes on.
stop_() { echo "$*: stop"; if [ "$DRY" = 1 ]; then FAILED=1; return 0; fi; exit 1; }
# run CMD...: a command that changes something. A dry run prints it only.
run() { if [ "$DRY" = 1 ]; then echo "would run: $*"; return 0; fi; "$@"; }
[ "$DRY" = 1 ] && echo "DRY RUN: checks that only read are run; every command that changes something is printed, not run"
[ "$(jq -r .release "$STAGED/release.json")" = "$REL" ] || stop_ "$STAGED/release.json does not name release $REL"
date -u +"precheck %FT%TZ"
docker image inspect "$OLD" --format "way-back image ok {{.Id}}" || stop_ "NO WAY-BACK IMAGE"
docker image inspect "$NEW" --format "new image ok {{.Id}}" || stop_ "no new image $NEW"
S=$(curl -s "$H/api/status"); echo "$S" | jq -c '{loaded: [.instances[]? | {profile, state, in_flight}], queue: (.queue|length)}'
[ "$(echo "$S" | jq '(.instances // []) | length')" = 0 ] && [ "$(echo "$S" | jq '(.queue // []) | length')" = 0 ] \
  || stop_ "SOMETHING LOADED OR QUEUED"
cd "$ROOT/compose" || { echo "no $ROOT/compose: stop"; exit 1; }
grep -q "image: $OLD" docker-compose.override.yml || stop_ "override does not name $OLD"
[ -e "$P/$REL-pre-$TAG" ] && stop_ "$P/$REL-pre-$TAG exists"
[ -e "$ROOT/data.bak-pre-$TAG" ] && stop_ "$ROOT/data.bak-pre-$TAG exists"
if [ "$DRY" = 1 ]; then
  # The real run checks the sums of its copy; the dry run checks the staged folder.
  for d in "$STAGED"/*/; do (cd "$d" && sha256sum -c --quiet SHA256SUMS) || stop_ "BAD $d"; done
  if [ -e "$P/$REL" ]; then echo "$P/$REL exists: it would be set aside as $P/$REL-pre-$TAG"
  else echo "no $P/$REL yet: new release folder, the other release folders stay"; fi
  echo "override after the switch would read:"; sed "s#image: $OLD#image: $NEW#" docker-compose.override.yml | grep -n "image: llm-scheduler"
  run rm -rf "$P/$REL.next"; run cp -a "$STAGED" "$P/$REL.next"
  run cp docker-compose.override.yml "docker-compose.override.yml.pre-$TAG"
  run docker compose stop potluck
  run cp -a "$ROOT/data" "$ROOT/data.bak-pre-$TAG"
  if [ -e "$P/$REL" ]; then run mv "$P/$REL" "$P/$REL-pre-$TAG"; fi
  run mv "$P/$REL.next" "$P/$REL"
  run sed -i "s#image: $OLD#image: $NEW#" docker-compose.override.yml
  run docker compose up -d potluck
  echo "then: wait for $H/health, print $H/api/system {version, programs}"
  [ "$FAILED" = 0 ] && echo "DRY RUN done: every check passed" || echo "DRY RUN done: a check FAILED (see above)"
  exit "$FAILED"
fi
rm -rf "$P/$REL.next"; cp -a "$STAGED" "$P/$REL.next"
for d in "$P/$REL.next"/*/; do (cd "$d" && sha256sum -c --quiet SHA256SUMS) || { echo "BAD $d: stop"; rm -rf "$P/$REL.next"; exit 1; }; done
cp docker-compose.override.yml "docker-compose.override.yml.pre-$TAG"
date -u +"stop %FT%TZ"; docker compose stop potluck </dev/null
cp -a "$ROOT/data" "$ROOT/data.bak-pre-$TAG" && du -sh "$ROOT/data.bak-pre-$TAG"
if [ -e "$P/$REL" ]; then mv "$P/$REL" "$P/$REL-pre-$TAG" && mv "$P/$REL.next" "$P/$REL"
else echo "no $P/$REL yet: new release folder, the other release folders stay"; mv "$P/$REL.next" "$P/$REL"; fi
[ -d "$P/$REL" ] && [ ! -e "$P/$REL.next" ] || { echo "release folder not in place (potluck is STOPPED, start it by hand): stop"; exit 1; }
sed -i "s#image: $OLD#image: $NEW#" docker-compose.override.yml; grep -n "image: llm-scheduler" docker-compose.override.yml
docker compose up -d potluck </dev/null
date -u +"SWITCH %FT%TZ"
for i in $(seq 1 60); do curl -fsS -m 2 "$H/health" >/dev/null 2>&1 && break; sleep 1; done; date -u +"health %FT%TZ"
curl -s "$H/api/system" | jq -c '{version, programs}'
