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
	start     unsafe.Pointer // aligned start within base (used by fast G bump path)
	end       uintptr        // base + cap address (uintptr avoids past-end GC false retention)
	backing   []byte         // non-nil only when allocated via Go fallback allocator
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
	spare   *arenaSlab // 1 cached empty overflow slab to prevent steady-state slab thrashing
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

	var s *arenaSlab
	if sp := a.spare; sp != nil && need <= sp.cap {
		a.spare = nil
		sp.top = 0
		sp.liveCount = 0
		sp.prev = a.cur
		s = sp
	} else {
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

		s = &arenaSlab{
			cap:  slabCap,
			prev: a.cur,
		}
		if allocFn != nil {
			s.base = allocFn(slabCap)
		} else {
			s.backing = make([]byte, slabCap)
			s.base = unsafe.Pointer(&s.backing[0])
		}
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
	s.prev = nil
	s.top = 0
	s.liveCount = 0
	// Cache one normal-sized empty overflow slab on the goroutine so repeated
	// child calls crossing the base slab boundary never thrash GC_malloc.
	if a.cur != nil && s.cap <= DefaultMaxSlab && (a.spare == nil || s.cap > a.spare.cap) {
		old := a.spare
		a.spare = s
		if old != nil {
			if freeFn != nil && old.backing == nil {
				freeFn(old.base)
			}
			old.base = nil
			old.backing = nil
		}
		return
	}
	if freeFn != nil && s.backing == nil {
		freeFn(s.base)
	}
	s.base = nil
	s.backing = nil
}

func (a *Arena) dropSpare(freeFn func(unsafe.Pointer)) {
	if sp := a.spare; sp != nil {
		a.spare = nil
		if freeFn != nil && sp.backing == nil {
			freeFn(sp.base)
		}
		sp.base = nil
		sp.backing = nil
		sp.prev = nil
	}
}

// Reset frees every slab owned by the arena when the goroutine terminates.
func (a *Arena) Reset(freeFn func(unsafe.Pointer)) {
	a.dropSpare(freeFn)
	for a.cur != nil {
		s := a.cur
		if s.top > 0 {
			memZero(s.base, s.top)
		}
		a.cur = s.prev
		a.SlabCount--
		if freeFn != nil && s.backing == nil {
			freeFn(s.base)
		}
		s.base = nil
		s.backing = nil
		s.prev = nil
	}
	a.nextCap = 0
	a.CurBytes = 0
}

// ResetKeepBase frees overflow slabs while retaining the smallest base slab so
// pooled Gs reuse their initial slab with zero GC allocations.
func (a *Arena) ResetKeepBase(freeFn func(unsafe.Pointer)) {
	a.dropSpare(freeFn)
	for a.cur != nil && a.cur.prev != nil {
		s := a.cur
		if s.top > 0 {
			memZero(s.base, s.top)
		}
		a.cur = s.prev
		a.SlabCount--
		if freeFn != nil && s.backing == nil {
			freeFn(s.base)
		}
		s.base = nil
		s.backing = nil
		s.prev = nil
	}
	if s := a.cur; s != nil {
		if s.top > 0 {
			memZero(s.base, s.top)
			s.top = 0
		}
		s.liveCount = 0
		if s.cap > DefaultMinSlab*2 {
			// Don't retain oversized slabs in the free-G pool.
			a.cur = nil
			a.SlabCount--
			if freeFn != nil && s.backing == nil {
				freeFn(s.base)
			}
			s.base = nil
			s.backing = nil
			a.nextCap = 0
		} else {
			a.nextCap = s.cap * 2
		}
	}
	a.CurBytes = 0
}

func (g *G) inlineBounds() (base, start unsafe.Pointer, startOff uintptr, endAddr uintptr) {
	base = unsafe.Pointer(&g.inlineBuf[0])
	baseAddr := uintptr(base)
	startOff = ((baseAddr + 15) &^ 15) - baseAddr
	endAddr = baseAddr + unsafe.Sizeof(g.inlineBuf)
	start = unsafe.Add(base, startOff)
	return base, start, startOff, endAddr
}

// InitInlineArena binds g.SlabCur/SlabEnd to g's embedded inline base slab so
// small goroutines allocate frames with zero GC_malloc calls.
func (g *G) InitInlineArena() {
	_, start, startOff, endAddr := g.inlineBounds()
	g.ovfCur = nil
	g.ovfDepth = 0
	g.ovfNextCap = 384
	g.inlineTop = uint8(startOff)
	g.SlabCur = start
	g.SlabEnd = endAddr
}

// OvfDepth returns the current number of chained overflow frame slabs on g.
func (g *G) OvfDepth() uint16 {
	return g.ovfDepth
}

// AllocFrameSlow handles coroutine frame allocations that overflow g's inline
// bump pointer or require alignment > 16 bytes. size must be 16-byte aligned.
func (g *G) AllocFrameSlow(size, align uintptr, allocFn func(uintptr) unsafe.Pointer) unsafe.Pointer {
	if size == 0 {
		size = 16
	}
	size = (size + 15) &^ 15
	if align < 16 {
		align = 16
	}
	if g.SlabCur == nil {
		g.InitInlineArena()
	}
	if align <= 16 && uintptr(g.SlabCur)+size <= g.SlabEnd {
		ptr := g.SlabCur
		g.SlabCur = unsafe.Add(ptr, size)
		return ptr
	}
	if g.ovfCur == nil {
		baseAddr := uintptr(unsafe.Pointer(&g.inlineBuf[0]))
		g.inlineTop = uint8(uintptr(g.SlabCur) - baseAddr)
	} else {
		g.ovfCur.top = uintptr(g.SlabCur) - uintptr(g.ovfCur.base)
	}

	need := size + align
	var s *arenaSlab
	if sp := g.ovfSpare; sp != nil && align <= 16 && uintptr(sp.start)+size <= sp.end {
		g.ovfSpare = nil
		sp.prev = g.ovfCur
		s = sp
	} else {
		minCap := uintptr(4096)
		if g.ovfCur == nil && g.inlineTop <= 8 && need <= 384 {
			minCap = 384
		}
		slabCap := uintptr(g.ovfNextCap)
		if slabCap < minCap {
			slabCap = minCap
		}
		if need > slabCap {
			slabCap = alignUp(need, 64)
		}
		next := uintptr(4096)
		if slabCap >= 4096 {
			next = slabCap * 2
			if next > DefaultMaxSlab {
				next = DefaultMaxSlab
			}
		}
		g.ovfNextCap = uint16(next)

		// External slabs can come from BDWGC. Its interior-pointer byte
		// would push a page-multiple request into another heap block.
		// Preserve the growth target above and trim only unused space.
		if allocFn != nil && slabCap >= 4096 && slabCap&4095 == 0 && need <= slabCap-16 {
			slabCap -= 16
		}

		s = &arenaSlab{
			cap:  slabCap,
			prev: g.ovfCur,
		}
		if allocFn != nil {
			s.base = allocFn(slabCap)
		} else {
			s.backing = make([]byte, slabCap)
			s.base = unsafe.Pointer(&s.backing[0])
		}
		baseAddr := uintptr(s.base)
		startOff := alignUp(baseAddr, align) - baseAddr
		s.start = unsafe.Add(s.base, startOff)
		s.end = baseAddr + slabCap
	}
	g.ovfCur = s
	g.ovfDepth++
	ptr := s.start
	g.SlabCur = unsafe.Add(ptr, size)
	g.SlabEnd = s.end
	s.top = uintptr(g.SlabCur) - uintptr(s.base)
	return ptr
}

// FreeFrameSlow handles coroutine frame frees that cross slab boundaries or
// occur out of LIFO order (e.g. llvm.coro.destroy).
func (g *G) FreeFrameSlow(ptr unsafe.Pointer, size uintptr, freeFn func(unsafe.Pointer)) {
	if ptr == nil {
		return
	}
	size = (size + 15) &^ 15
	memZero(ptr, size)

	if g.SlabCur == nil {
		return
	}
	addr := uintptr(ptr)
	for g.ovfCur != nil {
		s := g.ovfCur
		startAddr := uintptr(s.start)
		if addr >= startAddr && addr < s.end {
			if addr+size == uintptr(g.SlabCur) {
				g.SlabCur = ptr
				s.top = addr - uintptr(s.base)
			}
			return
		}
		// ptr belongs to a previous slab: if current overflow slab is empty,
		// pop it into g.ovfSpare (reusing it on the next child call with 0
		// allocs) and continue unwinding to the parent slab.
		if uintptr(g.SlabCur) == startAddr {
			g.ovfCur = s.prev
			if g.ovfDepth > 0 {
				g.ovfDepth--
			}
			s.prev = nil
			s.top = startAddr - uintptr(s.base)
			if s.cap <= DefaultMaxSlab && (g.ovfSpare == nil || s.cap > g.ovfSpare.cap) {
				old := g.ovfSpare
				g.ovfSpare = s
				if old != nil {
					if freeFn != nil && old.backing == nil {
						freeFn(old.base)
					}
					old.base = nil
					old.backing = nil
				}
			} else {
				if freeFn != nil && s.backing == nil {
					freeFn(s.base)
				}
				s.base = nil
				s.backing = nil
			}
			if prev := g.ovfCur; prev != nil {
				g.SlabCur = unsafe.Add(prev.base, prev.top)
				g.SlabEnd = prev.end
			} else {
				base, _, _, endAddr := g.inlineBounds()
				g.SlabCur = unsafe.Add(base, uintptr(g.inlineTop))
				g.SlabEnd = endAddr
			}
			continue
		}
		// Non-LIFO free in an older slab: memory was already zeroed above.
		return
	}

	// Currently on inlineBuf.
	_, start, _, endAddr := g.inlineBounds()
	if addr >= uintptr(start) && addr < endAddr {
		if addr+size == uintptr(g.SlabCur) {
			g.SlabCur = ptr
		}
	}
}

func zero64(p unsafe.Pointer) {
	*(*uint64)(p) = 0
	*(*uint64)(unsafe.Add(p, 8)) = 0
	*(*uint64)(unsafe.Add(p, 16)) = 0
	*(*uint64)(unsafe.Add(p, 24)) = 0
	*(*uint64)(unsafe.Add(p, 32)) = 0
	*(*uint64)(unsafe.Add(p, 40)) = 0
	*(*uint64)(unsafe.Add(p, 48)) = 0
	*(*uint64)(unsafe.Add(p, 56)) = 0
}

// FreeSuspFrame releases a cold .susp continuation frame allocated lazily
// after a suspending child call returned non-nil. When this frame sits at the
// top of g's slab stack (i.e. it is the outermost .susp wrapper for the
// suspended subtree), all inner child and .susp frames allocated after
// savedCur have already completed and zeroed themselves, so g.SlabCur rewinds
// cleanly all the way back to savedCur with zero slab leak.
func (g *G) FreeSuspFrame(ptr unsafe.Pointer, size uintptr, savedCur unsafe.Pointer, freeFn func(unsafe.Pointer)) {
	if ptr == nil {
		return
	}
	size = (size + 15) &^ 15
	if size > 320 || uintptr(ptr)&7 != 0 {
		g.freeSuspFullSlow(ptr, size, savedCur, freeFn)
		return
	}
	// Unrolled <=64B zeroing blocks keep the common .susp/.osr path a pure leaf
	// function (0 callee-saved spills) with inline stp q0, q0 instead of PLT _bzero.
	p := ptr
	rem := size
	if rem >= 64 {
		zero64(p)
		p = unsafe.Add(p, 64)
		rem -= 64
	}
	if rem >= 64 {
		zero64(p)
		p = unsafe.Add(p, 64)
		rem -= 64
	}
	if rem >= 64 {
		zero64(p)
		p = unsafe.Add(p, 64)
		rem -= 64
	}
	if rem >= 64 {
		zero64(p)
		p = unsafe.Add(p, 64)
		rem -= 64
	}
	if rem >= 64 {
		zero64(p)
		p = unsafe.Add(p, 64)
		rem -= 64
	}
	if rem >= 32 {
		*(*uint64)(p) = 0
		*(*uint64)(unsafe.Add(p, 8)) = 0
		*(*uint64)(unsafe.Add(p, 16)) = 0
		*(*uint64)(unsafe.Add(p, 24)) = 0
		p = unsafe.Add(p, 32)
		rem -= 32
	}
	if rem >= 16 {
		*(*uint64)(p) = 0
		*(*uint64)(unsafe.Add(p, 8)) = 0
	}
	cur := g.SlabCur
	if cur == nil {
		return
	}
	s := g.ovfCur
	if s != nil && uintptr(cur) == uintptr(s.start) {
		g.freeSuspRewindSlow(ptr, size, savedCur, freeFn)
		return
	}
	addr := uintptr(ptr)
	if addr+size != uintptr(cur) {
		// An outer .susp wrapper sits above us on the slab; it will rewind the
		// entire subtree back to savedCur when it finishes.
		return
	}
	if savedCur == nil {
		g.SlabCur = ptr
		if s != nil {
			s.top = addr - uintptr(s.base)
		}
		return
	}
	savedAddr := uintptr(savedCur)
	if s != nil {
		if savedAddr >= uintptr(s.start) && savedAddr <= s.end {
			g.SlabCur = savedCur
			s.top = savedAddr - uintptr(s.base)
			return
		}
		g.freeSuspRewindSlow(ptr, size, savedCur, freeFn)
		return
	}
	base, start, _, endAddr := g.inlineBounds()
	if savedAddr >= uintptr(start) && savedAddr <= endAddr {
		g.SlabCur = savedCur
		g.SlabEnd = endAddr
		g.inlineTop = uint8(savedAddr - uintptr(base))
	}
}

//go:noinline
func (g *G) freeSuspFullSlow(ptr unsafe.Pointer, size uintptr, savedCur unsafe.Pointer, freeFn func(unsafe.Pointer)) {
	memZero(ptr, size)
	if g.SlabCur == nil {
		return
	}
	g.freeSuspRewindSlow(ptr, size, savedCur, freeFn)
}

//go:noinline
func (g *G) freeSuspRewindSlow(ptr unsafe.Pointer, size uintptr, savedCur unsafe.Pointer, freeFn func(unsafe.Pointer)) {
	// Pop any empty overflow slabs left above ptr by inner LIFO fast-frees.
	for g.ovfCur != nil && uintptr(g.SlabCur) == uintptr(g.ovfCur.start) {
		g.popOvfSlab(freeFn)
	}
	addr := uintptr(ptr)
	if addr+size != uintptr(g.SlabCur) {
		return
	}
	if savedCur == nil {
		g.SlabCur = ptr
		if s := g.ovfCur; s != nil {
			s.top = addr - uintptr(s.base)
		}
		return
	}
	savedAddr := uintptr(savedCur)
	for g.ovfCur != nil {
		s := g.ovfCur
		startAddr := uintptr(s.start)
		if savedAddr >= startAddr && savedAddr <= s.end {
			g.SlabCur = savedCur
			s.top = savedAddr - uintptr(s.base)
			return
		}
		g.popOvfSlab(freeFn)
	}
	base, start, _, endAddr := g.inlineBounds()
	if savedAddr >= uintptr(start) && savedAddr <= endAddr {
		g.SlabCur = savedCur
		g.SlabEnd = endAddr
		g.inlineTop = uint8(savedAddr - uintptr(base))
	}
}

func (g *G) popOvfSlab(freeFn func(unsafe.Pointer)) {
	s := g.ovfCur
	startAddr := uintptr(s.start)
	g.ovfCur = s.prev
	if g.ovfDepth > 0 {
		g.ovfDepth--
	}
	s.prev = nil
	s.top = startAddr - uintptr(s.base)
	if s.cap <= DefaultMaxSlab && (g.ovfSpare == nil || s.cap > g.ovfSpare.cap) {
		old := g.ovfSpare
		g.ovfSpare = s
		if old != nil {
			if freeFn != nil && old.backing == nil {
				freeFn(old.base)
			}
			old.base = nil
			old.backing = nil
		}
	} else {
		if freeFn != nil && s.backing == nil {
			freeFn(s.base)
		}
		s.base = nil
		s.backing = nil
	}
	if prev := g.ovfCur; prev != nil {
		g.SlabCur = unsafe.Add(prev.base, prev.top)
		g.SlabEnd = prev.end
	} else {
		base, _, _, endAddr := g.inlineBounds()
		g.SlabCur = unsafe.Add(base, uintptr(g.inlineTop))
		g.SlabEnd = endAddr
	}
}

// ResetArena releases overflow slabs and resets g's embedded inline slab for
// reuse in the free-G pool (keepInline=true) or final teardown. Pooled Gs keep
// at most one small zeroed overflow slab (<= 4096B) in ovfSpare so recycled
// short-lived goroutines (e.g. net/http backgroundRead) reuse slabs with zero
// GC_malloc calls, while never inflating 100k parked-G memory.
func (g *G) ResetArena(keepInline bool, freeFn func(unsafe.Pointer)) {
	var keptSpare *arenaSlab
	if keepInline && g.ovfSpare != nil && g.ovfSpare.cap <= 4096 {
		keptSpare = g.ovfSpare
		g.ovfSpare = nil
	} else if sp := g.ovfSpare; sp != nil {
		g.ovfSpare = nil
		if freeFn != nil && sp.backing == nil {
			freeFn(sp.base)
		}
		sp.base = nil
		sp.backing = nil
		sp.prev = nil
	}
	if g.ovfCur != nil && g.SlabCur != nil {
		g.ovfCur.top = uintptr(g.SlabCur) - uintptr(g.ovfCur.base)
	}
	for g.ovfCur != nil {
		s := g.ovfCur
		if s.top > 0 {
			memZero(s.base, s.top)
		}
		g.ovfCur = s.prev
		s.prev = nil
		s.top = uintptr(s.start) - uintptr(s.base)
		if keepInline && s.cap <= 4096 && (keptSpare == nil || s.cap > keptSpare.cap) {
			if keptSpare != nil {
				if freeFn != nil && keptSpare.backing == nil {
					freeFn(keptSpare.base)
				}
				keptSpare.base = nil
				keptSpare.backing = nil
			}
			keptSpare = s
			continue
		}
		if freeFn != nil && s.backing == nil {
			freeFn(s.base)
		}
		s.base = nil
		s.backing = nil
	}
	base, start, startOff, _ := g.inlineBounds()
	top := uintptr(g.inlineTop)
	if g.SlabCur != nil {
		curOff := uintptr(g.SlabCur) - uintptr(base)
		if curOff <= unsafe.Sizeof(g.inlineBuf) {
			top = curOff
		}
	}
	if top > startOff {
		memZero(start, top-startOff)
	}
	if keepInline {
		g.InitInlineArena()
		g.ovfSpare = keptSpare
	} else {
		g.ovfNextCap = 0
		g.ovfDepth = 0
		g.inlineTop = 0
		g.SlabCur = nil
		g.SlabEnd = 0
	}
}
