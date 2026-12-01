package corov2

import "unsafe"

// Timer represents a one-shot or periodic timer scheduled on a Scheduler.
// waitG and ownerP sit within the first 32 bytes so when a coroutine reuses
// waiter/timer frame storage sequentially, subsequent Waiter writes overwrite
// them and conservative GC never retains stale pointers.
type Timer struct {
	deadline int64
	period   int64
	waitG    *G
	ownerP   unsafe.Pointer // atomic *P currently owning this timer in its heap
	fnArg    func(arg unsafe.Pointer, seq uintptr, delay int64)
	arg      unsafe.Pointer
	seq      uintptr
	heapIdx  int32
	active   bool
}

// Compile-time guard matching ssa.Program.coroV2TimerStorageType():
// 6*ptrSize + 24 bytes (72 on 64-bit LLGO where func is 2 ptrs, 64 under host
// Go where func is 1 ptr; 48 on 32-bit LLGO).
const (
	_ = uint(6*unsafe.Sizeof(uintptr(0)) + 24 - unsafe.Sizeof(Timer{}))
)

type plainTimerBox struct {
	fn func()
}

func invokePlainTimerFn(arg unsafe.Pointer, _ uintptr, _ int64) {
	if arg != nil {
		if fn := (*plainTimerBox)(arg).fn; fn != nil {
			fn()
		}
	}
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
	idx := len(h.items)
	t.heapIdx = int32(idx)
	t.active = true
	h.items = append(h.items, t)
	h.siftUp(idx)
}

// update moves an already-active timer to newDeadline in place with a single
// directional sift instead of remove+push churn.
func (h *timerHeap) update(t *Timer, newDeadline int64) {
	old := t.deadline
	t.deadline = newDeadline
	if newDeadline < old {
		h.siftUp(int(t.heapIdx))
	} else if newDeadline > old {
		h.siftDown(int(t.heapIdx))
	}
}

func (h *timerHeap) remove(t *Timer) bool {
	idx := int(t.heapIdx)
	if !t.active || idx < 0 || idx >= len(h.items) {
		return false
	}
	last := len(h.items) - 1
	if idx != last {
		h.items[idx] = h.items[last]
		h.items[idx].heapIdx = int32(idx)
	}
	h.items[last] = nil
	h.items = h.items[:last]
	t.heapIdx = -1
	t.active = false
	if idx < len(h.items) {
		if idx > 0 && h.items[idx].deadline < h.items[(idx-1)/4].deadline {
			h.siftUp(idx)
		} else {
			h.siftDown(idx)
		}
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

// 4-ary heap (matching Go runtime/time.go) halves tree depth and keeps all 4
// children in a single cache line during siftDown.
func (h *timerHeap) siftUp(i int) {
	items := h.items
	t := items[i]
	deadline := t.deadline
	start := i
	for i > 0 {
		p := (i - 1) / 4
		parent := items[p]
		if deadline >= parent.deadline {
			break
		}
		items[i] = parent
		parent.heapIdx = int32(i)
		i = p
	}
	if i != start {
		items[i] = t
		t.heapIdx = int32(i)
	}
}

func (h *timerHeap) siftDown(i int) {
	items := h.items
	n := len(items)
	t := items[i]
	deadline := t.deadline
	start := i
	for {
		c := 4*i + 1
		if c >= n {
			break
		}
		c3 := c + 3
		if c3 >= n {
			c3 = n - 1
		}
		smallest := c
		child := items[c]
		for j := c + 1; j <= c3; j++ {
			cand := items[j]
			if cand.deadline < child.deadline {
				child = cand
				smallest = j
			}
		}
		if deadline <= child.deadline {
			break
		}
		items[i] = child
		child.heapIdx = int32(i)
		i = smallest
	}
	if i != start {
		items[i] = t
		t.heapIdx = int32(i)
	}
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
	s.addTimer(g, t)
	return false
}

// AfterFunc schedules fn to run after durationNs (and optionally repeats every
// periodNs if periodNs > 0).
func (s *Scheduler) AfterFunc(durationNs, periodNs int64, fn func()) *Timer {
	if durationNs < 0 {
		durationNs = 0
	}
	var fnArg func(unsafe.Pointer, uintptr, int64)
	var arg unsafe.Pointer
	if fn != nil {
		fnArg = invokePlainTimerFn
		arg = unsafe.Pointer(&plainTimerBox{fn: fn})
	}
	t := &Timer{
		deadline: s.hooks.NowNs() + durationNs,
		period:   periodNs,
		fnArg:    fnArg,
		arg:      arg,
		heapIdx:  -1,
	}
	s.addTimer(nil, t)
	return t
}

func (p *P) syncNextTimerLocked() {
	if len(p.timers.items) == 0 {
		atomicStoreI64(&p.nextTimerNs, 0)
		return
	}
	d := p.timers.items[0].deadline
	if d <= 0 {
		d = 1
	}
	atomicStoreI64(&p.nextTimerNs, d)
}

func (s *Scheduler) pickTimerP(caller *G) *P {
	if caller != nil && caller.curP != nil {
		return caller.curP
	}
	if len(s.ps) == 1 {
		return &s.ps[0]
	}
	idx := atomicAddU32(&s.timerRR, 1) % uint32(len(s.ps))
	return &s.ps[idx]
}

func (s *Scheduler) hasAnyTimers() bool {
	for i := range s.ps {
		if atomicLoadI64(&s.ps[i].nextTimerNs) != 0 {
			return true
		}
	}
	return false
}

func (s *Scheduler) earliestTimerNs() int64 {
	var earliest int64
	for i := range s.ps {
		if d := atomicLoadI64(&s.ps[i].nextTimerNs); d != 0 && (earliest == 0 || d < earliest) {
			earliest = d
		}
	}
	return earliest
}

func (s *Scheduler) addTimer(caller *G, t *Timer) {
	p := s.pickTimerP(caller)
	p.timerMu.lock()
	prevEarliest, hadPrev := p.timers.nextDeadline()
	atomicStorePtr(&t.ownerP, unsafe.Pointer(p))
	p.timers.push(t)
	p.syncNextTimerLocked()
	wake := !hadPrev || t.deadline < prevEarliest
	deadline := t.deadline
	p.timerMu.unlock()
	if wake {
		s.wakeForTimer(deadline)
	}
}

// StopTimer cancels t. Returns true if t was active and cancelled before firing.
func (s *Scheduler) StopTimer(t *Timer) bool {
	if t == nil {
		return false
	}
	for {
		ptr := atomicLoadPtr(&t.ownerP)
		if ptr == nil {
			return false
		}
		owner := (*P)(ptr)
		owner.timerMu.lock()
		if atomicLoadPtr(&t.ownerP) == ptr {
			removed := owner.timers.remove(t)
			if removed {
				atomicStorePtr(&t.ownerP, nil)
				owner.syncNextTimerLocked()
			}
			owner.timerMu.unlock()
			return removed
		}
		owner.timerMu.unlock()
	}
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
	return s.scheduleTimer(nil, t, deadline, 0, nil, nil, 0, false)
}

// ScheduleInlineTimer inserts or reschedules a caller-owned Timer struct to
// fire at absolute monotonic timestamp deadlineNs (with optional periodNs and
// Plain callback fn).
func (s *Scheduler) ScheduleInlineTimer(t *Timer, deadlineNs, periodNs int64, fn func()) bool {
	if t == nil {
		return false
	}
	var fnArg func(unsafe.Pointer, uintptr, int64)
	var arg unsafe.Pointer
	if fn != nil {
		fnArg = invokePlainTimerFn
		arg = unsafe.Pointer(&plainTimerBox{fn: fn})
	}
	return s.scheduleTimer(nil, t, deadlineNs, periodNs, fnArg, arg, 0, true)
}

// ScheduleInlineTimerArg inserts or reschedules a caller-owned Timer struct
// using a static function pointer plus (arg, seq) payload with zero heap/closure
// allocation.
func (s *Scheduler) ScheduleInlineTimerArg(t *Timer, deadlineNs, periodNs int64, fn func(unsafe.Pointer, uintptr, int64), arg unsafe.Pointer, seq uintptr) bool {
	if t == nil {
		return false
	}
	return s.scheduleTimer(nil, t, deadlineNs, periodNs, fn, arg, seq, true)
}

// ScheduleInlineTimerArgOn inserts or reschedules t on caller's local P when
// available, avoiding cross-P timer lock contention on multi-P workloads.
func (s *Scheduler) ScheduleInlineTimerArgOn(caller *G, t *Timer, deadlineNs, periodNs int64, fn func(unsafe.Pointer, uintptr, int64), arg unsafe.Pointer, seq uintptr) bool {
	if t == nil {
		return false
	}
	return s.scheduleTimer(caller, t, deadlineNs, periodNs, fn, arg, seq, true)
}

func (s *Scheduler) scheduleTimer(
	caller *G,
	t *Timer,
	deadlineNs, periodNs int64,
	fnArg func(unsafe.Pointer, uintptr, int64),
	arg unsafe.Pointer,
	seq uintptr,
	overwriteCB bool,
) bool {
	targetP := s.pickTimerP(caller)
	for {
		ptr := atomicLoadPtr(&t.ownerP)
		if ptr != nil {
			owner := (*P)(ptr)
			owner.timerMu.lock()
			if atomicLoadPtr(&t.ownerP) != ptr {
				owner.timerMu.unlock()
				continue
			}
			prevEarliest, hadPrev := owner.timers.nextDeadline()
			if overwriteCB {
				t.period = periodNs
				t.fnArg = fnArg
				t.arg = arg
				t.seq = seq
				t.waitG = nil
			}
			wasActive := t.active && t.heapIdx >= 0 && int(t.heapIdx) < len(owner.timers.items)
			if wasActive {
				owner.timers.update(t, deadlineNs)
			} else {
				t.deadline = deadlineNs
				owner.timers.push(t)
			}
			owner.syncNextTimerLocked()
			wake := !hadPrev || deadlineNs < prevEarliest
			owner.timerMu.unlock()
			if wake {
				s.wakeForTimer(deadlineNs)
			}
			return wasActive
		}
		targetP.timerMu.lock()
		if !atomicCasPtr(&t.ownerP, nil, unsafe.Pointer(targetP)) {
			targetP.timerMu.unlock()
			continue
		}
		prevEarliest, hadPrev := targetP.timers.nextDeadline()
		if overwriteCB {
			t.period = periodNs
			t.fnArg = fnArg
			t.arg = arg
			t.seq = seq
			t.waitG = nil
		}
		t.deadline = deadlineNs
		targetP.timers.push(t)
		targetP.syncNextTimerLocked()
		wake := !hadPrev || deadlineNs < prevEarliest
		targetP.timerMu.unlock()
		if wake {
			s.wakeForTimer(deadlineNs)
		}
		return false
	}
}

type firedTimer struct {
	waitG *G
	fnArg func(unsafe.Pointer, uintptr, int64)
	arg   unsafe.Pointer
	seq   uintptr
	delay int64
}

func (s *Scheduler) fireDueTimers(p *P, checkAll bool) int {
	var now int64
	fired := 0
	if next := atomicLoadI64(&p.nextTimerNs); next != 0 {
		now = s.hooks.NowNs()
		if now >= next {
			fired += s.fireDueTimersOnP(p, p, now)
			if fired > 0 {
				return fired
			}
		}
	}
	if !checkAll || len(s.ps) <= 1 {
		return fired
	}
	for i := range s.ps {
		other := &s.ps[i]
		if other == p {
			continue
		}
		next := atomicLoadI64(&other.nextTimerNs)
		if next == 0 {
			continue
		}
		if now == 0 {
			now = s.hooks.NowNs()
		}
		if now >= next {
			fired += s.fireDueTimersOnP(p, other, now)
		}
	}
	return fired
}

func (s *Scheduler) fireDueTimersOnP(runner, owner *P, now int64) int {
	var firedBuf [16]firedTimer
	firedN := 0
	var firedOverflow []firedTimer
	var sleepers wakeBatch
	sleepCount := 0
	batchSleepers := true

	if runner != owner {
		if !owner.timerMu.tryLock() {
			return 0
		}
	} else {
		owner.timerMu.lock()
	}
	for len(owner.timers.items) > 0 && owner.timers.items[0].deadline <= now {
		t := owner.timers.pop()
		delay := now - t.deadline
		if delay < 0 {
			delay = 0
		}
		ft := firedTimer{
			waitG: t.waitG,
			fnArg: t.fnArg,
			arg:   t.arg,
			seq:   t.seq,
			delay: delay,
		}
		if t.period > 0 {
			nextDue := t.deadline + t.period
			if nextDue <= now {
				nextDue = now + t.period
			}
			t.deadline = nextDue
			owner.timers.push(t)
		} else {
			t.waitG = nil
			atomicStorePtr(&t.ownerP, nil)
		}
		// Sleepers ahead of the first callback can enter the runnable list
		// directly. Once a callback is encountered, keep later notifications
		// in order for delivery after the timer lock is released.
		if batchSleepers && firedN == 0 && ft.waitG != nil && ft.fnArg == nil {
			sleepCount++
			sleepers.add(ft.waitG)
			continue
		}
		if firedN < len(firedBuf) {
			firedBuf[firedN] = ft
			firedN++
		} else {
			firedOverflow = append(firedOverflow, ft)
		}
	}
	owner.syncNextTimerLocked()
	owner.timerMu.unlock()

	s.enqueueWakeBatch(runner, sleepers.head, sleepers.tail, sleepers.count)
	s.deliverTimers(runner, firedBuf[:firedN])
	if len(firedOverflow) != 0 {
		s.deliverTimers(runner, firedOverflow)
	}
	return sleepCount + firedN + len(firedOverflow)
}

func (s *Scheduler) deliverTimers(runner *P, fired []firedTimer) {
	batch := len(fired) > 1 && len(s.ps) > 1
	var wakes wakeBatch
	for _, ft := range fired {
		if g := ft.waitG; g != nil {
			if !batch {
				s.readyOnP(g, runner)
			} else {
				wakes.add(g)
			}
		}
		if ft.fnArg == nil {
			continue
		}
		// Publish preceding wakes before running the next callback.
		s.enqueueWakeBatch(runner, wakes.head, wakes.tail, wakes.count)
		wakes = wakeBatch{}
		ft.fnArg(ft.arg, ft.seq, ft.delay)
	}
	s.enqueueWakeBatch(runner, wakes.head, wakes.tail, wakes.count)
}
