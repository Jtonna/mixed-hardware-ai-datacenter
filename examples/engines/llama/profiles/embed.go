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

// GroupSplit is group-split.star: one llama.cpp model over any free nodes of
// one platform, its host named or one of them.
//
//go:embed group-split.star
var GroupSplit string

// Template is template.json: the profile bodies around Single ("one_node")
// and GroupSplit ("group"), with <...> where a value is needed. twin profile
// new fills them.
//
//go:embed template.json
var Template string

// Figures is figures.star: it measures the memory figures of a profile that
// runs one of the scripts above and never loads a model (package figures).
//
//go:embed figures.star
var Figures string
