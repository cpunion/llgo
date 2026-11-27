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
	active   bool
}

var (
	coroTimerMapLock uint32
	coroTimerMap     map[*runtimeTimer]*coroTimerEntry
	coroTimerStarted uint32
)

//llgo:nosuspend
func lockCoroTimerMap() {
	for !latomic.CompareAndSwapUint32(&coroTimerMapLock, 0, 1) {
	}
}

//llgo:nosuspend
func unlockCoroTimerMap() {
	latomic.StoreUint32(&coroTimerMapLock, 0)
}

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
		if entry == nil {
			continue
		}
		lockCoroTimerMap()
		if !entry.active {
			unlockCoroTimerMap()
			continue
		}
		cb := entry.callback
		if entry.r.period <= 0 {
			entry.active = false
			delete(coroTimerMap, entry.r)
		}
		unlockCoroTimerMap()
		cb.run(h.Delay)
	}
}

func computeCoroTimerDeadline(when int64) int64 {
	nowRT := runtimeNano()
	delta := when - nowRT
	if delta < 0 {
		delta = 0
	}
	// CoroV2NowNs shares the same monotonic clock as runtimeNano(); adding
	// delta avoids any boot-offset discrepancy.
	deadline := internalruntime.CoroV2NowNs() + delta
	if deadline < 0 {
		deadline = maxTimerWhen
	}
	return deadline
}

func startRuntimeTimer(r *runtimeTimer) {
	if r == nil {
		return
	}
	ensureCoroTimerDispatcher()
	deadline := computeCoroTimerDeadline(r.when)

	lockCoroTimerMap()
	if coroTimerMap == nil {
		coroTimerMap = make(map[*runtimeTimer]*coroTimerEntry)
	}
	entry := coroTimerMap[r]
	if entry == nil {
		entry = &coroTimerEntry{r: r}
		entry.handle.Payload = unsafe.Pointer(entry)
		coroTimerMap[r] = entry
	}
	entry.callback = snapshotRuntimeTimer(r)
	entry.active = true
	h := &entry.handle
	period := r.period
	unlockCoroTimerMap()

	internalruntime.CoroV2TimerSchedule(h, deadline, period)
}

func stopRuntimeTimer(r *runtimeTimer) bool {
	if r == nil {
		return false
	}
	lockCoroTimerMap()
	if coroTimerMap == nil {
		unlockCoroTimerMap()
		return false
	}
	entry := coroTimerMap[r]
	if entry == nil || !entry.active {
		unlockCoroTimerMap()
		return false
	}
	entry.active = false
	delete(coroTimerMap, r)
	h := &entry.handle
	unlockCoroTimerMap()

	return internalruntime.CoroV2TimerStop(h)
}

func resetRuntimeTimer(r *runtimeTimer, when, period int64, update func()) bool {
	if r == nil {
		return false
	}
	ensureCoroTimerDispatcher()
	deadline := computeCoroTimerDeadline(when)

	lockCoroTimerMap()
	if coroTimerMap == nil {
		coroTimerMap = make(map[*runtimeTimer]*coroTimerEntry)
	}
	entry := coroTimerMap[r]
	wasActive := entry != nil && entry.active
	if entry == nil {
		entry = &coroTimerEntry{r: r}
		entry.handle.Payload = unsafe.Pointer(entry)
		coroTimerMap[r] = entry
	}
	if update != nil {
		unlockCoroTimerMap()
		update()
		lockCoroTimerMap()
	}
	r.when = when
	r.period = period
	entry.callback = snapshotRuntimeTimer(r)
	entry.active = true
	h := &entry.handle
	unlockCoroTimerMap()

	schedWasActive := internalruntime.CoroV2TimerSchedule(h, deadline, period)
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
