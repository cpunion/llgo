package gotest

import (
	"runtime"
	"testing"
)

func addAfterFrameSuspend(dst *int, started chan<- struct{}, delta <-chan int) {
	started <- struct{}{}
	*dst += <-delta
}

func frameLocalAfterSuspend(started chan<- struct{}, delta <-chan int) int {
	n := <-delta
	addAfterFrameSuspend(&n, started, delta)
	return n
}

func TestFrameLocalAddressSurvivesSuspendingCall(t *testing.T) {
	started := make(chan struct{})
	delta := make(chan int)
	result := make(chan int, 1)
	go func() {
		result <- frameLocalAfterSuspend(started, delta)
	}()
	delta <- 35
	<-started
	runtime.GC()
	delta <- 7
	if got := <-result; got != 42 {
		t.Fatalf("value after nested suspension = %d, want 42", got)
	}
}

func captureAfterSuspend(x int, gate <-chan struct{}, wantClosure bool) (func() int, int) {
	<-gate
	<-gate
	if wantClosure {
		return func() int { return x }, 0
	}
	return nil, x
}

func sharedMutableCapture(x int, gate <-chan struct{}) (func() int, func()) {
	<-gate
	<-gate
	return func() int { return x }, func() { x++ }
}

func TestCapturesAfterCoroutineExit(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	f, v := captureAfterSuspend(42, gate, false)
	if f != nil || v != 42 {
		t.Fatalf("value without closure = %d, want 42", v)
	}
	f, _ = captureAfterSuspend(42, gate, true)
	g, inc := sharedMutableCapture(41, gate)
	runtime.GC()
	inc()
	if f() != 42 || g() != 42 {
		t.Fatal("captured values did not survive coroutine exit or share mutation")
	}
}
