//go:build (!llgo || !llgo_coro_v2) && !nogc && !baremetal && !wasm

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
)

// AllocAtomicU allocates uninitialized pointer-free memory (not scanned by
// BDWGC) for callers that immediately overwrite every byte (e.g. strings).
func AllocAtomicU(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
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
// BDWGC). GC_malloc_atomic returns uninitialized blocks, so we zero-fill them.
func AllocAtomicZ(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	ret := bdwgc.MallocAtomic(size)
	if ret == nil {
		panic("out of memory")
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
	if p := memProfileRatePtr; p != nil {
		if rate := *p; rate > 0 && size >= uintptr(rate) {
			recordMemProfileAllocSlow(size)
		}
	}
	return ret
}

// AllocU allocates memory and returns a non-nil pointer or panics.
// Zero-byte requests return the shared zerobase without allocating.
// Note: BDWGC's GC_malloc always returns zero-initialized memory.
func AllocU(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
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
