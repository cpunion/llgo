//go:build darwin && !baremetal

package runtime

import _ "unsafe"

//go:linkname darwinSyscall3 llgo.syscall
func darwinSyscall3(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr)

// CoroV2DarwinSyscall3 implements the fixed-width callers of syscall.syscalln.
// Its caller retains Darwin's errno normalization and pointer keepalives.
func CoroV2DarwinSyscall3(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	CoroV2EnterSyscall()
	r1, r2, err = darwinSyscall3(fn, a1, a2, a3)
	CoroV2ExitSyscall()
	return
}
