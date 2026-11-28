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
	r        *runtimeTimer
	callback runtimeTimerCallback
	handle   internalruntime.CoroV2TimerHandle
	active   uint32
	gen      uintptr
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
	for {
		h, ok := internalruntime.CoroV2TimerPopFiredOrPark()
		if !ok {
			coroV2Suspend()
			continue
		}
		entry := (*coroTimerEntry)(h.Payload)
		if entry == nil || latomic.LoadUint32(&entry.active) == 0 {
			continue
		}
		if latomic.LoadUintptr(&entry.gen) != h.FiredGen {
			continue
		}
		cb := entry.callback
		if entry.r.period <= 0 {
			latomic.StoreUint32(&entry.active, 0)
		}
		cb.run(h.Delay)
	}
}

type runtimeTimerCoroExtra struct {
	entry  coroTimerEntry
	inited bool
}

func getOrAllocCoroTimerEntry(r *runtimeTimer) *coroTimerEntry {
	entry := &r.coroExtra.entry
	if !r.coroExtra.inited {
		entry.r = r
		entry.handle.Payload = unsafe.Pointer(entry)
		r.coroExtra.inited = true
	}
	return entry
}

func computeCoroTimerDeadline(when int64) int64 {
	if when <= 0 {
		return 1
	}
	return when
}

func startRuntimeTimer(r *runtimeTimer) {
	if r == nil {
		return
	}
	ensureCoroTimerDispatcher()
	deadline := computeCoroTimerDeadline(r.when)
	entry := getOrAllocCoroTimerEntry(r)
	gen := latomic.AddUintptr(&entry.gen, 1)
	entry.callback = snapshotRuntimeTimer(r)
	latomic.StoreUint32(&entry.active, 1)
	internalruntime.CoroV2TimerSchedule(&entry.handle, deadline, r.period, gen)
}

func stopRuntimeTimer(r *runtimeTimer) bool {
	if r == nil || !r.coroExtra.inited {
		return false
	}
	entry := &r.coroExtra.entry
	latomic.AddUintptr(&entry.gen, 1)
	if !latomic.CompareAndSwapUint32(&entry.active, 1, 0) {
		return false
	}
	return internalruntime.CoroV2TimerStop(&entry.handle)
}

func resetRuntimeTimer(r *runtimeTimer, when, period int64, update func()) bool {
	if r == nil {
		return false
	}
	ensureCoroTimerDispatcher()
	deadline := computeCoroTimerDeadline(when)
	entry := getOrAllocCoroTimerEntry(r)
	wasActive := latomic.LoadUint32(&entry.active) != 0
	if update != nil {
		update()
	}
	r.when = when
	r.period = period
	gen := latomic.AddUintptr(&entry.gen, 1)
	entry.callback = snapshotRuntimeTimer(r)
	latomic.StoreUint32(&entry.active, 1)
	schedWasActive := internalruntime.CoroV2TimerSchedule(&entry.handle, deadline, period, gen)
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
