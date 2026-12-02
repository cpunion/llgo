//go:build (darwin || linux) && !baremetal && llgo_coro_v2

package os

import (
	"io"
	"runtime"
	"syscall"
)

// Read reads up to len(b) bytes from the File and stores them in b.
// Calling f.pfd.Read directly (matching Go's inlined f.read) and returning
// immediately on e == nil lets CoroV2 keep the hot path on a single zero-frame
// call without entering f.read$async or wrapErr$async.
func (f *File) Read(b []byte) (n int, err error) {
	if err := f.checkValid("read"); err != nil {
		return 0, err
	}
	n, e := f.pfd.Read(b)
	runtime.KeepAlive(f)
	if e == nil {
		return n, nil
	}
	return n, f.wrapErr("read", e)
}

// Write writes len(b) bytes from b to the File.
// Calling f.pfd.Write directly and returning immediately when e == nil &&
// n == len(b) keeps normal full writes on a single zero-frame call without
// entering f.write$async, epipecheck$async, or wrapErr$async.
func (f *File) Write(b []byte) (n int, err error) {
	if err := f.checkValid("write"); err != nil {
		return 0, err
	}
	n, e := f.pfd.Write(b)
	runtime.KeepAlive(f)
	if e == nil && n == len(b) {
		return n, nil
	}
	if n < 0 {
		n = 0
	}
	if n != len(b) {
		err = io.ErrShortWrite
	}

	epipecheck(f, e)

	if e != nil {
		err = f.wrapErr("write", e)
	}

	return n, err
}

// Seek sets the offset for the next Read or Write on file to offset.
// Guarding f.dirinfo.Swap(nil) with a cheap Load check avoids an unconditional
// seq-cst SWPAL on regular files, and calling f.pfd.Seek directly eliminates
// the intermediate f.seek$async frame.
func (f *File) Seek(offset int64, whence int) (ret int64, err error) {
	if err := f.checkValid("seek"); err != nil {
		return 0, err
	}
	if f.dirinfo.Load() != nil {
		if info := f.dirinfo.Swap(nil); info != nil {
			info.close()
		}
	}
	r, e := f.pfd.Seek(offset, whence)
	runtime.KeepAlive(f)
	if e == nil {
		if r == 0 || f.dirinfo.Load() == nil {
			return r, nil
		}
		e = syscall.EISDIR
	}
	return 0, f.wrapErr("seek", e)
}
