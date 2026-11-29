/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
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

package cl

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/xgo-dev/llgo/internal/locality"
	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

// isStrictlyPointerFreeGlobalType reports whether t is a concrete Go type that
// cannot contain any GC pointer. Unlike heap AllocAtomicZ, this conservative v1
// predicate also excludes uintptr so low-level runtime/atomic slots that may
// hold converted addresses remain in scanned BSS.
func isStrictlyPointerFreeGlobalType(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Basic:
		switch u.Kind() {
		case types.Bool,
			types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
			types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64,
			types.Float32, types.Float64,
			types.Complex64, types.Complex128:
			return true
		default:
			return false
		}
	case *types.Array:
		return u.Len() == 0 || isStrictlyPointerFreeGlobalType(u.Elem())
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if !isStrictlyPointerFreeGlobalType(u.Field(i).Type()) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// isStrictlyPointerFreeAddrOrSlice reports whether t is a pointer (*T) or slice
// ([]T) whose element type T is strictly pointer-free.
func isStrictlyPointerFreeAddrOrSlice(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Pointer:
		return isStrictlyPointerFreeGlobalType(u.Elem())
	case *types.Slice:
		return isStrictlyPointerFreeGlobalType(u.Elem())
	default:
		return false
	}
}

func isUnsafePointerType(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := types.Unalias(t).Underlying().(*types.Basic)
	return ok && b.Kind() == types.UnsafePointer
}

func isStrictlyPointerFreePtr(t types.Type) bool {
	if t == nil {
		return false
	}
	ptr, ok := types.Unalias(t).Underlying().(*types.Pointer)
	return ok && isStrictlyPointerFreeGlobalType(ptr.Elem())
}

func isStructPtr(t types.Type) (*types.Struct, bool) {
	if t == nil {
		return nil, false
	}
	ptr, ok := types.Unalias(t).Underlying().(*types.Pointer)
	if !ok {
		return nil, false
	}
	st, ok := types.Unalias(ptr.Elem()).Underlying().(*types.Struct)
	return st, ok
}

const maxNoPtrVerifyDepth = 16

type noPtrParamKey struct {
	fn  *ssa.Function
	idx int
}

type noPtrFieldKey struct {
	fn       *ssa.Function
	idx      int
	fieldIdx int
}

type noPtrCtorResult struct {
	fieldIdx int
	ok       bool
}

// noPtrBSSVerifier proves, across both same-package and cross-package static
// Go callees, that a pointer/slice derived from a strictly pointer-free global
// can never be used to write a GC pointer or escape to unverified code.
//
// Any callee without an inspectable SSA body (except explicit scalar-only
// atomic intrinsics on strictly pointer-free *T), any recursion cycle, any
// dynamic/interface/reflect/C call, and any unsafe.Pointer conversion outside
// the scoped immediate reinterpret to a strictly pointer-free scalar pointer
// (*uint32, etc.) fails closed (returns false).
type noPtrBSSVerifier struct {
	ctx *context

	paramMemo   map[noPtrParamKey]bool
	paramActive map[noPtrParamKey]bool

	fieldMemo   map[noPtrFieldKey]bool
	fieldActive map[noPtrFieldKey]bool

	ctorMemo   map[noPtrParamKey]noPtrCtorResult
	ctorActive map[noPtrParamKey]bool
}

func newNoPtrBSSVerifier(ctx *context) *noPtrBSSVerifier {
	return &noPtrBSSVerifier{
		ctx:         ctx,
		paramMemo:   make(map[noPtrParamKey]bool),
		paramActive: make(map[noPtrParamKey]bool),
		fieldMemo:   make(map[noPtrFieldKey]bool),
		fieldActive: make(map[noPtrFieldKey]bool),
		ctorMemo:    make(map[noPtrParamKey]noPtrCtorResult),
		ctorActive:  make(map[noPtrParamKey]bool),
	}
}

func (v *noPtrBSSVerifier) isSafeScalarAtomicCallee(callee *ssa.Function, argIdx int, argType types.Type) bool {
	if callee == nil || argIdx != 0 || callee.Signature == nil || callee.Signature.Recv() != nil {
		return false
	}
	if !isStrictlyPointerFreePtr(v.ctx.patchType(argType)) {
		return false
	}
	sigParams := callee.Signature.Params()
	if sigParams == nil || argIdx >= sigParams.Len() || !isStrictlyPointerFreePtr(v.ctx.patchType(sigParams.At(argIdx).Type())) {
		return false
	}
	_, fname, ftype := v.ctx.funcName(callee)
	if ftype == llgoInstr {
		switch fname {
		case "atomicLoad", "atomicStore", "atomicXchg", "atomicCmpXchg", "atomicCmpXchgOK",
			"atomicAdd", "atomicAddReturnNew", "atomicSub", "atomicAnd", "atomicNand",
			"atomicOr", "atomicXor", "atomicMax", "atomicMin", "atomicUMax", "atomicUMin":
			return true
		}
		return false
	}
	// Standalone cl unit tests without runtime/_patch/sync/atomic preloaded see
	// bodyless sync/atomic declarations directly. Whitelist only the scalar
	// integer variants (never Pointer or Uintptr).
	if callee.Pkg != nil && callee.Pkg.Pkg != nil && callee.Pkg.Pkg.Path() == "sync/atomic" && len(callee.Blocks) == 0 {
		switch callee.Name() {
		case "LoadInt32", "LoadUint32", "LoadInt64", "LoadUint64",
			"StoreInt32", "StoreUint32", "StoreInt64", "StoreUint64",
			"AddInt32", "AddUint32", "AddInt64", "AddUint64",
			"SwapInt32", "SwapUint32", "SwapInt64", "SwapUint64",
			"CompareAndSwapInt32", "CompareAndSwapUint32", "CompareAndSwapInt64", "CompareAndSwapUint64",
			"AndInt32", "AndUint32", "AndInt64", "AndUint64",
			"OrInt32", "OrUint32", "OrInt64", "OrUint64":
			return true
		}
	}
	return false
}

func (p *context) resolveNonRedirectedGoCallee(callee *ssa.Function) *ssa.Function {
	if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg == nil {
		return nil
	}
	path := llssa.PathOf(callee.Pkg.Pkg)
	if path == "unsafe" || path == "reflect" || path == "C" || path == "runtime/cgo" {
		return nil
	}
	if _, _, ftype := p.funcName(callee); ftype != goFunc {
		return nil
	}
	// If this package has an LLGo runtime/stdlib patch, resolve functions AND
	// methods through patch.Alt so we never inspect an overridden unpatched body.
	if patch, ok := p.patches[path]; ok && patch.Alt != nil && patch.Alt != callee.Pkg {
		if resolved := resolveCoroV2InPatchedPkg(callee.Prog, patch, callee); resolved != nil {
			callee = resolved
		}
	}
	if callee.Pkg == nil || callee.Pkg.Pkg == nil || len(callee.Blocks) == 0 {
		return nil
	}
	// Fail closed if the callee is redirected by a forward or reverse //go:linkname.
	if callee.Parent() == nil && p.prog != nil {
		orgName := funcName(callee.Pkg.Pkg, callee, false)
		if target, ok := p.prog.Linkname(orgName); ok && target != orgName {
			return nil
		}
		if p.prog.HasLinknameTarget(orgName) {
			return nil
		}
	}
	return callee
}

func (v *noPtrBSSVerifier) verifyParam(callee *ssa.Function, argIdx int, argType types.Type, depth int) bool {
	if depth > maxNoPtrVerifyDepth || callee == nil {
		return false
	}
	if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(argType)) {
		return false
	}
	if v.isSafeScalarAtomicCallee(callee, argIdx, argType) {
		return true
	}
	resolved := v.ctx.resolveNonRedirectedGoCallee(callee)
	if resolved == nil || argIdx < 0 || argIdx >= len(resolved.Params) {
		return false
	}
	if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(resolved.Params[argIdx].Type())) {
		return false
	}
	key := noPtrParamKey{fn: resolved, idx: argIdx}
	if res, ok := v.paramMemo[key]; ok {
		return res
	}
	if v.paramActive[key] {
		// Pessimistic on recursion cycles: never cache a tentative false for
		// another caller, just fail closed on the cycle.
		return false
	}
	v.paramActive[key] = true
	res := v.checkFunctionUses(resolved, map[ssa.Value]bool{resolved.Params[argIdx]: true}, nil, false, depth+1)
	delete(v.paramActive, key)
	v.paramMemo[key] = res
	return res
}

func (v *noPtrBSSVerifier) verifyParamField(callee *ssa.Function, argIdx, fieldIdx int, depth int) bool {
	if depth > maxNoPtrVerifyDepth || callee == nil {
		return false
	}
	resolved := v.ctx.resolveNonRedirectedGoCallee(callee)
	if resolved == nil || argIdx < 0 || argIdx >= len(resolved.Params) {
		return false
	}
	st, ok := isStructPtr(v.ctx.patchType(resolved.Params[argIdx].Type()))
	if !ok || fieldIdx < 0 || fieldIdx >= st.NumFields() {
		return false
	}
	if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(st.Field(fieldIdx).Type())) {
		return false
	}
	key := noPtrFieldKey{fn: resolved, idx: argIdx, fieldIdx: fieldIdx}
	if res, ok := v.fieldMemo[key]; ok {
		return res
	}
	if v.fieldActive[key] {
		return false
	}
	v.fieldActive[key] = true
	res := v.checkFunctionUses(resolved, nil, map[ssa.Value]int{resolved.Params[argIdx]: fieldIdx}, false, depth+1)
	delete(v.fieldActive, key)
	v.fieldMemo[key] = res
	return res
}

// verifyConstructor checks whether callee stores argIdx into one field of a
// fresh local wrapper struct *S, never escapes either argIdx or the wrapper
// anywhere else, and returns only that wrapper struct pointer (e.g.
// crypto/internal/entropy/v1.0.0.newSource).
func (v *noPtrBSSVerifier) verifyConstructor(callee *ssa.Function, argIdx int, argType types.Type, depth int) (int, bool) {
	if depth > maxNoPtrVerifyDepth || callee == nil {
		return -1, false
	}
	if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(argType)) {
		return -1, false
	}
	resolved := v.ctx.resolveNonRedirectedGoCallee(callee)
	if resolved == nil || argIdx < 0 || argIdx >= len(resolved.Params) {
		return -1, false
	}
	if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(resolved.Params[argIdx].Type())) {
		return -1, false
	}
	if resolved.Signature.Results().Len() != 1 {
		return -1, false
	}
	if _, ok := isStructPtr(v.ctx.patchType(resolved.Signature.Results().At(0).Type())); !ok {
		return -1, false
	}
	key := noPtrParamKey{fn: resolved, idx: argIdx}
	if res, ok := v.ctorMemo[key]; ok {
		return res.fieldIdx, res.ok
	}
	if v.ctorActive[key] {
		return -1, false
	}
	v.ctorActive[key] = true
	fIdx, ok := v.checkConstructorUses(resolved, resolved.Params[argIdx], depth+1)
	delete(v.ctorActive, key)
	v.ctorMemo[key] = noPtrCtorResult{fieldIdx: fIdx, ok: ok}
	return fIdx, ok
}

// isScopedSafeScalarUnsafeConvert reports whether conv is a conversion from a
// strictly pointer-free pointer (*T) to unsafe.Pointer whose ONLY non-debug
// uses are immediate conversions to strictly pointer-free scalar pointers (*U),
// such as (*uint32)(unsafe.Pointer(&memory[idx])) in entropy.touchMemory.
func (v *noPtrBSSVerifier) isScopedSafeScalarUnsafeConvert(conv *ssa.Convert) ([]*ssa.Convert, bool) {
	if conv == nil {
		return nil, false
	}
	if !isStrictlyPointerFreePtr(v.ctx.patchType(conv.X.Type())) {
		return nil, false
	}
	if !isUnsafePointerType(v.ctx.patchType(conv.Type())) {
		return nil, false
	}
	refs, ok := nonDebugReferrers(conv)
	if !ok || len(refs) == 0 {
		return nil, false
	}
	out := make([]*ssa.Convert, 0, len(refs))
	for _, ref := range refs {
		c2, ok := ref.(*ssa.Convert)
		if !ok || c2.X != conv {
			return nil, false
		}
		if !isStrictlyPointerFreePtr(v.ctx.patchType(c2.Type())) {
			return nil, false
		}
		out = append(out, c2)
	}
	return out, true
}

// nonTrackedFieldAddrSafe verifies that a FieldAddr accessing an unrelated
// field of a tracked wrapper struct is only ever used for direct typed loads
// and stores (never converted to unsafe.Pointer or escaped for pointer math).
func nonTrackedFieldAddrSafe(fa *ssa.FieldAddr) bool {
	refs, ok := nonDebugReferrers(fa)
	if !ok {
		return false
	}
	for _, ref := range refs {
		switch ins := ref.(type) {
		case *ssa.UnOp:
			if ins.Op != token.MUL {
				return false
			}
		case *ssa.Store:
			if ins.Addr != fa || ins.Val == fa {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (v *noPtrBSSVerifier) checkFunctionUses(
	fn *ssa.Function,
	initDerived map[ssa.Value]bool,
	initWrapper map[ssa.Value]int,
	allowReturnWrapper bool,
	depth int,
) bool {
	_, ok := v.analyzeFunctionUses(fn, initDerived, initWrapper, allowReturnWrapper, depth)
	return ok
}

func (v *noPtrBSSVerifier) checkConstructorUses(fn *ssa.Function, param ssa.Value, depth int) (int, bool) {
	fIdx, ok := v.analyzeFunctionUses(fn, map[ssa.Value]bool{param: true}, nil, true, depth)
	if !ok || fIdx < 0 {
		return -1, false
	}
	return fIdx, true
}

// analyzeFunctionUses propagates tracked direct pointers/slices (derived) and
// tracked non-escaping wrapper structs (wrapperField) to a fixpoint inside fn,
// then validates every instruction touching any tracked value. When
// allowReturnWrapper is true, returns the single wrapper field index returned
// by fn (or -1 if none).
func (v *noPtrBSSVerifier) analyzeFunctionUses(
	fn *ssa.Function,
	initDerived map[ssa.Value]bool,
	initWrapper map[ssa.Value]int,
	allowReturnWrapper bool,
	depth int,
) (int, bool) {
	derived := make(map[ssa.Value]bool, len(initDerived))
	for val := range initDerived {
		derived[val] = true
	}
	scopedUnsafe := make(map[ssa.Value]bool)
	wrapperField := make(map[ssa.Value]int, len(initWrapper))
	for val, fIdx := range initWrapper {
		wrapperField[val] = fIdx
	}
	wrapperAlloc := make(map[ssa.Value]bool)
	wrapperFieldAddr := make(map[ssa.Value]ssa.Value) // FieldAddr -> owner wrapper
	ctorCallOK := make(map[*ssa.Call]bool)

	addWrapper := func(w ssa.Value, fIdx int, freshAlloc bool) bool {
		if existing, ok := wrapperField[w]; ok {
			if existing != fIdx {
				return false
			}
			if freshAlloc {
				wrapperAlloc[w] = true
			}
			return true
		}
		wrapperField[w] = fIdx
		if freshAlloc {
			wrapperAlloc[w] = true
		}
		return true
	}

	changed := true
	for changed {
		changed = false
		for _, blk := range fn.Blocks {
			for _, instr := range blk.Instrs {
				switch ins := instr.(type) {
				case *ssa.FieldAddr:
					if derived[ins.X] && !derived[ins] {
						if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(ins.Type())) {
							return -1, false
						}
						derived[ins] = true
						changed = true
					}
					if fIdx, ok := wrapperField[ins.X]; ok && ins.Field == fIdx {
						if _, seen := wrapperFieldAddr[ins]; !seen {
							wrapperFieldAddr[ins] = ins.X
							changed = true
						}
					}
				case *ssa.IndexAddr:
					if derived[ins.X] && !derived[ins] {
						if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(ins.Type())) {
							return -1, false
						}
						derived[ins] = true
						changed = true
					}
				case *ssa.Slice:
					if derived[ins.X] && !derived[ins] {
						if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(ins.Type())) {
							return -1, false
						}
						derived[ins] = true
						changed = true
					}
				case *ssa.Convert:
					if derived[ins.X] && !scopedUnsafe[ins] && !derived[ins] {
						targets, ok := v.isScopedSafeScalarUnsafeConvert(ins)
						if ok {
							scopedUnsafe[ins] = true
							for _, c2 := range targets {
								if !derived[c2] {
									derived[c2] = true
								}
							}
							changed = true
						}
					}
				case *ssa.Store:
					// Local wrapper struct initialization: `w := new(S); w.f = derived`.
					if derived[ins.Val] {
						if fa, ok := ins.Addr.(*ssa.FieldAddr); ok {
							if alloc, ok := fa.X.(*ssa.Alloc); ok {
								if _, isSt := isStructPtr(v.ctx.patchType(alloc.Type())); isSt {
									if _, existed := wrapperField[alloc]; !existed {
										if !addWrapper(alloc, fa.Field, true) {
											return -1, false
										}
										wrapperFieldAddr[fa] = alloc
										changed = true
									} else if wrapperField[alloc] == fa.Field {
										if _, seen := wrapperFieldAddr[fa]; !seen {
											wrapperFieldAddr[fa] = alloc
											changed = true
										}
									} else {
										return -1, false
									}
								}
							}
						}
					}
				case *ssa.UnOp:
					// Loading the tracked pointer field out of a wrapper struct: `p := w.f`.
					if ins.Op == token.MUL {
						if _, ok := wrapperFieldAddr[ins.X]; ok && !derived[ins] {
							if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(ins.Type())) {
								return -1, false
							}
							derived[ins] = true
							changed = true
						}
					}
				case *ssa.Call:
					// Check constructor helper returning a local wrapper struct holding a
					// derived argument (e.g. `s := newSource(memory)`).
					if !ctorCallOK[ins] && !ins.Call.IsInvoke() && !derived[ins.Call.Value] {
						callee := ins.Call.StaticCallee()
						if callee != nil {
							var derivedArgs []int
							for i, arg := range ins.Call.Args {
								if derived[arg] {
									derivedArgs = append(derivedArgs, i)
								}
							}
							if len(derivedArgs) == 1 && !v.verifyParam(callee, derivedArgs[0], ins.Call.Args[derivedArgs[0]].Type(), depth) {
								if fIdx, ok := v.verifyConstructor(callee, derivedArgs[0], ins.Call.Args[derivedArgs[0]].Type(), depth); ok {
									if !addWrapper(ins, fIdx, true) {
										return -1, false
									}
									ctorCallOK[ins] = true
									changed = true
								}
							}
						}
					}
				case *ssa.Phi:
					for _, edge := range ins.Edges {
						if derived[edge] && !derived[ins] {
							if !isStrictlyPointerFreeAddrOrSlice(v.ctx.patchType(ins.Type())) {
								return -1, false
							}
							derived[ins] = true
							changed = true
							break
						}
						if fIdx, ok := wrapperField[edge]; ok {
							if _, seen := wrapperField[ins]; !seen {
								if !addWrapper(ins, fIdx, false) {
									return -1, false
								}
								changed = true
								break
							} else if wrapperField[ins] != fIdx {
								return -1, false
							}
						}
					}
				}
			}
		}
	}

	returnedWrapperField := -1
	var ops []*ssa.Value
	for _, blk := range fn.Blocks {
		for _, instr := range blk.Instrs {
			ops = instr.Operands(ops[:0])
			usesDerived := false
			usesScopedUnsafe := false
			usesWrapper := false
			usesWrapperFieldAddr := false
			for _, op := range ops {
				if op == nil || *op == nil {
					continue
				}
				val := *op
				if derived[val] {
					usesDerived = true
				}
				if scopedUnsafe[val] {
					usesScopedUnsafe = true
				}
				if _, ok := wrapperField[val]; ok {
					usesWrapper = true
				}
				if _, ok := wrapperFieldAddr[val]; ok {
					usesWrapperFieldAddr = true
				}
			}
			if !usesDerived && !usesScopedUnsafe && !usesWrapper && !usesWrapperFieldAddr {
				continue
			}

			switch ins := instr.(type) {
			case *ssa.DebugRef:
				// Debug metadata only.
			case *ssa.FieldAddr:
				if usesScopedUnsafe || usesWrapperFieldAddr {
					return -1, false
				}
				if usesWrapper {
					fIdx, ok := wrapperField[ins.X]
					if !ok {
						return -1, false
					}
					if ins.Field != fIdx && !nonTrackedFieldAddrSafe(ins) {
						return -1, false
					}
				}
			case *ssa.IndexAddr, *ssa.Slice, *ssa.Phi:
				if usesScopedUnsafe || usesWrapperFieldAddr {
					return -1, false
				}
				if usesWrapper {
					if _, isPhi := ins.(*ssa.Phi); !isPhi {
						return -1, false
					}
				}
			case *ssa.Convert:
				if usesWrapper || usesWrapperFieldAddr {
					return -1, false
				}
				// Allowed ONLY for the verified two-step scalar reinterpret:
				// 1) ins is in scopedUnsafe (step 1: *T -> unsafe.Pointer)
				// 2) ins.X is in scopedUnsafe and ins is in derived (step 2: unsafe.Pointer -> *U)
				if !scopedUnsafe[ins] && !(scopedUnsafe[ins.X] && derived[ins]) {
					return -1, false
				}
			case *ssa.UnOp:
				if ins.Op != token.MUL || usesScopedUnsafe || usesWrapper {
					return -1, false
				}
			case *ssa.Store:
				if usesScopedUnsafe || usesWrapper {
					return -1, false
				}
				if usesWrapperFieldAddr {
					// Storing into &w.field is allowed only when initializing the
					// tracked field with a derived value (never escaping &w.field).
					if _, isTarget := wrapperFieldAddr[ins.Addr]; !isTarget || !derived[ins.Val] {
						return -1, false
					}
					if _, isValFA := wrapperFieldAddr[ins.Val]; isValFA {
						return -1, false
					}
				} else if derived[ins.Val] {
					return -1, false
				} else if derived[ins.Addr] && !isStrictlyPointerFreeGlobalType(v.ctx.patchType(ins.Val.Type())) {
					return -1, false
				}
			case *ssa.BinOp:
				if (ins.Op != token.EQL && ins.Op != token.NEQ) || usesScopedUnsafe || usesWrapperFieldAddr {
					return -1, false
				}
			case *ssa.Return:
				if !allowReturnWrapper || usesDerived || usesScopedUnsafe || usesWrapperFieldAddr || len(ins.Results) != 1 {
					return -1, false
				}
				fIdx, ok := wrapperField[ins.Results[0]]
				if !ok || !wrapperAlloc[ins.Results[0]] {
					return -1, false
				}
				if returnedWrapperField >= 0 && returnedWrapperField != fIdx {
					return -1, false
				}
				returnedWrapperField = fIdx
			case *ssa.Call:
				if usesScopedUnsafe || usesWrapperFieldAddr {
					return -1, false
				}
				if ctorCallOK[ins] {
					// Already verified as a constructor returning a tracked wrapper.
					if usesWrapper {
						return -1, false
					}
					continue
				}
				if !v.checkCallCommon(&ins.Call, derived, wrapperField, depth) {
					return -1, false
				}
			case *ssa.Defer:
				if usesScopedUnsafe || usesWrapperFieldAddr {
					return -1, false
				}
				if !v.checkCallCommon(&ins.Call, derived, wrapperField, depth) {
					return -1, false
				}
			case *ssa.Go:
				if usesScopedUnsafe || usesWrapperFieldAddr {
					return -1, false
				}
				if !v.checkCallCommon(&ins.Call, derived, wrapperField, depth) {
					return -1, false
				}
			default:
				return -1, false
			}
		}
	}

	return returnedWrapperField, true
}

func (v *noPtrBSSVerifier) checkCallCommon(
	call *ssa.CallCommon,
	derived map[ssa.Value]bool,
	wrapperField map[ssa.Value]int,
	depth int,
) bool {
	if call.IsInvoke() {
		return false
	}
	if derived[call.Value] {
		return false
	}
	if _, ok := wrapperField[call.Value]; ok {
		return false
	}
	if bi, ok := call.Value.(*ssa.Builtin); ok {
		for _, arg := range call.Args {
			if _, isWrap := wrapperField[arg]; isWrap {
				return false
			}
		}
		switch bi.Name() {
		case "len", "cap", "copy", "clear":
			return true
		default:
			return false
		}
	}
	callee := call.StaticCallee()
	if callee == nil {
		return false
	}
	for i, arg := range call.Args {
		if derived[arg] {
			if !v.verifyParam(callee, i, arg.Type(), depth) {
				return false
			}
		}
		if fIdx, ok := wrapperField[arg]; ok {
			if !v.verifyParamField(callee, i, fIdx, depth) {
				return false
			}
		}
	}
	return true
}

// collectCoroV2UnsafeGlobalAddrs scans all functions in pkg and marks any
// package-owned global whose address (or derived interior pointer/slice) escapes
// or is passed to any callee (same-package or cross-package) that cannot be
// verified free of GC-pointer writes and unsafe escapes.
func (p *context) collectCoroV2UnsafeGlobalAddrs(pkg *ssa.Package) {
	p.coroV2UnsafeGlobals = nil
	if !p.prog.CoroV2DarwinNoPtrBSS() || pkg == nil {
		return
	}
	if p.state != pkgNormal {
		return
	}

	byName := make(map[string]*ssa.Global)
	for _, member := range pkg.Members {
		if g, ok := member.(*ssa.Global); ok && g.Pkg == pkg {
			byName[g.Name()] = g
		}
	}
	if len(byName) == 0 {
		return
	}

	unsafeGlobals := make(map[*ssa.Global]bool)

	// Conservatively mark globals referenced inside generic function/method ASTs,
	// whose uninstantiated SSA bodies may not appear in pkg.Members.
	for _, file := range p.files {
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			isGeneric := fd.Type != nil && fd.Type.TypeParams != nil && len(fd.Type.TypeParams.List) > 0
			if !isGeneric && fd.Recv != nil {
				for _, f := range fd.Recv.List {
					rt := f.Type
					if star, ok := rt.(*ast.StarExpr); ok {
						rt = star.X
					}
					switch rt.(type) {
					case *ast.IndexExpr, *ast.IndexListExpr:
						isGeneric = true
					}
				}
			}
			if !isGeneric {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if g, found := byName[id.Name]; found {
						unsafeGlobals[g] = true
					}
				}
				return true
			})
		}
	}

	// Gather all SSA functions belonging to pkg (package functions, type methods,
	// and nested anonymous functions).
	seenFn := make(map[*ssa.Function]bool)
	var funcs []*ssa.Function
	var addFn func(fn *ssa.Function)
	addFn = func(fn *ssa.Function) {
		if fn == nil || seenFn[fn] || fn.Pkg != pkg {
			return
		}
		seenFn[fn] = true
		funcs = append(funcs, fn)
		for _, anon := range fn.AnonFuncs {
			addFn(anon)
		}
	}
	for _, member := range pkg.Members {
		switch m := member.(type) {
		case *ssa.Function:
			addFn(m)
		case *ssa.Type:
			if p.goProg == nil {
				continue
			}
			tn, ok := m.Object().(*types.TypeName)
			if !ok || tn.IsAlias() {
				continue
			}
			for _, typ := range []types.Type{tn.Type(), types.NewPointer(tn.Type())} {
				mset := p.goProg.MethodSets.MethodSet(typ)
				for i, n := 0, mset.Len(); i < n; i++ {
					if mfn := p.goProg.MethodValue(mset.At(i)); mfn != nil {
						addFn(mfn)
					}
				}
			}
		}
	}

	verifier := newNoPtrBSSVerifier(p)
	var ops []*ssa.Value
	for _, fn := range funcs {
		if len(fn.Blocks) == 0 {
			continue
		}
		usedGlobals := make(map[*ssa.Global]bool)
		for _, blk := range fn.Blocks {
			for _, instr := range blk.Instrs {
				ops = instr.Operands(ops[:0])
				for _, op := range ops {
					if op != nil {
						if g, ok := (*op).(*ssa.Global); ok && g.Pkg == pkg && !unsafeGlobals[g] {
							usedGlobals[g] = true
						}
					}
				}
			}
		}
		for g := range usedGlobals {
			if !verifier.checkFunctionUses(fn, map[ssa.Value]bool{g: true}, nil, false, 0) {
				unsafeGlobals[g] = true
			}
		}
	}

	p.coroV2UnsafeGlobals = unsafeGlobals
}

// coroV2NoPtrBSSPlacement reports whether gbl is eligible for placement in
// Mach-O __DATA,__llgo_noptrbss,zerofill on Darwin arm64 native CoroV2 builds,
// along with the minimum alignment to preserve Go's noptrbss alignment for
// byte/scalar arrays accessed through typed atomics (e.g. FIPS drbg.memory).
// Only compiler-owned, unexported, non-zero-sized, zero-initialized globals
// with strictly pointer-free Go types, no external/linkname aliases, and
// verified safe intra- and cross-package uses qualify.
func (p *context) coroV2NoPtrBSSPlacement(gbl *ssa.Global, name string, vtype int, define bool, g llssa.Global) (int, bool) {
	if !p.prog.CoroV2DarwinNoPtrBSS() {
		return 0, false
	}
	if p.state != pkgNormal {
		return 0, false
	}
	if !define || vtype != goVar || gbl == nil || gbl.Pkg == nil || gbl.Pkg.Pkg != p.goTyps {
		return 0, false
	}
	if g == nil || g.IsZeroSizedAlias() || g.LLVMValue().IsThreadLocal() {
		return 0, false
	}
	if isCgoCfpvar(gbl.Name()) || isCgoVar(gbl.Name()) || isCgoFuncPtrVar(gbl.Name()) {
		return 0, false
	}
	obj, ok := gbl.Object().(*types.Var)
	if !ok || obj == nil || obj.Exported() {
		return 0, false
	}
	fullName := llssa.FullName(gbl.Pkg.Pkg, gbl.Name())
	if name != fullName {
		return 0, false
	}
	if _, hasLink := p.prog.Linkname(fullName); hasLink {
		return 0, false
	}
	if p.prog.HasLinknameTarget(fullName) {
		return 0, false
	}
	if info, ok := p.resolveLocality(gbl.Pkg.Pkg, fullName); ok && info.Locality != locality.None {
		return 0, false
	}
	ptr, ok := types.Unalias(p.patchType(gbl.Type())).Underlying().(*types.Pointer)
	if !ok {
		return 0, false
	}
	elem := ptr.Elem()
	if !isStrictlyPointerFreeGlobalType(elem) {
		return 0, false
	}
	size := p.prog.SizeOf(p.type_(elem, llssa.InGo))
	if size == 0 {
		return 0, false
	}
	if p.coroV2UnsafeGlobals[gbl] {
		return 0, false
	}
	minAlign := 0
	switch {
	case size >= 16:
		minAlign = 16
	case size >= 8:
		minAlign = 8
	case size >= 4:
		minAlign = 4
	}
	return minAlign, true
}
