package enginegolden

import "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"

// The tests of this package still write built-in profiles
// (config.BuiltinForTests).
func init() { config.BuiltinForTests(true) }
