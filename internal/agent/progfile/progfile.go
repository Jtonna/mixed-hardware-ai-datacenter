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
// A file opened again by its name could have been changed by another writer
// meanwhile, which a hash over the download does not see. So at each opening
// its size must be the bytes written so far, else the download fails.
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
	if err := write(path, os.O_CREATE|flag, perm, 0, nil); err != nil {
		return nil, err
	}
	return &File{path: path}, nil
}

// Write implements io.Writer. A failed write of an earlier piece may be
// reported here or by Finish.
func (f *File) Write(p []byte) (int, error) {
	done := 0
	for f.err == nil && done < len(p) {
		n := min(len(p)-done, ChunkBytes-len(f.buf))
		f.buf = append(f.buf, p[done:done+n]...)
		done += n
		if len(f.buf) == ChunkBytes {
			f.flush()
		}
	}
	return done, f.err
}

// Finish ends the file. err is how the download ended: with nil the rest is
// written, and the file is complete only when Finish returns nil. After a
// failed download nothing more is written, and Finish returns err.
func (f *File) Finish(err error) error {
	if err == nil && f.err == nil {
		f.flush() // also with nothing left: the size is checked once more
	}
	f.buf = nil
	if err != nil {
		return err
	}
	return f.err
}

func (f *File) flush() {
	f.err = write(f.path, os.O_APPEND, 0, f.size, f.buf)
	f.size += int64(len(f.buf))
	f.buf = f.buf[:0]
}

// write opens the file, which must be size bytes long, writes b and closes
// it, with no fork meanwhile.
func write(path string, flag int, perm os.FileMode, size int64, b []byte) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	out, err := os.OpenFile(path, os.O_WRONLY|flag, perm)
	if err != nil {
		return err
	}
	fi, err := out.Stat()
	if err == nil && fi.Size() != size {
		err = fmt.Errorf("%s is %d bytes, %d were written: something else changed it", path, fi.Size(), size)
	}
	if err == nil && len(b) > 0 {
		_, err = out.Write(b)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
