//go:build !unix

package pool

import (
	"errors"
	"os"
)

// openLaunchLog opens a launch log file to append, created 0600; only a
// regular file is written to.
func openLaunchLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, errors.New(path + " is not a regular file")
	}
	return f, nil
}
