//go:build llgo_coro_v2

package reflect

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/ffi"
	"github.com/xgo-dev/llgo/runtime/internal/runtime"
)

//go:linkname reflectChanSend reflect.coroV2ChanSend
func reflectChanSend(ch *runtime.Chan, v unsafe.Pointer, eltSize int) bool

//go:linkname reflectChanRecv reflect.coroV2ChanRecv
func reflectChanRecv(ch *runtime.Chan, dst unsafe.Pointer, eltSize int) bool

//go:linkname reflectSelect reflect.coroV2Select
func reflectSelect(ops []runtime.ChanOp) (int, bool)

//go:linkname reflectCoroV2CallAfter reflect.coroV2CallAfter
func reflectCoroV2CallAfter(hdl unsafe.Pointer)

func reflectBeforeDirectCall() {
	runtime.CoroV2ClearPendingRecover()
}

func reflectInvokeFFI(origRetType *ffi.Type, ffiArgs []*ffi.Type, fn, env unsafe.Pointer, args []unsafe.Pointer) (unsafe.Pointer, error) {
	var ret unsafe.Pointer
	if origRetType != ffi.TypeVoid {
		// Prepare a CIF with origRetType so libffi populates Size and Alignment
		// for composite struct types (string, slice, interface, multi-return).
		if _, err := ffi.NewSignature(origRetType); err != nil {
			return nil, err
		}
		if origRetType.Size > 0 {
			ret = runtime.AllocZ(origRetType.Size)
		}
	}
	g := runtime.CoroV2CurrentGPtr()

	insertAt := 0
	if env != nil && ffi.ClosureEnvExplicit {
		insertAt = 1
	}
	callFFIArgs := make([]*ffi.Type, 0, len(ffiArgs)+2)
	callFFIArgs = append(callFFIArgs, ffiArgs[:insertAt]...)
	callFFIArgs = append(callFFIArgs, ffi.TypePointer, ffi.TypePointer)
	callFFIArgs = append(callFFIArgs, ffiArgs[insertAt:]...)

	callArgs := make([]unsafe.Pointer, 0, len(args)+2)
	callArgs = append(callArgs, args[:insertAt]...)
	callArgs = append(callArgs, unsafe.Pointer(&g), unsafe.Pointer(&ret))
	callArgs = append(callArgs, args[insertAt:]...)

	sig, err := ffi.NewSignature(ffi.TypePointer, callFFIArgs...)
	if err != nil {
		return nil, err
	}
	var hdl unsafe.Pointer
	ffi.CallWithEnv(sig, fn, env, unsafe.Pointer(&hdl), callArgs...)
	reflectCoroV2CallAfter(hdl)
	return ret, nil
}

//llgo:type C
type coroV2MakeFuncEntry func(g, res, userdata, resOut, rawArgsBox unsafe.Pointer) unsafe.Pointer

var makeFuncInvokeEntry coroV2MakeFuncEntry

//llgo:nosuspend
func copyMakeFuncRawArgs(fd *funcData, args *unsafe.Pointer) *[]unsafe.Pointer {
	raw := make([]unsafe.Pointer, fd.nin)
	for i := 0; i < fd.nin; i++ {
		src := ffi.Index(args, uintptr(2+i))
		inTyp := fd.ftyp.In[i]
		sz := inTyp.Size_
		if inTyp.Kind() == abi.Func {
			sz = unsafe.Sizeof(closure{})
		}
		if sz == 0 {
			continue
		}
		// Copy every argument slot out of libffi's stack frame before entering
		// the Async coroutine so preemption or suspension cannot observe freed
		// stack storage.
		buf := runtime.AllocZ(sz)
		c.Memmove(buf, src, sz)
		raw[i] = buf
	}
	return &raw
}

func makeFuncInvokeAsync(userdata, resPtr, rawArgsBox unsafe.Pointer) {
	fd := (*funcData)(userdata)
	raw := *(*[]unsafe.Pointer)(rawArgsBox)
	ins := make([]Value, fd.nin)
	for i := 0; i < fd.nin; i++ {
		ins[i] = ffiToValue(raw[i], fd.ftyp.In[i])
	}
	outs := fd.call(ins)
	if len(fd.tout) == 0 {
		return
	}
	outs = validateMakeFuncResults(outs, fd.ftyp, fd.tout)
	if resPtr == nil {
		return
	}
	if len(fd.tout) == 1 {
		storeMakeFuncResult(resPtr, outs[0], fd.tout[0])
		return
	}
	var offset uintptr
	alignment := fd.retAlign
	for i, out := range outs {
		typ := fd.tout[i]
		storeMakeFuncResult(add(resPtr, offset, ""), out, typ)
		offset += (typ.Size_ + alignment - 1) &^ (alignment - 1)
	}
}

//llgo:nosuspend
func bindCoroV2(cif *ffi.Signature, ret unsafe.Pointer, args *unsafe.Pointer, userdata unsafe.Pointer) {
	gPtr := *(*unsafe.Pointer)(ffi.Index(args, 0))
	resPtr := *(*unsafe.Pointer)(ffi.Index(args, 1))
	rawBox := copyMakeFuncRawArgs((*funcData)(userdata), args)
	hdl := makeFuncInvokeEntry(gPtr, nil, userdata, resPtr, unsafe.Pointer(rawBox))
	*(*unsafe.Pointer)(ret) = hdl
}

func makeFuncBind(cl *ffi.Closure, ins, tout []*abi.Type, userdata *funcData) (*ffi.Signature, error) {
	origRet := toFFIRetType(tout)
	if origRet != ffi.TypeVoid {
		if _, err := ffi.NewSignature(origRet); err != nil {
			return nil, err
		}
		userdata.retAlign = uintptr(origRet.Alignment)
	}
	if makeFuncInvokeEntry == nil {
		var fn func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) = makeFuncInvokeAsync
		code := (*closure)(unsafe.Pointer(&fn)).fn
		makeFuncInvokeEntry = *(*coroV2MakeFuncEntry)(unsafe.Pointer(&code))
	}
	ffiArgs := make([]*ffi.Type, 0, len(ins)+2)
	ffiArgs = append(ffiArgs, ffi.TypePointer, ffi.TypePointer)
	for _, in := range ins {
		ffiArgs = append(ffiArgs, toFFIType(in))
	}
	sig, err := ffi.NewSignature(ffi.TypePointer, ffiArgs...)
	if err != nil {
		return nil, err
	}
	if err = cl.Bind(sig, bindCoroV2, unsafe.Pointer(userdata)); err != nil {
		return nil, err
	}
	return sig, nil
}
