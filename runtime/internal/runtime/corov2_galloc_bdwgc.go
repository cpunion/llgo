//go:build llgo && llgo_coro_v2 && !nogc && !baremetal && !wasm

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
)

func coroV2GListAllocator() func(uintptr) unsafe.Pointer {
	return func(size uintptr) unsafe.Pointer {
		// Keep the ordinary allocator's records when this size is profiled.
		if p := memProfileRatePtr; p != nil {
			if rate := *p; rate > 0 && size >= uintptr(rate) {
				return nil
			}
		}
		return bdwgc.MallocMany(size)
	}
}
