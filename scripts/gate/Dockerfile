# The image a counted test run uses (docs/release-gates.md): Go, and the
# programs without which tests skip: node, jq, unzip, busybox, mawk, gawk.
# Build: docker build -t potluck-gate-tests scripts/gate
# Run:   docker run --init --rm -v <clean clone>:/src:ro -w /src -e POTLUCK_GATE=1 potluck-gate-tests \
#            go test -v -count=1 -timeout 40m -p 1 ./...
FROM golang:1.25@sha256:699337d620559a59b4a2bb298ad59611e535d2ee755a34cf2d2a98f37578dc80
RUN apt-get update && apt-get install -y --no-install-recommends jq unzip busybox mawk gawk && rm -rf /var/lib/apt/lists/*
COPY --from=node:22.13.1-bookworm-slim@sha256:83fdfa2a4de32d7f8d79829ea259bd6a4821f8b2d123204ac467fbe3966450fc /usr/local/bin/node /usr/local/bin/node
ENV GOFLAGS=-buildvcs=false
