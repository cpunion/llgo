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
	mu       spinLock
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
	c.mu.lockChan()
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
		copyElem(w.Elem, v, c.elemsize)
		finishWaiter(w, WaitRecvOK, caller)
		return true, false
	}
	if c.qcount < c.dataqsiz {
		copyElem(c.slot(c.sendx), v, c.elemsize)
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
			copyElem(dst, w.Elem, c.elemsize)
			finishWaiter(w, WaitSendOK, caller)
			return true, true
		}
	} else if c.qcount > 0 {
		slot := c.slot(c.recvx)
		copyElem(dst, slot, c.elemsize)
		zeroElem(slot, c.elemsize)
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
			copyElem(c.slot(c.sendx), w.Elem, c.elemsize)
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
		zeroElem(dst, c.elemsize)
		return false, true
	}
	return false, false
}

// TrySend attempts a non-blocking send.
func (c *Chan) TrySend(v unsafe.Pointer, caller *G) (ok, closed bool) {
	if c == nil {
		return false, false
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
		if !c.closed && c.recvq.first == nil && c.qcount < c.dataqsiz {
			es := c.elemsize
			if es == 8 {
				*(*uint64)(unsafe.Add(c.buf, uintptr(c.sendx*8))) = *(*uint64)(v)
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
	if !c.closed && c.recvq.first == nil && c.qcount < c.dataqsiz {
		es := c.elemsize
		if es == 8 {
			*(*uint64)(unsafe.Add(c.buf, uintptr(c.sendx*8))) = *(*uint64)(v)
		} else if es > 0 {
			copyElem(unsafe.Add(c.buf, uintptr(c.sendx*es)), v, es)
		}
		sx := c.sendx + 1
		if sx == c.dataqsiz {
			sx = 0
		}
		c.sendx = sx
		c.qcount++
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
				slot := unsafe.Add(c.buf, uintptr(c.recvx*8))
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
	c.mu.lockChan()
	if c.qcount > 0 && c.sendq.first == nil {
		es := c.elemsize
		if es == 8 {
			slot := unsafe.Add(c.buf, uintptr(c.recvx*8))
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
	if c.closed {
		c.mu.unlock()
		return false, "close of closed channel"
	}
	c.closed = true
	var local *P
	if caller != nil && caller.Sched != nil && len(caller.Sched.ps) > 1 &&
		(c.recvq.first != c.recvq.last || c.sendq.first != c.sendq.last) {
		local = caller.curP
	}
	var wakes wakeBatch
	for {
		w := c.recvq.dequeue()
		if w == nil {
			break
		}
		if claimWaiter(w) {
			zeroElem(w.Elem, c.elemsize)
			finishClosedWaiter(w, WaitRecvClosed, caller, local, &wakes)
		}
	}
	for {
		w := c.sendq.dequeue()
		if w == nil {
			break
		}
		if claimWaiter(w) {
			finishClosedWaiter(w, WaitSendClosed, caller, local, &wakes)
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
	if idx, rOK, ok, closed := SelectTry(g, ops); ok {
		return idx, rOK, true, closed
	}

	// Collect unique non-nil channels sorted by address to prevent lock-order deadlock.
	// Keep the common <= 8-case path strictly on the stack (avoid slicing the local array).
	var uniqueBuf [8]*Chan
	uniqueN := 0
	var uniqueSlice []*Chan
	for i := 0; i < len(ops); i++ {
		ch := ops[i].C
		if ch == nil {
			continue
		}
		addr := uintptr(unsafe.Pointer(ch))
		if uniqueSlice == nil {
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
			if uniqueN < len(uniqueBuf) {
				for j := uniqueN; j > pos; j-- {
					uniqueBuf[j] = uniqueBuf[j-1]
				}
				uniqueBuf[pos] = ch
				uniqueN++
				continue
			}
			uniqueSlice = make([]*Chan, uniqueN+1, len(ops))
			for j := 0; j < pos; j++ {
				uniqueSlice[j] = uniqueBuf[j]
			}
			uniqueSlice[pos] = ch
			for j := pos; j < uniqueN; j++ {
				uniqueSlice[j+1] = uniqueBuf[j]
			}
			continue
		}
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
	if uniqueSlice == nil && uniqueN == 0 {
		// Blocking select with all nil channels blocks forever.
		g.ArmPark()
		return -1, false, false, false
	}

	if uniqueSlice == nil {
		for i := 0; i < uniqueN; i++ {
			uniqueBuf[i].mu.lockChan()
		}
	} else {
		for i := 0; i < len(uniqueSlice); i++ {
			uniqueSlice[i].mu.lockChan()
		}
	}

	chosen = -1
	recvOK = false
	done = false
	sendClosed = false

	n := len(ops)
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

	*state = SelectState{Chosen: -1}
	g.ArmPark()
	for i, idx := 0, start; i < n; i, idx = i+1, idx+1 {
		if idx == n {
			idx = 0
		}
		op := ops[idx]
		w := &waiters[idx]
		if op.C == nil {
			*w = Waiter{}
			continue
		}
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

unlock:
	if uniqueSlice == nil {
		for i := uniqueN - 1; i >= 0; i-- {
			uniqueBuf[i].mu.unlock()
		}
	} else {
		for i := len(uniqueSlice) - 1; i >= 0; i-- {
			uniqueSlice[i].mu.unlock()
		}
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
