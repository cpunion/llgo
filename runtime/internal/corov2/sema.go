package corov2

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
	mu    osMutex
	head  *SemaWaiter
	tail  *SemaWaiter
}

func (s *Sema) Init(initial uint32) {
	s.mu.init()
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
