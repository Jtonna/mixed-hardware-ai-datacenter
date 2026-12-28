//go:build !unix

package e2e

import "os"

func inode(os.FileInfo) (uint64, bool) { return 0, false }
