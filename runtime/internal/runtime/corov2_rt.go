//go:build llgo && llgo_coro_v2

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/corov2"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
	"github.com/xgo-dev/llgo/runtime/internal/thread"
)

const platformCoroV2LLGoFiles = "; _wrap/corov2_unwind.c"

//llgointernal:tls
var currentCoroG uintptr

var coroSched *corov2.Scheduler
var coroNetpoller *corov2.Netpoller
var coroAddrSema corov2.AddrSemaTable
var coroNotify corov2.NotifyTable
var coroSysmonStop uint32

// CoroV2TimerHandle bridges stdlib time.NewTimer/Ticker/AfterFunc callbacks
// from the Plain corov2 timer heap into an Async dispatcher goroutine without
// ever invoking an Async Go closure from Plain runtime code.
type CoroV2TimerHandle struct {
	timer    corov2.Timer
	next     *CoroV2TimerHandle
	Payload  unsafe.Pointer
	Delay    int64
	queued   bool
	periodic bool
}

var (
	coroTimerMu        uint32 // spinlock protecting fired timer list
	coroTimerHead      *CoroV2TimerHandle
	coroTimerTail      *CoroV2TimerHandle
	coroTimerWaitG     *corov2.G
	coroTimerSpinState uint32
)

func coroTimerLock() {
	for {
		if _, ok := atomic.CompareAndExchange(&coroTimerMu, 0, 1); ok {
			return
		}
	}
}

func coroTimerUnlock() {
	atomic.Store(&coroTimerMu, 0)
}

func coroV2PushFiredTimer(h *CoroV2TimerHandle, delay int64) {
	coroTimerLock()
	h.Delay = delay
	var wake *corov2.G
	if !h.queued {
		h.queued = true
		h.next = nil
		if coroTimerTail == nil {
			coroTimerHead = h
		} else {
			coroTimerTail.next = h
		}
		coroTimerTail = h
		if coroTimerWaitG != nil {
			wake = coroTimerWaitG
			coroTimerWaitG = nil
		}
	}
	coroTimerUnlock()
	if wake != nil && coroSched != nil {
		coroSched.Ready(wake, nil)
	}
}

func CoroV2TimerSchedule(h *CoroV2TimerHandle, deadlineNs, periodNs int64) bool {
	if coroSched == nil || h == nil {
		return false
	}
	h.periodic = periodNs > 0
	hh := h
	return coroSched.ScheduleInlineTimer(&h.timer, deadlineNs, periodNs, func() {
		now := coroSched.NowNs()
		delay := now - deadlineNs
		if delay < 0 {
			delay = 0
		}
		coroV2PushFiredTimer(hh, delay)
	})
}

func CoroV2TimerStop(h *CoroV2TimerHandle) bool {
	if coroSched == nil || h == nil {
		return false
	}
	return coroSched.StopTimer(&h.timer)
}

func CoroV2TimerPopFiredOrPark() (*CoroV2TimerHandle, bool) {
	coroTimerLock()
	if h := coroTimerHead; h != nil {
		coroTimerHead = h.next
		if coroTimerHead == nil {
			coroTimerTail = nil
		}
		h.next = nil
		h.queued = false
		coroTimerUnlock()
		return h, true
	}
	g := coroV2CurrentG()
	if g != nil {
		g.ArmPark()
		coroTimerWaitG = g
	}
	coroTimerUnlock()
	return nil, false
}

func CoroV2MaxProcs() int {
	if coroSched == nil {
		return 1
	}
	return coroSched.MaxProcs()
}

func CoroV2NowNs() int64 {
	if coroSched == nil {
		return 0
	}
	return coroSched.NowNs()
}

func CoroV2SleepStart(ns int64, t *corov2.Timer) bool {
	if coroSched == nil {
		return true
	}
	return coroSched.StartSleep(coroV2CurrentG(), ns, t)
}

func CoroV2AddrSemaAcquireStart(addr *uint32, w *corov2.AddrSemaWaiter, lifo bool) bool {
	return coroAddrSema.AcquireStart(addr, coroV2CurrentG(), w, lifo)
}

func CoroV2AddrSemaRelease(addr *uint32) {
	coroAddrSema.Release(addr, coroV2CurrentG())
}

func CoroV2NotifyWaitStart(key uintptr, notifyPtr *uint32, ticket uint32, w *corov2.NotifyWaiter) bool {
	return coroNotify.WaitStart(key, notifyPtr, ticket, coroV2CurrentG(), w)
}

func CoroV2NotifyOne(key uintptr, waitPtr, notifyPtr *uint32) {
	coroNotify.NotifyOne(key, waitPtr, notifyPtr, coroV2CurrentG())
}

func CoroV2NotifyAll(key uintptr, waitPtr, notifyPtr *uint32) {
	coroNotify.NotifyAll(key, waitPtr, notifyPtr, coroV2CurrentG())
}

func CoroV2PollOpen(fd uintptr) (uintptr, int) {
	if coroNetpoller == nil {
		return 0, corov2.PollErrNotPollable
	}
	pd, errno := coroNetpoller.Open(fd)
	if errno != 0 {
		return 0, errno
	}
	return uintptr(unsafe.Pointer(pd)), 0
}

func CoroV2PollClose(ctx uintptr) {
	if coroNetpoller == nil || ctx == 0 {
		return
	}
	coroNetpoller.Close((*corov2.PollDesc)(unsafe.Pointer(ctx)))
}

func CoroV2PollUnblock(ctx uintptr) {
	if coroNetpoller == nil || ctx == 0 {
		return
	}
	coroNetpoller.Unblock((*corov2.PollDesc)(unsafe.Pointer(ctx)))
}

func CoroV2PollReset(ctx uintptr, mode int) int {
	if coroNetpoller == nil || ctx == 0 {
		return corov2.PollErrNotPollable
	}
	return coroNetpoller.Reset((*corov2.PollDesc)(unsafe.Pointer(ctx)), mode)
}

func CoroV2PollWaitStart(ctx uintptr, mode int) (int, bool) {
	if coroNetpoller == nil || ctx == 0 {
		return corov2.PollErrNotPollable, false
	}
	return coroNetpoller.WaitStart((*corov2.PollDesc)(unsafe.Pointer(ctx)), mode, coroV2CurrentG())
}

func CoroV2PollWaitErr(ctx uintptr, mode int) int {
	if coroNetpoller == nil || ctx == 0 {
		return corov2.PollErrNotPollable
	}
	return coroNetpoller.WaitErr((*corov2.PollDesc)(unsafe.Pointer(ctx)), mode)
}

func CoroV2PollWaitCanceledStart(ctx uintptr, mode int) bool {
	if coroNetpoller == nil || ctx == 0 {
		return true
	}
	return coroNetpoller.WaitCanceled((*corov2.PollDesc)(unsafe.Pointer(ctx)), mode, coroV2CurrentG())
}

func CoroV2PollSetDeadline(ctx uintptr, d int64, mode int) {
	if coroNetpoller == nil || ctx == 0 {
		return
	}
	coroNetpoller.SetDeadline((*corov2.PollDesc)(unsafe.Pointer(ctx)), d, mode)
}

func CoroV2IsPollServerDescriptor(fd uintptr) bool {
	if coroNetpoller == nil {
		return false
	}
	return coroNetpoller.IsPollServerDescriptor(fd)
}

//llgo:type C
type coroV2EntryFunc func(g unsafe.Pointer, res unsafe.Pointer, arg unsafe.Pointer) unsafe.Pointer

//llgo:type C
type coroV2MainFunc func(g unsafe.Pointer, res unsafe.Pointer) unsafe.Pointer

//go:linkname llgoCoroResume __llgo_coro_resume
func llgoCoroResume(hdl unsafe.Pointer)

//go:linkname llgoCoroDestroy __llgo_coro_destroy
func llgoCoroDestroy(hdl unsafe.Pointer)

//go:linkname llgoCoroForcedUnwind C.llgo_coro_forced_unwind
func llgoCoroForcedUnwind()

//go:linkname c_sysconf C.sysconf
func c_sysconf(name c.Int) c.Long

//go:linkname c_getenv C.getenv
func c_getenv(name *c.Char) *c.Char

//go:linkname c_atoi C.atoi
func c_atoi(s *c.Char) c.Int

//go:linkname c_usleep C.usleep
func c_usleep(usec c.Uint) c.Int

func coroV2Active() bool {
	return coroSched != nil
}

func coroV2CurrentG() *corov2.G {
	return (*corov2.G)(unsafe.Pointer(currentCoroG))
}

func coroV2NumGoroutine() int {
	if coroSched == nil {
		return 1
	}
	return int(coroSched.LiveGoroutines())
}

func coroV2Gosched() {}

func coroV2PlainPanic(v any) {
	if v == nil {
		v = &PanicNilError{}
	}
	gp := coroV2CurrentG()
	if gp == nil {
		TracePanic(v)
		c.Exit(2)
	}
	gp.BeginPanic(v)
	llgoCoroForcedUnwind()
	// Should not return unless no Async frame was on the stack.
	coroV2UnhandledPanic(gp)
}

func coroV2PlainGoexit() {
	gp := coroV2CurrentG()
	if gp == nil {
		return
	}
	gp.BeginGoexit()
	llgoCoroForcedUnwind()
}

func coroV2UnhandledPanic(gp *corov2.G) {
	TracePanic(gp.GetPanicVal())
	trace := gp.GetPanicTrace()
	for i := 0; i < len(trace); i++ {
		tf := trace[i]
		if tf.Desc != nil {
			print(tf.Desc.Name)
			print("()\n\t")
			print(tf.Desc.File)
			print(":")
			print(tf.Line)
			print("\n")
		}
	}
	c.Exit(2)
}

func coroV2DetectMaxProcs() int {
	if env := c_getenv(c.Str("GOMAXPROCS")); env != nil {
		if n := int(c_atoi(env)); n > 0 {
			return n
		}
	}
	// _SC_NPROCESSORS_ONLN = 58 on Darwin, 84 on Linux.
	// Use a clean helper or default to 4 if sysconf returns <= 0.
	n := coroV2NumCPU()
	if n < 1 {
		n = 1
	}
	return n
}

func coroV2WorkerThreadStart(arg unsafe.Pointer) unsafe.Pointer {
	fnPtr := (*func())(arg)
	fn := *fnPtr
	fn()
	return nil
}

func coroV2SysmonLoop(arg unsafe.Pointer) unsafe.Pointer {
	sched := (*corov2.Scheduler)(arg)
	var ticks uint32
	for atomic.Load(&coroSysmonStop) == 0 {
		c_usleep(2_000) // 2ms sysmon tick
		if atomic.Load(&coroSysmonStop) != 0 {
			break
		}
		ticks++
		if sched.LiveGoroutines() > 1 {
			sched.WakeIfRunnext()
			if ticks%5 == 0 { // 10ms cooperative preemption quantum
				sched.PreemptAll()
			}
		}
	}
	return nil
}

// RunCoroV2Main boots the Route B coroutine scheduler and executes mainEntry
// (the compiler-generated __llgo_coro_main$async coroutine) as goroutine 1.
func RunCoroV2Main(mainEntry unsafe.Pointer) {
	maxProcs := coroV2DetectMaxProcs()
	atomic.Store(&coroSysmonStop, 0)
	sched := corov2.NewScheduler(maxProcs, corov2.Hooks{
		Resume:  llgoCoroResume,
		Destroy: llgoCoroDestroy,
		StartEntry: func(g *corov2.G, entryPtr, argPtr unsafe.Pointer) unsafe.Pointer {
			entry := *(*coroV2EntryFunc)(unsafe.Pointer(&entryPtr))
			return entry(unsafe.Pointer(g), nil, argPtr)
		},
		AllocSlab: AllocU,
		StartThread: func(fn func()) {
			box := (*func())(AllocRoot(unsafe.Sizeof(fn)))
			*box = fn
			// Give each of the GOMAXPROCS worker Ms an 8 MiB virtual stack
			// matching the main thread (demand-paged: zero RSS until touched).
			thread.CreateDetached(8<<20, thread.RoutineFunc(coroV2WorkerThreadStart), c.Pointer(unsafe.Pointer(box)))
		},
		UnhandledPanic: coroV2UnhandledPanic,
		OnBindG: func(g *corov2.G) {
			currentCoroG = uintptr(unsafe.Pointer(g))
		},
	})
	coroSched = sched
	coroNetpoller = corov2.NewNetpoller(sched)
	sched.SetNetpollHooks(coroNetpoller.Poll, coroNetpoller.Wake, coroNetpoller.HasWaiters)
	thread.CreateDetached(0, thread.RoutineFunc(coroV2SysmonLoop), c.Pointer(unsafe.Pointer(sched)))

	entry := *(*coroV2MainFunc)(unsafe.Pointer(&mainEntry))
	sched.RunMain(func(g *corov2.G) unsafe.Pointer {
		return entry(unsafe.Pointer(g), nil)
	})
	atomic.Store(&coroSysmonStop, 1)
}

// -----------------------------------------------------------------------------
// Compiler-called runtime hooks (18 total — vs 124 in v1!)

//go:linkname coroV2CurrentGHook __llgo_coro_current_g
func coroV2CurrentGHook() unsafe.Pointer {
	return unsafe.Pointer(currentCoroG)
}

//go:linkname coroV2AllocHook __llgo_coro_alloc
func coroV2AllocHook(gp unsafe.Pointer, size, align uintptr) unsafe.Pointer {
	g := (*corov2.G)(gp)
	return g.Arena.Alloc(size, align, AllocU)
}

//go:linkname coroV2FreeHook __llgo_coro_free
func coroV2FreeHook(gp, ptr unsafe.Pointer) {
	g := (*corov2.G)(gp)
	g.Arena.Free(ptr, nil)
}

//go:linkname coroV2PushFrameHook __llgo_coro_push_frame
func coroV2PushFrameHook(gp, framePtr, hdl, desc unsafe.Pointer, line uint32) {
	g := (*corov2.G)(gp)
	f := (*corov2.Frame)(framePtr)
	f.Handle = hdl
	f.Parent = nil
	f.Desc = (*corov2.FrameDesc)(desc)
	f.Line = line
	g.PushSuspendFrame(f)
}

//go:linkname coroV2YieldHook __llgo_coro_yield
func coroV2YieldHook(gp unsafe.Pointer) {
	(*corov2.G)(gp).MarkYield()
}

//go:linkname coroV2SpawnHook __llgo_coro_spawn
func coroV2SpawnHook(parentPtr, entryPtr, argPtr unsafe.Pointer) {
	parent := (*corov2.G)(parentPtr)
	if parent == nil {
		parent = coroV2CurrentG()
	}
	coroSched.SpawnEntry(parent, entryPtr, argPtr)
}

//go:linkname coroV2PanicHook __llgo_coro_panic
func coroV2PanicHook(gp unsafe.Pointer, v any) {
	if v == nil {
		v = &PanicNilError{}
	}
	(*corov2.G)(gp).BeginPanic(v)
}

//go:linkname coroV2PanicStrHook __llgo_coro_panic_str
func coroV2PanicStrHook(gp unsafe.Pointer, msg string) {
	(*corov2.G)(gp).BeginPanic(errorString(msg))
}

//go:linkname coroV2GoexitHook __llgo_coro_goexit
func coroV2GoexitHook(gp unsafe.Pointer) {
	(*corov2.G)(gp).BeginGoexit()
}

//go:linkname coroV2ArmRecoverHook __llgo_coro_arm_recover
func coroV2ArmRecoverHook(gp unsafe.Pointer) uintptr {
	return (*corov2.G)(gp).ArmRecover()
}

//go:linkname coroV2BindRecoverHook __llgo_coro_bind_recover
func coroV2BindRecoverHook(gp unsafe.Pointer) uintptr {
	return (*corov2.G)(gp).BindRecover()
}

//go:linkname coroV2DisarmRecoverHook __llgo_coro_disarm_recover
func coroV2DisarmRecoverHook(gp unsafe.Pointer, saved uintptr) {
	(*corov2.G)(gp).DisarmRecover(saved)
}

//go:linkname coroV2RecoverHook __llgo_coro_recover
func coroV2RecoverHook(gp unsafe.Pointer, token uintptr) any {
	val, _ := (*corov2.G)(gp).TryRecover(token)
	return val
}

//go:linkname coroV2PushTraceHook __llgo_coro_push_trace
func coroV2PushTraceHook(gp, desc unsafe.Pointer, line uint32) {
	g := (*corov2.G)(gp)
	if g.Panicking != 0 && g.Goexiting == 0 {
		g.PushTrace((*corov2.FrameDesc)(desc), line)
	}
}

//go:linkname coroV2ChanSendStartHook __llgo_coro_chan_send_start
func coroV2ChanSendStartHook(gp, chPtr, valPtr, waiterPtr unsafe.Pointer) int32 {
	g := (*corov2.G)(gp)
	ch := (*corov2.Chan)(chPtr)
	w := (*corov2.Waiter)(waiterPtr)
	done, closed := ch.SendStart(g, valPtr, w)
	if closed {
		return 2
	}
	if done {
		return 1
	}
	return 0
}

//go:linkname coroV2ChanSendAfterHook __llgo_coro_chan_send_after
func coroV2ChanSendAfterHook(waiterPtr unsafe.Pointer) int32 {
	w := (*corov2.Waiter)(waiterPtr)
	if w.Status.PanicOnWake() {
		return 1
	}
	return 0
}

//go:linkname coroV2ChanRecvStartHook __llgo_coro_chan_recv_start
func coroV2ChanRecvStartHook(gp, chPtr, dstPtr, waiterPtr unsafe.Pointer) int32 {
	g := (*corov2.G)(gp)
	ch := (*corov2.Chan)(chPtr)
	w := (*corov2.Waiter)(waiterPtr)
	recvOK, done := ch.RecvStart(g, dstPtr, w)
	if !done {
		return 0
	}
	if recvOK {
		return 1
	}
	return 2
}

//go:linkname coroV2ChanRecvAfterHook __llgo_coro_chan_recv_after
func coroV2ChanRecvAfterHook(waiterPtr unsafe.Pointer) bool {
	w := (*corov2.Waiter)(waiterPtr)
	return w.Status.RecvOK()
}

//go:linkname coroV2SelectTryHook __llgo_coro_select_try
func coroV2SelectTryHook(gp, opsPtr unsafe.Pointer, n int, chosenOut *int, recvOKOut *bool) int32 {
	g := (*corov2.G)(gp)
	ops := unsafe.Slice((*corov2.SelectOp)(opsPtr), n)
	chosen, recvOK, ok, sendClosed := corov2.SelectTry(g, ops)
	if sendClosed {
		return 2
	}
	if !ok {
		*chosenOut = -1
		*recvOKOut = false
		return 0
	}
	*chosenOut = chosen
	*recvOKOut = recvOK
	return 1
}

//go:linkname coroV2SelectStartHook __llgo_coro_select_start
func coroV2SelectStartHook(gp, opsPtr unsafe.Pointer, n int, statePtr, waitersPtr unsafe.Pointer, chosenOut *int, recvOKOut *bool) int32 {
	g := (*corov2.G)(gp)
	ops := unsafe.Slice((*corov2.SelectOp)(opsPtr), n)
	waiters := unsafe.Slice((*corov2.Waiter)(waitersPtr), n)
	state := (*corov2.SelectState)(statePtr)
	chosen, recvOK, done, sendClosed := corov2.SelectStart(g, ops, state, waiters)
	if sendClosed {
		return 2
	}
	if !done {
		return 0
	}
	*chosenOut = chosen
	*recvOKOut = recvOK
	return 1
}

//go:linkname coroV2SelectAfterHook __llgo_coro_select_after
func coroV2SelectAfterHook(statePtr, waitersPtr unsafe.Pointer, n int, chosenOut *int, recvOKOut *bool) int32 {
	waiters := unsafe.Slice((*corov2.Waiter)(waitersPtr), n)
	corov2.SelectCleanup(waiters)
	state := (*corov2.SelectState)(statePtr)
	*chosenOut = state.Chosen
	*recvOKOut = state.Status.RecvOK()
	if state.Status.PanicOnWake() {
		return 1
	}
	return 0
}

//go:linkname coroV2SleepStartHook __llgo_coro_sleep_start
func coroV2SleepStartHook(gp unsafe.Pointer, durNs int64, timerPtr unsafe.Pointer) bool {
	return coroSched.StartSleep((*corov2.G)(gp), durNs, (*corov2.Timer)(timerPtr))
}

//go:linkname coroV2SemaAcquireStartHook __llgo_coro_sema_acquire_start
func coroV2SemaAcquireStartHook(gp, semPtr, waiterPtr unsafe.Pointer, lifo bool) bool {
	return (*corov2.Sema)(semPtr).AcquireStart((*corov2.G)(gp), (*corov2.SemaWaiter)(waiterPtr), lifo)
}

//go:linkname coroV2SemaReleaseHook __llgo_coro_sema_release
func coroV2SemaReleaseHook(gp, semPtr unsafe.Pointer) {
	g := (*corov2.G)(gp)
	if g == nil {
		g = coroV2CurrentG()
	}
	(*corov2.Sema)(semPtr).Release(g)
}
