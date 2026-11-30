package runtime

import (
	"sync/atomic"
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/clite/tls"
	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

type syncPoolHandle struct {
	tls  tls.Handle[unsafe.Pointer]
	perP []unsafe.Pointer
}

var syncPoolInitMu uint32

//go:linkname syncRuntimePoolLocalInit sync.runtime_poolLocalInit
func syncRuntimePoolLocalInit(local, victim *unsafe.Pointer) unsafe.Pointer {
	if ptr := atomic.LoadPointer(local); ptr != nil {
		return ptr
	}
	for !atomic.CompareAndSwapUint32(&syncPoolInitMu, 0, 1) {
	}
	ptr := atomic.LoadPointer(local)
	if ptr == nil {
		ptr = syncRuntimePoolLocalAlloc(victim)
		atomic.StorePointer(local, ptr)
	}
	atomic.StoreUint32(&syncPoolInitMu, 0)
	return ptr
}

//go:linkname syncRuntimePoolLocalAlloc sync.runtime_poolLocalAlloc
func syncRuntimePoolLocalAlloc(victim *unsafe.Pointer) unsafe.Pointer {
	h := &syncPoolHandle{
		tls: tls.Alloc[unsafe.Pointer](func(local *unsafe.Pointer) {
			if local != nil {
				atomic.StorePointer(victim, *local)
			}
		}),
	}
	if n := llruntime.CoroV2ConfiguredMaxProcs(); n > 0 {
		h.perP = make([]unsafe.Pointer, n)
	}
	return unsafe.Pointer(h)
}

//go:linkname syncRuntimePoolLocalGet sync.runtime_poolLocalGet
func syncRuntimePoolLocalGet(handle unsafe.Pointer) unsafe.Pointer {
	h := (*syncPoolHandle)(handle)
	if pid := llruntime.CoroV2CurrentPID(); uint(pid) < uint(len(h.perP)) {
		return h.perP[pid]
	}
	return h.tls.Get()
}

//go:linkname syncRuntimePoolLocalSet sync.runtime_poolLocalSet
func syncRuntimePoolLocalSet(handle, local unsafe.Pointer) {
	h := (*syncPoolHandle)(handle)
	if pid := llruntime.CoroV2CurrentPID(); uint(pid) < uint(len(h.perP)) {
		h.perP[pid] = local
		return
	}
	h.tls.Set(local)
}
