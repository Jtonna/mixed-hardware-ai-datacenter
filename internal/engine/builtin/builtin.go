// Package builtin registers Potluck's built-in engines (llama, generic) in
// the engine registry. Import it for its side effect; the config package
// does, so every program that reads a configuration has them.
package builtin

import (
	_ "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/generic"
	_ "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
)
