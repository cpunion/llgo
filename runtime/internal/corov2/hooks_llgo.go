//go:build llgo && llgo_coro_v2

package corov2

import "unsafe"

// Hot compiler-called runtime hooks live directly in package corov2 so LLVM O2
// inlines SendStart/RecvStart/SelectStart/PushSuspendFrame/ArmRecover without
// a cross-package trampoline call from runtime/internal/runtime.

// directCurrentG holds the current *G pointer in native TLS for zero-call
// binding in execG and compiler-emitted __llgo_coro_current_g lookups.
//
//llgointernal:tls
var directCurrentG uintptr

//go:linkname llgoCoroResumeDirect __llgo_coro_resume
func llgoCoroResumeDirect(hdl unsafe.Pointer)

//go:linkname llgoCoroBindPDirect __llgo_coro_bind_p
func llgoCoroBindPDirect(pidPlus1 int32)

//go:linkname coroV2CurrentGHook __llgo_coro_current_g
func coroV2CurrentGHook() unsafe.Pointer {
	return unsafe.Pointer(directCurrentG)
}

// DirectCurrentGPtr returns the current goroutine pointer from native TLS.
func DirectCurrentGPtr() unsafe.Pointer {
	return unsafe.Pointer(directCurrentG)
}

// SetDirectCurrentG updates the native TLS current-G slot (used by traceback).
func SetDirectCurrentG(gp *G) *G {
	old := (*G)(unsafe.Pointer(directCurrentG))
	directCurrentG = uintptr(unsafe.Pointer(gp))
	return old
}

func directBindG(g *G) {
	directCurrentG = uintptr(unsafe.Pointer(g))
}

func directCurrentGSlot() *uintptr {
	return &directCurrentG
}

func directCurrentGP() *G {
	return (*G)(unsafe.Pointer(directCurrentG))
}

func directBindP(pid int32) {
	if pid >= 0 {
		llgoCoroBindPDirect(pid + 1)
	} else {
		llgoCoroBindPDirect(0)
	}
}

func directResume(hdl unsafe.Pointer) {
	llgoCoroResumeDirect(hdl)
}

//go:linkname coroV2FreeHook __llgo_coro_free
func coroV2FreeHook(gp, ptr unsafe.Pointer, size uintptr) {
	if gp == nil {
		return
	}
	(*G)(gp).FreeFrameSlow(ptr, size, nil)
}

//go:linkname coroV2FreeSuspHook __llgo_coro_free_susp
func coroV2FreeSuspHook(gp, ptr unsafe.Pointer, size uintptr, savedCur unsafe.Pointer) {
	if gp == nil {
		return
	}
	(*G)(gp).FreeSuspFrame(ptr, size, savedCur, nil)
}

//go:linkname coroV2PushFrameHook __llgo_coro_push_frame
func coroV2PushFrameHook(gp, framePtr, hdl, desc unsafe.Pointer, line uint32) {
	g := (*G)(gp)
	f := (*Frame)(framePtr)
	f.Handle = hdl
	f.Parent = nil
	f.Desc = (*FrameDesc)(desc)
	f.Line = line
	g.PushSuspendFrame(f)
}

//go:linkname coroV2PollFairRoot __llgo_coro_poll_fair_root
func coroV2PollFairRoot(gp, frame unsafe.Pointer) bool {
	return (*G)(gp).pollFairRoot((*Frame)(frame))
}

//go:linkname coroV2YieldHook __llgo_coro_yield
func coroV2YieldHook(gp unsafe.Pointer) {
	(*G)(gp).MarkYield()
}

//go:linkname coroV2GoexitHook __llgo_coro_goexit
func coroV2GoexitHook(gp unsafe.Pointer) {
	(*G)(gp).BeginGoexit()
}

//go:linkname coroV2ArmRecoverHook __llgo_coro_arm_recover
func coroV2ArmRecoverHook(gp unsafe.Pointer) uintptr {
	return (*G)(gp).ArmRecover()
}

//go:linkname coroV2BindRecoverHook __llgo_coro_bind_recover
func coroV2BindRecoverHook(gp unsafe.Pointer) uintptr {
	return (*G)(gp).BindRecover()
}

//go:linkname coroV2DisarmRecoverHook __llgo_coro_disarm_recover
func coroV2DisarmRecoverHook(gp unsafe.Pointer, saved uintptr) {
	(*G)(gp).DisarmRecover(saved)
}

//go:linkname coroV2PushTraceHook __llgo_coro_push_trace
func coroV2PushTraceHook(gp, desc unsafe.Pointer, line uint32) {
	g := (*G)(gp)
	if g.Panicking != 0 && g.Goexiting == 0 {
		g.PushTrace((*FrameDesc)(desc), line)
	}
}

//go:linkname coroV2ChanSendStartHook __llgo_coro_chan_send_start
func coroV2ChanSendStartHook(gp, chPtr, valPtr, waiterPtr unsafe.Pointer) int32 {
	g := (*G)(gp)
	ch := (*Chan)(chPtr)
	if ch != nil && g != nil && g.Sched != nil && g.Sched.multiG == 0 {
		if ch.closed == 0 && ch.recvq.first == nil && int(ch.qcount) < ch.dataqsiz {
			es := ch.elemsize
			if es == 8 {
				*(*uint64)(unsafe.Add(ch.buf, uintptr(ch.sendx)*8)) = *(*uint64)(valPtr)
			} else if es > 0 {
				copyElem(unsafe.Add(ch.buf, uintptr(ch.sendx*es)), valPtr, es)
			}
			sx := ch.sendx + 1
			if sx == ch.dataqsiz {
				sx = 0
			}
			ch.sendx = sx
			ch.qcount++
			return 1
		}
	}
	w := (*Waiter)(waiterPtr)
	done, closed := ch.SendStart(g, valPtr, w)
	if closed {
		return 2
	}
	if done {
		return 1
	}
	return 0
}

//go:linkname coroV2ChanSendAfterHook __llgo_coro_chan_send_after
func coroV2ChanSendAfterHook(waiterPtr unsafe.Pointer) int32 {
	w := (*Waiter)(waiterPtr)
	if w.Status.PanicOnWake() {
		return 1
	}
	return 0
}

//go:linkname coroV2ChanRecvStartHook __llgo_coro_chan_recv_start
func coroV2ChanRecvStartHook(gp, chPtr, dstPtr, waiterPtr unsafe.Pointer) int32 {
	g := (*G)(gp)
	ch := (*Chan)(chPtr)
	if ch != nil && g != nil && g.Sched != nil && g.Sched.multiG == 0 {
		if ch.qcount > 0 && ch.sendq.first == nil {
			es := ch.elemsize
			if es == 8 {
				slot := unsafe.Add(ch.buf, uintptr(ch.recvx)*8)
				*(*uint64)(dstPtr) = *(*uint64)(slot)
				*(*uint64)(slot) = 0
			} else if es > 0 {
				slot := unsafe.Add(ch.buf, uintptr(ch.recvx*es))
				copyElem(dstPtr, slot, es)
				zeroElem(slot, es)
			}
			rx := ch.recvx + 1
			if rx == ch.dataqsiz {
				rx = 0
			}
			ch.recvx = rx
			ch.qcount--
			return 1
		}
	}
	w := (*Waiter)(waiterPtr)
	recvOK, done := ch.RecvStart(g, dstPtr, w)
	if !done {
		return 0
	}
	if recvOK {
		return 1
	}
	return 2
}

//go:linkname coroV2ChanRecvAfterHook __llgo_coro_chan_recv_after
func coroV2ChanRecvAfterHook(waiterPtr unsafe.Pointer) bool {
	w := (*Waiter)(waiterPtr)
	return w.Status.RecvOK()
}

//go:linkname coroV2SelectTryHook __llgo_coro_select_try
func coroV2SelectTryHook(gp, opsPtr unsafe.Pointer, n int, chosenOut *int, recvOKOut *bool) int32 {
	g := (*G)(gp)
	ops := unsafe.Slice((*SelectOp)(opsPtr), n)
	chosen, recvOK, ok, sendClosed := SelectTry(g, ops)
	if sendClosed {
		return 2
	}
	if !ok {
		*chosenOut = -1
		*recvOKOut = false
		return 0
	}
	*chosenOut = chosen
	*recvOKOut = recvOK
	return 1
}

//go:linkname coroV2SelectStartHook __llgo_coro_select_start
func coroV2SelectStartHook(gp, opsPtr unsafe.Pointer, n int, statePtr, waitersPtr unsafe.Pointer, chosenOut *int, recvOKOut *bool) int32 {
	g := (*G)(gp)
	ops := unsafe.Slice((*SelectOp)(opsPtr), n)
	waiters := unsafe.Slice((*Waiter)(waitersPtr), n)
	state := (*SelectState)(statePtr)
	chosen, recvOK, done, sendClosed := SelectStart(g, ops, state, waiters)
	if sendClosed {
		return 2
	}
	if !done {
		return 0
	}
	*chosenOut = chosen
	*recvOKOut = recvOK
	return 1
}

//go:linkname coroV2SelectAfterHook __llgo_coro_select_after
func coroV2SelectAfterHook(statePtr, waitersPtr unsafe.Pointer, n int, chosenOut *int, recvOKOut *bool) int32 {
	waiters := unsafe.Slice((*Waiter)(waitersPtr), n)
	SelectCleanup(waiters)
	state := (*SelectState)(statePtr)
	*chosenOut = state.Chosen
	*recvOKOut = state.Status.RecvOK()
	if state.Status.PanicOnWake() {
		return 1
	}
	return 0
}

//go:linkname coroV2SemaAcquireStartHook __llgo_coro_sema_acquire_start
func coroV2SemaAcquireStartHook(gp, semPtr, waiterPtr unsafe.Pointer, lifo bool) bool {
	return (*Sema)(semPtr).AcquireStart((*G)(gp), (*SemaWaiter)(waiterPtr), lifo)
}
