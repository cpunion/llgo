//go:build llgo && llgo_coro_v2 && darwin && arm64 && !nogc && !baremetal && !wasm

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

const platformCoroV2NoPtrBSSLLGoFiles = "; _wrap/corov2_noptrbss_darwin.c"

//go:linkname c_corov2_data_section_range C.llgo_corov2_data_section_range
func c_corov2_data_section_range(sectname *c.Char, outSize *uintptr) unsafe.Pointer

//go:linkname c_corov2_sys_dylib_root_ranges C.llgo_corov2_sys_dylib_root_ranges
func c_corov2_sys_dylib_root_ranges(outPairs *uintptr, maxPairs uintptr) uintptr

var coroV2NoPtrBSSExcluded uint32

func coroV2DataSectionRange(sectname *c.Char) (unsafe.Pointer, uintptr) {
	var size uintptr
	start := c_corov2_data_section_range(sectname, &size)
	return start, size
}

func coroV2NoPtrBSSRange() (unsafe.Pointer, uintptr) {
	return coroV2DataSectionRange(c.Str("__llgo_noptrbss"))
}

func excludeDataSection(sectname *c.Char) {
	start, size := coroV2DataSectionRange(sectname)
	if start != nil && size > 0 {
		bdwgc.ExcludeStaticRoots(c.Pointer(start), c.Pointer(unsafe.Add(start, size)))
	}
}

func excludeSysDylibStaticRoots() {
	if c_getenv(c.Str("LLGO_GC_SCAN_SYS_DYLIBS")) != nil {
		return
	}
	var pairs [64][2]uintptr
	n := c_corov2_sys_dylib_root_ranges(&pairs[0][0], uintptr(len(pairs)))
	for i := uintptr(0); i < n; i++ {
		lo, hi := pairs[i][0], pairs[i][1]
		if lo != 0 && hi > lo {
			bdwgc.ExcludeStaticRoots(c.Pointer(lo), c.Pointer(hi))
		}
	}
}

// coroV2ExcludeNoPtrBSS registers pointer-free __DATA sections (__llgo_noptrbss,
// __llgo_noptrdata, __llgo_pcl, and __llgo_fie) and Apple dyld-shared-cache
// system framework writable segments (/System/Library/, /usr/lib/) with BDWGC's
// static-root exclusion table before the first collection runs so GC neither
// scans them nor faults cold system framework pages into RSS.
func coroV2ExcludeNoPtrBSS() {
	if _, ok := atomic.CompareAndExchange(&coroV2NoPtrBSSExcluded, 0, 1); !ok {
		return
	}
	excludeDataSection(c.Str("__llgo_noptrbss"))
	excludeDataSection(c.Str("__llgo_noptrdata"))
	excludeDataSection(c.Str("__llgo_pcl"))
	excludeDataSection(c.Str("__llgo_fie"))
	excludeSysDylibStaticRoots()
}
