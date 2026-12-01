package corov2

import "unsafe"

// spinLock is a 4-byte inline TTAS atomic spinlock used on short critical
// sections (Chan, P local runq, Sema) to avoid pthread_mutex C FFI overhead.
type spinLock struct {
	state uint32
}

func (l *spinLock) lock() {
	if atomicCasU32(&l.state, 0, 1) {
		return
	}
	l.lockSlow()
}

func (l *spinLock) tryLock() bool {
	return atomicCasU32(&l.state, 0, 1)
}

var spinSink uint32

func (l *spinLock) lockSlow() {
	// Brief exponential non-atomic backoff avoids flooding arm64/x86 L2
	// coherency traffic while the lock holder updates adjacent fields on the
	// same cache line; fall back to osYield() quickly under heavy contention
	// (e.g. 4 cores hammering one channel in a fan-out pipeline).
	delay := 8
	for spins := 0; ; spins++ {
		if atomicLoadU32(&l.state) == 0 && atomicCasU32(&l.state, 0, 1) {
			return
		}
		if spins < 4 {
			x := uint32(delay)
			for i := 0; i < delay; i++ {
				x = x*1664525 + 1013904223
			}
			if x == 0xdeadbeef {
				spinSink = x
			}
			delay <<= 1
		} else {
			osYield()
		}
	}
}

func (l *spinLock) unlock() {
	atomicStoreU32(&l.state, 0)
}

// lockChan acquires a Chan/Select spinLock using bounded TTAS hardware-pause
// backoff (ARM64 isb / amd64 pause) before periodically yielding to the OS,
// avoiding kernel swtch_pri convoys on short channel critical sections while
// preserving forward progress under oversubscription.
func (l *spinLock) lockChan() {
	if atomicCasU32(&l.state, 0, 1) {
		return
	}
	l.lockChanSlow()
}

func (l *spinLock) lockChanSlow() {
	delay := 1
	for spins := 0; ; spins++ {
		if atomicLoadU32(&l.state) == 0 && atomicCasU32(&l.state, 0, 1) {
			return
		}
		if spins < 64 {
			for i := 0; i < delay; i++ {
				cpuPause()
			}
			if delay < 8 {
				delay <<= 1
			}
		} else {
			osYield()
			spins = 0
			delay = 1
		}
	}
}

// copyElem copies n bytes from src to dst with inline word fast paths for
// common Go element sizes (1, 2, 4, 8, 16 bytes) to avoid C memcpy overhead.
func copyElem(dst, src unsafe.Pointer, n int) {
	if dst == nil || src == nil || n <= 0 {
		return
	}
	switch n {
	case 8:
		*(*uint64)(dst) = *(*uint64)(src)
	case 4:
		*(*uint32)(dst) = *(*uint32)(src)
	case 16:
		*(*uint64)(dst) = *(*uint64)(src)
		*(*uint64)(unsafe.Add(dst, 8)) = *(*uint64)(unsafe.Add(src, 8))
	case 1:
		*(*byte)(dst) = *(*byte)(src)
	case 2:
		*(*uint16)(dst) = *(*uint16)(src)
	default:
		memCopy(dst, src, uintptr(n))
	}
}

// zeroElem zeroes n bytes at ptr with inline word fast paths.
func zeroElem(ptr unsafe.Pointer, n int) {
	if ptr == nil || n <= 0 {
		return
	}
	switch n {
	case 8:
		*(*uint64)(ptr) = 0
	case 4:
		*(*uint32)(ptr) = 0
	case 16:
		*(*uint64)(ptr) = 0
		*(*uint64)(unsafe.Add(ptr, 8)) = 0
	case 1:
		*(*byte)(ptr) = 0
	case 2:
		*(*uint16)(ptr) = 0
	default:
		memZero(ptr, uintptr(n))
	}
}
