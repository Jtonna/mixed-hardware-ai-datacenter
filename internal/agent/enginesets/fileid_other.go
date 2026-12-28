//go:build !unix

package enginesets

import "os"

// fileID names one file (inode) on one filesystem.
type fileID struct{ dev, ino uint64 }

// identify is not known here: every name counts against the budget.
func identify(os.FileInfo) (fileID, uint64, bool) { return fileID{}, 0, false }
