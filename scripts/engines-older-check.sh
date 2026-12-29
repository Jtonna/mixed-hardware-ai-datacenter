#!/bin/sh
# engines-older-check.sh REF: the previous scheduler starts and serves on an
# engine store from which this build removed an engine's last build
# (TestOlderSchedulerServesOnAStoreAfterALastBuildRemoval in
# internal/e2e). It builds llm-scheduler from REF with git archive, then
# runs the test against it. REF is required: the release this build
# replaces (its tag or commit). There is no default: origin/main is this
# build itself once it is merged, which would check nothing.
# OLDER_TREE=<dir> uses a source tree already unpacked there instead (for a
# machine with no git checkout, say a container fed a git archive).
# Needs go; git unless OLDER_TREE is set. Prints the test's lines; exits
# non-zero when the older scheduler does not serve on the store.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
tree=${OLDER_TREE:-}
if [ -z "$tree" ]; then
	if [ $# -lt 1 ] || [ -z "$1" ]; then
		echo "usage: engines-older-check.sh REF (the release this build replaces), or OLDER_TREE=<dir>" >&2
		exit 2
	fi
	ref=$1
	tree=$work/src
	mkdir -p "$tree"
	(cd "$root" && GIT_TERMINAL_PROMPT=0 git archive "$ref") | tar -x -C "$tree"
	echo "older scheduler: $ref = $(cd "$root" && git rev-parse "$ref")"
fi
(cd "$tree" && GOFLAGS=-buildvcs=false go build -o "$work/llm-scheduler-older" ./cmd/llm-scheduler)
cd "$root"
POTLUCK_OLDER_SCHEDULER="$work/llm-scheduler-older" GOFLAGS=-buildvcs=false \
	go test -count=1 -timeout 10m -run '^TestOlderSchedulerServesOnAStoreAfterALastBuildRemoval$' -v ./internal/e2e
