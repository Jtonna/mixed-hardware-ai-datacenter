// Package privfile creates the scheduler's private data files: a database
// file is made empty with mode 0600 before SQLite opens it, so SQLite (which
// creates a missing file 0644 and gives its -wal and -shm files the main
// file's mode) never makes one others can read. The data folder is made
// 0711: others may pass through it (a role on the scheduler's machine
// reaches its build in the engine store and its key file that way) but not
// list or read it.
package privfile

import (
	"errors"
	"io/fs"
	"os"
)

// DirMode is the data folder's mode; FileMode a private file's.
const (
	DirMode  fs.FileMode = 0o711
	FileMode fs.FileMode = 0o600
)

// Dir makes dir (and missing parents) with DirMode; an existing folder is
// left as it is (the start-up migration tightens it).
func Dir(dir string) error { return os.MkdirAll(dir, DirMode) }

// File makes path an empty FileMode file when it does not exist; an
// existing file is left as it is.
func File(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, FileMode)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}
