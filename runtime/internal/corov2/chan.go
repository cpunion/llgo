package corov2

import "unsafe"

// WaitStatus reports the outcome of a completed channel/select waiter.
type WaitStatus uint8

const (
	WaitPending WaitStatus = iota
	WaitClaimed
	WaitRecvOK
	WaitRecvClosed
	WaitSendOK
	WaitSendClosed
)

func (s WaitStatus) RecvOK() bool      { return s == WaitRecvOK || s == WaitSendOK }
func (s WaitStatus) PanicOnWake() bool { return s == WaitSendClosed }

// Waiter is a lightweight goroutine wait record (no OS condvar!). Callers may
// embed Waiter directly in their coroutine frame for zero heap allocation.
type Waiter struct {
	prev *Waiter
	next *Waiter

	G         *G
	Ch        *Chan
	Elem      unsafe.Pointer
	Send      bool
	queued    bool
	Status    WaitStatus
	Sel       *SelectState
	CaseIndex int
}

type waitq struct {
	first *Waiter
	last  *Waiter
}

func (q *waitq) enqueue(w *Waiter) {
	w.prev = q.last
	w.next = nil
	w.queued = true
	if q.last == nil {
		q.first = w
	} else {
		q.last.next = w
	}
	q.last = w
}

func (q *waitq) dequeue() *Waiter {
	w := q.first
	if w != nil {
		q.remove(w)
	}
	return w
}

func (q *waitq) remove(w *Waiter) {
	if !w.queued {
		return
	}
	if w.prev == nil {
		q.first = w.next
	} else {
		w.prev.next = w.next
	}
	if w.next == nil {
		q.last = w.prev
	} else {
		w.next.prev = w.prev
	}
	w.prev = nil
	w.next = nil
	w.queued = false
}

// Chan is a coroutine-native Go channel backed by Scheduler.Ready/ArmPark.
type Chan struct {
	mu       osMutex
	qcount   int
	dataqsiz int
	buf      unsafe.Pointer
	backing  []byte // non-nil only when allocated via Go fallback allocator
	elemsize int
	closed   bool
	recvx    int
	sendx    int
	sendq    waitq
	recvq    waitq
}

// NewChan allocates a channel with element size eltSize and buffer capacity cap.
func NewChan(eltSize, cap int, allocBuf func(uintptr) unsafe.Pointer) *Chan {
	c := &Chan{
		elemsize: eltSize,
		dataqsiz: cap,
	}
	c.mu.init()
	if cap > 0 && eltSize > 0 {
		n := uintptr(eltSize) * uintptr(cap)
		if allocBuf != nil {
			c.buf = allocBuf(n)
		} else {
			c.backing = make([]byte, n)
			c.buf = unsafe.Pointer(&c.backing[0])
		}
	}
	return c
}

func (c *Chan) Len() int {
	if c == nil {
		return 0
	}
	c.mu.lock()
	n := c.qcount
	c.mu.unlock()
	return n
}

func (c *Chan) Cap() int {
	if c == nil {
		return 0
	}
	return c.dataqsiz
}

func (c *Chan) slot(i int) unsafe.Pointer {
	return unsafe.Add(c.buf, uintptr(i*c.elemsize))
}

// SelectState tracks the winning branch of a blocking select.
type SelectState struct {
	claimed uint32 // atomic: 0 -> 1 by winning waiter
	Chosen  int
	Status  WaitStatus
}

func claimWaiter(w *Waiter) bool {
	if w.Sel == nil {
		return true
	}
	if !atomicCasU32(&w.Sel.claimed, 0, 1) {
		return false
	}
	w.Sel.Chosen = w.CaseIndex
	return true
}

func finishWaiter(w *Waiter, status WaitStatus, caller *G) {
	if w.Sel != nil {
		w.Sel.Status = status
	}
	w.Status = status
	if w.G != nil && w.G.Sched != nil {
		w.G.Sched.Ready(w.G, caller)
	}
}

func (c *Chan) trySendLocked(v unsafe.Pointer, caller *G) (ok, closed bool) {
	if c.closed {
		return false, true
	}
	for {
		w := c.recvq.dequeue()
		if w == nil {
			break
		}
		if !claimWaiter(w) {
			continue
		}
		if w.Elem != nil && v != nil && c.elemsize > 0 {
			memCopy(w.Elem, v, uintptr(c.elemsize))
		}
		finishWaiter(w, WaitRecvOK, caller)
		return true, false
	}
	if c.qcount < c.dataqsiz {
		if c.elemsize > 0 && v != nil {
			memCopy(c.slot(c.sendx), v, uintptr(c.elemsize))
		}
		c.sendx++
		if c.sendx == c.dataqsiz {
			c.sendx = 0
		}
		c.qcount++
		return true, false
	}
	return false, false
}

func (c *Chan) tryRecvLocked(dst unsafe.Pointer, caller *G) (recvOK, ok bool) {
	if c.dataqsiz == 0 {
		for {
			w := c.sendq.dequeue()
			if w == nil {
				break
			}
			if !claimWaiter(w) {
				continue
			}
			if dst != nil && w.Elem != nil && c.elemsize > 0 {
				memCopy(dst, w.Elem, uintptr(c.elemsize))
			}
			finishWaiter(w, WaitSendOK, caller)
			return true, true
		}
	} else if c.qcount > 0 {
		if dst != nil && c.elemsize > 0 {
			memCopy(dst, c.slot(c.recvx), uintptr(c.elemsize))
		}
		if c.elemsize > 0 {
			memZero(c.slot(c.recvx), uintptr(c.elemsize))
		}
		c.recvx++
		if c.recvx == c.dataqsiz {
			c.recvx = 0
		}
		c.qcount--
		for c.qcount < c.dataqsiz {
			w := c.sendq.dequeue()
			if w == nil {
				break
			}
			if !claimWaiter(w) {
				continue
			}
			if c.elemsize > 0 && w.Elem != nil {
				memCopy(c.slot(c.sendx), w.Elem, uintptr(c.elemsize))
			}
			c.sendx++
			if c.sendx == c.dataqsiz {
				c.sendx = 0
			}
			c.qcount++
			finishWaiter(w, WaitSendOK, caller)
			break
		}
		return true, true
	}
	if c.closed {
		if dst != nil && c.elemsize > 0 {
			memZero(dst, uintptr(c.elemsize))
		}
		return false, true
	}
	return false, false
}

// TrySend attempts a non-blocking send.
func (c *Chan) TrySend(v unsafe.Pointer, caller *G) (ok, closed bool) {
	if c == nil {
		return false, false
	}
	c.mu.lock()
	ok, closed = c.trySendLocked(v, caller)
	c.mu.unlock()
	return ok, closed
}

// SendStart executes the synchronous part of a blocking send.
// Returns (done=true, closed) if the send completed or hit a closed channel.
// Returns (done=false, closed=false) if g was armed for park and enqueued on
// c.sendq; the caller must immediately suspend its coroutine, and upon resume
// inspect w.Status.PanicOnWake().
func (c *Chan) SendStart(g *G, v unsafe.Pointer, w *Waiter) (done, closed bool) {
	if c == nil {
		g.ArmPark()
		return false, false
	}
	c.mu.lock()
	if ok, isClosed := c.trySendLocked(v, g); ok || isClosed {
		c.mu.unlock()
		return true, isClosed
	}
	*w = Waiter{G: g, Ch: c, Elem: v, Send: true, Status: WaitPending}
	g.ArmPark()
	c.sendq.enqueue(w)
	c.mu.unlock()
	return false, false
}

// TryRecv attempts a non-blocking receive.
func (c *Chan) TryRecv(dst unsafe.Pointer, caller *G) (recvOK, ok bool) {
	if c == nil {
		return false, false
	}
	c.mu.lock()
	recvOK, ok = c.tryRecvLocked(dst, caller)
	c.mu.unlock()
	return recvOK, ok
}

// RecvStart executes the synchronous part of a blocking receive.
// Returns (recvOK, done=true) if completed synchronously; otherwise arms g for
// park and enqueues w on c.recvq (caller must suspend and inspect w.Status.RecvOK()).
func (c *Chan) RecvStart(g *G, dst unsafe.Pointer, w *Waiter) (recvOK, done bool) {
	if c == nil {
		g.ArmPark()
		return false, false
	}
	c.mu.lock()
	if rOK, ok := c.tryRecvLocked(dst, g); ok {
		c.mu.unlock()
		return rOK, true
	}
	*w = Waiter{G: g, Ch: c, Elem: dst, Send: false, Status: WaitPending}
	g.ArmPark()
	c.recvq.enqueue(w)
	c.mu.unlock()
	return false, false
}

// Close closes the channel and wakes all blocked senders (with WaitSendClosed)
// and receivers (with WaitRecvClosed). Returns false if already closed or nil.
func (c *Chan) Close(caller *G) (ok bool, errMsg string) {
	if c == nil {
		return false, "close of nil channel"
	}
	c.mu.lock()
	if c.closed {
		c.mu.unlock()
		return false, "close of closed channel"
	}
	c.closed = true
	for {
		w := c.recvq.dequeue()
		if w == nil {
			break
		}
		if claimWaiter(w) {
			if w.Elem != nil && c.elemsize > 0 {
				memZero(w.Elem, uintptr(c.elemsize))
			}
			finishWaiter(w, WaitRecvClosed, caller)
		}
	}
	for {
		w := c.sendq.dequeue()
		if w == nil {
			break
		}
		if claimWaiter(w) {
			finishWaiter(w, WaitSendClosed, caller)
		}
	}
	c.mu.unlock()
	return true, ""
}

// SelectOp describes one branch of a Go select statement.
type SelectOp struct {
	C    *Chan
	Val  unsafe.Pointer
	Send bool
}

func selectStartIdx(g *G, n int) int {
	if n <= 1 {
		return 0
	}
	var r uint32
	if g != nil && g.curP != nil {
		r = g.curP.nextRand()
	} else if g != nil {
		r = uint32(g.ID*0x9e3779b9) ^ uint32(n)
	}
	return int(r % uint32(n))
}

// SelectTry executes a non-blocking select over ops.
func SelectTry(g *G, ops []SelectOp) (chosen int, recvOK, ok, sendClosed bool) {
	n := len(ops)
	if n == 0 {
		return -1, false, false, false
	}
	start := selectStartIdx(g, n)
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		op := ops[idx]
		if op.C == nil {
			continue
		}
		if op.Send {
			sent, closed := op.C.TrySend(op.Val, g)
			if closed {
				return idx, false, true, true
			}
			if sent {
				return idx, true, true, false
			}
		} else {
			rOK, got := op.C.TryRecv(op.Val, g)
			if got {
				return idx, rOK, true, false
			}
		}
	}
	return -1, false, false, false
}

// SelectStart performs the synchronous poll + multi-channel enqueue for a
// blocking select. Callers supply waiters with len(waiters) >= len(ops) and a
// zero-initialized state (both may live in the caller's coroutine frame).
// If done == false, the caller must suspend its coroutine, then call
// SelectCleanup(waiters[:len(ops)]) upon resume and read state.Chosen / state.Status.
func SelectStart(g *G, ops []SelectOp, state *SelectState, waiters []Waiter) (chosen int, recvOK, done, sendClosed bool) {
	if idx, rOK, ok, closed := SelectTry(g, ops); ok {
		return idx, rOK, true, closed
	}

	// Collect unique non-nil channels sorted by address to prevent lock-order deadlock.
	var uniqueInline [8]*Chan
	unique := uniqueInline[:0]
	for _, op := range ops {
		ch := op.C
		if ch == nil {
			continue
		}
		addr := uintptr(unsafe.Pointer(ch))
		pos := 0
		dup := false
		for pos < len(unique) {
			cur := uintptr(unsafe.Pointer(unique[pos]))
			if cur == addr {
				dup = true
				break
			}
			if cur > addr {
				break
			}
			pos++
		}
		if dup {
			continue
		}
		unique = append(unique, nil)
		copy(unique[pos+1:], unique[pos:])
		unique[pos] = ch
	}
	if len(unique) == 0 {
		// Blocking select with all nil channels blocks forever.
		g.ArmPark()
		return -1, false, false, false
	}

	for _, ch := range unique {
		ch.mu.lock()
	}

	start := selectStartIdx(g, len(ops))
	for i := 0; i < len(ops); i++ {
		idx := (start + i) % len(ops)
		op := ops[idx]
		if op.C == nil {
			continue
		}
		if op.Send {
			sent, closed := op.C.trySendLocked(op.Val, g)
			if closed {
				unlockChans(unique)
				return idx, false, true, true
			}
			if sent {
				unlockChans(unique)
				return idx, true, true, false
			}
		} else {
			rOK, got := op.C.tryRecvLocked(op.Val, g)
			if got {
				unlockChans(unique)
				return idx, rOK, true, false
			}
		}
	}

	*state = SelectState{Chosen: -1}
	g.ArmPark()
	for i := 0; i < len(ops); i++ {
		idx := (start + i) % len(ops)
		op := ops[idx]
		waiters[idx] = Waiter{}
		if op.C == nil {
			continue
		}
		w := &waiters[idx]
		*w = Waiter{
			G:         g,
			Ch:        op.C,
			Elem:      op.Val,
			Send:      op.Send,
			Sel:       state,
			CaseIndex: idx,
		}
		if op.Send {
			op.C.sendq.enqueue(w)
		} else {
			op.C.recvq.enqueue(w)
		}
	}
	unlockChans(unique)
	return -1, false, false, false
}

// SelectCleanup unlinks losing waiters from their channels after a blocking
// select resumes.
func SelectCleanup(waiters []Waiter) {
	for i := range waiters {
		w := &waiters[i]
		if w.Ch == nil {
			continue
		}
		w.Ch.mu.lock()
		if w.Send {
			w.Ch.sendq.remove(w)
		} else {
			w.Ch.recvq.remove(w)
		}
		w.Ch.mu.unlock()
	}
}

func unlockChans(chans []*Chan) {
	for i := len(chans) - 1; i >= 0; i-- {
		chans[i].mu.unlock()
	}
}
