//go:build llgo && llgo_coro_v2 && darwin && !baremetal

package corov2

import _ "unsafe"

//go:linkname darwinSyscall3 llgo.syscall
func darwinSyscall3(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr)

var activeDarwinSched *Scheduler

// SetActiveDarwinScheduler registers the active CoroV2 scheduler for direct
// __llgo_coro_darwin_syscall3 calls without a cross-package wrapper frame.
func SetActiveDarwinScheduler(s *Scheduler) {
	activeDarwinSched = s
}

// DarwinSyscall3Direct executes a fixed-width 3-argument Darwin libc syscall
// bracketed by inline EnterSyscall/ExitSyscall state updates so hot read/write
// syscalls avoid two cross-package calls and extra register spills.
//
//go:linkname DarwinSyscall3Direct __llgo_coro_darwin_syscall3
func DarwinSyscall3Direct(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	s := activeDarwinSched
	var g *G
	var p *P
	if s != nil && atomicLoadU32(&s.multiG) != 0 {
		if cg := directCurrentGP(); cg != nil && cg.inSyscall == 0 {
			if cp := cg.curP; cp != nil && atomicLoadU32(&cp.inSyscall) == 0 {
				g = cg
				p = cp
				g.inSyscall = 1
				p.syscallTick++
				atomicStoreU32(&p.inSyscall, 1)
			}
		}
	}
	r1, r2, err = darwinSyscall3(fn, a1, a2, a3)
	if p != nil {
		g.inSyscall = 0
		if !atomicCasU32(&p.inSyscall, 1, 0) {
			s.exitSyscallRetakeWait(p)
		}
	}
	return
}
