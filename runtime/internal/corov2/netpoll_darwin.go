//go:build llgo && darwin && !baremetal

package corov2

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	cliteos "github.com/xgo-dev/llgo/runtime/internal/clite/os"
	csyscall "github.com/xgo-dev/llgo/runtime/internal/clite/syscall"
	ct "github.com/xgo-dev/llgo/runtime/internal/clite/time"
)

const (
	kqEvAdd      uint16 = 0x0001
	kqEvDelete   uint16 = 0x0002
	kqEvOneshot  uint16 = 0x0010
	kqEvClear    uint16 = 0x0020
	kqEvError    uint16 = 0x4000
	kqEvEOF      uint16 = 0x8000
	kqEvfiltRead int16  = -1
	kqEvfiltWr   int16  = -2
	kqEvfiltUser int16  = -10
	kqNoteTrig   uint32 = 0x01000000
)

//go:linkname c_kqueue C.kqueue
func c_kqueue() c.Int

//go:linkname c_kevent C.kevent
func c_kevent(kq c.Int, changelist *csyscall.Kevent_t, nchanges c.Int, eventlist *csyscall.Kevent_t, nevents c.Int, timeout *ct.Timespec) c.Int

type osNetpoll struct {
	kq          c.Int
	wakePending uint32 // atomic
	ts          ct.Timespec
	events      [128]csyscall.Kevent_t
}

func (o *osNetpoll) init() int {
	kq := c_kqueue()
	if kq < 0 {
		return int(cliteos.Errno())
	}
	flags := cliteos.Fcntl(kq, c.Int(csyscall.F_GETFD))
	if flags >= 0 {
		_ = cliteos.Fcntl(kq, c.Int(csyscall.F_SETFD), uintptr(flags)|uintptr(csyscall.FD_CLOEXEC))
	}
	// Register EVFILT_USER wake event once so Wake() needs no pipe fds.
	var ev csyscall.Kevent_t
	ev.Ident = 0
	ev.Filter = kqEvfiltUser
	ev.Flags = kqEvAdd | kqEvClear
	for {
		if c_kevent(kq, &ev, 1, nil, 0, nil) >= 0 {
			break
		}
		if int(cliteos.Errno()) != int(csyscall.EINTR) {
			_ = cliteos.Close(kq)
			return int(cliteos.Errno())
		}
	}
	o.kq = kq
	return 0
}

func (o *osNetpoll) isInternalFD(fd uintptr) bool {
	return o.kq >= 0 && fd == uintptr(o.kq)
}

func (o *osNetpoll) open(fd uintptr, pd *PollDesc) int {
	// Register EVFILT_READ eagerly; EVFILT_WRITE is registered lazily on the
	// first write EAGAIN/EINPROGRESS in armWrite so sockets that never block
	// on write avoid spurious EVFILT_WRITE notifications on every peer read.
	var ev csyscall.Kevent_t
	ev = csyscall.Kevent_t{
		Ident:  uint64(fd),
		Filter: kqEvfiltRead,
		Flags:  kqEvAdd | kqEvClear,
		Udata:  (*byte)(unsafe.Pointer(pd)),
	}
	for {
		if c_kevent(o.kq, &ev, 1, nil, 0, nil) >= 0 {
			return 0
		}
		errno := int(cliteos.Errno())
		if errno == int(csyscall.EINTR) {
			continue
		}
		return errno
	}
}

func (o *osNetpoll) armWrite(fd uintptr, pd *PollDesc) {
	ev := csyscall.Kevent_t{
		Ident:  uint64(fd),
		Filter: kqEvfiltWr,
		Flags:  kqEvAdd | kqEvOneshot,
		Udata:  (*byte)(unsafe.Pointer(pd)),
	}
	for {
		if c_kevent(o.kq, &ev, 1, nil, 0, nil) >= 0 {
			return
		}
		if int(cliteos.Errno()) != int(csyscall.EINTR) {
			return
		}
	}
}

func (o *osNetpoll) close(fd uintptr, writeArmed bool) {
	var ev [2]csyscall.Kevent_t
	ev[0] = csyscall.Kevent_t{
		Ident:  uint64(fd),
		Filter: kqEvfiltRead,
		Flags:  kqEvDelete,
	}
	n := c.Int(1)
	if writeArmed {
		ev[1] = csyscall.Kevent_t{
			Ident:  uint64(fd),
			Filter: kqEvfiltWr,
			Flags:  kqEvDelete,
		}
		n = 2
	}
	_ = c_kevent(o.kq, &ev[0], n, nil, 0, nil)
}

func (o *osNetpoll) wake() {
	if !atomicCasU32(&o.wakePending, 0, 1) {
		return
	}
	var ev csyscall.Kevent_t
	ev.Ident = 0
	ev.Filter = kqEvfiltUser
	ev.Fflags = kqNoteTrig
	for {
		if c_kevent(o.kq, &ev, 1, nil, 0, nil) >= 0 {
			return
		}
		if int(cliteos.Errno()) != int(csyscall.EINTR) {
			atomicStoreU32(&o.wakePending, 0)
			return
		}
	}
}

func (o *osNetpoll) poll(np *Netpoller, delayNs int64) *G {
	var tsPtr *ct.Timespec
	if delayNs == 0 {
		o.ts.Sec = 0
		o.ts.Nsec = 0
		tsPtr = &o.ts
	} else if delayNs > 0 {
		const maxWaitNs = int64(24 * 60 * 60 * 1e9)
		if delayNs > maxWaitNs {
			delayNs = maxWaitNs
		}
		o.ts.Sec = ct.TimeT(delayNs / 1_000_000_000)
		o.ts.Nsec = c.Long(delayNs % 1_000_000_000)
		tsPtr = &o.ts
	}

retry:
	n := c_kevent(o.kq, nil, 0, &o.events[0], c.Int(len(o.events)), tsPtr)
	if n < 0 {
		if int(cliteos.Errno()) == int(csyscall.EINTR) {
			if delayNs < 0 {
				goto retry
			}
		}
		return nil
	}
	if n == 0 {
		return nil
	}

	var ready netpollReadyBatch
	for i := 0; i < int(n); i++ {
		ev := &o.events[i]
		if ev.Filter == kqEvfiltUser {
			atomicStoreU32(&o.wakePending, 0)
			continue
		}
		if ev.Udata == nil {
			continue
		}
		pd := (*PollDesc)(unsafe.Pointer(ev.Udata))
		var wakeR, wakeW bool
		if ev.Filter == kqEvfiltRead {
			wakeR = true
			if ev.Flags&(kqEvEOF|kqEvError) != 0 {
				wakeW = true
			}
		} else if ev.Filter == kqEvfiltWr {
			atomicStoreU32(&pd.writeArmed, 0)
			wakeW = true
			if ev.Flags&(kqEvEOF|kqEvError) != 0 {
				wakeR = true
			}
		}
		if wakeR || wakeW {
			ready.ready(pd, wakeR, wakeW)
		}
	}
	return ready.finish(np)
}
