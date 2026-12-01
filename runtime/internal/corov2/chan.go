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
	first unsafe.Pointer // atomic *Waiter for lock-free empty checks in TrySend/TryRecv
	last  *Waiter
}

func (q *waitq) enqueue(w *Waiter) {
	w.prev = q.last
	w.next = nil
	w.queued = true
	if q.last == nil {
		atomicStorePtr(&q.first, unsafe.Pointer(w))
	} else {
		q.last.next = w
	}
	q.last = w
}

func (q *waitq) dequeue() *Waiter {
	w := (*Waiter)(q.first)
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
		atomicStorePtr(&q.first, unsafe.Pointer(w.next))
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
	mu       spinLock
	closed   uint32  // atomic: 0=open, 1=closed (monotonic)
	qcount   uintptr // atomic count of elements currently in buffer
	dataqsiz int
	buf      unsafe.Pointer
	elemsize int
	recvx    int
	sendx    int
	sendq    waitq
	recvq    waitq
}

// InitChan initializes a pre-allocated zeroed Chan with optional backing buffer.
func InitChan(c *Chan, eltSize, cap int, buf unsafe.Pointer) {
	c.elemsize = eltSize
	c.dataqsiz = cap
	c.buf = buf
}

// NewChan allocates a channel with element size eltSize and buffer capacity cap.
func NewChan(eltSize, cap int, allocBuf func(uintptr) unsafe.Pointer) *Chan {
	c := &Chan{
		elemsize: eltSize,
		dataqsiz: cap,
	}
	if cap > 0 && eltSize > 0 {
		n := uintptr(eltSize) * uintptr(cap)
		if allocBuf != nil {
			c.buf = allocBuf(n)
		} else {
			backing := make([]byte, n)
			c.buf = unsafe.Pointer(&backing[0])
		}
	}
	return c
}

func (c *Chan) Len() int {
	if c == nil {
		return 0
	}
	return int(atomicLoadUptr(&c.qcount))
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

func finishClosedWaiter(w *Waiter, status WaitStatus, caller *G, local *P, wakes *wakeBatch) {
	g := w.G
	if local == nil || g == nil || g.Sched != caller.Sched {
		finishWaiter(w, status, caller)
		return
	}
	if w.Sel != nil {
		w.Sel.Status = status
	}
	w.Status = status
	wakes.add(g)
}

func (c *Chan) trySendLocked(v unsafe.Pointer, caller *G) (ok, closed bool) {
	if c.closed != 0 {
		return false, true
	}
	es := c.elemsize
	for {
		w := c.recvq.dequeue()
		if w == nil {
			break
		}
		if !claimWaiter(w) {
			continue
		}
		if es == 8 {
			*(*uint64)(w.Elem) = *(*uint64)(v)
		} else if es > 0 {
			copyElem(w.Elem, v, es)
		}
		finishWaiter(w, WaitRecvOK, caller)
		return true, false
	}
	if int(c.qcount) < c.dataqsiz {
		if es == 8 {
			*(*uint64)(unsafe.Add(c.buf, uintptr(c.sendx)*8)) = *(*uint64)(v)
		} else if es > 0 {
			copyElem(c.slot(c.sendx), v, es)
		}
		c.sendx++
		if c.sendx == c.dataqsiz {
			c.sendx = 0
		}
		atomicStoreUptr(&c.qcount, c.qcount+1)
		return true, false
	}
	return false, false
}

func (c *Chan) tryRecvLocked(dst unsafe.Pointer, caller *G) (recvOK, ok bool) {
	es := c.elemsize
	if c.dataqsiz == 0 {
		for {
			w := c.sendq.dequeue()
			if w == nil {
				break
			}
			if !claimWaiter(w) {
				continue
			}
			if es == 8 {
				*(*uint64)(dst) = *(*uint64)(w.Elem)
			} else if es > 0 {
				copyElem(dst, w.Elem, es)
			}
			finishWaiter(w, WaitSendOK, caller)
			return true, true
		}
	} else if c.qcount > 0 {
		if es == 8 {
			slot := unsafe.Add(c.buf, uintptr(c.recvx)*8)
			*(*uint64)(dst) = *(*uint64)(slot)
			*(*uint64)(slot) = 0
		} else if es > 0 {
			slot := c.slot(c.recvx)
			copyElem(dst, slot, es)
			zeroElem(slot, es)
		}
		c.recvx++
		if c.recvx == c.dataqsiz {
			c.recvx = 0
		}
		qc := c.qcount - 1
		for int(qc) < c.dataqsiz {
			w := c.sendq.dequeue()
			if w == nil {
				break
			}
			if !claimWaiter(w) {
				continue
			}
			if es == 8 {
				*(*uint64)(unsafe.Add(c.buf, uintptr(c.sendx)*8)) = *(*uint64)(w.Elem)
			} else if es > 0 {
				copyElem(c.slot(c.sendx), w.Elem, es)
			}
			c.sendx++
			if c.sendx == c.dataqsiz {
				c.sendx = 0
			}
			qc++
			finishWaiter(w, WaitSendOK, caller)
			break
		}
		atomicStoreUptr(&c.qcount, qc)
		return true, true
	}
	if c.closed != 0 {
		if es == 8 {
			*(*uint64)(dst) = 0
		} else if es > 0 {
			zeroElem(dst, es)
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
	// Lock-free fast path for full/unbuffered non-blocking send (matches Go runtime).
	if atomicLoadU32(&c.closed) == 0 {
		if c.dataqsiz == 0 {
			if atomicLoadPtr(&c.recvq.first) == nil {
				return false, false
			}
		} else if int(atomicLoadUptr(&c.qcount)) == c.dataqsiz {
			return false, false
		}
	}
	c.mu.lockChan()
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
	// Fast path for buffered send when no second goroutine has ever spawned.
	if g != nil && g.Sched != nil && atomicLoadU32(&g.Sched.multiG) == 0 {
		if c.closed == 0 && c.recvq.first == nil && int(c.qcount) < c.dataqsiz {
			es := c.elemsize
			if es == 8 {
				*(*uint64)(unsafe.Add(c.buf, uintptr(c.sendx)*8)) = *(*uint64)(v)
			} else if es > 0 {
				copyElem(unsafe.Add(c.buf, uintptr(c.sendx*es)), v, es)
			}
			sx := c.sendx + 1
			if sx == c.dataqsiz {
				sx = 0
			}
			c.sendx = sx
			c.qcount++
			return true, false
		}
	}
	c.mu.lockChan()
	if c.closed == 0 && c.recvq.first == nil && int(c.qcount) < c.dataqsiz {
		es := c.elemsize
		if es == 8 {
			*(*uint64)(unsafe.Add(c.buf, uintptr(c.sendx)*8)) = *(*uint64)(v)
		} else if es > 0 {
			copyElem(unsafe.Add(c.buf, uintptr(c.sendx*es)), v, es)
		}
		sx := c.sendx + 1
		if sx == c.dataqsiz {
			sx = 0
		}
		c.sendx = sx
		atomicStoreUptr(&c.qcount, c.qcount+1)
		c.mu.unlock()
		return true, false
	}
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
	// Lock-free fast path for empty or closed-empty non-blocking receive (matches Go runtime).
	if atomicLoadU32(&c.closed) != 0 {
		if c.dataqsiz == 0 || atomicLoadUptr(&c.qcount) == 0 {
			es := c.elemsize
			if es == 8 {
				*(*uint64)(dst) = 0
			} else if es > 0 {
				zeroElem(dst, es)
			}
			return false, true
		}
	} else if c.dataqsiz == 0 {
		if atomicLoadPtr(&c.sendq.first) == nil && atomicLoadU32(&c.closed) == 0 {
			return false, false
		}
	} else if atomicLoadUptr(&c.qcount) == 0 && atomicLoadU32(&c.closed) == 0 {
		return false, false
	}
	c.mu.lockChan()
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
	// Fast path for buffered receive when no second goroutine has ever spawned.
	if g != nil && g.Sched != nil && atomicLoadU32(&g.Sched.multiG) == 0 {
		if c.qcount > 0 && c.sendq.first == nil {
			es := c.elemsize
			if es == 8 {
				slot := unsafe.Add(c.buf, uintptr(c.recvx)*8)
				*(*uint64)(dst) = *(*uint64)(slot)
				*(*uint64)(slot) = 0
			} else if es > 0 {
				slot := unsafe.Add(c.buf, uintptr(c.recvx*es))
				copyElem(dst, slot, es)
				zeroElem(slot, es)
			}
			rx := c.recvx + 1
			if rx == c.dataqsiz {
				rx = 0
			}
			c.recvx = rx
			c.qcount--
			return true, true
		}
	}
	// Lock-free fast path for closed empty channel (matches Go chanrecv).
	// Read closed (acquire) before qcount (acquire): once closed==1, no new
	// sends can occur, so observing qcount==0 afterward guarantees permanently empty.
	if atomicLoadU32(&c.closed) != 0 && (c.dataqsiz == 0 || atomicLoadUptr(&c.qcount) == 0) {
		es := c.elemsize
		if es == 8 {
			*(*uint64)(dst) = 0
		} else if es > 0 {
			zeroElem(dst, es)
		}
		return false, true
	}
	c.mu.lockChan()
	if c.qcount > 0 && c.sendq.first == nil {
		es := c.elemsize
		if es == 8 {
			slot := unsafe.Add(c.buf, uintptr(c.recvx)*8)
			*(*uint64)(dst) = *(*uint64)(slot)
			*(*uint64)(slot) = 0
		} else if es > 0 {
			slot := unsafe.Add(c.buf, uintptr(c.recvx*es))
			copyElem(dst, slot, es)
			zeroElem(slot, es)
		}
		rx := c.recvx + 1
		if rx == c.dataqsiz {
			rx = 0
		}
		c.recvx = rx
		atomicStoreUptr(&c.qcount, c.qcount-1)
		c.mu.unlock()
		return true, true
	}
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
	c.mu.lockChan()
	if c.closed != 0 {
		c.mu.unlock()
		return false, "close of closed channel"
	}
	atomicStoreU32(&c.closed, 1)
	var local *P
	if caller != nil && caller.Sched != nil &&
		((*Waiter)(c.recvq.first) != c.recvq.last || (*Waiter)(c.sendq.first) != c.sendq.last) {
		local = caller.curP
	}
	var wakes wakeBatch
	es := c.elemsize
	if r := (*Waiter)(c.recvq.first); r != nil {
		atomicStorePtr(&c.recvq.first, nil)
		c.recvq.last = nil
		for w := r; w != nil; {
			next := w.next
			w.prev = nil
			w.next = nil
			w.queued = false
			if claimWaiter(w) {
				if es == 8 {
					*(*uint64)(w.Elem) = 0
				} else if es > 0 {
					zeroElem(w.Elem, es)
				}
				finishClosedWaiter(w, WaitRecvClosed, caller, local, &wakes)
			}
			w = next
		}
	}
	if sq := (*Waiter)(c.sendq.first); sq != nil {
		atomicStorePtr(&c.sendq.first, nil)
		c.sendq.last = nil
		for w := sq; w != nil; {
			next := w.next
			w.prev = nil
			w.next = nil
			w.queued = false
			if claimWaiter(w) {
				finishClosedWaiter(w, WaitSendClosed, caller, local, &wakes)
			}
			w = next
		}
	}
	c.mu.unlock()
	if wakes.count != 0 {
		caller.Sched.enqueueWakeBatch(local, wakes.head, wakes.tail, wakes.count)
	}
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
	if n == 2 {
		return int(r & 1)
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
	for i, idx := 0, start; i < n; i, idx = i+1, idx+1 {
		if idx == n {
			idx = 0
		}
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
	// Fast path for the common 2-case blocking select (e.g. ctx.Done() + response chan).
	if len(ops) == 2 {
		c0, c1 := ops[0].C, ops[1].C
		if c0 != nil && c1 != nil && c0 != c1 {
			first, second := c0, c1
			if uintptr(unsafe.Pointer(first)) > uintptr(unsafe.Pointer(second)) {
				first, second = second, first
			}
			first.mu.lockChan()
			second.mu.lockChan()

			idx := 0
			if g != nil && g.curP != nil {
				idx = int(g.curP.nextRand() & 1)
			}
			for i := 0; i < 2; i++ {
				op := &ops[idx]
				if op.Send {
					sent, closed := op.C.trySendLocked(op.Val, g)
					if closed {
						second.mu.unlock()
						first.mu.unlock()
						return idx, false, true, true
					}
					if sent {
						second.mu.unlock()
						first.mu.unlock()
						return idx, true, true, false
					}
				} else {
					rOK, got := op.C.tryRecvLocked(op.Val, g)
					if got {
						second.mu.unlock()
						first.mu.unlock()
						return idx, rOK, true, false
					}
				}
				idx ^= 1
			}

			state.claimed = 0
			state.Chosen = -1
			state.Status = 0
			g.ArmPark()
			for i := 0; i < 2; i++ {
				op := &ops[i]
				w := &waiters[i]
				w.G = g
				w.Ch = op.C
				w.Elem = op.Val
				w.Send = op.Send
				w.Sel = state
				w.CaseIndex = i
				if op.Send {
					op.C.sendq.enqueue(w)
				} else {
					op.C.recvq.enqueue(w)
				}
			}
			second.mu.unlock()
			first.mu.unlock()
			return -1, false, false, false
		}
	}
	if len(ops) <= 8 {
		return selectStartSmall(g, ops, state, waiters)
	}
	return selectStartHuge(g, ops, state, waiters)
}

//go:noinline
func selectStartSmall(g *G, ops []SelectOp, state *SelectState, waiters []Waiter) (chosen int, recvOK, done, sendClosed bool) {
	// Collect unique non-nil channels sorted by address to prevent lock-order deadlock.
	// Strictly on the stack for <= 8 cases.
	var uniqueBuf [8]*Chan
	uniqueN := 0
	for i := 0; i < len(ops); i++ {
		ch := ops[i].C
		if ch == nil {
			continue
		}
		addr := uintptr(unsafe.Pointer(ch))
		pos := 0
		dup := false
		for pos < uniqueN {
			cur := uintptr(unsafe.Pointer(uniqueBuf[pos]))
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
		for j := uniqueN; j > pos; j-- {
			uniqueBuf[j] = uniqueBuf[j-1]
		}
		uniqueBuf[pos] = ch
		uniqueN++
	}
	if uniqueN == 0 {
		// Blocking select with all nil channels blocks forever.
		g.ArmPark()
		return -1, false, false, false
	}

	for i := 0; i < uniqueN; i++ {
		uniqueBuf[i].mu.lockChan()
	}

	chosen = -1
	n := len(ops)
	start := selectStartIdx(g, n)
	for i, idx := 0, start; i < n; i, idx = i+1, idx+1 {
		if idx == n {
			idx = 0
		}
		op := &ops[idx]
		if op.C == nil {
			continue
		}
		if op.Send {
			sent, closed := op.C.trySendLocked(op.Val, g)
			if closed {
				chosen, recvOK, done, sendClosed = idx, false, true, true
				goto unlock
			}
			if sent {
				chosen, recvOK, done, sendClosed = idx, true, true, false
				goto unlock
			}
		} else {
			rOK, got := op.C.tryRecvLocked(op.Val, g)
			if got {
				chosen, recvOK, done, sendClosed = idx, rOK, true, false
				goto unlock
			}
		}
	}

	state.claimed = 0
	state.Chosen = -1
	state.Status = 0
	g.ArmPark()
	for i, idx := 0, start; i < n; i, idx = i+1, idx+1 {
		if idx == n {
			idx = 0
		}
		op := &ops[idx]
		w := &waiters[idx]
		if op.C == nil {
			w.Ch = nil
			continue
		}
		w.G = g
		w.Ch = op.C
		w.Elem = op.Val
		w.Send = op.Send
		w.Sel = state
		w.CaseIndex = idx
		if op.Send {
			op.C.sendq.enqueue(w)
		} else {
			op.C.recvq.enqueue(w)
		}
	}

unlock:
	for i := uniqueN - 1; i >= 0; i-- {
		uniqueBuf[i].mu.unlock()
	}
	return chosen, recvOK, done, sendClosed
}

//go:noinline
func selectStartHuge(g *G, ops []SelectOp, state *SelectState, waiters []Waiter) (chosen int, recvOK, done, sendClosed bool) {
	if idx, rOK, ok, closed := SelectTry(g, ops); ok {
		return idx, rOK, true, closed
	}

	uniqueSlice := make([]*Chan, 0, len(ops))
	for i := 0; i < len(ops); i++ {
		ch := ops[i].C
		if ch == nil {
			continue
		}
		addr := uintptr(unsafe.Pointer(ch))
		pos := 0
		dup := false
		for pos < len(uniqueSlice) {
			cur := uintptr(unsafe.Pointer(uniqueSlice[pos]))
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
		uniqueSlice = append(uniqueSlice, nil)
		copy(uniqueSlice[pos+1:], uniqueSlice[pos:])
		uniqueSlice[pos] = ch
	}
	if len(uniqueSlice) == 0 {
		g.ArmPark()
		return -1, false, false, false
	}

	for i := 0; i < len(uniqueSlice); i++ {
		uniqueSlice[i].mu.lockChan()
	}

	chosen = -1
	n := len(ops)
	start := selectStartIdx(g, n)
	for i, idx := 0, start; i < n; i, idx = i+1, idx+1 {
		if idx == n {
			idx = 0
		}
		op := &ops[idx]
		if op.C == nil {
			continue
		}
		if op.Send {
			sent, closed := op.C.trySendLocked(op.Val, g)
			if closed {
				chosen, recvOK, done, sendClosed = idx, false, true, true
				goto unlock
			}
			if sent {
				chosen, recvOK, done, sendClosed = idx, true, true, false
				goto unlock
			}
		} else {
			rOK, got := op.C.tryRecvLocked(op.Val, g)
			if got {
				chosen, recvOK, done, sendClosed = idx, rOK, true, false
				goto unlock
			}
		}
	}

	state.claimed = 0
	state.Chosen = -1
	state.Status = 0
	g.ArmPark()
	for i, idx := 0, start; i < n; i, idx = i+1, idx+1 {
		if idx == n {
			idx = 0
		}
		op := &ops[idx]
		w := &waiters[idx]
		if op.C == nil {
			w.Ch = nil
			continue
		}
		w.G = g
		w.Ch = op.C
		w.Elem = op.Val
		w.Send = op.Send
		w.Sel = state
		w.CaseIndex = idx
		if op.Send {
			op.C.sendq.enqueue(w)
		} else {
			op.C.recvq.enqueue(w)
		}
	}

unlock:
	for i := len(uniqueSlice) - 1; i >= 0; i-- {
		uniqueSlice[i].mu.unlock()
	}
	return chosen, recvOK, done, sendClosed
}

// SelectCleanup unlinks losing waiters from their channels after a blocking
// select resumes.
func SelectCleanup(waiters []Waiter) {
	for i := range waiters {
		w := &waiters[i]
		if w.Ch == nil || (w.Sel != nil && w.Sel.Chosen == i) {
			// Winning waiter was already dequeued under channel lock before Ready().
			continue
		}
		w.Ch.mu.lockChan()
		if w.Send {
			w.Ch.sendq.remove(w)
		} else {
			w.Ch.recvq.remove(w)
		}
		w.Ch.mu.unlock()
	}
}
