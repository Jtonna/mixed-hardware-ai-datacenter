//go:build unix

package enginesets

import (
	"os"
	"syscall"
)

// fileID names one file (inode) on one filesystem.
type fileID struct{ dev, ino uint64 }

// identify returns a file's identity and its link count.
func identify(fi os.FileInfo) (fileID, uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, 0, false
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, uint64(st.Nlink), true
}
