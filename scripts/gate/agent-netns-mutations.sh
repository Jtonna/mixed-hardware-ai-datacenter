#!/bin/sh
# Mutation proof for --container-network self: each mutation below breaks one
# rule of the mode, and the agent's tests must FAIL on every one of them.
# Expected-to-fail by design: a mutation the tests do not catch prints
# "FAIL survived" and the script exits 1. Run from the repository root in a
# Linux container (golang image); the tree is copied, never changed.
set -u
src=$(pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
pkgs="./internal/agent/runner/ ./internal/agent/launch/ ./internal/agent/agent/ ./cmd/potluck-agent/"
rc=0
mutate() { # name file perl-substitution
	rm -rf "$work/t" && cp -r "$src" "$work/t"
	f="$work/t/$2"
	before=$(sha256sum "$f")
	perl -0pi -e "$3" "$f"
	if [ "$(sha256sum "$f")" = "$before" ]; then
		echo "FAIL $1: the mutation did not apply"; rc=1; return
	fi
	if ! (cd "$work/t" && go vet $pkgs >/dev/null 2>&1); then
		echo "FAIL $1: the mutant does not compile (a test must catch it, not the compiler)"; rc=1; return
	fi
	if (cd "$work/t" && go test -count=1 $pkgs >/dev/null 2>&1); then
		echo "FAIL survived $1"; rc=1
	else
		echo "PASS killed $1"
	fi
}
mutate "ports published in a shared namespace" internal/agent/runner/docker.go 's/len\(s\.Ports\) > 0 && s\.NetworkMode == ""/len(s.Ports) > 0/'
mutate "NetworkMode sent in publish mode" internal/agent/runner/docker.go 's/json:"NetworkMode,omitempty"/json:"NetworkMode"/'
mutate "network mode not passed to the engine" internal/agent/runner/container.go 's/\n\t\tNetworkMode: s\.NetworkMode\}/}/'
mutate "runner takes ports with a network mode" internal/agent/runner/container.go 's/if s\.NetworkMode != "" && len\(s\.Ports\) > 0/if false \&\& s.NetworkMode != ""/'
mutate "old-namespace container adopted" internal/agent/runner/container.go 's/\tif c\.NetworkMode != "" \{\n\t\t\/\/ It joined/\tif false \&\& c.NetworkMode != "" {\n\t\t\/\/ It joined/'
mutate "launch publishes in a shared namespace" internal/agent/launch/generic.go 's/if mode := m\.netMode\(\); mode != ""/if mode := m.netMode(); false \&\& mode != ""/'
mutate "publish address checked in a shared namespace" internal/agent/launch/generic.go 's/if container && m\.netMode\(\) == ""/if container/'
mutate "container_launch advertised without the own container" internal/agent/agent/agent.go 's/\tif a\.containerNetErr != nil \{/\tif false \&\& a.containerNetErr != nil {/'
mutate "self accepted with a publish address" internal/agent/agent/netmode.go 's/if publishIP != ""/if false/'
mutate "self mode never set" internal/agent/agent/agent.go 's/if opt\.ContainerNetwork == ContainerNetworkSelf \{/if false \&\& opt.ContainerNetwork == ContainerNetworkSelf {/'
exit $rc
