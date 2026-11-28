//go:build !nogc && !wasm && llgo_coro_v2

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llgo/runtime/internal/ffi"
	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

func newFinalizerFFISignature(ft *abi.FuncType, explicitEnv bool, argType *ffi.Type) (*ffi.Signature, []*ffi.Type, uintptr) {
	origRet := finalizerFFIReturnType(ft.Out)
	var retSize uintptr
	if origRet != ffi.TypeVoid {
		if _, err := ffi.NewSignature(origRet); err != nil {
			panic(err)
		}
		retSize = origRet.Size
		if argSize := unsafe.Sizeof(uintptr(0)); retSize < argSize {
			retSize = argSize
		}
	}
	paramTypes := make([]*ffi.Type, 0, 4)
	if explicitEnv {
		paramTypes = append(paramTypes, ffi.TypePointer)
	}
	paramTypes = append(paramTypes, ffi.TypePointer, ffi.TypePointer, argType)
	sig, err := ffi.NewSignature(ffi.TypePointer, paramTypes...)
	if err != nil {
		panic(err)
	}
	return sig, paramTypes, retSize
}

func callFinalizer(entry *finalizerEntry, hasInterfaceArg bool) {
	face := (*eface)(unsafe.Pointer(&entry.fn))
	c := (*finalizerClosure)(face.data)
	var ret unsafe.Pointer
	if entry.retSize != 0 {
		ret = llruntime.AllocZ(entry.retSize)
	}
	arg := entry.arg
	if !hasInterfaceArg {
		ptr := entry.arg
		arg = unsafe.Pointer(&ptr)
	}
	g := llruntime.CoroV2CurrentGPtr()
	var hdl unsafe.Pointer
	if entry.explicitEnv {
		ffi.CallWithEnv(entry.sig, c.fn, c.env, unsafe.Pointer(&hdl), unsafe.Pointer(&c.env), unsafe.Pointer(&g), unsafe.Pointer(&ret), arg)
	} else {
		ffi.CallWithEnv(entry.sig, c.fn, c.env, unsafe.Pointer(&hdl), unsafe.Pointer(&g), unsafe.Pointer(&ret), arg)
	}
	reflect_coroV2CallAfter(hdl)
	KeepAlive(entry.fn)
	KeepAlive(entry.sig)
	KeepAlive(entry.argTypes)
}

func runCoroV2Cleanups() {
	for {
		fn, ok := llruntime.CoroV2PopCleanup()
		if !ok {
			return
		}
		fn()
	}
}

func init() {
	var fn func() = runCoroV2Cleanups
	code := (*finalizerClosure)(unsafe.Pointer(&fn)).fn
	llruntime.CoroV2RegisterCleanupDrainer(code)
}
