//go:build (darwin || linux) && !baremetal && llgo_coro_v2

package poll

import (
	"internal/strconv"
	"io"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// Pass scalar arguments to the runtime's nonblocking syscall entry points.
// The capacity is irrelevant, and passing a slice spills it to the C ABI stack.
func runtime_corov2_nonblockRead(fd int, data *byte, size uintptr) (int, uintptr)
func runtime_corov2_nonblockWrite(fd int, data *byte, size uintptr) (int, uintptr)
func runtime_corov2_pollWaitStart(ctx uintptr, mode int) (int, bool)
func runtime_corov2_pollWaitErr(ctx uintptr, mode int) int

// runtime_corov2_pollSuspend is lowered directly by the CoroV2 compiler into
// an inline coroutine suspend point inside FD.Read/FD.Write, avoiding extra
// pollDesc.wait and runtime_pollWait child coroutine frames on every EAGAIN.
func runtime_corov2_pollSuspend() {}

// tryRWLock attempts an uncontended read or write lock acquisition on mu
// without crossing into an async semaphore wait.
func (mu *fdMutex) tryRWLock(read bool) (locked bool, closed bool) {
	mutexBit := uint64(mutexWLock)
	if read {
		mutexBit = mutexRLock
	}
	old := atomic.LoadUint64(&mu.state)
	if old&mutexClosed != 0 {
		return false, true
	}
	if old&mutexBit != 0 {
		return false, false
	}
	newState := (old | mutexBit) + mutexRef
	if newState&mutexRefMask == 0 {
		return false, false
	}
	return atomic.CompareAndSwapUint64(&mu.state, old, newState), false
}

// readUnpollable handles Read on FDs without a netpoll descriptor (regular
// files and blocking pipes) as a Plain function with zero coroutine overhead.
// Calling syscall.Read directly keeps readUnpollable strictly Plain during
// CoroV2 classification (avoiding forcing callers onto an async/OSR path).
func (fd *FD) readUnpollable(p []byte) (int, error) {
	var (
		n   int
		err error
	)
	for {
		n, err = syscall.Read(fd.Sysfd, p)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		n = 0
	}
	return n, fd.eofError(n, err)
}

// writeUnpollable handles Write on FDs without a netpoll descriptor (regular
// files and blocking pipes) as a Plain function with zero coroutine overhead.
func (fd *FD) writeUnpollable(p []byte) (int, error, int, int) {
	var nn int
	for {
		max := len(p)
		if fd.IsStream && max-nn > maxRW {
			max = nn + maxRW
		}
		var (
			n   int
			err error
		)
		for {
			n, err = syscall.Write(fd.Sysfd, p[nn:max])
			if err != syscall.EINTR {
				break
			}
		}
		if n > 0 {
			if n > max-nn {
				return nn, nil, n, max - nn
			}
			nn += n
		}
		if nn == len(p) {
			return nn, err, 0, 0
		}
		if err != nil {
			return nn, err, 0, 0
		}
		if n == 0 {
			return nn, io.ErrUnexpectedEOF, 0, 0
		}
	}
}

// Seek wraps syscall.Seek with Plain fdMutex incref/decref fast paths so
// uncontended file seeks avoid async incref/decref coroutine overhead while
// preserving deferred destroy semantics on concurrent Close.
func (fd *FD) Seek(offset int64, whence int) (int64, error) {
	if !fd.fdmu.incref() {
		return 0, errClosing(fd.isFile)
	}
	n, err := syscall.Seek(fd.Sysfd, offset, whence)
	if fd.fdmu.decref() {
		fd.destroy()
	}
	return n, err
}

// readBlocking handles Read for pollable FDs switched to blocking mode via
// SetBlocking.
func (fd *FD) readBlocking(p []byte) (int, error) {
	for {
		n, err := ignoringEINTRIO(syscall.Read, fd.Sysfd, p)
		if err != nil {
			n = 0
			if err == syscall.EAGAIN && fd.pd.pollable() {
				if err = fd.pd.waitRead(fd.isFile); err == nil {
					continue
				}
			}
		}
		return n, fd.eofError(n, err)
	}
}

// writeBlocking handles Write for pollable FDs switched to blocking mode via
// SetBlocking, releasing the write lock before returning.
func (fd *FD) writeBlocking(p []byte) (int, error) {
	var nn int
	var err error
	for {
		max := len(p)
		if fd.IsStream && max-nn > maxRW {
			max = nn + maxRW
		}
		var n int
		n, err = ignoringEINTRIO(syscall.Write, fd.Sysfd, p[nn:max])
		if n > 0 {
			if n > max-nn {
				if fd.fdmu.rwunlock(false) {
					fd.destroy()
				}
				panic("invalid return from write: got " + strconv.Itoa(n) + " from a write of " + strconv.Itoa(max-nn))
			}
			nn += n
		}
		if nn == len(p) {
			break
		}
		if err == syscall.EAGAIN && fd.pd.pollable() {
			if err = fd.pd.waitWrite(fd.isFile); err == nil {
				continue
			}
		}
		if err != nil {
			break
		}
		if n == 0 {
			err = io.ErrUnexpectedEOF
			break
		}
	}
	if fd.fdmu.rwunlock(false) {
		fd.destroy()
	}
	return nn, err
}

// Read implements io.Reader.
func (fd *FD) Read(p []byte) (int, error) {
	if locked, closed := fd.fdmu.tryRWLock(true); !locked {
		if closed {
			return 0, errClosing(fd.isFile)
		}
		if err := fd.readLock(); err != nil {
			return 0, err
		}
	}
	var n int
	var err error
	if len(p) == 0 {
		goto done
	}
	if fd.pd.runtimeCtx != 0 {
		if res := runtime_pollReset(fd.pd.runtimeCtx, 'r'); res != 0 {
			err = convertErr(res, fd.isFile)
			goto done
		}
	}
	if fd.IsStream && len(p) > maxRW {
		p = p[:maxRW]
	}
	if fd.pd.runtimeCtx == 0 {
		n, err = fd.readUnpollable(p)
		goto done
	}
	if atomic.LoadUint32(&fd.isBlocking) != 0 {
		n, err = fd.readBlocking(p)
		goto done
	}
	for {
		var errno uintptr
		n, errno = runtime_corov2_nonblockRead(fd.Sysfd, unsafe.SliceData(p), uintptr(len(p)))
		if errno == 0 {
			err = fd.eofError(n, nil)
			break
		}
		if errno == uintptr(syscall.EINTR) {
			continue
		}
		if errno == uintptr(syscall.EAGAIN) {
			res, needPark := runtime_corov2_pollWaitStart(fd.pd.runtimeCtx, 'r')
			if needPark {
				runtime_corov2_pollSuspend()
				res = runtime_corov2_pollWaitErr(fd.pd.runtimeCtx, 'r')
			}
			if res == 0 {
				continue
			}
			n = 0
			err = fd.eofError(0, convertErr(res, fd.isFile))
			break
		}
		n = 0
		err = fd.eofError(0, syscall.Errno(errno))
		break
	}
done:
	if fd.fdmu.rwunlock(true) {
		fd.destroy()
	}
	return n, err
}

// Write implements io.Writer.
func (fd *FD) Write(p []byte) (int, error) {
	if locked, closed := fd.fdmu.tryRWLock(false); !locked {
		if closed {
			return 0, errClosing(fd.isFile)
		}
		if err := fd.writeLock(); err != nil {
			return 0, err
		}
	}
	var nn int
	var err error
	if fd.pd.runtimeCtx != 0 {
		if res := runtime_pollReset(fd.pd.runtimeCtx, 'w'); res != 0 {
			err = convertErr(res, fd.isFile)
			goto done
		}
	}
	if fd.pd.runtimeCtx == 0 {
		var badN, badMax int
		nn, err, badN, badMax = fd.writeUnpollable(p)
		if badN > 0 {
			if fd.fdmu.rwunlock(false) {
				fd.destroy()
			}
			panic("invalid return from write: got " + strconv.Itoa(badN) + " from a write of " + strconv.Itoa(badMax))
		}
		goto done
	}
	if atomic.LoadUint32(&fd.isBlocking) != 0 {
		return fd.writeBlocking(p)
	}
	for {
		max := len(p)
		if fd.IsStream && max-nn > maxRW {
			max = nn + maxRW
		}
		chunk := p[nn:max]
		n, errno := runtime_corov2_nonblockWrite(fd.Sysfd, unsafe.SliceData(chunk), uintptr(len(chunk)))
		if errno == uintptr(syscall.EINTR) {
			continue
		}
		if errno == 0 && n > 0 {
			if n > max-nn {
				if fd.fdmu.rwunlock(false) {
					fd.destroy()
				}
				panic("invalid return from write: got " + strconv.Itoa(n) + " from a write of " + strconv.Itoa(max-nn))
			}
			nn += n
		}
		if nn == len(p) {
			if errno != 0 {
				err = syscall.Errno(errno)
			}
			break
		}
		if errno == uintptr(syscall.EAGAIN) {
			res, needPark := runtime_corov2_pollWaitStart(fd.pd.runtimeCtx, 'w')
			if needPark {
				runtime_corov2_pollSuspend()
				res = runtime_corov2_pollWaitErr(fd.pd.runtimeCtx, 'w')
			}
			if res == 0 {
				continue
			}
			err = convertErr(res, fd.isFile)
			break
		}
		if errno != 0 {
			err = syscall.Errno(errno)
			break
		}
		if n == 0 {
			err = io.ErrUnexpectedEOF
			break
		}
	}
done:
	if fd.fdmu.rwunlock(false) {
		fd.destroy()
	}
	return nn, err
}
