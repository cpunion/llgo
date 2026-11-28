//go:build llgo && llgo_coro_v2 && darwin && arm64 && !nogc && !baremetal && !wasm

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

const platformCoroV2NoPtrBSSLLGoFiles = "; _wrap/corov2_noptrbss_darwin.c"

//go:linkname c_corov2_noptrbss_range C.llgo_corov2_noptrbss_range
func c_corov2_noptrbss_range(outSize *uintptr) unsafe.Pointer

var coroV2NoPtrBSSExcluded uint32

func coroV2NoPtrBSSRange() (unsafe.Pointer, uintptr) {
	var size uintptr
	start := c_corov2_noptrbss_range(&size)
	return start, size
}

// coroV2ExcludeNoPtrBSS registers the final linked __DATA,__llgo_noptrbss
// section range with BDWGC's static-root exclusion table before the first
// collection runs.
func coroV2ExcludeNoPtrBSS() {
	if _, ok := atomic.CompareAndExchange(&coroV2NoPtrBSSExcluded, 0, 1); !ok {
		return
	}
	start, size := coroV2NoPtrBSSRange()
	if start != nil && size > 0 {
		bdwgc.ExcludeStaticRoots(c.Pointer(start), c.Pointer(unsafe.Add(start, size)))
	}
}
