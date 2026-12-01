//go:build llgo && llgo_coro_v2 && darwin && !baremetal

package runtime

import _ "unsafe"

//go:linkname darwinSyscall3 llgo.syscall
func darwinSyscall3(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr)

// CoroV2DarwinSyscall3 implements the fixed-width callers of syscall.syscalln.
// Its caller retains Darwin's errno normalization and pointer keepalives.
// Neither darwinSyscall3 nor ExitSyscallDirect executes Go allocations or reads
// per-P TLS caches, and ExitSyscallDirect only returns after this M reclaims
// its original P, so currentCoroPIDPlus1 remains valid across the syscall
// without two extra Darwin TLV lookups per syscall.
func CoroV2DarwinSyscall3(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	sched := coroSched
	if sched == nil {
		return darwinSyscall3(fn, a1, a2, a3)
	}
	g, entered := sched.EnterSyscallDirect()
	r1, r2, err = darwinSyscall3(fn, a1, a2, a3)
	if entered {
		sched.ExitSyscallDirect(g)
	}
	return
}
