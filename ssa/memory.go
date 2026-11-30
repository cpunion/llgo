/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package ssa

import (
	"go/token"
	"go/types"

	llabi "github.com/xgo-dev/llgo/internal/abi"
	"github.com/xgo-dev/llvm"
)

// -----------------------------------------------------------------------------

func (b Builder) aggregateAllocU(t Type, flds ...llvm.Value) llvm.Value {
	prog := b.Prog
	size := prog.SizeOf(t)
	ptr := b.allocUninited(prog.IntVal(size, prog.Uintptr())).impl
	aggregateInit(b.impl, ptr, t.ll, flds...)
	return ptr
}

func (b Builder) aggregateAlloca(t Type, flds ...llvm.Value) llvm.Value {
	prog := b.Prog
	size := prog.SizeOf(t)
	ptr := b.Alloca(prog.IntVal(size, prog.Uintptr())).impl
	aggregateInit(b.impl, ptr, t.ll, flds...)
	return ptr
}

func (b Builder) aggregateMalloc(t Type, flds ...llvm.Value) llvm.Value {
	prog := b.Prog
	size := prog.SizeOf(t)
	ptr := b.malloc(prog.IntVal(size, prog.Uintptr())).impl
	aggregateInit(b.impl, ptr, t.ll, flds...)
	return ptr
}

// Aggregate constructs an aggregate value from Expr fields.
func (b Builder) Aggregate(t Type, flds ...Expr) Expr {
	vals := make([]llvm.Value, len(flds))
	for i, fld := range flds {
		vals[i] = fld.impl
	}
	return b.aggregateValue(t, vals...)
}

// aggregateValue yields the value of the aggregate X with the fields
func (b Builder) aggregateValue(t Type, flds ...llvm.Value) Expr {
	agg := llvm.Undef(t.ll)
	for i, fld := range flds {
		agg = b.impl.CreateInsertValue(agg, b.wrapStructField(t, i, fld), i, "")
	}
	return Expr{agg, t}
}

func aggregateInit(b llvm.Builder, ptr llvm.Value, tll llvm.Type, flds ...llvm.Value) {
	for i, fld := range flds {
		b.CreateStore(fld, llvm.CreateStructGEP(b, tll, ptr, i))
	}
}

func (b Builder) wrapStructField(t Type, index int, value llvm.Value) llvm.Value {
	layout, ok := b.Prog.structLayout(t)
	if !ok || index >= len(layout.wrapped) || !layout.wrapped[index] {
		return value
	}
	elem := t.ll.StructElementTypes()[index]
	wrapped := llvm.Undef(elem)
	return b.impl.CreateInsertValue(wrapped, value, 0, "")
}

func (b Builder) unwrapStructField(t Type, index int, value llvm.Value) llvm.Value {
	layout, ok := b.Prog.structLayout(t)
	if !ok || index >= len(layout.wrapped) || !layout.wrapped[index] {
		return value
	}
	// LLVM instructions such as cmpxchg have a fixed native aggregate result
	// type even when the attached Go semantic type needs explicit 386 padding.
	// Such an extracted value is already the field scalar and must not be
	// treated as the in-memory wrapper.
	if value.Type() != t.ll.StructElementTypes()[index] {
		return value
	}
	return b.impl.CreateExtractValue(value, 0, "")
}

/*
func (b Builder) dupMalloc(v Expr) Expr {
	prog := b.Prog
	n := prog.SizeOf(v.Type)
	tptr := prog.Pointer(v.Type)
	ptr := b.malloc(prog.Val(uintptr(n))).impl
	b.Store(Expr{ptr, tptr}, v)
	return Expr{ptr, tptr}
}
*/

// -----------------------------------------------------------------------------

// The Alloc instruction reserves space for a variable of the given type,
// zero-initializes it, and yields its address.
//
// If heap is false, Alloc zero-initializes the same local variable in
// the call frame and returns its address; in this case the Alloc must
// be present in Function.Locals. We call this a "local" alloc.
//
// If heap is true, Alloc allocates a new zero-initialized variable
// each time the instruction is executed. We call this a "new" alloc.
//
// When Alloc is applied to a channel, map or slice type, it returns
// the address of an uninitialized (nil) reference of that kind; store
// the result of MakeSlice, MakeMap or MakeChan in that location to
// instantiate these types.
//
// Example printed form:
//
//	t0 = local int
//	t1 = new int
// isCoroV2PointerFree conservatively reports whether Go type t contains zero
// Go/unsafe pointers so BDWGC can allocate it from its unscanned ATOMIC heap.
func isCoroV2PointerFree(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch u.Kind() {
		case types.Bool,
			types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
			types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr,
			types.Float32, types.Float64,
			types.Complex64, types.Complex128:
			return true
		default:
			return false
		}
	case *types.Array:
		return u.Len() == 0 || isCoroV2PointerFree(u.Elem())
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if !isCoroV2PointerFree(u.Field(i).Type()) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (b Builder) Alloc(elem Type, heap bool) (ret Expr) {
	dbgInstrf("Alloc %v, %v\n", elem.RawType(), heap)
	prog := b.Prog
	pkg := b.Pkg
	size := SizeOf(prog, elem)
	if !heap && prog.SizeOf(elem) > llabi.MaxStackVarSize {
		heap = true
	}
	if heap {
		if prog.SizeOf(elem) == 0 {
			return pkg.moduleZeroSizedAlloc(elem)
		}
		allocFn := "AllocZ"
		if prog.CoroV2Enabled() && isCoroV2PointerFree(elem.RawType()) {
			allocFn = "AllocAtomicZ"
		}
		ret = b.InlineCall(pkg.rtFunc(allocFn), size)
	} else {
		// Stack-local zero-sized variables keep a distinct alloca. Only heap
		// allocations and package globals use the shared module sentinel.
		var allocaVal llvm.Value
		if b.Func != nil && b.Func.coroV2 != nil {
			allocaVal = b.Func.coroV2.EntryAlloca(elem.ll, "")
		} else {
			allocaVal = llvm.CreateAlloca(b.impl, elem.ll)
		}
		ret = Expr{allocaVal, prog.VoidPtr()}
		ret.impl = b.zeroinit(ret, size).impl
	}
	ret.Type = prog.Pointer(elem)
	return
}

// AllocEntry allocates a stack-local variable in the function's entry block
// and zero-initializes it at the current insertion point. Placing the alloca
// in the entry block prevents stack growth when the allocation occurs inside a
// loop whose slot lifetime ends before the next iteration.
func (b Builder) AllocEntry(elem Type) (ret Expr) {
	dbgInstrf("AllocEntry %v\n", elem.RawType())
	prog := b.Prog
	size := SizeOf(prog, elem)
	var allocaVal llvm.Value
	if b.Func != nil && b.Func.coroV2 != nil {
		allocaVal = b.Func.coroV2.EntryAlloca(elem.ll, "")
	} else if b.Func != nil && !b.Func.impl.EntryBasicBlock().IsNil() {
		savedBlk := b.impl.GetInsertBlock()
		entryBlk := b.Func.impl.EntryBasicBlock()
		first := entryBlk.FirstInstruction()
		if !first.IsNil() {
			b.impl.SetInsertPointBefore(first)
		} else {
			b.impl.SetInsertPointAtEnd(entryBlk)
		}
		allocaVal = b.impl.CreateAlloca(elem.ll, "")
		if !savedBlk.IsNil() {
			b.impl.SetInsertPointAtEnd(savedBlk)
		}
	} else {
		allocaVal = llvm.CreateAlloca(b.impl, elem.ll)
	}
	ret = Expr{allocaVal, prog.VoidPtr()}
	ret.impl = b.zeroinit(ret, size).impl
	ret.Type = prog.Pointer(elem)
	return
}

// AllocU allocates uninitialized space for n*sizeof(elem) bytes.
func (b Builder) AllocU(elem Type, n ...int64) (ret Expr) {
	prog := b.Prog
	size := SizeOf(prog, elem, n...)
	if prog.CoroV2Enabled() && isCoroV2PointerFree(elem.RawType()) {
		return Expr{b.InlineCall(b.Pkg.rtFunc("AllocAtomicU"), size).impl, prog.Pointer(elem)}
	}
	return Expr{b.allocUninited(size).impl, prog.Pointer(elem)}
}

func (b Builder) allocUninited(size Expr) (ret Expr) {
	return b.InlineCall(b.Pkg.rtFunc("AllocU"), size)
}

// AllocZ allocates zero initialized space for n bytes.
func (b Builder) AllocZ(n Expr) (ret Expr) {
	return b.InlineCall(b.Pkg.rtFunc("AllocZ"), n)
}

// Alloca allocates uninitialized space for n bytes.
func (b Builder) Alloca(n Expr) (ret Expr) {
	dbgInstrf("Alloca %v\n", n.impl)
	prog := b.Prog
	telem := prog.tyInt8()
	if b.Func != nil && b.Func.coroV2 != nil {
		if !n.impl.IsAConstantInt().IsNil() {
			cnt := int(n.impl.ZExtValue())
			ret.impl = b.Func.coroV2.EntryAlloca(llvm.ArrayType(telem, cnt), "")
		} else {
			ret.impl = b.allocUninited(b.Convert(prog.Uintptr(), n)).impl
		}
	} else {
		ret.impl = llvm.CreateArrayAlloca(b.impl, telem, n.impl)
	}
	ret.Type = prog.VoidPtr()
	return
}

func (b Builder) AllocaT(t Type) (ret Expr) {
	dbgInstrf("AllocaT %v\n", t.RawType())
	prog := b.Prog
	if b.Func != nil && b.Func.coroV2 != nil {
		ret.impl = b.Func.coroV2.EntryAlloca(t.ll, "")
	} else {
		ret.impl = llvm.CreateAlloca(b.impl, t.ll)
	}
	ret.Type = prog.Pointer(t)
	return
}

// EntryAllocaT allocates a stack slot in the function's entry block so
// loop-executed temporary slots (e.g. map lookup/assign keys) never grow the
// stack per iteration and stay compatible with LLVM CoroSplit.
func (b Builder) EntryAllocaT(t Type) (ret Expr) {
	prog := b.Prog
	if b.Func != nil && b.Func.coroV2 != nil {
		ret.impl = b.Func.coroV2.EntryAlloca(t.ll, "")
	} else if b.Func != nil && !b.Func.impl.IsNil() {
		entry := b.Func.impl.FirstBasicBlock()
		eb := prog.ctx.NewBuilder()
		defer eb.Dispose()
		if first := entry.FirstInstruction(); !first.IsNil() {
			eb.SetInsertPointBefore(first)
		} else {
			eb.SetInsertPointAtEnd(entry)
		}
		ret.impl = eb.CreateAlloca(t.ll, "")
	} else {
		ret.impl = llvm.CreateAlloca(b.impl, t.ll)
	}
	ret.Type = prog.Pointer(t)
	return
}

/* TODO(xsw):
// AllocaU allocates uninitialized space for n*sizeof(elem) bytes.
func (b Builder) AllocaU(elem Type, n ...int64) (ret Expr) {
	prog := b.Prog
	size := SizeOf(prog, elem, n...)
	return Expr{b.Alloca(size).impl, prog.Pointer(elem)}
}
*/

// AllocaCStr allocates space for copy it from a Go string.
func (b Builder) AllocaCStr(gostr Expr) (ret Expr) {
	dbgInstrf("AllocaCStr %v\n", gostr.impl)
	n := b.StringLen(gostr)
	n1 := b.BinOp(token.ADD, n, b.Prog.Val(1))
	cstr := b.Alloca(n1)
	return b.InlineCall(b.Pkg.rtFunc("CStrCopy"), cstr, gostr)
}

// AllocCStr allocates space on the heap for copy it from a Go string.
func (b Builder) AllocCStr(gostr Expr) (ret Expr) {
	dbgInstrf("AllocCStr %v\n", gostr.impl)
	n := b.StringLen(gostr)
	n1 := b.BinOp(token.ADD, n, b.Prog.Val(1))
	var cstr Expr
	if b.Prog.CoroV2Enabled() {
		cstr = b.InlineCall(b.Pkg.rtFunc("AllocAtomicU"), n1)
	} else {
		cstr = b.allocUninited(n1)
	}
	return b.InlineCall(b.Pkg.rtFunc("CStrCopy"), cstr, gostr)
}

// func allocaCStrs(strs []string, endWithNil bool) **int8
func (b Builder) AllocaCStrs(strs Expr, endWithNil bool) (cstrs Expr) {
	dbgInstrf("AllocaCStrs %v, %v\n", strs.impl, endWithNil)
	prog := b.Prog
	n := b.SliceLen(strs)
	n1 := n
	if endWithNil {
		n1 = b.BinOp(token.ADD, n, prog.Val(1))
	}
	tcstr := prog.CStr()
	cstrs = b.ArrayAlloca(tcstr, n1)
	b.Times(n, func(i Expr) {
		pstr := b.IndexAddr(strs, i)
		s := b.Load(pstr)
		b.Store(b.Advance(cstrs, i), b.AllocaCStr(s))
	})
	if endWithNil {
		b.Store(b.Advance(cstrs, n), prog.Nil(tcstr))
	}
	return
}

// -----------------------------------------------------------------------------

func (p Program) tyMalloc() *types.Signature {
	if p.mallocTy == nil {
		paramSize := types.NewParam(token.NoPos, nil, "", p.Uintptr().raw.Type)
		paramPtr := types.NewParam(token.NoPos, nil, "", p.VoidPtr().raw.Type)
		params := types.NewTuple(paramSize)
		results := types.NewTuple(paramPtr)
		p.mallocTy = types.NewSignatureType(nil, nil, nil, params, results, false)
	}
	return p.mallocTy
}

func (p Program) tyFree() *types.Signature {
	if p.freeTy == nil {
		paramPtr := types.NewParam(token.NoPos, nil, "", p.VoidPtr().raw.Type)
		params := types.NewTuple(paramPtr)
		p.freeTy = types.NewSignatureType(nil, nil, nil, params, nil, false)
	}
	return p.freeTy
}

func (p Program) tyMemsetInline() *types.Signature {
	if p.memsetInlineTy == nil {
		paramPtr := types.NewParam(token.NoPos, nil, "", p.VoidPtr().raw.Type)
		paramInt := types.NewParam(token.NoPos, nil, "", p.Byte().raw.Type)
		paramSize := types.NewParam(token.NoPos, nil, "", p.Uintptr().raw.Type)
		paramBool := types.NewParam(token.NoPos, nil, "", p.Bool().raw.Type)
		params := types.NewTuple(paramPtr, paramInt, paramSize, paramBool)
		p.memsetInlineTy = types.NewSignatureType(nil, nil, nil, params, nil, false)
	}
	return p.memsetInlineTy
}

func (b Builder) malloc(size Expr) Expr {
	fn := b.Pkg.cFunc("malloc", b.Prog.tyMalloc())
	return b.Call(fn, size)
}

func (b Builder) free(ptr Expr) Expr {
	fn := b.Pkg.cFunc("free", b.Prog.tyFree())
	return b.Call(fn, ptr)
}

// declare void @llvm.memset.inline.p0.p0i8.i32(ptr <dest>, i8 <val>, i32 <len>, i1 <isvolatile>)
// declare void @llvm.memset.inline.p0.p0.i64(ptr <dest>, i8 <val>, i64 <len>, i1 <isvolatile>)
func (b Builder) memset(ptr, val, len, isvolatile Expr) Expr {
	b.impl.CreateIntrinsic(b.Prog.Void().ll, llvm.LookupIntrinsicID("llvm.memset"), []llvm.Value{
		ptr.impl, val.impl, len.impl, isvolatile.impl,
	}, "")
	return ptr
}

func (b Builder) zeroinit(ptr, size Expr) Expr {
	return b.memset(ptr, b.Prog.IntVal(0, b.Prog.Byte()), size, b.Prog.Val(false))
}

// -----------------------------------------------------------------------------

// ArrayAlloca reserves space for an array of n elements of type telem.
func (b Builder) ArrayAlloca(telem Type, n Expr) (ret Expr) {
	dbgInstrf("ArrayAlloca %v, %v\n", telem.raw.Type, n.impl)
	if b.Func != nil && b.Func.coroV2 != nil {
		if !n.impl.IsAConstantInt().IsNil() {
			cnt := int(n.impl.ZExtValue())
			ret.impl = b.Func.coroV2.EntryAlloca(llvm.ArrayType(telem.ll, cnt), "")
		} else {
			elemSz := b.Prog.IntVal(b.Prog.SizeOf(telem), b.Prog.Uintptr())
			total := b.impl.CreateMul(b.Convert(b.Prog.Uintptr(), n).impl, elemSz.impl, "")
			ret.impl = b.allocUninited(Expr{total, b.Prog.Uintptr()}).impl
		}
	} else {
		ret.impl = llvm.CreateArrayAlloca(b.impl, telem.ll, n.impl)
	}
	ret.Type = b.Prog.Pointer(telem)
	return
}

/* TODO(xsw):
// ArrayAlloc allocates zero initialized space for an array of n elements of type telem.
func (b Builder) ArrayAlloc(telem Type, n Expr) (ret Expr) {
	prog := b.Prog
	elemSize := SizeOf(prog, telem)
	size := b.BinOp(token.MUL, n, elemSize)
	ret.impl = b.AllocZ(size).impl
	ret.Type = prog.Pointer(telem)
	return
}
*/

// -----------------------------------------------------------------------------

// AtomicOp is an atomic operation.
type AtomicOp = llvm.AtomicRMWBinOp

const (
	OpXchg = llvm.AtomicRMWBinOpXchg
	OpAdd  = llvm.AtomicRMWBinOpAdd
	OpSub  = llvm.AtomicRMWBinOpSub
	OpAnd  = llvm.AtomicRMWBinOpAnd
	OpNand = llvm.AtomicRMWBinOpNand
	OpOr   = llvm.AtomicRMWBinOpOr
	OpXor  = llvm.AtomicRMWBinOpXor
	OpMax  = llvm.AtomicRMWBinOpMax
	OpMin  = llvm.AtomicRMWBinOpMin
	OpUMax = llvm.AtomicRMWBinOpUMax
	OpUMin = llvm.AtomicRMWBinOpUMin
)

// Atomic performs an atomic operation on the memory location pointed to by ptr.
func (b Builder) Atomic(op AtomicOp, ptr, val Expr) Expr {
	dbgInstrf("Atomic %v, %v, %v\n", op, ptr.impl, val.impl)
	t := b.Prog.Elem(ptr.Type)
	val = b.ChangeType(t, val)
	ret := b.impl.CreateAtomicRMW(op, ptr.impl, val.impl, llvm.AtomicOrderingSequentiallyConsistent, false)
	return Expr{ret, t}
}

// AtomicCmpXchg performs an atomic compare-and-swap operation on the memory location pointed to by ptr.
func (b Builder) AtomicCmpXchg(ptr, old, new Expr) Expr {
	dbgInstrf("AtomicCmpXchg %v, %v, %v\n", ptr.impl, old.impl, new.impl)
	prog := b.Prog
	t := prog.Elem(ptr.Type)
	old = b.ChangeType(t, old)
	new = b.ChangeType(t, new)
	ret := b.impl.CreateAtomicCmpXchg(
		ptr.impl, old.impl, new.impl,
		llvm.AtomicOrderingSequentiallyConsistent, llvm.AtomicOrderingSequentiallyConsistent, false)
	return Expr{ret, prog.Struct(t, prog.Bool())}
}

func (b Builder) AssertNilDeref(ptr Expr) {
	b.AssertNilDerefWithHook(ptr, nil)
}

// AssertNilDerefWithHook is like AssertNilDeref, invoking onNil inside the cold
// nil-dereference block immediately before calling runtime.AssertNilDeref (used
// to anchor PC-line metadata inside the cold block immune to block reordering).
func (b Builder) AssertNilDerefWithHook(ptr Expr, onNil func()) {
	if ptr.impl.C == nil {
		return
	}
	if ptr.impl.IsConstant() && !ptr.impl.IsNull() {
		return
	}
	origBlk := b.blk
	nilPtr := llvm.ConstNull(ptr.impl.Type())
	isNil := Expr{llvm.CreateICmp(b.impl, llvm.IntEQ, ptr.impl, nilPtr), b.Prog.Bool()}
	// Keep the successful path free of an opaque runtime call. In particular,
	// field-address checks may fold to false only after LLVM optimization;
	// calling AssertNilDeref(false) still forces spills across that call.
	blks := b.Func.MakeBlocks(2)
	b.If(isNil, blks[0], blks[1])
	b.SetBlockEx(blks[0], AtEnd, false)
	if onNil != nil {
		onNil()
	}
	b.Call(b.Pkg.rtFunc("AssertNilDeref"), b.Prog.BoolVal(true))
	// Like the bounds-check failure path, this cannot return normally. Keep
	// a post-call instruction for panic return-address line information.
	b.Jump(blks[0])
	b.SetBlockEx(blks[1], AtEnd, false)
	b.blk = origBlk
	if origBlk != nil {
		origBlk.last = blks[1].last
	}
}

func (b Builder) NilDerefCheck(ptr Expr) Expr {
	checked := b.Call(b.Pkg.rtFunc("AssertNilDerefPtr"), b.Convert(b.Prog.VoidPtr(), ptr))
	return b.Convert(ptr.Type, checked)
}

func (b Builder) assertStaticNilDeref(ptr Expr) {
	if ptr.impl.IsNull() {
		b.AssertNilDeref(ptr)
	}
}

func (b Builder) WrapNilCheck(ptr, recvType, methodName Expr) Expr {
	isNil := b.BinOp(token.EQL, ptr, b.Prog.Nil(ptr.Type))
	b.Call(b.Pkg.rtFunc("PanicWrapNilPointer"), isNil, recvType, methodName)
	return ptr
}

// Load returns the value at the pointer ptr.
func (b Builder) Load(ptr Expr) Expr {
	dbgInstrf("Load %v\n", ptr.impl)
	if ptr.kind == vkPyVarRef {
		return b.pyLoad(ptr)
	}
	b.assertStaticNilDeref(ptr)
	telem := b.Prog.Elem(ptr.Type)
	if b.Prog.SizeOf(telem) == 0 {
		b.AssertNilDeref(ptr)
		return b.Prog.Zero(telem)
	}
	return Expr{llvm.CreateLoad(b.impl, telem.ll, ptr.impl), telem}
}

// Store stores val at the pointer ptr.
func (b Builder) Store(ptr, val Expr) Expr {
	raw := ptr.raw.Type
	dbgInstrf("Store %v, %v, %v\n", raw, ptr.impl, val.impl)
	val = checkExpr(val, raw.(*types.Pointer).Elem(), b)
	b.assertStaticNilDeref(ptr)
	return Expr{b.impl.CreateStore(val.impl, ptr.impl), b.Prog.Void()}
}

// Advance returns the pointer ptr advanced by offset.
func (b Builder) Advance(ptr Expr, offset Expr) Expr {
	dbgInstrf("Advance %v, %v\n", ptr.impl, offset.impl)
	var elem llvm.Type
	var prog = b.Prog
	switch t := ptr.raw.Type.(type) {
	case *types.Basic: // void
		elem = prog.tyInt8()
	default:
		elem = prog.rawType(t.(*types.Pointer).Elem()).ll
	}
	ret := llvm.CreateGEP(b.impl, elem, ptr.impl, []llvm.Value{offset.impl})
	return Expr{ret, ptr.Type}
}

// -----------------------------------------------------------------------------
