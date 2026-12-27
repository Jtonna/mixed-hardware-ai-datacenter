//go:build !linux

package main

// platformMode runs a Linux-only mode; elsewhere there are none.
func platformMode(string, []string) bool { return false }
