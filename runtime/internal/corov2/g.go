package corov2

import "unsafe"

// Goroutine execution status.
const (
	GRunnable uint8 = 1
	GRunning  uint8 = 2
	GWaiting  uint8 = 4
	GDead     uint8 = 6
)

// Preemption modes consumed by the CoroV2 compiler.
const (
	preemptNormal uint32 = 1
	preemptFair   uint32 = 2
)

// Two-phase lock-free park/ready FSM prevents waking a goroutine while its
// caller chain is still unwinding back to the scheduler loop.
const (
	parkNone  uint32 = 0
	parkArmed uint32 = 1 // waiter armed park before suspending
	parked    uint32 = 2 // scheduler committed park after unwind finished
	parkWoken uint32 = 3 // Ready() arrived (either before or after commit)
)

// FrameDesc describes a Go function for stack traces. One constant descriptor
// is emitted per Async function in the binary.
type FrameDesc struct {
	Name string
	File string
}

// TraceFrame records one unwound frame in g.PanicTrace.
type TraceFrame struct {
	Desc *FrameDesc
	Line uint32
}

// Frame is one suspended coroutine activation in a goroutine's logical call
// stack. Typically allocated inline inside the coroutine's own frame so
// suspending incurs zero extra heap allocations.
type Frame struct {
	Handle unsafe.Pointer
	Parent *Frame
	Desc   *FrameDesc
	Line   uint32
}

// savedPanic captures an outer panic/Goexit across a deferred call so normal
// Async calls inside the deferred function see g.Panicking == 0 while recover()
// can still inspect and consume the outer panic.
type savedPanic struct {
	panicking uint8
	goexiting uint8
	recovered bool
	token     uintptr
	val       any
	trace     []TraceFrame
}

// gPanicState holds cold panic/recover/traceback fields allocated lazily only
// on goroutines that execute defer, panic, or recover. Keeping these out of G
// halves sizeof(G) and dramatically lowers GC scan work and 100k-G footprint.
type gPanicState struct {
	panicVal            any
	recoverToken        uintptr
	pendingRecoverToken uintptr
	nextToken           uintptr
	panicTrace          []TraceFrame
	deferPanics         []savedPanic
}

// Compile-time layout guards for compiler offsets and BDWGC GC_malloc_many
// freelist link clearing (word 0 holds Preempt + 4 zero-initialized flags).
const (
	_ = uint(unsafe.Offsetof(G{}.Preempt))
	_ = uint(8 - unsafe.Offsetof(G{}.SlabCur))
	_ = uint(unsafe.Offsetof(G{}.SlabCur) - 8)
	_ = uint(unsafe.Offsetof(G{}.PendingRecover) - (8 + 3*unsafe.Sizeof(uintptr(0))))
	_ = uint((8 + 3*unsafe.Sizeof(uintptr(0))) - unsafe.Offsetof(G{}.PendingRecover))
	_ = uint(unsafe.Offsetof(G{}.HasPanicState) - (8 + 3*unsafe.Sizeof(uintptr(0)) + 1))
	_ = uint((8 + 3*unsafe.Sizeof(uintptr(0)) + 1) - unsafe.Offsetof(G{}.HasPanicState))
)

// G holds all per-goroutine execution state. Hot fields checked by compiled
// code (Preempt, Panicking, Goexiting, Completed, SlabCur, SlabEnd) are pinned
// at the top of the struct so LLVM loads them with small immediate offsets from %g.
type G struct {
	// Hot compiler-visible fields (offsets 0..32 on 64-bit):
	Preempt        uint32         // offset 0: cooperative preemption mode
	Panicking      uint8          // offset 4: non-zero while unwinding a panic or Goexit
	Goexiting      uint8          // offset 5: non-zero when unwind was initiated by runtime.Goexit
	Completed      uint8          // offset 6: set to 1 when a resumed coroutine frame finishes
	PanicOnFault   uint8          // offset 7: per-goroutine runtime/debug.SetPanicOnFault state
	SlabCur        unsafe.Pointer // offset 8:  16-byte aligned inline LIFO arena bump cursor
	SlabEnd        uintptr        // offset 16: end address of current arena slab (uintptr avoids past-end GC retention)
	FaultJmp       unsafe.Pointer // offset 24: active sigjmp_buf* when PanicOnFault != 0 inside a recovering frame
	PendingRecover uint8          // offset 32 (8+3*ptrSize): 1 while a direct deferred call has not yet entered a frame
	HasPanicState  uint8          // offset 33 (8+3*ptrSize+1): 1 once g.panicState != nil
	IsMain         bool
	yielded        bool
	Status         uint8  // GRunnable / GRunning / GWaiting / GDead
	inSyscall      uint8  // 1 if this G owns p.inSyscall==1 (prevents comp-M ExitSyscall deadlock)
	ovfDepth       uint16 // current overflow slab chain depth (triggers trampoline unwind on deep recursion)

	// Per-G overflow slab stack (nil while frames fit inside inlineBuf).
	ovfCur   *arenaSlab
	ovfSpare *arenaSlab

	// Logical suspended call stack: Top is the innermost suspended frame.
	Top         *Frame
	SuspendHead *Frame
	SuspendTail *Frame

	// Cold panic / recover / traceback state (nil unless needed).
	panicState *gPanicState

	// Scheduler bookkeeping.
	ID         uint64
	ParentID   uint64
	Sched      *Scheduler
	StartFn    func(*G) unsafe.Pointer
	StartEntry unsafe.Pointer
	StartArg   unsafe.Pointer
	next       *G     // intrusive link for global runq / free list
	curP       *P     // P currently running this G (nil when not running)
	parkState  uint32 // atomic parkNone/parkArmed/parked/parkWoken
	ovfNextCap uint16 // next overflow slab size (capped at DefaultMaxSlab)
	inlineTop  uint8  // saved byte offset inside inlineBuf while on an overflow slab (<= 216)
	fairYield  bool

	// Embedded inline base slab (208-216 usable 16-byte-aligned bytes; total
	// sizeof(G) <= 384 bytes) so small goroutines require zero extra allocations.
	inlineBuf [27]uint64
	fairRoot  *Frame
}

func (g *G) ensurePanicState() *gPanicState {
	if g.panicState == nil {
		g.panicState = &gPanicState{}
		g.HasPanicState = 1
	}
	return g.panicState
}

// GetPanicVal returns the active panic value, if any.
func (g *G) GetPanicVal() any {
	if g.panicState == nil {
		return nil
	}
	return g.panicState.panicVal
}

// GetPanicTrace returns the recorded unwind trace frames, if any.
func (g *G) GetPanicTrace() []TraceFrame {
	if g.panicState == nil {
		return nil
	}
	return g.panicState.panicTrace
}

// SetRecoverToken sets the active recover token (for runtime/tests).
func (g *G) SetRecoverToken(tok uintptr) {
	g.ensurePanicState().recoverToken = tok
}

// PushSuspendFrame appends f to the upward-unwinding suspend chain built as
// callers return non-nil handles back to the scheduler.
func (g *G) PushSuspendFrame(f *Frame) {
	f.Parent = nil
	if g.SuspendTail == nil {
		g.SuspendHead = f
		g.SuspendTail = f
		return
	}
	g.SuspendTail.Parent = f
	g.SuspendTail = f
}

// SpliceSuspended prepends the newly suspended chain [SuspendHead..SuspendTail]
// onto g.Top and clears the scratch pointers.
func (g *G) SpliceSuspended() bool {
	if g.SuspendHead == nil {
		return false
	}
	g.SuspendTail.Parent = g.Top
	g.Top = g.SuspendHead
	g.SuspendHead = nil
	g.SuspendTail = nil
	return true
}

// ArmPark arms the two-phase park state before the caller enqueues itself on a
// wait queue (channel, timer, semaphore, netpoll) and suspends its coroutine.
func (g *G) ArmPark() {
	atomicStoreU32(&g.parkState, parkArmed)
}

// pollFairRoot admits a local fairness yield only at the goroutine's outer
// loop and only after its current handoff has no remaining runnable successor.
func (g *G) pollFairRoot(frame *Frame) bool {
	mode := atomicLoadU32(&g.Preempt)
	if mode == preemptNormal {
		return true
	}
	p := g.curP
	if mode != preemptFair || frame == nil || frame != g.fairRoot || p == nil || atomicLoadU32(&p.hasRunnext) != 0 {
		return false
	}
	g.fairYield = true
	return true
}

// MarkYield marks g as cooperatively yielding (to be re-enqueued when its
// current resume slice returns to the scheduler).
func (g *G) MarkYield() {
	g.yielded = true
	atomicStoreU32(&g.Preempt, 0)
}

// BeginPanic initiates panic unwinding on g with value val.
func (g *G) BeginPanic(val any) {
	ps := g.ensurePanicState()
	g.Panicking = 1
	g.Goexiting = 0
	ps.panicVal = val
	ps.panicTrace = ps.panicTrace[:0]
}

// BeginGoexit initiates runtime.Goexit unwinding on g.
func (g *G) BeginGoexit() {
	if g.Panicking == 0 {
		g.Panicking = 1
		g.Goexiting = 1
		if g.panicState != nil {
			g.panicState.panicVal = nil
		}
	}
}

// AllocRecoverToken returns a fresh non-zero token binding one direct deferred
// call frame to recover().
func (g *G) AllocRecoverToken() uintptr {
	ps := g.ensurePanicState()
	ps.nextToken++
	if ps.nextToken == 0 {
		ps.nextToken = 1
	}
	return ps.nextToken
}

// ArmRecover suspends any active outer panic/Goexit on g.deferPanics and arms
// a fresh recover token for the upcoming direct deferred call. Clearing
// g.Panicking during the defer body ensures ordinary Async calls inside the
// deferred function do not falsely observe the outer panic as a new unwind.
func (g *G) ArmRecover() uintptr {
	// Zero-allocation fast path for normal (non-panicking) defers.
	if g.Panicking == 0 && (g.panicState == nil || len(g.panicState.deferPanics) == 0) {
		g.PendingRecover = 0
		if g.panicState != nil {
			g.panicState.recoverToken = 0
			g.panicState.pendingRecoverToken = 0
		}
		return 0
	}
	ps := g.ensurePanicState()
	sp := savedPanic{
		panicking: g.Panicking,
		goexiting: g.Goexiting,
		val:       ps.panicVal,
		trace:     ps.panicTrace,
	}
	if g.Panicking != 0 && g.Goexiting == 0 {
		tok := g.AllocRecoverToken()
		sp.token = tok
		ps.recoverToken = tok
		ps.pendingRecoverToken = tok
		g.PendingRecover = 1
	} else {
		ps.recoverToken = 0
		ps.pendingRecoverToken = 0
		g.PendingRecover = 0
	}
	ps.deferPanics = append(ps.deferPanics, sp)
	g.Panicking = 0
	g.Goexiting = 0
	ps.panicVal = nil
	ps.panicTrace = nil
	return uintptr(len(ps.deferPanics))
}

// BindRecover claims the pending recover token at the entry of a deferred
// function that contains a recover() call. Clearing PendingRecover here
// ensures nested calls made by that deferred function cannot recover the outer
// panic.
func (g *G) BindRecover() uintptr {
	if g.PendingRecover == 0 || g.panicState == nil {
		g.PendingRecover = 0
		return 0
	}
	g.PendingRecover = 0
	tok := g.panicState.pendingRecoverToken
	g.panicState.pendingRecoverToken = 0
	return tok
}

// DisarmRecover restores or supersedes the outer panic/Goexit after a deferred
// call finishes.
func (g *G) DisarmRecover(saved uintptr) {
	g.PendingRecover = 0
	if saved == 0 {
		return
	}
	ps := g.panicState
	if ps == nil {
		return
	}
	ps.pendingRecoverToken = 0
	n := len(ps.deferPanics)
	if n == 0 {
		ps.recoverToken = 0
		return
	}
	sp := ps.deferPanics[n-1]
	ps.deferPanics = ps.deferPanics[:n-1]

	if g.Panicking != 0 {
		// Deferred call raised a new panic (or Goexit), which supersedes sp.
		ps.recoverToken = 0
		return
	}
	if sp.recovered {
		// Outer panic was recovered by this deferred call.
		ps.recoverToken = 0
		return
	}
	// Deferred call returned normally without recovering: restore outer unwind.
	g.Panicking = sp.panicking
	g.Goexiting = sp.goexiting
	ps.panicVal = sp.val
	ps.panicTrace = sp.trace
	ps.recoverToken = 0
}

// TryRecover implements Go's recover() builtin for a deferred call holding token.
func (g *G) TryRecover(token uintptr) (any, bool) {
	ps := g.panicState
	if token == 0 || ps == nil {
		return nil, false
	}
	if n := len(ps.deferPanics); n > 0 {
		sp := &ps.deferPanics[n-1]
		if sp.panicking != 0 {
			if sp.goexiting == 0 && !sp.recovered && sp.token == token {
				val := sp.val
				sp.recovered = true
				sp.val = nil
				sp.trace = nil
				ps.recoverToken = 0
				return val, true
			}
			return nil, false
		}
		// Deferred builtin `defer recover()` inside a deferred function that
		// did not panic itself (or already recovered its own panic): check
		// the enclosing deferred panic frame bound to token.
		if n >= 2 {
			outer := &ps.deferPanics[n-2]
			if outer.panicking != 0 && outer.goexiting == 0 && !outer.recovered && outer.token == token {
				val := outer.val
				outer.recovered = true
				outer.val = nil
				outer.trace = nil
				ps.recoverToken = 0
				return val, true
			}
		}
		return nil, false
	}
	if g.Panicking == 0 || g.Goexiting != 0 || ps.recoverToken != token {
		return nil, false
	}
	val := ps.panicVal
	g.Panicking = 0
	ps.panicVal = nil
	ps.recoverToken = 0
	ps.panicTrace = ps.panicTrace[:0]
	return val, true
}

// HasActiveDeferPanic reports whether g is currently executing a deferred
// function that was entered for an active panic (including after recover()
// within that same deferred function, until the defer returns).
func (g *G) HasActiveDeferPanic() bool {
	if g.panicState == nil {
		return false
	}
	for i := len(g.panicState.deferPanics) - 1; i >= 0; i-- {
		if g.panicState.deferPanics[i].panicking != 0 && g.panicState.deferPanics[i].goexiting == 0 {
			return true
		}
	}
	return false
}

// PushTrace records an unwound frame onto g.PanicTrace.
func (g *G) PushTrace(desc *FrameDesc, line uint32) {
	ps := g.ensurePanicState()
	ps.panicTrace = append(ps.panicTrace, TraceFrame{Desc: desc, Line: line})
}

// StackTrace returns the current logical suspended call stack from innermost
// to outermost frame.
func (g *G) StackTrace() []TraceFrame {
	var out []TraceFrame
	for f := g.Top; f != nil; f = f.Parent {
		out = append(out, TraceFrame{Desc: f.Desc, Line: f.Line})
	}
	return out
}
