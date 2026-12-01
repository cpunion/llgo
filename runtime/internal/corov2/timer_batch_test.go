package corov2

import (
	"testing"
	"unsafe"
)

func TestFireDueSleepBurstBeforeCallback(t *testing.T) {
	s := NewScheduler(2, Hooks{NowNs: func() int64 { return 100 }})
	p := &s.ps[0]
	for i := 0; i < 40; i++ {
		g := &G{curP: p}
		s.StartSleep(g, int64(i+1), new(Timer))
		if !s.commitPark(g) {
			t.Fatal("sleep should park before its deadline")
		}
	}
	arming := &G{curP: p}
	s.StartSleep(arming, 41, new(Timer))
	later := &G{curP: p}
	s.StartSleep(later, 43, new(Timer))
	s.commitPark(later)
	callbackRan := false
	s.addTimer(later, &Timer{deadline: 142, heapIdx: -1, fnArg: func(unsafe.Pointer, uintptr, int64) {
		callbackRan = true
		if p.ringCount != 40 || arming.parkState != parkWoken || later.parkState != parked {
			t.Fatal("the callback observed a missed or out-of-order sleep wake")
		}
	}})
	if got := s.fireDueTimersOnP(p, p, 144); got != 43 || !callbackRan || later.parkState != parkWoken {
		t.Fatal("the timer batch lost a sleep wake or callback")
	}
}

func TestYieldServicesDueLocalTimerBeforeResume(t *testing.T) {
	s := newTestScheduler(t, 1)
	now := int64(100)
	s.hooks.NowNs = func() int64 { return now }
	fired := false
	s.AfterFunc(10, 0, func() { fired = true })
	s.Spawn(nil, runMockCoro(s,
		func(g *G, _ *mockFrame) bool {
			now = 111
			g.MarkYield()
			return true
		},
		func(_ *G, _ *mockFrame) bool {
			if !fired {
				t.Error("yielded goroutine resumed before the timer that was already due")
			}
			return false
		},
	))
	s.RunUntilIdle()
}

func TestTimerWakeBatchPreservesHandoff(t *testing.T) {
	s := newTestScheduler(t, 2)
	p := &s.ps[0]
	runnext := new(G)
	p.pushLocal(runnext, true)
	for i := 0; i < localRunqCap-2; i++ {
		p.pushLocal(new(G), false)
	}
	first, second, overflow := &G{parkState: parked}, &G{parkState: parked}, &G{parkState: parked}
	arming := &G{parkState: parkArmed}
	callbackRan := false
	s.deliverTimers(p, []firedTimer{
		{waitG: first}, {waitG: arming}, {waitG: second}, {waitG: overflow},
		{fnArg: func(unsafe.Pointer, uintptr, int64) {
			callbackRan = true
			if p.runnext != runnext || p.ring[localRunqCap-2] != first || p.ring[localRunqCap-1] != second {
				t.Fatal("callback observed an incomplete or reordered local wake batch")
			}
			if atomicLoadI64(&s.globalCount) != 1 || s.popGlobal(nil) != overflow {
				t.Fatal("overflow sleeper was not available in the global queue")
			}
		}},
	})
	if !callbackRan || atomicLoadU32(&arming.parkState) != parkWoken || s.commitPark(arming) {
		t.Fatal("batch lost a callback or wake that preceded park commit")
	}
}
