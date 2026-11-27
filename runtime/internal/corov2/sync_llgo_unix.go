//go:build llgo && !darwin && !wasm && !windows

package corov2

import (
	_ "unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	ct "github.com/xgo-dev/llgo/runtime/internal/clite/time"
	rtsync "github.com/xgo-dev/llgo/runtime/internal/sync"
)

//go:linkname pthreadCondTimedwait C.pthread_cond_timedwait
func pthreadCondTimedwait(cond *rtsync.Cond, m *rtsync.Mutex, abs *ct.Timespec) c.Int

const linuxClockMonotonic = 1

func defaultNowNs() int64 {
	var tv ct.Timespec
	ct.ClockGettime(ct.ClockidT(linuxClockMonotonic), &tv)
	return int64(tv.Sec)*1_000_000_000 + int64(tv.Nsec)
}

func condTimedWaitOS(cond *rtsync.Cond, m *rtsync.Mutex, timeoutNs int64) {
	var ts ct.Timespec
	ct.ClockGettime(ct.CLOCK_REALTIME, &ts)
	ns := int64(ts.Nsec) + timeoutNs
	ts.Sec += ct.TimeT(ns / 1_000_000_000)
	ts.Nsec = c.Long(ns % 1_000_000_000)
	pthreadCondTimedwait(cond, m, &ts)
}
