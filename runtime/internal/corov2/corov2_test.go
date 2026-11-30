package corov2

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestAllocGUsesAndClearsFreshBatchLinks(t *testing.T) {
	s := newTestScheduler(t, 1)
	p := &s.ps[0]
	objects := new([2]G)
	*(*unsafe.Pointer)(unsafe.Pointer(&objects[0])) = unsafe.Pointer(&objects[1])
	refills := 0
	s.hooks.AllocGList = func(size uintptr) unsafe.Pointer {
		if size != unsafe.Sizeof(G{}) {
			t.Fatalf("fresh allocation size = %d", size)
		}
		refills++
		if refills == 1 {
			return unsafe.Pointer(&objects[0])
		}
		return nil
	}
	for i := range objects {
		g := p.allocG(s)
		if g != &objects[i] || g.Sched != s || g.SlabCur == nil ||
			*(*unsafe.Pointer)(unsafe.Pointer(g)) != nil {
			t.Fatal("fresh object was not detached and initialized")
		}
	}
	if refills != 1 || p.freshG != nil {
		t.Fatal("a two-object batch did not serve two fresh allocations")
	}
	if g := p.allocG(s); refills != 2 || g.Sched != s || g.SlabCur == nil {
		t.Fatal("an empty allocator batch did not fall back to a normal allocation")
	}
}

// mockFrame simulates a stackless LLVM coroutine activation whose handle points
// to a step-function state machine.
type mockFrame struct {
	g      *G
	frame  Frame
	steps  []func(g *G, self *mockFrame) bool // return true if suspended, false if completed
	pc     int
	arenaP unsafe.Pointer
}

func runMockCoro(sched *Scheduler, steps ...func(g *G, self *mockFrame) bool) func(*G) unsafe.Pointer {
	return func(g *G) unsafe.Pointer {
		mf := &mockFrame{
			g:      g,
			steps:  steps,
			arenaP: sched.AllocFrame(g, 64, 16),
		}
		mf.frame.Handle = unsafe.Pointer(mf)
		return mf.step()
	}
}

func (mf *mockFrame) step() unsafe.Pointer {
	for mf.pc < len(mf.steps) {
		fn := mf.steps[mf.pc]
		mf.pc++
		if fn(mf.g, mf) {
			mf.g.PushSuspendFrame(&mf.frame)
			return mf.frame.Handle
		}
	}
	mf.g.Sched.FreeFrame(mf.g, mf.arenaP)
	mf.arenaP = nil
	mf.g.Completed = 1
	return nil
}

func newTestScheduler(t *testing.T, maxProcs int) *Scheduler {
	t.Helper()
	return NewScheduler(maxProcs, Hooks{
		Resume: func(handle unsafe.Pointer) {
			mf := (*mockFrame)(handle)
			mf.step()
		},
	})
}

func TestStructLayoutsAndGInlineArena(t *testing.T) {
	word := unsafe.Sizeof(uintptr(0))
	if sz := unsafe.Sizeof(G{}); sz > 384 {
		t.Fatalf("sizeof(G) = %d, want <= 384", sz)
	}
	if sz := unsafe.Sizeof(Waiter{}); sz > 8*word {
		t.Fatalf("sizeof(Waiter) = %d, want <= %d", sz, 8*word)
	}
	if sz := unsafe.Sizeof(SelectState{}); sz > 4*word {
		t.Fatalf("sizeof(SelectState) = %d, want <= %d", sz, 4*word)
	}
	if sz := unsafe.Sizeof(Timer{}); sz > 12*word {
		t.Fatalf("sizeof(Timer) = %d, want <= %d", sz, 12*word)
	}
	var g G
	g.InitInlineArena()
	if off := unsafe.Offsetof(g.Preempt); off != 0 {
		t.Fatalf("G.Preempt offset = %d, want 0", off)
	}
	if off := unsafe.Offsetof(g.SlabCur); off != 8 {
		t.Fatalf("G.SlabCur offset = %d, want 8", off)
	}
	if off := unsafe.Offsetof(g.SlabEnd); off != 8+word {
		t.Fatalf("G.SlabEnd offset = %d, want %d", off, 8+word)
	}
	// Exercise inline allocation -> overflow -> spare reuse -> unwind back to inline.
	p1 := g.AllocFrameSlow(160, 16, nil)
	if g.ovfCur != nil {
		t.Fatalf("expected 160B frame to fit inline")
	}
	p2 := g.AllocFrameSlow(256, 16, nil)
	if g.ovfCur == nil {
		t.Fatalf("expected 256B child frame to allocate overflow slab")
	}
	g.FreeFrameSlow(p2, 256, nil)
	// Freeing parent p1 crosses boundary and caches empty overflow slab in ovfSpare.
	g.FreeFrameSlow(p1, 160, nil)
	if g.ovfCur != nil || g.ovfSpare == nil {
		t.Fatalf("expected unwind back to inline with cached spare slab: ovfCur=%v ovfSpare=%v", g.ovfCur, g.ovfSpare)
	}
	// Next overflow reuses spare without allocating.
	spareBase := g.ovfSpare.base
	p3 := g.AllocFrameSlow(256, 16, nil)
	if g.ovfCur == nil || g.ovfCur.base != spareBase {
		t.Fatalf("expected overflow allocation to reuse cached spare slab")
	}
	g.FreeFrameSlow(p3, 256, nil)
	g.ResetArena(true, nil)
	if g.ovfCur != nil || g.ovfSpare == nil || g.ovfSpare.base != spareBase {
		t.Fatalf("ResetArena(true) should retain small cached spare slab: ovfCur=%v ovfSpare=%v", g.ovfCur, g.ovfSpare)
	}
	g.ResetArena(false, nil)
	if g.ovfCur != nil || g.ovfSpare != nil {
		t.Fatalf("ResetArena(false) left overflow slabs attached")
	}
}

func TestArenaLIFOAndGrowthAndZeroing(t *testing.T) {
	var a Arena
	ptrs := make([]unsafe.Pointer, 0, 128)
	aligns := []uintptr{8, 16, 32, 64}
	for i := 0; i < 128; i++ {
		al := aligns[i%len(aligns)]
		sz := uintptr(24 + (i%7)*16)
		p := a.Alloc(sz, al, nil)
		if uintptr(p)%al != 0 {
			t.Fatalf("alloc %d: ptr %p not aligned to %d", i, p, al)
		}
		// Fill with non-zero pattern.
		b := unsafe.Slice((*byte)(p), sz)
		for j := range b {
			b[j] = byte(0xA5 ^ i)
		}
		ptrs = append(ptrs, p)
	}
	if a.SlabCount < 2 {
		t.Fatalf("expected slab growth, SlabCount=%d", a.SlabCount)
	}

	// LIFO free: verify zeroing and slab reclamation.
	for i := len(ptrs) - 1; i >= 0; i-- {
		a.Free(ptrs[i], nil)
	}
	if a.CurBytes != 0 {
		t.Fatalf("CurBytes after full LIFO free = %d, want 0", a.CurBytes)
	}
	if a.SlabCount != 1 {
		t.Fatalf("SlabCount after popping overflow slabs = %d, want 1 (base slab retained)", a.SlabCount)
	}
	// Verify next allocation receives zeroed memory.
	p2 := a.Alloc(64, 16, nil)
	for i, v := range unsafe.Slice((*byte)(p2), 64) {
		if v != 0 {
			t.Fatalf("byte %d not zeroed after free: got %#x", i, v)
		}
	}
	a.Free(p2, nil)

	// Non-LIFO free & oversized frame safety.
	pA := a.Alloc(32, 8, nil)
	pB := a.Alloc(32, 8, nil)
	pBig := a.Alloc(DefaultMaxSlab*2, 64, nil)
	if uintptr(pBig)%64 != 0 {
		t.Fatalf("oversized frame not 64-byte aligned: %p", pBig)
	}
	a.Free(pA, nil) // out-of-order
	a.Free(pBig, nil)
	a.Free(pB, nil)
	if a.CurBytes != 0 {
		t.Fatalf("CurBytes after non-LIFO + oversized free = %d, want 0", a.CurBytes)
	}

	a.Reset(nil)
	if a.SlabCount != 0 {
		t.Fatalf("SlabCount after Reset = %d, want 0", a.SlabCount)
	}
}

func TestSchedSyncAndAsyncSuspendSplice(t *testing.T) {
	sched := newTestScheduler(t, 2)
	var trace []string
	var mu sync.Mutex
	record := func(s string) {
		mu.Lock()
		trace = append(trace, s)
		mu.Unlock()
	}

	descOuter := &FrameDesc{Name: "outer", File: "test.go"}
	descInner := &FrameDesc{Name: "inner", File: "test.go"}

	sched.Spawn(nil, runMockCoro(sched,
		func(g *G, outer *mockFrame) bool {
			outer.frame.Desc = descOuter
			outer.frame.Line = 10
			record("outer:start")
			// Eagerly call inner frame; inner suspends via yield.
			inner := &mockFrame{
				g:      g,
				arenaP: sched.AllocFrame(g, 48, 8),
				steps: []func(*G, *mockFrame) bool{
					func(g *G, self *mockFrame) bool {
						self.frame.Desc = descInner
						self.frame.Line = 20
						record("inner:before-yield")
						g.MarkYield()
						return true
					},
					func(g *G, self *mockFrame) bool {
						record("inner:resumed")
						return false
					},
				},
			}
			inner.frame.Handle = unsafe.Pointer(inner)
			if inner.step() != nil {
				// Inner suspended -> outer suspends too!
				return true
			}
			return false
		},
		func(g *G, outer *mockFrame) bool {
			record("outer:resumed-after-inner")
			return false
		},
	))

	sched.RunUntilIdle()

	want := []string{"outer:start", "inner:before-yield", "inner:resumed", "outer:resumed-after-inner"}
	if len(trace) != len(want) {
		t.Fatalf("trace=%v, want %v", trace, want)
	}
	for i := range want {
		if trace[i] != want[i] {
			t.Fatalf("trace[%d]=%q, want %q (full=%v)", i, trace[i], want[i], trace)
		}
	}
}

func TestSchedMultiPWorkStealingAndPreempt(t *testing.T) {
	sched := newTestScheduler(t, 4)
	const N = 2000
	var completed int64

	for i := 0; i < N; i++ {
		sched.Spawn(nil, runMockCoro(sched,
			func(g *G, _ *mockFrame) bool {
				g.MarkYield()
				return true
			},
			func(g *G, _ *mockFrame) bool {
				if atomic.AddInt64(&completed, 1) == N/2 {
					sched.PreemptAll()
				}
				return false
			},
		))
	}

	sched.RunUntilIdle()
	if got := atomic.LoadInt64(&completed); got != N {
		t.Fatalf("completed = %d, want %d", got, N)
	}
	if got := sched.LiveGoroutines(); got != 0 {
		t.Fatalf("LiveGoroutines = %d, want 0", got)
	}
}

func TestSchedParkReadyRaceStress(t *testing.T) {
	// Repeatedly race Ready() from another goroutine against ArmPark() + unwind.
	sched := newTestScheduler(t, 4)
	const pairs = 1000
	var done int64

	for i := 0; i < pairs; i++ {
		ch := NewChan(8, 0, nil)
		val := int64(i + 1)
		sched.Spawn(nil, func(g *G) unsafe.Pointer {
			var w Waiter
			var out int64
			return runMockCoro(sched,
				func(g *G, _ *mockFrame) bool {
					if rOK, ok := ch.RecvStart(g, unsafe.Pointer(&out), &w); ok {
						if !rOK || out != val {
							t.Errorf("sync recv got (%v, %d), want (true, %d)", rOK, out, val)
						}
						return false
					}
					return true
				},
				func(g *G, _ *mockFrame) bool {
					if w.Status != WaitPending && (!w.Status.RecvOK() || out != val) {
						t.Errorf("async recv got (%v, %d), want (ok, %d)", w.Status, out, val)
					}
					atomic.AddInt64(&done, 1)
					return false
				},
			)(g)
		})
		sched.Spawn(nil, func(g *G) unsafe.Pointer {
			var w Waiter
			v := val
			return runMockCoro(sched,
				func(g *G, _ *mockFrame) bool {
					if ok, closed := ch.SendStart(g, unsafe.Pointer(&v), &w); ok {
						if closed {
							t.Errorf("unexpected closed send")
						}
						return false
					}
					return true
				},
				func(g *G, _ *mockFrame) bool {
					if w.Status.PanicOnWake() {
						t.Errorf("unexpected panic on wake")
					}
					return false
				},
			)(g)
		})
	}

	sched.RunUntilIdle()
	if got := atomic.LoadInt64(&done); got != pairs {
		t.Fatalf("completed pairs = %d, want %d", got, pairs)
	}
}

func TestChanBufferedCloseAndOrder(t *testing.T) {
	sched := newTestScheduler(t, 4)
	ch := NewChan(8, 4, nil)
	const count = 200
	var sum int64
	var closedRecvSawFalse int32

	// Producer sends 1..count then closes.
	sched.Spawn(nil, func(g *G) unsafe.Pointer {
		var w Waiter
		i := int64(1)
		var mf *mockFrame
		mf = &mockFrame{
			g:      g,
			arenaP: sched.AllocFrame(g, 64, 8),
			steps: []func(*G, *mockFrame) bool{
				func(g *G, self *mockFrame) bool {
					for i <= count {
						v := i
						ok, closed := ch.SendStart(g, unsafe.Pointer(&v), &w)
						if closed {
							t.Errorf("unexpected close during send")
							return false
						}
						if !ok {
							self.pc-- // re-enter after wake to advance i
							i++
							return true
						}
						i++
					}
					if ok, msg := ch.Close(g); !ok {
						t.Errorf("Close failed: %s", msg)
					}
					return false
				},
			},
		}
		mf.frame.Handle = unsafe.Pointer(mf)
		return mf.step()
	})

	// Consumer receives until closed.
	sched.Spawn(nil, func(g *G) unsafe.Pointer {
		var w Waiter
		var v int64
		var parked bool
		var mf *mockFrame
		mf = &mockFrame{
			g:      g,
			arenaP: sched.AllocFrame(g, 64, 8),
			steps: []func(*G, *mockFrame) bool{
				func(g *G, self *mockFrame) bool {
					if parked {
						parked = false
						if !w.Status.RecvOK() {
							atomic.StoreInt32(&closedRecvSawFalse, 1)
							return false
						}
						atomic.AddInt64(&sum, v)
					}
					for {
						rOK, ok := ch.RecvStart(g, unsafe.Pointer(&v), &w)
						if !ok {
							parked = true
							self.pc--
							return true
						}
						if !rOK {
							atomic.StoreInt32(&closedRecvSawFalse, 1)
							return false
						}
						atomic.AddInt64(&sum, v)
					}
				},
			},
		}
		mf.frame.Handle = unsafe.Pointer(mf)
		return mf.step()
	})

	sched.RunUntilIdle()
	want := int64(count * (count + 1) / 2)
	if sum != want {
		t.Fatalf("sum = %d, want %d", sum, want)
	}
	if atomic.LoadInt32(&closedRecvSawFalse) != 1 {
		t.Fatalf("expected receiver to observe closed channel")
	}
}

func TestSelectBlockingAndContention(t *testing.T) {
	sched := newTestScheduler(t, 4)
	chA := NewChan(8, 0, nil)
	chB := NewChan(8, 0, nil)
	const N = 200
	var gotSum int64

	// Two senders.
	for idx, ch := range []*Chan{chA, chB} {
		c := ch
		base := int64(idx*1000 + 1)
		sched.Spawn(nil, func(g *G) unsafe.Pointer {
			var w Waiter
			i := int64(0)
			return runMockCoro(sched, func(g *G, self *mockFrame) bool {
				for i < N/2 {
					v := base + i
					ok, _ := c.SendStart(g, unsafe.Pointer(&v), &w)
					i++
					if !ok {
						self.pc--
						return true
					}
				}
				return false
			})(g)
		})
	}

	// Receiver using blocking Select across {nil, chA, chB}.
	sched.Spawn(nil, func(g *G) unsafe.Pointer {
		var state SelectState
		var waiters [3]Waiter
		var vA, vB int64
		var parked bool
		received := 0
		return runMockCoro(sched, func(g *G, self *mockFrame) bool {
			if parked {
				parked = false
				SelectCleanup(waiters[:])
				switch state.Chosen {
				case 1:
					atomic.AddInt64(&gotSum, vA)
				case 2:
					atomic.AddInt64(&gotSum, vB)
				default:
					t.Errorf("unexpected chosen branch %d", state.Chosen)
				}
				received++
			}
			for received < N {
				ops := []SelectOp{
					{C: nil, Val: nil, Send: false},
					{C: chA, Val: unsafe.Pointer(&vA), Send: false},
					{C: chB, Val: unsafe.Pointer(&vB), Send: false},
				}
				chosen, _, done, _ := SelectStart(g, ops, &state, waiters[:])
				if !done {
					parked = true
					self.pc--
					return true
				}
				switch chosen {
				case 1:
					atomic.AddInt64(&gotSum, vA)
				case 2:
					atomic.AddInt64(&gotSum, vB)
				}
				received++
			}
			return false
		})(g)
	})

	sched.RunUntilIdle()
	var want int64
	for i := int64(0); i < N/2; i++ {
		want += (1 + i) + (1001 + i)
	}
	if gotSum != want {
		t.Fatalf("select sum = %d, want %d", gotSum, want)
	}
}

func TestTimersSleepStopAndReset(t *testing.T) {
	sched := newTestScheduler(t, 2)
	var slept int32
	var cancelledFired int32
	var resetFired int32

	cancelled := sched.AfterFunc(int64(20*time.Millisecond), 0, func() {
		atomic.StoreInt32(&cancelledFired, 1)
	})
	if !sched.StopTimer(cancelled) {
		t.Fatal("expected StopTimer to return true")
	}
	if sched.StopTimer(cancelled) {
		t.Fatal("second StopTimer should return false")
	}

	resetT := sched.AfterFunc(int64(5*time.Second), 0, func() {
		atomic.StoreInt32(&resetFired, 1)
	})
	if !sched.ResetTimer(resetT, int64(10*time.Millisecond)) {
		t.Fatal("expected ResetTimer to return true")
	}

	start := time.Now()
	sched.Spawn(nil, func(g *G) unsafe.Pointer {
		var tm Timer
		return runMockCoro(sched,
			func(g *G, _ *mockFrame) bool {
				return !sched.StartSleep(g, int64(25*time.Millisecond), &tm)
			},
			func(g *G, _ *mockFrame) bool {
				atomic.StoreInt32(&slept, 1)
				return false
			},
		)(g)
	})

	sched.RunUntilIdle()
	elapsed := time.Since(start)
	if atomic.LoadInt32(&slept) != 1 {
		t.Fatal("sleeper did not wake")
	}
	if elapsed < 20*time.Millisecond {
		t.Fatalf("sleep woke too early: %v", elapsed)
	}
	if atomic.LoadInt32(&cancelledFired) != 0 {
		t.Fatal("cancelled timer fired")
	}
	if atomic.LoadInt32(&resetFired) != 1 {
		t.Fatal("reset timer did not fire")
	}
}

func TestSemaMutualExclusion(t *testing.T) {
	sched := newTestScheduler(t, 4)
	var sem Sema
	sem.Init(1)
	const workers = 32
	const iters = 50
	var counter int64
	var active int32

	for i := 0; i < workers; i++ {
		sched.Spawn(nil, func(g *G) unsafe.Pointer {
			var w SemaWaiter
			iter := 0
			holding := false
			return runMockCoro(sched, func(g *G, self *mockFrame) bool {
				for iter < iters {
					if !holding {
						if !sem.AcquireStart(g, &w, false) {
							holding = true
							self.pc--
							return true
						}
						holding = true
					}
					if atomic.AddInt32(&active, 1) != 1 {
						t.Errorf("mutual exclusion violated!")
					}
					counter++
					atomic.AddInt32(&active, -1)
					holding = false
					iter++
					sem.Release(g)
				}
				return false
			})(g)
		})
	}

	sched.RunUntilIdle()
	if counter != workers*iters {
		t.Fatalf("counter = %d, want %d", counter, workers*iters)
	}
}

func TestPanicRecoverAndGoexitState(t *testing.T) {
	var g G
	tok1 := g.AllocRecoverToken()
	tok2 := g.AllocRecoverToken()
	if tok1 == 0 || tok2 == tok1 {
		t.Fatalf("invalid tokens: %d, %d", tok1, tok2)
	}

	g.BeginPanic("boom")
	g.SetRecoverToken(tok1)
	// Wrong token must fail.
	if _, ok := g.TryRecover(tok2); ok {
		t.Fatal("recover succeeded with wrong token")
	}
	// Right token must succeed and clear panic state.
	val, ok := g.TryRecover(tok1)
	if !ok || val != "boom" {
		t.Fatalf("TryRecover = (%v, %v), want (boom, true)", val, ok)
	}
	if g.Panicking != 0 {
		t.Fatal("Panicking still set after recover")
	}

	// Goexit must NOT be recoverable.
	g.BeginGoexit()
	g.SetRecoverToken(tok2)
	if _, ok := g.TryRecover(tok2); ok {
		t.Fatal("recover must not catch Goexit")
	}
	if g.Goexiting == 0 || g.Panicking == 0 {
		t.Fatal("Goexit flags cleared unexpectedly")
	}
}

func Test100kParkedGoroutinesAndWakeup(t *testing.T) {
	const N = 100_000
	sched := newTestScheduler(t, 4)
	ch := NewChan(8, 0, nil)
	var parkedCount int64
	var wokenCount int64

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	// Spawn 100k goroutines that each park on ch.
	for i := 0; i < N; i++ {
		sched.Spawn(nil, func(g *G) unsafe.Pointer {
			var w Waiter
			var out int64
			return runMockCoro(sched,
				func(g *G, _ *mockFrame) bool {
					atomic.AddInt64(&parkedCount, 1)
					_, ok := ch.RecvStart(g, unsafe.Pointer(&out), &w)
					return !ok
				},
				func(g *G, _ *mockFrame) bool {
					atomic.AddInt64(&wokenCount, 1)
					return false
				},
			)(g)
		})
	}

	// Coordinator goroutine waits until all 100k have entered RecvStart, measures
	// memory, then closes ch to wake all 100k cleanly.
	sched.Spawn(nil, func(g *G) unsafe.Pointer {
		var tm Timer
		return runMockCoro(sched, func(g *G, self *mockFrame) bool {
			if atomic.LoadInt64(&parkedCount) < N {
				self.pc--
				return !sched.StartSleep(g, int64(2*time.Millisecond), &tm)
			}
			runtime.GC()
			runtime.ReadMemStats(&mAfter)
			ch.Close(g)
			return false
		})(g)
	})

	sched.RunUntilIdle()
	if got := atomic.LoadInt64(&wokenCount); got != N {
		t.Fatalf("woken = %d, want %d", got, N)
	}
	var deltaMiB float64
	if mAfter.HeapAlloc > mBefore.HeapAlloc {
		deltaMiB = float64(mAfter.HeapAlloc-mBefore.HeapAlloc) / (1024 * 1024)
	}
	t.Logf("100k parked corov2 Gs (with Go test mockFrame overhead): HeapAlloc delta = %.1f MiB", deltaMiB)
}

// TestRunMainPreemptsTightLoopDaemonAcrossManyPs reproduces the issue30977
// shutdown race: a tight-loop daemon goroutine (yielding only when g.Preempt!=0)
// runs concurrently with a short main goroutine across 16 Ps. Without the
// Dekker shutdown check in execG, main's one-shot PreemptAll() can miss the
// daemon while it transitions through findRunnable/execG, deadlocking RunMain.
func TestRunMainPreemptsTightLoopDaemonAcrossManyPs(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		sched := newTestScheduler(t, 16)
		done := make(chan struct{})
		go func() {
			defer close(done)
			sched.RunMain(func(mainG *G) unsafe.Pointer {
				// Spawn tight-loop daemon that only yields when Preempt != 0.
				sched.Spawn(mainG, func(dg *G) unsafe.Pointer {
					return runMockCoro(sched, func(g *G, self *mockFrame) bool {
						for atomic.LoadUint32(&g.Preempt) == 0 {
							runtime.Gosched()
						}
						g.MarkYield()
						self.pc--
						return true
					})(dg)
				})
				// Main yields several times to force cross-P handoff, then exits.
				steps := 0
				return runMockCoro(sched, func(g *G, self *mockFrame) bool {
					steps++
					if steps < 8 {
						g.MarkYield()
						self.pc--
						return true
					}
					return false
				})(mainG)
			})
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			sched.Stop()
			t.Fatalf("iter %d: RunMain hung waiting for tight-loop daemon to be preempted", iter)
		}
	}
}

func TestSchedulerShutdownModes(t *testing.T) {
	sched := newTestScheduler(t, 1)
	atomicStoreI64(&sched.liveGs, 1)
	sched.exitOnMain = true
	if sched.IsDone() {
		t.Fatal("scheduler stopped before main exited")
	}
	atomicOrU32(&sched.shutdown, shutdownMainExited)
	if !sched.IsDone() {
		t.Fatal("main exit did not stop the workers")
	}
	sched.exitOnMain = false
	if sched.IsDone() {
		t.Fatal("draining stopped with a live goroutine")
	}
	sched.Stop()
	if !sched.IsDone() || atomicLoadU32(&sched.shutdown) != shutdownRequested|shutdownMainExited {
		t.Fatal("Stop did not preserve both shutdown flags")
	}
}

func TestChanLockBoundedBackoffUnderContention(t *testing.T) {
	var mu spinLock
	var counter int64
	const workers = 8
	const iters = 5000
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				mu.lockChan()
				counter++
				mu.unlock()
			}
		}()
	}
	wg.Wait()
	if counter != workers*iters {
		t.Fatalf("counter = %d, want %d", counter, workers*iters)
	}
}

func TestFreeSuspFrameRewindAndNoLeak(t *testing.T) {
	var g G
	g.InitInlineArena()
	allocFast := func(sz uintptr) unsafe.Pointer {
		sz = (sz + 15) &^ 15
		if uintptr(g.SlabCur)+sz <= g.SlabEnd {
			p := g.SlabCur
			g.SlabCur = unsafe.Add(p, sz)
			return p
		}
		return g.AllocFrameSlow(sz, 16, nil)
	}
	// Outer caller frame A stays live across 10,000 simulated EAGAIN suspensions
	// with 3 nested .susp wrappers + overflow slab spills.
	frameA := allocFast(96)
	savedCur0 := g.SlabCur
	for i := 0; i < 10000; i++ {
		// Simulate W1 -> W2 -> W3 -> C (320B overflow) suspending, then
		// W3.susp (128B), W2.susp (128B), W1.susp (128B) allocating lazily.
		cFrame := allocFast(320)
		w3 := allocFast(128)
		w2 := allocFast(128)
		w1 := allocFast(128)
		*(*uint64)(cFrame) = 0xdeadbeef
		*(*uint64)(w1) = 0xcafebabe

		// Resume order: C finishes, then W3.susp, then W2.susp, then W1.susp.
		g.FreeFrameSlow(cFrame, 320, nil)
		g.FreeSuspFrame(w3, 128, savedCur0, nil)
		g.FreeSuspFrame(w2, 128, savedCur0, nil)
		if g.SlabCur == savedCur0 {
			t.Fatalf("iter %d: inner .susp rewound slab prematurely while W1 still live", i)
		}
		g.FreeSuspFrame(w1, 128, savedCur0, nil)
		if g.SlabCur != savedCur0 || g.ovfCur != nil {
			t.Fatalf("iter %d: slab leaked: cur=%p want %p ovf=%v", i, g.SlabCur, savedCur0, g.ovfCur)
		}
	}
	g.FreeFrameSlow(frameA, 96, nil)
	g.ResetArena(false, nil)
}

// TestLocalRunqFairnessUnderContinuousRunnext verifies that continuous LIFO
// runnext replenishment cannot starve goroutines waiting at the head of p.ring,
// while leaving empty-ring runnext handoffs untouched.
func TestLocalRunqFairnessUnderContinuousRunnext(t *testing.T) {
	// Part 1: Direct P.popLocal() contract check with multi-P budget.
	var p P
	p.init(0, maxRunnextStreak)
	waiter1 := &G{ID: 1}
	waiter2 := &G{ID: 2}
	hot := &G{ID: 3}

	// Empty ring: runnext pops immediately and streak stays 0.
	for i := 0; i < maxRunnextStreak*3; i++ {
		if _, _, _, ovf := p.pushLocal(hot, true); ovf {
			t.Fatalf("unexpected overflow pushing hot")
		}
		if got := p.popLocal(); got != hot {
			t.Fatalf("empty ring iter %d: got %v, want hot", i, got)
		}
		if p.runnextStreak != 0 {
			t.Fatalf("empty ring iter %d: runnextStreak=%d, want 0", i, p.runnextStreak)
		}
	}

	// Populate ring with [waiter1, waiter2] and keep replenishing runnext with hot.
	p.pushLocal(waiter1, false)
	p.pushLocal(waiter2, false)
	for round, wantWaiter := range []*G{waiter1, waiter2} {
		for i := 0; i < maxRunnextStreak; i++ {
			if p.runnext == nil {
				p.pushLocal(hot, true)
			}
			if got := p.popLocal(); got != hot {
				t.Fatalf("round %d step %d: got %v, want hot before budget reached", round, i, got)
			}
		}
		// Replenish runnext once more; budget is now exhausted so FIFO head must win,
		// leaving hot intact in p.runnext.
		p.pushLocal(hot, true)
		if got := p.popLocal(); got != wantWaiter {
			t.Fatalf("round %d fairness step: got %v, want FIFO head %v", round, got, wantWaiter)
		}
		if p.runnext != hot || p.runnextStreak != 0 {
			t.Fatalf("round %d after FIFO pop: runnext=%v (want hot), streak=%d (want 0)", round, p.runnext, p.runnextStreak)
		}
	}
	if got := p.popLocal(); got != hot {
		t.Fatalf("final drain: got %v, want hot", got)
	}
	if got := p.popLocal(); got != nil {
		t.Fatalf("expected empty P, got %v", got)
	}

	// Part 2: End-to-end 1-P scheduler test under continuous channel ping-pong
	// replenishing runnext while a ready waiter sits in p.ring.
	sched := newTestScheduler(t, 1)
	chA := NewChan(8, 0, nil)
	chB := NewChan(8, 0, nil)
	const exchangesTotal = maxRunnextStreakSingleP
	var exchanges int64
	var waiterAt int64 = -1

	spawnWaiter := func(from *G) {
		sched.Spawn(from, func(wg *G) unsafe.Pointer {
			return runMockCoro(sched, func(g *G, _ *mockFrame) bool {
				atomic.StoreInt64(&waiterAt, atomic.LoadInt64(&exchanges))
				return false
			})(wg)
		})
	}
	spawnPong := func(from *G) {
		sched.Spawn(from, func(qg *G) unsafe.Pointer {
			var i int
			var spawnedWaiter bool
			var phase int // 0=start recvA, 1=start sendB
			var v int64
			var w Waiter
			return runMockCoro(sched, func(g *G, self *mockFrame) bool {
				if !spawnedWaiter {
					spawnedWaiter = true
					// Put waiter into p.runnext; chA.RecvStart below wakes ping into
					// p.runnext, deterministically displacing waiter into p.ring.
					spawnWaiter(g)
				}
				for i < exchangesTotal {
					if phase == 0 {
						phase = 1
						w = Waiter{}
						if _, ok := chA.RecvStart(g, unsafe.Pointer(&v), &w); !ok {
							self.pc--
							return true
						}
					}
					phase = 0
					i++
					w = Waiter{}
					if ok, _ := chB.SendStart(g, unsafe.Pointer(&v), &w); !ok {
						self.pc--
						return true
					}
				}
				return false
			})(qg)
		})
	}

	sched.Spawn(nil, func(pg *G) unsafe.Pointer {
		var i int
		var spawnedPong bool
		var phase int // 0=start sendA, 1=start recvB, 2=finish exchange
		var v int64
		var w Waiter
		return runMockCoro(sched, func(g *G, self *mockFrame) bool {
			if !spawnedPong {
				spawnedPong = true
				spawnPong(g)
			}
			for i < exchangesTotal {
				if phase == 0 {
					v = int64(i)
					phase = 1
					w = Waiter{}
					if ok, _ := chA.SendStart(g, unsafe.Pointer(&v), &w); !ok {
						self.pc--
						return true
					}
				}
				if phase == 1 {
					phase = 2
					w = Waiter{}
					if _, ok := chB.RecvStart(g, unsafe.Pointer(&v), &w); !ok {
						self.pc--
						return true
					}
				}
				phase = 0
				atomic.AddInt64(&exchanges, 1)
				i++
			}
			return false
		})(pg)
	})

	sched.RunUntilIdle()

	at := atomic.LoadInt64(&waiterAt)
	if at < 0 {
		t.Fatalf("waiter never ran")
	}
	if got := atomic.LoadInt64(&exchanges); got != exchangesTotal {
		t.Fatalf("exchanges = %d, want %d", got, exchangesTotal)
	}
	// Each ping-pong exchange performs 2 runnext handoffs; waiter must advance
	// well before the loop finishes (expected at ~maxRunnextStreakSingleP/2).
	maxExpected := int64(maxRunnextStreakSingleP/2) + 2
	if at > maxExpected {
		t.Fatalf("waiter starved in p.ring until exchange %d (want <= %d out of %d)", at, maxExpected, exchangesTotal)
	}
	t.Logf("displaced p.ring FIFO waiter ran at exchange %d / %d (singleP budget=%d)", at, exchangesTotal, maxRunnextStreakSingleP)
}

func TestLocalFairnessPollPreservesPendingHandoff(t *testing.T) {
	var p P
	p.init(0, maxRunnextStreakSingleP)
	wrapper := &Frame{Desc: &FrameDesc{Name: "main._llgo_coro_go$0$async"}}
	root := &Frame{Desc: &FrameDesc{Name: "main.work"}, Parent: wrapper}
	child := &Frame{Desc: root.Desc, Parent: root} // recursive activation shares the descriptor

	g := &G{Preempt: preemptFair, curP: &p, fairRoot: fairRootFrame(child)}
	if g.fairRoot != root {
		t.Fatalf("fairness root = %v, want %v", g.fairRoot, root)
	}
	if g.pollFairRoot(child) || g.fairYield {
		t.Fatal("a nested Go frame consumed the fairness request")
	}

	peer := &G{ID: 2}
	p.pushLocal(peer, true)
	if g.pollFairRoot(root) || g.fairYield {
		t.Fatal("fairness would interrupt a pending runnext handoff")
	}
	if got := p.popLocal(); got != peer {
		t.Fatalf("pending handoff = %v, want %v", got, peer)
	}
	if !g.pollFairRoot(root) || !g.fairYield {
		t.Fatal("outer loop with no pending handoff should yield locally")
	}

	g.fairYield = false
	g.Preempt = preemptFair
	g.MarkYield()
	if g.fairYield {
		t.Fatal("an explicit yield inherited an unconsumed fairness request")
	}
	g.Preempt = preemptNormal
	p.pushLocal(peer, true)
	if !g.pollFairRoot(child) || g.fairYield {
		t.Fatal("ordinary preemption should remain independent of local fairness")
	}
}

func TestOnBindPMutualExclusion(t *testing.T) {
	// Exact per-P mutual exclusion check with procs=1 + blocking syscall retake:
	// main worker owns P0, enters syscall (OnBindP(-1)), sysmon retakes P0 to
	// compWorker (OnBindP(0)), compWorker finishes and unbinds (OnBindP(-1)),
	// main worker exits syscall (OnBindP(0)), then exits workerLoop (OnBindP(-1)).
	var p0Owners atomic.Int32
	var p0Violations atomic.Int32
	var p0Binds atomic.Int32
	var p0Unbinds atomic.Int32

	var s1 *Scheduler
	s1 = NewScheduler(1, Hooks{
		OnBindP: func(pid int32) {
			if pid == 0 {
				p0Binds.Add(1)
				if p0Owners.Add(1) != 1 {
					p0Violations.Add(1)
				}
			} else if pid == -1 {
				p0Unbinds.Add(1)
				if p0Owners.Add(-1) != 0 {
					p0Violations.Add(1)
				}
			} else {
				p0Violations.Add(1)
			}
		},
	})

	compRan := make(chan struct{})
	releaseSyscall := make(chan struct{})
	s1.Spawn(nil, func(g *G) unsafe.Pointer {
		s1.Spawn(g, func(g2 *G) unsafe.Pointer {
			close(compRan)
			return nil
		})
		s1.EnterSyscall(g)
		<-releaseSyscall
		s1.ExitSyscall(g)
		return nil
	})
	done := make(chan struct{})
	go func() {
		s1.RunUntilIdle()
		close(done)
	}()

	lastTicks := make([]uint32, 1)
	sameCount := make([]uint32, 1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s1.RetakeSyscalls(lastTicks, sameCount)
		select {
		case <-compRan:
			goto retaken
		default:
			time.Sleep(time.Millisecond)
		}
	}
	t.Fatal("timed out waiting for syscall retake compensation worker")
retaken:
	close(releaseSyscall)
	<-done

	if v := p0Violations.Load(); v != 0 {
		t.Fatalf("OnBindP mutual exclusion violations = %d", v)
	}
	if p0Owners.Load() != 0 {
		t.Fatalf("p0Owners leaked = %d, want 0", p0Owners.Load())
	}
	if p0Binds.Load() < 3 || p0Binds.Load() != p0Unbinds.Load() {
		t.Fatalf("unbalanced OnBindP calls: binds=%d unbinds=%d", p0Binds.Load(), p0Unbinds.Load())
	}
}
