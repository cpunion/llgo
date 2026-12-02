package corov2

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestTrySendTryRecvLockFreeAndEdgeCases(t *testing.T) {
	ch := NewChan(int(unsafe.Sizeof(int64(0))), 4, nil)

	// Empty buffered channel: TryRecv returns (false, false).
	var got int64
	if ok, done := ch.TryRecv(unsafe.Pointer(&got), nil); done || ok {
		t.Fatalf("empty TryRecv = (%v, %v), want (false, false)", ok, done)
	}

	// Fill buffer via TrySend.
	for i := int64(1); i <= 4; i++ {
		v := i * 10
		if done, closed := ch.TrySend(unsafe.Pointer(&v), nil); !done || closed {
			t.Fatalf("TrySend(%d) = (%v, %v), want (true, false)", v, done, closed)
		}
	}
	// Full buffer: TrySend returns (false, false).
	extra := int64(99)
	if done, closed := ch.TrySend(unsafe.Pointer(&extra), nil); done || closed {
		t.Fatalf("full TrySend = (%v, %v), want (false, false)", done, closed)
	}

	// Drain via TryRecv in FIFO order.
	for i := int64(1); i <= 4; i++ {
		got = -1
		if ok, done := ch.TryRecv(unsafe.Pointer(&got), nil); !done || !ok || got != i*10 {
			t.Fatalf("TryRecv[%d] = (%v, %v, %d), want (true, true, %d)", i, ok, done, got, i*10)
		}
	}

	// Close with 1 buffered item: first TryRecv gets item, second gets zero + ok=false.
	last := int64(777)
	ch.TrySend(unsafe.Pointer(&last), nil)
	if ok, errMsg := ch.Close(nil); !ok || errMsg != "" {
		t.Fatalf("first Close = (%v, %q), want (true, \"\")", ok, errMsg)
	}
	if ok, _ := ch.Close(nil); ok {
		t.Fatal("second Close returned ok=true")
	}
	if done, closed := ch.TrySend(unsafe.Pointer(&last), nil); done || !closed {
		t.Fatalf("closed TrySend = (%v, %v), want (false, true)", done, closed)
	}
	got = -1
	if ok, done := ch.TryRecv(unsafe.Pointer(&got), nil); !done || !ok || got != 777 {
		t.Fatalf("drained-after-close TryRecv = (%v, %v, %d), want (true, true, 777)", ok, done, got)
	}
	got = 123
	if ok, done := ch.TryRecv(unsafe.Pointer(&got), nil); !done || ok || got != 0 {
		t.Fatalf("empty-closed TryRecv = (%v, %v, %d), want (false, true, 0)", ok, done, got)
	}
}

func TestTrySendTryRecvConcurrentRace(t *testing.T) {
	ch := NewChan(int(unsafe.Sizeof(int64(0))), 16, nil)
	const n = 2000
	var sentSum, recvSum atomic.Int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := int64(1); i <= n; i++ {
			v := i
			for {
				if done, _ := ch.TrySend(unsafe.Pointer(&v), nil); done {
					sentSum.Add(v)
					break
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		for got := 0; got < n; {
			var v int64
			if ok, done := ch.TryRecv(unsafe.Pointer(&v), nil); done && ok {
				recvSum.Add(v)
				got++
			}
		}
	}()
	wg.Wait()
	want := int64(n * (n + 1) / 2)
	if sentSum.Load() != want || recvSum.Load() != want {
		t.Fatalf("sent=%d recv=%d want=%d", sentSum.Load(), recvSum.Load(), want)
	}
}

func TestInitChanSingleAlloc(t *testing.T) {
	type box struct {
		ch  Chan
		buf [4]uint64
	}
	var b box
	InitChan(&b.ch, int(unsafe.Sizeof(uint64(0))), 4, unsafe.Pointer(&b.buf[0]))
	if b.ch.Cap() != 4 || b.ch.Len() != 0 {
		t.Fatalf("InitChan cap=%d len=%d, want 4, 0", b.ch.Cap(), b.ch.Len())
	}
	v := uint64(0xdeadbeef)
	if done, closed := b.ch.TrySend(unsafe.Pointer(&v), nil); !done || closed {
		t.Fatalf("InitChan TrySend = (%v, %v)", done, closed)
	}
	var out uint64
	if ok, done := b.ch.TryRecv(unsafe.Pointer(&out), nil); !done || !ok || out != v {
		t.Fatalf("InitChan TryRecv = (%v, %v, %#x)", ok, done, out)
	}
}

func TestSelectStart2CaseSmallAndHuge(t *testing.T) {
	for _, numCases := range []int{2, 4, 10} {
		t.Run("cases", func(t *testing.T) {
			s := newTestScheduler(t, 2)
			chans := make([]*Chan, numCases)
			for i := range chans {
				chans[i] = NewChan(int(unsafe.Sizeof(int64(0))), 1, nil)
			}
			// Immediate ready on last channel.
			wantVal := int64(100 + numCases)
			chans[numCases-1].TrySend(unsafe.Pointer(&wantVal), nil)

			var got int64
			ops := make([]SelectOp, numCases)
			for i := range ops {
				ops[i] = SelectOp{C: chans[i], Val: unsafe.Pointer(&got)}
			}
			var st SelectState
			waiters := make([]Waiter, numCases)
			g := &G{Sched: s}
			chosen, recvOK, done, sendClosed := SelectStart(g, ops, &st, waiters)
			if !done || !recvOK || sendClosed || chosen != numCases-1 || got != wantVal {
				t.Fatalf("numCases=%d immediate SelectStart = (chosen=%d ok=%v done=%v closed=%v val=%d)",
					numCases, chosen, recvOK, done, sendClosed, got)
			}

			// Blocking select woken by sender on channel 1.
			var blockedGot int64
			var wokeChosen atomic.Int64
			wokeChosen.Store(-1)
			s.RunMain(runMockCoro(s,
				func(mg *G, _ *mockFrame) bool {
					s.Spawn(mg, runMockCoro(s, func(sg *G, _ *mockFrame) bool {
						v := int64(555 + numCases)
						var sw Waiter
						done, _ := chans[1].SendStart(sg, unsafe.Pointer(&v), &sw)
						return !done
					}))
					for i := range ops {
						ops[i] = SelectOp{C: chans[i], Val: unsafe.Pointer(&blockedGot)}
					}
					chIdx, ok, imm, _ := SelectStart(mg, ops, &st, waiters)
					if imm {
						if ok {
							wokeChosen.Store(int64(chIdx))
						}
						return false
					}
					return true
				},
				func(mg *G, _ *mockFrame) bool {
					if wokeChosen.Load() < 0 {
						SelectCleanup(waiters)
						wokeChosen.Store(int64(st.Chosen))
					}
					return false
				},
			))
			if wokeChosen.Load() != 1 || blockedGot != int64(555+numCases) {
				t.Fatalf("numCases=%d blocking select got chosen=%d val=%d, want 1, %d",
					numCases, wokeChosen.Load(), blockedGot, 555+numCases)
			}
		})
	}
}

func TestRetakeSyscallsAdvancingVsStuckTick(t *testing.T) {
	s := newTestScheduler(t, 1)
	atomicStoreU32(&s.multiG, 1)
	p := &s.ps[0]
	var g G
	g.Sched = s
	g.curP = p
	atomicStorePtr(&p.curG, unsafe.Pointer(&g))

	// Enter syscall #1: tick advances from 0 -> 1.
	s.EnterSyscall(&g)
	lastTicks := make([]uint32, len(s.ps))
	sameCount := make([]uint32, len(s.ps))

	// First observation records tick=1 and must NOT report stuck.
	if s.RetakeSyscalls(lastTicks, sameCount) {
		t.Fatal("first RetakeSyscalls on fresh syscall should return false")
	}
	if lastTicks[0] != 1 || sameCount[0] != 1 {
		t.Fatalf("lastTicks=%d sameCount=%d, want 1, 1", lastTicks[0], sameCount[0])
	}

	// Exit & re-enter syscall quickly: tick advances 1 -> 2, still NOT stuck!
	s.ExitSyscall(&g)
	s.EnterSyscall(&g)
	if s.RetakeSyscalls(lastTicks, sameCount) {
		t.Fatal("RetakeSyscalls on advancing syscallTick should return false")
	}
	if lastTicks[0] != 2 || sameCount[0] != 1 {
		t.Fatalf("lastTicks=%d sameCount=%d, want 2, 1", lastTicks[0], sameCount[0])
	}

	// Second observation with unchanged tick=2 reports stuck=true.
	if !s.RetakeSyscalls(lastTicks, sameCount) {
		t.Fatal("RetakeSyscalls with unchanged syscallTick across ticks should return true")
	}

	s.ExitSyscall(&g)
	// After exiting syscall, RetakeSyscalls must reset sameCount and return false.
	if s.RetakeSyscalls(lastTicks, sameCount) {
		t.Fatal("RetakeSyscalls after ExitSyscall should return false")
	}
	if sameCount[0] != 0 {
		t.Fatalf("sameCount[0] after ExitSyscall = %d, want 0", sameCount[0])
	}
}

func TestWakeForTimerDekkerEarlyDeadline(t *testing.T) {
	s := newTestScheduler(t, 1)
	fired := make(chan struct{}, 1)
	go func() {
		s.RunMain(runMockCoro(s, func(g *G, _ *mockFrame) bool {
			// Register a far timer first, then from an external thread register an
			// earlier timer that must wake the parked worker via parkedTimerUntil.
			s.AfterFunc(int64(5*time.Second), 0, func() {})

			doneCh := NewChan(0, 1, nil)
			go func() {
				time.Sleep(15 * time.Millisecond)
				s.AfterFunc(int64(5*time.Millisecond), 0, func() {
					var zero struct{}
					doneCh.TrySend(unsafe.Pointer(&zero), nil)
				})
			}()

			var w Waiter
			_, done := doneCh.RecvStart(g, nil, &w)
			return !done
		}))
		close(fired)
	}()

	select {
	case <-fired:
	case <-time.After(1 * time.Second):
		s.Stop()
		t.Fatal("early timer failed to wake parked scheduler within 1s")
	}
}

func TestClosedChanLockFreeRecvAndDrain(t *testing.T) {
	// Unbuffered closed channel: TryRecv and RecvStart must return (false, true)
	// and zero dst without blocking.
	uc := NewChan(8, 0, nil)
	if ok, msg := uc.Close(nil); !ok || msg != "" {
		t.Fatalf("Close unbuffered = (%v, %q)", ok, msg)
	}
	v := uint64(0xdeadbeef)
	if rOK, ok := uc.TryRecv(unsafe.Pointer(&v), nil); rOK || !ok || v != 0 {
		t.Fatalf("TryRecv closed unbuffered = (%v, %v, %#x), want (false, true, 0)", rOK, ok, v)
	}
	v = 0xcafebabe
	var w Waiter
	if rOK, done := uc.RecvStart(nil, unsafe.Pointer(&v), &w); rOK || !done || v != 0 {
		t.Fatalf("RecvStart closed unbuffered = (%v, %v, %#x), want (false, true, 0)", rOK, done, v)
	}

	// Buffered closed channel with queued elements must drain before returning closed-empty.
	bc := NewChan(8, 2, nil)
	s1, s2 := uint64(11), uint64(22)
	if ok, closed := bc.TrySend(unsafe.Pointer(&s1), nil); !ok || closed {
		t.Fatalf("TrySend 1 = (%v, %v)", ok, closed)
	}
	if ok, closed := bc.TrySend(unsafe.Pointer(&s2), nil); !ok || closed {
		t.Fatalf("TrySend 2 = (%v, %v)", ok, closed)
	}
	if ok, msg := bc.Close(nil); !ok || msg != "" {
		t.Fatalf("Close buffered = (%v, %q)", ok, msg)
	}
	var got uint64
	if rOK, done := bc.RecvStart(nil, unsafe.Pointer(&got), &w); !rOK || !done || got != 11 {
		t.Fatalf("RecvStart drain 1 = (%v, %v, %d), want (true, true, 11)", rOK, done, got)
	}
	if rOK, ok := bc.TryRecv(unsafe.Pointer(&got), nil); !rOK || !ok || got != 22 {
		t.Fatalf("TryRecv drain 2 = (%v, %v, %d), want (true, true, 22)", rOK, ok, got)
	}
	got = 0x1234
	if rOK, done := bc.RecvStart(nil, unsafe.Pointer(&got), &w); rOK || !done || got != 0 {
		t.Fatalf("RecvStart after drain = (%v, %v, %#x), want (false, true, 0)", rOK, done, got)
	}
}

func TestAdaptiveOverflowSlabSize(t *testing.T) {
	// Top-level single-frame overflow (inlineTop <= 8, need <= 384) gets compact 384 B slab.
	var g1 G
	g1.InitInlineArena()
	p1 := g1.AllocFrameSlow(272, 16, nil)
	if p1 == nil || g1.ovfCur == nil || g1.ovfCur.cap != 384 {
		t.Fatalf("top-level overflow slab cap = %v, want 384", g1.ovfCur)
	}

	// Nested multi-frame overflow (inlineBuf already holds caller frames) gets 4096 B slab,
	// and a second overflow doubles to 8192 B.
	var g2 G
	g2.InitInlineArena()
	g2.SlabCur = unsafe.Add(g2.SlabCur, 64)
	p2 := g2.AllocFrameSlow(272, 16, nil)
	if p2 == nil || g2.ovfCur == nil || g2.ovfCur.cap != 4096 {
		t.Fatalf("nested overflow slab cap = %v, want 4096", g2.ovfCur.cap)
	}
	p3 := g2.AllocFrameSlow(4096, 16, nil)
	if p3 == nil || g2.ovfCur == nil || g2.ovfCur.cap != 8192 {
		t.Fatalf("second overflow slab cap = %v, want 8192", g2.ovfCur.cap)
	}
}

func TestExternalOverflowSlabLeavesRoomForAllocator(t *testing.T) {
	for _, tc := range []struct {
		size, align, want uintptr
	}{
		{272, 16, 4096 - 16},
		{4064, 16, 4096 - 16},
		{4080, 16, 4096},
		{4032, 64, 4096},
	} {
		var g G
		g.InitInlineArena()
		g.SlabCur = unsafe.Add(g.SlabCur, 64)
		var backing []byte
		p := g.AllocFrameSlow(tc.size, tc.align, func(n uintptr) unsafe.Pointer {
			backing = make([]byte, n)
			return unsafe.Pointer(&backing[0])
		})
		if uintptr(len(backing)) != tc.want || uintptr(p)%tc.align != 0 ||
			uintptr(p)+tc.size > g.SlabEnd || g.ovfNextCap != 8192 {
			t.Fatalf("size=%d align=%d slab=%d ptr=%p next=%d, want slab=%d and aligned fit",
				tc.size, tc.align, len(backing), p, g.ovfNextCap, tc.want)
		}
	}
}

func TestFireDueTimersPeerTryLockAndSinglePBatch(t *testing.T) {
	s := newTestScheduler(t, 2)
	owner := &s.ps[1]
	runner := &s.ps[0]

	var tmr Timer
	tmr.deadline = 1
	tmr.heapIdx = -1
	owner.timerMu.lock()
	owner.timers.push(&tmr)
	owner.syncNextTimerLocked()
	// While owner holds timerMu, cross-P fireDueTimersOnP must skip non-blockingly.
	if fired := s.fireDueTimersOnP(runner, owner, 100); fired != 0 {
		owner.timerMu.unlock()
		t.Fatalf("cross-P fireDueTimersOnP while locked = %d, want 0", fired)
	}
	owner.timerMu.unlock()
	if fired := s.fireDueTimersOnP(runner, owner, 100); fired != 1 {
		t.Fatalf("cross-P fireDueTimersOnP after unlock = %d, want 1", fired)
	}

	// Netpoller.HasMultiWaiters boundary check.
	np := &Netpoller{inited: 2}
	if np.HasWaiters() || np.HasMultiWaiters() {
		t.Fatal("empty netpoller should report no waiters")
	}
	atomicStoreI64(&np.waiters, 1)
	if !np.HasWaiters() || np.HasMultiWaiters() {
		t.Fatal("single waiter should report HasWaiters=true, HasMultiWaiters=false")
	}
	atomicStoreI64(&np.waiters, 2)
	if !np.HasWaiters() || !np.HasMultiWaiters() {
		t.Fatal("two waiters should report HasWaiters=true, HasMultiWaiters=true")
	}
}

func TestFreeSuspFrameNilSavedCurRewindsDirectly(t *testing.T) {
	var g G
	g.InitInlineArena()
	g.SlabCur = unsafe.Add(g.SlabCur, 64)
	p := g.AllocFrameSlow(256, 16, nil)
	if p == nil || g.ovfCur == nil {
		t.Fatal("expected overflow slab")
	}
	b := unsafe.Slice((*byte)(p), 256)
	for i := range b {
		b[i] = 0x5a
	}
	g.FreeSuspFrame(p, 256, nil, nil)
	if g.SlabCur != p {
		t.Fatalf("g.SlabCur = %p, want %p", g.SlabCur, p)
	}
	if g.ovfCur.top != uintptr(p)-uintptr(g.ovfCur.base) {
		t.Fatalf("ovfCur.top = %d, want %d", g.ovfCur.top, uintptr(p)-uintptr(g.ovfCur.base))
	}
	for i, v := range b {
		if v != 0 {
			t.Fatalf("byte %d not zeroed after FreeSuspFrame: got %#x", i, v)
		}
	}
}

func TestCompactTimerAfterFuncAndScheduleInline(t *testing.T) {
	s := newTestScheduler(t, 2)
	var afterFired, inlineFired atomic.Int32
	s.AfterFunc(int64(2*time.Millisecond), 0, func() {
		afterFired.Add(1)
	})
	var inlineTmr Timer
	s.ScheduleInlineTimer(&inlineTmr, s.NowNs()+int64(3*time.Millisecond), 0, func() {
		inlineFired.Add(1)
	})
	done := make(chan struct{})
	s.Spawn(nil, runMockCoro(s, func(g *G, _ *mockFrame) bool {
		var sleepTmr Timer
		if !s.StartSleep(g, int64(25*time.Millisecond), &sleepTmr) {
			return true
		}
		return false
	}, func(_ *G, _ *mockFrame) bool {
		close(done)
		return false
	}))
	s.RunUntilIdle()
	<-done
	if afterFired.Load() != 1 || inlineFired.Load() != 1 {
		t.Fatalf("fired counts = (%d, %d), want (1, 1)", afterFired.Load(), inlineFired.Load())
	}
	if atomicLoadPtr(&inlineTmr.ownerP) != nil || inlineTmr.waitG != nil {
		t.Fatal("one-shot timer retained ownerP or waitG after firing")
	}
}

func TestEnqueueWakeBatchBroadcastsMultiP(t *testing.T) {
	s := newTestScheduler(t, 4)
	const n = 32
	var started, finished atomic.Int32
	ch := NewChan(0, 0, nil)
	for i := 0; i < n; i++ {
		s.Spawn(nil, runMockCoro(s, func(g *G, f *mockFrame) bool {
			started.Add(1)
			var w Waiter
			if _, done := ch.RecvStart(g, nil, &w); !done {
				return true
			}
			return false
		}, func(_ *G, _ *mockFrame) bool {
			finished.Add(1)
			return false
		}))
	}
	s.Spawn(nil, runMockCoro(s, func(g *G, _ *mockFrame) bool {
		if started.Load() < n {
			var tmr Timer
			if !s.StartSleep(g, int64(2*time.Millisecond), &tmr) {
				return true
			}
		}
		ch.Close(g)
		return false
	}, func(g *G, _ *mockFrame) bool {
		if started.Load() < n {
			var tmr Timer
			if !s.StartSleep(g, int64(2*time.Millisecond), &tmr) {
				return true
			}
		}
		ch.Close(g)
		return false
	}))
	s.RunUntilIdle()
	if got := finished.Load(); got != n {
		t.Fatalf("finished = %d, want %d", got, n)
	}
}

func TestSchedulerHasIdleWorkers(t *testing.T) {
	s := newTestScheduler(t, 2)
	if s.HasIdleWorkers() {
		t.Fatal("fresh scheduler reported HasIdleWorkers() = true before workers parked")
	}
	atomicAddI64(&s.idleMs, 1)
	if !s.HasIdleWorkers() {
		t.Fatal("HasIdleWorkers() = false with idleMs = 1, want true")
	}
	atomicAddI64(&s.idleMs, -1)
	if s.HasIdleWorkers() {
		t.Fatal("HasIdleWorkers() = true after idleMs returned to 0")
	}
}

func TestRetakeSyscallsStepExponentialBackoff(t *testing.T) {
	s := newTestScheduler(t, 1)
	g := &G{Sched: s, curP: &s.ps[0]}
	atomicStoreU32(&s.multiG, 1)
	s.EnterSyscall(g)
	// Queue a runnable goroutine so hasRetakeReason(&s.ps[0]) is true.
	s.pushGlobal(&G{Sched: s})

	lastTicks := make([]uint32, 1)
	stuckUs := make([]uint32, 1)

	// First check observes the fresh syscall tick and must not report stuck.
	if s.RetakeSyscallsStep(lastTicks, stuckUs, 20) {
		t.Fatal("first RetakeSyscallsStep on fresh tick should return false")
	}
	if atomicLoadU32(&s.ps[0].inSyscall) != 1 {
		t.Fatalf("unexpected retake on fresh tick: inSyscall=%d", atomicLoadU32(&s.ps[0].inSyscall))
	}

	// Exponential backoff steps: 20 + 40 + 80 + 160 = 300 (< 500 -> still inSyscall==1).
	for _, step := range []uint32{20, 40, 80, 160} {
		if !s.RetakeSyscallsStep(lastTicks, stuckUs, step) {
			t.Fatalf("RetakeSyscallsStep(step=%d) = false, want true", step)
		}
		if atomicLoadU32(&s.ps[0].inSyscall) != 1 {
			t.Fatalf("premature retake after step=%d (stuckUs=%d)", step, stuckUs[0])
		}
	}

	// Next 200 us step crosses 500 us (1+300+200 = 501) and retakes P0 (inSyscall -> 2).
	if !s.RetakeSyscallsStep(lastTicks, stuckUs, 200) {
		t.Fatal("RetakeSyscallsStep(step=200) = false, want true")
	}
	if got := atomicLoadU32(&s.ps[0].inSyscall); got != 2 {
		t.Fatalf("inSyscall after >=500us cumulative stuck time = %d, want 2", got)
	}
	// Cleanly release P0 back so compWorkerLoop doesn't linger.
	atomicStoreU32(&s.ps[0].inSyscall, 0)
	s.Stop()
}

func TestFindRunnableStealsBeforeNonblockingNetpoll(t *testing.T) {
	var netpollCalls atomic.Int64
	s := NewScheduler(2, Hooks{
		NetpollHasWaiters: func() bool { return true },
		Netpoll: func(delayNs int64) *G {
			netpollCalls.Add(1)
			return nil
		},
	})
	defer s.Stop()

	// Seed P0's local ring with two runnable goroutines.
	g1 := &G{Sched: s}
	g2 := &G{Sched: s}
	s.ps[0].pushLocal(g1, false)
	s.ps[0].pushLocal(g2, false)

	// P1 has an empty local ring and global queue is empty; findRunnableSlow
	// must steal from P0's ring before issuing a non-blocking Netpoll(0).
	got := s.findRunnableSlow(&s.ps[1], false)
	if got != g1 && got != g2 {
		t.Fatalf("findRunnableSlow returned %v, want g1 or g2 from P0 ring", got)
	}
	if calls := netpollCalls.Load(); calls != 0 {
		t.Fatalf("Netpoll(0) called %d times before stealing from peer ring, want 0", calls)
	}
}

func TestFreeSuspFrameFastZeroSizes(t *testing.T) {
	sizes := []uintptr{16, 32, 48, 64, 80, 96, 112, 128, 144, 192, 224, 256, 304, 320, 384, 512}
	for _, sz := range sizes {
		var g G
		g.InitInlineArena()
		saved := g.SlabCur
		ptr := g.AllocFrameSlow(sz, 16, nil)
		// Dirty every byte of the allocated frame.
		buf := unsafe.Slice((*byte)(ptr), sz)
		for i := range buf {
			buf[i] = 0xA5
		}
		g.FreeSuspFrame(ptr, sz, saved, nil)
		for i, b := range buf {
			if b != 0 {
				t.Fatalf("size=%d byte %d not zeroed after FreeSuspFrame: got %#x", sz, i, b)
			}
		}
		if g.SlabCur != saved {
			t.Fatalf("size=%d SlabCur = %p, want saved %p", sz, g.SlabCur, saved)
		}
	}
}

func TestRetakeSyscallsStepCapsSingleIdleStep(t *testing.T) {
	s := newTestScheduler(t, 1)
	g := &G{Sched: s, curP: &s.ps[0]}
	atomicStoreU32(&s.multiG, 1)
	s.EnterSyscall(g)
	s.pushGlobal(&G{Sched: s})

	lastTicks := make([]uint32, 1)
	stuckUs := make([]uint32, 1)

	// Tick 1: first observation of syscallTick records tick and returns false.
	if s.RetakeSyscallsStep(lastTicks, stuckUs, 2000) {
		t.Fatal("first check on fresh tick should return false")
	}
	// Tick 2: a single 2000us wakeup must cap credit at 250us (< 500us) so it
	// reports stuck without prematurely retaking P0 on a lone idle tick.
	if !s.RetakeSyscallsStep(lastTicks, stuckUs, 2000) {
		t.Fatal("second check on same tick should return true")
	}
	if got := atomicLoadU32(&s.ps[0].inSyscall); got != 1 {
		t.Fatalf("premature retake on single 2000us step: inSyscall=%d (stuckUs=%d)", got, stuckUs[0])
	}
	if stuckUs[0] != 251 {
		t.Fatalf("stuckUs after capped 2000us step = %d, want 251", stuckUs[0])
	}
	// Tick 3: a follow-up check confirming the syscall is genuinely stuck
	// crosses 500us and retakes P0.
	if !s.RetakeSyscallsStep(lastTicks, stuckUs, 250) {
		t.Fatal("third check on same tick should return true")
	}
	if got := atomicLoadU32(&s.ps[0].inSyscall); got != 2 {
		t.Fatalf("inSyscall after confirmed stuck tick = %d, want 2", got)
	}
	atomicStoreU32(&s.ps[0].inSyscall, 0)
	s.Stop()
}

func TestFinishYieldGSkipsWakeWhenSoloRunnable(t *testing.T) {
	s := newTestScheduler(t, 2)
	defer s.Stop()
	p := &s.ps[0]
	atomicStoreU32(&s.pendingWake, 0)

	g1 := &G{Sched: s, curP: p, yielded: true}
	s.finishYieldG(p, g1)
	if atomicLoadU32(&s.pendingWake) != 0 {
		t.Fatal("finishYieldG set pendingWake when g1 was the sole runnable G")
	}

	g2 := &G{Sched: s, curP: p, yielded: true}
	s.finishYieldG(p, g2)
	if atomicLoadU32(&s.pendingWake) == 0 {
		t.Fatal("finishYieldG did not set pendingWake when multiple Gs were queued")
	}
}

func TestWakeForTimerCASDeduplicatesDeadlines(t *testing.T) {
	s := newTestScheduler(t, 2)
	defer s.Stop()
	atomicStoreI64(&s.idleMs, 1)
	atomicStoreI64(&s.parkedTimerUntil, maxTimerUntil)

	// First earlier deadline lowers parkedTimerUntil via CAS.
	s.wakeForTimer(5_000_000_000)
	if got := atomicLoadI64(&s.parkedTimerUntil); got != 5_000_000_000 {
		t.Fatalf("parkedTimerUntil = %d, want 5000000000", got)
	}
	// Later or equal deadline must leave parkedTimerUntil unchanged.
	s.wakeForTimer(6_000_000_000)
	if got := atomicLoadI64(&s.parkedTimerUntil); got != 5_000_000_000 {
		t.Fatalf("parkedTimerUntil changed on later deadline: %d", got)
	}
	// Strictly earlier deadline lowers it further.
	s.wakeForTimer(2_000_000_000)
	if got := atomicLoadI64(&s.parkedTimerUntil); got != 2_000_000_000 {
		t.Fatalf("parkedTimerUntil = %d, want 2000000000", got)
	}
	atomicStoreI64(&s.idleMs, 0)
}

func TestStealHalfTryLockSkipsContendedVictim(t *testing.T) {
	s := newTestScheduler(t, 2)
	defer s.Stop()
	p0, p1 := &s.ps[0], &s.ps[1]
	g1 := &G{Sched: s}
	g2 := &G{Sched: s}
	p1.pushLocal(g1, false)
	p1.pushLocal(g2, false)

	// Hold victim's spinLock; stealHalf must immediately return nil via tryLock.
	p1.mu.lock()
	got := p0.stealHalf(p1, true)
	p1.mu.unlock()
	if got != nil {
		t.Fatalf("stealHalf stole %v while victim.mu was held", got)
	}
	// Once released, stealHalf succeeds normally.
	if got := p0.stealHalf(p1, true); got == nil {
		t.Fatal("stealHalf failed to steal after victim.mu was released")
	}
}
