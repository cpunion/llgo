//go:build llgo && llgo_coro_v2

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/corov2"
	"github.com/xgo-dev/llgo/runtime/internal/runtime/math"
)

type Chan = corov2.Chan

const (
	chanHeaderSize      = (unsafe.Sizeof(Chan{}) + 7) &^ 7
	maxInlineChanBufMem = 384 - chanHeaderSize
)

func NewChan(eltSize, cap int) *Chan {
	if cap < 0 {
		panic(errorString("makechan: size out of range"))
	}
	mem, overflow := math.MulUintptr(uintptr(eltSize), uintptr(cap))
	if overflow || mem > maxAlloc {
		panic(errorString("makechan: size out of range"))
	}
	if mem == 0 {
		c := (*Chan)(AllocU(unsafe.Sizeof(Chan{})))
		corov2.InitChan(c, eltSize, cap, nil)
		return c
	}
	if mem <= maxInlineChanBufMem {
		raw := AllocU(chanHeaderSize + mem)
		c := (*Chan)(raw)
		corov2.InitChan(c, eltSize, cap, unsafe.Add(raw, chanHeaderSize))
		return c
	}
	c := (*Chan)(AllocU(unsafe.Sizeof(Chan{})))
	corov2.InitChan(c, eltSize, cap, AllocU(mem))
	return c
}

func ChanLen(p *Chan) int {
	return p.Len()
}

func ChanCap(p *Chan) int {
	return p.Cap()
}

func ChanClose(p *Chan) {
	if ok, msg := p.Close(coroV2CurrentG()); !ok {
		panic(errorString(msg))
	}
}

// Keep fallback signatures visible for type-checking compatibility; compiler
// lowers Send/Recv/Select directly to coroutine hooks under llgo_coro_v2.
type ChanOp struct {
	C    *Chan
	Val  unsafe.Pointer
	Size int32
	Send bool
}

func ChanTrySend(p *Chan, v unsafe.Pointer, eltSize int) bool {
	ok, closed := p.TrySend(v, coroV2CurrentG())
	if closed {
		panic(errorString("send on closed channel"))
	}
	return ok
}

func ChanTryRecv(p *Chan, v unsafe.Pointer, eltSize int) (recvOK, tryOK bool) {
	return p.TryRecv(v, coroV2CurrentG())
}

func ChanSend(p *Chan, v unsafe.Pointer, eltSize int) bool {
	panic(errorString("corov2: direct ChanSend called outside Async context"))
}

func ChanRecv(p *Chan, v unsafe.Pointer, eltSize int) bool {
	panic(errorString("corov2: direct ChanRecv called outside Async context"))
}

func TrySelect(ops ...ChanOp) (isel int, recvOK, tryOK bool) {
	n := len(ops)
	if n == 0 {
		return -1, false, false
	}
	var buf [8]corov2.SelectOp
	sops := buf[:0]
	if n > len(buf) {
		sops = make([]corov2.SelectOp, 0, n)
	}
	for i := 0; i < n; i++ {
		sops = append(sops, corov2.SelectOp{
			C:    ops[i].C,
			Val:  ops[i].Val,
			Send: ops[i].Send,
		})
	}
	chosen, rOK, ok, closed := corov2.SelectTry(coroV2CurrentG(), sops)
	if closed {
		panic(errorString("send on closed channel"))
	}
	return chosen, rOK, ok
}

func Select(ops ...ChanOp) (isel int, recvOK bool) {
	panic(errorString("corov2: direct Select called outside Async context"))
}

// CoroV2ChanSendStart / CoroV2ChanRecvStart / CoroV2SelectStart / CoroV2SelectCleanup
// back blocking reflect.Value.Send / Recv / Select via runtime/internal/lib/runtime.
func CoroV2ChanSendStart(c *Chan, v unsafe.Pointer, w *corov2.Waiter) (done, closed bool) {
	return c.SendStart(coroV2CurrentG(), v, w)
}

func CoroV2ChanRecvStart(c *Chan, dst unsafe.Pointer, w *corov2.Waiter) (recvOK, done bool) {
	return c.RecvStart(coroV2CurrentG(), dst, w)
}

func CoroV2SelectStart(ops []corov2.SelectOp, state *corov2.SelectState, waiters []corov2.Waiter) (chosen int, recvOK, done, sendClosed bool) {
	return corov2.SelectStart(coroV2CurrentG(), ops, state, waiters)
}

func CoroV2SelectCleanup(waiters []corov2.Waiter) {
	corov2.SelectCleanup(waiters)
}
