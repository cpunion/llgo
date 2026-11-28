//go:build !nogc && !wasm && !llgo_coro_v2

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llgo/runtime/internal/ffi"
	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

func newFinalizerFFISignature(ft *abi.FuncType, explicitEnv bool, argType *ffi.Type) (*ffi.Signature, []*ffi.Type, uintptr) {
	paramTypes := make([]*ffi.Type, 0, 2)
	if explicitEnv {
		paramTypes = append(paramTypes, ffi.TypePointer)
	}
	paramTypes = append(paramTypes, argType)
	sig, err := ffi.NewSignature(finalizerFFIReturnType(ft.Out), paramTypes...)
	if err != nil {
		panic(err)
	}
	if sig.RType == ffi.TypeVoid {
		return sig, paramTypes, 0
	}
	retSize := sig.RType.Size
	if argSize := unsafe.Sizeof(uintptr(0)); retSize < argSize {
		retSize = argSize
	}
	return sig, paramTypes, retSize
}

func callFinalizer(entry *finalizerEntry, hasInterfaceArg bool) {
	face := (*eface)(unsafe.Pointer(&entry.fn))
	c := (*finalizerClosure)(face.data)
	var ret unsafe.Pointer
	if entry.retSize != 0 {
		ret = llruntime.AllocU(entry.retSize)
	}
	arg := entry.arg
	if !hasInterfaceArg {
		ptr := entry.arg
		arg = unsafe.Pointer(&ptr)
	}
	if entry.explicitEnv {
		ffi.CallWithEnv(entry.sig, c.fn, c.env, ret, unsafe.Pointer(&c.env), arg)
	} else {
		ffi.CallWithEnv(entry.sig, c.fn, c.env, ret, arg)
	}
	KeepAlive(entry.fn)
	KeepAlive(entry.sig)
	KeepAlive(entry.argTypes)
}

func runCoroV2Cleanups() {}
