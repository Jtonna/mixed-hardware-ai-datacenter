package main

import (
	"bytes"
	"strings"
	"testing"
)

// --container-network: publish by default (every agent before the flag),
// self accepted, anything else refused, and self with a publish address
// refused (it publishes nothing).
func TestParseFlagsContainerNetwork(t *testing.T) {
	base := []string{"--potluck", "192.0.2.1:3122", "--model-source", "push"}
	o, err := parseFlags(base, &bytes.Buffer{})
	if err != nil || o.ContainerNetwork != "publish" {
		t.Fatalf("default: %q %v", o.ContainerNetwork, err)
	}
	o, err = parseFlags(append(base, "--container-network", "self"), &bytes.Buffer{})
	if err != nil || o.ContainerNetwork != "self" {
		t.Fatalf("self: %q %v", o.ContainerNetwork, err)
	}
	if _, err = parseFlags(append(base, "--container-network", "host"), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "want publish or self") {
		t.Fatalf("host: %v", err)
	}
	_, err = parseFlags(append(base, "--container-network", "self", "--container-publish-ip", "127.0.0.1"), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "publishes nothing") {
		t.Fatalf("self with a publish address: %v", err)
	}
}
