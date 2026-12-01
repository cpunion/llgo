//go:build go1.23 && (darwin || linux) && !baremetal && llgo_coro_v2

package runtime

import "unsafe"

// runtimeTimer holds the compact CoroV2 Go 1.23+ timer state.
// Deadlines/periods live directly inside coroExtra.handle's embedded
// corov2.Timer, and seq is unused in Go 1.23+, keeping timeTimer at 152 B
// (159 B BDWGC class instead of 223 B).
type runtimeTimer struct {
	f         func(any, uintptr, int64)
	arg       any
	coroExtra runtimeTimerCoroExtra
}

// timeTimer matches the beginning of time.Timer/time.Ticker for go1.23+.
// The runtime stores additional state after the first two fields.
type timeTimer struct {
	c    unsafe.Pointer
	init bool
	r    runtimeTimer
}

type runtimeTimerCallback struct {
	f   func(any, uintptr, int64)
	arg any
}

func snapshotRuntimeTimer(r *runtimeTimer) runtimeTimerCallback {
	return runtimeTimerCallback{f: r.f, arg: r.arg}
}

func (callback runtimeTimerCallback) run(delay int64) {
	if callback.f != nil {
		callback.f(callback.arg, 0, delay)
	}
}

func timeSleepWake(arg any, _ uintptr, _ int64) {
	arg.(chan struct{}) <- struct{}{}
}

//go:linkname newTimer time.newTimer
func newTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) *timeTimer {
	t := &timeTimer{c: cp, init: true}
	t.r.f = f
	t.r.arg = arg
	startRuntimeTimerWith(&t.r, when, period)
	return t
}

//go:linkname stopTimer time.stopTimer
func stopTimer(t *timeTimer) bool {
	if t == nil {
		return false
	}
	return stopRuntimeTimer(&t.r)
}

//go:linkname resetTimer time.resetTimer
func resetTimer(t *timeTimer, when, period int64) bool {
	if t == nil {
		return false
	}
	return resetRuntimeTimer(&t.r, when, period, nil)
}
