//go:build !windows && !(llgo && llgo_coro_v2 && !baremetal && !wasm)

package runtime

import _ "unsafe"

//go:linkname fastrand C.rand
func fastrand() uint32

// Fastrand exposes the core random source to the public runtime compatibility
// package.
func Fastrand() uint32 {
	return fastrand()
}
