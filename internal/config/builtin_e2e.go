//go:build potluck_e2e

package config

// The end-to-end tests still run built-in profiles (unsupported.go). The
// release build does not contain this file.
func init() { BuiltinForTests(true) }
