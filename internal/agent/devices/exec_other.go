//go:build !unix

package devices

import "os/exec"

// ownGroup: no process groups here; WaitDelay alone keeps the wait bounded.
func ownGroup(*exec.Cmd) {}

func killGroup(*exec.Cmd) {}
