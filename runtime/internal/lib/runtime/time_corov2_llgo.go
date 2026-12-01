//go:build (darwin || linux) && !baremetal && llgo_coro_v2

package runtime

import (
	"unsafe"

	latomic "sync/atomic"

	"github.com/xgo-dev/llgo/runtime/internal/corov2"
	internalruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

const maxTimerWhen = int64(1<<63 - 1)

type coroTimerEntry struct {
	handle internalruntime.CoroV2TimerHandle
}

var coroTimerStarted uint32

func ensureCoroTimerDispatcher() {
	if latomic.LoadUint32(&coroTimerStarted) != 0 {
		return
	}
	if latomic.CompareAndSwapUint32(&coroTimerStarted, 0, 1) {
		go coroV2TimerDispatchLoop()
	}
}

func coroV2TimerDispatchLoop() {
	const handleOff = unsafe.Offsetof(runtimeTimer{}.coroExtra)
	for {
		h, ok := internalruntime.CoroV2TimerPopFiredOrPark()
		if !ok {
			coroV2Suspend()
			continue
		}
		r := (*runtimeTimer)(unsafe.Add(unsafe.Pointer(h), -int(handleOff)))
		if latomic.LoadUint32(&h.Active) == 0 {
			continue
		}
		if latomic.LoadUint32(&h.Gen) != h.FiredGen {
			continue
		}
		cb := snapshotRuntimeTimer(r)
		if latomic.LoadUint32(&h.Gen) != h.FiredGen {
			continue
		}
		if !h.Periodic {
			latomic.StoreUint32(&h.Active, 0)
		}
		cb.run(h.Delay)
	}
}

type runtimeTimerCoroExtra struct {
	entry coroTimerEntry
}

func computeCoroTimerDeadline(when int64) int64 {
	if when <= 0 {
		return 1
	}
	return when
}

func startRuntimeTimerWith(r *runtimeTimer, when, period int64) {
	if r == nil {
		return
	}
	ensureCoroTimerDispatcher()
	deadline := computeCoroTimerDeadline(when)
	h := &r.coroExtra.entry.handle
	gen := latomic.AddUint32(&h.Gen, 1)
	latomic.StoreUint32(&h.Active, 1)
	internalruntime.CoroV2TimerSchedule(h, deadline, period, gen)
}

func stopRuntimeTimer(r *runtimeTimer) bool {
	if r == nil {
		return false
	}
	h := &r.coroExtra.entry.handle
	if latomic.LoadUint32(&h.Active) == 0 {
		return false
	}
	latomic.AddUint32(&h.Gen, 1)
	if !latomic.CompareAndSwapUint32(&h.Active, 1, 0) {
		return false
	}
	return internalruntime.CoroV2TimerStop(h)
}

func resetRuntimeTimer(r *runtimeTimer, when, period int64, update func()) bool {
	if r == nil {
		return false
	}
	ensureCoroTimerDispatcher()
	deadline := computeCoroTimerDeadline(when)
	h := &r.coroExtra.entry.handle
	wasActive := latomic.LoadUint32(&h.Active) != 0
	if update != nil {
		latomic.AddUint32(&h.Gen, 1)
		update()
	}
	gen := latomic.AddUint32(&h.Gen, 1)
	latomic.StoreUint32(&h.Active, 1)
	schedWasActive := internalruntime.CoroV2TimerSchedule(h, deadline, period, gen)
	return wasActive && schedWasActive
}

//go:linkname timeSleep time.Sleep
func timeSleep(ns int64) {
	if ns <= 0 {
		return
	}
	var t corov2.Timer
	if !internalruntime.CoroV2SleepStart(ns, &t) {
		coroV2Suspend()
	}
}

//go:linkname time_now time.now
func time_now() (sec int64, nsec int32, mono int64) {
	sec, nsec = walltime()
	mono = runtimeNano()
	return
}

//go:linkname time_runtimeNow time.runtimeNow
func time_runtimeNow() (sec int64, nsec int32, mono int64) {
	return time_now()
}

//go:linkname time_runtimeNano time.runtimeNano
func time_runtimeNano() int64 {
	return runtimeNano()
}

//go:linkname time_runtimeIsBubbled time.runtimeIsBubbled
func time_runtimeIsBubbled() bool {
	return false
}
