package corov2

import "testing"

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
		{fn: func() {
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
