package runtime

import (
	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

// MemProfileRecord describes allocations aggregated by size class.
type MemProfileRecord struct {
	ObjectSize                int64
	AllocBytes, FreeBytes     int64
	AllocObjects, FreeObjects int64
	Stack0                    [32]uintptr
}

func (r *MemProfileRecord) InUseBytes() int64 {
	return r.AllocBytes - r.FreeBytes
}

func (r *MemProfileRecord) InUseObjects() int64 {
	return r.AllocObjects - r.FreeObjects
}

func (r *MemProfileRecord) Stack() []uintptr {
	for i, pc := range r.Stack0 {
		if pc == 0 {
			return r.Stack0[:i]
		}
	}
	return r.Stack0[:]
}

const (
	memProfileNumBuckets = 27
	memProfileNumStripes = 16
)

var memProfileBucketSizes = [memProfileNumBuckets]uintptr{
	16, 32, 64, 128, 256, 512, 1024, 2048, 4096,
	8192, 16384, 32768, 65536, 131072, 262144, 524288,
	1048576, 2097152, 4194304, 8388608, 16777216, 33554432,
	67108864, 134217728, 268435456, 536870912, 1073741824,
}

// Each stripe is padded to a full cache line multiple so concurrent allocator
// threads/Ps never bounce a shared counter cache line.
type memProfileStripe struct {
	objects [memProfileNumBuckets]memProfileCounter
	budget  uint64
	_pad    [56]byte
}

var (
	memProfileStripes [memProfileNumStripes]memProfileStripe
	memProfileRatePtr *int
)

// SetMemProfileRate binds the public runtime.MemProfileRate variable so
// allocation profiling skips per-allocation atomic traffic under the default
// 512 KiB sampling rate while remaining exact when MemProfileRate == 1.
func SetMemProfileRate(p *int) {
	memProfileRatePtr = p
}

func memProfileBucketIndex(size uintptr) int {
	if size <= 16 {
		return 0
	}
	v := uint64(size - 1)
	if v >= 1<<30 {
		return memProfileNumBuckets - 1
	}
	idx := 0
	if v >= 1<<16 {
		v >>= 16
		idx += 16
	}
	if v >= 1<<8 {
		v >>= 8
		idx += 8
	}
	if v >= 1<<4 {
		v >>= 4
		idx += 4
	}
	if v >= 1<<2 {
		v >>= 2
		idx += 2
	}
	if v >= 1<<1 {
		idx += 1
	}
	// v originally > 15 so log2(size-1) >= 4; bucket 0 is <=16, bucket 1 is <=32, etc.
	idx -= 3
	if idx < 0 {
		return 0
	}
	if idx >= memProfileNumBuckets {
		return memProfileNumBuckets - 1
	}
	return idx
}

// recordMemProfileAlloc fast-skips atomic updates under the default 512 KiB
// sampling rate (matching Go's runtime.MemProfileRate) while recording every
// allocation exactly when MemProfileRate == 1.
func recordMemProfileAlloc(size uintptr) {
	if size == 0 {
		return
	}
	if p := memProfileRatePtr; p != nil {
		rate := *p
		if rate <= 0 {
			return
		}
		if rate > 1 {
			if size < uintptr(rate) {
				stripe := (uintptr(c.Alloca(1)) >> 14) & (memProfileNumStripes - 1)
				s := &memProfileStripes[stripe]
				b := s.budget + uint64(size)
				if b < uint64(rate) {
					s.budget = b
					return
				}
				s.budget = b - uint64(rate)
			}
			recordMemProfileAllocSlow(size)
			return
		}
	}
	recordMemProfileAllocSlow(size)
}

//go:noinline
func recordMemProfileAllocSlow(size uintptr) {
	idx := memProfileBucketIndex(size)
	stripe := (uintptr(c.Alloca(1)) >> 14) & (memProfileNumStripes - 1)
	memProfileAddObject(&memProfileStripes[stripe].objects[idx])
}

func memProfileSizeClass(size uintptr) uintptr {
	return memProfileBucketSizes[memProfileBucketIndex(size)]
}

func MemProfile(p []MemProfileRecord, inuseZero bool) (n int, ok bool) {
	var totals [memProfileNumBuckets]memProfileCounter
	for idx := 0; idx < memProfileNumBuckets; idx++ {
		var sum memProfileCounter
		for s := 0; s < memProfileNumStripes; s++ {
			sum += memProfileLoadObjects(&memProfileStripes[s].objects[idx])
		}
		totals[idx] = sum
		if sum != 0 {
			n++
		}
	}
	if len(p) < n {
		return n, false
	}
	j := 0
	for idx := 0; idx < memProfileNumBuckets; idx++ {
		objects := totals[idx]
		if objects == 0 {
			continue
		}
		sz := memProfileBucketSizes[idx]
		p[j] = MemProfileRecord{
			ObjectSize:   int64(sz),
			AllocBytes:   int64(uint64(sz) * uint64(objects)),
			AllocObjects: int64(objects),
		}
		j++
	}
	return n, true
}
