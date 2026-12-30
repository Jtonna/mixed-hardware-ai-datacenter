// Package lib holds the llama engine package's library, embedded so the twin
// tool can read which cluster settings it uses (../tools/twin/cltable). It
// is not internal to the tool: the library belongs to the engine package,
// and the scheduler's made-twin differential (internal/scheduler, a test)
// reads it here too. The engine package script copies llama.star alone;
// neither the scheduler nor the agent links this package.
package lib

import _ "embed"

// Llama is llama.star, the library a llama profile script loads as
// "@llama//llama.star".
//
//go:embed llama.star
var Llama string
