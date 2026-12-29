//go:build unix

package pool

import "syscall"

// logNoFollow: a launch log file is never opened through a link in the
// log folder.
const logNoFollow = syscall.O_NOFOLLOW
