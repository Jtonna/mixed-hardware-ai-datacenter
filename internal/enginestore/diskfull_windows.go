package enginestore

import "syscall"

// errDiskFullWindows is ERROR_DISK_FULL, what a write to a full NTFS volume returns.
var errDiskFullWindows error = syscall.Errno(112)
