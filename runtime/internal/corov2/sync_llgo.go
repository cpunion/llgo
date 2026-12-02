//go:build llgo && !wasm && !windows

package corov2

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	rtsync "github.com/xgo-dev/llgo/runtime/internal/sync"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

type osMutex struct {
	mu rtsync.Mutex
}

func (m *osMutex) init()   { m.mu.Init(nil) }
func (m *osMutex) lock()   { m.mu.Lock() }
func (m *osMutex) unlock() { m.mu.Unlock() }

type osCond struct {
	cond rtsync.Cond
}

func (cond *osCond) init(_ *osMutex) { cond.cond.Init(nil) }
func (cond *osCond) wait(m *osMutex) { cond.cond.Wait(&m.mu) }
func (cond *osCond) signal()         { cond.cond.Signal() }
func (cond *osCond) broadcast()      { cond.cond.Broadcast() }

func (cond *osCond) waitTimeout(m *osMutex, timeoutNs int64) {
	if timeoutNs < 0 {
		cond.cond.Wait(&m.mu)
		return
	}
	if timeoutNs == 0 {
		return
	}
	condTimedWaitOS(&cond.cond, &m.mu, timeoutNs)
}

func atomicLoadU32(p *uint32) uint32 { return atomic.Load(p) }
func atomicStoreU32(p *uint32, v uint32) {
	atomic.Store(p, v)
}
func atomicCasU32(p *uint32, old, new uint32) bool {
	_, ok := atomic.CompareAndExchange(p, old, new)
	return ok
}
func atomicSwapU32(p *uint32, new uint32) uint32 { return atomic.Exchange(p, new) }
func atomicAddU32(p *uint32, d uint32) uint32    { return atomic.Add(p, d) + d }
func atomicOrU32(p *uint32, v uint32)            { atomic.Or(p, v) }

func atomicLoadI64(p *int64) int64     { return atomic.Load(p) }
func atomicStoreI64(p *int64, v int64) { atomic.Store(p, v) }
func atomicCasI64(p *int64, old, new int64) bool {
	_, ok := atomic.CompareAndExchange(p, old, new)
	return ok
}
func atomicAddI64(p *int64, d int64) int64    { return atomic.Add(p, d) + d }
func atomicAddU64(p *uint64, d uint64) uint64 { return atomic.Add(p, d) + d }
func atomicLoadU64(p *uint64) uint64          { return atomic.Load(p) }

func atomicLoadPtr(p *unsafe.Pointer) unsafe.Pointer     { return atomic.Load(p) }
func atomicStorePtr(p *unsafe.Pointer, v unsafe.Pointer) { atomic.Store(p, v) }
func atomicCasPtr(p *unsafe.Pointer, old, new unsafe.Pointer) bool {
	_, ok := atomic.CompareAndExchange(p, old, new)
	return ok
}

func atomicLoadUptr(p *uintptr) uintptr              { return atomic.Load(p) }
func atomicStoreUptr(p *uintptr, v uintptr)          { atomic.Store(p, v) }
func atomicSwapUptr(p *uintptr, new uintptr) uintptr { return atomic.Exchange(p, new) }
func atomicCasUptr(p *uintptr, old, new uintptr) bool {
	_, ok := atomic.CompareAndExchange(p, old, new)
	return ok
}

func defaultStartThread(fn func()) {
	// Native runtime supplies Hooks.StartThread via pthread/GC_pthread_create.
	fn()
}

//go:linkname c_sched_yield C.sched_yield
func c_sched_yield() c.Int

func osYield() { c_sched_yield() }

func memZero(ptr unsafe.Pointer, n uintptr) {
	if ptr == nil || n == 0 {
		return
	}
	if n <= 320 && n&7 == 0 && uintptr(ptr)&7 == 0 {
		p := ptr
		off := uintptr(0)
		for ; off+16 <= n; off += 16 {
			*(*uint64)(unsafe.Add(p, off)) = 0
			*(*uint64)(unsafe.Add(p, off+8)) = 0
		}
		if off < n {
			*(*uint64)(unsafe.Add(p, off)) = 0
		}
		return
	}
	c.Memset(ptr, 0, n)
}

func memCopy(dst, src unsafe.Pointer, n uintptr) {
	if dst == nil || src == nil || n == 0 {
		return
	}
	c.Memcpy(dst, src, n)
}
