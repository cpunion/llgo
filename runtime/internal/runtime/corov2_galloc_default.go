//go:build llgo && llgo_coro_v2 && (nogc || baremetal || wasm)

package runtime

import "unsafe"

func coroV2GListAllocator() func(uintptr) unsafe.Pointer {
	return nil
}
