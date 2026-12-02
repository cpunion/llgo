//go:build llgo && llgo_coro_v2 && !nogc && !baremetal && !wasm

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

const (
	maxAllocCacheP       = 64
	numAllocCacheClasses = 17
	maxAllocCacheBytes   = 399
	maxAtomicSlabBytes   = 256
	// Amortize refills over two BDWGC blocks. Leave room for the
	// interior-pointer byte while keeping the bump cursor aligned.
	atomicSlabSize = 2*4096 - 8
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
			if p == nil || uint64(*p-1) >= maxAllocCacheBytes {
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
// lock-free out of a per-P pointer-free slab that fits two BDWGC heap blocks.
func AllocAtomicU(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	if size <= maxAtomicSlabBytes {
		pid := currentCoroPIDPlus1 - 1
		if uint32(pid) < maxAllocCacheP {
			p := memProfileRatePtr
			if p == nil || uint64(*p-1) >= maxAtomicSlabBytes {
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

// coroAtomicZLists holds per-P lock-free GC_I_PTRFREE freelists populated via
// GC_generic_malloc_many(..., KindPtrFree, slot). Because PTRFREE objects are
// not traced by BDWGC, coroV2PushAtomicZRoots walks these freelists during STW
// GC and pushes every unpopped entry via GC_push_all_eager.
var (
	coroAtomicZLists     [maxAllocCacheP][numAllocCacheClasses]unsafe.Pointer
	coroAtomicZPushBuf   [64]unsafe.Pointer
	coroAtomicZMaxP      uint32
	coroAtomicZRootsOnce uint32
	coroPrevPushRoots    bdwgc.PushOtherRootsFunc
)

func coroV2InitAtomicZRoots() {
	if _, ok := atomic.CompareAndExchange(&coroAtomicZRootsOnce, 0, 1); !ok {
		return
	}
	coroPrevPushRoots = bdwgc.GetPushOtherRoots()
	bdwgc.SetPushOtherRoots(coroV2PushAtomicZRoots)
}

// coroV2PushAtomicZRoots is invoked by BDWGC during STW root scanning to keep
// all unpopped per-P PTRFREE freelist entries live without scanning their
// contents once allocated. Uses static coroAtomicZPushBuf so it never allocates
// while BDWGC holds GC_lock.
func coroV2PushAtomicZRoots() {
	if coroPrevPushRoots != nil {
		coroPrevPushRoots()
	}
	maxP := atomic.Load(&coroAtomicZMaxP)
	if maxP == 0 {
		return
	}
	if maxP > maxAllocCacheP {
		maxP = maxAllocCacheP
	}
	n := 0
	for p := uint32(0); p < maxP; p++ {
		for cls := 0; cls < numAllocCacheClasses; cls++ {
			cur := coroAtomicZLists[p][cls]
			for cur != nil {
				coroAtomicZPushBuf[n] = cur
				n++
				if n == len(coroAtomicZPushBuf) {
					bdwgc.PushAllEager(
						c.Pointer(&coroAtomicZPushBuf[0]),
						c.Pointer(unsafe.Add(unsafe.Pointer(&coroAtomicZPushBuf[0]), uintptr(n)*unsafe.Sizeof(uintptr(0)))),
					)
					n = 0
				}
				cur = *(*unsafe.Pointer)(cur)
			}
		}
	}
	if n > 0 {
		bdwgc.PushAllEager(
			c.Pointer(&coroAtomicZPushBuf[0]),
			c.Pointer(unsafe.Add(unsafe.Pointer(&coroAtomicZPushBuf[0]), uintptr(n)*unsafe.Sizeof(uintptr(0)))),
		)
	}
	for i := range coroAtomicZPushBuf {
		coroAtomicZPushBuf[i] = nil
	}
}

func zeroSmallAtomic(ptr unsafe.Pointer, size uintptr) {
	if size <= 16 {
		*(*uint64)(ptr) = 0
		if size > 8 {
			*(*uint64)(unsafe.Add(ptr, 8)) = 0
		}
		return
	}
	if size <= 32 {
		*(*uint64)(ptr) = 0
		*(*uint64)(unsafe.Add(ptr, 8)) = 0
		*(*uint64)(unsafe.Add(ptr, 16)) = 0
		if size > 24 {
			*(*uint64)(unsafe.Add(ptr, 24)) = 0
		}
		return
	}
	if size <= 64 {
		*(*uint64)(ptr) = 0
		*(*uint64)(unsafe.Add(ptr, 8)) = 0
		*(*uint64)(unsafe.Add(ptr, 16)) = 0
		*(*uint64)(unsafe.Add(ptr, 24)) = 0
		*(*uint64)(unsafe.Add(ptr, 32)) = 0
		if size > 40 {
			*(*uint64)(unsafe.Add(ptr, 40)) = 0
		}
		if size > 48 {
			*(*uint64)(unsafe.Add(ptr, 48)) = 0
		}
		if size > 56 {
			*(*uint64)(unsafe.Add(ptr, 56)) = 0
		}
		return
	}
	c.Memset(ptr, 0, size)
}

// AllocAtomicZ allocates zero-initialized pointer-free memory (not scanned by
// BDWGC) while preserving an individual GC_base per object for SetFinalizer and
// AddCleanup. Small allocations (<= maxAllocCacheBytes) pop lock-free from a
// per-P GC_I_PTRFREE freelist refilled via GC_generic_malloc_many.
func AllocAtomicZ(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	if size <= maxAllocCacheBytes {
		pid := currentCoroPIDPlus1 - 1
		if uint32(pid) < maxAllocCacheP {
			p := memProfileRatePtr
			if p == nil || uint64(*p-1) >= maxAllocCacheBytes {
				cls := uintptr(allocClassLUT[size>>4])
				base := unsafe.Pointer(&coroAtomicZLists[0][0])
				slot := (*unsafe.Pointer)(unsafe.Add(base, (uintptr(pid)*numAllocCacheClasses+cls)*unsafe.Sizeof(uintptr(0))))
				if obj := *slot; obj != nil {
					*slot = *(*unsafe.Pointer)(obj)
					zeroSmallAtomic(obj, size)
					return obj
				}
				if obj := allocAtomicZRefill(pid, slot, allocClassSizes[cls], size); obj != nil {
					return obj
				}
			}
		}
	}
	ret := allocAtomicUSlow(size)
	c.Memset(ret, 0, size)
	return ret
}

//go:noinline
func allocAtomicZRefill(pid int32, slot *unsafe.Pointer, classSize, size uintptr) unsafe.Pointer {
	if atomic.Load(&coroAtomicZRootsOnce) == 0 {
		coroV2InitAtomicZRoots()
	}
	need := uint32(pid) + 1
	for {
		cur := atomic.Load(&coroAtomicZMaxP)
		if cur >= need {
			break
		}
		if _, ok := atomic.CompareAndExchange(&coroAtomicZMaxP, cur, need); ok {
			break
		}
	}
	// GC_generic_malloc_many expects lb_adjusted already rounded up to a
	// granule multiple (granules = lb_adjusted >> 4) including the 1-byte
	// interior-pointer slack, i.e. classSize+1 (16, 32, 48, ..., 400).
	bdwgc.GenericMallocMany(classSize+1, bdwgc.KindPtrFree, (*c.Pointer)(unsafe.Pointer(slot)))
	head := *slot
	if head == nil {
		return nil
	}
	*slot = *(*unsafe.Pointer)(head)
	zeroSmallAtomic(head, size)
	return head
}
