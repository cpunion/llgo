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
	"fmt"
	"go/token"
	"go/types"

	"github.com/xgo-dev/llgo/ssa/abi"
	"github.com/xgo-dev/llvm"
)

// -----------------------------------------------------------------------------

// The FieldAddr instruction yields the address of Field of *struct X.
//
// The field is identified by its index within the field list of the
// struct type of X.
//
// Dynamically, this instruction panics if X evaluates to a nil
// pointer.
//
// Type() returns a (possibly named) *types.Pointer.
//
// Example printed form:
//
//	t1 = &t0.name [#1]
func (b Builder) FieldAddr(x Expr, idx int) Expr {
	dbgInstrf("FieldAddr %v, %d\n", x.impl, idx)
	prog := b.Prog
	b.assertStaticNilDeref(x)
	tstruc := prog.Elem(x.Type)
	telem := prog.Field(tstruc, idx)
	pt := prog.Pointer(telem)
	return Expr{llvm.CreateStructGEP(b.impl, tstruc.ll, x.impl, idx), pt}
}

// The Field instruction yields the value of Field of struct X.
func (b Builder) Field(x Expr, idx int) Expr {
	dbgInstrf("Field %v, %d\n", x.impl, idx)
	return b.getField(x, idx)
}

func (b Builder) getField(x Expr, idx int) Expr {
	tfld := b.Prog.Field(x.Type, idx)
	fld := llvm.CreateExtractValue(b.impl, x.impl, idx)
	fld = b.unwrapStructField(x.Type, idx, fld)
	return Expr{fld, tfld}
}

// -----------------------------------------------------------------------------

func (b Builder) Complex(r, i Expr) Expr {
	dbgInstrf("Complex %v, %v\n", r.impl, i.impl)
	prog := b.Prog
	var t Type
	switch kind := r.raw.Type.Underlying().(*types.Basic).Kind(); kind {
	case types.Float64:
		t = prog.Complex128()
	case types.Float32:
		t = prog.Complex64()
	}
	return b.aggregateValue(t, r.impl, i.impl)
}

// MakeString creates a new string from a C string pointer and length.
func (b Builder) MakeString(cstr Expr, n ...Expr) (ret Expr) {
	dbgInstrf("MakeString %v\n", cstr.impl)
	pkg := b.Pkg
	prog := b.Prog
	ret.Type = prog.String()
	if len(n) == 0 {
		ret.impl = b.Call(pkg.rtFunc("StringFromCStr"), cstr).impl
	} else {
		// TODO(xsw): remove Convert
		ret.impl = b.Call(pkg.rtFunc("StringFrom"), cstr, b.Convert(prog.Int(), n[0])).impl
	}
	return
}

// StringData returns the data pointer of a string.
func (b Builder) StringData(x Expr) Expr {
	dbgInstrf("StringData %v\n", x.impl)
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 0)
	return Expr{ptr, b.Prog.Pointer(b.Prog.Byte())}
}

// StringLen returns the length of a string.
func (b Builder) StringLen(x Expr) Expr {
	dbgInstrf("StringLen %v\n", x.impl)
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 1)
	return Expr{ptr, b.Prog.Int()}
}

// -----------------------------------------------------------------------------

// SliceData returns the data pointer of a slice.
func (b Builder) SliceData(x Expr) Expr {
	dbgInstrf("SliceData %v\n", x.impl)
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 0)
	ty := x.Type.RawType()
	tySlice := ty.Underlying().(*types.Slice)
	return Expr{ptr, b.Prog.Pointer(b.Prog.rawType(tySlice.Elem()))}
}

// SliceLen returns the length of a slice.
func (b Builder) SliceLen(x Expr) Expr {
	dbgInstrf("SliceLen %v\n", x.impl)
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 1)
	return Expr{ptr, b.Prog.Int()}
}

// SliceCap returns the length of a slice cap.
func (b Builder) SliceCap(x Expr) Expr {
	dbgInstrf("SliceCap %v\n", x.impl)
	ptr := llvm.CreateExtractValue(b.impl, x.impl, 2)
	return Expr{ptr, b.Prog.Int()}
}

// -----------------------------------------------------------------------------

// The IndexAddr instruction yields the address of the element at
// index `idx` of collection `x`.  `idx` is an integer expression.
//
// The elements of maps and strings are not addressable; use Lookup (map),
// Index (string), or MapUpdate instead.
//
// Dynamically, this instruction panics if `x` evaluates to a nil *array
// pointer.
//
// Example printed form:
//
//	t2 = &t0[t1]
func (b Builder) IndexAddr(x, idx Expr) Expr {
	dbgInstrf("IndexAddr %v, %v\n", x.impl, idx.impl)
	prog := b.Prog
	telem := prog.Index(x.Type)
	pt := prog.Pointer(telem)
	switch t := x.raw.Type.Underlying().(type) {
	case *types.Slice:
		return b.sliceElementAddr(x, idx, false)
	case *types.Pointer:
		ar := t.Elem().Underlying().(*types.Array)
		max := prog.IntVal(uint64(ar.Len()), prog.Int())
		idx = b.checkIndex(idx, max)
		if !isKnownNonNilArrayBase(x.impl) {
			b.AssertNilDeref(x)
		}
	}
	indices := []llvm.Value{idx.impl}
	return Expr{llvm.CreateInBoundsGEP(b.impl, telem.ll, x.impl, indices), pt}
}

// IndexAddrInRange addresses a slice element whose native-width index has
// already been proved in range by the caller.
func (b Builder) IndexAddrInRange(x, idx Expr) Expr {
	return b.sliceElementAddr(x, idx, true)
}

func (b Builder) sliceElementAddr(x, idx Expr, inRange bool) Expr {
	elem := b.Prog.Index(x.Type)
	ptr := b.SliceData(x)
	if !inRange {
		idx = b.checkIndex(idx, b.SliceLen(x))
	}
	return Expr{llvm.CreateInBoundsGEP(b.impl, elem.ll, ptr.impl, []llvm.Value{idx.impl}), b.Prog.Pointer(elem)}
}

func isKnownNonNilArrayBase(v llvm.Value) bool {
	if !v.IsAGlobalValue().IsNil() || !v.IsAAllocaInst().IsNil() {
		return true
	}
	if call := v.IsACallInst(); !call.IsNil() {
		if fn := call.CalledValue().IsAFunction(); !fn.IsNil() {
			switch fn.Name() {
			case "github.com/xgo-dev/llgo/runtime/internal/runtime.AllocU",
				"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocZ",
				"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocAtomicU",
				"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocAtomicZ":
				return true
			}
		}
	}
	return false
}

func isConstantInt(x Expr) (v int64, ok bool) {
	if rv := x.impl.IsAConstantInt(); !rv.IsNil() {
		v = rv.SExtValue()
		ok = true
	}
	return
}

func isConstantUint(x Expr) (v uint64, ok bool) {
	if rv := x.impl.IsAConstantInt(); !rv.IsNil() {
		v = rv.ZExtValue()
		ok = true
	}
	return
}

func checkRange(idx Expr, max Expr) (checkMin, checkMax bool) {
	if idx.kind == vkSigned {
		if v, ok := isConstantInt(idx); ok {
			if v < 0 {
				checkMin = true
			}
			if m, ok := isConstantInt(max); ok {
				if v >= m {
					checkMax = true
				}
			} else {
				checkMax = true
			}
		} else {
			checkMin = true
			checkMax = true
		}
	} else {
		if v, ok := isConstantUint(idx); ok {
			if m, ok := isConstantUint(max); ok {
				if v >= m {
					checkMax = true
				}
			} else {
				checkMax = true
			}
		} else {
			checkMax = true
		}
	}
	return
}

func (b Builder) boundsArg(idx Expr) (Expr, bool) {
	signed := idx.kind == vkSigned
	typ := b.Prog.Int64()
	if idx.impl.Type() != typ.ll {
		idx.impl = castInt(b, idx.impl, idx.Type, typ)
	}
	idx.Type = typ
	return idx, signed
}

// check index >= 0 && index < max and size to uint
func (b Builder) checkIndex(idx Expr, max Expr) Expr {
	prog := b.Prog
	var checkMin, checkMax bool
	if !prog.disableBoundsChecks {
		checkMin, checkMax = checkRange(idx, max)
	}
	// GEP indexes use the native word size. Keep a wider index intact until
	// after its bounds check: truncating first can turn an out-of-range uint64
	// into an apparently valid 32-bit index.
	signed := idx.kind == vkSigned
	var typ Type
	if signed {
		typ = prog.Int()
	} else {
		typ = prog.Uint()
	}
	toNative := func(idx Expr) Expr {
		if prog.SizeOf(idx.Type) != prog.SizeOf(typ) {
			srcType := idx.Type
			idx.Type = typ
			idx.impl = castUintptr(b, idx.impl, srcType, typ)
		}
		return idx
	}
	if prog.disableBoundsChecks {
		return toNative(idx)
	}
	extended := prog.SizeOf(idx.Type) > prog.SizeOf(typ)
	nativeIdx := idx
	if !extended {
		nativeIdx = toNative(idx)
	}
	checkIdx, checkLimit := nativeIdx, max
	if extended {
		checkIdx, _ = b.boundsArg(idx)
		checkLimit, _ = b.boundsArg(max)
	}
	// check range expr
	var check Expr
	if checkMin {
		zero := llvm.ConstInt(checkIdx.ll, 0, false)
		check = Expr{llvm.CreateICmp(b.impl, llvm.IntSLT, checkIdx.impl, zero), prog.Bool()}
	}
	if checkMax {
		// max is a non-negative len/cap value. Unsigned comparison is valid for
		// both signed and unsigned indexes, and signed negatives fail as large
		// unsigned values.
		r := Expr{llvm.CreateICmp(b.impl, llvm.IntUGE, checkIdx.impl, checkLimit.impl), prog.Bool()}
		if check.IsNil() {
			check = r
		} else {
			check = Expr{b.impl.CreateOr(r.impl, check.impl, ""), prog.Bool()}
		}
	}
	if !check.IsNil() {
		blks := b.Func.MakeBlocks(2)
		b.If(check, blks[0], blks[1])
		b.SetBlockEx(blks[0], AtEnd, false)
		panicIndex := "PanicIndexU"
		if signed {
			panicIndex = "PanicIndex"
		}
		if extended {
			panicIndex = "PanicExtendIndexU"
			if signed {
				panicIndex = "PanicExtendIndex"
			}
			checkBytes := prog.SizeOf(checkIdx.Type)
			wordBytes := prog.SizeOf(prog.Uint())
			if checkBytes != 8 || wordBytes != 4 {
				panic(fmt.Sprintf("ssa: extended index split requires 64-bit index and 32-bit word, got %d-bit index and %d-bit word", checkBytes*8, wordBytes*8))
			}
			lo := Expr{castInt(b, checkIdx.impl, checkIdx.Type, prog.Uint()), prog.Uint()}
			hi64 := llvm.CreateLShr(b.impl, checkIdx.impl, llvm.ConstInt(checkIdx.ll, uint64(wordBytes*8), false))
			hiType := prog.Uint()
			if signed {
				hiType = prog.Int()
			}
			hi := Expr{castInt(b, hi64, prog.Uint64(), hiType), hiType}
			b.InlineCall(b.Pkg.rtFunc(panicIndex), hi, lo, max)
		} else {
			b.InlineCall(b.Pkg.rtFunc(panicIndex), nativeIdx, max)
		}
		// Keep the failure path disconnected from the successful continuation,
		// while retaining a post-call instruction for return-address line info.
		b.Jump(blks[0])
		b.SetBlockEx(blks[1], AtEnd, false)
		b.blk.last = blks[1].last
	}
	if extended {
		nativeIdx = toNative(idx)
	}
	return nativeIdx
}

// The Index instruction yields element Index of collection X, an array,
// string or type parameter containing an array, a string, a pointer to an,
// array or a slice.
//
// Example printed form:
//
//	t2 = t0[t1]
func (b Builder) Index(x, idx Expr, takeAddr func() (addr Expr, zero bool)) Expr {
	dbgInstrf("Index %v, %v\n", x.impl, idx.impl)
	prog := b.Prog
	var telem Type
	var ptr Expr
	var max Expr
	var zero bool
	switch t := x.raw.Type.Underlying().(type) {
	case *types.Basic:
		if t.Kind() != types.String {
			panic(fmt.Errorf("invalid operation: cannot index %v", t))
		}
		telem = prog.rawType(types.Typ[types.Byte])
		ptr = b.StringData(x)
		max = b.StringLen(x)
	case *types.Array:
		telem = prog.Index(x.Type)
		ptr, zero = takeAddr()
		max = prog.IntVal(uint64(t.Len()), prog.Int())
	}
	idx = b.checkIndex(idx, max)
	if zero {
		return prog.Zero(telem)
	}
	if ptr.IsNil() {
		ptr = b.Alloc(x.Type, false)
		b.impl.CreateStore(x.impl, ptr.impl)
	}
	pt := prog.Pointer(telem)
	indices := []llvm.Value{idx.impl}
	buf := Expr{llvm.CreateInBoundsGEP(b.impl, telem.ll, ptr.impl, indices), pt}
	return b.Load(buf)
}

// -----------------------------------------------------------------------------

// The Slice instruction yields a slice of an existing string, slice
// or *array X between optional integer bounds Low and High.
//
// Dynamically, this instruction panics if X evaluates to a nil *array
// pointer.
//
// Type() returns string if the type of X was string, otherwise a
// *types.Slice with the same element type as X.
//
// Example printed form:
//
//	t1 = slice t0[1:]
func (b Builder) Slice(x, low, high, max Expr) (ret Expr) {
	dbgInstrf("Slice %v, %v, %v\n", x.impl, low.impl, high.impl)
	prog := b.Prog
	var nCap Expr
	var nEltSize Expr
	var base Expr
	var lowIsNil = low.IsNil()
	var lowArg Expr
	var highArg Expr
	var maxArg Expr
	var lowSigned = true
	var highSigned = true
	var maxSigned = true
	var upperIsLen bool
	if lowIsNil {
		low = prog.IntVal(0, prog.Int())
		lowArg = prog.IntVal(0, prog.Int64())
	} else {
		lowArg, lowSigned = b.boundsArg(low)
		low = b.FitIntSize(low)
	}
	if !high.IsNil() {
		highArg, highSigned = b.boundsArg(high)
		high = b.FitIntSize(high)
	}
	if !max.IsNil() {
		maxArg, maxSigned = b.boundsArg(max)
		max = b.FitIntSize(max)
	}
	switch t := x.raw.Type.Underlying().(type) {
	case *types.Basic:
		if t.Kind() != types.String {
			panic(fmt.Errorf("invalid operation: cannot slice %v", t))
		}
		if high.IsNil() {
			high = b.StringLen(x)
			highArg, highSigned = b.boundsArg(high)
		}
		ret.Type = x.Type
		if prog.disableBoundsChecks {
			ret.impl = b.stringSliceUnchecked(x, low, high).impl
			return
		}
		if prog.CoroV2Enabled() && !prog.is32Bits {
			b.guardTwoIndexSlice(lowArg, highArg, b.StringLen(x), func(cold Builder) {
				cold.Call(cold.Pkg.rtFunc("StringSlice2"), x, lowArg, highArg, prog.BoolVal(lowSigned), prog.BoolVal(highSigned))
			})
			ret.impl = b.stringSliceUnchecked(x, low, high).impl
			return
		}
		ret.impl = b.InlineCall(b.Pkg.rtFunc("StringSlice2"), x, lowArg, highArg, prog.BoolVal(lowSigned), prog.BoolVal(highSigned)).impl
		return
	case *types.Slice:
		nEltSize = SizeOf(prog, prog.Index(x.Type))
		nCap = b.SliceCap(x)
		if high.IsNil() {
			high = b.SliceLen(x)
			highArg, highSigned = b.boundsArg(high)
		}
		ret.Type = x.Type
		base = b.SliceData(x)
	case *types.Pointer:
		telem := t.Elem()
		switch te := telem.Underlying().(type) {
		case *types.Array:
			elem := prog.rawType(te.Elem())
			ret.Type = prog.Slice(elem)
			nEltSize = SizeOf(prog, elem)
			nCap = prog.IntVal(uint64(te.Len()), prog.Int())
			upperIsLen = true
			if high.IsNil() {
				if lowIsNil && max.IsNil() && !prog.disableBoundsChecks {
					ret.impl = b.unsafeSlice(x, nCap.impl, nCap.impl).impl
					return
				}
				high = nCap
				highArg, highSigned = b.boundsArg(high)
			}
			base = x
		}
	}
	if prog.disableBoundsChecks {
		if _, ok := x.raw.Type.Underlying().(*types.Pointer); ok && !isKnownNonNilArrayBase(x.impl) {
			b.AssertNilDeref(x)
		}
		upper := nCap
		if !max.IsNil() {
			upper = max
		}
		ret.impl = b.sliceUnchecked(ret.Type, base, low, high, upper).impl
		return
	}
	if max.IsNil() {
		if prog.CoroV2Enabled() && !prog.is32Bits {
			b.guardTwoIndexSlice(lowArg, highArg, nCap, func(cold Builder) {
				cold.Call(
					cold.Pkg.rtFunc("NewSlice2"),
					base,
					nEltSize,
					nCap,
					lowArg,
					highArg,
					prog.BoolVal(lowSigned),
					prog.BoolVal(highSigned),
					prog.BoolVal(upperIsLen),
				)
			})
			newLen := b.impl.CreateSub(highArg.impl, lowArg.impl, "")
			newCap := b.impl.CreateSub(nCap.impl, lowArg.impl, "")
			byteOff := lowArg.impl
			if c := nEltSize.impl.IsAConstantInt(); c.IsNil() || c.ZExtValue() != 1 {
				byteOff = b.impl.CreateMul(lowArg.impl, nEltSize.impl, "")
			}
			adv := b.impl.CreateInBoundsGEP(prog.tyInt8(), base.impl, []llvm.Value{byteOff}, "")
			hasCap := llvm.CreateICmp(b.impl, llvm.IntSGT, newCap, llvm.ConstInt(newCap.Type(), 0, false))
			newData := llvm.CreateSelect(b.impl, hasCap, adv, base.impl)
			ret.impl = b.aggregateValue(ret.Type, newData, newLen, newCap).impl
			return
		}
		ret.impl = b.InlineCall(
			b.Pkg.rtFunc("NewSlice2"),
			base,
			nEltSize,
			nCap,
			lowArg,
			highArg,
			prog.BoolVal(lowSigned),
			prog.BoolVal(highSigned),
			prog.BoolVal(upperIsLen),
		).impl
		return
	}
	fullSliceArgs := []Expr{
		base, nEltSize, nCap, lowArg, highArg, maxArg,
		prog.BoolVal(lowSigned), prog.BoolVal(highSigned),
		prog.BoolVal(maxSigned), prog.BoolVal(upperIsLen),
	}
	if _, isSlice := x.raw.Type.Underlying().(*types.Slice); isSlice && prog.CoroV2Enabled() && !prog.is32Bits {
		// These unsigned comparisons also reject negative bounds and values
		// above MaxInt. The panic helper retains the original bound types.
		maxOK := llvm.CreateICmp(b.impl, llvm.IntULE, maxArg.impl, nCap.impl)
		highOK := llvm.CreateICmp(b.impl, llvm.IntULE, highArg.impl, maxArg.impl)
		lowOK := llvm.CreateICmp(b.impl, llvm.IntULE, lowArg.impl, highArg.impl)
		ok := b.impl.CreateAnd(maxOK, b.impl.CreateAnd(highOK, lowOK, ""), "")
		b.guardSliceBounds(ok, func(cold Builder) {
			cold.Call(cold.Pkg.rtFunc("NewSlice3Bounds"), fullSliceArgs...)
		})
		ret.impl = b.sliceUnchecked(ret.Type, base, low, high, max).impl
		return
	}
	ret.impl = b.InlineCall(b.Pkg.rtFunc("NewSlice3Bounds"), fullSliceArgs...).impl
	return
}

// guardTwoIndexSlice emits the shared 64-bit test for 0 <= low <= high <= limit.
// Length and capacity are signed nonnegative, so unsigned comparisons also
// reject negative bounds and unsigned values above MaxInt64.
func (b Builder) guardTwoIndexSlice(low, high, limit Expr, fail func(Builder)) {
	highOK := llvm.CreateICmp(b.impl, llvm.IntULE, high.impl, limit.impl)
	lowOK := llvm.CreateICmp(b.impl, llvm.IntULE, low.impl, high.impl)
	b.guardSliceBounds(b.impl.CreateAnd(highOK, lowOK, ""), fail)
}

func (b Builder) guardSliceBounds(ok llvm.Value, fail func(Builder)) {
	orig := b.blk
	blocks := b.Func.MakeBlocks(2)
	b.If(Expr{ok, b.Prog.Bool()}, blocks[1], blocks[0])
	cold := b.SetBlock(blocks[0])
	fail(cold)
	cold.Unreachable()
	b.SetBlockEx(blocks[1], AtEnd, false)
	b.blk = orig
	if orig != nil {
		orig.last = blocks[1].last
	}
}

func (b Builder) stringSliceUnchecked(x, low, high Expr) Expr {
	data := b.StringData(x)
	advanced := b.Advance(data, low)
	beforeEnd := llvm.CreateICmp(b.impl, llvm.IntSLT, low.impl, b.StringLen(x).impl)
	data.impl = llvm.CreateSelect(b.impl, beforeEnd, advanced.impl, data.impl)
	length := b.impl.CreateSub(high.impl, low.impl, "")
	return b.unsafeString(data.impl, length)
}

func (b Builder) sliceUnchecked(t Type, base, low, high, upper Expr) Expr {
	length := b.impl.CreateSub(high.impl, low.impl, "")
	capacity := b.impl.CreateSub(upper.impl, low.impl, "")
	advanced := b.Advance(base, low)
	zero := llvm.ConstInt(capacity.Type(), 0, false)
	hasCapacity := llvm.CreateICmp(b.impl, llvm.IntSGT, capacity, zero)
	base.impl = llvm.CreateSelect(b.impl, hasCapacity, advanced.impl, base.impl)
	ret := b.unsafeSlice(base, length, capacity)
	ret.Type = t
	return ret
}

// SliceLit creates a new slice with the specified elements.
func (b Builder) SliceLit(t Type, elts ...Expr) Expr {
	prog := b.Prog
	telem := prog.Index(t)
	ptr := b.AllocU(telem, int64(len(elts)))
	for i, elt := range elts {
		b.Store(b.Advance(ptr, prog.Val(i)), elt)
	}
	size := llvm.ConstInt(prog.tyInt(), uint64(len(elts)), false)
	return b.unsafeSlice(ptr, size, size)
}

// The MakeSlice instruction yields a slice of length Len backed by a
// newly allocated array of length Cap.
//
// Both Len and Cap must be non-nil Values of integer type.
//
// (Alloc(types.Array) followed by Slice will not suffice because
// Alloc can only create arrays of constant length.)
//
// Type() returns a (possibly named) *types.Slice.
//
// Example printed form:
//
//	t1 = make []string 1:int t0
//	t1 = make StringSlice 1:int t0
func (b Builder) MakeSlice(t Type, len, cap Expr) (ret Expr) {
	dbgInstrf("MakeSlice %v, %v, %v\n", t.RawType(), len.impl, cap.impl)
	prog := b.Prog
	telem := prog.Index(t)
	atomic := prog.CoroV2Enabled() && isCoroV2PointerFree(telem.RawType())
	fn := "MakeSlice"
	if prog.SizeOf(len.Type) > prog.SizeOf(prog.Int()) || prog.SizeOf(cap.Type) > prog.SizeOf(prog.Int()) {
		fn = "MakeSlice64"
		len = b.fitInt64(len)
		cap = b.fitInt64(cap)
	} else {
		len = b.FitIntSize(len)
		cap = b.FitIntSize(cap)
	}
	if atomic {
		fn += "Atomic"
	}
	ret = b.InlineCall(b.Pkg.rtFunc(fn), len, cap, prog.IntVal(prog.SizeOf(telem), prog.Int()))
	ret.Type = t
	return
}

// AppendSlice emits the spare-capacity path inline and uses the existing
// runtime append operation on growth. The caller anchors the potential panic
// on the growth edge. llvm.memmove also covers overlapping source slices.
func (b Builder) AppendSlice(dst, src Expr, onGrow func(Builder)) Expr {
	prog := b.Prog
	elem := prog.Elem(dst.Type)
	size := prog.SizeOf(elem)
	var data, count Expr
	switch src.kind {
	case vkSlice:
		data, count = b.SliceData(src), b.SliceLen(src)
	case vkString:
		data, count = b.StringData(src), b.StringLen(src)
	default:
		panic("append source must be a slice or string")
	}
	if !count.impl.IsAConstantInt().IsNil() && count.impl.ZExtValue() == 0 {
		return dst
	}
	fn := "SliceAppend"
	if isCoroV2PointerFree(elem.RawType()) {
		fn = "SliceAppendAtomic"
	}
	grow := func(b Builder) Expr {
		onGrow(b)
		result := b.Call(b.Pkg.rtFunc(fn), dst, data, count, prog.IntVal(size, prog.Int()))
		result.Type = dst.Type
		return result
	}
	capacity := b.SliceCap(dst)
	if !capacity.impl.IsAConstantInt().IsNil() && capacity.impl.ZExtValue() == 0 {
		return grow(b)
	}
	length := b.SliceLen(dst)
	room := b.BinOp(token.SUB, capacity, length)
	// Compare against the remaining capacity before adding count to length.
	// This also avoids signed overflow when a large append must go slow.
	fits := llvm.CreateICmp(b.impl, llvm.IntULE, count.impl, room.impl)
	fits = b.impl.CreateIntrinsic(prog.Bool().ll, llvm.LookupIntrinsicID("llvm.expect"), []llvm.Value{
		fits, prog.BoolVal(true).impl,
	}, "")
	originalBlock := b.blk
	cur := b.impl.GetInsertBlock()
	blocks := b.Func.MakeBlocks(3)
	blocks[0].first.MoveAfter(cur)
	blocks[1].first.MoveAfter(blocks[0].first)
	blocks[2].first.MoveAfter(blocks[1].first)
	b.If(Expr{fits, prog.Bool()}, blocks[0], blocks[1])

	b.SetBlockEx(blocks[2], AtEnd, false)
	phi := b.Phi(dst.Type)
	phi.AddIncoming(b, blocks[:2], func(i int, block BasicBlock) Expr {
		b := b.SetBlock(block)
		if i == 1 {
			// Give a possible invoke its own continuation without changing
			// the original SSA block's tail before the edges are complete.
			result := grow(b)
			b.Jump(blocks[2])
			return result
		}
		if size != 0 {
			b.moveSliceElements(b.Advance(b.SliceData(dst), length), data, count, size)
		}
		next := b.BinOp(token.ADD, length, count)
		result := Expr{b.impl.CreateInsertValue(dst.impl, next.impl, 1, ""), dst.Type}
		b.Jump(blocks[2])
		return result
	})
	b.SetBlockEx(blocks[2], AtEnd, false)
	b.blk = originalBlock
	b.blk.last = blocks[2].last
	return phi.Expr
}

// moveSliceElements copies a bounded range and permits overlapping storage.
// A zero-length llvm.memmove also permits nil pointers.
func (b Builder) moveSliceElements(dst, src, count Expr, size uint64) {
	prog := b.Prog
	if size == 1 && prog.CoroV2Enabled() && prog.Target().Target == "" && prog.PointerSize() == 8 &&
		count.impl.IsAConstantInt().IsNil() && b.Func != nil {
		b.moveBytesSmallFast(dst.impl, src.impl, count.impl)
		return
	}
	if size != 1 {
		count = b.BinOp(token.MUL, count, prog.IntVal(size, prog.Int()))
	}
	b.impl.CreateIntrinsic(prog.Void().ll, llvm.LookupIntrinsicID("llvm.memmove"), []llvm.Value{
		dst.impl, src.impl, count.impl, prog.BoolVal(false).impl,
	}, "")
}

// moveBytesSmallFast copies dynamic byte slices of length 0..16 inline using
// overlap-safe load-all-then-store-all sequences (avoiding dylib _memmove calls
// on short appends/copies such as strconv.AppendUint and JSON field names),
// falling back to llvm.memmove for length > 16.
func (b Builder) moveBytesSmallFast(dst, src, n llvm.Value) {
	prog := b.Prog
	orig := b.impl.GetInsertBlock()
	updateTail := b.blk != nil && b.blk.last == orig
	var savedLast llvm.BasicBlock
	if b.blk != nil && !updateTail {
		savedLast = b.blk.last
	}
	i8Ty := prog.tyInt8()
	i16Ty := prog.tyInt16()
	i32Ty := prog.tyInt32()
	i64Ty := prog.tyInt64()
	nTy := n.Type()
	c0 := llvm.ConstInt(nTy, 0, false)
	c1 := llvm.ConstInt(nTy, 1, false)
	c4 := llvm.ConstInt(nTy, 4, false)
	c8 := llvm.ConstInt(nTy, 8, false)
	c16 := llvm.ConstInt(nTy, 16, false)

	// 0: <=16 check (>=8 vs <8), 1: 8..16, 2: <8 (>=4 vs <4), 3: 4..7, 4: 1..3 (==1 vs 2..3), 5: 1, 6: 2..3, 7: >16 memmove, 8: done
	blks := b.Func.MakeBlocks(9)
	isLe16 := b.impl.CreateICmp(llvm.IntULE, n, c16, "")
	b.If(Expr{isLe16, prog.Bool()}, blks[0], blks[7])

	b.SetBlockEx(blks[0], AtEnd, false)
	isGe8 := b.impl.CreateICmp(llvm.IntUGE, n, c8, "")
	b.If(Expr{isGe8, prog.Bool()}, blks[1], blks[2])

	// 8..16 bytes: two overlapping 64-bit loads then two 64-bit stores.
	b.SetBlockEx(blks[1], AtEnd, false)
	off8 := b.impl.CreateSub(n, c8, "")
	srcEnd8 := b.impl.CreateInBoundsGEP(i8Ty, src, []llvm.Value{off8}, "")
	dstEnd8 := b.impl.CreateInBoundsGEP(i8Ty, dst, []llvm.Value{off8}, "")
	v8a := b.impl.CreateLoad(i64Ty, src, "")
	v8a.SetAlignment(1)
	v8b := b.impl.CreateLoad(i64Ty, srcEnd8, "")
	v8b.SetAlignment(1)
	s8a := b.impl.CreateStore(v8a, dst)
	s8a.SetAlignment(1)
	s8b := b.impl.CreateStore(v8b, dstEnd8)
	s8b.SetAlignment(1)
	b.Jump(blks[8])

	b.SetBlockEx(blks[2], AtEnd, false)
	isGe4 := b.impl.CreateICmp(llvm.IntUGE, n, c4, "")
	b.If(Expr{isGe4, prog.Bool()}, blks[3], blks[4])

	// 4..7 bytes: two overlapping 32-bit loads then two 32-bit stores.
	b.SetBlockEx(blks[3], AtEnd, false)
	off4 := b.impl.CreateSub(n, c4, "")
	srcEnd4 := b.impl.CreateInBoundsGEP(i8Ty, src, []llvm.Value{off4}, "")
	dstEnd4 := b.impl.CreateInBoundsGEP(i8Ty, dst, []llvm.Value{off4}, "")
	v4a := b.impl.CreateLoad(i32Ty, src, "")
	v4a.SetAlignment(1)
	v4b := b.impl.CreateLoad(i32Ty, srcEnd4, "")
	v4b.SetAlignment(1)
	s4a := b.impl.CreateStore(v4a, dst)
	s4a.SetAlignment(1)
	s4b := b.impl.CreateStore(v4b, dstEnd4)
	s4b.SetAlignment(1)
	b.Jump(blks[8])

	// 0..3 bytes.
	b.SetBlockEx(blks[4], AtEnd, false)
	isZero := b.impl.CreateICmp(llvm.IntEQ, n, c0, "")
	isOne := b.impl.CreateICmp(llvm.IntEQ, n, c1, "")
	nzBlk := b.Func.MakeBlocks(1)[0]
	b.If(Expr{isZero, prog.Bool()}, blks[8], nzBlk)

	b.SetBlockEx(nzBlk, AtEnd, false)
	b.If(Expr{isOne, prog.Bool()}, blks[5], blks[6])

	b.SetBlockEx(blks[5], AtEnd, false)
	v1 := b.impl.CreateLoad(i8Ty, src, "")
	b.impl.CreateStore(v1, dst)
	b.Jump(blks[8])

	// 2..3 bytes: i16 at 0 + i8 at n-1.
	b.SetBlockEx(blks[6], AtEnd, false)
	off1 := b.impl.CreateSub(n, c1, "")
	srcEnd1 := b.impl.CreateInBoundsGEP(i8Ty, src, []llvm.Value{off1}, "")
	dstEnd1 := b.impl.CreateInBoundsGEP(i8Ty, dst, []llvm.Value{off1}, "")
	v2a := b.impl.CreateLoad(i16Ty, src, "")
	v2a.SetAlignment(1)
	v2b := b.impl.CreateLoad(i8Ty, srcEnd1, "")
	s2a := b.impl.CreateStore(v2a, dst)
	s2a.SetAlignment(1)
	b.impl.CreateStore(v2b, dstEnd1)
	b.Jump(blks[8])

	// >16 bytes: standard llvm.memmove.
	b.SetBlockEx(blks[7], AtEnd, false)
	b.impl.CreateIntrinsic(prog.Void().ll, llvm.LookupIntrinsicID("llvm.memmove"), []llvm.Value{
		dst, src, n, prog.BoolVal(false).impl,
	}, "")
	b.Jump(blks[8])

	b.SetBlockEx(blks[8], AtEnd, false)
	if updateTail {
		b.blk.last = blks[8].last
	} else if b.blk != nil {
		b.blk.last = savedLast
	}
}

func (b Builder) copySlice(dst, srcData, srcLen Expr, size uint64) Expr {
	prog := b.Prog
	if !prog.CoroV2Enabled() || prog.Target().Target != "" || prog.Target().GOARCH == "wasm" {
		return b.InlineCall(b.Pkg.rtFunc("SliceCopy"), dst, srcData, srcLen, prog.IntVal(size, prog.Int()))
	}
	dstLen := b.SliceLen(dst)
	srcShorter := llvm.CreateICmp(b.impl, llvm.IntULT, srcLen.impl, dstLen.impl)
	n := Expr{b.impl.CreateSelect(srcShorter, srcLen.impl, dstLen.impl, ""), prog.Int()}
	if size != 0 {
		b.moveSliceElements(b.SliceData(dst), srcData, n, size)
	}
	return n
}

// fit size to int
func (b Builder) FitIntSize(n Expr) Expr {
	prog := b.Prog
	typ := prog.Int()
	if prog.SizeOf(n.Type) != prog.SizeOf(typ) {
		srcType := n.Type
		n.impl = castInt(b, n.impl, srcType, typ)
	}
	n.Type = typ
	return n
}

// fitInt64 applies the conversion used for runtime's 64-bit make helpers.
// Equal-width signed and unsigned inputs have the same i64 representation.
func (b Builder) fitInt64(n Expr) Expr {
	typ := b.Prog.Int64()
	if n.impl.Type() != typ.ll {
		n.impl = castInt(b, n.impl, n.Type, typ)
	}
	n.Type = typ
	return n
}

// -----------------------------------------------------------------------------

// The MakeMap instruction creates a new hash-table-based map object
// and yields a value of kind map.
//
// t is a (possibly named) *types.Map.
//
// Example printed form:
//
//	t1 = make map[string]int t0
//	t1 = make StringIntMap t0
func (b Builder) MakeMap(t Type, nReserve Expr) (ret Expr) {
	dbgInstrf("MakeMap %v, %v\n", t.RawType(), nReserve.impl)
	if nReserve.IsNil() {
		nReserve = b.Prog.Val(0)
	}
	nReserve = b.FitIntSize(nReserve)
	typ := b.abiType(t.raw.Type)
	ret = b.InlineCall(b.Pkg.rtFunc("MakeMap"), typ, nReserve)
	ret.Type = t
	return
}

// The Lookup instruction yields element Index of collection map X.
// Index is the appropriate key type.
//
// If CommaOk, the result is a 2-tuple of the value above and a
// boolean indicating the result of a map membership test for the key.
// The components of the tuple are accessed using Extract.
//
// Example printed form:
//
//	t2 = t0[t1]
//	t5 = t3[t4],ok
func (b Builder) Lookup(x, key Expr, commaOk bool) (ret Expr) {
	dbgInstrf("Lookup %v, %v, %v\n", x.impl, key.impl, commaOk)
	prog := b.Prog
	typ := b.abiType(x.raw.Type)
	vtyp := prog.Elem(x.Type)
	vsize := prog.SizeOf(vtyp)
	kind := mapKeyFastKind(prog, x.raw.Type)
	arg := b.mapKeyAccessArg(x, key, kind)
	name := kind.accessName(commaOk)
	args := []Expr{typ, x, arg}
	if vsize > abi.ZeroValSize {
		if commaOk {
			name = "MapAccess2Fat"
		} else {
			name = "MapAccess1Fat"
		}
		args = append(args, b.Pkg.mapZeroAddr(vsize, prog.td.ABITypeAlignment(vtyp.ll)))
	}
	if commaOk {
		vals := b.Call(b.Pkg.rtFunc(name), args...)
		val := b.Load(Expr{b.impl.CreateExtractValue(vals.impl, 0, ""), prog.Pointer(vtyp)})
		ok := b.impl.CreateExtractValue(vals.impl, 1, "")
		t := prog.Struct(vtyp, prog.Bool())
		return b.aggregateValue(t, val.impl, ok)
	} else {
		val := b.Call(b.Pkg.rtFunc(name), args...)
		val.Type = prog.Pointer(vtyp)
		ret = b.Load(val)
	}
	return
}

// The MapUpdate instruction updates the association of Map[Key] to
// Value.
//
// Pos() returns the ast.KeyValueExpr.Colon or ast.IndexExpr.Lbrack,
// if explicit in the source.
//
// Example printed form:
//
//	t0[t1] = t2
func (b Builder) MapUpdate(m, k, v Expr) {
	// Convert function declarations to proper closure form when stored in maps.
	// This ensures function values are correctly wrapped as closures, similar to
	// interface assignment (see MakeInterface).
	if v.kind == vkFuncDecl {
		typ := b.Prog.Type(v.raw.Type, InGo)
		v = checkExpr(v, typ.raw.Type, b)
	}
	dbgInstrf("MapUpdate %v[%v] = %v\n", m.impl, k.impl, v.impl)
	typ := b.abiType(m.raw.Type)
	kind := mapKeyFastKind(b.Prog, m.raw.Type)
	arg := b.mapKeyAssignArg(m, k, kind)
	ret := b.Call(b.Pkg.rtFunc(kind.assignName()), typ, m, arg)
	ret.Type = b.Prog.Pointer(v.Type)
	b.Store(ret, v)
}

type mapFastKind uint8

const (
	mapFastNone mapFastKind = iota
	mapFast32
	mapFast64
	mapFast32Ptr
	mapFast64Ptr
	mapFastStr
)

func mapKeyFastKind(prog Program, mapType types.Type) mapFastKind {
	m, ok := types.Unalias(mapType).Underlying().(*types.Map)
	if !ok {
		return mapFastNone
	}
	// The specialized runtime map operations return direct bucket storage.
	// Large values are stored indirectly by the map implementation, so use
	// the generic operations to preserve their pointer indirection semantics.
	if prog.SizeOf(prog.rawType(m.Elem())) > abi.MAXELEMSIZE {
		return mapFastNone
	}
	ptrSize := prog.PointerSize()
	key := types.Unalias(m.Key()).Underlying()
	switch key := key.(type) {
	case *types.Basic:
		switch key.Kind() {
		case types.Int32, types.Uint32:
			return mapFast32
		case types.Int64, types.Uint64:
			return mapFast64
		case types.Int, types.Uint, types.Uintptr:
			if ptrSize == 4 {
				return mapFast32
			} else if ptrSize == 8 {
				return mapFast64
			}
		case types.String:
			return mapFastStr
		case types.UnsafePointer:
			if ptrSize == 4 {
				return mapFast32Ptr
			} else if ptrSize == 8 {
				return mapFast64Ptr
			}
		}
	case *types.Pointer, *types.Chan:
		if ptrSize == 4 {
			return mapFast32Ptr
		} else if ptrSize == 8 {
			return mapFast64Ptr
		}
	}
	return mapFastNone
}

func (k mapFastKind) accessName(commaOK bool) string {
	suffix := "1"
	if commaOK {
		suffix = "2"
	}
	switch k {
	case mapFast32, mapFast32Ptr:
		return "MapAccess" + suffix + "Fast32"
	case mapFast64, mapFast64Ptr:
		return "MapAccess" + suffix + "Fast64"
	case mapFastStr:
		return "MapAccess" + suffix + "FastStr"
	default:
		return "MapAccess" + suffix
	}
}

func (k mapFastKind) assignName() string {
	switch k {
	case mapFast32:
		return "MapAssignFast32"
	case mapFast64:
		return "MapAssignFast64"
	case mapFast32Ptr:
		return "MapAssignFast32Ptr"
	case mapFast64Ptr:
		return "MapAssignFast64Ptr"
	case mapFastStr:
		return "MapAssignFastStr"
	default:
		return "MapAssign"
	}
}

func (k mapFastKind) deleteName() string {
	switch k {
	case mapFast32, mapFast32Ptr:
		return "MapDeleteFast32"
	case mapFast64, mapFast64Ptr:
		return "MapDeleteFast64"
	case mapFastStr:
		return "MapDeleteFastStr"
	default:
		return "MapDelete"
	}
}

func (b Builder) mapKeyAccessArg(m, key Expr, kind mapFastKind) Expr {
	switch kind {
	case mapFast32:
		if key.Type == b.Prog.Uint32() {
			return key
		}
		return b.Convert(b.Prog.Uint32(), key)
	case mapFast64:
		if key.Type == b.Prog.Uint64() {
			return key
		}
		return b.Convert(b.Prog.Uint64(), key)
	case mapFast32Ptr:
		return Expr{llvm.CreatePtrToInt(b.impl, key.impl, b.Prog.Uint32().ll), b.Prog.Uint32()}
	case mapFast64Ptr:
		return Expr{llvm.CreatePtrToInt(b.impl, key.impl, b.Prog.Uint64().ll), b.Prog.Uint64()}
	case mapFastStr:
		return key
	default:
		return b.mapKeyPtr(m, key)
	}
}

func (b Builder) mapKeyAssignArg(m, key Expr, kind mapFastKind) Expr {
	switch kind {
	case mapFast32Ptr, mapFast64Ptr:
		return Expr{castPtr(b.impl, key.impl, b.Prog.VoidPtr().ll), b.Prog.VoidPtr()}
	default:
		return b.mapKeyAccessArg(m, key, kind)
	}
}

// mapKeyPtr allocates a temporary key value and returns it as unsafe.Pointer.
// Use the map's declared key type for the allocation; in an instantiated
// generic function, the expression may still use a type-parameter representation
// with a different physical size.
func (b Builder) mapKeyPtr(m, x Expr) Expr {
	mapType, ok := m.raw.Type.Underlying().(*types.Map)
	if !ok {
		panic("mapKeyPtr called with non-map value")
	}
	typ := b.Prog.Type(mapType.Key(), InGo)
	// Generic map bodies can expose either the instantiated key type or the
	// type-parameter representation at this point. Keep the larger physical
	// representation so runtime mapassign never reads past the temporary key.
	if b.Prog.SizeOf(x.Type) > b.Prog.SizeOf(typ) {
		typ = x.Type
	}
	vtyp := b.Prog.VoidPtr()
	var vptr Expr
	if b.Prog.SizeOf(typ) <= 4096 {
		vptr = b.EntryAllocaT(typ)
	} else {
		vptr = b.AllocU(typ)
	}
	if !types.Identical(typ.RawType(), x.RawType()) {
		x = b.ChangeType(typ, x)
	}
	b.Store(vptr, x)
	return Expr{vptr.impl, vtyp}
}

// -----------------------------------------------------------------------------

// The Range instruction yields an iterator over the domain and range
// of X, which must be a string or map.
//
// Elements are accessed via Next.
//
// Type() returns an opaque and degenerate "rangeIter" type.
//
// Pos() returns the ast.RangeStmt.For.
//
// Example printed form:
//
//	t0 = range "hello":string
func (b Builder) Range(x Expr) Expr {
	switch x.kind {
	case vkString:
		if b.Prog.CoroV2Enabled() {
			it := b.Alloc(b.Prog.rtType("StringIter"), false)
			return b.InlineCall(b.Pkg.rtFunc("InitStringIter"), x, it)
		}
		return b.InlineCall(b.Pkg.rtFunc("NewStringIter"), x)
	case vkMap:
		typ := b.abiType(x.raw.Type)
		if b.Prog.CoroV2Enabled() {
			it := b.Alloc(b.Prog.rtType("MapIter"), false)
			return b.InlineCall(b.Pkg.rtFunc("InitMapIter"), typ, x, it)
		}
		return b.InlineCall(b.Pkg.rtFunc("NewMapIter"), typ, x)
	}
	panic("unsupport range for " + x.raw.Type.String())
}

// The Next instruction reads and advances the (map or string)
// iterator Iter and returns a 3-tuple value (ok, k, v).  If the
// iterator is not exhausted, ok is true and k and v are the next
// elements of the domain and range, respectively.  Otherwise ok is
// false and k and v are undefined.
//
// Components of the tuple are accessed using Extract.
//
// The IsString field distinguishes iterators over strings from those
// over maps, as the Type() alone is insufficient: consider
// map[int]rune.
//
// Type() returns a *types.Tuple for the triple (ok, k, v).
// The types of k and/or v may be types.Invalid.
//
// Example printed form:
//
//	t1 = next t0
func (b Builder) Next(typ Type, iter Expr, isString bool) Expr {
	if isString {
		fn := b.Pkg.rtFunc("StringIterNext")
		if !b.Prog.CoroV2Enabled() {
			return b.InlineCall(fn, iter)
		}
		prog := b.Prog
		iterTy := prog.rtType("StringIter")
		strTy := prog.String()
		intTy := prog.Int()
		runeTy := prog.Int32()
		ptrTy := prog.VoidPtr()
		i8Ty := prog.ctx.Int8Type()
		retTy := prog.retType(fn.raw.Type.(*types.Signature))

		sPtr := b.impl.CreateStructGEP(iterTy.ll, iter.impl, 0, "")
		posPtr := b.impl.CreateStructGEP(iterTy.ll, iter.impl, 1, "")
		pos := llvm.CreateLoad(b.impl, intTy.ll, posPtr)
		sLenPtr := b.impl.CreateStructGEP(strTy.ll, sPtr, 1, "")
		sLen := llvm.CreateLoad(b.impl, intTy.ll, sLenPtr)
		inBounds := b.impl.CreateICmp(llvm.IntSLT, pos, sLen, "")

		blks := b.Func.MakeBlocks(5)
		checkBlk, doneBlk, asciiBlk, utf8Blk, mergeBlk := blks[0], blks[1], blks[2], blks[3], blks[4]
		b.If(Expr{inBounds, prog.Bool()}, checkBlk, doneBlk)

		b.SetBlockEx(checkBlk, AtEnd, false)
		sDataPtr := b.impl.CreateStructGEP(strTy.ll, sPtr, 0, "")
		sData := llvm.CreateLoad(b.impl, ptrTy.ll, sDataPtr)
		bytePtr := llvm.CreateInBoundsGEP(b.impl, i8Ty, sData, []llvm.Value{pos})
		c := llvm.CreateLoad(b.impl, i8Ty, bytePtr)
		isASCII := b.impl.CreateICmp(llvm.IntULT, c, llvm.ConstInt(i8Ty, 0x80, false), "")
		b.If(Expr{isASCII, prog.Bool()}, asciiBlk, utf8Blk)

		b.SetBlockEx(mergeBlk, AtEnd, false)
		phi := b.Phi(retTy)
		phi.AddIncoming(b, []BasicBlock{doneBlk, asciiBlk, utf8Blk}, func(i int, blk BasicBlock) Expr {
			b.SetBlockEx(blk, AtEnd, false)
			switch i {
			case 0: // doneBlk
				val := b.aggregateValue(retTy,
					prog.BoolVal(false).impl,
					llvm.ConstNull(intTy.ll),
					llvm.ConstNull(runeTy.ll))
				b.Jump(mergeBlk)
				return val
			case 1: // asciiBlk
				nextPos := b.impl.CreateAdd(pos, llvm.ConstInt(intTy.ll, 1, false), "")
				b.impl.CreateStore(nextPos, posPtr)
				r := b.impl.CreateZExt(c, runeTy.ll, "")
				val := b.aggregateValue(retTy, prog.BoolVal(true).impl, pos, r)
				b.Jump(mergeBlk)
				return val
			default: // utf8Blk
				val := b.InlineCall(fn, iter)
				b.Jump(mergeBlk)
				return val
			}
		})
		b.SetBlockEx(mergeBlk, AtEnd, false)
		b.blk.last = mergeBlk.last
		return phi.Expr
	}
	prog := b.Prog
	ktyp := prog.Type(typ.raw.Type.Underlying().(*types.Map).Key(), InGo)
	vtyp := prog.Type(typ.raw.Type.Underlying().(*types.Map).Elem(), InGo)
	rets := b.InlineCall(b.Pkg.rtFunc("MapIterNext"), iter)
	ok := b.impl.CreateExtractValue(rets.impl, 0, "")
	t := prog.Struct(prog.Bool(), ktyp, vtyp)
	blks := b.Func.MakeBlocks(3)
	b.If(Expr{ok, prog.Bool()}, blks[0], blks[1])
	b.SetBlockEx(blks[2], AtEnd, false)
	phi := b.Phi(t)
	phi.AddIncoming(b, blks[:2], func(i int, blk BasicBlock) Expr {
		b.SetBlockEx(blk, AtEnd, false)
		if i == 0 {
			k := b.impl.CreateExtractValue(rets.impl, 1, "")
			v := b.impl.CreateExtractValue(rets.impl, 2, "")
			valTrue := b.aggregateValue(t, prog.BoolVal(true).impl,
				llvm.CreateLoad(b.impl, ktyp.ll, k),
				llvm.CreateLoad(b.impl, vtyp.ll, v))
			b.Jump(blks[2])
			return valTrue
		}
		valFalse := b.aggregateValue(t, prog.BoolVal(false).impl,
			llvm.ConstNull(ktyp.ll),
			llvm.ConstNull(vtyp.ll))
		b.Jump(blks[2])
		return valFalse
	})
	b.SetBlockEx(blks[2], AtEnd, false)
	b.blk.last = blks[2].last
	return phi.Expr
}

// The MakeChan instruction creates a new channel object and yields a
// value of kind chan.
//
// Type() returns a (possibly named) *types.Chan.
//
// Pos() returns the ast.CallExpr.Lparen for the make(chan) that
// created it.
//
// Example printed form:
//
//	t0 = make chan int 0
//	t0 = make IntChan 0
//
//	type MakeChan struct {
//		register
//		Size Value // int; size of buffer; zero => synchronous.
//	}
func (b Builder) MakeChan(t Type, size Expr) (ret Expr) {
	dbgInstrf("MakeChan %v, %v\n", t.RawType(), size.impl)
	prog := b.Prog
	eltSize := prog.IntVal(prog.SizeOf(prog.Elem(t)), prog.Int())
	fn := "NewChan"
	if prog.SizeOf(size.Type) > prog.SizeOf(prog.Int()) {
		fn = "NewChan64"
		size = b.fitInt64(size)
	} else {
		size = b.FitIntSize(size)
	}
	ret.Type = t
	ret.impl = b.InlineCall(b.Pkg.rtFunc(fn), eltSize, size).impl
	return
}

// The Send instruction sends X on channel Chan.
//
// Pos() returns the ast.SendStmt.Arrow, if explicit in the source.
//
// Example printed form:
//
//	send t0 <- t1
func (b Builder) Send(ch Expr, x Expr) (ret Expr) {
	dbgInstrf("Send %v, %v\n", ch.impl, x.impl)
	prog := b.Prog
	eltSize := prog.IntVal(prog.SizeOf(prog.Elem(ch.Type)), prog.Int())
	sp := b.StackSave()
	ret = b.InlineCall(b.Pkg.rtFunc("ChanSend"), ch, b.toPtr(x), eltSize)
	b.StackRestore(sp)
	return
}

func (b Builder) toPtr(x Expr) Expr {
	typ := x.Type
	vtyp := b.Prog.VoidPtr()
	vptr := b.Alloc(typ, false)
	b.Store(vptr, x)
	return Expr{vptr.impl, vtyp}
}

func (b Builder) Recv(ch Expr, commaOk bool) (ret Expr) {
	dbgInstrf("Recv %v, %v\n", ch.impl, commaOk)
	prog := b.Prog
	eltSize := prog.IntVal(prog.SizeOf(prog.Elem(ch.Type)), prog.Int())
	etyp := prog.Elem(ch.Type)
	sp := b.StackSave()
	ptr := b.Alloc(etyp, false)
	ok := b.InlineCall(b.Pkg.rtFunc("ChanRecv"), ch, ptr, eltSize)
	// The receive buffer becomes invalid at StackRestore. Keep its value load
	// from being sunk past that lifetime boundary by a target backend.
	val := b.Load(ptr)
	if prog.SizeOf(etyp) != 0 { // Zero-sized Load returns a constant, not an instruction.
		val.SetVolatile(true)
	}
	b.StackRestore(sp)
	if commaOk {
		t := prog.Struct(etyp, prog.Bool())
		return b.aggregateValue(t, val.impl, ok.impl)
	} else {
		return val
	}
}

type SelectState struct {
	Chan  Expr // channel to use (for send or receive)
	Value Expr // value to send (for send)
	Send  bool // direction of case (SendOnly or RecvOnly)
}

// The Select instruction tests whether (or blocks until) one
// of the specified sent or received states is entered.
//
// Let n be the number of States for which Dir==RECV and T_i (0<=i<n)
// be the element type of each such state's Chan.
// Select returns an n+2-tuple
//
//	(index int, recvOk bool, r_0 T_0, ... r_n-1 T_n-1)
//
// The tuple's components, described below, must be accessed via the
// Extract instruction.
//
// If Blocking, select waits until exactly one state holds, i.e. a
// channel becomes ready for the designated operation of sending or
// receiving; select chooses one among the ready states
// pseudorandomly, performs the send or receive operation, and sets
// 'index' to the index of the chosen channel.
//
// If !Blocking, select doesn't block if no states hold; instead it
// returns immediately with index equal to -1.
//
// If the chosen channel was used for a receive, the r_i component is
// set to the received value, where i is the index of that state among
// all n receive states; otherwise r_i has the zero value of type T_i.
// Note that the receive index i is not the same as the state
// index index.
//
// The second component of the triple, recvOk, is a boolean whose value
// is true iff the selected operation was a receive and the receive
// successfully yielded a value.
//
// Pos() returns the ast.SelectStmt.Select.
//
// Example printed form:
//
//	t3 = select nonblocking [<-t0, t1<-t2]
//	t4 = select blocking []
func (b Builder) Select(states []*SelectState, blocking bool) (ret Expr) {
	sp := b.StackSave()
	ops := make([]Expr, len(states))
	for i, s := range states {
		ops[i] = b.chanOp(s)
	}
	var fn Expr
	if blocking {
		fn = b.Pkg.rtFunc("Select")
	} else {
		fn = b.Pkg.rtFunc("TrySelect")
	}
	prog := b.Prog
	tSlice := lastParamType(prog, fn)
	slice := b.selectOpsSlice(tSlice, ops)
	ret = b.Call(fn, slice)
	chosen := b.impl.CreateExtractValue(ret.impl, 0, "")
	recvOK := b.impl.CreateExtractValue(ret.impl, 1, "")
	if !blocking {
		// runtime.TrySelect returns (isel, recvOK, tryOK). recvOK is only meaningful
		// for receives; selection success is reported by tryOK.
		tryOK := b.impl.CreateExtractValue(ret.impl, 2, "")
		chosen = llvm.CreateSelect(b.impl, tryOK, chosen, prog.Val(-1).impl)
	}
	results := []llvm.Value{chosen, recvOK}
	typs := []Type{prog.Int(), prog.Bool()}
	for i, s := range states {
		if !s.Send {
			etyp := b.Prog.Elem(s.Chan.Type)
			// The receive buffer was allocated after StackSave and becomes invalid
			// at StackRestore. Keep its load from being sunk past that boundary.
			typs = append(typs, etyp)
			r := b.Load(Expr{b.impl.CreateExtractValue(ops[i].impl, 1, ""), prog.Pointer(etyp)})
			if prog.SizeOf(etyp) != 0 { // Zero-sized Load returns a constant.
				r.SetVolatile(true)
			}
			results = append(results, r.impl)
		}
	}
	b.StackRestore(sp)
	return b.aggregateValue(b.Prog.Struct(typs...), results...)
}

func (b Builder) selectOpsSlice(t Type, ops []Expr) Expr {
	prog := b.Prog
	telem := prog.Index(t)
	size := SizeOf(prog, telem, int64(len(ops)))
	opPtr := Expr{b.Alloca(size).impl, prog.Pointer(telem)}
	for i, op := range ops {
		b.Store(b.Advance(opPtr, prog.Val(i)), op)
	}
	n := llvm.ConstInt(prog.tyInt(), uint64(len(ops)), false)
	return b.unsafeSlice(opPtr, n, n)
}

func lastParamType(prog Program, fn Expr) Type {
	params := fn.raw.Type.(*types.Signature).Params()
	return prog.rawType(params.At(params.Len() - 1).Type())
}

func (b Builder) chanOp(s *SelectState) Expr {
	prog := b.Prog
	var val Expr
	var size Expr
	if s.Send {
		val = b.toPtr(s.Value)
		size = prog.IntVal(prog.SizeOf(s.Value.Type), prog.Int32())
	} else {
		etyp := prog.Elem(s.Chan.Type)
		val = b.Alloc(etyp, false)
		size = prog.IntVal(prog.SizeOf(etyp), prog.Int32())
	}
	send := prog.BoolVal(s.Send)
	typ := b.Prog.rtType("ChanOp")
	return b.aggregateValue(typ, s.Chan.impl, val.impl, size.impl, send.impl)
}

// -----------------------------------------------------------------------------
