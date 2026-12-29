//go:build !potluck_e2e

package main

// testCgroup: the release build reads only its real cgroup; no variable
// can name another (testcgroup_e2e.go is the end-to-end tests' build).
func testCgroup() (string, bool) { return "", false }
