package corov2

import "unsafe"

const (
	// DefaultMinSlab is the initial slab size per goroutine so 100k parked
	// goroutines stay compact (~256B base slab + G header).
	DefaultMinSlab uintptr = 256
	// DefaultMaxSlab caps normal slab growth; larger individual frames receive
	// exact-fit dedicated slabs.
	DefaultMaxSlab uintptr = 16384

	frameHdrSize uintptr = 8
)

type frameHdr struct {
	prevTop uint32
	size    uint32
}

type arenaSlab struct {
	base      unsafe.Pointer
	backing   []byte // non-nil only when allocated via Go fallback allocator
	cap       uintptr
	top       uintptr
	liveCount uint32
	prev      *arenaSlab
}

// Arena is a per-G LIFO bump-allocated frame slab stack.
//
// Go goroutines allocate and free coroutine frames in strict LIFO order along
// the call stack, making fast-path Alloc and Free a few instructions with zero
// global lock contention. Non-LIFO frees (if ever emitted) are handled safely
// via per-slab liveCount tracking without leaking memory.
type Arena struct {
	cur     *arenaSlab
	nextCap uintptr
	// Stats for diagnostics and tests (single-G owned; no atomics needed).
	AllocCount uint64
	FreeCount  uint64
	SlabCount  uint32
	PeakBytes  uintptr
	CurBytes   uintptr
}

func alignUp(n, align uintptr) uintptr {
	if align < 8 {
		align = 8
	}
	mask := align - 1
	return (n + mask) &^ mask
}

// Alloc allocates size bytes aligned to align (power of two, min 8) from a.
// Returned memory is zeroed.
func (a *Arena) Alloc(size, align uintptr, allocFn func(uintptr) unsafe.Pointer) unsafe.Pointer {
	if size == 0 {
		size = 8
	}
	if align < 8 {
		align = 8
	}
	a.AllocCount++

	if s := a.cur; s != nil {
		off := alignUp(s.top+frameHdrSize, align)
		end := off + size
		if end <= s.cap {
			hdr := (*frameHdr)(unsafe.Add(s.base, off-frameHdrSize))
			hdr.prevTop = uint32(s.top)
			hdr.size = uint32(size)
			ptr := unsafe.Add(s.base, off)
			s.top = end
			s.liveCount++
			a.CurBytes += size
			if a.CurBytes > a.PeakBytes {
				a.PeakBytes = a.CurBytes
			}
			return ptr
		}
	}

	return a.allocSlow(size, align, allocFn)
}

func (a *Arena) allocSlow(size, align uintptr, allocFn func(uintptr) unsafe.Pointer) unsafe.Pointer {
	// Worst-case alignment slack inside the new slab.
	need := frameHdrSize + align + size
	slabCap := a.nextCap
	if slabCap < DefaultMinSlab {
		slabCap = DefaultMinSlab
	}
	if need > slabCap {
		slabCap = alignUp(need, 64)
	}
	next := slabCap * 2
	if next > DefaultMaxSlab {
		next = DefaultMaxSlab
	}
	a.nextCap = next

	s := &arenaSlab{
		cap:  slabCap,
		prev: a.cur,
	}
	if allocFn != nil {
		s.base = allocFn(slabCap)
	} else {
		s.backing = make([]byte, slabCap)
		s.base = unsafe.Pointer(&s.backing[0])
	}
	a.cur = s
	a.SlabCount++

	// Align relative to actual base address so strict alignments (> slab base
	// alignment) are always honored.
	baseAddr := uintptr(s.base)
	startAddr := alignUp(baseAddr+frameHdrSize, align)
	off := startAddr - baseAddr
	end := off + size
	hdr := (*frameHdr)(unsafe.Add(s.base, off-frameHdrSize))
	hdr.prevTop = 0
	hdr.size = uint32(size)
	s.top = end
	s.liveCount = 1
	a.CurBytes += size
	if a.CurBytes > a.PeakBytes {
		a.PeakBytes = a.CurBytes
	}
	return unsafe.Add(s.base, off)
}

// Free releases a frame pointer previously returned by Alloc and zeroes its
// bytes so conservative GC never retains stale pointers from dead frames.
func (a *Arena) Free(ptr unsafe.Pointer, freeFn func(unsafe.Pointer)) {
	if ptr == nil {
		return
	}
	a.FreeCount++
	addr := uintptr(ptr)

	// Fast path: LIFO pop from current slab.
	if s := a.cur; s != nil {
		base := uintptr(s.base)
		if addr >= base+frameHdrSize && addr < base+s.top {
			off := addr - base
			hdr := (*frameHdr)(unsafe.Add(s.base, off-frameHdrSize))
			sz := uintptr(hdr.size)
			if a.CurBytes >= sz {
				a.CurBytes -= sz
			} else {
				a.CurBytes = 0
			}
			if off+sz == s.top {
				prevTop := uintptr(hdr.prevTop)
				memZero(unsafe.Add(s.base, off-frameHdrSize), frameHdrSize+sz)
				s.top = prevTop
				s.liveCount--
				if s.liveCount == 0 {
					s.top = 0
					if s.prev != nil {
						a.popCurSlab(freeFn)
					}
				}
				return
			}
			// Non-LIFO inside current slab.
			memZero(ptr, sz)
			s.liveCount--
			if s.liveCount == 0 {
				s.top = 0
				if s.prev != nil {
					a.popCurSlab(freeFn)
				}
			}
			return
		}
	}

	// Slow path: search previous slabs (non-LIFO edge case).
	var child *arenaSlab
	for s := a.cur; s != nil; child, s = s, s.prev {
		base := uintptr(s.base)
		if addr >= base+frameHdrSize && addr < base+s.top {
			off := addr - base
			hdr := (*frameHdr)(unsafe.Add(s.base, off-frameHdrSize))
			sz := uintptr(hdr.size)
			if a.CurBytes >= sz {
				a.CurBytes -= sz
			} else {
				a.CurBytes = 0
			}
			memZero(ptr, sz)
			s.liveCount--
			if s.liveCount == 0 {
				s.top = 0
				if s.prev != nil || child != nil {
					if child == nil {
						a.cur = s.prev
					} else {
						child.prev = s.prev
					}
					a.SlabCount--
					if freeFn != nil && s.backing == nil {
						freeFn(s.base)
					}
					s.base = nil
					s.backing = nil
				}
			}
			return
		}
	}
}

func (a *Arena) popCurSlab(freeFn func(unsafe.Pointer)) {
	s := a.cur
	a.cur = s.prev
	a.SlabCount--
	if freeFn != nil && s.backing == nil {
		freeFn(s.base)
	}
	s.base = nil
	s.backing = nil
	s.prev = nil
}

// Reset frees every slab owned by the arena when the goroutine terminates.
func (a *Arena) Reset(freeFn func(unsafe.Pointer)) {
	for a.cur != nil {
		s := a.cur
		if s.top > 0 {
			memZero(s.base, s.top)
		}
		a.popCurSlab(freeFn)
	}
	a.nextCap = 0
	a.CurBytes = 0
}

// ResetKeepBase frees overflow slabs while retaining the smallest base slab so
// pooled Gs reuse their initial slab with zero GC allocations.
func (a *Arena) ResetKeepBase(freeFn func(unsafe.Pointer)) {
	for a.cur != nil && a.cur.prev != nil {
		s := a.cur
		if s.top > 0 {
			memZero(s.base, s.top)
		}
		a.popCurSlab(freeFn)
	}
	if s := a.cur; s != nil {
		if s.top > 0 {
			memZero(s.base, s.top)
			s.top = 0
		}
		s.liveCount = 0
		if s.cap > DefaultMinSlab*2 {
			// Don't retain oversized slabs in the free-G pool.
			a.popCurSlab(freeFn)
			a.nextCap = 0
		} else {
			a.nextCap = s.cap * 2
		}
	}
	a.CurBytes = 0
}
