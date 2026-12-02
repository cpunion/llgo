//go:build (darwin || linux) && !baremetal && llgo_coro_v2

package runtime

import _ "unsafe"

// In CoroV2, goroutines execute cooperatively on P-bound worker OS threads
// and cannot migrate across Ps or be preempted without reaching a coroutine
// suspend point. procPin therefore matches Go's non-preemptive pin semantics
// lock-free by returning the current worker's P id (0 for foreign threads).
func procPin() int {
	pid := int(currentCoroPIDPlus1) - 1
	if pid < 0 {
		return 0
	}
	return pid
}

func procUnpin() {}

//go:linkname sync_runtime_procPin sync.runtime_procPin
func sync_runtime_procPin() int {
	return procPin()
}

//go:linkname sync_runtime_procUnpin sync.runtime_procUnpin
func sync_runtime_procUnpin() {
	procUnpin()
}

//go:linkname sync_atomic_runtime_procPin sync/atomic.runtime_procPin
func sync_atomic_runtime_procPin() int {
	return procPin()
}

//go:linkname sync_atomic_runtime_procUnpin sync/atomic.runtime_procUnpin
func sync_atomic_runtime_procUnpin() {
	procUnpin()
}
