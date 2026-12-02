//go:build !llgo

package corov2

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

func osYield() { runtime.Gosched() }

type osMutex struct {
	mu sync.Mutex
}

func (m *osMutex) init()   {}
func (m *osMutex) lock()   { m.mu.Lock() }
func (m *osMutex) unlock() { m.mu.Unlock() }

type osCond struct {
	mu    *osMutex
	ch    chan struct{}
	chMu  sync.Mutex
	waitN int
}

func (c *osCond) init(m *osMutex) {
	c.mu = m
}

func (c *osCond) wait(m *osMutex) {
	c.waitTimeout(m, -1)
}

// waitTimeout releases m, waits until signaled or timeoutNs elapses
// (timeoutNs < 0 waits indefinitely), and re-acquires m before returning.
func (c *osCond) waitTimeout(m *osMutex, timeoutNs int64) {
	c.chMu.Lock()
	if c.ch == nil {
		c.ch = make(chan struct{})
	}
	ch := c.ch
	c.waitN++
	c.chMu.Unlock()

	m.unlock()
	if timeoutNs < 0 {
		<-ch
	} else if timeoutNs > 0 {
		timer := time.NewTimer(time.Duration(timeoutNs))
		select {
		case <-ch:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
	m.lock()
}

func (c *osCond) signal() {
	c.broadcast()
}

func (c *osCond) broadcast() {
	c.chMu.Lock()
	if c.ch != nil {
		close(c.ch)
		c.ch = nil
		c.waitN = 0
	}
	c.chMu.Unlock()
}

func atomicLoadU32(p *uint32) uint32               { return atomic.LoadUint32(p) }
func atomicStoreU32(p *uint32, v uint32)           { atomic.StoreUint32(p, v) }
func atomicCasU32(p *uint32, old, new uint32) bool { return atomic.CompareAndSwapUint32(p, old, new) }
func atomicSwapU32(p *uint32, new uint32) uint32   { return atomic.SwapUint32(p, new) }
func atomicAddU32(p *uint32, d uint32) uint32      { return atomic.AddUint32(p, d) }
func atomicOrU32(p *uint32, v uint32)              { atomic.OrUint32(p, v) }

func atomicLoadI64(p *int64) int64               { return atomic.LoadInt64(p) }
func atomicStoreI64(p *int64, v int64)           { atomic.StoreInt64(p, v) }
func atomicCasI64(p *int64, old, new int64) bool { return atomic.CompareAndSwapInt64(p, old, new) }
func atomicAddI64(p *int64, d int64) int64    { return atomic.AddInt64(p, d) }
func atomicAddU64(p *uint64, d uint64) uint64 { return atomic.AddUint64(p, d) }
func atomicLoadU64(p *uint64) uint64          { return atomic.LoadUint64(p) }

func atomicLoadPtr(p *unsafe.Pointer) unsafe.Pointer     { return atomic.LoadPointer(p) }
func atomicStorePtr(p *unsafe.Pointer, v unsafe.Pointer) { atomic.StorePointer(p, v) }
func atomicCasPtr(p *unsafe.Pointer, old, new unsafe.Pointer) bool {
	return atomic.CompareAndSwapPointer(p, old, new)
}

func atomicLoadUptr(p *uintptr) uintptr     { return atomic.LoadUintptr(p) }
func atomicStoreUptr(p *uintptr, v uintptr) { atomic.StoreUintptr(p, v) }
func atomicCasUptr(p *uintptr, old, new uintptr) bool {
	return atomic.CompareAndSwapUintptr(p, old, new)
}
func atomicSwapUptr(p *uintptr, new uintptr) uintptr { return atomic.SwapUintptr(p, new) }

func defaultNowNs() int64 {
	return time.Now().UnixNano()
}

func defaultStartThread(fn func()) {
	go fn()
}

func memZero(ptr unsafe.Pointer, n uintptr) {
	if ptr == nil || n == 0 {
		return
	}
	b := unsafe.Slice((*byte)(ptr), n)
	for i := range b {
		b[i] = 0
	}
}

func memCopy(dst, src unsafe.Pointer, n uintptr) {
	if dst == nil || src == nil || n == 0 {
		return
	}
	copy(unsafe.Slice((*byte)(dst), n), unsafe.Slice((*byte)(src), n))
}
