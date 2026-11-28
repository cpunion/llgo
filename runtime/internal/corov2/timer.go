package corov2

import "unsafe"

// Timer represents a one-shot or periodic timer scheduled on a Scheduler.
type Timer struct {
	deadline int64
	period   int64
	fn       func()
	fnArg    func(arg unsafe.Pointer, seq uintptr)
	arg      unsafe.Pointer
	seq      uintptr
	waitG    *G
	heapIdx  int
	active   bool
}

type timerHeap struct {
	items []*Timer
}

func (h *timerHeap) nextDeadline() (int64, bool) {
	if len(h.items) == 0 {
		return 0, false
	}
	return h.items[0].deadline, true
}

func (h *timerHeap) push(t *Timer) {
	t.heapIdx = len(h.items)
	t.active = true
	h.items = append(h.items, t)
	h.siftUp(t.heapIdx)
}

// update moves an already-active timer to newDeadline in place with a single
// directional sift instead of remove+push churn.
func (h *timerHeap) update(t *Timer, newDeadline int64) {
	old := t.deadline
	t.deadline = newDeadline
	if newDeadline < old {
		h.siftUp(t.heapIdx)
	} else if newDeadline > old {
		h.siftDown(t.heapIdx)
	}
}

func (h *timerHeap) remove(t *Timer) bool {
	if !t.active || t.heapIdx < 0 || t.heapIdx >= len(h.items) {
		return false
	}
	idx := t.heapIdx
	last := len(h.items) - 1
	if idx != last {
		h.items[idx] = h.items[last]
		h.items[idx].heapIdx = idx
	}
	h.items[last] = nil
	h.items = h.items[:last]
	t.heapIdx = -1
	t.active = false
	if idx < len(h.items) {
		h.siftUp(idx)
		h.siftDown(idx)
	}
	return true
}

func (h *timerHeap) pop() *Timer {
	if len(h.items) == 0 {
		return nil
	}
	top := h.items[0]
	h.remove(top)
	return top
}

func (h *timerHeap) siftUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if h.items[i].deadline >= h.items[p].deadline {
			break
		}
		h.swap(i, p)
		i = p
	}
}

func (h *timerHeap) siftDown(i int) {
	n := len(h.items)
	for {
		l := 2*i + 1
		if l >= n {
			break
		}
		smallest := l
		if r := l + 1; r < n && h.items[r].deadline < h.items[l].deadline {
			smallest = r
		}
		if h.items[i].deadline <= h.items[smallest].deadline {
			break
		}
		h.swap(i, smallest)
		i = smallest
	}
}

func (h *timerHeap) swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	h.items[i].heapIdx = i
	h.items[j].heapIdx = j
}

// StartSleep arms g to park until durationNs elapses. Returns true if durationNs <= 0
// (no suspend needed); returns false if armed and caller must suspend.
func (s *Scheduler) StartSleep(g *G, durationNs int64, t *Timer) bool {
	if durationNs <= 0 {
		return true
	}
	deadline := s.hooks.NowNs() + durationNs
	*t = Timer{
		deadline: deadline,
		waitG:    g,
		heapIdx:  -1,
	}
	g.ArmPark()
	s.addTimer(t)
	return false
}

// AfterFunc schedules fn to run after durationNs (and optionally repeats every
// periodNs if periodNs > 0).
func (s *Scheduler) AfterFunc(durationNs, periodNs int64, fn func()) *Timer {
	if durationNs < 0 {
		durationNs = 0
	}
	t := &Timer{
		deadline: s.hooks.NowNs() + durationNs,
		period:   periodNs,
		fn:       fn,
		heapIdx:  -1,
	}
	s.addTimer(t)
	return t
}

func (s *Scheduler) syncNextTimerLocked() {
	if len(s.timers.items) == 0 {
		atomicStoreI64(&s.nextTimerNs, 0)
		return
	}
	d := s.timers.items[0].deadline
	if d <= 0 {
		d = 1
	}
	atomicStoreI64(&s.nextTimerNs, d)
}

func (s *Scheduler) addTimer(t *Timer) {
	s.timerMu.lock()
	prevEarliest, hadPrev := s.timers.nextDeadline()
	s.timers.push(t)
	s.syncNextTimerLocked()
	wake := !hadPrev || t.deadline < prevEarliest
	s.timerMu.unlock()
	if wake {
		s.wakeWorker(true)
	}
}

// StopTimer cancels t. Returns true if t was active and cancelled before firing.
func (s *Scheduler) StopTimer(t *Timer) bool {
	if t == nil {
		return false
	}
	s.timerMu.lock()
	removed := s.timers.remove(t)
	if removed {
		s.syncNextTimerLocked()
	}
	s.timerMu.unlock()
	return removed
}

// ResetTimer reschedules t to fire after durationNs. Returns true if t was active.
func (s *Scheduler) ResetTimer(t *Timer, durationNs int64) bool {
	if t == nil {
		return false
	}
	if durationNs < 0 {
		durationNs = 0
	}
	deadline := s.hooks.NowNs() + durationNs
	s.timerMu.lock()
	prevEarliest, hadPrev := s.timers.nextDeadline()
	wasActive := t.active && t.heapIdx >= 0 && t.heapIdx < len(s.timers.items)
	if wasActive {
		s.timers.update(t, deadline)
	} else {
		t.deadline = deadline
		s.timers.push(t)
	}
	s.syncNextTimerLocked()
	wake := !hadPrev || deadline < prevEarliest
	s.timerMu.unlock()
	if wake {
		s.wakeWorker(true)
	}
	return wasActive
}

// ScheduleInlineTimer inserts or reschedules a caller-owned Timer struct to
// fire at absolute monotonic timestamp deadlineNs (with optional periodNs and
// Plain callback fn).
func (s *Scheduler) ScheduleInlineTimer(t *Timer, deadlineNs, periodNs int64, fn func()) bool {
	if t == nil {
		return false
	}
	s.timerMu.lock()
	prevEarliest, hadPrev := s.timers.nextDeadline()
	t.period = periodNs
	t.fn = fn
	t.fnArg = nil
	t.arg = nil
	t.seq = 0
	t.waitG = nil
	wasActive := t.active && t.heapIdx >= 0 && t.heapIdx < len(s.timers.items)
	if wasActive {
		s.timers.update(t, deadlineNs)
	} else {
		t.deadline = deadlineNs
		s.timers.push(t)
	}
	s.syncNextTimerLocked()
	wake := !hadPrev || deadlineNs < prevEarliest
	s.timerMu.unlock()
	if wake {
		s.wakeWorker(true)
	}
	return wasActive
}

// ScheduleInlineTimerArg inserts or reschedules a caller-owned Timer struct
// using a static function pointer plus (arg, seq) payload with zero heap/closure
// allocation.
func (s *Scheduler) ScheduleInlineTimerArg(t *Timer, deadlineNs, periodNs int64, fn func(unsafe.Pointer, uintptr), arg unsafe.Pointer, seq uintptr) bool {
	if t == nil {
		return false
	}
	s.timerMu.lock()
	prevEarliest, hadPrev := s.timers.nextDeadline()
	t.period = periodNs
	t.fn = nil
	t.fnArg = fn
	t.arg = arg
	t.seq = seq
	t.waitG = nil
	wasActive := t.active && t.heapIdx >= 0 && t.heapIdx < len(s.timers.items)
	if wasActive {
		s.timers.update(t, deadlineNs)
	} else {
		t.deadline = deadlineNs
		s.timers.push(t)
	}
	s.syncNextTimerLocked()
	wake := !hadPrev || deadlineNs < prevEarliest
	s.timerMu.unlock()
	if wake {
		s.wakeWorker(true)
	}
	return wasActive
}

func (s *Scheduler) fireDueTimers(p *P) int {
	next := atomicLoadI64(&s.nextTimerNs)
	if next == 0 {
		return 0
	}
	now := s.hooks.NowNs()
	if now < next {
		return 0
	}
	var firedBuf [16]*Timer
	firedN := 0
	var firedOverflow []*Timer

	s.timerMu.lock()
	for len(s.timers.items) > 0 && s.timers.items[0].deadline <= now {
		t := s.timers.pop()
		if t.period > 0 {
			nextDue := t.deadline + t.period
			if nextDue <= now {
				nextDue = now + t.period
			}
			t.deadline = nextDue
			s.timers.push(t)
		}
		if firedN < len(firedBuf) {
			firedBuf[firedN] = t
			firedN++
		} else {
			firedOverflow = append(firedOverflow, t)
		}
	}
	s.syncNextTimerLocked()
	s.timerMu.unlock()

	for i := 0; i < firedN; i++ {
		t := firedBuf[i]
		if t.waitG != nil {
			s.Ready(t.waitG, nil)
		}
		if t.fnArg != nil {
			t.fnArg(t.arg, t.seq)
		} else if t.fn != nil {
			t.fn()
		}
	}
	for _, t := range firedOverflow {
		if t.waitG != nil {
			s.Ready(t.waitG, nil)
		}
		if t.fnArg != nil {
			t.fnArg(t.arg, t.seq)
		} else if t.fn != nil {
			t.fn()
		}
	}
	return firedN + len(firedOverflow)
}
