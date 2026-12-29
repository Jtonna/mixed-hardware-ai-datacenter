//go:build !linux

package scheduler

import "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"

// Off Linux there is no probe helper: a role starts directly (as RunAs, if
// set, through SysProcAttr), without limits, no_new_privs or a parent-death
// signal. Development machines only: the scheduler's machine runs Linux.
func (l *LocalLaunch) wrap(string) func(argv, env []string) (instance.Wrapped, error) { return nil }

func (l *LocalLaunch) startRunAs() *instance.Credential { return l.RunAs }

func (l *LocalLaunch) reapRoles() error { return nil }

// ownPIDNamespace: off Linux nothing is reaped by uid, so no check.
var ownPIDNamespace = func() (bool, error) { return true, nil }
