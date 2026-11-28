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

// collectCoroV2UnsafeGlobalAddrs scans all functions in pkg and marks any
// package-owned global whose address (or derived interior pointer/slice) escapes
// to unsafe.Pointer, uintptr, interfaces, stores, returns, dynamic calls, or
// callees that cannot be proved free of unsafe pointer writes.
func (p *context) collectCoroV2UnsafeGlobalAddrs(pkg *ssa.Package) {
	p.coroV2UnsafeGlobals = nil
	if !p.prog.CoroV2DarwinNoPtrBSS() || pkg == nil {
		return
	}
	if p.state != pkgNormal {
		return
	}

	// Collect all globals defined by pkg by name for generic-AST fallback checks.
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

	// Pass 1: compute intra-package parameter safety (fixpoint) so that passing
	// &g to a same-package helper that converts its parameter to unsafe.Pointer
	// or escapes it is caught and rejected.
	type paramKey struct {
		fn  *ssa.Function
		idx int
	}
	unsafeParam := make(map[paramKey]bool)
	isSafeStaticCallee := func(callee *ssa.Function, argIdx int, argType types.Type) bool {
		if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg == nil {
			return false
		}
		if !isStrictlyPointerFreeAddrOrSlice(p.patchType(argType)) {
			return false
		}
		if argIdx < 0 || argIdx >= len(callee.Params) {
			return false
		}
		if !isStrictlyPointerFreeAddrOrSlice(p.patchType(callee.Params[argIdx].Type())) {
			return false
		}
		path := callee.Pkg.Pkg.Path()
		if path == "unsafe" || path == "reflect" || path == "C" {
			return false
		}
		if _, _, ftype := p.funcName(callee); ftype != goFunc {
			return false
		}
		if callee.Pkg == pkg {
			if len(callee.Blocks) == 0 {
				return false
			}
			return !unsafeParam[paramKey{fn: callee, idx: argIdx}]
		}
		return true
	}

	// Helper to check whether all uses of derived values in fn obey the strict
	// no-unsafe-escape rules. Returns true if every use is provably safe.
	checkDerivedSafe := func(fn *ssa.Function, seeds map[ssa.Value]bool) bool {
		derived := make(map[ssa.Value]bool, len(seeds))
		for v := range seeds {
			derived[v] = true
		}
		changed := true
		for changed {
			changed = false
			for _, blk := range fn.Blocks {
				for _, instr := range blk.Instrs {
					switch ins := instr.(type) {
					case *ssa.FieldAddr:
						if derived[ins.X] && !derived[ins] {
							if !isStrictlyPointerFreeAddrOrSlice(p.patchType(ins.Type())) {
								return false
							}
							derived[ins] = true
							changed = true
						}
					case *ssa.IndexAddr:
						if derived[ins.X] && !derived[ins] {
							if !isStrictlyPointerFreeAddrOrSlice(p.patchType(ins.Type())) {
								return false
							}
							derived[ins] = true
							changed = true
						}
					case *ssa.Slice:
						if derived[ins.X] && !derived[ins] {
							if !isStrictlyPointerFreeAddrOrSlice(p.patchType(ins.Type())) {
								return false
							}
							derived[ins] = true
							changed = true
						}
					case *ssa.Phi:
						for _, edge := range ins.Edges {
							if derived[edge] && !derived[ins] {
								if !isStrictlyPointerFreeAddrOrSlice(p.patchType(ins.Type())) {
									return false
								}
								derived[ins] = true
								changed = true
								break
							}
						}
					}
				}
			}
		}

		var ops []*ssa.Value
		for _, blk := range fn.Blocks {
			for _, instr := range blk.Instrs {
				ops = instr.Operands(ops[:0])
				usesDerived := false
				for _, op := range ops {
					if op != nil && *op != nil && derived[*op] {
						usesDerived = true
						break
					}
				}
				if !usesDerived {
					continue
				}
				switch ins := instr.(type) {
				case *ssa.DebugRef, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.Phi:
					// Already validated above.
				case *ssa.UnOp:
					if ins.Op != token.MUL {
						return false
					}
				case *ssa.Store:
					if derived[ins.Val] {
						return false
					}
				case *ssa.BinOp:
					if ins.Op != token.EQL && ins.Op != token.NEQ {
						return false
					}
				case *ssa.Call:
					if !p.checkSafeNoPtrCallCommon(&ins.Call, derived, isSafeStaticCallee) {
						return false
					}
				case *ssa.Defer:
					if !p.checkSafeNoPtrCallCommon(&ins.Call, derived, isSafeStaticCallee) {
						return false
					}
				case *ssa.Go:
					if !p.checkSafeNoPtrCallCommon(&ins.Call, derived, isSafeStaticCallee) {
						return false
					}
				default:
					// Reject Convert (unsafe.Pointer/uintptr), ChangeType, MakeInterface,
					// Return, Send, MapUpdate, MakeClosure, etc.
					return false
				}
			}
		}
		return true
	}

	// Fixpoint over same-package function parameters.
	for changed := true; changed; {
		changed = false
		for _, fn := range funcs {
			if len(fn.Blocks) == 0 {
				continue
			}
			for idx, param := range fn.Params {
				key := paramKey{fn: fn, idx: idx}
				if unsafeParam[key] {
					continue
				}
				if !isStrictlyPointerFreeAddrOrSlice(p.patchType(param.Type())) {
					continue
				}
				if !checkDerivedSafe(fn, map[ssa.Value]bool{param: true}) {
					unsafeParam[key] = true
					changed = true
				}
			}
		}
	}

	// Pass 2: check every package global referenced in any function of pkg.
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
			if !checkDerivedSafe(fn, map[ssa.Value]bool{g: true}) {
				unsafeGlobals[g] = true
			}
		}
	}

	p.coroV2UnsafeGlobals = unsafeGlobals
}

func (p *context) checkSafeNoPtrCallCommon(
	call *ssa.CallCommon,
	derived map[ssa.Value]bool,
	isSafeStaticCallee func(callee *ssa.Function, argIdx int, argType types.Type) bool,
) bool {
	if call.IsInvoke() {
		return false
	}
	if derived[call.Value] {
		return false
	}
	if bi, ok := call.Value.(*ssa.Builtin); ok {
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
			if !isSafeStaticCallee(callee, i, arg.Type()) {
				return false
			}
		}
	}
	return true
}

// coroV2NoPtrBSSPlacement reports whether gbl is eligible for placement in
// Mach-O __DATA,__llgo_noptrbss,zerofill on Darwin arm64 native CoroV2 builds,
// along with the minimum alignment to preserve Go's noptrbss alignment for
// byte/scalar arrays accessed through typed atomics (e.g. FIPS drbg.memory).
// Only compiler-owned, unexported, non-zero-sized, zero-initialized globals
// with strictly pointer-free Go types, no external/linkname aliases, and no
// unsafe-pointer escape/write uses qualify.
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
