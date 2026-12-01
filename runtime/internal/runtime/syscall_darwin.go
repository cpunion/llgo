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
	// Resolve TLS slot once and unbind PID before publishing p.inSyscall=1 so
	// a compensation M can never observe overlapping P ownership.
	pidPtr := &currentCoroPIDPlus1
	savedPID := *pidPtr
	*pidPtr = 0
	g, entered := sched.EnterSyscallDirect()
	if !entered {
		*pidPtr = savedPID
	}
	r1, r2, err = darwinSyscall3(fn, a1, a2, a3)
	if entered {
		if pid := sched.ExitSyscallDirect(g); pid >= 0 {
			*pidPtr = pid + 1
		}
	}
	return
}
