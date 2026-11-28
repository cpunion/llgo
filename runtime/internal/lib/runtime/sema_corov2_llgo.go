//go:build (darwin || linux) && llgo_coro_v2

package runtime

import (
	"unsafe"

	latomic "sync/atomic"

	"github.com/xgo-dev/llgo/runtime/internal/corov2"
	internalruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

// coroV2Suspend is lowered directly by the Route B compiler into a coroutine
// suspend point (g.PushSuspendFrame + llvm.coro.suspend). Callers must have
// already armed park on the current G before calling coroV2Suspend.
func coroV2Suspend() {}

func semaAcquire(addr *uint32, lifo bool) {
	var w corov2.AddrSemaWaiter
	for {
		if internalruntime.CoroV2AddrSemaAcquireStart(addr, &w, lifo) {
			return
		}
		coroV2Suspend()
	}
}

func semaRelease(addr *uint32) {
	internalruntime.CoroV2AddrSemaRelease(addr)
}

//go:linkname sync_runtime_Semacquire sync.runtime_Semacquire
func sync_runtime_Semacquire(addr *uint32) {
	semaAcquire(addr, false)
}

//go:linkname poll_runtime_Semacquire internal/poll.runtime_Semacquire
func poll_runtime_Semacquire(addr *uint32) {
	semaAcquire(addr, false)
}

//go:linkname sync_runtime_Semrelease sync.runtime_Semrelease
func sync_runtime_Semrelease(addr *uint32, _ bool, _ int) {
	semaRelease(addr)
}

//go:linkname sync_runtime_SemacquireRWMutexR sync.runtime_SemacquireRWMutexR
func sync_runtime_SemacquireRWMutexR(addr *uint32, lifo bool, _ int) {
	semaAcquire(addr, lifo)
}

//go:linkname sync_runtime_SemacquireRWMutex sync.runtime_SemacquireRWMutex
func sync_runtime_SemacquireRWMutex(addr *uint32, lifo bool, _ int) {
	semaAcquire(addr, lifo)
}

//go:linkname sync_runtime_SemacquireWaitGroup sync.runtime_SemacquireWaitGroup
func sync_runtime_SemacquireWaitGroup(addr *uint32, _ bool) {
	semaAcquire(addr, false)
}

// runtime_SemacquireMutex is used by internal/sync via linkname.
func runtime_SemacquireMutex(addr *uint32, lifo bool, _ int) {
	semaAcquire(addr, lifo)
}

//go:linkname sync_runtime_SemacquireMutex sync.runtime_SemacquireMutex
func sync_runtime_SemacquireMutex(addr *uint32, lifo bool, skipframes int) {
	runtime_SemacquireMutex(addr, lifo, skipframes)
}

// runtime_Semrelease is used by internal/sync via linkname.
func runtime_Semrelease(addr *uint32, _ bool, _ int) {
	semaRelease(addr)
}

//go:linkname poll_runtime_Semrelease internal/poll.runtime_Semrelease
func poll_runtime_Semrelease(addr *uint32) {
	semaRelease(addr)
}

var coroSpinSink uint32

func runtime_canSpin(i int) bool {
	return i < 4 && internalruntime.CoroV2MaxProcs() > 1
}

//llgo:nosuspend
func runtime_doSpin() {
	x := uint32(1)
	for i := 0; i < 30; i++ {
		x = x*1664525 + 1013904223
	}
	if x == 0xdeadbeef {
		coroSpinSink = x
	}
}

func runtime_nanotime() int64 { return runtimeNano() }

//go:linkname sync_runtime_canSpin sync.runtime_canSpin
func sync_runtime_canSpin(i int) bool { return runtime_canSpin(i) }

//go:linkname sync_runtime_doSpin sync.runtime_doSpin
func sync_runtime_doSpin() { runtime_doSpin() }

//go:linkname sync_runtime_nanotime sync.runtime_nanotime
func sync_runtime_nanotime() int64 { return runtime_nanotime() }

//go:linkname internal_sync_runtime_canSpin internal/sync.runtime_canSpin
func internal_sync_runtime_canSpin(i int) bool { return runtime_canSpin(i) }

//go:linkname internal_sync_runtime_doSpin internal/sync.runtime_doSpin
func internal_sync_runtime_doSpin() { runtime_doSpin() }

//go:linkname internal_sync_runtime_nanotime internal/sync.runtime_nanotime
func internal_sync_runtime_nanotime() int64 { return runtime_nanotime() }

//go:linkname internal_sync_runtime_SemacquireMutex internal/sync.runtime_SemacquireMutex
func internal_sync_runtime_SemacquireMutex(addr *uint32, lifo bool, skipframes int) {
	runtime_SemacquireMutex(addr, lifo, skipframes)
}

//go:linkname internal_sync_runtime_Semrelease internal/sync.runtime_Semrelease
func internal_sync_runtime_Semrelease(addr *uint32, handoff bool, skipframes int) {
	runtime_Semrelease(addr, handoff, skipframes)
}

//go:linkname internal_sync_throw internal/sync.throw
func internal_sync_throw(s string) { throw(s) }

//go:linkname internal_sync_fatal internal/sync.fatal
func internal_sync_fatal(s string) { fatal(s) }

// notifyList matches sync.notifyList size/layout.
type notifyList struct {
	wait   uint32
	notify uint32
	lock   uintptr
	head   unsafe.Pointer
	tail   unsafe.Pointer
}

//go:linkname sync_runtime_notifyListAdd sync.runtime_notifyListAdd
func sync_runtime_notifyListAdd(l *notifyList) uint32 {
	return latomic.AddUint32(&l.wait, 1) - 1
}

//go:linkname sync_runtime_notifyListWait sync.runtime_notifyListWait
func sync_runtime_notifyListWait(l *notifyList, t uint32) {
	var w corov2.NotifyWaiter
	key := uintptr(unsafe.Pointer(l))
	if !internalruntime.CoroV2NotifyWaitStart(key, &l.notify, t, &w) {
		coroV2Suspend()
	}
}

//go:linkname sync_runtime_notifyListNotifyAll sync.runtime_notifyListNotifyAll
func sync_runtime_notifyListNotifyAll(l *notifyList) {
	internalruntime.CoroV2NotifyAll(uintptr(unsafe.Pointer(l)), &l.wait, &l.notify)
}

//go:linkname sync_runtime_notifyListNotifyOne sync.runtime_notifyListNotifyOne
func sync_runtime_notifyListNotifyOne(l *notifyList) {
	internalruntime.CoroV2NotifyOne(uintptr(unsafe.Pointer(l)), &l.wait, &l.notify)
}

//go:linkname sync_runtime_notifyListCheck sync.runtime_notifyListCheck
func sync_runtime_notifyListCheck(size uintptr) {
	if size != unsafe.Sizeof(notifyList{}) {
		panic("sync.notifyList size mismatch")
	}
}

//go:linkname reflect_chanSend reflect.coroV2ChanSend
func reflect_chanSend(ch *internalruntime.Chan, v unsafe.Pointer, _ int) bool {
	var w corov2.Waiter
	done, closed := internalruntime.CoroV2ChanSendStart(ch, v, &w)
	if !done {
		coroV2Suspend()
		closed = w.Status.PanicOnWake()
	}
	return !closed
}

//go:linkname reflect_chanRecv reflect.coroV2ChanRecv
func reflect_chanRecv(ch *internalruntime.Chan, dst unsafe.Pointer, _ int) bool {
	var w corov2.Waiter
	recvOK, done := internalruntime.CoroV2ChanRecvStart(ch, dst, &w)
	if !done {
		coroV2Suspend()
		recvOK = w.Status.RecvOK()
	}
	return recvOK
}

//go:linkname reflect_select reflect.coroV2Select
func reflect_select(ops []internalruntime.ChanOp) (int, bool) {
	n := len(ops)
	sops := make([]corov2.SelectOp, n)
	for i := 0; i < n; i++ {
		sops[i] = corov2.SelectOp{
			C:    ops[i].C,
			Val:  ops[i].Val,
			Send: ops[i].Send,
		}
	}
	var state corov2.SelectState
	waiters := make([]corov2.Waiter, n)
	chosen, recvOK, done, sendClosed := internalruntime.CoroV2SelectStart(sops, &state, waiters)
	if !done {
		coroV2Suspend()
		internalruntime.CoroV2SelectCleanup(waiters)
		chosen = state.Chosen
		recvOK = state.Status.RecvOK()
		sendClosed = state.Status.PanicOnWake()
	}
	if sendClosed {
		panic("send on closed channel")
	}
	return chosen, recvOK
}

//go:linkname reflect_coroV2CallAfter reflect.coroV2CallAfter
func reflect_coroV2CallAfter(hdl unsafe.Pointer) {
	if hdl != nil {
		coroV2Suspend()
	}
}
