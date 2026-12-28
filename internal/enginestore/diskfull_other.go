//go:build !windows

package enginestore

import "syscall"

// errDiskFullWindows is ENOSPC again off Windows (archive.go isNoSpace).
var errDiskFullWindows error = syscall.ENOSPC
