package corov2

import "unsafe"

// Goroutine execution status.
const (
	GRunnable uint8 = 1
	GRunning  uint8 = 2
	GWaiting  uint8 = 4
	GDead     uint8 = 6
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

// G holds all per-goroutine execution state. Hot fields checked by compiled
// code (Preempt, Panicking, Goexiting, Completed) are pinned at the top of
// the struct so LLVM loads them with small immediate offsets from %g.
type G struct {
	// Hot compiler-visible fields (offsets 0..7):
	Preempt   uint32 // offset 0: non-zero requests cooperative yield at loop backedge
	Panicking uint8  // offset 4: non-zero while unwinding a panic or Goexit
	Goexiting uint8  // offset 5: non-zero when unwind was initiated by runtime.Goexit
	Completed uint8  // offset 6: set to 1 when a resumed coroutine frame finishes
	Status    uint8  // offset 7: GRunnable / GRunning / GWaiting / GDead

	// Per-G LIFO bump-allocated coroutine frame arena.
	Arena Arena

	// Logical suspended call stack: Top is the innermost suspended frame.
	Top         *Frame
	SuspendHead *Frame
	SuspendTail *Frame

	// Panic / recover / traceback state.
	PanicVal            any
	RecoverToken        uintptr
	PendingRecoverToken uintptr
	NextToken           uintptr
	PanicTrace          []TraceFrame
	deferPanics         []savedPanic

	// Scheduler bookkeeping.
	ID        uint64
	ParentID  uint64
	Sched     *Scheduler
	StartFn   func(*G) unsafe.Pointer
	StartArg  unsafe.Pointer
	IsMain    bool
	yielded   bool
	parkState uint32 // atomic parkNone/parkArmed/parked/parkWoken
	next      *G     // intrusive link for global runq
	curP      *P     // P currently running this G (nil when not running)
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

// MarkYield marks g as cooperatively yielding (to be re-enqueued when its
// current resume slice returns to the scheduler).
func (g *G) MarkYield() {
	g.yielded = true
	atomicStoreU32(&g.Preempt, 0)
}

// BeginPanic initiates panic unwinding on g with value val.
func (g *G) BeginPanic(val any) {
	g.Panicking = 1
	g.Goexiting = 0
	g.PanicVal = val
	g.PanicTrace = g.PanicTrace[:0]
}

// BeginGoexit initiates runtime.Goexit unwinding on g.
func (g *G) BeginGoexit() {
	if g.Panicking == 0 {
		g.Panicking = 1
		g.Goexiting = 1
		g.PanicVal = nil
	}
}

// AllocRecoverToken returns a fresh non-zero token binding one direct deferred
// call frame to recover().
func (g *G) AllocRecoverToken() uintptr {
	g.NextToken++
	if g.NextToken == 0 {
		g.NextToken = 1
	}
	return g.NextToken
}

// ArmRecover suspends any active outer panic/Goexit on g.deferPanics and arms
// a fresh recover token for the upcoming direct deferred call. Clearing
// g.Panicking during the defer body ensures ordinary Async calls inside the
// deferred function do not falsely observe the outer panic as a new unwind.
func (g *G) ArmRecover() uintptr {
	sp := savedPanic{
		panicking: g.Panicking,
		goexiting: g.Goexiting,
		val:       g.PanicVal,
		trace:     g.PanicTrace,
	}
	if g.Panicking != 0 && g.Goexiting == 0 {
		tok := g.AllocRecoverToken()
		sp.token = tok
		g.RecoverToken = tok
		g.PendingRecoverToken = tok
	} else {
		g.RecoverToken = 0
		g.PendingRecoverToken = 0
	}
	g.deferPanics = append(g.deferPanics, sp)
	g.Panicking = 0
	g.Goexiting = 0
	g.PanicVal = nil
	g.PanicTrace = nil
	return uintptr(len(g.deferPanics))
}

// BindRecover claims the pending recover token at the entry of a deferred
// function that contains a recover() call. Clearing PendingRecoverToken here
// ensures nested calls made by that deferred function cannot recover the outer
// panic.
func (g *G) BindRecover() uintptr {
	tok := g.PendingRecoverToken
	g.PendingRecoverToken = 0
	return tok
}

// DisarmRecover restores or supersedes the outer panic/Goexit after a deferred
// call finishes.
func (g *G) DisarmRecover(_ uintptr) {
	g.PendingRecoverToken = 0
	n := len(g.deferPanics)
	if n == 0 {
		g.RecoverToken = 0
		return
	}
	sp := g.deferPanics[n-1]
	g.deferPanics = g.deferPanics[:n-1]

	if g.Panicking != 0 {
		// Deferred call raised a new panic (or Goexit), which supersedes sp.
		g.RecoverToken = 0
		return
	}
	if sp.recovered {
		// Outer panic was recovered by this deferred call.
		g.RecoverToken = 0
		return
	}
	// Deferred call returned normally without recovering: restore outer unwind.
	g.Panicking = sp.panicking
	g.Goexiting = sp.goexiting
	g.PanicVal = sp.val
	g.PanicTrace = sp.trace
	g.RecoverToken = 0
}

// TryRecover implements Go's recover() builtin for a deferred call holding token.
func (g *G) TryRecover(token uintptr) (any, bool) {
	if token == 0 {
		return nil, false
	}
	if n := len(g.deferPanics); n > 0 {
		sp := &g.deferPanics[n-1]
		if sp.panicking != 0 && sp.goexiting == 0 && !sp.recovered && sp.token == token {
			val := sp.val
			sp.recovered = true
			sp.val = nil
			sp.trace = nil
			g.RecoverToken = 0
			return val, true
		}
		return nil, false
	}
	if g.Panicking == 0 || g.Goexiting != 0 || g.RecoverToken != token {
		return nil, false
	}
	val := g.PanicVal
	g.Panicking = 0
	g.PanicVal = nil
	g.RecoverToken = 0
	g.PanicTrace = g.PanicTrace[:0]
	return val, true
}

// PushTrace records an unwound frame onto g.PanicTrace.
func (g *G) PushTrace(desc *FrameDesc, line uint32) {
	g.PanicTrace = append(g.PanicTrace, TraceFrame{Desc: desc, Line: line})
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
