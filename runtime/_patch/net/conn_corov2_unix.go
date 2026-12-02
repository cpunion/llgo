//go:build (darwin || linux) && !baremetal && llgo_coro_v2

package net

import (
	"io"
	"runtime"
	"syscall"
)

// Read implements the Conn Read method.
// Calling c.fd.pfd.Read directly (matching netFD.Read + wrapSyscallError)
// eliminates the intermediate netFD.Read coroutine frame on every socket read
// and EAGAIN suspension while preserving KeepAlive and OpError semantics.
func (c *conn) Read(b []byte) (int, error) {
	if !c.ok() {
		return 0, syscall.EINVAL
	}
	n, err := c.fd.pfd.Read(b)
	runtime.KeepAlive(c.fd)
	if err == nil {
		return n, nil
	}
	err = wrapSyscallError(readSyscallName, err)
	if err != io.EOF {
		err = &OpError{Op: "read", Net: c.fd.net, Source: c.fd.laddr, Addr: c.fd.raddr, Err: err}
	}
	return n, err
}

// Write implements the Conn Write method.
// Calling c.fd.pfd.Write directly eliminates the intermediate netFD.Write
// coroutine frame on every socket write and EAGAIN suspension.
func (c *conn) Write(b []byte) (int, error) {
	if !c.ok() {
		return 0, syscall.EINVAL
	}
	n, err := c.fd.pfd.Write(b)
	runtime.KeepAlive(c.fd)
	if err == nil {
		return n, nil
	}
	err = wrapSyscallError(writeSyscallName, err)
	return n, &OpError{Op: "write", Net: c.fd.net, Source: c.fd.laddr, Addr: c.fd.raddr, Err: err}
}
