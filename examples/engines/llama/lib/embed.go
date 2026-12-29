// Package lib holds the llama engine package's library, embedded so tools
// can read it (the twin tool reads the cluster settings it uses, ../tools/twin
// /cltable). The engine package script copies llama.star alone; nothing here
// is used by Potluck itself.
package lib

import _ "embed"

// Llama is llama.star, the library a llama profile script loads as
// "@llama//llama.star".
//
//go:embed llama.star
var Llama string
