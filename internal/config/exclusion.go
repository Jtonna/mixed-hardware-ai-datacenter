package config

import (
	"fmt"
	"strings"
)

// LoadedOnExcluded is an instance that runs on a node exclude_nodes names:
// placed before the exclusion, it is not drained and keeps running and
// serving until it is unloaded (0.1.7). Nodes are the excluded nodes it
// holds (hostname, or id when the hostname is not known), Entries the
// matching exclude_nodes entries in the same order, LoadedSince unix ms
// (ready since, or created while it is still starting).
type LoadedOnExcluded struct {
	Profile     string   `json:"profile"`
	State       string   `json:"state"`
	Nodes       []string `json:"nodes"`
	Entries     []string `json:"entries"`
	LoadedSince int64    `json:"loaded_since"`
}

// Warning is the instance in words, as configuration writes return it.
func (l LoadedOnExcluded) Warning() string {
	word := "node"
	if len(l.Nodes) > 1 {
		word = "nodes"
	}
	return fmt.Sprintf("profile %q is loaded on excluded %s %s (exclude_nodes %s); it is not drained: it keeps running and serving until it is unloaded",
		l.Profile, word, strings.Join(l.Nodes, ", "), strings.Join(quoteAll(l.Entries), ", "))
}

func quoteAll(s []string) []string {
	out := make([]string, len(s))
	for i, x := range s {
		out[i] = fmt.Sprintf("%q", x)
	}
	return out
}
