//go:build unix

package pool

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// openLaunchLog opens a launch log file to append, created 0600. It is
// opened without following a link and without waiting (O_NONBLOCK: a FIFO
// without a reader fails at once, one with a reader is refused below),
// then checked on the open descriptor: only a regular file with one link
// is written to.
func openLaunchLog(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_APPEND|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		unix.Close(fd)
		return nil, errors.New(path + " is not a regular file")
	case st.Nlink != 1:
		unix.Close(fd)
		return nil, errors.New(path + " has other links")
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "fcntl", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}
