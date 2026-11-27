package corov2

import "unsafe"

// SemaWaiter is a lightweight goroutine semaphore wait node. Callers may embed
// it directly in their coroutine frame for zero heap allocation.
type SemaWaiter struct {
	G    *G
	next *SemaWaiter
}

// Sema is a coroutine-native counting semaphore powering sync.Mutex,
// sync.RWMutex, sync.WaitGroup, sync.Cond, and sync.Once without blocking OS
// threads.
type Sema struct {
	count uint32 // atomic fast-path counter
	mu    spinLock
	head  *SemaWaiter
	tail  *SemaWaiter
}

func (s *Sema) Init(initial uint32) {
	atomicStoreU32(&s.count, initial)
}

// TryAcquire decrements the semaphore if count > 0 without locking.
func (s *Sema) TryAcquire() bool {
	for {
		v := atomicLoadU32(&s.count)
		if v == 0 {
			return false
		}
		if atomicCasU32(&s.count, v, v-1) {
			return true
		}
	}
}

// AcquireStart tries to acquire the semaphore. If acquired synchronously,
// returns true. Otherwise arms g for park, enqueues w, and returns false (the
// caller must immediately suspend its coroutine).
func (s *Sema) AcquireStart(g *G, w *SemaWaiter, lifo bool) bool {
	if s.TryAcquire() {
		return true
	}
	s.mu.lock()
	if s.TryAcquire() {
		s.mu.unlock()
		return true
	}
	*w = SemaWaiter{G: g}
	g.ArmPark()
	if lifo {
		w.next = s.head
		s.head = w
		if s.tail == nil {
			s.tail = w
		}
	} else {
		if s.tail == nil {
			s.head = w
		} else {
			s.tail.next = w
		}
		s.tail = w
	}
	s.mu.unlock()
	return false
}

// Release wakes one waiting goroutine (direct handoff) or increments count.
func (s *Sema) Release(caller *G) {
	s.mu.lock()
	if w := s.head; w != nil {
		s.head = w.next
		if s.head == nil {
			s.tail = nil
		}
		w.next = nil
		s.mu.unlock()
		if w.G != nil && w.G.Sched != nil {
			w.G.Sched.Ready(w.G, caller)
		}
		return
	}
	atomicAddU32(&s.count, 1)
	s.mu.unlock()
}

// -----------------------------------------------------------------------------
// Sharded address-keyed semaphore table powering sync.Mutex, sync.RWMutex,
// sync.WaitGroup, and internal/poll without blocking OS worker threads.

const addrSemaBuckets = 251

// AddrSemaWaiter is a zero-alloc coroutine-frame waiter for AddrSemaTable.
type AddrSemaWaiter struct {
	addr *uint32
	g    *G
	prev *AddrSemaWaiter
	next *AddrSemaWaiter
}

type addrSemaBucket struct {
	mu    spinLock
	nwait uint32 // atomic count of parked waiters in this bucket
	head  *AddrSemaWaiter
	tail  *AddrSemaWaiter
	_pad  [32]byte
}

// AddrSemaTable implements Go's runtime/sema.go semtable semantics natively on
// the corov2 scheduler with zero heap allocations and zero locks on uncontended
// paths.
type AddrSemaTable struct {
	buckets [addrSemaBuckets]addrSemaBucket
}

func (t *AddrSemaTable) bucket(addr *uint32) *addrSemaBucket {
	h := (uintptr(unsafe.Pointer(addr)) >> 3) % addrSemaBuckets
	return &t.buckets[h]
}

func canAcquireU32(addr *uint32) bool {
	for {
		v := atomicLoadU32(addr)
		if v == 0 {
			return false
		}
		if atomicCasU32(addr, v, v-1) {
			return true
		}
	}
}

// AcquireStart tries to decrement *addr. If successful, returns true.
// Otherwise arms g for park, enqueues w in the sharded bucket (LIFO or FIFO
// relative to waiters on the same addr), and returns false.
func (t *AddrSemaTable) AcquireStart(addr *uint32, g *G, w *AddrSemaWaiter, lifo bool) bool {
	if canAcquireU32(addr) {
		return true
	}
	b := t.bucket(addr)
	b.mu.lock()
	atomicAddU32(&b.nwait, 1)
	if canAcquireU32(addr) {
		atomicAddU32(&b.nwait, ^uint32(0))
		b.mu.unlock()
		return true
	}
	*w = AddrSemaWaiter{addr: addr, g: g}
	g.ArmPark()
	if lifo {
		w.next = b.head
		if b.head != nil {
			b.head.prev = w
		} else {
			b.tail = w
		}
		b.head = w
	} else {
		w.prev = b.tail
		if b.tail != nil {
			b.tail.next = w
		} else {
			b.head = w
		}
		b.tail = w
	}
	b.mu.unlock()
	return false
}

// Release increments *addr and wakes one waiter parked on addr, if any.
func (t *AddrSemaTable) Release(addr *uint32, caller *G) {
	atomicAddU32(addr, 1)
	b := t.bucket(addr)
	if atomicLoadU32(&b.nwait) == 0 {
		return
	}
	b.mu.lock()
	if atomicLoadU32(&b.nwait) == 0 {
		b.mu.unlock()
		return
	}
	var target *AddrSemaWaiter
	for cur := b.head; cur != nil; cur = cur.next {
		if cur.addr == addr {
			target = cur
			break
		}
	}
	if target != nil {
		if target.prev != nil {
			target.prev.next = target.next
		} else {
			b.head = target.next
		}
		if target.next != nil {
			target.next.prev = target.prev
		} else {
			b.tail = target.prev
		}
		target.prev = nil
		target.next = nil
		atomicAddU32(&b.nwait, ^uint32(0))
	}
	b.mu.unlock()
	if target != nil && target.g != nil && target.g.Sched != nil {
		target.g.Sched.Ready(target.g, caller)
	}
}

// -----------------------------------------------------------------------------
// Coroutine-native notifyList table powering sync.Cond without OS condvars.

const notifyBuckets = 67

// NotifyWaiter is a zero-alloc coroutine-frame waiter for NotifyTable.
type NotifyWaiter struct {
	key    uintptr
	ticket uint32
	g      *G
	prev   *NotifyWaiter
	next   *NotifyWaiter
}

type notifyBucket struct {
	mu   spinLock
	head *NotifyWaiter
	tail *NotifyWaiter
	_pad [32]byte
}

// NotifyTable backs sync.Cond's runtime_notifyListWait / NotifyOne / NotifyAll.
type NotifyTable struct {
	buckets [notifyBuckets]notifyBucket
}

func (nt *NotifyTable) bucket(key uintptr) *notifyBucket {
	return &nt.buckets[(key>>3)%notifyBuckets]
}

// WaitStart checks whether notify has already passed ticket t; if not, arms g
// for park and enqueues w. Returns true if already notified (no suspend needed).
func (nt *NotifyTable) WaitStart(key uintptr, notifyPtr *uint32, ticket uint32, g *G, w *NotifyWaiter) bool {
	if int32(ticket-atomicLoadU32(notifyPtr)) < 0 {
		return true
	}
	b := nt.bucket(key)
	b.mu.lock()
	if int32(ticket-atomicLoadU32(notifyPtr)) < 0 {
		b.mu.unlock()
		return true
	}
	*w = NotifyWaiter{key: key, ticket: ticket, g: g}
	g.ArmPark()
	w.prev = b.tail
	if b.tail != nil {
		b.tail.next = w
	} else {
		b.head = w
	}
	b.tail = w
	b.mu.unlock()
	return false
}

// NotifyOne advances *notifyPtr by 1 (if behind *waitPtr) and wakes the waiter
// holding that ticket, if already parked.
func (nt *NotifyTable) NotifyOne(key uintptr, waitPtr, notifyPtr *uint32, caller *G) {
	if atomicLoadU32(waitPtr) == atomicLoadU32(notifyPtr) {
		return
	}
	b := nt.bucket(key)
	b.mu.lock()
	t := atomicLoadU32(notifyPtr)
	if t == atomicLoadU32(waitPtr) {
		b.mu.unlock()
		return
	}
	atomicStoreU32(notifyPtr, t+1)
	var target *NotifyWaiter
	for cur := b.head; cur != nil; cur = cur.next {
		if cur.key == key && cur.ticket == t {
			target = cur
			if cur.prev != nil {
				cur.prev.next = cur.next
			} else {
				b.head = cur.next
			}
			if cur.next != nil {
				cur.next.prev = cur.prev
			} else {
				b.tail = cur.prev
			}
			cur.prev = nil
			cur.next = nil
			break
		}
	}
	b.mu.unlock()
	if target != nil && target.g != nil && target.g.Sched != nil {
		target.g.Sched.Ready(target.g, caller)
	}
}

// NotifyAll advances *notifyPtr to *waitPtr and wakes all parked waiters on key.
func (nt *NotifyTable) NotifyAll(key uintptr, waitPtr, notifyPtr *uint32, caller *G) {
	if atomicLoadU32(waitPtr) == atomicLoadU32(notifyPtr) {
		return
	}
	b := nt.bucket(key)
	b.mu.lock()
	w := atomicLoadU32(waitPtr)
	atomicStoreU32(notifyPtr, w)
	var readyHead *NotifyWaiter
	for cur := b.head; cur != nil; {
		nxt := cur.next
		if cur.key == key {
			if cur.prev != nil {
				cur.prev.next = cur.next
			} else {
				b.head = cur.next
			}
			if cur.next != nil {
				cur.next.prev = cur.prev
			} else {
				b.tail = cur.prev
			}
			cur.prev = nil
			cur.next = readyHead
			readyHead = cur
		}
		cur = nxt
	}
	b.mu.unlock()
	for cur := readyHead; cur != nil; {
		nxt := cur.next
		cur.next = nil
		if cur.g != nil && cur.g.Sched != nil {
			cur.g.Sched.Ready(cur.g, caller)
		}
		cur = nxt
	}
}
