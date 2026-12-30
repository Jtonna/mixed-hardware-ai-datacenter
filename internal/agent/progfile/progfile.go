// Package progfile writes a program file that this process starts afterwards,
// so that the start cannot fail with "text file busy".
//
// Linux refuses to start a file that any process holds open for writing. A
// child forked for something else (a device read, another launch) holds a
// copy of every open descriptor until it execs, so a file open for writing
// during a fork stays open past its Close here. The refusal is about the
// file, not its name: a rename does not help.
//
// A download may last minutes, so syscall.ForkLock is not held for all of
// it. The file is open only while one piece of at most ChunkBytes, already in
// memory, is appended, and the lock is held for reading just then: no child
// ever gets the descriptor, and a fork waits for one piece at most, never
// for the network.
//
// The package relies on one writer per path: the caller sees to that. A file
// opened again by its name could have been changed by another writer
// meanwhile, which a hash over the download does not see. So at each opening,
// and after the last close, its size must be the bytes written so far, else
// the download fails. That is a backstop, not a lock: a change that keeps the
// size, or one after the last look, is not noticed.
package progfile

import (
	"fmt"
	"os"
	"syscall"
)

// ChunkBytes is the most that is written under one hold of the lock.
const ChunkBytes = 1 << 20

// File is a program file being written. It is not open between two pieces.
type File struct {
	path string
	size int64 // written so far
	buf  []byte
	err  error // the first failed write; every later call returns it
}

// Create makes the file, empty. flag is os.O_EXCL (it must not exist) or
// os.O_TRUNC (an earlier one is emptied).
func Create(path string, flag int, perm os.FileMode) (*File, error) {
	if _, err := write(path, os.O_CREATE|flag, perm, 0, nil); err != nil {
		return nil, err
	}
	return &File{path: path}, nil
}

// Write implements io.Writer. It collects a piece and writes it when it is
// full; with an error it returns how many bytes of p reached the file. The
// rest of the last piece is written by Finish.
func (f *File) Write(p []byte) (int, error) {
	done := 0
	for f.err == nil && done < len(p) {
		earlier := len(f.buf) // of the piece, from calls before this one
		n := min(len(p)-done, ChunkBytes-earlier)
		f.buf = append(f.buf, p[done:done+n]...)
		if len(f.buf) == ChunkBytes {
			if wrote := f.flush(); f.err != nil {
				return done + max(0, wrote-earlier), f.err
			}
		}
		done += n
	}
	return done, f.err
}

// Finish ends the file. err is how the download ended: with nil the rest is
// written, and the file is complete only when Finish returns nil. After a
// failed download nothing more is written, and Finish returns err.
func (f *File) Finish(err error) error {
	if err == nil && f.err == nil && len(f.buf) > 0 {
		f.flush()
	}
	if err == nil && f.err == nil {
		var fi os.FileInfo
		if fi, f.err = os.Stat(f.path); f.err == nil {
			f.err = checkSize(f.path, fi, f.size)
		}
	}
	f.buf = nil
	if err != nil {
		return err
	}
	return f.err
}

// flush writes the piece and returns how much of it reached the file.
func (f *File) flush() (n int) {
	n, f.err = write(f.path, os.O_APPEND, 0, f.size, f.buf)
	f.size += int64(n)
	f.buf = f.buf[:0]
	return n
}

func checkSize(path string, fi os.FileInfo, want int64) error {
	if fi.Size() != want {
		return fmt.Errorf("%s is %d bytes, %d were written: something else changed it", path, fi.Size(), want)
	}
	return nil
}

// write opens the file, which must be size bytes long, writes b and closes
// it, with no fork meanwhile.
func write(path string, flag int, perm os.FileMode, size int64, b []byte) (n int, err error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	out, err := os.OpenFile(path, os.O_WRONLY|flag, perm)
	if err != nil {
		return 0, err
	}
	fi, err := out.Stat()
	if err == nil {
		err = checkSize(path, fi, size)
	}
	if err == nil && len(b) > 0 {
		n, err = out.Write(b)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}
