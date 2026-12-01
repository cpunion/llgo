package corov2

import "unsafe"

// Error codes matching Go's internal/poll/fd_poll_runtime.go.
const (
	PollNoError        = 0
	PollErrClosing     = 1
	PollErrTimeout     = 2
	PollErrNotPollable = 3
)

// Lock-free PollDesc waiter slot states (matching Go's runtime/netpoll.go).
const (
	pdNil   uintptr = 0
	pdReady uintptr = 1
	pdWait  uintptr = 2
)

// PollDesc tracks edge-triggered readiness, parked waiters, and inline
// read/write deadline timers for one OS file descriptor. PollDesc values are
// pooled indefinitely in Netpoller.cache so concurrent kernel events can never
// dereference freed memory.
type PollDesc struct {
	fd         int32
	closing    uint32 // atomic: 1 once closing/unblocked
	writeArmed uint32 // atomic: 1 once EVFILT_WRITE has been lazily armed on Darwin

	rg uintptr // atomic: pdNil, pdReady, pdWait, or *G
	wg uintptr // atomic: pdNil, pdReady, pdWait, or *G

	mu    spinLock
	rseq  uintptr
	wseq  uintptr
	rd    int64 // 0 = no deadline, >0 = monotonic ns deadline, <0 = expired
	wd    int64
	rt    Timer
	wt    Timer
	sched *Scheduler
	np    *Netpoller
	next  *PollDesc // freelist link
}

// Netpoller integrates OS edge-triggered I/O multiplexing (kqueue/epoll) with
// the corov2 Scheduler.
type Netpoller struct {
	sched *Scheduler
	os    osNetpoll

	initMu syncOnceState
	inited uint32 // atomic: 0=uninit, 1=initing, 2=ready, 3=unavailable

	openCount int64 // atomic count of currently open PollDescs
	waiters   int64 // atomic count of goroutines currently parked in WaitStart

	cacheMu spinLock
	free    *PollDesc
	all     []*PollDesc // keeps every PollDesc pinned for conservative GC
}

type syncOnceState struct {
	mu spinLock
}

// NewNetpoller constructs a Netpoller bound to sched.
func NewNetpoller(sched *Scheduler) *Netpoller {
	return &Netpoller{sched: sched}
}

func (np *Netpoller) ensureInit() bool {
	st := atomicLoadU32(&np.inited)
	if st == 2 {
		return true
	}
	if st == 3 {
		return false
	}
	np.initMu.mu.lock()
	st = atomicLoadU32(&np.inited)
	if st == 2 {
		np.initMu.mu.unlock()
		return true
	}
	if st == 3 {
		np.initMu.mu.unlock()
		return false
	}
	if np.os.init() == 0 {
		atomicStoreU32(&np.inited, 2)
		np.initMu.mu.unlock()
		return true
	}
	atomicStoreU32(&np.inited, 3)
	np.initMu.mu.unlock()
	return false
}

// HasWaiters reports whether any goroutine is currently blocked waiting for I/O
// readiness. The scheduler uses this to skip kevent/epoll_wait syscalls on pure
// compute/channel workloads.
func (np *Netpoller) HasWaiters() bool {
	return atomicLoadU32(&np.inited) == 2 && atomicLoadI64(&np.waiters) > 0
}

// HasMultiWaiters reports whether more than one goroutine is currently blocked
// waiting for I/O readiness.
func (np *Netpoller) HasMultiWaiters() bool {
	return atomicLoadU32(&np.inited) == 2 && atomicLoadI64(&np.waiters) > 1
}

// IsPollServerDescriptor reports whether fd is the internal kqueue/epoll/wake fd.
func (np *Netpoller) IsPollServerDescriptor(fd uintptr) bool {
	if atomicLoadU32(&np.inited) != 2 {
		return false
	}
	return np.os.isInternalFD(fd)
}

func (np *Netpoller) allocDesc(fd int32) *PollDesc {
	np.cacheMu.lock()
	pd := np.free
	if pd != nil {
		np.free = pd.next
		pd.next = nil
	} else {
		pd = &PollDesc{}
		np.all = append(np.all, pd)
	}
	np.cacheMu.unlock()

	pd.mu.lock()
	pd.fd = fd
	atomicStoreU32(&pd.closing, 0)
	atomicStoreU32(&pd.writeArmed, 0)
	atomicStoreUptr(&pd.rg, pdNil)
	atomicStoreUptr(&pd.wg, pdNil)
	pd.rseq++
	pd.wseq++
	pd.rd = 0
	pd.wd = 0
	pd.sched = np.sched
	pd.np = np
	pd.mu.unlock()
	return pd
}

func (np *Netpoller) freeDesc(pd *PollDesc) {
	np.cacheMu.lock()
	pd.next = np.free
	np.free = pd
	np.cacheMu.unlock()
}

// Open registers fd with the OS poller and returns its PollDesc handle.
func (np *Netpoller) Open(fd uintptr) (*PollDesc, int) {
	if !np.ensureInit() {
		return nil, PollErrNotPollable
	}
	pd := np.allocDesc(int32(fd))
	if errno := np.os.open(fd, pd); errno != 0 {
		np.freeDesc(pd)
		return nil, errno
	}
	atomicAddI64(&np.openCount, 1)
	return pd, 0
}

// Close deregisters pd from the OS poller, cancels any timers, and returns pd
// to the reuse pool.
func (np *Netpoller) Close(pd *PollDesc) {
	if pd == nil {
		return
	}
	atomicStoreU32(&pd.closing, 1)
	pd.mu.lock()
	pd.rseq++
	pd.wseq++
	np.sched.StopTimer(&pd.rt)
	np.sched.StopTimer(&pd.wt)
	fd := pd.fd
	writeArmed := atomicLoadU32(&pd.writeArmed) != 0
	pd.mu.unlock()

	if atomicLoadU32(&np.inited) == 2 {
		np.os.close(uintptr(fd), writeArmed)
	}
	np.unblockWaiters(pd)
	atomicAddI64(&np.openCount, -1)
	np.freeDesc(pd)
}

// Unblock marks pd as closing and wakes all goroutines parked on pd.
func (np *Netpoller) Unblock(pd *PollDesc) {
	if pd == nil {
		return
	}
	atomicStoreU32(&pd.closing, 1)
	pd.mu.lock()
	pd.rseq++
	pd.wseq++
	np.sched.StopTimer(&pd.rt)
	np.sched.StopTimer(&pd.wt)
	pd.mu.unlock()
	np.unblockWaiters(pd)
}

func (np *Netpoller) unblockWaiters(pd *PollDesc) {
	rg := np.unblockWaiter(&pd.rg)
	wg := np.unblockWaiter(&pd.wg)
	if rg != nil {
		np.sched.Ready(rg, nil)
	}
	if wg != nil {
		np.sched.Ready(wg, nil)
	}
}

func (np *Netpoller) checkErr(pd *PollDesc, mode int) int {
	if atomicLoadU32(&pd.closing) != 0 {
		return PollErrClosing
	}
	if mode == 'r' && atomicLoadI64(&pd.rd) < 0 {
		return PollErrTimeout
	}
	if mode == 'w' && atomicLoadI64(&pd.wd) < 0 {
		return PollErrTimeout
	}
	return PollNoError
}

// Reset checks for close/timeout errors and clears any stale edge-triggered
// readiness latch prior to attempting a non-blocking syscall.
func (np *Netpoller) Reset(pd *PollDesc, mode int) int {
	if pd == nil {
		return PollErrNotPollable
	}
	if err := np.checkErr(pd, mode); err != PollNoError {
		return err
	}
	if mode == 'r' {
		atomicStoreUptr(&pd.rg, pdNil)
	} else if mode == 'w' {
		atomicStoreUptr(&pd.wg, pdNil)
	}
	return PollNoError
}

// WaitStart attempts to consume a latched readiness notification or parks g on
// pd for mode ('r' or 'w'). If needPark is true, g has been armed for park and
// the caller MUST immediately suspend its coroutine, then call WaitErr after
// resuming.
func (np *Netpoller) WaitStart(pd *PollDesc, mode int, g *G) (err int, needPark bool) {
	if pd == nil {
		return PollErrNotPollable, false
	}
	if e := np.checkErr(pd, mode); e != PollNoError {
		return e, false
	}
	gpp := &pd.rg
	if mode == 'w' {
		gpp = &pd.wg
		if atomicLoadU32(&pd.writeArmed) == 0 {
			pd.mu.lock()
			if atomicLoadU32(&pd.closing) != 0 {
				pd.mu.unlock()
				return PollErrClosing, false
			}
			if atomicLoadU32(&pd.writeArmed) == 0 {
				np.os.armWrite(uintptr(pd.fd), pd)
				atomicStoreU32(&pd.writeArmed, 1)
			}
			pd.mu.unlock()
		}
	}

	// Fast path: consume already-arrived readiness notification or reserve pdWait.
	for {
		old := atomicLoadUptr(gpp)
		if old == pdReady {
			if atomicCasUptr(gpp, pdReady, pdNil) {
				return np.checkErr(pd, mode), false
			}
			continue
		}
		if old == pdNil {
			if atomicCasUptr(gpp, pdNil, pdWait) {
				break
			}
			continue
		}
		// Unexpected concurrent waiter on same fd+mode: re-check.
		return PollNoError, false
	}

	// Re-check closing/deadline after publishing pdWait.
	if e := np.checkErr(pd, mode); e != PollNoError {
		atomicCasUptr(gpp, pdWait, pdNil)
		return e, false
	}

	prevWaiters := atomicAddI64(&np.waiters, 1) - 1
	g.ArmPark()
	if atomicCasUptr(gpp, pdWait, uintptr(unsafe.Pointer(g))) {
		if prevWaiters == 0 && np.sched != nil {
			np.sched.WakeForNetpoll()
		}
		return PollNoError, true
	}
	// Readiness, close, or deadline raced and transitioned pdWait -> pdReady/pdNil.
	atomicAddI64(&np.waiters, -1)
	atomicCasUptr(gpp, pdReady, pdNil)
	return np.checkErr(pd, mode), false
}

// WaitErr returns the post-resume status of a WaitStart park.
func (np *Netpoller) WaitErr(pd *PollDesc, mode int) int {
	if pd == nil {
		return PollErrNotPollable
	}
	return np.checkErr(pd, mode)
}

// WaitCanceled drains a canceled read/write wait.
func (np *Netpoller) WaitCanceled(pd *PollDesc, mode int, g *G) bool {
	if pd == nil {
		return true
	}
	gpp := &pd.rg
	if mode == 'w' {
		gpp = &pd.wg
	}
	for {
		old := atomicLoadUptr(gpp)
		if old == pdReady {
			if atomicCasUptr(gpp, pdReady, pdNil) {
				return true
			}
			continue
		}
		if old == pdNil {
			if atomicCasUptr(gpp, pdNil, pdWait) {
				break
			}
			continue
		}
		return true
	}
	atomicAddI64(&np.waiters, 1)
	g.ArmPark()
	if atomicCasUptr(gpp, pdWait, uintptr(unsafe.Pointer(g))) {
		return false
	}
	atomicAddI64(&np.waiters, -1)
	atomicCasUptr(gpp, pdReady, pdNil)
	return true
}

func netpollReadDeadlineCB(arg unsafe.Pointer, seq uintptr, _ int64) {
	pd := (*PollDesc)(arg)
	if pd != nil && pd.np != nil {
		pd.np.deadlineFired(pd, seq, true)
	}
}

func netpollWriteDeadlineCB(arg unsafe.Pointer, seq uintptr, _ int64) {
	pd := (*PollDesc)(arg)
	if pd != nil && pd.np != nil {
		pd.np.deadlineFired(pd, seq, false)
	}
}

// SetDeadline sets or clears relative read/write deadlines (in ns) on pd.
// d == 0 clears the deadline; d < 0 marks immediately expired; d > 0 schedules
// a deadline d ns in the future.
func (np *Netpoller) SetDeadline(pd *PollDesc, d int64, mode int) {
	if pd == nil {
		return
	}
	var abs int64
	if d > 0 {
		abs = np.sched.NowNs() + d
		if abs <= 0 {
			abs = 1<<63 - 1
		}
	} else if d < 0 {
		abs = -1
	}

	var rg, wg *G
	pd.mu.lock()
	if atomicLoadU32(&pd.closing) != 0 {
		pd.mu.unlock()
		return
	}
	if mode == 'r' || mode == 'r'+'w' {
		rg = np.setDeadlineLocked(pd, 'r', abs)
	}
	if mode == 'w' || mode == 'r'+'w' {
		wg = np.setDeadlineLocked(pd, 'w', abs)
	}
	pd.mu.unlock()

	if rg != nil {
		np.sched.Ready(rg, nil)
	}
	if wg != nil {
		np.sched.Ready(wg, nil)
	}
}

func (np *Netpoller) setDeadlineLocked(pd *PollDesc, mode int, abs int64) *G {
	d, seq, timer, waiter, callback := &pd.rd, &pd.rseq, &pd.rt, &pd.rg, netpollReadDeadlineCB
	if mode == 'w' {
		d, seq, timer, waiter, callback = &pd.wd, &pd.wseq, &pd.wt, &pd.wg, netpollWriteDeadlineCB
	}
	old := atomicLoadI64(d)
	atomicStoreI64(d, abs)
	// An existing timer at or before the new deadline can check the latest
	// timestamp when it fires. Extending busy sockets in this way avoids
	// moving their entries in the timer heap on each operation.
	if old > 0 && abs >= old {
		return nil
	}
	(*seq)++
	if abs > 0 {
		np.sched.ScheduleInlineTimerArg(timer, abs, 0, callback, unsafe.Pointer(pd), *seq)
	} else {
		np.sched.StopTimer(timer)
		if abs < 0 {
			return np.unblockWaiter(waiter)
		}
	}
	return nil
}

func (np *Netpoller) deadlineFired(pd *PollDesc, seq uintptr, isRead bool) {
	pd.mu.lock()
	d, currentSeq, timer, waiter, callback := &pd.rd, pd.rseq, &pd.rt, &pd.rg, netpollReadDeadlineCB
	if !isRead {
		d, currentSeq, timer, waiter, callback = &pd.wd, pd.wseq, &pd.wt, &pd.wg, netpollWriteDeadlineCB
	}
	deadline := atomicLoadI64(d)
	var woken *G
	if currentSeq == seq && deadline > 0 {
		if np.sched.NowNs() < deadline {
			np.sched.ScheduleInlineTimerArg(timer, deadline, 0, callback, unsafe.Pointer(pd), seq)
		} else {
			atomicStoreI64(d, -1)
			woken = np.unblockWaiter(waiter)
		}
	}
	pd.mu.unlock()
	if woken != nil {
		np.sched.Ready(woken, nil)
	}
}

func unblockPollSlot(gpp *uintptr, ioready bool) *G {
	for {
		old := atomicLoadUptr(gpp)
		if old == pdReady {
			return nil
		}
		if old == pdNil && !ioready {
			// Closing/timeout does not need to latch pdReady (checkErr reports it).
			return nil
		}
		newVal := pdNil
		if ioready && (old == pdNil || old == pdWait) {
			newVal = pdReady
		}
		if atomicCasUptr(gpp, old, newVal) {
			if old == pdWait || old == pdNil {
				return nil
			}
			return (*G)(unsafe.Pointer(old))
		}
	}
}

func (np *Netpoller) unblockWaiter(slot *uintptr) *G {
	g := unblockPollSlot(slot, false)
	if g != nil {
		atomicAddI64(&np.waiters, -1)
	}
	return g
}

type netpollReadyBatch struct {
	head, tail *G
	removed    int64
}

func (b *netpollReadyBatch) add(g *G) {
	if g == nil {
		return
	}
	b.removed++
	// A G still unwinding observes parkWoken at commitPark and reschedules
	// itself. The batch owns only the Gs that have finished parking.
	if atomicSwapU32(&g.parkState, parkWoken) != parked {
		return
	}
	g.next = nil
	if b.tail == nil {
		b.head = g
	} else {
		b.tail.next = g
	}
	b.tail = g
}

func (b *netpollReadyBatch) ready(pd *PollDesc, wakeR, wakeW bool) {
	if wakeR {
		b.add(unblockPollSlot(&pd.rg, true))
	}
	if wakeW {
		b.add(unblockPollSlot(&pd.wg, true))
	}
}

func (b *netpollReadyBatch) finish(np *Netpoller) *G {
	// Until Poll returns, the sole poller owns the removed waiters. An
	// overlapping WaitStart can rely on it to check again for I/O.
	if b.removed != 0 {
		atomicAddI64(&np.waiters, -b.removed)
	}
	return b.head
}

// Poll polls OS I/O events. delayNs == 0 is non-blocking; > 0 waits up to
// delayNs; < 0 waits until an I/O event or Wake arrives.
func (np *Netpoller) Poll(delayNs int64) *G {
	if atomicLoadU32(&np.inited) != 2 {
		return nil
	}
	if delayNs == 0 && atomicLoadI64(&np.waiters) == 0 {
		return nil
	}
	return np.os.poll(np, delayNs)
}

// Wake interrupts a blocking Poll call.
func (np *Netpoller) Wake() {
	if atomicLoadU32(&np.inited) != 2 {
		return
	}
	np.os.wake()
}
