//go:build llgo && llgo_coro_v2 && !nogc && !baremetal && !wasm

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
)

const (
	maxAllocCacheP       = 64
	numAllocCacheClasses = 17
	maxAllocCacheBytes   = 399
	maxAtomicSlabBytes   = 256
	atomicSlabSize       = 2048
)

// allocClassSizes aligns each per-P freelist class to BDWGC's exact
// GC_all_interior_pointers==1 granule boundary ((lb + 1 + 15) &^ 15),
// avoiding +16B over-allocation and eliminating duplicate granule classes.
var allocClassSizes = [numAllocCacheClasses]uintptr{
	15, 31, 47, 63, 79, 95, 111, 127, 143, 159, 175, 191,
	223, 255, 287, 335, 399,
}

// allocClassLUT maps (size >> 4) for size in 1..399 directly to its
// allocClassSizes index in a single branchless byte load.
var allocClassLUT = [25]uint8{
	0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11,
	12, 12, 13, 13, 14, 14, 15, 15, 15, 16, 16, 16, 16,
}

type coroPAllocCache struct {
	lists      [numAllocCacheClasses]unsafe.Pointer
	atomicBase unsafe.Pointer
	atomicCur  unsafe.Pointer
	atomicRem  uintptr
	_          [96]byte // pad to 256B (2 Apple Silicon cache lines)
}

var coroAllocCaches [maxAllocCacheP]coroPAllocCache

// AllocU allocates zeroed scanned memory and returns a non-nil pointer or panics.
// Small allocations (<= 399 B) on a P-bound CoroV2 worker thread pop directly
// from a lock-free per-P BDWGC GC_malloc_many freelist without crossing into
// libgc.dylib or acquiring locks.
func AllocU(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	if size <= maxAllocCacheBytes {
		pid := currentCoroPIDPlus1 - 1
		if uint32(pid) < maxAllocCacheP {
			p := memProfileRatePtr
			if p == nil || uint64(*p-1) >= maxAllocCacheBytes || size < uintptr(*p) {
				cls := uintptr(allocClassLUT[size>>4])
				base := unsafe.Pointer(&coroAllocCaches[0])
				slot := (*unsafe.Pointer)(unsafe.Add(base, uintptr(pid)*unsafe.Sizeof(coroPAllocCache{})+cls*unsafe.Sizeof(uintptr(0))))
				if obj := *slot; obj != nil {
					*slot = *(*unsafe.Pointer)(obj)
					*(*unsafe.Pointer)(obj) = nil
					return obj
				}
				if obj := allocURefill(slot, allocClassSizes[cls]); obj != nil {
					return obj
				}
			}
		}
	}
	return allocUSlow(size)
}

//go:noinline
func allocURefill(slot *unsafe.Pointer, classSize uintptr) unsafe.Pointer {
	head := bdwgc.MallocMany(classSize)
	if head == nil {
		return nil
	}
	*slot = *(*unsafe.Pointer)(head)
	*(*unsafe.Pointer)(head) = nil
	return head
}

//go:noinline
func allocUSlow(size uintptr) unsafe.Pointer {
	ret := bdwgc.Malloc(size)
	if ret == nil {
		panic("out of memory")
	}
	if p := memProfileRatePtr; p != nil {
		if rate := *p; rate > 0 && size >= uintptr(rate) {
			recordMemProfileAllocSlow(size)
		}
	}
	return ret
}

// AllocAtomicU allocates uninitialized pointer-free memory (not scanned by
// BDWGC) for callers that immediately overwrite every byte (e.g. strings).
// Small requests (<= 256 B) on a P-bound CoroV2 worker thread bump-allocate
// lock-free out of a per-P 2 KiB pointer-free BDWGC slab.
func AllocAtomicU(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	if size <= maxAtomicSlabBytes {
		pid := currentCoroPIDPlus1 - 1
		if uint32(pid) < maxAllocCacheP {
			p := memProfileRatePtr
			if p == nil || uint64(*p-1) >= maxAtomicSlabBytes || size < uintptr(*p) {
				step := (size + 7) &^ 7
				cache := (*coroPAllocCache)(unsafe.Add(unsafe.Pointer(&coroAllocCaches[0]), uintptr(pid)*unsafe.Sizeof(coroPAllocCache{})))
				if rem := cache.atomicRem; step <= rem {
					ptr := cache.atomicCur
					cache.atomicCur = unsafe.Add(ptr, step)
					cache.atomicRem = rem - step
					return ptr
				}
				if ptr := allocAtomicRefill(cache, step); ptr != nil {
					return ptr
				}
			}
		}
	}
	return allocAtomicUSlow(size)
}

//go:noinline
func allocAtomicRefill(cache *coroPAllocCache, step uintptr) unsafe.Pointer {
	slab := bdwgc.MallocAtomic(atomicSlabSize)
	if slab == nil {
		return nil
	}
	cache.atomicBase = slab
	cache.atomicCur = unsafe.Add(slab, step)
	cache.atomicRem = atomicSlabSize - step
	return slab
}

//go:noinline
func allocAtomicUSlow(size uintptr) unsafe.Pointer {
	ret := bdwgc.MallocAtomic(size)
	if ret == nil {
		panic("out of memory")
	}
	if p := memProfileRatePtr; p != nil {
		if rate := *p; rate > 0 && size >= uintptr(rate) {
			recordMemProfileAllocSlow(size)
		}
	}
	return ret
}

// AllocAtomicZ allocates zero-initialized pointer-free memory (not scanned by
// BDWGC). Uses the lock-free per-P atomic slab directly and zeros the requested range.
func AllocAtomicZ(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	var ret unsafe.Pointer
	if size <= maxAtomicSlabBytes {
		pid := currentCoroPIDPlus1 - 1
		if uint32(pid) < maxAllocCacheP {
			p := memProfileRatePtr
			if p == nil || uint64(*p-1) >= maxAtomicSlabBytes || size < uintptr(*p) {
				step := (size + 7) &^ 7
				cache := (*coroPAllocCache)(unsafe.Add(unsafe.Pointer(&coroAllocCaches[0]), uintptr(pid)*unsafe.Sizeof(coroPAllocCache{})))
				if rem := cache.atomicRem; step <= rem {
					ret = cache.atomicCur
					cache.atomicCur = unsafe.Add(ret, step)
					cache.atomicRem = rem - step
				} else {
					ret = allocAtomicRefill(cache, step)
				}
			}
		}
	}
	if ret == nil {
		ret = allocAtomicUSlow(size)
	}
	if size <= 16 {
		if size >= 8 {
			*(*uint64)(ret) = 0
			*(*uint64)(unsafe.Add(ret, size-8)) = 0
		} else if size >= 4 {
			*(*uint32)(ret) = 0
			*(*uint32)(unsafe.Add(ret, size-4)) = 0
		} else if size >= 2 {
			*(*uint16)(ret) = 0
			*(*uint16)(unsafe.Add(ret, size-2)) = 0
		} else {
			*(*byte)(ret) = 0
		}
	} else if size <= 32 {
		*(*uint64)(ret) = 0
		*(*uint64)(unsafe.Add(ret, 8)) = 0
		*(*uint64)(unsafe.Add(ret, size-16)) = 0
		*(*uint64)(unsafe.Add(ret, size-8)) = 0
	} else {
		c.Memset(ret, 0, size)
	}
	return ret
}
