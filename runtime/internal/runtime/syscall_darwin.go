//go:build llgo && llgo_coro_v2 && darwin && !baremetal

package runtime

import _ "unsafe"

//go:linkname darwinSyscall3 llgo.syscall
func darwinSyscall3(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr)

// CoroV2DarwinSyscall3 implements the fixed-width callers of syscall.syscalln.
// Its caller retains Darwin's errno normalization and pointer keepalives.
func CoroV2DarwinSyscall3(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	sched := coroSched
	if sched == nil {
		return darwinSyscall3(fn, a1, a2, a3)
	}
	// This call returns on the same native thread. Keep the original G
	// even if a compensation worker takes its P during the syscall.
	g := coroV2CurrentG()
	sched.EnterSyscall(g)
	r1, r2, err = darwinSyscall3(fn, a1, a2, a3)
	sched.ExitSyscall(g)
	return
}
