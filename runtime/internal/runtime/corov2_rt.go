//go:build llgo && llgo_coro_v2

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
	"github.com/xgo-dev/llgo/runtime/internal/corov2"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
	"github.com/xgo-dev/llgo/runtime/internal/thread"
)

const platformCoroV2LLGoFiles = "; _wrap/corov2_unwind.c"

// currentCoroPIDPlus1 stores (pid + 1) while this OS thread owns a CoroV2 P,
// or 0 when unbound. Allows sync.Pool and runtime caches to index per-P slots
// via native TLS without pthread_getspecific.
//
//llgointernal:tls
var currentCoroPIDPlus1 int32

//go:linkname coroV2BindPHook __llgo_coro_bind_p
func coroV2BindPHook(pidPlus1 int32) {
	currentCoroPIDPlus1 = pidPlus1
}

var coroMaxProcsCached int

// CoroV2CurrentPID returns the currently bound CoroV2 processor ID, or -1 if
// the calling thread is not bound to a P.
func CoroV2CurrentPID() int32 {
	return currentCoroPIDPlus1 - 1
}

// CoroV2ConfiguredMaxProcs returns the configured CoroV2 processor count even
// before RunCoroV2Main creates coroSched (e.g. for sync.Pool created in init).
func CoroV2ConfiguredMaxProcs() int {
	if n := coroMaxProcsCached; n > 0 {
		return n
	}
	n := coroV2DetectMaxProcs()
	coroMaxProcsCached = n
	return n
}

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
	Delay    int64
	FiredGen uint32
	Gen      uint32
	Active   uint32
	queued   bool
	Periodic bool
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

func coroV2PushFiredTimer(h *CoroV2TimerHandle, delay int64, gen uint32) {
	coroTimerLock()
	h.Delay = delay
	h.FiredGen = gen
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

func coroV2TimerFiredCB(arg unsafe.Pointer, seq uintptr, delay int64) {
	h := (*CoroV2TimerHandle)(arg)
	if h == nil || coroSched == nil {
		return
	}
	coroV2PushFiredTimer(h, delay, uint32(seq))
}

func CoroV2TimerSchedule(h *CoroV2TimerHandle, deadlineNs, periodNs int64, gen uint32) bool {
	if coroSched == nil || h == nil {
		return false
	}
	h.Periodic = periodNs > 0
	return coroSched.ScheduleInlineTimerArgOn(coroV2CurrentG(), &h.timer, deadlineNs, periodNs, coroV2TimerFiredCB, unsafe.Pointer(h), uintptr(gen))
}

func CoroV2EnterSyscall() {
	if coroSched == nil {
		return
	}
	coroSched.EnterSyscall(coroV2CurrentG())
}

func CoroV2ExitSyscall() {
	if coroSched == nil {
		return
	}
	coroSched.ExitSyscall(coroV2CurrentG())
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

// CoroV2CurrentGPtr returns the current coroutine G pointer for dynamic FFI
// dispatch (e.g. reflect.Value.Call).
func CoroV2CurrentGPtr() unsafe.Pointer {
	return corov2.DirectCurrentGPtr()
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
	return (*corov2.G)(corov2.DirectCurrentGPtr())
}

func coroV2NumGoroutine() int {
	if coroSched == nil {
		return 1
	}
	return int(coroSched.LiveGoroutines())
}

func coroV2Gosched() {}

//llgo:type C
type CoroV2SnapshotFunc func()

//llgo:type C
type CoroV2TracebackFunc func(skip int) bool

var (
	coroV2SnapshotHook  CoroV2SnapshotFunc
	coroV2TracebackHook CoroV2TracebackFunc
)

func CoroV2SetPanicHooks(snapshot CoroV2SnapshotFunc, traceback CoroV2TracebackFunc) {
	coroV2SnapshotHook = snapshot
	coroV2TracebackHook = traceback
}

func coroV2SetPanicOnFault(in bool) bool {
	gp := coroV2CurrentG()
	if gp == nil {
		return false
	}
	out := gp.PanicOnFault != 0
	if in {
		gp.PanicOnFault = 1
	} else {
		gp.PanicOnFault = 0
	}
	return out
}

func coroV2Goid() uint64 {
	if gp := coroV2CurrentG(); gp != nil {
		return gp.ID
	}
	return 0
}

func coroV2PanicActive() bool {
	gp := coroV2CurrentG()
	if gp == nil {
		return false
	}
	return (gp.Panicking != 0 && gp.Goexiting == 0) || gp.HasActiveDeferPanic()
}

func coroV2SavePanicSnapshot() {
	p := panicPCStoreForG()
	if p.armed != 0 {
		p.armed = 0
		return
	}
	if coroV2SnapshotHook != nil {
		coroV2SnapshotHook()
	}
}

func coroV2PlainPanic(v any) {
	if v == nil {
		v = &PanicNilError{}
	}
	coroV2SavePanicSnapshot()
	gp := coroV2CurrentG()
	if gp == nil {
		TracePanic(v)
		c.Exit(2)
	}
	gp.BeginPanic(v)
	if gp.FaultJmp != nil && PanicPCsAreFault() {
		jb := (*SigjmpBuf)(gp.FaultJmp)
		gp.FaultJmp = nil
		Siglongjmp(jb, 1)
	}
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
	if coroV2TracebackHook != nil && gp != nil {
		savedG := corov2.SetDirectCurrentG(gp)
		savedPan := gp.Panicking
		gp.Panicking = 0
		ok := coroV2TracebackHook(0)
		gp.Panicking = savedPan
		corov2.SetDirectCurrentG(savedG)
		if ok {
			c.Exit(2)
		}
	}
	print("goroutine ", gp.ID, " [running]:\n")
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
	var localCtx LocalContext
	prev := EnterLocalContext(&localCtx)
	fnPtr := (*func())(arg)
	fn := *fnPtr
	fn()
	LeaveLocalContext(&localCtx, prev)
	return nil
}

func coroV2SysmonLoop(arg unsafe.Pointer) unsafe.Pointer {
	sched := (*corov2.Scheduler)(arg)
	nProcs := sched.MaxProcs()
	lastTicks := make([]uint32, nProcs)
	sameCount := make([]uint32, nProcs)
	var elapsedUs uint32
	sleepUs := c.Uint(20)
	for atomic.Load(&coroSysmonStop) == 0 {
		c_usleep(sleepUs)
		if atomic.Load(&coroSysmonStop) != 0 {
			break
		}
		if sched.IsDone() {
			// Keep preempting any lingering daemon goroutine during RunMain
			// shutdown even after main exited and LiveGoroutines() dropped to 1.
			sched.PreemptAll()
			sleepUs = 20
			continue
		}
		elapsedUs += uint32(sleepUs)
		anyStuck := sched.RetakeSyscallsStep(lastTicks, sameCount, uint32(sleepUs))
		maxSleep := c.Uint(2_000)
		live := sched.LiveGoroutines()
		if nProcs > 1 && live > 1 && sched.HasIdleWorkers() {
			maxSleep = 500
		}
		if anyStuck {
			if sleepUs < 20 || sleepUs > 200 {
				sleepUs = 20
			} else if sleepUs < 200 {
				sleepUs *= 2
				if sleepUs > 200 {
					sleepUs = 200
				}
			}
		} else if sleepUs < maxSleep {
			sleepUs *= 2
			if sleepUs > maxSleep {
				sleepUs = maxSleep
			}
		} else if sleepUs > maxSleep {
			sleepUs = maxSleep
		}
		if nProcs > 1 && live > 1 && elapsedUs >= 500 {
			sched.WakeIfRunnext()
		}
		if elapsedUs >= 10_000 { // 10ms cooperative preemption quantum
			elapsedUs = 0
			if live > 1 {
				sched.PreemptAll()
			}
		}
	}
	return nil
}

// CoroV2InitGC configures BDWGC marker thread count and free-space divisor
// before runtime.init triggers lazy GC_init() on its first allocation.
func CoroV2InitGC() {
	coroV2InitGC(coroV2DetectMaxProcs())
}

func coroV2InitGC(maxProcs int) {
	if bdwgc.IsInitCalled() == 0 {
		if c_getenv(c.Str("GC_MARKERS")) == nil && c_getenv(c.Str("GC_NPROCS")) == nil {
			n := maxProcs
			if n < 1 {
				n = 1
			}
			online := coroV2NumCPU()
			if online > 0 && n > online {
				n = online
			}
			bdwgc.SetMarkersCount(c.Uint(n))
		}
		// Use free_space_divisor=2 (matching Go's ~2x live target): BDWGC's
		// default 3 triggers extra single-thread GC cycles on allocation-heavy
		// HTTP workloads, while 1 forces min_bytes_allocd == heap_size which
		// blindly doubles the heap to ~5x live whenever live > 0.
		if c_getenv(c.Str("GC_FREE_SPACE_DIVISOR")) == nil && bdwgc.GetFreeSpaceDivisor() == 3 {
			bdwgc.SetFreeSpaceDivisor(2)
		}
		coroV2ExcludeNoPtrBSS()
		bdwgc.Init()
		coroV2InitAtomicZRoots()
	} else {
		coroV2ExcludeNoPtrBSS()
		coroV2InitAtomicZRoots()
		if c_getenv(c.Str("GC_FREE_SPACE_DIVISOR")) == nil && bdwgc.GetFreeSpaceDivisor() == 3 {
			bdwgc.SetFreeSpaceDivisor(2)
		}
	}
}

// RunCoroV2Main boots the Route B coroutine scheduler and executes mainEntry
// (the compiler-generated __llgo_coro_main$async coroutine) as goroutine 1.
func RunCoroV2Main(mainEntry unsafe.Pointer) {
	maxProcs := CoroV2ConfiguredMaxProcs()
	coroV2InitGC(maxProcs)
	atomic.Store(&coroSysmonStop, 0)
	sched := corov2.NewScheduler(maxProcs, corov2.Hooks{
		Resume:  llgoCoroResume,
		Destroy: llgoCoroDestroy,
		StartEntry: func(g *corov2.G, entryPtr, argPtr unsafe.Pointer) unsafe.Pointer {
			entry := *(*coroV2EntryFunc)(unsafe.Pointer(&entryPtr))
			return entry(unsafe.Pointer(g), nil, argPtr)
		},
		AllocSlab:  AllocU,
		AllocGList: coroV2GListAllocator(),
		StartThread: func(fn func()) {
			box := (*func())(AllocRoot(unsafe.Sizeof(fn)))
			*box = fn
			// Give each of the GOMAXPROCS worker Ms an 8 MiB virtual stack
			// matching the main thread (demand-paged: zero RSS until touched).
			thread.CreateDetached(8<<20, thread.RoutineFunc(coroV2WorkerThreadStart), c.Pointer(unsafe.Pointer(box)))
		},
		UnhandledPanic: coroV2UnhandledPanic,
		UseDirectHooks: true,
	})
	coroSched = sched
	corov2.SetActiveDarwinScheduler(sched)
	coroNetpoller = corov2.NewNetpoller(sched)
	sched.SetNetpollHooks(coroNetpoller.Poll, coroNetpoller.Wake, coroNetpoller.HasWaiters)
	sched.SetNetpollMultiWaiters(coroNetpoller.HasMultiWaiters)
	thread.CreateDetached(0, thread.RoutineFunc(coroV2SysmonLoop), c.Pointer(unsafe.Pointer(sched)))

	entry := *(*coroV2MainFunc)(unsafe.Pointer(&mainEntry))
	sched.RunMain(func(g *corov2.G) unsafe.Pointer {
		return entry(unsafe.Pointer(g), nil)
	})
	atomic.Store(&coroSysmonStop, 1)
}

// -----------------------------------------------------------------------------
// Compiler-called runtime hooks (remaining hooks live in corov2/hooks_llgo.go
// so LLVM inlines channel/select/defer/frame operations directly).

func CoroV2ClearPendingRecover() {
	if g := coroV2CurrentG(); g != nil {
		g.BindRecover()
	}
}

type coroV2CleanupNode struct {
	fn   func()
	next *coroV2CleanupNode
}

var (
	coroCleanupMu        uint32
	coroCleanupHead      *coroV2CleanupNode
	coroCleanupTail      *coroV2CleanupNode
	coroCleanupDrainer   unsafe.Pointer
	coroCleanupScheduled uint32
)

func coroCleanupLock() {
	for {
		if _, ok := atomic.CompareAndExchange(&coroCleanupMu, 0, 1); ok {
			return
		}
	}
}

func coroCleanupUnlock() {
	atomic.Store(&coroCleanupMu, 0)
}

func CoroV2RegisterCleanupDrainer(entry unsafe.Pointer) {
	coroCleanupDrainer = entry
}

func coroV2RunOrEnqueueCleanup(fn func()) {
	if fn == nil {
		return
	}
	if !coroV2Active() {
		fn()
		return
	}
	node := &coroV2CleanupNode{fn: fn}
	coroCleanupLock()
	if coroCleanupTail == nil {
		coroCleanupHead = node
	} else {
		coroCleanupTail.next = node
	}
	coroCleanupTail = node
	coroCleanupUnlock()
	if drainer := coroCleanupDrainer; drainer != nil && coroSched != nil {
		if _, ok := atomic.CompareAndExchange(&coroCleanupScheduled, 0, 1); ok {
			coroSched.SpawnEntry(nil, drainer, nil)
		}
	}
}

func CoroV2PopCleanup() (func(), bool) {
	coroCleanupLock()
	n := coroCleanupHead
	if n == nil {
		atomic.Store(&coroCleanupScheduled, 0)
		coroCleanupUnlock()
		return nil, false
	}
	coroCleanupHead = n.next
	if coroCleanupHead == nil {
		coroCleanupTail = nil
	}
	coroCleanupUnlock()
	return n.fn, true
}

//go:linkname coroV2AllocHook __llgo_coro_alloc
func coroV2AllocHook(gp unsafe.Pointer, size, align uintptr) unsafe.Pointer {
	if gp == nil {
		return AllocZ(size)
	}
	g := (*corov2.G)(gp)
	ptr := g.AllocFrameSlow(size, align, AllocU)
	if d := g.OvfDepth(); d >= 8 && (d&7) == 0 {
		// Deep recursion crossed 8 overflow slabs: request one trampoline yield
		// so the C call stack unwinds back to the scheduler loop (prevents OS
		// stack overflow on unbounded Go recursion such as peano.go).
		atomic.Store(&g.Preempt, 1)
	}
	return ptr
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
	coroV2SavePanicSnapshot()
	(*corov2.G)(gp).BeginPanic(v)
}

//go:linkname coroV2PanicStrHook __llgo_coro_panic_str
func coroV2PanicStrHook(gp unsafe.Pointer, msg string) {
	coroV2SavePanicSnapshot()
	(*corov2.G)(gp).BeginPanic(errorString(msg))
}

//go:linkname coroV2RecoverHook __llgo_coro_recover
func coroV2RecoverHook(gp unsafe.Pointer, token uintptr) any {
	val, ok := (*corov2.G)(gp).TryRecover(token)
	if ok && PanicRecovered != nil {
		PanicRecovered()
	}
	return val
}

//go:linkname coroV2SleepStartHook __llgo_coro_sleep_start
func coroV2SleepStartHook(gp unsafe.Pointer, durNs int64, timerPtr unsafe.Pointer) bool {
	return coroSched.StartSleep((*corov2.G)(gp), durNs, (*corov2.Timer)(timerPtr))
}

//go:linkname coroV2SemaReleaseHook __llgo_coro_sema_release
func coroV2SemaReleaseHook(gp, semPtr unsafe.Pointer) {
	g := (*corov2.G)(gp)
	if g == nil {
		g = coroV2CurrentG()
	}
	(*corov2.Sema)(semPtr).Release(g)
}
