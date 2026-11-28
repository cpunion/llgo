//go:build !llgo_coro_v2

package reflect

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llgo/runtime/internal/ffi"
	"github.com/xgo-dev/llgo/runtime/internal/runtime"
)

func reflectChanSend(ch *runtime.Chan, v unsafe.Pointer, eltSize int) bool {
	return runtime.ChanSend(ch, v, eltSize)
}

func reflectChanRecv(ch *runtime.Chan, dst unsafe.Pointer, eltSize int) bool {
	return runtime.ChanRecv(ch, dst, eltSize)
}

func reflectSelect(ops []runtime.ChanOp) (int, bool) {
	return runtime.Select(ops...)
}

func reflectBeforeDirectCall() {}

func reflectInvokeFFI(origRetType *ffi.Type, ffiArgs []*ffi.Type, fn, env unsafe.Pointer, args []unsafe.Pointer) (unsafe.Pointer, error) {
	sig, err := ffi.NewSignature(origRetType, ffiArgs...)
	if err != nil {
		return nil, err
	}
	var ret unsafe.Pointer
	if sig.RType != ffi.TypeVoid {
		ret = runtime.AllocZ(sig.RType.Size)
	}
	ffi.CallWithEnv(sig, fn, env, ret, args...)
	return ret, nil
}

func makeFuncBind(closure *ffi.Closure, ins, tout []*abi.Type, userdata *funcData) (*ffi.Signature, error) {
	sig, err := toFFISig(ins, tout)
	if err != nil {
		return nil, err
	}
	if err = closure.Bind(sig, makeFuncCallback(len(tout)), unsafe.Pointer(userdata)); err != nil {
		return nil, err
	}
	return sig, nil
}
