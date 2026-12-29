#!/bin/bash
# The twin tool's tests with every shell and awk capture-proc.sh must run
# under: sh and bash, busybox alone (busybox-static), mawk and gawk. The
# golang image has none of busybox, mawk or gawk, so a plain go test skips
# those runs; this script installs them and sets POTLUCK_GATE=1, under
# which a missing one fails the tests instead. Run it on a clean clone at
# the release commit; it reads the tree only (mounted read-only) and
# changes nothing outside its container.
#
#   usage: twin-script-tests.sh <src tree>
#
# env: GO_IMAGE (default golang:1.25), NAME (the container's name, default
#      potluck-twin-script-tests), CPUS (default 4)
set -u
SRC=${1:?src tree}
SRC=$(cd -- "$SRC" && pwd) || { echo "twin-script-tests: no src tree $1" >&2; exit 1; }
IMG=${GO_IMAGE:-golang:1.25}
docker run --rm --init --name "${NAME:-potluck-twin-script-tests}" --cpus "${CPUS:-4}" -v "$SRC":/src:ro -w /src -e GOFLAGS=-buildvcs=false -e GOCACHE=/tmp/gocache -e POTLUCK_GATE=1 "$IMG" sh -c '
	set -e
	apt-get update -qq >/dev/null
	DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends busybox-static mawk gawk >/dev/null
	echo "busybox: $(busybox | head -1)"; echo "gawk: $(gawk --version | head -1)"; echo "mawk: $(mawk -W version 2>&1 | head -1)"
	rc=0
	go test -count=1 -v ./examples/engines/llama/tools/twin/ > /tmp/twin-tests.txt 2>&1 || rc=$?
	grep -E "^(--- |ok|FAIL)|POTLUCK_GATE=1|capture-proc.sh runs" /tmp/twin-tests.txt || true
	[ "$rc" = 0 ] || tail -40 /tmp/twin-tests.txt
	echo "go test exit $rc"
	exit $rc
' </dev/null
