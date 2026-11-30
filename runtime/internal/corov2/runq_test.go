package corov2

import (
	"runtime"
	"testing"
	"time"
	"unsafe"
)

func TestLocalFIFOEnqueueWakesIdleWorker(t *testing.T) {
	s := newTestScheduler(t, 2)
	s.RunMain(func(parent *G) unsafe.Pointer {
		deadline := time.Now().Add(3 * time.Second)
		for atomicLoadI64(&s.idleMs) == 0 {
			if time.Now().After(deadline) {
				t.Error("peer worker did not enter the idle path")
				return nil
			}
			runtime.Gosched()
		}
		ran := make(chan struct{}, 2)
		fn := func(*G) unsafe.Pointer {
			ran <- struct{}{}
			return nil
		}
		s.Spawn(parent, fn)
		// The second spawn displaces the first into the FIFO. Hold the
		// current P until the idle peer takes that published work.
		s.Spawn(parent, fn)
		select {
		case <-ran:
		case <-time.After(3 * time.Second):
			t.Error("local FIFO work did not wake the idle peer")
		}
		return nil
	})
}

func TestGlobalRunqBatchFitsLocalRing(t *testing.T) {
	s := newTestScheduler(t, 2)
	p := &s.ps[0]
	for i := 0; i < localRunqCap-1; i++ {
		p.pushLocal(new(G), false)
	}
	first, second, third, fourth := new(G), new(G), new(G), new(G)
	for _, g := range []*G{first, second, third, fourth} {
		s.pushGlobal(g)
	}
	if got := s.popGlobal(p); got != first {
		t.Fatalf("first global entry = %p, want %p", got, first)
	}
	if p.ring[localRunqCap-1] != second || atomicLoadU32(&p.ringCount) != localRunqCap {
		t.Fatal("batch did not fill the single free local slot")
	}
	for _, want := range []*G{third, fourth, nil} {
		if got := s.popGlobal(p); got != want {
			t.Fatalf("remaining global entry = %p, want %p", got, want)
		}
	}
	if s.globalTail != nil || atomicLoadI64(&s.globalCount) != 0 {
		t.Fatal("drained global queue still has work")
	}
}
