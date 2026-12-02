package corov2

import "unsafe"

const (
	localRunqCap            = 256
	maxRunnextStreak        = 8
	maxRunnextStreakSingleP = 512
	// Prefer a cooperative turn at a loop boundary before the hard limit.
	singlePFairnessThreshold = 128
	maxFreeGPerP             = 128
	gFreeBatch               = 64
	maxGlobalFreeG           = 32768
	goidBatchSize            = 16
)

const (
	shutdownRequested uint32 = 1 << iota
	shutdownMainExited
)

const (
	netpollIdle uint32 = iota
	netpollNonblocking
	netpollBlocking
)

// Hooks connects the pure-Go scheduler core to host OS / LLVM runtime services.
type Hooks struct {
	// Resume invokes llvm.coro.resume(handle). Required for real coroutines.
	Resume func(handle unsafe.Pointer)
	// Destroy invokes llvm.coro.destroy(handle). Optional.
	Destroy func(handle unsafe.Pointer)
	// StartEntry invokes a native coroutine entry trampoline (g, entry, arg) -> hdl
	// without allocating a Go closure per goroutine spawn. Optional.
	StartEntry func(g *G, entry, arg unsafe.Pointer) unsafe.Pointer
	// AllocSlab allocates scanned memory for arena slabs. Nil uses Go make([]byte).
	AllocSlab func(size uintptr) unsafe.Pointer
	// FreeSlab releases an arena slab. Nil leaves reclamation to GC.
	FreeSlab func(ptr unsafe.Pointer)
	// AllocGList returns zeroed, independently allocated objects linked by
	// their first pointer-sized word. Nil uses Go allocation for fresh Gs.
	AllocGList func(size uintptr) unsafe.Pointer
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
	// NetpollHasWaiters reports whether any goroutine is blocked on I/O so the
	// scheduler can skip OS poll syscalls on pure CPU/channel workloads. Optional.
	NetpollHasWaiters func() bool
	// NetpollHasMultiWaiters reports whether more than one goroutine is blocked
	// on I/O, letting non-blocking netpoll wake an idle M for remaining sockets
	// without waking idle Ms on strict 2-goroutine ping-pong. Optional.
	NetpollHasMultiWaiters func() bool
	// OnBindG is invoked right before executing g on a worker M and with nil
	// right after, allowing the host runtime to maintain a TLS current-G slot
	// for Plain functions calling runtime.Panic, go, or NumGoroutine.
	OnBindG func(g *G)
	// OnBindP is invoked with p.id when a worker M acquires exclusive ownership
	// of a P, and with -1 before releasing it (on worker exit or EnterSyscall).
	// Guarantees single-M mutual exclusion for per-P TLS-indexed runtime caches.
	OnBindP func(pid int32)
	// UseDirectHooks enables inline native TLS binding (DirectCurrentG /
	// DirectCurrentPIDPlus1) and direct __llgo_coro_resume calls on LLGO builds,
	// eliminating indirect closure calls in execG and EnterSyscall/ExitSyscall.
	UseDirectHooks bool
}

// P holds per-processor local scheduling state (LIFO runnext + circular runq).
type P struct {
	id            int32
	mu            spinLock
	ringCount     uint32 // atomic: number of Gs in ring (tail - head)
	hasRunnext    uint32 // atomic: 1 if runnext != nil
	runnext       *G
	ring          [localRunqCap]*G
	head          uint32
	tail          uint32
	schedTick     uint32
	runnextStreak uint32
	runnextBudget uint32
	rng           uint32
	curG          unsafe.Pointer // atomic *G currently running on this P
	freeG         *G             // single-M owned free G list (reuses base slab)
	freeGCount    int
	freshG        unsafe.Pointer // single-M owned list of fresh allocator objects
	goidCache     uint64
	goidCacheEnd  uint64
	liveDelta     int64 // atomic: per-P spawn/exit delta (avoids cross-core liveGs ping-pong)

	// Per-P sharded timer heap (eliminates global timerMu contention on multi-P).
	timerMu     spinLock
	timers      timerHeap
	nextTimerNs int64 // atomic: 0 when empty, else earliest deadline (>0)

	// Blocking-syscall retake state (zero-cost fast path via inSyscall/syscallTick).
	inSyscall   uint32 // atomic: 0=normal, 1=inSyscall, 2=retaken by sysmon
	syscallTick uint32 // atomic: bumped on every EnterSyscall
	wantReturn  uint32 // atomic: 1 when syscall M returned and requests P back
	syscallG    *G     // saved curG while P is lent to a compensation M
	retakeMu    osMutex
	retakeCond  osCond

	_pad [64]byte // avoid false sharing between adjacent Ps
}

func (p *P) init(id int32, runnextBudget uint32) {
	p.id = id
	p.runnextBudget = runnextBudget
	p.rng = uint32(id)*0x9e3779b9 + 0x243f6a88
	p.retakeMu.init()
	p.retakeCond.init(&p.retakeMu)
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

func (p *P) allocGoid(s *Scheduler) uint64 {
	if p.goidCache == p.goidCacheEnd {
		end := atomicAddU64(&s.goidGen, goidBatchSize)
		p.goidCache = end - goidBatchSize
		p.goidCacheEnd = end
	}
	p.goidCache++
	return p.goidCache
}

func (p *P) allocG(s *Scheduler) *G {
	if g := p.freeG; g != nil {
		p.freeG = g.next
		g.next = nil
		p.freeGCount--
		return g
	}
	if atomicLoadI64(&s.gFreeN) > 0 {
		s.gFreeMu.lock()
		for i := 0; i < gFreeBatch && s.gFreeHead != nil; i++ {
			g := s.gFreeHead
			s.gFreeHead = g.next
			s.gFreeCount--
			g.next = p.freeG
			p.freeG = g
			p.freeGCount++
		}
		atomicStoreI64(&s.gFreeN, int64(s.gFreeCount))
		s.gFreeMu.unlock()
		if g := p.freeG; g != nil {
			p.freeG = g.next
			g.next = nil
			p.freeGCount--
			return g
		}
	}
	if p.freshG == nil && s.hooks.AllocGList != nil {
		p.freshG = s.hooks.AllocGList(unsafe.Sizeof(G{}))
	}
	var g *G
	if head := p.freshG; head != nil {
		link := (*unsafe.Pointer)(head)
		p.freshG = *link
		*link = nil
		g = (*G)(head)
	} else {
		g = new(G)
	}
	g.Sched = s
	g.InitInlineArena()
	return g
}

func (p *P) freeGToPool(s *Scheduler, g *G) {
	g.ResetArena(true, s.hooks.FreeSlab)
	g.Panicking = 0
	g.Goexiting = 0
	g.Completed = 0
	g.inSyscall = 0
	g.yielded = false
	g.fairYield = false
	g.fairRoot = nil
	g.panicState = nil
	g.HasPanicState = 0
	g.SuspendHead = nil
	g.SuspendTail = nil
	g.StartFn = nil
	g.StartEntry = nil
	g.StartArg = nil
	g.next = p.freeG
	p.freeG = g
	p.freeGCount++

	if p.freeGCount >= maxFreeGPerP {
		// Transfer half to the global free-G pool so producer Ps reuse Gs freed
		// by consumer Ps without hitting GC_malloc.
		var batchHead, batchTail *G
		n := 0
		for n < gFreeBatch && p.freeG != nil {
			item := p.freeG
			p.freeG = item.next
			p.freeGCount--
			item.next = batchHead
			if batchTail == nil {
				batchTail = item
			}
			batchHead = item
			n++
		}
		if batchHead != nil {
			s.gFreeMu.lock()
			if s.gFreeCount < maxGlobalFreeG {
				batchTail.next = s.gFreeHead
				s.gFreeHead = batchHead
				s.gFreeCount += n
				atomicStoreI64(&s.gFreeN, int64(s.gFreeCount))
				s.gFreeMu.unlock()
			} else {
				s.gFreeMu.unlock()
				for cur := batchHead; cur != nil; {
					nxt := cur.next
					cur.next = nil
					cur.ResetArena(false, s.hooks.FreeSlab)
					cur = nxt
				}
			}
		}
	}
}

// pushLocal puts g into p.runnext (moving any displaced runnext into the ring).
// If the ring is full, returns an overflow batch to push to the global runq.
// hadExtra is true if p now holds runnable work beyond just runnext.
func (p *P) pushLocal(g *G, next bool) (overflowHead, overflowTail *G, overflowN int, hadExtra bool) {
	p.mu.lock()
	if next {
		old := p.runnext
		p.runnext = g
		atomicStoreU32(&p.hasRunnext, 1)
		if old == nil {
			hadExtra = p.tail != p.head
			p.mu.unlock()
			return nil, nil, 0, hadExtra
		}
		g = old
	}
	if p.tail-p.head < localRunqCap {
		p.ring[p.tail%localRunqCap] = g
		p.tail++
		atomicStoreU32(&p.ringCount, p.tail-p.head)
		p.mu.unlock()
		return nil, nil, 0, true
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
	atomicStoreU32(&p.ringCount, p.tail-p.head)
	p.mu.unlock()
	return overflowHead, overflowTail, overflowN, true
}

func (p *P) popLocal() *G {
	if atomicLoadU32(&p.hasRunnext) == 0 && atomicLoadU32(&p.ringCount) == 0 {
		return nil
	}
	p.mu.lock()
	hasRing := p.head != p.tail
	if g := p.runnext; g != nil && (!hasRing || p.runnextBudget == 0 || p.runnextStreak < p.runnextBudget) {
		p.runnext = nil
		atomicStoreU32(&p.hasRunnext, 0)
		if hasRing {
			p.runnextStreak++
		} else {
			p.runnextStreak = 0
		}
		p.mu.unlock()
		return g
	}
	if !hasRing {
		p.runnextStreak = 0
		atomicStoreU32(&p.ringCount, 0)
		p.mu.unlock()
		return nil
	}
	p.runnextStreak = 0
	g := p.ring[p.head%localRunqCap]
	p.ring[p.head%localRunqCap] = nil
	p.head++
	atomicStoreU32(&p.ringCount, p.tail-p.head)
	p.mu.unlock()
	return g
}

// stealHalf steals up to half of victim's queued goroutines, returning the
// first one directly and placing the remainder in dst's local ring.
// victim.runnext is only stolen when stealRunNext is true, keeping fast local
// handoffs (e.g. channel ping-pong) cache-hot on the producer's core.
func (p *P) stealHalf(victim *P, stealRunNext bool) *G {
	if victim == p {
		return nil
	}
	if atomicLoadU32(&victim.ringCount) == 0 && (!stealRunNext || atomicLoadU32(&victim.hasRunnext) == 0) {
		return nil
	}
	if !victim.mu.tryLock() {
		return nil
	}
	n := victim.tail - victim.head
	if n == 0 {
		if stealRunNext {
			if g := victim.runnext; g != nil {
				victim.runnext = nil
				atomicStoreU32(&victim.hasRunnext, 0)
				victim.mu.unlock()
				return g
			}
		}
		victim.mu.unlock()
		return nil
	}
	take := n - n/2
	if take == 0 {
		take = 1
	}
	var batch [localRunqCap/2 + 1]*G
	for i := uint32(0); i < take; i++ {
		batch[i] = victim.ring[victim.head%localRunqCap]
		victim.ring[victim.head%localRunqCap] = nil
		victim.head++
	}
	atomicStoreU32(&victim.ringCount, victim.tail-victim.head)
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
		atomicStoreU32(&p.ringCount, p.tail-p.head)
		p.mu.unlock()
	}
	return first
}

// Scheduler is the multi-P work-stealing stackless coroutine scheduler.
type Scheduler struct {
	hooks Hooks
	ps    []P

	mu          osMutex
	cond        osCond
	globalHead  *G
	globalTail  *G
	globalLen   int
	globalCount int64 // atomic mirror of globalLen for lock-free empty check

	gFreeMu    spinLock
	gFreeHead  *G
	gFreeCount int
	gFreeN     int64 // atomic mirror of gFreeCount

	timerRR uint32 // atomic round-robin index for non-G timer callers

	compMu    osMutex
	compCond  osCond
	compQueue []*P
	compIdle  int

	goidGen             uint64 // atomic
	liveGs              int64  // atomic
	multiG              uint32 // atomic: 0 while only main goroutine exists, 1 after first Spawn
	spinningMs          int64  // atomic: workers actively spinning in work-steal loop
	idleMs              int64  // atomic: workers parked on cond/netpoll
	parkedTimerUntil    int64  // atomic: earliest deadline a parked worker will wake for (0=none, maxTimerUntil=indefinite)
	netpollState        uint32 // atomic: an M owns the poller while non-idle
	netpollWaiterMissed uint32 // atomic: a worker slept on cond while another held netpollNonblocking
	pendingWake         uint32 // atomic: remembers wake requests across idle checks
	waking              uint32 // atomic: serializes wakeWorker to avoid thundering herd
	shutdown            uint32 // atomic: shutdownRequested and shutdownMainExited
	exitOnMain          bool   // if true, main returning stops all workers (Go semantics)
	directHooks         bool   // inline native TLS OnBindG/OnBindP + direct Resume
	useDefaultNow       bool   // true when Hooks.NowNs was nil (avoids indirect call)
}

// NewScheduler creates a scheduler with maxProcs processors (minimum 1).
func NewScheduler(maxProcs int, hooks Hooks) *Scheduler {
	if maxProcs < 1 {
		maxProcs = 1
	}
	useDefaultNow := false
	if hooks.NowNs == nil {
		hooks.NowNs = defaultNowNs
		useDefaultNow = true
	}
	if hooks.StartThread == nil {
		hooks.StartThread = defaultStartThread
	}
	s := &Scheduler{
		hooks:         hooks,
		ps:            make([]P, maxProcs),
		directHooks:   hooks.UseDirectHooks,
		useDefaultNow: useDefaultNow,
	}
	s.mu.init()
	s.cond.init(&s.mu)
	s.compMu.init()
	s.compCond.init(&s.compMu)
	budget := uint32(maxRunnextStreak)
	if maxProcs == 1 {
		budget = maxRunnextStreakSingleP
	}
	for i := range s.ps {
		s.ps[i].init(int32(i), budget)
	}
	return s
}

// MaxProcs returns the configured processor count.
func (s *Scheduler) MaxProcs() int {
	return len(s.ps)
}

// LiveGoroutines returns the number of non-dead goroutines.
func (s *Scheduler) LiveGoroutines() int64 {
	total := atomicLoadI64(&s.liveGs)
	for i := range s.ps {
		total += atomicLoadI64(&s.ps[i].liveDelta)
	}
	return total
}

// NowNs returns the scheduler clock in nanoseconds.
func (s *Scheduler) NowNs() int64 {
	if s.useDefaultNow {
		return defaultNowNs()
	}
	return s.hooks.NowNs()
}

// AllocFrame allocates a coroutine frame from g's LIFO arena.
func (s *Scheduler) AllocFrame(g *G, size, align uintptr) unsafe.Pointer {
	if align < 16 {
		align = 16
	}
	total := (size + align + 15) &^ 15
	var raw unsafe.Pointer
	if align <= 16 && g.SlabCur != nil && uintptr(g.SlabCur)+total <= g.SlabEnd {
		raw = g.SlabCur
		g.SlabCur = unsafe.Add(raw, total)
	} else {
		raw = g.AllocFrameSlow(total, align, s.hooks.AllocSlab)
	}
	ptr := unsafe.Add(raw, align)
	*(*uintptr)(unsafe.Add(ptr, -8)) = total
	*(*uintptr)(unsafe.Add(ptr, -16)) = align
	return ptr
}

// FreeFrame releases a coroutine frame back to g's LIFO arena.
func (s *Scheduler) FreeFrame(g *G, ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	total := *(*uintptr)(unsafe.Add(ptr, -8))
	align := *(*uintptr)(unsafe.Add(ptr, -16))
	raw := unsafe.Add(ptr, -int(align))
	g.FreeFrameSlow(raw, total, s.hooks.FreeSlab)
}

// Spawn creates and schedules a new goroutine whose root activation runs fn.
// parent may be nil when spawned from outside a goroutine.
func (s *Scheduler) Spawn(parent *G, fn func(*G) unsafe.Pointer) *G {
	if atomicLoadU32(&s.multiG) == 0 {
		atomicStoreU32(&s.multiG, 1)
	}
	var curP *P
	var parentID uint64
	if parent != nil {
		parentID = parent.ID
		curP = parent.curP
	}
	var g *G
	if curP != nil {
		g = curP.allocG(s)
		g.ID = curP.allocGoid(s)
		atomicAddI64(&curP.liveDelta, 1)
	} else {
		g = &G{Sched: s}
		g.InitInlineArena()
		g.ID = atomicAddU64(&s.goidGen, 1)
		atomicAddI64(&s.liveGs, 1)
	}
	g.ParentID = parentID
	g.Status = GRunnable
	g.StartFn = fn
	g.StartEntry = nil
	g.StartArg = nil
	g.IsMain = false
	s.enqueue(g, curP, true, wakeForSpawn)
	return g
}

// SpawnEntry creates and schedules a new goroutine invoking Hooks.StartEntry
// with (entry, arg), avoiding any Go closure allocation per goroutine spawn.
func (s *Scheduler) SpawnEntry(parent *G, entry, arg unsafe.Pointer) *G {
	if atomicLoadU32(&s.multiG) == 0 {
		atomicStoreU32(&s.multiG, 1)
	}
	var curP *P
	var parentID uint64
	if parent != nil {
		parentID = parent.ID
		curP = parent.curP
	}
	var g *G
	if curP != nil {
		g = curP.allocG(s)
		g.ID = curP.allocGoid(s)
		atomicAddI64(&curP.liveDelta, 1)
	} else {
		g = &G{Sched: s}
		g.InitInlineArena()
		g.ID = atomicAddU64(&s.goidGen, 1)
		atomicAddI64(&s.liveGs, 1)
	}
	g.ParentID = parentID
	g.Status = GRunnable
	g.StartFn = nil
	g.StartEntry = entry
	g.StartArg = arg
	g.IsMain = false
	s.enqueue(g, curP, true, wakeForSpawn)
	return g
}

type enqueueWake uint8

const (
	wakeOnBacklog enqueueWake = iota
	wakeForSpawn
	wakeAlways
	wakeNone
)

func (s *Scheduler) enqueue(g *G, p *P, preferNext bool, wake enqueueWake) {
	g.Status = GRunnable
	if p != nil {
		oh, ot, on, hadExtra := p.pushLocal(g, preferNext)
		if on > 0 {
			s.pushGlobalBatch(oh, ot, on)
		}
		if wake != wakeNone && len(s.ps) > 1 && (hadExtra || wake == wakeAlways) {
			// The idle loop publishes idleMs before rechecking all rings.
			// Newly spawned work is already visible through ringCount.
			if wake != wakeForSpawn {
				atomicStoreU32(&s.pendingWake, 1)
			}
			s.wakeWorker(false)
		}
		return
	}
	s.pushGlobal(g)
	if wake != wakeNone {
		atomicStoreU32(&s.pendingWake, 1)
		s.wakeWorker(true)
	}
}

type wakeBatch struct {
	head, tail *G
	count      int
}

func (b *wakeBatch) add(g *G) {
	if atomicSwapU32(&g.parkState, parkWoken) != parked {
		return
	}
	g.Status = GRunnable
	g.next = nil
	if b.tail == nil {
		b.head = g
	} else {
		b.tail.next = g
	}
	b.tail = g
	b.count++
}

// enqueueWakeBatch publishes a burst of already-woken goroutines. The runner
// keeps its runnext handoff; the burst enters its FIFO and any excess is
// available to the other Ps through one global queue insertion.
func (s *Scheduler) enqueueWakeBatch(p *P, head, tail *G, count int) {
	if count == 0 {
		return
	}
	if count == 1 {
		s.enqueue(head, p, true, wakeOnBacklog)
		return
	}
	origCount := count

	p.mu.lock()
	for head != nil && p.tail-p.head < localRunqCap {
		g := head
		head = g.next
		g.next = nil
		p.ring[p.tail%localRunqCap] = g
		p.tail++
		count--
	}
	atomicStoreU32(&p.ringCount, p.tail-p.head)
	p.mu.unlock()
	if head != nil {
		s.pushGlobalBatch(head, tail, count)
	}
	atomicStoreU32(&s.pendingWake, 1)
	if origCount >= len(s.ps) && len(s.ps) > 1 && atomicLoadI64(&s.idleMs) > 1 {
		s.wakeAllWorkers()
	} else {
		s.wakeWorker(false)
	}
}

func (s *Scheduler) pushGlobal(g *G) int {
	g.next = nil
	s.mu.lock()
	if s.globalTail == nil {
		s.globalHead = g
	} else {
		s.globalTail.next = g
	}
	s.globalTail = g
	s.globalLen++
	n := s.globalLen
	atomicStoreI64(&s.globalCount, int64(n))
	s.mu.unlock()
	return n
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
	atomicStoreI64(&s.globalCount, int64(s.globalLen))
	s.mu.unlock()
}

func (s *Scheduler) popGlobal(p *P) *G {
	if atomicLoadI64(&s.globalCount) == 0 {
		return nil
	}
	s.mu.lock()
	g := s.popGlobalLocked(p)
	s.mu.unlock()
	return g
}

func (s *Scheduler) popGlobalLocked(p *P) *G {
	if s.globalHead == nil {
		atomicStoreI64(&s.globalCount, 0)
		return nil
	}
	first := s.globalHead
	s.globalHead = first.next
	first.next = nil
	s.globalLen--

	// Transfer only the global Gs that fit locally. Keep the remaining
	// entries linked in place so the next worker can take them in order.
	if p != nil && s.globalLen > 0 && atomicLoadU32(&p.ringCount) < localRunqCap {
		p.mu.lock()
		space := int(localRunqCap - (p.tail - p.head))
		n := s.globalLen/len(s.ps) + 1
		if n > localRunqCap/2 {
			n = localRunqCap / 2
		}
		if n > s.globalLen {
			n = s.globalLen
		}
		if n > space {
			n = space
		}
		for i := 0; i < n; i++ {
			item := s.globalHead
			s.globalHead = item.next
			item.next = nil
			p.ring[p.tail%localRunqCap] = item
			p.tail++
		}
		s.globalLen -= n
		atomicStoreU32(&p.ringCount, p.tail-p.head)
		p.mu.unlock()
	}
	if s.globalHead == nil {
		s.globalTail = nil
	}
	atomicStoreI64(&s.globalCount, int64(s.globalLen))
	return first
}

func (s *Scheduler) hasAnyRingWork() bool {
	for i := range s.ps {
		if atomicLoadU32(&s.ps[i].ringCount) != 0 {
			return true
		}
	}
	return false
}

func (s *Scheduler) hasAnyRunnext() bool {
	for i := range s.ps {
		if atomicLoadU32(&s.ps[i].hasRunnext) != 0 {
			return true
		}
	}
	return false
}

// HasIdleWorkers reports whether at least one worker M is currently parked idle.
func (s *Scheduler) HasIdleWorkers() bool {
	return atomicLoadI64(&s.idleMs) > 0
}

// WakeIfRunnext nudges one idle worker if any P holds a runnext goroutine
// that was not consumed quickly (e.g. a producer woke a waiter and stayed CPU-bound).
func (s *Scheduler) WakeIfRunnext() {
	if len(s.ps) <= 1 || atomicLoadI64(&s.idleMs) == 0 {
		return
	}
	if s.hasAnyRunnext() || s.hasAnyRingWork() {
		atomicStoreU32(&s.pendingWake, 1)
		s.wakeWorker(false)
	}
}

// SetNetpollHooks attaches netpoll callbacks after scheduler creation.
func (s *Scheduler) SetNetpollHooks(poll func(int64) *G, wake func(), hasWaiters func() bool) {
	s.hooks.Netpoll = poll
	s.hooks.WakeNetpoll = wake
	s.hooks.NetpollHasWaiters = hasWaiters
}

// SetNetpollMultiWaiters attaches the optional multi-waiter predicate.
func (s *Scheduler) SetNetpollMultiWaiters(fn func() bool) {
	s.hooks.NetpollHasMultiWaiters = fn
}

func (s *Scheduler) wakeBlockingNetpoll() {
	if s.hooks.WakeNetpoll != nil && atomicLoadU32(&s.netpollState) == netpollBlocking {
		s.hooks.WakeNetpoll()
	}
}

// WakeForNetpoll wakes an idle worker M when a goroutine parks on I/O and no
// worker is currently blocking in the OS netpoller.
func (s *Scheduler) WakeForNetpoll() {
	if atomicLoadU32(&s.netpollState) != netpollBlocking && atomicLoadI64(&s.idleMs) > 0 {
		s.wakeWorker(true)
	}
}

const maxTimerUntil = int64(1<<63 - 1)

// wakeForTimer wakes a parked worker or blocking netpoller only when at least
// one worker is sleeping past deadlineNs (or indefinitely). Lowering
// parkedTimerUntil via CAS deduplicates concurrent SetDeadline storms so only
// strictly earlier deadlines contend on s.mu.
func (s *Scheduler) wakeForTimer(deadlineNs int64) {
	if atomicLoadI64(&s.idleMs) == 0 && atomicLoadU32(&s.netpollState) != netpollBlocking {
		return
	}
	for {
		until := atomicLoadI64(&s.parkedTimerUntil)
		if until == 0 || (until != maxTimerUntil && deadlineNs >= until) {
			return
		}
		if atomicCasI64(&s.parkedTimerUntil, until, deadlineNs) {
			break
		}
	}
	s.wakeWorker(true)
}

func (s *Scheduler) updateParkedTimerOnWake() {
	if atomicAddI64(&s.idleMs, -1) == 0 {
		atomicStoreI64(&s.parkedTimerUntil, 0)
		return
	}
	if d := s.earliestTimerNs(); d != 0 {
		atomicStoreI64(&s.parkedTimerUntil, d)
	} else {
		atomicStoreI64(&s.parkedTimerUntil, maxTimerUntil)
	}
}

func (s *Scheduler) wakeWorker(force bool) {
	if !force {
		if atomicLoadI64(&s.idleMs) == 0 || atomicLoadI64(&s.spinningMs) > 0 {
			return
		}
		if !atomicCasU32(&s.waking, 0, 1) {
			return
		}
		s.mu.lock()
		if atomicLoadI64(&s.idleMs) > 0 && atomicLoadI64(&s.spinningMs) == 0 {
			s.cond.signal()
		}
		s.mu.unlock()
		atomicStoreU32(&s.waking, 0)
		s.wakeBlockingNetpoll()
		return
	}
	if atomicLoadI64(&s.idleMs) > 0 {
		s.mu.lock()
		s.cond.signal()
		s.mu.unlock()
	}
	s.wakeBlockingNetpoll()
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
	s.enqueue(g, curP, true, wakeOnBacklog)
}

func (s *Scheduler) readyOnP(g *G, p *P) {
	if g == nil {
		return
	}
	old := atomicSwapU32(&g.parkState, parkWoken)
	if old != parked {
		return
	}
	s.enqueue(g, p, true, wakeOnBacklog)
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
			atomicStoreU32(&g.Preempt, preemptNormal)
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
	g.InitInlineArena()
	atomicAddI64(&s.liveGs, 1)
	s.enqueue(g, nil, true, wakeAlways)
	s.runWorkers()
}

// RunUntilIdle executes all currently spawned (and transitively spawned)
// goroutines until LiveGoroutines reaches 0 or Stop is called. Ideal for tests.
func (s *Scheduler) RunUntilIdle() {
	s.exitOnMain = false
	s.runWorkers()
}

// EnterSyscall marks the current goroutine's P as executing a potentially
// blocking OS syscall. Fast path is a single tick increment and atomic store
// with zero locks or syscalls.
func (s *Scheduler) EnterSyscall(g *G) {
	if g == nil || g.curP == nil || g.inSyscall != 0 {
		return
	}
	if atomicLoadU32(&s.multiG) == 0 {
		return
	}
	p := g.curP
	if atomicLoadU32(&p.inSyscall) != 0 {
		// P is already borrowed by a compensation M; do not claim ownership.
		return
	}
	g.inSyscall = 1
	if s.directHooks {
		directBindP(-1)
	} else if s.hooks.OnBindP != nil {
		s.hooks.OnBindP(-1)
	}
	p.syscallTick++
	atomicStoreU32(&p.inSyscall, 1)
}

// ExitSyscall clears the P's syscall state. If sysmon retoke P for a
// compensation M while the syscall was blocked, ExitSyscall requests P back
// and waits for handoff before returning to Go code.
func (s *Scheduler) ExitSyscall(g *G) {
	if g == nil || g.inSyscall == 0 {
		return
	}
	g.inSyscall = 0
	p := g.curP
	if p == nil {
		return
	}
	if atomicCasU32(&p.inSyscall, 1, 0) {
		if s.directHooks {
			directBindP(p.id)
		} else if s.hooks.OnBindP != nil {
			s.hooks.OnBindP(p.id)
		}
		return
	}
	if atomicLoadU32(&p.inSyscall) == 0 {
		if s.directHooks {
			directBindP(p.id)
		} else if s.hooks.OnBindP != nil {
			s.hooks.OnBindP(p.id)
		}
		return
	}
	p.retakeMu.lock()
	atomicStoreU32(&p.wantReturn, 1)
	s.wakeAllWorkers()
	for atomicLoadU32(&p.inSyscall) != 0 {
		p.retakeCond.wait(&p.retakeMu)
	}
	p.retakeMu.unlock()
	if s.directHooks {
		directBindP(p.id)
	} else if s.hooks.OnBindP != nil {
		s.hooks.OnBindP(p.id)
	}
}

// EnterSyscallDirect enters syscall state for the currently bound TLS G
// without invoking __llgo_coro_bind_p, returning (g, entered) so runtime
// syscall wrappers can update their own TLS PID slot directly.
func (s *Scheduler) EnterSyscallDirect() (*G, bool) {
	g := directCurrentGP()
	if g == nil || g.curP == nil || g.inSyscall != 0 {
		return nil, false
	}
	if atomicLoadU32(&s.multiG) == 0 {
		return nil, false
	}
	p := g.curP
	if atomicLoadU32(&p.inSyscall) != 0 {
		return nil, false
	}
	g.inSyscall = 1
	p.syscallTick++
	atomicStoreU32(&p.inSyscall, 1)
	return g, true
}

// ExitSyscallDirect clears syscall state for g without invoking
// __llgo_coro_bind_p, returning the bound P's id (>=0) or -1 if none.
func (s *Scheduler) ExitSyscallDirect(g *G) int32 {
	if g == nil || g.inSyscall == 0 {
		return -1
	}
	g.inSyscall = 0
	p := g.curP
	if p == nil {
		return -1
	}
	if atomicCasU32(&p.inSyscall, 1, 0) {
		return p.id
	}
	return s.exitSyscallRetakeWait(p)
}

//go:noinline
func (s *Scheduler) exitSyscallRetakeWait(p *P) int32 {
	if atomicLoadU32(&p.inSyscall) == 0 {
		return p.id
	}
	p.retakeMu.lock()
	atomicStoreU32(&p.wantReturn, 1)
	s.wakeAllWorkers()
	for atomicLoadU32(&p.inSyscall) != 0 {
		p.retakeCond.wait(&p.retakeMu)
	}
	p.retakeMu.unlock()
	return p.id
}

func (s *Scheduler) wakeAllWorkers() {
	s.mu.lock()
	s.cond.broadcast()
	s.mu.unlock()
	s.wakeBlockingNetpoll()
}

func (s *Scheduler) hasRetakeReason(p *P) bool {
	if atomicLoadU32(&p.hasRunnext) != 0 || atomicLoadU32(&p.ringCount) != 0 {
		return true
	}
	if atomicLoadI64(&s.globalCount) > 0 || s.hasAnyTimers() {
		return true
	}
	if s.hooks.NetpollHasWaiters != nil && s.hooks.NetpollHasWaiters() {
		return true
	}
	return s.hasAnyRingWork() || s.hasAnyRunnext()
}

// RetakeSyscalls inspects all Ps for blocking syscalls that have remained
// inside the same EnterSyscall across multiple sysmon ticks and hands them off
// to pooled compensation Ms. Returns true only when a P appears stuck across
// ticks (same syscallTick seen again) so rapid non-blocking I/O does not keep
// sysmon pinned at its 20us minimum sleep interval.
func (s *Scheduler) RetakeSyscalls(lastTicks, sameCount []uint32) bool {
	return s.RetakeSyscallsStep(lastTicks, sameCount, 20)
}

// RetakeSyscallsStep inspects all Ps for blocking syscalls that have remained
// on the same syscallTick for at least 500 us of cumulative sysmon elapsed
// time (stepUs per call). It returns true when at least one P is currently
// stuck on the same syscallTick across checks so sysmon can back off
// exponentially (20 -> 40 -> 80 -> 160 -> 200 us) instead of waking every 20 us
// for 25 ticks, while fast advancing non-blocking syscalls never wake sysmon.
func (s *Scheduler) RetakeSyscallsStep(lastTicks, stuckUs []uint32, stepUs uint32) bool {
	if stepUs == 0 {
		stepUs = 20
	}
	anyStuck := false
	for i := range s.ps {
		p := &s.ps[i]
		if atomicLoadU32(&p.inSyscall) != 1 {
			if i < len(stuckUs) {
				stuckUs[i] = 0
			}
			continue
		}
		tick := atomicLoadU32(&p.syscallTick)
		if i < len(lastTicks) && tick != lastTicks[i] {
			lastTicks[i] = tick
			if i < len(stuckUs) {
				stuckUs[i] = 1
			}
			continue
		}
		anyStuck = true
		if i < len(stuckUs) {
			// Cap single-tick credit at 250 us so a lone wakeup from an idle
			// 2 ms sleep (e.g. straddling a GC STW pause or brief OS preemption)
			// cannot falsely retake P without confirming the syscall is still
			// stuck on a follow-up short check.
			credit := stepUs
			if credit > 250 {
				credit = 250
			}
			stuckUs[i] += credit
			// Wait ~500us of cumulative stuck time before dispatching a
			// compensation M: still 20x faster than Go's 10ms sysmon retake
			// for genuinely blocked syscalls while avoiding false retakes on
			// brief non-blocking socket read/write kernel stalls.
			if stuckUs[i] < 500 {
				continue
			}
		}
		if !s.hasRetakeReason(p) {
			continue
		}
		if atomicCasU32(&p.inSyscall, 1, 2) {
			if i < len(stuckUs) {
				stuckUs[i] = 0
			}
			p.syscallG = (*G)(atomicLoadPtr(&p.curG))
			atomicStorePtr(&p.curG, nil)
			s.dispatchCompP(p)
		}
	}
	return anyStuck
}

func (s *Scheduler) dispatchCompP(p *P) {
	s.compMu.lock()
	s.compQueue = append(s.compQueue, p)
	if s.compIdle > 0 {
		s.compCond.signal()
		s.compMu.unlock()
		return
	}
	s.compMu.unlock()
	s.hooks.StartThread(s.compWorkerLoop)
}

func (s *Scheduler) compWorkerLoop() {
	for {
		s.compMu.lock()
		for len(s.compQueue) == 0 && !s.isDone() {
			s.compIdle++
			s.compCond.wait(&s.compMu)
			s.compIdle--
		}
		if len(s.compQueue) == 0 {
			s.compMu.unlock()
			return
		}
		p := s.compQueue[0]
		s.compQueue[0] = nil
		s.compQueue = s.compQueue[1:]
		s.compMu.unlock()

		s.workerLoop(p, true)

		p.retakeMu.lock()
		atomicStorePtr(&p.curG, unsafe.Pointer(p.syscallG))
		p.syscallG = nil
		atomicStoreU32(&p.wantReturn, 0)
		atomicStoreU32(&p.inSyscall, 0)
		p.retakeCond.broadcast()
		p.retakeMu.unlock()
	}
}

// Stop signals all worker loops to terminate cleanly.
func (s *Scheduler) Stop() {
	atomicOrU32(&s.shutdown, shutdownRequested)
	s.PreemptAll()
	s.mu.lock()
	s.cond.broadcast()
	s.mu.unlock()
	s.compMu.lock()
	s.compCond.broadcast()
	s.compMu.unlock()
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
			s.workerLoop(&s.ps[idx], false)
			doneMu.lock()
			doneCount++
			if doneCount == int64(n-1) {
				doneCond.broadcast()
			}
			doneMu.unlock()
		})
	}
	s.workerLoop(&s.ps[0], false)

	if n > 1 {
		doneMu.lock()
		for doneCount < int64(n-1) {
			doneCond.wait(&doneMu)
		}
		doneMu.unlock()
	}
}

// IsDone reports whether the scheduler has entered shutdown.
func (s *Scheduler) IsDone() bool {
	return s.isDone()
}

//go:noinline
func (s *Scheduler) isDoneSlow() bool {
	return s.LiveGoroutines() == 0
}

func (s *Scheduler) isDone() bool {
	flags := atomicLoadU32(&s.shutdown)
	if s.exitOnMain {
		return flags != 0
	}
	return flags&shutdownRequested != 0 || s.isDoneSlow()
}

func (s *Scheduler) workerLoop(p *P, isComp bool) {
	var gSlot *uintptr
	if s.directHooks {
		directBindP(p.id)
		gSlot = directCurrentGSlot()
	} else if s.hooks.OnBindP != nil {
		s.hooks.OnBindP(p.id)
	}
	for {
		g := s.findRunnable(p, isComp)
		if g == nil {
			if s.directHooks {
				directBindP(-1)
			} else if s.hooks.OnBindP != nil {
				s.hooks.OnBindP(-1)
			}
			return
		}
		s.execG(p, g, gSlot)
	}
}

func (s *Scheduler) findRunnable(p *P, isComp bool) *G {
	if s.isDone() || (isComp && atomicLoadU32(&p.wantReturn) != 0) {
		return nil
	}
	p.schedTick++
	if p.schedTick%61 != 0 {
		if g := p.popLocal(); g != nil {
			return g
		}
	} else {
		s.fireDueTimers(p, (p.schedTick/61)&3 == 0)
		if g := s.popGlobal(p); g != nil {
			return g
		}
		if g := p.popLocal(); g != nil {
			return g
		}
	}
	return s.findRunnableSlow(p, isComp)
}

//go:noinline
func (s *Scheduler) findRunnableSlow(p *P, isComp bool) *G {
	firstIter := true
	for {
		if !firstIter {
			if s.isDone() || (isComp && atomicLoadU32(&p.wantReturn) != 0) {
				return nil
			}
			// Periodically check global runq and timers for fairness.
			p.schedTick++
			if p.schedTick%61 == 0 {
				s.fireDueTimers(p, (p.schedTick/61)&3 == 0)
				if g := s.popGlobal(p); g != nil {
					return g
				}
			}
			// 1. Local runnext / ring.
			if g := p.popLocal(); g != nil {
				return g
			}
		}
		firstIter = false

		// 2. Global runq.
		if g := s.popGlobal(p); g != nil {
			return g
		}

		// 2b. Fast single-pass work steal before non-blocking netpoll: when
		// another P just injected a batch of ready I/O goroutines into its
		// local ring, stealing in memory avoids redundant kevent(0)/epoll_wait(0)
		// syscalls and kernel kq lock contention across Ps.
		n := len(s.ps)
		if n > 1 {
			start := int(p.nextRand() % uint32(n))
			for i := 0; i < n; i++ {
				victim := &s.ps[(start+i)%n]
				if victim == p {
					continue
				}
				if g := p.stealHalf(victim, false); g != nil {
					return g
				}
			}
		}

		// 3. Non-blocking netpoll (skipped completely when no I/O waiters exist).
		if s.hooks.Netpoll != nil && (s.hooks.NetpollHasWaiters == nil || s.hooks.NetpollHasWaiters()) {
			if atomicCasU32(&s.netpollState, netpollIdle, netpollNonblocking) {
				readyList := s.hooks.Netpoll(0)
				atomicStoreU32(&s.netpollState, netpollIdle)
				if readyList != nil {
					needWake := false
					if atomicLoadI64(&s.idleMs) > 0 {
						missed := atomicSwapU32(&s.netpollWaiterMissed, 0) != 0
						if (missed && (s.hooks.NetpollHasWaiters == nil || s.hooks.NetpollHasWaiters())) ||
							(s.hooks.NetpollHasMultiWaiters != nil && s.hooks.NetpollHasMultiWaiters()) {
							needWake = true
						}
					}
					return s.injectReadyList(p, readyList, needWake)
				}
				if atomicSwapU32(&s.netpollWaiterMissed, 0) != 0 && atomicLoadI64(&s.idleMs) > 0 && (s.hooks.NetpollHasWaiters == nil || s.hooks.NetpollHasWaiters()) {
					s.wakeWorker(false)
				}
			}
		}

		// 4. Due timers across local and peer Ps.
		if s.fireDueTimers(p, true) > 0 {
			continue
		}

		// 5. Work stealing from random peers with bounded spinning to absorb
		// short channel handoffs without kernel condvar wakeups.
		if n > 1 {
			atomicStoreU32(&s.pendingWake, 0)
			spinning := false
			maxSpin := int64(n / 2)
			if maxSpin < 1 {
				maxSpin = 1
			}
			if atomicLoadI64(&s.spinningMs) < maxSpin {
				atomicAddI64(&s.spinningMs, 1)
				spinning = true
			}
			for try := 0; try < 4; try++ {
				if s.isDone() {
					if spinning {
						atomicAddI64(&s.spinningMs, -1)
					}
					return nil
				}
				if g := p.popLocal(); g != nil {
					if spinning {
						atomicAddI64(&s.spinningMs, -1)
					}
					return g
				}
				if g := s.popGlobal(p); g != nil {
					if spinning {
						atomicAddI64(&s.spinningMs, -1)
					}
					return g
				}
				stealRunNext := try == 3
				start := int(p.nextRand() % uint32(n))
				for i := 0; i < n; i++ {
					victim := &s.ps[(start+i)%n]
					if g := p.stealHalf(victim, stealRunNext); g != nil {
						if spinning {
							atomicAddI64(&s.spinningMs, -1)
							if atomicLoadU32(&p.ringCount) != 0 || atomicLoadI64(&s.globalCount) > 0 {
								s.wakeWorker(false)
							}
						}
						return g
					}
				}
			}
			if spinning {
				atomicAddI64(&s.spinningMs, -1)
			}
		}

		// 6. Idle park until new work, timer deadline, or shutdown.
		s.mu.lock()
		atomicAddI64(&s.idleMs, 1)
		if s.isDone() || (isComp && atomicLoadU32(&p.wantReturn) != 0) {
			atomicAddI64(&s.idleMs, -1)
			s.mu.unlock()
			return nil
		}
		if g := s.popGlobalLocked(p); g != nil {
			atomicAddI64(&s.idleMs, -1)
			s.mu.unlock()
			return g
		}
		waitNs := int64(-1)
		deadline := s.earliestTimerNs()
		if deadline != 0 {
			now := s.hooks.NowNs()
			if deadline <= now {
				atomicAddI64(&s.idleMs, -1)
				s.mu.unlock()
				s.fireDueTimers(p, true)
				continue
			}
			waitNs = deadline - now
		}
		// Publish parkedTimerUntil before re-checking earliestTimerNs (Dekker
		// barrier with wakeForTimer) so a racing earlier timer never misses.
		parkUntil := maxTimerUntil
		if deadline > 0 {
			parkUntil = deadline
		}
		if cur := atomicLoadI64(&s.parkedTimerUntil); cur == 0 || parkUntil < cur {
			atomicStoreI64(&s.parkedTimerUntil, parkUntil)
		}
		if d2 := s.earliestTimerNs(); d2 != 0 && d2 < parkUntil {
			s.updateParkedTimerOnWake()
			s.mu.unlock()
			continue
		}
		// Re-check local rings and pending explicit wakes after publishing idleMs
		// so a concurrent Spawn/overflow can never miss a sleeping worker, while
		// pure single-core runnext handoffs let idle workers stay peacefully asleep.
		if s.hasAnyRingWork() || atomicSwapU32(&s.pendingWake, 0) != 0 {
			s.updateParkedTimerOnWake()
			s.mu.unlock()
			continue
		}
		// Claim blocking poll ownership under mu, after rechecking queued
		// work and timers. A concurrent wake can now interrupt this poll.
		if s.hooks.Netpoll != nil && (s.hooks.NetpollHasWaiters == nil || s.hooks.NetpollHasWaiters()) {
			if atomicCasU32(&s.netpollState, netpollIdle, netpollBlocking) {
				atomicStoreU32(&s.netpollWaiterMissed, 0)
				s.mu.unlock()
				readyList := s.hooks.Netpoll(waitNs)
				atomicStoreU32(&s.netpollState, netpollIdle)
				s.updateParkedTimerOnWake()
				if readyList != nil {
					return s.injectReadyList(p, readyList, false)
				}
				continue
			}
			// Another M currently owns netpollNonblocking. Publish that we
			// missed blocking poll ownership (Dekker with netpollState->Idle)
			// so the non-blocking poller wakes us if it returns while waiters remain.
			if atomicLoadU32(&s.netpollState) == netpollNonblocking {
				atomicStoreU32(&s.netpollWaiterMissed, 1)
				if atomicCasU32(&s.netpollState, netpollIdle, netpollBlocking) {
					atomicStoreU32(&s.netpollWaiterMissed, 0)
					s.mu.unlock()
					readyList := s.hooks.Netpoll(waitNs)
					atomicStoreU32(&s.netpollState, netpollIdle)
					s.updateParkedTimerOnWake()
					if readyList != nil {
						return s.injectReadyList(p, readyList, false)
					}
					continue
				}
			}
		}
		s.cond.waitTimeout(&s.mu, waitNs)
		s.updateParkedTimerOnWake()
		s.mu.unlock()
	}
}

func (s *Scheduler) injectReadyList(p *P, head *G, forceWake bool) *G {
	var first *G
	extra := 0
	for g := head; g != nil; {
		next := g.next
		g.next = nil
		if first == nil {
			first = g
		} else {
			s.enqueue(g, p, false, wakeNone)
			extra++
		}
		g = next
	}
	if len(s.ps) > 1 && (extra > 0 || forceWake) {
		atomicStoreU32(&s.pendingWake, 1)
		s.wakeWorker(false)
	}
	return first
}

// fairRootFrame finds the outermost Go frame beneath any synthetic go wrapper.
func fairRootFrame(top *Frame) *Frame {
	var root *Frame
	for frame := top; frame != nil; frame = frame.Parent {
		if frame.Desc == nil {
			continue
		}
		const wrapper = "._llgo_coro_go$"
		name := frame.Desc.Name
		synthetic := false
		for i := 0; i+len(wrapper) <= len(name); i++ {
			if name[i:i+len(wrapper)] == wrapper {
				synthetic = true
				break
			}
		}
		if !synthetic {
			root = frame
		}
	}
	return root
}

func (s *Scheduler) execG(p *P, g *G, gSlot *uintptr) {
	g.curP = p
	g.Status = GRunning
	if atomicLoadU32(&g.parkState) != parkNone {
		atomicStoreU32(&g.parkState, parkNone)
	}
	if atomicLoadU32(&g.Preempt) != 0 {
		atomicStoreU32(&g.Preempt, 0)
	}
	atomicStorePtr(&p.curG, unsafe.Pointer(g))
	if s.isDone() {
		// Dekker barrier with shutdown + PreemptAll: if shutdown started
		// before p.curG was visible to PreemptAll (or while Preempt was being
		// cleared above), abort before starting/resuming g.
		atomicStorePtr(&p.curG, nil)
		g.curP = nil
		return
	}
	if gSlot != nil {
		*gSlot = uintptr(unsafe.Pointer(g))
	} else if s.directHooks {
		directBindG(g)
	} else if s.hooks.OnBindG != nil {
		s.hooks.OnBindG(g)
	}
	if p.runnextBudget == maxRunnextStreakSingleP && p.runnextStreak >= singlePFairnessThreshold {
		if root := fairRootFrame(g.Top); root != nil && atomicCasU32(&g.Preempt, 0, preemptFair) {
			g.fairRoot = root
		}
	}

	// Resume loop (hot path: g.Top != nil): pop innermost frame and resume;
	// if it completes synchronously without suspending again, immediately
	// unwind into its parent frame without round-tripping through the runq.
	if g.Top != nil {
		for {
			frame := g.Top
			g.Top = frame.Parent
			frame.Parent = nil
			g.Completed = 0
			g.SuspendHead = nil
			g.SuspendTail = nil
			if s.directHooks {
				directResume(frame.Handle)
			} else {
				s.hooks.Resume(frame.Handle)
			}
			if g.SpliceSuspended() {
				// Re-suspended (either yielded or parked).
				break
			}
			if g.Completed == 0 || g.Top == nil || s.isDone() {
				break
			}
		}
	} else if g.StartEntry != nil || g.StartFn != nil {
		// First activation: run eager-start root function.
		g.Completed = 0
		g.SuspendHead = nil
		g.SuspendTail = nil
		var hdl unsafe.Pointer
		if g.StartEntry != nil {
			entry := g.StartEntry
			arg := g.StartArg
			g.StartEntry = nil
			g.StartArg = nil
			hdl = s.hooks.StartEntry(g, entry, arg)
		} else {
			fn := g.StartFn
			g.StartFn = nil
			hdl = fn(g)
		}
		if hdl != nil {
			if g.SuspendHead == nil {
				// Defensive fallback: root returned handle without pushing a Frame.
				g.PushSuspendFrame(&Frame{Handle: hdl})
			}
			g.SpliceSuspended()
		}
	}

	if g.fairRoot != nil {
		g.fairRoot = nil
	}
	if gSlot != nil {
		*gSlot = 0
	} else if s.directHooks {
		directBindG(nil)
	} else if s.hooks.OnBindG != nil {
		s.hooks.OnBindG(nil)
	}
	atomicStorePtr(&p.curG, nil)
	g.curP = nil

	// Check goroutine completion.
	if g.Top == nil {
		s.completeG(p, g)
		return
	}

	// Goroutine suspended: yielded/preempted Gs go to global runq (matching Go's
	// gopreempt_m / Gosched) so queued workers drain fairly and recycle Gs.
	if g.yielded {
		s.finishYieldG(p, g)
		return
	}
	if !s.commitPark(g) {
		s.enqueue(g, p, true, wakeOnBacklog)
	}
}

//go:noinline
func (s *Scheduler) completeG(p *P, g *G) {
	if g.Panicking != 0 && g.Goexiting == 0 && s.hooks.UnhandledPanic != nil {
		s.hooks.UnhandledPanic(g)
	}
	isMain := g.IsMain
	g.Status = GDead
	atomicAddI64(&p.liveDelta, -1)
	if isMain {
		g.ResetArena(false, s.hooks.FreeSlab)
		atomicOrU32(&s.shutdown, shutdownMainExited)
		s.PreemptAll()
		s.mu.lock()
		s.cond.broadcast()
		s.mu.unlock()
		s.compMu.lock()
		s.compCond.broadcast()
		s.compMu.unlock()
		if s.hooks.WakeNetpoll != nil {
			s.hooks.WakeNetpoll()
		}
		return
	}
	if !s.exitOnMain && s.LiveGoroutines() == 0 {
		s.mu.lock()
		s.cond.broadcast()
		s.mu.unlock()
		s.compMu.lock()
		s.compCond.broadcast()
		s.compMu.unlock()
		if s.hooks.WakeNetpoll != nil {
			s.hooks.WakeNetpoll()
		}
	}
	p.freeGToPool(s, g)
}

//go:noinline
func (s *Scheduler) finishYieldG(p *P, g *G) {
	g.yielded = false
	if g.fairYield {
		// The suspension completed a local handoff. Put this G behind
		// the queued work on the same P.
		g.fairYield = false
		s.enqueue(g, p, false, wakeOnBacklog)
		return
	}
	// A preempted CPU-bound G can otherwise keep getting picked from
	// the global queue before the worker reaches its timer check.
	if atomicLoadI64(&p.nextTimerNs) != 0 && !s.isDone() {
		s.fireDueTimers(p, false)
	}
	g.Status = GRunnable
	n := s.pushGlobal(g)
	if len(s.ps) > 1 && (n > 1 || atomicLoadU32(&p.ringCount) > 0 || atomicLoadU32(&p.hasRunnext) != 0) {
		atomicStoreU32(&s.pendingWake, 1)
		s.wakeWorker(false)
	}
}
