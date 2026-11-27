//go:build llgo && linux && !baremetal

package corov2

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	cliteos "github.com/xgo-dev/llgo/runtime/internal/clite/os"
	csyscall "github.com/xgo-dev/llgo/runtime/internal/clite/syscall"
)

const (
	epCloexec = 0x80000
	epCtlAdd  = 1
	epCtlDel  = 2
	epIn      = 0x001
	epOut     = 0x004
	epErr     = 0x008
	epHup     = 0x010
	epRdHup   = 0x2000
	epET      = 0x80000000

	efdCloexec  = 0x80000
	efdNonblock = 0x800
)

// epollEvent matches struct epoll_event on Linux (packed on amd64, natural on arm64).
type epollEvent struct {
	events uint32
	data   uint64
}

//go:linkname c_epoll_create1 C.epoll_create1
func c_epoll_create1(flags c.Int) c.Int

//go:linkname c_epoll_ctl C.epoll_ctl
func c_epoll_ctl(epfd, op, fd c.Int, event *epollEvent) c.Int

//go:linkname c_epoll_wait C.epoll_wait
func c_epoll_wait(epfd c.Int, events *epollEvent, maxevents, timeout c.Int) c.Int

//go:linkname c_eventfd C.eventfd
func c_eventfd(initval c.Uint, flags c.Int) c.Int

type osNetpoll struct {
	epfd        c.Int
	wakefd      c.Int
	wakePending uint32 // atomic
	events      [64]epollEvent
}

func (o *osNetpoll) init() int {
	epfd := c_epoll_create1(epCloexec)
	if epfd < 0 {
		return int(cliteos.Errno())
	}
	wfd := c_eventfd(0, efdCloexec|efdNonblock)
	if wfd < 0 {
		_ = cliteos.Close(epfd)
		return int(cliteos.Errno())
	}
	ev := epollEvent{
		events: epIn | epET,
		data:   0, // 0 identifies wakefd
	}
	if c_epoll_ctl(epfd, epCtlAdd, wfd, &ev) < 0 {
		errno := int(cliteos.Errno())
		_ = cliteos.Close(wfd)
		_ = cliteos.Close(epfd)
		return errno
	}
	o.epfd = epfd
	o.wakefd = wfd
	return 0
}

func (o *osNetpoll) isInternalFD(fd uintptr) bool {
	return (o.epfd >= 0 && fd == uintptr(o.epfd)) || (o.wakefd >= 0 && fd == uintptr(o.wakefd))
}

func (o *osNetpoll) open(fd uintptr, pd *PollDesc) int {
	ev := epollEvent{
		events: epIn | epOut | epRdHup | epET,
		data:   uint64(uintptr(unsafe.Pointer(pd))),
	}
	if c_epoll_ctl(o.epfd, epCtlAdd, c.Int(fd), &ev) < 0 {
		return int(cliteos.Errno())
	}
	return 0
}

func (o *osNetpoll) close(fd uintptr) {
	var ev epollEvent
	_ = c_epoll_ctl(o.epfd, epCtlDel, c.Int(fd), &ev)
}

func (o *osNetpoll) wake() {
	if !atomicCasU32(&o.wakePending, 0, 1) {
		return
	}
	var one uint64 = 1
	_ = cliteos.Write(o.wakefd, unsafe.Pointer(&one), 8)
}

func (o *osNetpoll) poll(np *Netpoller, delayNs int64) *G {
	var waitMs c.Int
	if delayNs < 0 {
		waitMs = -1
	} else if delayNs == 0 {
		waitMs = 0
	} else {
		ms := (delayNs + 999_999) / 1_000_000
		if ms > 1<<30 {
			ms = 1 << 30
		}
		waitMs = c.Int(ms)
	}

retry:
	n := c_epoll_wait(o.epfd, &o.events[0], c.Int(len(o.events)), waitMs)
	if n < 0 {
		if int(cliteos.Errno()) == int(csyscall.EINTR) && waitMs < 0 {
			goto retry
		}
		return nil
	}
	if n == 0 {
		return nil
	}

	var head, tail *G
	for i := 0; i < int(n); i++ {
		ev := &o.events[i]
		if ev.data == 0 {
			var drain uint64
			_ = cliteos.Read(o.wakefd, unsafe.Pointer(&drain), 8)
			atomicStoreU32(&o.wakePending, 0)
			continue
		}
		pd := (*PollDesc)(unsafe.Pointer(uintptr(ev.data)))
		wakeR := ev.events&(epIn|epRdHup|epHup|epErr) != 0
		wakeW := ev.events&(epOut|epHup|epErr) != 0
		if wakeR || wakeW {
			head, tail = np.ready(pd, wakeR, wakeW, head, tail)
		}
	}
	return head
}
