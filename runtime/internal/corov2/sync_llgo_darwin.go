//go:build llgo && darwin

package corov2

import (
	_ "unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	ct "github.com/xgo-dev/llgo/runtime/internal/clite/time"
	rtsync "github.com/xgo-dev/llgo/runtime/internal/sync"
)

//go:linkname pthreadCondTimedwaitRelativeNP C.pthread_cond_timedwait_relative_np
func pthreadCondTimedwaitRelativeNP(cond *rtsync.Cond, m *rtsync.Mutex, rel *ct.Timespec) c.Int

//go:linkname c_clock_gettime_nsec_np C.clock_gettime_nsec_np
func c_clock_gettime_nsec_np(clockID int32) uint64

const darwinClockUptimeRaw = 8

func defaultNowNs() int64 {
	return int64(c_clock_gettime_nsec_np(darwinClockUptimeRaw))
}

func condTimedWaitOS(cond *rtsync.Cond, m *rtsync.Mutex, timeoutNs int64) {
	var rel ct.Timespec
	rel.Sec = ct.TimeT(timeoutNs / 1_000_000_000)
	rel.Nsec = c.Long(timeoutNs % 1_000_000_000)
	pthreadCondTimedwaitRelativeNP(cond, m, &rel)
}
