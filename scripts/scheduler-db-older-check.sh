#!/bin/sh
# scheduler-db-older-check.sh [REF]: the previous scheduler starts and serves on a
# scheduler.db this build wrote measurements to
# (TestOlderSchedulerServesOnNewSchedulerDB in internal/e2e), and starts on the
# row every configuration write leaves
# (TestEveryConfigurationWriteLeavesARowThatStarts). It builds
# llm-scheduler from REF with git archive, then runs the tests against it.
# REF is by default 0a4ea2ab8f982044c1e2981eb384ecf5caf59af0 (v119.41-0a4ea2a),
# the oldest release these checks are pinned to.
# OLDER_TREE=<dir> uses a source tree already unpacked there instead (for a
# machine with no git checkout, say a container fed a git archive).
# Needs go; git unless OLDER_TREE is set. Prints the test's lines; exits
# non-zero when the older scheduler does not serve on the file.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
tree=${OLDER_TREE:-}
if [ -z "$tree" ]; then
	ref=${1:-0a4ea2ab8f982044c1e2981eb384ecf5caf59af0}
	tree=$work/src
	mkdir -p "$tree"
	(cd "$root" && GIT_TERMINAL_PROMPT=0 git archive "$ref") | tar -x -C "$tree"
	echo "older scheduler: $ref = $(cd "$root" && git rev-parse "$ref")"
fi
(cd "$tree" && GOFLAGS=-buildvcs=false go build -o "$work/llm-scheduler-older" ./cmd/llm-scheduler)
cd "$root"
POTLUCK_OLDER_SCHEDULER="$work/llm-scheduler-older" GOFLAGS=-buildvcs=false \
	go test -count=1 -timeout 10m -run '^(TestOlderSchedulerServesOnNewSchedulerDB|TestEveryConfigurationWriteLeavesARowThatStarts|TestStoredOldSectionsStartAndGoBack)$' -v ./internal/e2e
