// Package profiles holds the llama engine package's example profile
// scripts, embedded so tools can write them into a profile body (the twin
// tool, ../tools/twin). Nothing here is used by Potluck itself.
package profiles

import _ "embed"

// Single is single.star: one llama.cpp model on one named node.
//
//go:embed single.star
var Single string

// Split is split.star: one llama.cpp model split over a fixed, named set of
// nodes, the host first.
//
//go:embed split.star
var Split string
