package corov2

import "unsafe"

const localRunqCap = 256

// Hooks connects the pure-Go scheduler core to host OS / LLVM runtime services.
type Hooks struct {
	// Resume invokes llvm.coro.resume(handle). Required for real coroutines.
	Resume func(handle unsafe.Pointer)
	// Destroy invokes llvm.coro.destroy(handle). Optional.
	Destroy func(handle unsafe.Pointer)
	// AllocSlab allocates scanned memory for arena slabs. Nil uses Go make([]byte).
	AllocSlab func(size uintptr) unsafe.Pointer
	// FreeSlab releases an arena slab. Nil leaves reclamation to GC.
	FreeSlab func(ptr unsafe.Pointer)
	// NowNs returns monotonic nanoseconds. Nil uses time.Now().UnixNano().
	NowNs func() int64
	// StartThread spawns an OS worker thread (M). Nil uses Go goroutine.
	StartThread func(fn func())
	// UnhandledPanic is invoked when a goroutine exits with an unrecovered panic.
	UnhandledPanic func(g *G)
	// Netpoll polls ready I/O goroutines. delayNs==0 is non-blocking; >0 waits up
	// to delayNs; <0 waits until ready or WakeNetpoll. Returns an intrusive list
	// linked via g.next. Optional.
	Netpoll func(delayNs int64) *G
	// WakeNetpoll interrupts a blocking Netpoll call. Optional.
	WakeNetpoll func()
	// OnBindG is invoked right before executing g on a worker M and with nil
	// right after, allowing the host runtime to maintain a TLS current-G slot
	// for Plain functions calling runtime.Panic, go, or NumGoroutine.
	OnBindG func(g *G)
}

// P holds per-processor local scheduling state (LIFO runnext + circular runq).
type P struct {
	id        int32
	mu        osMutex
	runnext   *G
	ring      [localRunqCap]*G
	head      uint32
	tail      uint32
	schedTick uint32
	rng       uint32
	curG      unsafe.Pointer // atomic *G currently running on this P
}

func (p *P) init(id int32) {
	p.id = id
	p.mu.init()
	p.rng = uint32(id)*0x9e3779b9 + 0x243f6a88
}

func (p *P) nextRand() uint32 {
	x := p.rng
	x ^= x << 13
	x ^= x >> 17
	x ^= x << 5
	if x == 0 {
		x = 1
	}
	p.rng = x
	return x
}

// pushLocal puts g into p.runnext (moving any displaced runnext into the ring).
// If the ring is full, returns an overflow batch to push to the global runq.
func (p *P) pushLocal(g *G, next bool) (overflowHead, overflowTail *G, overflowN int) {
	p.mu.lock()
	if next {
		old := p.runnext
		p.runnext = g
		if old == nil {
			p.mu.unlock()
			return nil, nil, 0
		}
		g = old
	}
	if p.tail-p.head < localRunqCap {
		p.ring[p.tail%localRunqCap] = g
		p.tail++
		p.mu.unlock()
		return nil, nil, 0
	}
	// Ring full: move oldest half + g to global runq.
	half := uint32(localRunqCap / 2)
	for i := uint32(0); i < half; i++ {
		item := p.ring[p.head%localRunqCap]
		p.ring[p.head%localRunqCap] = nil
		p.head++
		item.next = nil
		if overflowTail == nil {
			overflowHead = item
		} else {
			overflowTail.next = item
		}
		overflowTail = item
		overflowN++
	}
	g.next = nil
	if overflowTail == nil {
		overflowHead = g
	} else {
		overflowTail.next = g
	}
	overflowTail = g
	overflowN++
	p.mu.unlock()
	return overflowHead, overflowTail, overflowN
}

func (p *P) popLocal() *G {
	p.mu.lock()
	if g := p.runnext; g != nil {
		p.runnext = nil
		p.mu.unlock()
		return g
	}
	if p.head == p.tail {
		p.mu.unlock()
		return nil
	}
	g := p.ring[p.head%localRunqCap]
	p.ring[p.head%localRunqCap] = nil
	p.head++
	p.mu.unlock()
	return g
}

// stealHalf steals up to half of victim's queued goroutines, returning the
// first one directly and placing the remainder in dst's local ring.
func (p *P) stealHalf(victim *P) *G {
	if victim == p {
		return nil
	}
	victim.mu.lock()
	n := victim.tail - victim.head
	if n == 0 {
		// Also check victim's runnext if ring is empty.
		if g := victim.runnext; g != nil {
			victim.runnext = nil
			victim.mu.unlock()
			return g
		}
		victim.mu.unlock()
		return nil
	}
	take := n - n/2
	if take == 0 {
		take = 1
	}
	var batch [localRunqCap / 2 + 1]*G
	for i := uint32(0); i < take; i++ {
		batch[i] = victim.ring[victim.head%localRunqCap]
		victim.ring[victim.head%localRunqCap] = nil
		victim.head++
	}
	victim.mu.unlock()

	first := batch[0]
	if take > 1 {
		p.mu.lock()
		for i := uint32(1); i < take; i++ {
			if p.tail-p.head < localRunqCap {
				p.ring[p.tail%localRunqCap] = batch[i]
				p.tail++
			}
		}
		p.mu.unlock()
	}
	return first
}

// Scheduler is the multi-P work-stealing stackless coroutine scheduler.
type Scheduler struct {
	hooks Hooks
	ps    []P

	mu         osMutex
	cond       osCond
	globalHead *G
	globalTail *G
	globalLen  int

	timers timerHeap

	goidGen   uint64 // atomic
	liveGs    int64  // atomic
	runnableN int64  // atomic hint of runnable work
	idleMs    int64  // atomic
	stopped   uint32 // atomic: 1 once RunMain/WaitAll should wind down
	exitOnMain bool  // if true, main returning stops all workers (Go semantics)
	mainDone  uint32 // atomic
}

// NewScheduler creates a scheduler with maxProcs processors (minimum 1).
func NewScheduler(maxProcs int, hooks Hooks) *Scheduler {
	if maxProcs < 1 {
		maxProcs = 1
	}
	if hooks.NowNs == nil {
		hooks.NowNs = defaultNowNs
	}
	if hooks.StartThread == nil {
		hooks.StartThread = defaultStartThread
	}
	s := &Scheduler{
		hooks: hooks,
		ps:    make([]P, maxProcs),
	}
	s.mu.init()
	s.cond.init(&s.mu)
	for i := range s.ps {
		s.ps[i].init(int32(i))
	}
	return s
}

// MaxProcs returns the configured processor count.
func (s *Scheduler) MaxProcs() int {
	return len(s.ps)
}

// LiveGoroutines returns the number of non-dead goroutines.
func (s *Scheduler) LiveGoroutines() int64 {
	return atomicLoadI64(&s.liveGs)
}

// NowNs returns the scheduler clock in nanoseconds.
func (s *Scheduler) NowNs() int64 {
	return s.hooks.NowNs()
}

// AllocFrame allocates a coroutine frame from g's LIFO arena.
func (s *Scheduler) AllocFrame(g *G, size, align uintptr) unsafe.Pointer {
	return g.Arena.Alloc(size, align, s.hooks.AllocSlab)
}

// FreeFrame releases a coroutine frame back to g's LIFO arena.
func (s *Scheduler) FreeFrame(g *G, ptr unsafe.Pointer) {
	g.Arena.Free(ptr, s.hooks.FreeSlab)
}

// Spawn creates and schedules a new goroutine whose root activation runs fn.
// parent may be nil when spawned from outside a goroutine.
func (s *Scheduler) Spawn(parent *G, fn func(*G) unsafe.Pointer) *G {
	g := &G{
		ID:      atomicAddU64(&s.goidGen, 1),
		Status:  GRunnable,
		Sched:   s,
		StartFn: fn,
	}
	var curP *P
	if parent != nil {
		g.ParentID = parent.ID
		curP = parent.curP
	}
	atomicAddI64(&s.liveGs, 1)
	s.enqueue(g, curP, true)
	return g
}

func (s *Scheduler) enqueue(g *G, p *P, preferNext bool) {
	g.Status = GRunnable
	atomicAddI64(&s.runnableN, 1)
	if p != nil {
		oh, ot, on := p.pushLocal(g, preferNext)
		if on > 0 {
			s.pushGlobalBatch(oh, ot, on)
		}
		if atomicLoadI64(&s.idleMs) > 0 {
			s.wakeWorker()
		}
		return
	}
	s.pushGlobal(g)
	s.wakeWorker()
}

func (s *Scheduler) pushGlobal(g *G) {
	g.next = nil
	s.mu.lock()
	if s.globalTail == nil {
		s.globalHead = g
	} else {
		s.globalTail.next = g
	}
	s.globalTail = g
	s.globalLen++
	s.mu.unlock()
}

func (s *Scheduler) pushGlobalBatch(head, tail *G, n int) {
	if head == nil || n == 0 {
		return
	}
	tail.next = nil
	s.mu.lock()
	if s.globalTail == nil {
		s.globalHead = head
	} else {
		s.globalTail.next = head
	}
	s.globalTail = tail
	s.globalLen += n
	s.mu.unlock()
}

func (s *Scheduler) popGlobal(p *P) *G {
	s.mu.lock()
	g := s.popGlobalLocked(p)
	s.mu.unlock()
	return g
}

func (s *Scheduler) popGlobalLocked(p *P) *G {
	if s.globalHead == nil {
		return nil
	}
	first := s.globalHead
	s.globalHead = first.next
	if s.globalHead == nil {
		s.globalTail = nil
	}
	first.next = nil
	s.globalLen--

	// Batch-transfer a few additional global Gs to p's local ring to amortize lock.
	if p != nil && s.globalLen > 0 {
		n := s.globalLen/len(s.ps) + 1
		if n > localRunqCap/2 {
			n = localRunqCap / 2
		}
		if n > s.globalLen {
			n = s.globalLen
		}
		var batch [localRunqCap / 2]*G
		for i := 0; i < n; i++ {
			item := s.globalHead
			s.globalHead = item.next
			item.next = nil
			batch[i] = item
			s.globalLen--
		}
		if s.globalHead == nil {
			s.globalTail = nil
		}
		p.mu.lock()
		for i := 0; i < n; i++ {
			if p.tail-p.head < localRunqCap {
				p.ring[p.tail%localRunqCap] = batch[i]
				p.tail++
			} else {
				// Put remainder back if ring filled concurrently.
				batch[i].next = s.globalHead
				s.globalHead = batch[i]
				if s.globalTail == nil {
					s.globalTail = batch[i]
				}
				s.globalLen++
			}
		}
		p.mu.unlock()
	}
	return first
}

func (s *Scheduler) wakeWorker() {
	s.cond.signal()
	if s.hooks.WakeNetpoll != nil {
		s.hooks.WakeNetpoll()
	}
}

// Ready wakes a parked (or parking) goroutine g. Safe to call concurrently from
// any goroutine, worker M, timer, or netpoll callback, even before g has
// finished unwinding its caller chain back to the scheduler.
func (s *Scheduler) Ready(g *G, caller *G) {
	if g == nil {
		return
	}
	old := atomicSwapU32(&g.parkState, parkWoken)
	if old != parked {
		// Either still unwinding (commitPark will observe parkWoken and requeue
		// g itself) or already woken.
		return
	}
	var curP *P
	if caller != nil {
		curP = caller.curP
	}
	s.enqueue(g, curP, true)
}

// commitPark transitions g from parkArmed -> parked after unwinding completes.
// Returns true if g is now parked, or false if Ready() already arrived and g
// must be re-enqueued immediately.
func (s *Scheduler) commitPark(g *G) bool {
	// Write GWaiting before publishing parked so any racing Ready() that
	// observes parked establishes happens-before via the atomic transition.
	g.Status = GWaiting
	if atomicCasU32(&g.parkState, parkArmed, parked) {
		return true
	}
	return false
}

// PreemptAll sets Preempt=1 on every goroutine currently executing on any P.
func (s *Scheduler) PreemptAll() {
	for i := range s.ps {
		if ptr := atomicLoadPtr(&s.ps[i].curG); ptr != nil {
			g := (*G)(ptr)
			atomicStoreU32(&g.Preempt, 1)
		}
	}
}

// RunMain executes mainFn as the main goroutine on up to MaxProcs workers and
// returns once main finishes (matching Go process semantics).
func (s *Scheduler) RunMain(mainFn func(*G) unsafe.Pointer) {
	s.exitOnMain = true
	g := &G{
		ID:      atomicAddU64(&s.goidGen, 1),
		Status:  GRunnable,
		Sched:   s,
		StartFn: mainFn,
		IsMain:  true,
	}
	atomicAddI64(&s.liveGs, 1)
	s.enqueue(g, nil, true)
	s.runWorkers()
}

// RunUntilIdle executes all currently spawned (and transitively spawned)
// goroutines until LiveGoroutines reaches 0 or Stop is called. Ideal for tests.
func (s *Scheduler) RunUntilIdle() {
	s.exitOnMain = false
	s.runWorkers()
}

// Stop signals all worker loops to terminate cleanly.
func (s *Scheduler) Stop() {
	atomicStoreU32(&s.stopped, 1)
	s.mu.lock()
	s.cond.broadcast()
	s.mu.unlock()
	if s.hooks.WakeNetpoll != nil {
		s.hooks.WakeNetpoll()
	}
}

func (s *Scheduler) runWorkers() {
	n := len(s.ps)
	var doneCount int64
	var doneMu osMutex
	var doneCond osCond
	doneMu.init()
	doneCond.init(&doneMu)

	for i := 1; i < n; i++ {
		idx := i
		s.hooks.StartThread(func() {
			s.workerLoop(&s.ps[idx])
			doneMu.lock()
			doneCount++
			if doneCount == int64(n-1) {
				doneCond.broadcast()
			}
			doneMu.unlock()
		})
	}
	s.workerLoop(&s.ps[0])

	if n > 1 {
		doneMu.lock()
		for doneCount < int64(n-1) {
			doneCond.wait(&doneMu)
		}
		doneMu.unlock()
	}
}

func (s *Scheduler) isDone() bool {
	if atomicLoadU32(&s.stopped) != 0 {
		return true
	}
	if s.exitOnMain && atomicLoadU32(&s.mainDone) != 0 {
		return true
	}
	if !s.exitOnMain && atomicLoadI64(&s.liveGs) == 0 {
		return true
	}
	return false
}

func (s *Scheduler) workerLoop(p *P) {
	for {
		if s.isDone() {
			return
		}
		g := s.findRunnable(p)
		if g == nil {
			return
		}
		s.execG(p, g)
	}
}

func (s *Scheduler) findRunnable(p *P) *G {
	for {
		if s.isDone() {
			return nil
		}

		// Periodically check global runq and timers for fairness.
		p.schedTick++
		if p.schedTick%61 == 0 {
			s.fireDueTimers(p)
			if g := s.popGlobal(p); g != nil {
				atomicAddI64(&s.runnableN, -1)
				return g
			}
		}

		// 1. Local runnext / ring.
		if g := p.popLocal(); g != nil {
			atomicAddI64(&s.runnableN, -1)
			return g
		}

		// 2. Global runq.
		if g := s.popGlobal(p); g != nil {
			atomicAddI64(&s.runnableN, -1)
			return g
		}

		// 3. Non-blocking netpoll.
		if s.hooks.Netpoll != nil {
			if readyList := s.hooks.Netpoll(0); readyList != nil {
				return s.injectReadyList(p, readyList)
			}
		}

		// 4. Due timers.
		if s.fireDueTimers(p) > 0 {
			continue
		}

		// 5. Work stealing from random peers.
		n := len(s.ps)
		if n > 1 {
			start := int(p.nextRand() % uint32(n))
			for i := 0; i < n; i++ {
				victim := &s.ps[(start+i)%n]
				if g := p.stealHalf(victim); g != nil {
					atomicAddI64(&s.runnableN, -1)
					return g
				}
			}
		}

		// 6. Idle park until new work, timer deadline, or shutdown.
		s.mu.lock()
		if s.isDone() {
			s.mu.unlock()
			return nil
		}
		if g := s.popGlobalLocked(p); g != nil {
			s.mu.unlock()
			atomicAddI64(&s.runnableN, -1)
			return g
		}
		waitNs := int64(-1)
		if deadline, ok := s.timers.nextDeadline(); ok {
			now := s.hooks.NowNs()
			if deadline <= now {
				s.mu.unlock()
				s.fireDueTimers(p)
				continue
			}
			waitNs = deadline - now
		}
		// Double-check local runqs / runnable count before sleeping so a concurrent
		// local enqueue cannot stall an idle worker.
		if atomicLoadI64(&s.runnableN) > 0 {
			s.mu.unlock()
			continue
		}
		atomicAddI64(&s.idleMs, 1)
		if s.hooks.Netpoll != nil && p.id == 0 {
			s.mu.unlock()
			readyList := s.hooks.Netpoll(waitNs)
			atomicAddI64(&s.idleMs, -1)
			if readyList != nil {
				return s.injectReadyList(p, readyList)
			}
			continue
		}
		s.cond.waitTimeout(&s.mu, waitNs)
		atomicAddI64(&s.idleMs, -1)
		s.mu.unlock()
	}
}

func (s *Scheduler) injectReadyList(p *P, head *G) *G {
	var first *G
	for g := head; g != nil; {
		next := g.next
		g.next = nil
		if first == nil {
			first = g
		} else {
			s.enqueue(g, p, false)
		}
		g = next
	}
	return first
}

func (s *Scheduler) execG(p *P, g *G) {
	g.curP = p
	g.Status = GRunning
	atomicStoreU32(&g.parkState, parkNone)
	atomicStoreU32(&g.Preempt, 0)
	atomicStorePtr(&p.curG, unsafe.Pointer(g))
	if s.hooks.OnBindG != nil {
		s.hooks.OnBindG(g)
	}

	// First activation: run eager-start root function.
	if g.Top == nil && g.StartFn != nil {
		fn := g.StartFn
		g.StartFn = nil
		g.Completed = 0
		g.SuspendHead = nil
		g.SuspendTail = nil
		hdl := fn(g)
		if hdl != nil {
			if g.SuspendHead == nil {
				// Defensive fallback: root returned handle without pushing a Frame.
				g.PushSuspendFrame(&Frame{Handle: hdl})
			}
			g.SpliceSuspended()
		}
	} else {
		// Resume loop: pop innermost frame and resume; if it completes
		// synchronously without suspending again, immediately unwind into its
		// parent frame without round-tripping through the scheduler runq.
		for g.Top != nil {
			frame := g.Top
			g.Top = frame.Parent
			frame.Parent = nil
			g.Completed = 0
			g.SuspendHead = nil
			g.SuspendTail = nil
			s.hooks.Resume(frame.Handle)
			if g.SpliceSuspended() {
				// Re-suspended (either yielded or parked).
				break
			}
			if g.Completed == 0 {
				// Frame did not complete and did not push a new suspend chain;
				// treat as completed to avoid infinite loop.
				break
			}
		}
	}

	if s.hooks.OnBindG != nil {
		s.hooks.OnBindG(nil)
	}
	atomicStorePtr(&p.curG, nil)
	g.curP = nil

	// Check goroutine completion.
	if g.Top == nil {
		if g.Panicking != 0 && g.Goexiting == 0 && s.hooks.UnhandledPanic != nil {
			s.hooks.UnhandledPanic(g)
		}
		g.Arena.Reset(s.hooks.FreeSlab)
		g.Status = GDead
		remaining := atomicAddI64(&s.liveGs, -1)
		if g.IsMain {
			atomicStoreU32(&s.mainDone, 1)
			s.mu.lock()
			s.cond.broadcast()
			s.mu.unlock()
			if s.hooks.WakeNetpoll != nil {
				s.hooks.WakeNetpoll()
			}
		} else if remaining == 0 && !s.exitOnMain {
			s.mu.lock()
			s.cond.broadcast()
			s.mu.unlock()
			if s.hooks.WakeNetpoll != nil {
				s.hooks.WakeNetpoll()
			}
		}
		return
	}

	// Goroutine suspended: yield re-enqueues; park commits two-phase FSM.
	if g.yielded {
		g.yielded = false
		s.enqueue(g, p, false)
		return
	}
	if !s.commitPark(g) {
		s.enqueue(g, p, true)
	}
}
