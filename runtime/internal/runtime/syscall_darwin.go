//go:build llgo && llgo_coro_v2 && darwin && !baremetal

package runtime

import "github.com/xgo-dev/llgo/runtime/internal/corov2"

// CoroV2DarwinSyscall3 forwards to corov2.DarwinSyscall3Direct.
func CoroV2DarwinSyscall3(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	return corov2.DarwinSyscall3Direct(fn, a1, a2, a3)
}
