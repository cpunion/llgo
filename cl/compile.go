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

package cl

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/cl/blocks"
	"github.com/xgo-dev/llgo/cl/ssawrap"
	"github.com/xgo-dev/llgo/internal/corov2"
	"github.com/xgo-dev/llgo/internal/directive"
	"github.com/xgo-dev/llgo/internal/genmethod"
	"github.com/xgo-dev/llgo/internal/goembed"
	"github.com/xgo-dev/llgo/internal/typepatch"
	"golang.org/x/tools/go/ssa"

	llssa "github.com/xgo-dev/llgo/ssa"
)

// -----------------------------------------------------------------------------

type dbgFlags = int

const (
	DbgFlagInstruction dbgFlags = 1 << iota
	DbgFlagGoSSA

	DbgFlagAll = DbgFlagInstruction | DbgFlagGoSSA
)

var (
	debugInstr    bool
	debugGoSSA    bool
	disableInline bool
)

// Options contains frontend behavior for one package compilation.
type Options struct {
	Debug        bool
	DebugSymbols bool
	Trace        bool
	ExportRename bool
	// AllowInternalDirectives permits directives reserved for LLGo's runtime.
	// Package loaders set it only for verified Go standard-library sources.
	AllowInternalDirectives bool
	// CExportWrappers keeps //export implementations under their Go symbols;
	// the final-link module supplies the public C entry points.
	CExportWrappers bool
	ShadowStack     bool
	// PreloadedSyntax means all Program-side source metadata was collected
	// before lowering and is now shared read-only by backend Programs.
	PreloadedSyntax bool
	// ReceiverNilChecks retains pointer-method selection semantics erased
	// during Go SSA construction. It is collected from checked source info.
	ReceiverNilChecks *ReceiverNilChecks
	// CoroV2 enables Route B minimal stackless LLVM coroutine lowering.
	CoroV2 bool
}

// SetDebug sets debug flags.
func SetDebug(dbgFlags dbgFlags) {
	debugInstr = (dbgFlags & DbgFlagInstruction) != 0
	debugGoSSA = (dbgFlags & DbgFlagGoSSA) != 0
}

func dbgInstrf(format string, args ...any) {
	if debugInstr {
		log.Printf(format, args...)
	}
}

func dbgInstrln(args ...any) {
	if debugInstr {
		log.Println(args...)
	}
}

const maxDirectDerefSize = 1 << 20

func (p *context) isLargeNonPointerValue(t llssa.Type) bool {
	raw := types.Unalias(t.RawType())
	if _, ok := raw.Underlying().(*types.Pointer); ok {
		return false
	}
	// Very large values may be addressed far beyond the first guard page. Emit
	// an explicit nil check instead of relying on the eventual load to fault.
	ptrSize := int64(p.prog.PointerSize())
	sizes := &types.StdSizes{WordSize: ptrSize, MaxAlign: ptrSize}
	return sizes.Sizeof(raw) > maxDirectDerefSize
}

func (p *context) isZeroSizedValue(t llssa.Type) bool {
	return p.prog.SizeOf(t) == 0
}

func dbgGoSSADump(f interface {
	WriteTo(io.Writer) (int64, error)
}) {
	if debugGoSSA {
		f.WriteTo(os.Stderr)
	}
}

func dbgGoSSAln(args ...any) {
	if debugGoSSA {
		log.Println(args...)
	}
}

// -----------------------------------------------------------------------------

type instrOrValue interface {
	ssa.Instruction
	ssa.Value
}

const (
	PkgNormal = iota
	PkgLLGo
	PkgPyModule   // py.<module>
	PkgNoInit     // noinit: a package that don't need to be initialized
	PkgDeclOnly   // decl: a package that only have declarations
	PkgLinkIR     // link llvm ir (.ll)
	PkgLinkExtern // link external object (.a/.so/.dll/.dylib/etc.)
	// PkgLinkBitCode // link bitcode (.bc)
)

type pkgInfo struct {
	kind int
}

type none = struct{}

type readonlyCaptureInfo struct {
	initVal    ssa.Value
	elideAlloc bool
}

type context struct {
	prog                 llssa.Program
	pkg                  llssa.Package
	fn                   llssa.Function
	goFn                 *ssa.Function
	fset                 *token.FileSet
	goProg               *ssa.Program
	goTyps               *types.Package
	goPkg                *ssa.Package
	pyMod                string
	skips                map[string]none
	loaded               map[*types.Package]*pkgInfo // loaded packages
	bvals                   map[ssa.Value]llssa.Expr    // block values
	readonlyCaptured        map[*ssa.Alloc]readonlyCaptureInfo
	coroV2StaticVarargs     map[*ssa.Alloc]*coroV2StaticVarargsPlan
	coroV2StaticVarargsSkip map[ssa.Instruction]bool
	methodNilDerefChecks map[*ssa.UnOp]none
	recvNilDerefChecks   map[*ssa.UnOp]token.Pos
	vargs                map[*ssa.Alloc][]llssa.Expr // varargs
	funcs                map[*ssa.Function]llssa.Function
	linkOnceFns          map[*ssa.Function]none
	stackDefers          map[*ssa.Function]bool
	anonDefers           map[*ssa.Function]bool
	recoverFacts         *recoverFacts
	debugDIVars          map[*types.Var]llssa.DIVar
	debugAllocVars       map[*ssa.Alloc]*types.Var
	runtimeCallerFuncs   map[*ssa.Function]bool
	panicSiteFuncs       map[*ssa.Function]bool
	gcRoots              map[ssa.Value][]llssa.Expr
	gcClosureRoot        llssa.Expr
	safepointEntry       bool
	safepoints           map[ssa.Instruction]struct{}
	pcLineSeq            uint64
	// The runtime PC-line table stores file and line, but not column. Keep the
	// last emitted position within one SSA basic block so repeated checks for a
	// single source line can share an anchor.
	lastPCLineFile       string
	lastPCLineLine       int
	options              Options
	recoverSlots         map[*ssa.Alloc]none
	implicitDeferResults []llssa.Expr

	patches          Patches
	blkInfos         []blocks.Info
	srcLines         map[string][]string
	addrOfFieldAddrs map[token.Pos]none

	inits     []func()
	phis      []func()
	initAfter func()

	state   pkgState
	inCFunc bool
	skipall bool

	cgoCalled  bool
	cgoArgs    []llssa.Expr
	cgoRet     llssa.Expr
	cgoErrno   llssa.Expr
	cgoErrnoTy types.Type
	cgoSymbols []string
	rewrites   map[string]string
	embedMap   goembed.VarMap
	embedInits []embedInit

	trackCallerFrames bool
	callerFrameMark   llssa.Expr

	staticGlobalInits map[*ssa.Global]llssa.Expr
	staticInitStores  map[*ssa.Store]none
	staticInitInstrs  map[ssa.Instruction]none
	initStructLoads   map[*ssa.UnOp][]ssa.Value
	locality          localityLowering

	coroV2Analyzer      *corov2.Analyzer
	coroV2              *coroV2FuncState
	coroV2NonNilChecked map[ssa.Value][]*ssa.BasicBlock
	coroV2LiveBlocks    []bool
	coroV2ReadOnly      map[*ssa.Function]bool
	coroV2UnsafeGlobals map[*ssa.Global]bool
	coroV2SpecFuncs     map[string]llssa.Function
	coroV2SpecParamMap  map[*ssa.Parameter]*ssa.Function
	coroV2SpecParamIdx  map[*ssa.Parameter]int
	coroV2AvailExtDone   map[string]bool
	coroV2AvailExtDepth  int
	coroV2InAvailExt     bool
	coroV2GoSeq          int
	coroV2PlainDefer     *ssa.Defer
	coroV2PlainDeferSlot []coroV2OSRSlot
	files                []*ast.File
}

func (p *context) rewriteValue(name string) (string, bool) {
	if p.rewrites == nil {
		return "", false
	}
	dot := strings.LastIndex(name, ".")
	if dot < 0 || dot == len(name)-1 {
		return "", false
	}
	varName := name[dot+1:]
	val, ok := p.rewrites[varName]
	return val, ok
}

func filesUseRuntimeCaller(files []*ast.File) bool {
	for _, file := range files {
		imports := make(map[string]string)
		dotImports := make(map[string]bool)
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			switch path {
			case "runtime", "runtime/debug":
			default:
				continue
			}
			name := path[strings.LastIndex(path, "/")+1:]
			if imp.Name != nil {
				switch imp.Name.Name {
				case ".":
					dotImports[path] = true
					continue
				case "_":
					continue
				default:
					name = imp.Name.Name
				}
			}
			imports[name] = path
		}
		if len(imports) == 0 && len(dotImports) == 0 {
			continue
		}
		found := false
		ast.Inspect(file, func(n ast.Node) bool {
			if found {
				return false
			}
			switch n := n.(type) {
			case *ast.SelectorExpr:
				ident, ok := n.X.(*ast.Ident)
				if !ok {
					return true
				}
				if runtimeCallerSelector(imports[ident.Name], n.Sel.Name) {
					found = true
					return false
				}
			case *ast.Ident:
				if (dotImports["runtime"] && isRuntimeCallerFrameName(n.Name)) ||
					(dotImports["runtime/debug"] && n.Name == "Stack") {
					found = true
					return false
				}
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

func runtimeCallerSelector(path, name string) bool {
	switch path {
	case "runtime":
		return isRuntimeCallerFrameName(name)
	case "runtime/debug":
		return name == "Stack"
	default:
		return false
	}
}

// isStringPtrType checks if typ is a pointer to the basic string type (*string).
// This is used to validate that -ldflags -X can only rewrite variables of type *string,
// not derived string types like "type T string".
func (p *context) isStringPtrType(typ types.Type) bool {
	ptr, ok := typ.(*types.Pointer)
	if !ok {
		return false
	}
	basic, ok := ptr.Elem().(*types.Basic)
	return ok && basic.Kind() == types.String
}

func (p *context) globalFullName(g *ssa.Global) string {
	name, _, _ := p.varName(g.Pkg.Pkg, g)
	return name
}

func (p *context) rewriteInitStore(store *ssa.Store, g *ssa.Global) (string, bool) {
	if p.rewrites == nil {
		return "", false
	}
	fn := store.Block().Parent()
	if fn == nil || fn.Synthetic != "package initializer" {
		return "", false
	}
	if _, ok := store.Val.(*ssa.Const); !ok {
		return "", false
	}
	if !p.isStringPtrType(g.Type()) {
		return "", false
	}
	value, ok := p.rewriteValue(p.globalFullName(g))
	if !ok {
		return "", false
	}
	return value, true
}

type pkgState byte

const (
	pkgNormal pkgState = iota
	pkgHasPatch
	pkgInPatch

	pkgFNoOldInit = 0x80 // flag if no initFnNameOld
)

func (p *context) compileType(pkg llssa.Package, t *ssa.Type) {
	tn := t.Object().(*types.TypeName)
	if tn.IsAlias() { // don't need to compile alias type
		return
	}
	tnName := tn.Name()
	typ := tn.Type()
	name := llssa.FullName(tn.Pkg(), tnName)
	dbgInstrln("==> NewType", name, typ)
	p.compileMethods(pkg, typ)
	p.compileMethods(pkg, types.NewPointer(typ))
}

func (p *context) compileMethods(pkg llssa.Package, typ types.Type) {
	p.compileMethodsIf(pkg, typ, nil)
}

func (p *context) compileSyntheticMethods(pkg llssa.Package, typ types.Type) {
	p.compileMethodsIf(pkg, typ, func(m *ssa.Function) bool {
		return p.needsLinkOnce(m)
	})
}

func (p *context) compileMethodsIf(pkg llssa.Package, typ types.Type, keep func(*ssa.Function) bool) {
	prog := p.goProg
	mthds := prog.MethodSets.MethodSet(typ)
	for i, n := 0, mthds.Len(); i < n; i++ {
		mthd := mthds.At(i)
		if genmethod.SupportsGenericMethods && genmethod.IsGenericMethod(mthd.Type()) {
			continue
		}
		if ssaMthd := p.methodValue(mthd); ssaMthd != nil {
			if keep != nil && !keep(ssaMthd) {
				continue
			}
			p.compileFuncDecl(pkg, ssaMthd)
		}
	}
}

// Global variable.
func (p *context) compileGlobal(pkg llssa.Package, gbl *ssa.Global) {
	typ := p.patchType(gbl.Type())
	name, vtype, define := p.varName(gbl.Pkg.Pkg, gbl)
	if vtype == pyVar {
		return
	}
	dbgInstrln("==> NewVar", name, typ)
	g, skip := p.localityGlobalStorage(pkg, gbl, name, typ, llssa.Background(vtype))
	if skip {
		return
	}
	if define && name == llssa.RuntimeGoroutineStackSizeVar {
		p.prog.InitPthreadStackSize(g)
		return
	}
	if p.tryEmbedGlobalInit(pkg, gbl, g, name) {
		return
	}
	if value, ok := p.rewriteValue(name); ok {
		if p.isStringPtrType(gbl.Type()) {
			g.Init(pkg.ConstString(value))
		} else {
			log.Printf("warning: ignoring rewrite for non-string variable %s (type: %v)", name, gbl.Type())
			if define {
				g.InitNil()
			}
		}
	} else if init, ok := p.staticGlobalInits[gbl]; ok {
		g.Init(init)
		if minAlign, ok := p.coroV2NoPtrBSSPlacement(gbl, name, vtype, define, g); ok {
			g.SetSection(llssa.CoroV2DarwinNoPtrDataSection)
			g.SetMinAlignment(minAlign)
		}
	} else if define {
		g.InitNil()
		if minAlign, ok := p.coroV2NoPtrBSSPlacement(gbl, name, vtype, define, g); ok {
			g.SetSection(llssa.CoroV2DarwinNoPtrBSSSection)
			g.SetMinAlignment(minAlign)
		}
	}
}

func (p *context) makeClosureCtx(fn *ssa.Function, pkg *types.Package, vars []*ssa.FreeVar) *types.Var {
	oldGoFn := p.goFn
	p.goFn = fn
	defer func() {
		p.goFn = oldGoFn
	}()

	n := len(vars)
	flds := make([]*types.Var, n)
	for i, v := range vars {
		name := v.Name()
		if name == "" {
			name = "_"
		}
		flds[i] = types.NewField(token.NoPos, pkg, name, p.patchType(v.Type()), false)
	}
	t := types.NewPointer(types.NewStruct(flds, nil))
	return types.NewParam(token.NoPos, pkg, "$env", t)
}

// canElideZeroSizedClosureEnv reports whether a source closure can recreate
// all of its captured variables from the module's zero-sized sentinel. Go SSA
// represents a lexical capture as a pointer to the captured variable. Captured
// zero-sized variables are heap allocated, and LLGo already gives every such
// allocation the same permitted non-nil sentinel address.
//
// A non-synthetic function with a lexical parent is a source closure.
// Synthetic wrappers are deliberately excluded: a zero-sized method receiver
// can still carry a semantically significant nil/non-nil pointer value.
func (p *context) canElideZeroSizedClosureEnv(f *ssa.Function) bool {
	if f == nil || f.Parent() == nil || f.Synthetic != "" || len(f.FreeVars) == 0 {
		return false
	}
	for _, freeVar := range f.FreeVars {
		if !p.isElidableZeroSizedFreeVar(freeVar) {
			return false
		}
	}
	return true
}

func (p *context) isElidableZeroSizedFreeVar(freeVar *ssa.FreeVar) bool {
	ptr, ok := types.Unalias(p.patchType(freeVar.Type())).Underlying().(*types.Pointer)
	return ok && p.prog.SizeOf(p.type_(ptr.Elem(), llssa.InGo)) == 0
}

func (p *context) elidedZeroSizedFreeVar(b llssa.Builder, freeVar *ssa.FreeVar) llssa.Expr {
	typ := p.type_(freeVar.Type(), llssa.InGo)
	ptr := types.Unalias(p.patchType(freeVar.Type())).Underlying().(*types.Pointer)
	addr := b.Alloc(p.type_(ptr.Elem(), llssa.InGo), true)
	return b.Convert(typ, addr)
}

func isCgoExternSymbol(f *ssa.Function) bool {
	name := f.Name()
	return isCgoCfunc(name) || isCgoCmacro(name) || isCgoC2func(name)
}

func isCgoCfpvar(name string) bool {
	return strings.HasPrefix(name, "_Cfpvar_")
}

func isCgoCfunc(name string) bool {
	return strings.HasPrefix(name, "_Cfunc_")
}

func isCgoC2func(name string) bool {
	return strings.HasPrefix(name, "_C2func_")
}

func isCgoCmacro(name string) bool {
	return strings.HasPrefix(name, "_Cmacro_")
}

func isCgoVar(name string) bool {
	return strings.HasPrefix(name, "_cgo_") || isCgoFuncPtrVar(name)
}

func isCgoFuncPtrVar(name string) bool {
	return strings.HasPrefix(name, "__cgo_")
}

func (p *context) methodValue(sel *types.Selection) *ssa.Function {
	f := p.goProg.MethodValue(sel)
	if f != nil && f.Pkg == nil && hasGenericInstantiation(f) {
		p.markLinkOnce(f)
	}
	return f
}

func (p *context) markLinkOnce(f *ssa.Function) {
	if p.linkOnceFns == nil {
		p.linkOnceFns = make(map[*ssa.Function]none)
	}
	p.linkOnceFns[f] = none{}
}

// needsLinkOnce reports whether f may be synthesized in multiple packages and
// therefore needs linkonce linkage when emitted on demand.
func (p *context) needsLinkOnce(f *ssa.Function) bool {
	for ; f != nil; f = f.Parent() {
		if _, ok := p.linkOnceFns[f]; ok {
			return true
		}
		if hasGenericInstantiation(f) {
			return true
		}
	}
	return false
}

func hasGenericInstantiation(f *ssa.Function) bool {
	if f.Origin() != nil || len(f.TypeArgs()) != 0 {
		return true
	}
	if sig, ok := f.Type().(*types.Signature); ok && hasInstantiatedRecv(sig.Recv()) {
		return true
	}
	return hasInstantiatedMethodObject(f)
}

func hasInstantiatedMethodObject(f *ssa.Function) bool {
	obj, ok := f.Object().(*types.Func)
	if !ok {
		return false
	}
	if obj.Origin() != obj {
		return true
	}
	sig, ok := obj.Type().(*types.Signature)
	return ok && hasInstantiatedRecv(sig.Recv())
}

func hasInstantiatedRecv(recv *types.Var) bool {
	if recv == nil {
		return false
	}
	if recv.Origin() != recv {
		return true
	}
	if named := recvNamedOk(recv.Type()); named != nil {
		return hasTypeArgs(named)
	}
	return false
}

func (p *context) compileFuncDecl(pkg llssa.Package, f *ssa.Function) (llssa.Function, llssa.PyObjRef, int) {
	pkgTypes, name, ftype := p.funcName(f)
	if ftype != goFunc {
		return nil, nil, ignoredFunc
	}
	sig := func() *types.Signature {
		oldGoFn := p.goFn
		p.goFn = f
		defer func() {
			p.goFn = oldGoFn
		}()
		return p.patchType(f.Signature).(*types.Signature)
	}()
	state := p.state
	isInit := (f.Name() == "init" && sig.Recv() == nil)
	if isInit && state == pkgHasPatch {
		name = initFnNameOfHasPatch(name)
		// TODO(xsw): pkg.init$guard has been set, change ssa.If to ssa.Jump
		block := f.Blocks[0].Instrs[1].(*ssa.If).Block()
		block.Succs[0], block.Succs[1] = block.Succs[1], block.Succs[0]
	}

	isCoroAsync := p.coroV2FuncIsAsync(f)
	declName := name
	if isCoroAsync {
		declName = name + "$async"
	}
	fn := pkg.FuncOf(declName)
	hasFreeVars := len(f.FreeVars) > 0
	elideFreeVarEnv := p.canElideZeroSizedClosureEnv(f)
	hasExplicitEnv := false
	// ParsePkgSyntax is the sole //llgo:env extractor. Lowering only consumes
	// its source-declaration cache; imported env entries use NewEnvFunc.
	if decl, ok := f.Syntax().(*ast.FuncDecl); ok {
		fullName, _ := astFuncName(llssa.PathOf(pkgTypes), decl)
		hasExplicitEnv = p.prog.HasClosureEnvDirective(p.goProg.Fset, fullName, decl.Pos())
	}
	hasCtx := hasFreeVars && !elideFreeVarEnv || hasExplicitEnv
	var ctx *types.Var
	if elideFreeVarEnv {
		dbgInstrln("==> NewZeroSizedClosure", name, "type:", sig)
	} else if hasFreeVars {
		dbgInstrln("==> NewClosure", name, "type:", sig)
		ctx = p.makeClosureCtx(f, pkgTypes, f.FreeVars)
	} else if hasExplicitEnv {
		dbgInstrln("==> NewEnvFunc", name, "type:", sig)
		ctx = types.NewVar(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	} else {
		dbgInstrln("==> NewFunc", name, "type:", sig.Recv(), sig, "ftype:", ftype)
	}
	if fn != nil {
		if fn.NeedsEnv() != hasCtx {
			panic("conflicting closure environment ABI for " + declName)
		}
		if fn.HasBody() {
			return fn, nil, goFunc
		}
	}
	if fn == nil {
		if isCoroAsync {
			fn = pkg.NewCoroV2Func(declName, sig, ctx, p.needsLinkOnce(f))
		} else if hasCtx {
			fn = pkg.NewEnvFunc(name, sig, llssa.Background(ftype), ctx, p.needsLinkOnce(f))
		} else {
			fn = pkg.NewFuncEx(name, sig, llssa.Background(ftype), false, p.needsLinkOnce(f))
		}
	}
	if p.coroV2Enabled() && !isCoroAsync && p.coroV2NeedsAsyncThunk(pkgTypes, f, sig, isInit) {
		thunk := pkg.EmitCoroV2PlainThunk(name+"$async", sig, fn, ctx, p.needsLinkOnce(f))
		if p.prog.FuncInfoMetadataEnabled() && len(f.Blocks) > 0 {
			goName := name
			if pkgTypes != nil {
				goName = funcName(pkgTypes, f, false)
			}
			pos := p.funcInfoPosition(f)
			pkg.EmitFuncInfoFlags(thunk.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column, llssa.FuncInfoFlagWrapper)
		}
	}
	if p.coroV2Enabled() && isCoroAsync && len(f.Blocks) > 0 && !hasCtx && !corov2.IsAlwaysSuspendSymbol(name) {
		natural := funcName(pkgTypes, f, false)
		if name != natural || name == "reflect.Value.abiType" || name == "reflect.Value.abiTypeSlow" {
			// Cross-package //go:linkname target whose bodyless caller uses
			// the Plain ABI: also expose a Plain bridge at `name`.
			pkg.EmitCoroV2AsyncToPlainBridge(name, sig, fn)
		}
	}
	if p.prog.Target().GOARCH == "wasm" {
		if decl, ok := f.Syntax().(*ast.FuncDecl); ok {
			fullName, _ := astFuncName(llssa.PathOf(pkgTypes), decl)
			if module, importName, ok := p.prog.WasmImport(fullName); ok {
				fn.SetWasmImport(module, importName)
			}
		}
	}
	noInlineDirective := hasNoInlineDirective(f)
	runtimeStackNoInline := needsRuntimeStackNoInline(pkgTypes, f)
	pcLineNoInline := p.needsPCLineNoInline(f)
	usesRecover := p.functionUsesRecover(f)
	isCgo := isCgoExternSymbol(f)
	if disableInline || noInlineDirective || runtimeStackNoInline || pcLineNoInline || usesRecover {
		fn.Inline(llssa.NoInline)
	} else if p.coroV2Enabled() && !isCoroAsync && !isCgo && len(f.FreeVars) == 0 && (p.pkg == nil || !corov2.IsRuntimeCorePkg(p.pkg.Path())) {
		if hint := coroV2PlainInlineLevel(f); hint == 3 || (hint == 2 && p.needsLinkOnce(f)) {
			p.coroV2SetAlwaysInline(fn)
		} else if hint > 0 {
			p.coroV2SetInlineHint(fn)
		}
	}
	if noInlineDirective || runtimeStackNoInline || pcLineNoInline || usesRecover {
		fn.DisableTailCalls()
	}
	p.funcs[f] = fn
	if nblk := len(f.Blocks); nblk > 0 {
		if p.prog.FuncInfoMetadataEnabled() {
			goName := fn.Name()
			if pkgTypes != nil {
				goName = funcName(pkgTypes, f, false)
			}
			pos := p.funcInfoPosition(f)
			if (p.prog.Target().GOOS == "windows" || p.coroV2Enabled()) && isRecoverTransparentWrapper(f) {
				pkg.EmitFuncInfoFlags(fn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column, llssa.FuncInfoFlagWrapper)
			} else {
				pkg.EmitFuncInfo(fn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
			}
		}
		var childInits []func()
		if len(f.AnonFuncs) > 0 {
			parentInits := p.inits
			p.inits = nil
			for _, af := range f.AnonFuncs {
				p.compileFuncDecl(pkg, af)
			}
			childInits = append(childInits, p.inits...)
			p.inits = parentInits
		}
		p.cgoCalled = false
		p.cgoArgs = nil
		p.cgoErrno = llssa.Nil
		if isCgo {
			fn.MakeBlocks(1)
		} else {
			fn.MakeBlocks(nblk) // to set fn.HasBody() = true
		}
		if f.Recover != nil && (!p.coroV2Enabled() || isCoroAsync) { // set recover block
			fn.SetRecover(fn.Block(f.Recover.Index))
		}
		p.inits = append(p.inits, func() {
			oldFn, oldGoFn, oldMethodNilDerefChecks, oldCallerFrameMark := p.fn, p.goFn, p.methodNilDerefChecks, p.callerFrameMark
			oldRecvNilDerefChecks := p.recvNilDerefChecks
			oldLocalityFunction := p.locality.function
			oldRecoverSlots, oldImplicitDeferResults := p.recoverSlots, p.implicitDeferResults
			oldGCRoots, oldGCClosureRoot := p.gcRoots, p.gcClosureRoot
			oldSafepointEntry, oldSafepoints := p.safepointEntry, p.safepoints
			oldCoroV2, oldCoroV2Live := p.coroV2, p.coroV2LiveBlocks
			oldCoroV2NonNilChecked := p.coroV2NonNilChecked
			oldSpecParamIdx := p.coroV2SpecParamIdx
			oldPlainDefer, oldPlainDeferSlot := p.coroV2PlainDefer, p.coroV2PlainDeferSlot
			oldDebug, oldDebugSyms := p.options.Debug, p.options.DebugSymbols

			var fastWrapBlks []bool
			var slowFn llssa.Function
			var syncPlan *coroV2SyncFastCallPlan
			var suspFn llssa.Function
			var osrPlan *coroV2OSRPlan
			var osrFn llssa.Function
			if isCoroAsync && !isCgo && !disableInline && !noInlineDirective && !runtimeStackNoInline && !usesRecover {
				p.fn = fn
				p.goFn = f
				if sp := p.coroV2SingleCallSyncFastPlan(f); sp != nil {
					syncPlan = sp
					suspFn = pkg.NewCoroV2SlowFunc(declName+".susp", sp.suspSig, p.needsLinkOnce(f))
					suspFn.MakeBlocks(nblk)
					if p.prog.FuncInfoMetadataEnabled() {
						goName := fn.Name()
						if pkgTypes != nil {
							goName = funcName(pkgTypes, f, false)
						}
						pos := p.funcInfoPosition(f)
						pkg.EmitFuncInfo(suspFn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
					}
				} else if op := p.coroV2OSRFastWrapperPlan(f, pcLineNoInline); op != nil {
					osrPlan = op
					osrFn = pkg.NewCoroV2SlowFunc(declName+".osr", op.osrSig, p.needsLinkOnce(f))
					osrFn.MakeBlocks(nblk)
					if f.Recover != nil {
						osrFn.SetRecover(osrFn.Block(f.Recover.Index))
					}
					if p.prog.FuncInfoMetadataEnabled() {
						goName := fn.Name()
						if pkgTypes != nil {
							goName = funcName(pkgTypes, f, false)
						}
						pos := p.funcInfoPosition(f)
						if pcLineNoInline {
							pkg.EmitFuncInfoFlags(osrFn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column, llssa.FuncInfoFlagWrapper)
						} else {
							pkg.EmitFuncInfo(osrFn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
						}
					}
				} else if !pcLineNoInline && !hasCtx {
					if fb := p.coroV2FastWrapperPlan(f); fb != nil {
						fastWrapBlks = fb
						slowFn = pkg.NewCoroV2SlowFunc(declName+".slow", sig, p.needsLinkOnce(f))
						slowFn.MakeBlocks(nblk)
						if f.Recover != nil {
							slowFn.SetRecover(slowFn.Block(f.Recover.Index))
						}
						if p.prog.FuncInfoMetadataEnabled() {
							goName := fn.Name()
							if pkgTypes != nil {
								goName = funcName(pkgTypes, f, false)
							}
							pos := p.funcInfoPosition(f)
							pkg.EmitFuncInfo(slowFn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
						}
					}
				}
			}

			defer func() {
				p.fn, p.goFn, p.methodNilDerefChecks, p.callerFrameMark = oldFn, oldGoFn, oldMethodNilDerefChecks, oldCallerFrameMark
				p.recvNilDerefChecks = oldRecvNilDerefChecks
				p.locality.function = oldLocalityFunction
				p.recoverSlots = oldRecoverSlots
				p.implicitDeferResults = oldImplicitDeferResults
				p.gcRoots, p.gcClosureRoot = oldGCRoots, oldGCClosureRoot
				p.safepointEntry, p.safepoints = oldSafepointEntry, oldSafepoints
				p.coroV2, p.coroV2LiveBlocks = oldCoroV2, oldCoroV2Live
				p.coroV2NonNilChecked = oldCoroV2NonNilChecked
				p.coroV2SpecParamIdx = oldSpecParamIdx
				p.coroV2PlainDefer, p.coroV2PlainDeferSlot = oldPlainDefer, oldPlainDeferSlot
				p.options.Debug, p.options.DebugSymbols = oldDebug, oldDebugSyms
			}()

			compileBody := func(targetFn llssa.Function, mode int) llssa.Builder {
				// mode: 0 = normal, 1 = fast-wrapper, 2 = slow-companion, 3 = sync-susp, 4 = sync-fast, 5 = osr-fast, 6 = osr-slow
				p.fn = targetFn
				p.goFn = f
				p.coroV2 = nil
				p.coroV2LiveBlocks = nil
				p.coroV2NonNilChecked = nil
				p.coroV2SpecParamIdx = nil
				p.coroV2PlainDefer = nil
				p.coroV2PlainDeferSlot = nil
				if p.coroV2Enabled() && !isCoroAsync && !isCgo {
					if pd := corov2.InlinePlainDefer(f); pd != nil {
						p.coroV2PlainDefer = pd
					}
				}
				switch mode {
				case 1:
					p.coroV2LiveBlocks = fastWrapBlks
					p.options.Debug = false
					p.options.DebugSymbols = false
				case 3:
					suspLive := make([]bool, len(f.Blocks))
					copy(suspLive, syncPlan.postBlks)
					suspLive[syncPlan.callBlk.Index] = true
					p.coroV2LiveBlocks = suspLive
					p.options.Debug = false
					p.options.DebugSymbols = false
				case 4:
					p.coroV2LiveBlocks = syncPlan.fnLive
					p.options.Debug = oldDebug
					p.options.DebugSymbols = oldDebugSyms
				case 5:
					p.coroV2LiveBlocks = osrPlan.fastBlks
					p.options.Debug = false
					p.options.DebugSymbols = false
				case 6:
					p.coroV2LiveBlocks = osrPlan.slowReach
					p.options.Debug = false
					p.options.DebugSymbols = false
				default:
					p.options.Debug = oldDebug
					p.options.DebugSymbols = oldDebugSyms
					if p.coroV2Enabled() && !isCoroAsync && !isCgo {
						p.coroV2LiveBlocks = corov2.LiveBlocks(f)
					}
				}
				p.callerFrameMark = llssa.Nil
				p.locality.function = localityFunction{}
				p.state = state // restore pkgState when compiling funcBody
				if f.Recover != nil && mode != 1 && mode != 3 && mode != 4 && mode != 5 && mode != 6 && (!p.coroV2Enabled() || isCoroAsync) {
					p.recoverSlots = make(map[*ssa.Alloc]none)
				} else {
					p.recoverSlots = nil
				}
				p.phis = nil
				curDbg := p.options.Debug
				curDbgSyms := p.options.DebugSymbols && (f == nil || f.Origin() == nil)
				if curDbgSyms {
					p.debugDIVars = make(map[*types.Var]llssa.DIVar)
					p.debugAllocVars = collectDebugAllocVariables(f)
				} else {
					p.debugDIVars = nil
					p.debugAllocVars = nil
				}
				if mode != 2 && mode != 3 && mode != 6 {
					dbgGoSSADump(f)
					dbgInstrln("==> FuncBody", name)
				}
				b := targetFn.NewBuilder()
				if curDbg {
					pos := p.goProg.Fset.Position(f.Pos())
					bodyPos := p.getFuncBodyPos(f)
					b.DebugFunction(targetFn, debugFunctionScope(f), pos, bodyPos)
				}
				p.prepareExportedLocalContext(f)
				p.bvals = make(map[ssa.Value]llssa.Expr)
				p.readonlyCaptured = nil
				p.coroV2StaticVarargs = nil
				p.coroV2StaticVarargsSkip = nil
				if p.coroV2Enabled() && !isCgo {
					p.planCoroV2StaticConstVarargs(f)
				}
				p.methodNilDerefChecks, p.recvNilDerefChecks = collectMethodNilDerefChecks(f, p.options.ReceiverNilChecks)
				p.prepareCooperativeSafepoints(f, isCgo)
				p.prepareGCRoots(f, hasCtx)
				if isCoroAsync && !isCgo {
					switch mode {
					case 1:
						p.beginCoroV2FastWrapper(b, targetFn, slowFn, f, sig, fastWrapBlks)
					case 2:
						p.beginCoroV2FuncEx(b, targetFn, f, sig, true)
					case 3:
						p.beginCoroV2SyncSusp(b, targetFn, f, sig, syncPlan)
					case 4:
						p.beginCoroV2SyncFast(b, targetFn, suspFn, f, sig, syncPlan)
					case 5:
						p.beginCoroV2OSRFastWrapper(b, targetFn, osrFn, f, sig, osrPlan)
					case 6:
						p.beginCoroV2OSRSlow(b, targetFn, f, sig, osrPlan)
					default:
						p.beginCoroV2Func(b, targetFn, f, sig)
					}
				}
				p.initGCRoots(b, f)
				off := make([]int, len(f.Blocks))
				if isCgo {
					p.cgoArgs = make([]llssa.Expr, len(f.Params))
					for i, param := range f.Params {
						p.cgoArgs[i] = p.compileValue(b, param)
					}
				} else if mode == 3 {
					for i, block := range f.Blocks {
						if syncPlan.postBlks[i] {
							off[i] = p.compilePhis(b, block)
						}
					}
				} else if mode == 5 {
					for i, block := range f.Blocks {
						if osrPlan.fastBlks[i] {
							off[i] = p.compilePhis(b, block)
						}
					}
				} else if mode == 6 {
					for i, block := range f.Blocks {
						if osrPlan.slowReach[i] {
							off[i] = p.compilePhis(b, block)
						}
					}
				} else {
					for i, block := range f.Blocks {
						off[i] = p.compilePhis(b, block)
					}
				}
				p.blkInfos = blocks.Infos(f.Blocks)
				if mode == 3 {
					b.SetBlock(targetFn.Block(syncPlan.callBlk.Index))
					p.lastPCLineFile = ""
					p.lastPCLineLine = 0
					oldLocalBlock := p.locality.function.block
					p.locality.function.block = syncPlan.callBlk
					callTail := syncPlan.callBlk.Instrs[syncPlan.callIdx+1:]
					for idx, instr := range callTail {
						p.compileInstr(b, instr)
						if p.isDirectTailUnreachableCall(instr, callTail[idx+1:]) {
							break
						}
					}
					p.locality.function.block = oldLocalBlock
					for i := 0; i >= 0; i = p.blkInfos[i].Next {
						if i == syncPlan.callBlk.Index {
							continue
						}
						if syncPlan.postBlks[i] {
							p.compileBlock(b, f.Blocks[i], off[i], false)
						} else if i != 0 {
							b.SetBlock(targetFn.Block(i))
							b.Unreachable()
						}
					}
				} else if mode == 6 {
					if osrPlan.b0FirstSyncIdx >= 0 && p.coroV2 != nil {
						b0Sc := osrPlan.syncCalls[osrPlan.b0FirstSyncIdx]
						b.SetCoroV2ScratchBlock(p.coroV2.osrB0TailBB)
						p.lastPCLineFile = ""
						p.lastPCLineLine = 0
						oldLocalBlock := p.locality.function.block
						p.locality.function.block = f.Blocks[0]
						callTail := f.Blocks[0].Instrs[b0Sc.idx+1:]
						for idx, instr := range callTail {
							p.compileInstr(b, instr)
							if p.isDirectTailUnreachableCall(instr, callTail[idx+1:]) {
								break
							}
						}
						p.locality.function.block = oldLocalBlock
					}
					for i := 0; i >= 0; i = p.blkInfos[i].Next {
						if i == 0 {
							continue
						}
						if osrPlan.slowReach[i] {
							p.compileBlock(b, f.Blocks[i], off[i], false)
						} else {
							b.SetBlock(targetFn.Block(i))
							b.Unreachable()
						}
					}
				} else {
					i := 0
					for {
						block := f.Blocks[i]
						doModInit := (i == 1 && isInit)
						p.compileBlock(b, block, off[i], doModInit)
						if isCgo {
							// just process first block for performance
							break
						}
						if i = p.blkInfos[i].Next; i < 0 {
							break
						}
					}
				}
				for i := 0; i < len(p.phis); i++ {
					p.phis[i]()
				}
				if isCoroAsync && !isCgo {
					p.finishCoroV2Func(b, f)
				}
				return b
			}

			var primaryBuilder llssa.Builder
			if syncPlan != nil {
				compileBody(suspFn, 3).EndBuild()
				primaryBuilder = compileBody(fn, 4)
			} else if osrPlan != nil {
				compileBody(osrFn, 6).EndBuild()
				primaryBuilder = compileBody(fn, 5)
			} else if fastWrapBlks != nil {
				compileBody(slowFn, 2).EndBuild()
				primaryBuilder = compileBody(fn, 1)
			} else {
				primaryBuilder = compileBody(fn, 0)
			}
			for _, childInit := range childInits {
				childInit()
			}
			// EndBuild must run after childInits so explicit defer-stack cases
			// emitted by nested closures (e.g. range-over-func bodies) into fn
			// are flushed into fn's defer switch before finalizing fn.
			primaryBuilder.EndBuild()
		})
	}
	return fn, nil, goFunc
}

// funcInfoDisplayName normalizes anonymous functions to gc's pkg.fn.funcN
// reporting convention (our linker symbols use $N). Linker symbols are not
// affected.
func funcInfoDisplayName(goName string) string {
	return normalizeRuntimeAnonFuncName(goName)
}

func hasNoInlineDirective(f *ssa.Function) bool {
	return hasFuncDirective(f, "go:noinline")
}

func hasFuncDirective(f *ssa.Function, name string) bool {
	decl, _ := f.Syntax().(*ast.FuncDecl)
	if decl == nil || decl.Doc == nil {
		return false
	}
	for _, item := range directive.ParseGroup(decl.Doc) {
		if item.Name == name {
			return true
		}
	}
	return false
}

func needsRuntimeStackNoInline(pkg *types.Package, f *ssa.Function) bool {
	if pkg == nil || f == nil || f.Signature.Recv() != nil {
		return false
	}
	switch pkg.Path() {
	case "runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime":
		switch f.Name() {
		case "Caller", "Callers", "callers":
			return true
		}
	case "github.com/xgo-dev/llgo/runtime/internal/clite/debug":
		return f.Name() == "StackTrace"
	}
	return false
}

func (p *context) needsPCLineNoInline(f *ssa.Function) bool {
	if p == nil || f == nil || !p.prog.FuncInfoSitesEnabled() || !p.trackCallerFrames || !p.runtimeCallerFuncs[f] {
		return false
	}
	if !canEmitPCLineLabelsForTarget(p.prog.Target()) {
		return false
	}
	return p.pkg != nil && canTrackCallerFramesForPackage(p.pkg.Path())
}

func (p *context) getFuncBodyPos(f *ssa.Function) token.Position {
	if f.Object() != nil {
		if fn, ok := f.Object().(*types.Func); ok && fn.Scope() != nil {
			return p.goProg.Fset.Position(fn.Scope().Pos())
		}
	}
	return p.goProg.Fset.Position(f.Pos())
}

func (p *context) funcInfoPosition(f *ssa.Function) token.Position {
	if f == nil {
		return token.Position{}
	}
	pos := f.Pos()
	switch syntax := f.Syntax().(type) {
	case *ast.FuncDecl:
		if syntax.Body != nil && len(syntax.Body.List) != 0 {
			pos = syntax.Body.List[0].Pos()
		}
	case *ast.FuncLit:
		if syntax.Body != nil && len(syntax.Body.List) != 0 {
			pos = syntax.Body.List[0].Pos()
		}
	}
	position := p.goProg.Fset.Position(pos)
	position.Filename = runtimeSourceFilename(
		p.prog.Target(),
		directiveFilename(p.goProg.Fset, pos, position.Filename, p.sourceLine),
	)
	return position
}

// runtimeSourceFilename uses the slash-separated spelling emitted by the Go
// toolchain for Windows runtime metadata. In particular, log.Lshortfile strips
// the last slash itself, so storing a native backslash path would expose the
// full source path. Keep the conversion target-aware because a backslash is a
// valid filename character on Unix.
func runtimeSourceFilename(target *llssa.Target, filename string) string {
	if target != nil && target.GOOS == "windows" {
		return strings.ReplaceAll(filename, `\`, "/")
	}
	return filename
}

// directiveFilename normalizes a //line-directive-adjusted filename to the
// Go runtime's spelling. The package loader expands a relative directive
// (`//line relative.go:1`) to an absolute path under the declaring
// file's directory, but gc reports the directive text verbatim; empty
// directive filenames print as "??". Positions without a directive pass
// through untouched.
func directiveFilename(fset *token.FileSet, pos token.Pos, adjusted string, sourceLine func(string, int) (string, bool)) string {
	if pos == token.NoPos || fset == nil {
		return adjusted
	}
	originalPos := fset.PositionFor(pos, false)
	original := originalPos.Filename
	if original == "" || adjusted == original {
		return adjusted
	}
	if adjusted == "" {
		return "??"
	}
	// go/scanner expands a relative //line filename against the source
	// directory. On Windows it also treats a leading slash as relative, even
	// though cmd/compile and runtime.Caller preserve that rooted spelling.
	// Recover the directive text before applying the path-based fallback.
	// This is only needed for adjusted positions, so ordinary files do not pay
	// for the backward source scan.
	if filename, ok := precedingLineDirectiveFilename(originalPos, sourceLine); ok {
		return filename
	}
	if rel, err := filepath.Rel(filepath.Dir(original), adjusted); err == nil &&
		rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return adjusted
}

func precedingLineDirectiveFilename(pos token.Position, sourceLine func(string, int) (string, bool)) (string, bool) {
	if sourceLine == nil || pos.Filename == "" || pos.Line <= 1 {
		return "", false
	}
	for line := pos.Line - 1; line >= 1; line-- {
		text, ok := sourceLine(pos.Filename, line)
		if !ok {
			return "", false
		}
		text = strings.TrimSuffix(text, "\r")
		if !strings.HasPrefix(text, "//line ") {
			continue
		}
		filename, previous, ok := parseLineDirectiveFilename(text[len("//line "):])
		if !ok {
			continue
		}
		if previous {
			// //line :line:column inherits the previous adjusted filename;
			// the FileSet already contains the correct value.
			return "", false
		}
		if filename == "" {
			return "??", true
		}
		// cmd/compile and runtime.Caller preserve the spelling in the //line
		// directive. In particular, filepath.Clean would turn a rooted slash
		// path into a backslash path on Windows.
		return filename, true
	}
	return "", false
}

func parseLineDirectiveFilename(text string) (filename string, previous, ok bool) {
	const maxLineColumn = 1 << 30
	last := strings.LastIndexByte(text, ':')
	if last < 0 {
		return "", false, false
	}
	lineOrColumn, err := strconv.ParseUint(text[last+1:], 10, 32)
	if err != nil || lineOrColumn == 0 || lineOrColumn > maxLineColumn {
		return "", false, false
	}

	filename = text[:last]
	if second := strings.LastIndexByte(filename, ':'); second >= 0 {
		if line, err := strconv.ParseUint(filename[second+1:], 10, 32); err == nil {
			if line == 0 || line > maxLineColumn {
				return "", false, false
			}
			filename = filename[:second]
			previous = filename == ""
		}
	}
	return filename, previous, true
}

func isGlobal(v *types.Var) bool {
	// TODO(lijie): better implementation
	return strings.HasPrefix(v.Parent().String(), "package ")
}

func (p *context) debugRef(b llssa.Builder, v *ssa.DebugRef) {
	object := v.Object()
	variable, ok := object.(*types.Var)
	if !ok {
		// Not a local variable.
		return
	}
	if variable.IsField() {
		// skip *ssa.FieldAddr
		return
	}
	if isGlobal(variable) {
		// avoid generate local variable debug info of global variable in function
		return
	}
	pos := p.goProg.Fset.Position(v.Pos())
	var value llssa.Expr
	if iv, ok := v.X.(instrOrValue); ok {
		var exists bool
		value, exists = p.bvals[iv]
		if !exists {
			// DebugRef is metadata-only. Do not rematerialize an SSA value that
			// executable lowering deliberately omitted.
			return
		}
	} else {
		value = p.compileValue(b, v.X)
	}
	fn := v.Parent()
	dbgVar := p.getLocalVariable(b, fn, variable)
	scope := variable.Parent()
	diScope := b.DIScope(p.fn, scope)
	if v.IsAddr {
		b.DIDeclare(variable, value, dbgVar, diScope, pos, b.Func.Block(v.Block().Index))
	} else {
		b.DIValue(variable, value, dbgVar, diScope, pos, b.Func.Block(v.Block().Index))
	}
}

func (p *context) debugParams(b llssa.Builder, f *ssa.Function) {
	for i, param := range f.Params {
		variable := param.Object().(*types.Var)
		if hasDebugAlloc(p.debugAllocVars, variable) {
			continue
		}
		pos := p.goProg.Fset.Position(param.Pos())
		v := p.compileValue(b, param)
		ty := param.Type()
		argNo := i + 1
		div := b.DIVarParam(p.fn, pos, param.Name(), p.type_(ty, llssa.InGo), argNo)
		if p.debugDIVars != nil {
			p.debugDIVars[variable] = div
		}
		b.DIParam(variable, v, div, p.fn, pos, p.fn.Block(0))
	}
}

func (p *context) compileBlock(b llssa.Builder, block *ssa.BasicBlock, n int, doModInit bool) llssa.BasicBlock {
	// A control-flow edge can enter this block without executing the preceding
	// block's anchor, so deduplication must never cross a block boundary.
	p.lastPCLineFile = ""
	p.lastPCLineLine = 0
	oldLocalBlock := p.locality.function.block
	p.locality.function.block = block
	defer func() { p.locality.function.block = oldLocalBlock }()
	var last int
	var pyModInit bool
	var prog = p.prog
	var pkg = p.pkg
	var fn = p.fn
	var ret = fn.Block(block.Index)
	if p.coroV2LiveBlocks != nil && !p.coroV2LiveBlocks[block.Index] {
		b.SetBlock(ret)
		b.Unreachable()
		return ret
	}
	var instrs = block.Instrs[n:]
	b.SetBlock(ret)
	if st := p.coroV2; st != nil && st.osrFastPlan != nil && st.osrFastPlan.syncCallReenters && len(st.osrFastPlan.syncCalls) == 1 && block == st.osrFastPlan.syncCalls[0].blk {
		exitIdx := st.osrFastPlan.slowEntryID[block]
		b.EmitCoroV2OSRSyncReentryGuard(fn, st.osrSyncDidSlot, st.osrExitRaw[exitIdx])
	}
	if st := p.coroV2; st != nil && st.fastBlks != nil {
		if st.fastBlks[block.Index] {
			fn.SetCoroV2Lpad(st.fastLpadBlk)
		} else {
			fn.SetCoroV2Lpad(st.lpadBlk)
		}
	}
	if st := p.coroV2; st != nil && !st.tailOnly && st.headerPreempt[block] {
		var pos token.Pos
		if len(instrs) > 0 {
			pos = instrs[0].Pos()
		}
		st.coro.EmitPreemptCheck(p.coroV2Line(pos), coroV2IsOuterLoop(block), nil)
	}
				if block.Index == 0 && p.coroV2 == nil && p.coroV2PlainDefer != nil {
					p.initCoroV2PlainDeferSlots(b, p.coroV2PlainDefer)
				}
				if block.Index == 0 && p.coroV2 == nil {
					p.prepareImplicitDeferResults(b, block.Parent())
				}
	if block.Index == 0 && p.functionUsesRecover(block.Parent()) && p.coroV2 == nil {
		b.BindRecoverFrame()
	}
	if block.Index == 0 {
		p.enterExportedLocalContext(b)
	}
	if block.Index == 0 && p.shouldTrackCallerFrames() {
		p.pushCallerLocationFrame(b, block.Parent())
	}
	if block.Index == 0 && p.options.Trace && !strings.HasPrefix(fn.Name(), "github.com/xgo-dev/llgo/runtime/internal/runtime.Print") {
		b.Printf("call " + fn.Name() + "\n\x00")
	}
	// place here to avoid wrong current-block
	if p.options.DebugSymbols && block.Parent().Origin() == nil && block.Index == 0 {
		p.debugParams(b, block.Parent())
	}
	if block.Index == 0 && p.safepointEntry {
		p.emitCooperativeSafepoint(b)
	}

	if doModInit {
		p.initializeLocalGuards(b)
		if p.state != pkgInPatch {
			p.applyEmbedInits(b)
		}
		if pyModInit = p.pyMod != ""; pyModInit {
			last = len(instrs) - 1
			instrs = instrs[:last]
		} else if p.state != pkgHasPatch {
			// TODO(xsw): confirm pyMod don't need to call AfterInit
			p.initAfter = func() {
				pkg.AfterInit(b, ret)
			}
		}
	}

	fnName := block.Parent().Name()
	cgoReturned := false
	isCgoCfunc := isCgoCfunc(fnName)
	isCgoC2 := isCgoC2func(fnName)
	isCgoCmacro := isCgoCmacro(fnName)
	for i, instr := range instrs {
		if p.isCooperativeSafepoint(instr) {
			p.emitCooperativeSafepoint(b)
		}
		if i == 1 && doModInit && p.state == pkgInPatch { // in patch package but no pkgFNoOldInit
			if p.coroV2Enabled() {
				p.coroV2CallHasPatchInit(b)
			} else {
				initFnNameOld := initFnNameOfHasPatch(p.fn.Name())
				fnOld := pkg.NewFunc(initFnNameOld, llssa.NoArgsNoRet, llssa.InC)
				b.Call(fnOld.Expr)
			}
		}
		if isCgoCfunc || isCgoC2 || isCgoCmacro {
			switch instr := instr.(type) {
			case *ssa.Alloc:
				// return value allocation
				p.compileInstr(b, instr)
			case *ssa.UnOp:
				// load cgo function pointer
				varName := instr.X.Name()
				if instr.Op == token.MUL && strings.HasPrefix(varName, "_cgo_") {
					p.cgoSymbols = append(p.cgoSymbols, varName)
					p.compileInstr(b, instr)
				}
			case *ssa.Call:
				if isCgoCmacro {
					p.cgoRet = p.compileValue(b, instr.Call.Args[0])
					p.cgoCalled = true
				} else {
					// call c function
					p.compileInstr(b, instr)
					p.cgoCalled = true
				}
			case *ssa.Return:
				// return cgo function result
				if isCgoCmacro {
					ty := p.type_(instr.Results[0].Type(), llssa.InGo)
					p.cgoRet.Type = p.prog.Pointer(ty)
					p.cgoRet = b.Load(p.cgoRet)
				} else {
					p.cgoReturn(b, isCgoC2)
					cgoReturned = true
					continue
				}
				b.Return(p.cgoRet)
				cgoReturned = true
			}
		} else {
			if p.coroV2StaticVarargsSkip != nil && p.coroV2StaticVarargsSkip[instr] {
				continue
			}
			if p.coroV2TryTailCall(b, instr) {
				break
			}
			p.compileInstr(b, instr)
			// llgo.unreachable is an LLVM terminator. Go SSA still appends a
			// synthetic Return for a direct tail call, so do not lower that
			// Return into the already-terminated LLVM block. Restrict this to
			// the tail form; branching successors can carry phis and need a
			// separate control-flow rewrite rather than silently dropping an
			// edge here.
			if p.isDirectTailUnreachableCall(instr, instrs[i+1:]) {
				break
			}
		}
	}
	// is cgo cfunc but not return yet, some funcs has multiple blocks
	if (isCgoCfunc || isCgoC2 || isCgoCmacro) && !cgoReturned {
		if !p.cgoCalled {
			panic("cgo cfunc not called")
		}
		for _, block := range block.Parent().Blocks {
			for _, instr := range block.Instrs {
				if _, ok := instr.(*ssa.Return); ok {
					p.cgoReturn(b, isCgoC2)
					goto end
				}
			}
		}
	}
end:
	if pyModInit {
		jump := block.Instrs[n+last].(*ssa.Jump)
		jumpTo := p.jumpTo(jump)
		modPath := p.pyMod
		modName := pysymPrefix + modPath
		modPtr := pkg.PyNewModVar(modName, true).Expr
		mod := b.Load(modPtr)
		cond := b.BinOp(token.NEQ, mod, prog.Nil(mod.Type))
		newBlk := fn.MakeBlock()
		b.If(cond, jumpTo, newBlk)
		b.SetBlockEx(newBlk, llssa.AtEnd, false)
		b.Store(modPtr, b.PyImportMod(modPath))
		b.Jump(jumpTo)
	}
	return ret
}

func (p *context) isDirectTailUnreachableCall(instr ssa.Instruction, tail []ssa.Instruction) bool {
	call, ok := instr.(*ssa.Call)
	if !ok || call.Call.IsInvoke() {
		return false
	}
	fn, ok := call.Call.Value.(*ssa.Function)
	if !ok {
		return false
	}
	_, name, kind := p.funcName(fn)
	if kind != llgoInstr || llgoInstrs[name] != llgoUnreachable {
		return false
	}
	sawRunDefers := false
	for _, instr := range tail {
		switch instr.(type) {
		case *ssa.DebugRef:
		case *ssa.RunDefers:
			if sawRunDefers {
				return false
			}
			sawRunDefers = true
		case *ssa.Return:
			return true
		default:
			return false
		}
	}
	return false
}

const (
	RuntimeInit = llssa.PkgRuntime + ".init"
)

func isAny(t types.Type) bool {
	if t, ok := t.Underlying().(*types.Interface); ok {
		return t.Empty()
	}
	return false
}

func intVal(v ssa.Value) int64 {
	if c, ok := v.(*ssa.Const); ok {
		if iv, exact := constant.Int64Val(c.Value); exact {
			return iv
		}
	}
	panic("intVal: ssa.Value is not a const int")
}

func skipUnusedArrayDeref(v *ssa.UnOp) bool {
	if v.Op != token.MUL {
		return false
	}
	block := v.Block()
	if block == nil || len(block.Succs) != 1 || !strings.HasPrefix(block.Succs[0].Comment, "rangeindex.") {
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) != 0 {
		return false
	}
	if _, ok := v.Type().Underlying().(*types.Array); !ok {
		return false
	}
	return true
}

func shouldAssertDirectNilDeref(v *ssa.UnOp) bool {
	if v.Op != token.MUL {
		return false
	}
	if _, ok := v.X.(*ssa.Parameter); !ok {
		return false
	}
	switch types.Unalias(v.Type()).Underlying().(type) {
	case *types.Basic, *types.Pointer, *types.Chan, *types.Map, *types.Slice, *types.Interface:
		return true
	}
	return false
}

func (p *context) cgoErrnoType() types.Type {
	if p.cgoErrnoTy != nil {
		return p.cgoErrnoTy
	}
	if pkg := p.goProg.ImportedPackage("syscall"); pkg != nil {
		if obj := pkg.Pkg.Scope().Lookup("Errno"); obj != nil {
			p.cgoErrnoTy = obj.Type()
			return p.cgoErrnoTy
		}
	}
	p.cgoErrnoTy = types.Typ[types.Int32]
	return p.cgoErrnoTy
}

func (p *context) cgoReturn(b llssa.Builder, isCgoC2 bool) {
	if !isCgoC2 {
		b.Return(p.cgoRet)
		return
	}
	sig := p.fn.Type.RawType().(*types.Signature)
	if sig.Results().Len() != 2 {
		panic("cgo C2func should return (result, error)")
	}
	p.cgoC2Return(b, p.cgoRet, sig.Results().At(1).Type())
}

func (p *context) cgoC2Return(b llssa.Builder, ret llssa.Expr, errType types.Type) {
	errTy := p.type_(errType, llssa.InGo)
	nilSlot := b.AllocU(errTy)
	b.Store(nilSlot, p.prog.Zero(errTy))
	nilErr := b.Load(nilSlot)
	if p.cgoErrno.IsNil() {
		b.Return(ret, nilErr)
		return
	}
	i32 := p.type_(types.Typ[types.Int32], llssa.InGo)
	errno := p.cgoErrno
	if !types.Identical(errno.RawType(), i32.RawType()) {
		errno = b.Convert(i32, errno)
	}
	zero := p.prog.Zero(i32)
	cond := b.BinOp(token.NEQ, errno, zero)
	errnoVal := b.Convert(p.type_(p.cgoErrnoType(), llssa.InGo), errno)
	errIface := b.MakeInterface(errTy, errnoVal)
	fn := b.Func
	errBlk := fn.MakeBlock()
	okBlk := fn.MakeBlock()
	b.If(cond, errBlk, okBlk)
	b.SetBlockEx(errBlk, llssa.AtEnd, false)
	b.Return(ret, errIface)
	b.SetBlockEx(okBlk, llssa.AtEnd, false)
	b.Return(ret, nilErr)
}

func (p *context) isVArgs(v ssa.Value) (ret []llssa.Expr, ok bool) {
	switch v := v.(type) {
	case *ssa.Alloc:
		ret, ok = p.vargs[v] // varargs: this is a varargs index
	}
	return
}

func (p *context) checkVArgs(v *ssa.Alloc, t *types.Pointer) bool {
	if v.Comment == "varargs" { // this maybe a varargs allocation
		if arr, ok := t.Elem().(*types.Array); ok {
			if isAny(arr.Elem()) && isAllocVargs(p, v) {
				p.vargs[v] = make([]llssa.Expr, arr.Len())
				return true
			}
		}
	}
	return false
}

func (p *context) skipSyntheticMakeSliceAlloc(v *ssa.Alloc) bool {
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) != 1 {
		return false
	}
	slice, ok := refs[0].(*ssa.Slice)
	if !ok {
		return false
	}
	_, ok = p.syntheticMakeSliceCap(slice)
	return ok
}

func (p *context) compileSyntheticMakeSlice(b llssa.Builder, v *ssa.Slice) (llssa.Expr, bool) {
	capacity, ok := p.syntheticMakeSliceCap(v)
	if !ok {
		return llssa.Expr{}, false
	}
	t := p.type_(v.Type(), llssa.InGo)
	length := p.compileValue(b, v.High)
	return b.MakeSlice(t, length, capacity), true
}

func (p *context) syntheticMakeSliceCap(v *ssa.Slice) (llssa.Expr, bool) {
	alloc, ok := v.X.(*ssa.Alloc)
	if !ok || alloc.Comment != "makeslice" || v.Low != nil || v.High == nil || v.Max != nil {
		return llssa.Expr{}, false
	}
	t, ok := alloc.Type().(*types.Pointer)
	if !ok {
		return llssa.Expr{}, false
	}
	arr, ok := t.Elem().(*types.Array)
	if !ok {
		return llssa.Expr{}, false
	}
	if high, ok := v.High.(*ssa.Const); ok {
		if n, exact := constant.Int64Val(high.Value); exact && n >= 0 && n <= arr.Len() {
			return llssa.Expr{}, false
		}
	}
	return p.prog.IntVal(uint64(arr.Len()), p.prog.Int()), true
}

func (p *context) markRecoverSlot(v *ssa.Alloc) {
	if p.recoverSlots == nil || v.Heap {
		return
	}
	p.recoverSlots[v] = none{}
}

func (p *context) isRecoverSlotAddr(v ssa.Value) bool {
	if p.recoverSlots == nil {
		return false
	}
	switch v := v.(type) {
	case *ssa.Alloc:
		_, ok := p.recoverSlots[v]
		return ok
	case *ssa.FieldAddr:
		return p.isRecoverSlotAddr(v.X)
	case *ssa.IndexAddr:
		return p.isRecoverSlotAddr(v.X)
	}
	return false
}

// isBlockInLoop reports whether blk can reach itself along CFG edges.
func isBlockInLoop(blk *ssa.BasicBlock) bool {
	if blk == nil || len(blk.Succs) == 0 {
		return false
	}
	seen := make(map[*ssa.BasicBlock]bool, 8)
	stack := make([]*ssa.BasicBlock, 0, len(blk.Succs))
	for _, s := range blk.Succs {
		if s == blk {
			return true
		}
		if !seen[s] {
			seen[s] = true
			stack = append(stack, s)
		}
	}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, s := range cur.Succs {
			if s == blk {
				return true
			}
			if !seen[s] {
				seen[s] = true
				stack = append(stack, s)
			}
		}
	}
	return false
}

// isCoroV2NonEscapingAlloc performs a conservative escape check for non-loop
// local allocations (up to 512 bytes) when corov2 is enabled, tracing up to
// four static callee hops. Eliminates heap allocations for strictly local
// addressable values such as sync/atomic.Value.Load/Store, bytes.TrimLeft's
// asciiSet, small local buffers, and map_fast* key locals without risking
// loop-aliasing or pointer escape.
func (p *context) isCoroV2NonEscapingAlloc(v *ssa.Alloc, elem llssa.Type) bool {
	if !v.Heap || !p.prog.CoroV2Enabled() || (p.coroV2 != nil && p.coroV2.tailOnly) {
		return false
	}
	fn := v.Parent()
	if fn == nil || len(fn.Blocks) == 0 {
		return false
	}
	if sz := p.prog.SizeOf(elem); sz == 0 || sz > 512 {
		return false
	}
	if st := p.coroV2; st != nil && st.fastBlks != nil && st.fastBlks[v.Block().Index] {
		if !coroV2ValueStaysInBlocks(v, st.fastBlks) {
			return false
		}
	}
	inLoop := isBlockInLoop(v.Block())
	// Only a split coroutine can keep an address stable while a child
	// suspends. Lazy/fast wrappers may forward ownership from their
	// native stack to a continuation, so keep their existing restriction.
	st := p.coroV2
	frameLocal := st != nil && st.coro != nil && (st.fastBlks == nil || !st.fastBlks[v.Block().Index])
	return p.coroV2ValueDoesNotEscapeEx(v, 0, frameLocal, inLoop, nil)
}

func coroV2SyncFastHasLive(plan *coroV2SyncFastCallPlan, v ssa.Value) bool {
	for _, lv := range plan.liveAcross {
		if lv == v {
			return true
		}
	}
	return false
}

// coroV2ReadonlyCaptureInit checks whether v is a single-init, read-only
// captured local alloc (up to 128 bytes) whose address never escapes beyond
// loads and MakeClosure bindings whose child FreeVars only load it.
func (p *context) coroV2ReadonlyCaptureInit(v *ssa.Alloc, elem llssa.Type) (*ssa.Store, bool) {
	if v == nil || v.Block() == nil {
		return nil, false
	}
	sz := p.prog.SizeOf(elem)
	if sz == 0 || sz > 128 {
		return nil, false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok {
		return nil, false
	}
	var init *ssa.Store
	captured := false
	for _, ref := range refs {
		if !v.Block().Dominates(ref.Block()) {
			return nil, false
		}
		switch r := ref.(type) {
		case *ssa.Store:
			if init != nil || r.Addr != v || r.Val == v {
				return nil, false
			}
			init = r
		case *ssa.UnOp:
			if r.Op != token.MUL || r.X != v {
				return nil, false
			}
		case *ssa.MakeClosure:
			child, ok := r.Fn.(*ssa.Function)
			if !ok || child.Parent() != v.Parent() || len(child.FreeVars) != len(r.Bindings) {
				return nil, false
			}
			for i, binding := range r.Bindings {
				if binding != v {
					continue
				}
				free := child.FreeVars[i]
				uses, ok := nonDebugReferrers(free)
				if !ok {
					return nil, false
				}
				for _, use := range uses {
					load, ok := use.(*ssa.UnOp)
					if !ok || load.Op != token.MUL || load.X != free {
						return nil, false
					}
				}
				captured = true
			}
		default:
			return nil, false
		}
	}
	if init == nil || !captured {
		return nil, false
	}
	// Soundness: v must be written at most once per dynamic allocation of v.
	// If init is inside a loop, it is only single-write-per-allocation when v
	// is allocated in the same block as init (per-iteration capture).
	if init.Block() != v.Block() && isBlockInLoop(init.Block()) {
		return nil, false
	}
	// init must dominate every other use and run before any other use in its
	// own block.
	for _, ref := range refs {
		if ref == init {
			continue
		}
		if !init.Block().Dominates(ref.Block()) {
			return nil, false
		}
	}
	for _, instr := range init.Block().Instrs {
		if instr == init {
			break
		}
		for _, ref := range refs {
			if instr == ref {
				return nil, false
			}
		}
	}
	return init, true
}

// planCoroV2ReadonlyCapture keeps a single-init, read-only captured local off
// the heap and packs its immutable snapshot inline into each capturing
// closure's environment via MakeClosurePacked.
func (p *context) planCoroV2ReadonlyCapture(v *ssa.Alloc, elem llssa.Type) bool {
	if v.Block() == nil {
		return false
	}
	st := p.coroV2
	if st != nil {
		if st.tailOnly {
			if st.syncFastPlan != nil && coroV2SyncFastHasLive(st.syncFastPlan, v) {
				return false
			}
			if st.osrFastSlots != nil {
				if _, ok := st.osrFastSlots[v]; ok {
					return false
				}
			}
		} else if st.coro == nil {
			return false
		} else if st.fastBlks != nil && st.fastBlks[v.Block().Index] {
			if !coroV2ValueStaysInBlocks(v, st.fastBlks) {
				return false
			}
		}
	}
	init, ok := p.coroV2ReadonlyCaptureInit(v, elem)
	if !ok {
		return false
	}
	elideAlloc := false
	if !p.options.DebugSymbols && v.Block() == v.Parent().Blocks[0] && init.Block() == v.Block() &&
		(st == nil || (st.tailOnly && st.syncFastPlan == nil)) {
		if param, ok := init.Val.(*ssa.Parameter); ok && param.Parent() == v.Parent() {
			elideAlloc = true
		}
	}
	if p.readonlyCaptured == nil {
		p.readonlyCaptured = make(map[*ssa.Alloc]readonlyCaptureInfo)
	}
	p.readonlyCaptured[v] = readonlyCaptureInfo{
		initVal:    init.Val,
		elideAlloc: elideAlloc,
	}
	return true
}

func (p *context) coroV2CapturedParam(addr ssa.Value) *ssa.Parameter {
	if p.readonlyCaptured != nil {
		if alloc, ok := addr.(*ssa.Alloc); ok {
			if info, ok := p.readonlyCaptured[alloc]; ok && info.elideAlloc {
				if param, ok := info.initVal.(*ssa.Parameter); ok {
					return param
				}
			}
		}
	}
	return nil
}

func (p *context) compileClosureExpr(b llssa.Builder, mc *ssa.MakeClosure) llssa.Expr {
	fn := p.compileValue(b, mc.Fn)
	var bindings []llssa.Expr
	var inlineVals []llssa.Expr
	hasInline := false
	goFn, _ := mc.Fn.(*ssa.Function)
	if !p.canElideZeroSizedClosureEnv(goFn) {
		bindings = make([]llssa.Expr, len(mc.Bindings))
		if p.readonlyCaptured != nil {
			for i, binding := range mc.Bindings {
				if alloc, ok := binding.(*ssa.Alloc); ok {
					if info, ok := p.readonlyCaptured[alloc]; ok {
						if inlineVals == nil {
							inlineVals = make([]llssa.Expr, len(mc.Bindings))
						}
						if info.elideAlloc {
							inlineVals[i] = p.compileValue(b, info.initVal)
						} else {
							inlineVals[i] = b.Load(p.compileValue(b, binding))
						}
						hasInline = true
						continue
					}
				}
				bindings[i] = p.compileValue(b, binding)
			}
		} else {
			for i, binding := range mc.Bindings {
				bindings[i] = p.compileValue(b, binding)
			}
		}
	}
	localEnv := p.canUseLocalClosureEnv(mc)
	if hasInline {
		return b.MakeClosurePacked(fn, bindings, inlineVals, localEnv)
	}
	if localEnv {
		return b.MakeClosureLocal(fn, bindings)
	}
	return b.MakeClosure(fn, bindings)
}

// isNonEscapingAppendVarargsAlloc reports whether v is a small heap-marked
// fixed-size array allocation whose only uses are element stores and a single
// slice consumed exclusively as the source operand (Args[1]) of builtin append
// in the same basic block. Because append copies elements out of Args[1] and
// never retains or exposes the array address, placing the slot in the entry
// block via AllocEntry is sound even inside loops and in both normal and CoroV2
// modes.
func (p *context) isNonEscapingAppendVarargsAlloc(v *ssa.Alloc, elem llssa.Type) bool {
	if v == nil || !v.Heap || v.Block() == nil {
		return false
	}
	if _, ok := types.Unalias(elem.RawType()).Underlying().(*types.Array); !ok {
		return false
	}
	if sz := p.prog.SizeOf(elem); sz == 0 || sz > 512 {
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) == 0 {
		return false
	}
	var sliceInstr *ssa.Slice
	for _, ref := range refs {
		if ref.Block() != v.Block() {
			return false
		}
		switch r := ref.(type) {
		case *ssa.IndexAddr:
			if r.X != v {
				return false
			}
			idxRefs, ok2 := nonDebugReferrers(r)
			if !ok2 || len(idxRefs) == 0 {
				return false
			}
			for _, ir := range idxRefs {
				st, ok3 := ir.(*ssa.Store)
				if !ok3 || st.Block() != v.Block() || st.Addr != r || st.Val == r || st.Val == v {
					return false
				}
			}
		case *ssa.Slice:
			if r.X != v || sliceInstr != nil {
				return false
			}
			sliceInstr = r
			slRefs, ok2 := nonDebugReferrers(r)
			if !ok2 || len(slRefs) != 1 {
				return false
			}
			call, ok3 := slRefs[0].(*ssa.Call)
			if !ok3 || call.Block() != v.Block() || call.Call.IsInvoke() {
				return false
			}
			bi, ok4 := call.Call.Value.(*ssa.Builtin)
			if !ok4 || bi.Name() != "append" || len(call.Call.Args) != 2 || call.Call.Args[0] == r || call.Call.Args[1] != r {
				return false
			}
		default:
			return false
		}
	}
	return sliceInstr != nil
}

// tryCoroV2StackMakeSlice stack-allocates a non-loop, constant-len/cap
// MakeSlice (<= 512 bytes) whose slice value provably does not escape.
func (p *context) tryCoroV2StackMakeSlice(b llssa.Builder, v *ssa.MakeSlice, t llssa.Type) (llssa.Expr, bool) {
	if !p.prog.CoroV2Enabled() || (p.coroV2 != nil && p.coroV2.tailOnly) {
		return llssa.Nil, false
	}
	if isBlockInLoop(v.Block()) {
		return llssa.Nil, false
	}
	cLen, okLen := v.Len.(*ssa.Const)
	cCap, okCap := v.Cap.(*ssa.Const)
	if !okLen || !okCap || cLen.Value == nil || cCap.Value == nil {
		return llssa.Nil, false
	}
	nLen, ok1 := constant.Int64Val(cLen.Value)
	nCap, ok2 := constant.Int64Val(cCap.Value)
	if !ok1 || !ok2 || nLen < 0 || nCap <= 0 || nLen > nCap {
		return llssa.Nil, false
	}
	sliceTy, ok := v.Type().Underlying().(*types.Slice)
	if !ok {
		return llssa.Nil, false
	}
	elemTy := p.type_(sliceTy.Elem(), llssa.InGo)
	elemSz := p.prog.SizeOf(elemTy)
	if elemSz == 0 || uint64(nCap) > 512/uint64(elemSz) {
		return llssa.Nil, false
	}
	if st := p.coroV2; st != nil && st.fastBlks != nil && st.fastBlks[v.Block().Index] {
		if !coroV2ValueStaysInBlocks(v, st.fastBlks) {
			return llssa.Nil, false
		}
	}
	if !p.coroV2ValueDoesNotEscape(v, 0, false) {
		return llssa.Nil, false
	}
	arrTy := p.type_(types.NewArray(sliceTy.Elem(), nCap), llssa.InGo)
	arr := b.Alloc(arrTy, false)
	var high llssa.Expr
	if nLen != nCap {
		high = p.prog.IntVal(uint64(nLen), p.prog.Int())
	}
	ret := b.Slice(arr, llssa.Nil, high, llssa.Nil)
	ret.Type = t
	return ret, true
}

func (p *context) coroV2ValueDoesNotEscape(root ssa.Value, depth int, frameLocal bool) bool {
	return p.coroV2ValueDoesNotEscapeEx(root, depth, frameLocal, false, nil)
}

func (p *context) coroV2ValueDoesNotEscapeEx(root ssa.Value, depth int, frameLocal bool, loopLocal bool, visiting map[*ssa.Parameter]bool) bool {
	work := []ssa.Value{root}
	seen := map[ssa.Value]bool{root: true}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		refs, ok := nonDebugReferrers(cur)
		if !ok {
			return false
		}
		for _, ref := range refs {
			switch r := ref.(type) {
			case *ssa.FieldAddr:
				if r.X != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.IndexAddr:
				if r.X != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.Slice:
				if r.X != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.Phi:
				if loopLocal && depth == 0 {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.Lookup:
				// Map lookup using local key or map does not escape cur.
			case *ssa.Range:
				if r.X != cur {
					return false
				}
			case *ssa.ChangeType:
				if r.X != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.ChangeInterface:
				if r.X != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.TypeAssert:
				if r.X != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.Extract:
				if r.Tuple != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.Convert:
				if r.X != cur {
					return false
				}
				// string([]byte / []rune) copies bytes into a new string;
				// cur itself does not escape.
				if rt, ok := r.Type().Underlying().(*types.Basic); ok && rt.Kind() == types.String {
					continue
				}
				// Only allow pointer-to-pointer / unsafe.Pointer conversions;
				// reject conversions to uintptr which could hide pointer escapes.
				switch rt := r.Type().Underlying().(type) {
				case *types.Pointer:
				case *types.Basic:
					if rt.Kind() != types.UnsafePointer {
						return false
					}
				default:
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.UnOp:
				if r.Op != token.MUL || r.X != cur {
					return false
				}
			case *ssa.Store:
				// Safe only when storing INTO the local address, never when
				// storing the local's address as a value.
				if r.Addr != cur || r.Val == cur {
					return false
				}
			case *ssa.BinOp:
				if loopLocal || (r.Op != token.EQL && r.Op != token.NEQ) {
					return false
				}
			case *ssa.Call:
				if r.Call.IsInvoke() {
					return false
				}
				if bi, ok := r.Call.Value.(*ssa.Builtin); ok {
					switch bi.Name() {
					case "len", "cap", "copy":
						continue
					case "append":
						// append(dst, src...) copies elements from src without retaining src;
						// dst (Args[0]) may be returned directly and therefore escapes.
						if len(r.Call.Args) != 2 || r.Call.Args[0] == cur || r.Call.Args[1] != cur {
							return false
						}
						continue
					default:
						return false
					}
				}
				callee := r.Call.StaticCallee()
				if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg == nil {
					return false
				}
				pkgPath := strings.TrimPrefix(callee.Pkg.Pkg.Path(), "github.com/xgo-dev/llgo/runtime/internal/lib/")
				name := callee.Name()
				switch {
				case pkgPath == llssa.PkgRuntime && (name == "noescape" || name == "stringStructOf"):
					// These return the same pointer; trace their result too.
					if !seen[r] {
						seen[r] = true
						work = append(work, r)
					}
				case pkgPath == llssa.PkgRuntime && (name == "memhash" || name == "memhash32" || name == "memhash64" || name == "strhash" || name == "memequal" || name == "memequal32" || name == "memequal64" || name == "strequal" || name == "readUnaligned32" || name == "readUnaligned64"):
					// Pure leaf readers: pointer never escapes.
				case pkgPath == "internal/bytealg" && (name == "IndexByte" || name == "IndexByteString" || name == "Equal" || name == "Compare" || name == "Count" || name == "Index" || name == "LastIndexByte" || name == "IndexRabinKarp"):
					// Pure leaf bytealg readers: slice/string never escapes.
				case pkgPath == "github.com/xgo-dev/llgo/runtime/internal/clite" && (name == "Memcmp" || name == "Memset" || name == "Memcpy" || name == "Memmove"):
					// Pure C memory leaf ops: pointer never escapes.
				default:
					if depth >= 5 {
						return false
					}
					callee = p.resolveNonRedirectedGoCallee(callee)
					if callee == nil {
						return false
					}
					if p.coroV2FuncIsAsync(callee) {
						// Limit suspend-crossing arguments to addresses or slices
						// backed by frame-local storage, which CoroSplit keeps in
						// the parent coroutine frame across child suspensions.
						switch cur.Type().Underlying().(type) {
						case *types.Pointer, *types.Slice:
							if !frameLocal {
								return false
							}
						default:
							return false
						}
					}
					if r.Call.Value == cur {
						return false
					}
					for idx, arg := range r.Call.Args {
						if arg != cur {
							continue
						}
						if idx >= len(callee.Params) {
							return false
						}
						param := callee.Params[idx]
						if visiting != nil && visiting[param] {
							continue
						}
						if visiting == nil {
							visiting = make(map[*ssa.Parameter]bool, 8)
						}
						visiting[param] = true
						ok := p.coroV2ValueDoesNotEscapeEx(param, depth+1, frameLocal, loopLocal, visiting)
						delete(visiting, param)
						if !ok {
							return false
						}
					}
				}
			case *ssa.MakeClosure:
				if depth >= 4 {
					return false
				}
				child, ok := r.Fn.(*ssa.Function)
				if !ok || len(child.FreeVars) != len(r.Bindings) {
					return false
				}
				if !p.coroV2ClosureDoesNotEscape(r, depth+1, frameLocal) {
					return false
				}
				for idx, binding := range r.Bindings {
					if binding != cur {
						continue
					}
					if !p.coroV2ValueDoesNotEscape(child.FreeVars[idx], depth+1, frameLocal) {
						return false
					}
				}
			default:
				return false
			}
		}
	}
	return true
}

func (p *context) canUseLocalClosureEnv(v *ssa.MakeClosure) bool {
	if !p.prog.CoroV2Enabled() || v == nil || len(v.Bindings) == 0 || isBlockInLoop(v.Block()) {
		return false
	}
	st := p.coroV2
	if st != nil && st.tailOnly {
		return false
	}
	if st != nil && st.fastBlks != nil && st.fastBlks[v.Block().Index] {
		if !coroV2ValueStaysInBlocks(v, st.fastBlks) {
			return false
		}
	}
	frameLocal := st != nil && st.coro != nil && (st.fastBlks == nil || !st.fastBlks[v.Block().Index])
	return p.coroV2ClosureDoesNotEscape(v, 0, frameLocal)
}

func (p *context) coroV2ClosureDoesNotEscape(root ssa.Value, depth int, frameLocal bool) bool {
	return p.coroV2ClosureDoesNotEscapeEx(root, depth, frameLocal, nil)
}

func (p *context) coroV2ClosureDoesNotEscapeEx(root ssa.Value, depth int, frameLocal bool, visiting map[*ssa.Parameter]bool) bool {
	work := []ssa.Value{root}
	seen := map[ssa.Value]bool{root: true}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		refs, ok := nonDebugReferrers(cur)
		if !ok {
			return false
		}
		for _, ref := range refs {
			switch r := ref.(type) {
			case *ssa.Phi:
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.BinOp:
				if r.Op != token.EQL && r.Op != token.NEQ {
					return false
				}
			case *ssa.Store:
				// Storing a closure into a local cell (e.g. a parameter spilled
				// to an *ssa.Alloc for capture by an inner non-escaping closure)
				// does not escape if every load/capture of that cell is also non-escaping.
				if r.Val != cur || r.Addr == cur || depth >= 6 {
					return false
				}
				alloc, ok := r.Addr.(*ssa.Alloc)
				if !ok {
					return false
				}
				allocRefs, ok := nonDebugReferrers(alloc)
				if !ok {
					return false
				}
				for _, aref := range allocRefs {
					switch ar := aref.(type) {
					case *ssa.Store:
						if ar != r {
							return false
						}
					case *ssa.UnOp:
						if ar.Op != token.MUL || ar.X != alloc {
							return false
						}
						if !seen[ar] {
							seen[ar] = true
							work = append(work, ar)
						}
					case *ssa.MakeClosure:
						child, ok := ar.Fn.(*ssa.Function)
						if !ok || len(child.FreeVars) != len(ar.Bindings) {
							return false
						}
						if !p.coroV2ClosureDoesNotEscapeEx(ar, depth+1, frameLocal, visiting) {
							return false
						}
						for idx, binding := range ar.Bindings {
							if binding != alloc {
								continue
							}
							fvRefs, ok := nonDebugReferrers(child.FreeVars[idx])
							if !ok {
								return false
							}
							for _, fvr := range fvRefs {
								load, ok := fvr.(*ssa.UnOp)
								if !ok || load.Op != token.MUL || load.X != child.FreeVars[idx] {
									return false
								}
								if !p.coroV2ClosureDoesNotEscapeEx(load, depth+1, frameLocal, visiting) {
									return false
								}
							}
						}
					default:
						return false
					}
				}
			case *ssa.MakeClosure:
				if depth >= 6 {
					return false
				}
				child, ok := r.Fn.(*ssa.Function)
				if !ok || len(child.FreeVars) != len(r.Bindings) {
					return false
				}
				if !p.coroV2ClosureDoesNotEscapeEx(r, depth+1, frameLocal, visiting) {
					return false
				}
				for idx, binding := range r.Bindings {
					if binding != cur {
						continue
					}
					if !p.coroV2ClosureDoesNotEscapeEx(child.FreeVars[idx], depth+1, frameLocal, visiting) {
						return false
					}
				}
			case *ssa.Call:
				if r.Call.IsInvoke() {
					return false
				}
				if r.Call.Value == cur {
					// Direct call of the closure does not escape its env pointer,
					// unless cur is also passed as an argument.
					for _, arg := range r.Call.Args {
						if arg == cur {
							return false
						}
					}
					// Calling an Async closure can suspend, so require frameLocal.
					if !frameLocal {
						return false
					}
					continue
				}
				if depth >= 6 {
					return false
				}
				callee := p.resolveNonRedirectedGoCallee(r.Call.StaticCallee())
				if callee == nil {
					return false
				}
				if p.coroV2FuncIsAsync(callee) && !frameLocal {
					return false
				}
				for idx, arg := range r.Call.Args {
					if arg != cur {
						continue
					}
					if idx >= len(callee.Params) {
						return false
					}
					param := callee.Params[idx]
					if visiting != nil && visiting[param] {
						continue
					}
					if visiting == nil {
						visiting = make(map[*ssa.Parameter]bool, 4)
					}
					visiting[param] = true
					ok := p.coroV2ClosureDoesNotEscapeEx(param, depth+1, frameLocal, visiting)
					delete(visiting, param)
					if !ok {
						return false
					}
				}
			default:
				return false
			}
		}
	}
	return true
}

func isNoEscapeSyscallVarargs(v *ssa.Alloc) bool {
	if !v.Heap {
		return false
	}
	ptr, ok := v.Type().(*types.Pointer)
	if !ok {
		return false
	}
	arr, ok := ptr.Elem().(*types.Array)
	if !ok || arr.Len() > 16 {
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) == 0 {
		return false
	}
	var sliceRef *ssa.Slice
	for _, ref := range refs {
		switch r := ref.(type) {
		case *ssa.IndexAddr:
			irefs, iok := nonDebugReferrers(r)
			if !iok {
				return false
			}
			for _, ir := range irefs {
				st, ok := ir.(*ssa.Store)
				if !ok || st.Addr != r {
					return false
				}
			}
		case *ssa.Slice:
			if sliceRef != nil {
				return false
			}
			sliceRef = r
		default:
			return false
		}
	}
	if sliceRef == nil {
		return false
	}
	srefs, sok := nonDebugReferrers(sliceRef)
	if !sok || len(srefs) != 1 {
		return false
	}
	call, ok := srefs[0].(*ssa.Call)
	if !ok {
		return false
	}
	callee := call.Call.StaticCallee()
	if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg == nil {
		return false
	}
	if callee.Pkg.Pkg.Path() != "syscall" {
		return false
	}
	name := callee.Name()
	return name == "syscalln" || name == "rawsyscalln"
}

func isAllocVargs(ctx *context, v *ssa.Alloc) bool {
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) == 0 {
		return false
	}
	n := len(refs)
	lastref := refs[n-1]
	if i, ok := lastref.(*ssa.Slice); ok {
		if refs, _ = nonDebugReferrers(i); len(refs) == 1 {
			var call *ssa.CallCommon
			switch ref := refs[0].(type) {
			case *ssa.Call:
				call = &ref.Call
			case *ssa.Defer:
				call = &ref.Call
			case *ssa.Go:
				call = &ref.Call
			default:
				return false
			}
			if call.IsInvoke() {
				return llssa.HasNameValist(call.Signature())
			}
			return ctx.funcKind(call.Value) == fnHasVArg
		}
	}
	return false
}

func isPhi(i ssa.Instruction) bool {
	_, ok := i.(*ssa.Phi)
	return ok
}

func (p *context) compilePhis(b llssa.Builder, block *ssa.BasicBlock) int {
	if p.coroV2LiveBlocks != nil && !p.coroV2LiveBlocks[block.Index] {
		return 0
	}
	fn := p.fn
	ret := fn.Block(block.Index)
	b.SetBlockEx(ret, llssa.AtEnd, false)
	if ninstr := len(block.Instrs); ninstr > 0 {
		if isPhi(block.Instrs[0]) {
			n := 1
			for n < ninstr && isPhi(block.Instrs[n]) {
				n++
			}
			rets := make([]llssa.Expr, n) // TODO(xsw): check to remove this
			for i := 0; i < n; i++ {
				iv := block.Instrs[i].(*ssa.Phi)
				rets[i] = p.compilePhi(b, iv)
			}
			for i := 0; i < n; i++ {
				iv := block.Instrs[i].(*ssa.Phi)
				p.bvals[iv] = rets[i]
				p.publishGCRoot(b, iv, rets[i])
				p.coroV2PublishOSRSlot(b, iv, rets[i])
			}
			return n
		}
	}
	return 0
}

func (p *context) compilePhi(b llssa.Builder, v *ssa.Phi) (ret llssa.Expr) {
	phiTy := p.type_(v.Type(), llssa.InGo)
	phi := b.Phi(phiTy)
	ret = phi.Expr
	live := p.coroV2LiveBlocks
	st := p.coroV2
	isLazySlow := false
	if st != nil && st.fastBlks != nil {
		_, isLazySlow = st.lazySlowIdx[v.Block()]
	}
	isOSRSlow := false
	if st != nil && st.osrSlowPlan != nil {
		_, isOSRSlow = st.osrSlowPlan.sePhiIdx[v]
	}
	p.phis = append(p.phis, func() {
		if isLazySlow {
			p.coroV2WireLazySlowPhi(b, st, v, phi, phiTy, live)
			return
		}
		if isOSRSlow {
			p.coroV2WireOSRSlowPhi(b, st, v, phi, live)
			return
		}
		preds := v.Block().Preds
		edges := v.Edges
		bblks := make([]llssa.BasicBlock, 0, len(preds))
		livePreds := make([]*ssa.BasicBlock, 0, len(preds))
		liveEdges := make([]ssa.Value, 0, len(preds))
		for i, pred := range preds {
			if live != nil && (!live[pred.Index] || !corov2.LiveEdge(pred, v.Block())) {
				continue
			}
			if st != nil && st.tailBlocks[pred] {
				continue
			}
			if st != nil && st.fastWrapBlks != nil && v.Block().Dominates(pred) {
				continue
			}
			bblks = append(bblks, p.fn.Block(pred.Index))
			livePreds = append(livePreds, pred)
			liveEdges = append(liveEdges, edges[i])
		}
		phi.AddIncoming(b, bblks, func(i int, blk llssa.BasicBlock) llssa.Expr {
			if st != nil {
				if carried, ok := st.preemptValue[coroV2LatchValue{livePreds[i], liveEdges[i]}]; ok {
					return carried
				}
			}
			if st != nil && st.fastBlks != nil {
				if st.fastBlks[livePreds[i].Index] {
					p.fn.SetCoroV2Lpad(st.fastLpadBlk)
				} else {
					p.fn.SetCoroV2Lpad(st.lpadBlk)
				}
			}
			oldLocalBlk := p.locality.function.block
			p.locality.function.block = livePreds[i]
			b.SetBlockEx(blk, llssa.BeforeLast, false)
			val := p.compileValue(b, liveEdges[i])
			p.locality.function.block = oldLocalBlk
			return val
		})
	})
	return
}

func (p *context) compileInstrOrValue(b llssa.Builder, iv instrOrValue, asValue bool) (ret llssa.Expr) {
	if asValue {
		if v, ok := p.coroV2LoadOSRSlot(b, iv); ok {
			return v
		}
		if v, ok := p.bvals[iv]; ok {
			if st := p.coroV2; st != nil && len(st.lazySlowEntries) > 1 {
				return p.coroV2LazyCrossValue(st, iv, v)
			}
			return v
		}
		// Do not format iv through its String method here. An incomplete SSA
		// instruction can panic while formatting, hiding this compiler error and,
		// on affected Windows hosts, turning the diagnostic into a hardware fault.
		log.Panicf("unreachable: %T\n", iv)
	}
	if _, ok := p.gcRoots[iv]; ok {
		defer func() {
			p.publishGCRoot(b, iv, ret)
		}()
	}
	switch v := iv.(type) {
	case *ssa.Call:
		if promoted, ok := p.tryCoroV2InlineSingleAllocCtor(b, v); ok {
			ret = promoted
			break
		}
		p.checkMethodCallReceiver(b, &v.Call)
		ret = p.call(b, llssa.Call, &v.Call)
		if !p.coroV2Enabled() && p.rangeFuncCallNeedsDeferDrain(&v.Call) {
			b.DeferStackDrain()
		}
	case *ssa.BinOp:
		if value, ok := foldConstComparison(v); ok {
			ret = p.prog.BoolVal(value)
			break
		}
		if isUntypedNilConst(v.X) && isUntypedNilConst(v.Y) {
			switch v.Op {
			case token.EQL:
				ret = p.prog.BoolVal(true)
				break
			case token.NEQ:
				ret = p.prog.BoolVal(false)
				break
			}
			if !ret.IsNil() {
				break
			}
		}
		if typ, ok := v.X.Type().Underlying().(*types.Array); ok && (v.Op == token.EQL || v.Op == token.NEQ) {
			xaddr, yaddr := llssa.Nil, llssa.Nil
			if !llssa.CanInlineArrayEqual(typ) {
				xaddr = p.arrayCompareAddr(b, v.X)
				yaddr = p.arrayCompareAddr(b, v.Y)
			}
			var x, y llssa.Expr
			if !xaddr.IsNil() && !yaddr.IsNil() {
				// The runtime helper consumes the proven-stable addresses. Keep
				// typed placeholders for ArrayBinOp without materializing the
				// otherwise unused aggregate loads.
				x = p.prog.Zero(p.type_(v.X.Type(), llssa.InGo))
				y = p.prog.Zero(p.type_(v.Y.Type(), llssa.InGo))
			} else {
				x = p.compileValueAs(b, v.X, v.Y.Type())
				y = p.compileValueAs(b, v.Y, v.X.Type())
			}
			ret = b.ArrayBinOp(v.Op, x, y, xaddr, yaddr)
		} else if typ, ok := v.X.Type().Underlying().(*types.Struct); ok && (v.Op == token.EQL || v.Op == token.NEQ) {
			xaddr, yaddr := llssa.Nil, llssa.Nil
			size := p.prog.SizeOf(p.type_(v.X.Type(), llssa.InGo))
			if p.prog.IsRegularMemory(v.X.Type()) && !llssa.CanInlineStructEqual(typ, size, p.prog.PointerSize()) {
				xaddr = p.structZeroCompareAddr(b, v.X, v.Y, v)
				yaddr = p.structZeroCompareAddr(b, v.Y, v.X, v)
			}
			x := p.prog.Zero(p.type_(v.X.Type(), llssa.InGo))
			if xaddr.IsNil() {
				x = p.compileValueAs(b, v.X, v.Y.Type())
			}
			y := p.prog.Zero(p.type_(v.Y.Type(), llssa.InGo))
			if yaddr.IsNil() {
				y = p.compileValueAs(b, v.Y, v.X.Type())
			}
			ret = b.StructBinOp(v.Op, x, y, xaddr, yaddr)
		} else if ifaceVal, mi, ok := p.coroV2FaceConcreteCmpOperands(v); ok {
			face := p.compileValue(b, ifaceVal)
			concrete := p.compileValue(b, mi.X)
			ret = b.CoroV2FaceConcreteEqual(v.Op, face, concrete)
		} else {
			x := p.compileValueAs(b, v.X, v.Y.Type())
			y := p.compileValueAs(b, v.Y, v.X.Type())
			ret = b.BinOp(v.Op, x, y)
		}
	case *ssa.UnOp:
		if fields, ok := p.initStructLoads[v]; ok {
			t := p.type_(v.Type(), llssa.InGo)
			values := make([]llssa.Expr, len(fields))
			for i, field := range fields {
				if field == nil {
					values[i] = p.prog.Zero(p.prog.Field(t, i))
				} else {
					values[i] = p.compileValue(b, field)
				}
			}
			ret = b.Aggregate(t, values...)
			break
		}
		if v.Op == token.MUL {
			if param := p.coroV2CapturedParam(v.X); param != nil {
				ret = p.compileValue(b, param)
				break
			}
			if pos, ok := p.recvNilDerefChecks[v]; ok {
				p.recordPanicSite(b, pos)
				ret = p.compileCheckedDeref(b, v)
				break
			}
			if _, ok := p.methodNilDerefChecks[v]; ok {
				ret = p.compileCheckedDeref(b, v)
				break
			}
			if canElideArrayCompareLoad(v) || p.canElideStructZeroCompareLoad(v) {
				return
			}
			effectfulArrayDeref := isEffectfulArrayPointerDeref(v)
			if refs, ok := nonDebugReferrers(v); ok && len(refs) == 0 {
				if skipUnusedArrayDeref(v) {
					x := p.compileValue(b, v.X)
					if effectfulArrayDeref {
						p.recordPanicSite(b, v.Pos())
						p.assertNilDerefAt(b, x, v.Pos())
					}
					return
				}
				// Elide the unused load, but keep an explicit nil check so the
				// Go dereference still panics instead of relying on a trapping load.
				x := p.compileValue(b, v.X)
				p.recordPanicSite(b, v.Pos())
				p.assertNilDerefBase(b, v.X)
				p.assertNilDerefAt(b, x, v.Pos())
				return
			}
			if effectfulArrayDeref {
				x := p.compileValue(b, v.X)
				p.recordPanicSite(b, v.Pos())
				p.assertNilDerefAt(b, x, v.Pos())
			}
			if refs, ok := nonDebugReferrers(v); ok && len(refs) == 1 {
				if _, ok := refs[0].(*ssa.MakeInterface); ok {
					if t := p.type_(v.Type(), llssa.InGo); t.RawType() != nil {
						if p.isLargeNonPointerValue(t) {
							// Skip the load: the MakeInterface handler below copies
							// from the original pointer and preserves the nil check.
							return
						}
					}
				}
			}
			// "libc_XXX_trampoline_addr" -> "XXX"
			if strings.HasSuffix(v.X.Name(), "_trampoline_addr") {
				name := v.X.Name()
				if cname := strings.TrimPrefix(name[:len(name)-16], "libc_"); cname != "" {
					cname = p.remapTrampolineCName(cname)
					fnSig := p.syscallFnSig(0)
					cfn := b.Pkg.NewFunc(cname, fnSig, llssa.InC)
					ret = b.Convert(p.type_(types.Typ[types.Uintptr], llssa.InGo), cfn.Expr)
					break
				}
			}
		}
		x := p.compileValue(b, v.X)
		if v.Op != token.ARROW {
			p.recordPanicSite(b, v.Pos())
		}
		directNilChecked := false
		if shouldAssertDirectNilDeref(v) {
			p.assertNilDerefAt(b, x, v.Pos())
			directNilChecked = true
		}
		if v.Op == token.ARROW {
			if p.coroV2 != nil {
				ret = p.coroV2Recv(b, v)
			} else {
				ret = b.Recv(x, v.CommaOk)
			}
		} else {
			if v.Op == token.MUL {
				if t := p.type_(v.Type(), llssa.InGo); t.RawType() != nil && p.prog.SizeOf(t) == 0 {
					p.assertNilDerefBase(b, v.X)
				}
				if isInterfaceCompareDeref(v) {
					p.assertNilDerefBase(b, v.X)
					p.assertNilDerefAt(b, x, v.Pos())
					directNilChecked = true
				}
				if !directNilChecked {
					p.emitCoroV2NilDerefCheck(b, v.X, x, v.Pos())
				}
			}
			ret = b.UnOp(v.Op, x)
			if v.Op == token.MUL && p.isRecoverSlotAddr(v.X) {
				ret = ret.SetVolatile(true)
			}
		}
	case *ssa.ChangeType:
		t := v.Type()
		if isUntypedNilConst(v.X) {
			ret = p.nilOf(t)
			break
		}
		lltyp := p.type_(t, llssa.InGo)
		if p.coroV2Enabled() && lltyp.IsFuncPtr() {
			if fn, ok := v.X.(*ssa.Function); ok {
				if aFn, _, ftype := p.compileFunction(fn); aFn != nil {
					expr := aFn.Expr
					if ftype == goFunc && p.coroV2FuncIsAsync(fn) {
						_, plainName, _ := p.funcName(fn)
						sig := p.patchType(fn.Signature).(*types.Signature)
						expr = p.pkg.EmitCoroV2AsyncToPlainBridge(plainName, sig, aFn).Expr
					}
					ret = b.ChangeType(lltyp, expr)
					break
				}
			}
		}
		x := p.compileValue(b, v.X)
		ret = b.ChangeType(lltyp, x)
	case *ssa.Convert:
		t := v.Type()
		if isUntypedNilConst(v.X) {
			ret = p.nilOf(t)
			break
		}
		lltyp := p.type_(t, llssa.InGo)
		if p.coroV2Enabled() && lltyp.IsFuncPtr() {
			if fn, ok := v.X.(*ssa.Function); ok {
				if aFn, _, ftype := p.compileFunction(fn); aFn != nil {
					expr := aFn.Expr
					if ftype == goFunc && p.coroV2FuncIsAsync(fn) {
						_, plainName, _ := p.funcName(fn)
						sig := p.patchType(fn.Signature).(*types.Signature)
						expr = p.pkg.EmitCoroV2AsyncToPlainBridge(plainName, sig, aFn).Expr
					}
					ret = b.Convert(lltyp, expr)
					break
				}
			}
		}
		x := p.compileValue(b, v.X)
		if canElideBytesToStringCopy(v) {
			ret = b.BytesToStringView(lltyp, x)
			break
		}
		if p.canUseNoCopyBytesFromString(v) {
			ret = b.StringToBytesView(lltyp, x)
			break
		}
		if p.canUseLocalStringToBytesCopy(v) {
			ret = b.StringToBytesWithLocalCopy(lltyp, x)
			break
		}
		ret = b.Convert(lltyp, x)
	case *ssa.FieldAddr:
		x := p.compileValue(b, v.X)
		p.recordPanicSite(b, v.Pos())
		if p.isAddressOfFieldAddr(v) {
			b.AssertNilDeref(x)
		}
		ret = b.FieldAddr(x, v.Field)
	case *ssa.Alloc:
		t := v.Type().(*types.Pointer)
		if p.checkVArgs(v, t) { // varargs: this maybe a varargs allocation
			return
		}
		if p.skipSyntheticMakeSliceAlloc(v) {
			return
		}
		elem := p.type_(t.Elem(), llssa.InGo)
		if plan := p.coroV2StaticVarargs[v]; plan != nil {
			ret = b.EmitOnceInitGlobal(elem, func(ptr llssa.Expr) {
				p.bvals[v] = ptr
				for _, ins := range plan.initInstrs {
					p.compileInstr(b, ins)
				}
			})
			break
		}
		if st := p.coroV2; st != nil && st.syncFastPlan != nil && st.syncFastPlan.slabOutAlloc == v {
			ret = st.syncOutLocal
		} else if st := p.coroV2; st != nil && st.osrCopyAllocs != nil {
			if slot, ok := st.osrCopyAllocs[v]; ok {
				ret = llssa.MakeRawExpr(slot.ptr, p.prog.Pointer(slot.ty))
			}
		} else if st := p.coroV2; st != nil && st.osrSlowPlan != nil && st.osrSlowPlan.osrCopyAllocSet[v] {
			if existing, ok := p.bvals[v]; ok && !existing.IsNil() {
				ret = existing
			}
		}
		if ret.IsNil() {
			if p.isNonEscapingAppendVarargsAlloc(v, elem) || p.isCoroV2BorrowedScalarAlloc(v, elem) || p.isCoroV2NonEscapingAlloc(v, elem) {
				ret = b.AllocEntry(elem)
			} else {
				heap := v.Heap && !isNoEscapeSyscallVarargs(v)
				if heap && p.planCoroV2ReadonlyCapture(v, elem) {
					if p.readonlyCaptured[v].elideAlloc {
						return
					}
					ret = b.AllocEntry(elem)
				} else {
					ret = b.Alloc(elem, heap)
				}
			}
		}
		p.debugAlloc(b, v, ret)
		p.markRecoverSlot(v)
		if p.isRecoverSlotAddr(v) {
			b.Store(ret, p.prog.Zero(elem)).SetVolatile(true)
		}
	case *ssa.IndexAddr:
		vx := v.X
		if _, ok := p.isVArgs(vx); ok { // varargs: this is a varargs index
			return
		}
		x := p.compileValue(b, vx)
		idx := p.compileValue(b, v.Index)
		if p.prog.CoroV2Enabled() && sliceIndexInRange(v) {
			ret = b.IndexAddrInRange(x, idx)
		} else {
			p.recordPanicSite(b, v.Pos())
			ret = b.IndexAddr(x, idx)
		}
	case *ssa.Index:
		x := p.compileValue(b, v.X)
		idx := p.compileValue(b, v.Index)
		p.recordPanicSite(b, v.Pos())
		ret = b.Index(x, idx, func() (addr llssa.Expr, zero bool) {
			switch n := v.X.(type) {
			case *ssa.Const:
				zero = true
			case *ssa.UnOp:
				addr = p.compileValue(b, n.X)
			}
			return
		})
	case *ssa.Lookup:
		x := p.compileValue(b, v.X)
		idx := p.compileValue(b, v.Index)
		ret = b.Lookup(x, idx, v.CommaOk)
	case *ssa.Slice:
		if makeSlice, ok := p.compileSyntheticMakeSlice(b, v); ok {
			ret = makeSlice
			break
		}
		vx := v.X
		if _, ok := p.isVArgs(vx); ok { // varargs: this is a varargs slice
			return
		}
		var low, high, max llssa.Expr
		x := p.compileValue(b, vx)
		if v.Low != nil {
			low = p.compileValue(b, v.Low)
		}
		if v.High != nil {
			high = p.compileValue(b, v.High)
		}
		if v.Max != nil {
			max = p.compileValue(b, v.Max)
		}
		p.recordPanicSite(b, v.Pos())
		ret = b.Slice(x, low, high, max)
		ret.Type = p.type_(v.Type(), llssa.InGo)
	case *ssa.MakeInterface:
		if refs, _ := nonDebugReferrers(v); len(refs) == 1 {
			switch ref := refs[0].(type) {
			case *ssa.Store:
				if va, ok := ref.Addr.(*ssa.IndexAddr); ok {
					if _, ok = p.isVArgs(va.X); ok { // varargs: this is a varargs store
						return
					}
				}
			case *ssa.Call:
				if fn, ok := ref.Call.Value.(*ssa.Function); ok {
					if _, _, ftype := p.funcOf(fn); ftype == llgoFuncAddr || ftype == llgoFuncPCABI0 { // llgo.funcAddr/funcPCABI0
						return
					}
				}
			case *ssa.BinOp:
				if _, mi, ok := p.coroV2FaceConcreteCmpOperands(ref); ok && mi == v {
					return
				}
			}
		}
		t := p.type_(v.Type(), llssa.InGo)
		if isUntypedNilConst(v.X) {
			ret = p.prog.Nil(t)
			break
		}
		if unop, ok := v.X.(*ssa.UnOp); ok && unop.Op == token.MUL {
			if vt := p.type_(unop.Type(), llssa.InGo); vt.RawType() != nil {
				if p.isLargeNonPointerValue(vt) || p.isZeroSizedValue(vt) {
					if ptr := p.compileValue(b, unop.X); ptr.Type != nil {
						p.assertNilDerefBase(b, unop.X)
						ret = b.MakeInterfaceFromPtr(t, ptr)
						break
					}
				}
			}
		}
		x := p.compileValue(b, v.X)
		ret = b.MakeInterface(t, x)
	case *ssa.MakeSlice:
		t := p.type_(v.Type(), llssa.InGo)
		if localSlice, ok := p.tryCoroV2StackMakeSlice(b, v, t); ok {
			ret = localSlice
			break
		}
		nLen := p.compileValue(b, v.Len)
		nCap := p.compileValue(b, v.Cap)
		ret = b.MakeSlice(t, nLen, nCap)
	case *ssa.MakeMap:
		var nReserve llssa.Expr
		t := p.type_(v.Type(), llssa.InGo)
		if v.Reserve != nil {
			nReserve = p.compileValue(b, v.Reserve)
		}
		ret = b.MakeMap(t, nReserve)
	case *ssa.MakeClosure:
		if p.isCoroV2DeferredOnceClosure(v) {
			return llssa.Nil
		}
		p.checkBoundMethodReceiver(b, v)
		ret = p.compileClosureExpr(b, v)
	case *ssa.TypeAssert:
		x := p.compileValue(b, v.X)
		t := p.type_(v.AssertedType, llssa.InGo)
		p.recordPanicSite(b, v.Pos())
		ret = b.TypeAssert(x, t, v.CommaOk)
	case *ssa.Extract:
		x := p.compileValue(b, v.Tuple)
		ret = b.Extract(x, v.Index)
	case *ssa.Range:
		x := p.compileValue(b, v.X)
		ret = b.Range(x)
	case *ssa.Next:
		var typ llssa.Type
		if !v.IsString {
			typ = p.type_(v.Iter.(*ssa.Range).X.Type(), llssa.InGo)
		}
		iter := p.compileValue(b, v.Iter)
		ret = b.Next(typ, iter, v.IsString)
	case *ssa.ChangeInterface:
		t := v.Type()
		x := p.compileValue(b, v.X)
		ret = b.ChangeInterface(p.type_(t, llssa.InGo), x)
	case *ssa.Field:
		x := p.compileValue(b, v.X)
		ret = b.Field(x, v.Field)
	case *ssa.MakeChan:
		t := v.Type()
		size := p.compileValue(b, v.Size)
		ret = b.MakeChan(p.type_(t, llssa.InGo), size)
	case *ssa.Select:
		if p.coroV2 != nil {
			ret = p.coroV2Select(b, v)
			break
		}
		states := make([]*llssa.SelectState, len(v.States))
		for i, s := range v.States {
			states[i] = &llssa.SelectState{
				Chan: p.compileValue(b, s.Chan),
				Send: s.Dir == types.SendOnly,
			}
			if s.Send != nil {
				states[i].Value = p.compileValue(b, s.Send)
			}
		}
		ret = b.Select(states, v.Blocking)
	case *ssa.SliceToArrayPointer:
		t := p.type_(v.Type(), llssa.InGo)
		x := p.compileValue(b, v.X)
		p.recordPanicSite(b, v.Pos())
		ret = b.SliceToArrayPointer(x, t)
	default:
		panic(fmt.Sprintf("compileInstrAndValue: unknown instr - %T\n", iv))
	}
	p.bvals[iv] = ret
	p.coroV2PublishOSRSlot(b, iv, ret)
	return ret
}

// canUseNoCopyBytesFromString reports whether a []byte(string) conversion is
// provably read-only, never compared against nil, and never escapes. Because
// Go strings are immutable, such slices can view the string's backing bytes
// directly without copying or allocating.
func (p *context) canUseNoCopyBytesFromString(v *ssa.Convert) bool {
	if !p.prog.CoroV2Enabled() {
		return false
	}
	src, ok := v.X.Type().Underlying().(*types.Basic)
	if !ok || src.Kind() != types.String {
		return false
	}
	t, ok := v.Type().Underlying().(*types.Slice)
	if !ok {
		return false
	}
	elem, ok := t.Elem().Underlying().(*types.Basic)
	if !ok || elem.Kind() != types.Byte {
		return false
	}
	return p.coroV2SliceIsReadOnlyAndNonEscaping(v, 0)
}

func (p *context) coroV2SliceIsReadOnlyAndNonEscaping(root ssa.Value, depth int) bool {
	work := []ssa.Value{root}
	seen := map[ssa.Value]bool{root: true}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		refs, ok := nonDebugReferrers(cur)
		if !ok {
			return false
		}
		for _, ref := range refs {
			switch r := ref.(type) {
			case *ssa.Slice:
				if r.X != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.ChangeType:
				if r.X != cur {
					return false
				}
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.Phi:
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.IndexAddr:
				if r.X != cur {
					return false
				}
				irefs, iok := nonDebugReferrers(r)
				if !iok {
					return false
				}
				for _, ir := range irefs {
					load, ok := ir.(*ssa.UnOp)
					if !ok || load.Op != token.MUL || load.X != r {
						return false
					}
				}
			case *ssa.Convert:
				if r.X != cur {
					return false
				}
				// string([]byte) copies bytes; cur itself is only read.
				if rt, ok := r.Type().Underlying().(*types.Basic); ok && rt.Kind() == types.String {
					continue
				}
				return false
			case *ssa.Call:
				if r.Call.IsInvoke() || r.Call.Value == cur {
					return false
				}
				if bi, ok := r.Call.Value.(*ssa.Builtin); ok {
					switch bi.Name() {
					case "len", "cap":
						continue
					case "copy":
						if len(r.Call.Args) != 2 || r.Call.Args[0] == cur || r.Call.Args[1] != cur {
							return false
						}
						continue
					case "append":
						if len(r.Call.Args) != 2 || r.Call.Args[0] == cur || r.Call.Args[1] != cur {
							return false
						}
						continue
					default:
						return false
					}
				}
				callee := r.Call.StaticCallee()
				if callee == nil || callee.Pkg == nil || callee.Pkg.Pkg == nil {
					return false
				}
				pkgPath := strings.TrimPrefix(callee.Pkg.Pkg.Path(), "github.com/xgo-dev/llgo/runtime/internal/lib/")
				name := callee.Name()
				switch {
				case pkgPath == "internal/bytealg" && (name == "IndexByte" || name == "Equal" || name == "Compare" || name == "Count" || name == "Index" || name == "LastIndexByte" || name == "IndexRabinKarp"):
					continue
				case pkgPath == "github.com/xgo-dev/llgo/runtime/internal/clite" && name == "Memcmp":
					continue
				}
				if depth >= 4 {
					return false
				}
				callee = p.resolveNonRedirectedGoCallee(callee)
				if callee == nil {
					return false
				}
				for idx, arg := range r.Call.Args {
					if arg != cur {
						continue
					}
					if idx >= len(callee.Params) || !p.coroV2SliceIsReadOnlyAndNonEscaping(callee.Params[idx], depth+1) {
						return false
					}
				}
			default:
				return false
			}
		}
	}
	return true
}

// Pass a local copy to a single synchronous consumer in the same block.
// Keep the conversion and use on one side of any suspension or loop edge.
func (p *context) canUseLocalStringToBytesCopy(v *ssa.Convert) bool {
	st := p.coroV2
	if st == nil || st.coro == nil || st.tailOnly || st.fastBlks != nil ||
		p.prog.Target().Target != "" || p.prog.Target().GOARCH == "wasm" {
		return false
	}
	src, ok := v.X.Type().Underlying().(*types.Basic)
	if !ok || src.Kind() != types.String {
		return false
	}
	t, ok := v.Type().Underlying().(*types.Slice)
	if !ok {
		return false
	}
	elem, ok := t.Elem().Underlying().(*types.Basic)
	if !ok || elem.Kind() != types.Byte {
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) != 1 {
		return false
	}
	call, ok := refs[0].(*ssa.Call)
	return ok && noMutatingInstrBetween(v, call) && p.coroV2ValueDoesNotEscape(v, 0, false)
}

// isEffectfulArrayPointerDeref reports whether v is an array dereference that
// must be evaluated even though range, len, or cap only needs the static array
// length. The language specification requires evaluation when the operand
// contains a function call or channel receive. See Go issue 72844.
func isEffectfulArrayPointerDeref(v *ssa.UnOp) bool {
	if v == nil || v.Op != token.MUL {
		return false
	}
	if _, ok := types.Unalias(v.Type()).Underlying().(*types.Array); !ok {
		return false
	}
	if !arrayPointerOperandHasEffectAfter(v.X, v.Pos(), nil) {
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) == 0 {
		return ok
	}
	if len(refs) != 1 {
		return false
	}
	call, ok := refs[0].(*ssa.Call)
	if !ok {
		return false
	}
	builtin, ok := call.Common().Value.(*ssa.Builtin)
	return ok && (builtin.Name() == "len" || builtin.Name() == "cap")
}

func arrayPointerOperandHasEffectAfter(v ssa.Value, after token.Pos, seen map[ssa.Value]bool) bool {
	if v == nil || seen[v] {
		return false
	}
	if seen == nil {
		seen = make(map[ssa.Value]bool)
	}
	seen[v] = true

	instr, ok := v.(ssa.Instruction)
	if !ok {
		return false
	}
	if pos := instr.Pos(); after.IsValid() && pos.IsValid() && pos <= after {
		// SSA eliminates local assignments. Do not mistake a call that produced
		// the assigned value for a call contained in the len, cap, or range
		// expression itself.
		return false
	}
	switch v := v.(type) {
	case *ssa.Call:
		return true
	case *ssa.UnOp:
		if v.Op == token.ARROW {
			return true
		}
	}
	for _, operand := range instr.Operands(nil) {
		if operand != nil && arrayPointerOperandHasEffectAfter(*operand, after, seen) {
			return true
		}
	}
	return false
}

func isInterfaceCompareDeref(v *ssa.UnOp) bool {
	if _, ok := types.Unalias(v.Type()).Underlying().(*types.Interface); !ok {
		return false
	}
	switch v.X.(type) {
	case *ssa.Alloc, *ssa.Extract, *ssa.FieldAddr, *ssa.FreeVar, *ssa.Global, *ssa.IndexAddr:
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) != 1 {
		return false
	}
	bin, ok := refs[0].(*ssa.BinOp)
	return ok && (bin.Op == token.EQL || bin.Op == token.NEQ)
}

func isCoroV2ComparableConcreteScalar(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Basic:
		switch u.Kind() {
		case types.Bool,
			types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
			types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr,
			types.UnsafePointer:
			return true
		default:
			return false
		}
	case *types.Pointer, *types.Chan:
		return true
	default:
		return false
	}
}

func (p *context) coroV2FaceConcreteCmpOperands(binop *ssa.BinOp) (ssa.Value, *ssa.MakeInterface, bool) {
	if !p.coroV2Enabled() || binop == nil || (binop.Op != token.EQL && binop.Op != token.NEQ) {
		return nil, nil, false
	}
	if _, ok := binop.X.Type().Underlying().(*types.Interface); !ok {
		return nil, nil, false
	}
	if _, ok := binop.Y.Type().Underlying().(*types.Interface); !ok {
		return nil, nil, false
	}
	trySide := func(ifaceVal, other ssa.Value) (ssa.Value, *ssa.MakeInterface, bool) {
		mi, ok := other.(*ssa.MakeInterface)
		if !ok || mi.Block() != binop.Block() || isUntypedNilConst(mi.X) {
			return nil, nil, false
		}
		if !isCoroV2ComparableConcreteScalar(p.patchType(mi.X.Type())) {
			return nil, nil, false
		}
		refs, _ := nonDebugReferrers(mi)
		if len(refs) != 1 || refs[0] != binop {
			return nil, nil, false
		}
		// Ensure no potentially-suspending instruction lies between mi and binop
		// so OSR/CoroV2 liveness never differs between mi and mi.X.
		inSpan := false
		for _, instr := range binop.Block().Instrs {
			if instr == mi {
				inSpan = true
				continue
			}
			if instr == binop {
				if !inSpan {
					return nil, nil, false
				}
				return ifaceVal, mi, true
			}
			if !inSpan {
				continue
			}
			switch ins := instr.(type) {
			case *ssa.Call, *ssa.Send, *ssa.Select, *ssa.Defer, *ssa.Go:
				return nil, nil, false
			case *ssa.UnOp:
				if ins.Op == token.ARROW {
					return nil, nil, false
				}
			}
		}
		return nil, nil, false
	}
	if ifaceVal, mi, ok := trySide(binop.X, binop.Y); ok {
		return ifaceVal, mi, true
	}
	return trySide(binop.Y, binop.X)
}

func isUntypedNilConst(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value != nil {
		return false
	}
	basic, ok := c.Type().Underlying().(*types.Basic)
	return ok && basic.Kind() == types.UntypedNil
}

func foldConstComparison(v *ssa.BinOp) (bool, bool) {
	switch v.Op {
	case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
	default:
		return false, false
	}
	x, xok := v.X.(*ssa.Const)
	y, yok := v.Y.(*ssa.Const)
	if !xok || !yok || x.Value == nil || y.Value == nil {
		return false, false
	}
	return constant.Compare(x.Value, v.Op, y.Value), true
}

func (p *context) nilOf(typ types.Type) llssa.Expr {
	return p.prog.Nil(p.type_(typ, llssa.InGo))
}

func (p *context) compileValueAs(b llssa.Builder, v ssa.Value, typ types.Type) llssa.Expr {
	if isUntypedNilConst(v) {
		return p.nilOf(typ)
	}
	return p.compileValue(b, v)
}

func (p *context) arrayCompareAddr(b llssa.Builder, v ssa.Value) llssa.Expr {
	addr, ok := immutableLocalArrayLoadAddr(v)
	if !ok {
		return llssa.Nil
	}
	if _, compiled := p.bvals[addr]; !compiled {
		return llssa.Nil
	}
	return p.compileValue(b, addr)
}

// structZeroCompareAddr reuses the source address for an immediately compared
// aggregate load. The other operand is a zero constant, so there is no second
// load, and structZeroCompareLoad has verified that no executable instruction
// occurs before the comparison, so the address still holds the loaded value.
func (p *context) structZeroCompareAddr(b llssa.Builder, value, other ssa.Value, comparison *ssa.BinOp) llssa.Expr {
	load := structZeroCompareLoad(value, other, comparison)
	if load == nil {
		return llssa.Nil
	}
	addr := p.compileValue(b, load.X)
	p.recordPanicSite(b, load.Pos())
	p.assertNilDerefBase(b, load.X)
	b.AssertNilDeref(addr)
	return addr
}

func (p *context) canElideStructZeroCompareLoad(load *ssa.UnOp) bool {
	if load == nil {
		return false
	}
	refs, ok := nonDebugReferrers(load)
	if !ok || len(refs) != 1 {
		return false
	}
	comparison, ok := refs[0].(*ssa.BinOp)
	if !ok || (comparison.Op != token.EQL && comparison.Op != token.NEQ) {
		return false
	}
	typ, ok := load.Type().Underlying().(*types.Struct)
	if !ok {
		return false
	}
	if !p.prog.IsRegularMemory(load.Type()) {
		return false
	}
	size := p.prog.SizeOf(p.type_(load.Type(), llssa.InGo))
	if llssa.CanInlineStructEqual(typ, size, p.prog.PointerSize()) {
		return false
	}
	other := comparison.X
	if other == load {
		other = comparison.Y
	}
	return structZeroCompareLoad(load, other, comparison) != nil
}

func structZeroCompareLoad(value, other ssa.Value, comparison *ssa.BinOp) *ssa.UnOp {
	load, ok := value.(*ssa.UnOp)
	if !ok || load.Op != token.MUL || load.Block() == nil || load.Block() != comparison.Block() {
		return nil
	}
	zero, ok := other.(*ssa.Const)
	if !ok || zero.Value != nil {
		return nil
	}
	if _, ok := zero.Type().Underlying().(*types.Struct); !ok {
		return nil
	}
	seenLoad := false
	for _, instruction := range load.Block().Instrs {
		switch instruction {
		case load:
			seenLoad = true
		case comparison:
			if seenLoad {
				return load
			}
		default:
			if seenLoad {
				if _, ok := instruction.(*ssa.DebugRef); !ok {
					return nil
				}
			}
		}
	}
	return nil
}

// canElideArrayCompareLoad reports whether every executable use of load is a
// non-inline equality comparison whose two operands can both be read from
// proven-stable local storage. Such comparisons never consume the aggregate
// value itself, so generating its load only increases the pre-optimization IR.
func canElideArrayCompareLoad(load *ssa.UnOp) bool {
	if load == nil || load.Op != token.MUL {
		return false
	}
	typ, ok := load.Type().Underlying().(*types.Array)
	if !ok || llssa.CanInlineArrayEqual(typ) {
		return false
	}
	if _, ok := immutableLocalArrayLoadAddr(load); !ok {
		return false
	}
	refs, available := nonDebugReferrers(load)
	if !available || len(refs) == 0 {
		return false
	}
	for _, ref := range refs {
		bin, ok := ref.(*ssa.BinOp)
		if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
			return false
		}
		var other ssa.Value
		switch {
		case bin.X == load:
			other = bin.Y
		case bin.Y == load:
			other = bin.X
		default:
			return false
		}
		if _, ok := immutableLocalArrayLoadAddr(other); !ok {
			return false
		}
	}
	return true
}

// immutableLocalArrayLoadAddr recognizes array values loaded from a local
// allocation that cannot change after the load. Reusing the allocation lets
// equality helpers read the value in place, as cmd/compile does for its
// addressable comparison operands, and avoids scalarizing a copied array.
func immutableLocalArrayLoadAddr(v ssa.Value) (ssa.Value, bool) {
	load, ok := v.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return nil, false
	}
	if _, ok := load.Type().Underlying().(*types.Array); !ok {
		return nil, false
	}
	alloc, ok := load.X.(*ssa.Alloc)
	if !ok || alloc.Heap {
		return nil, false
	}
	if !immutableArrayAddrUses(alloc, load, make(map[ssa.Value]bool)) {
		return nil, false
	}
	return load.X, true
}

func immutableArrayAddrUses(ptr ssa.Value, load *ssa.UnOp, seen map[ssa.Value]bool) bool {
	if seen[ptr] {
		return true
	}
	seen[ptr] = true
	refs, available := nonDebugReferrers(ptr)
	if !available {
		return false
	}
	for _, ref := range refs {
		switch ref := ref.(type) {
		case *ssa.IndexAddr:
			if ref.X != ptr || !immutableArrayAddrUses(ref, load, seen) {
				return false
			}
		case *ssa.FieldAddr:
			if ref.X != ptr || !immutableArrayAddrUses(ref, load, seen) {
				return false
			}
		case *ssa.UnOp:
			if ref.X != ptr || ref.Op != token.MUL {
				return false
			}
		case *ssa.Store:
			if ref.Addr != ptr || !instructionPrecedes(ref, load) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func instructionPrecedes(before, after ssa.Instruction) bool {
	block := before.Block()
	if block == nil || block != after.Block() {
		return false
	}
	for _, instr := range block.Instrs {
		if instr == before {
			return true
		}
		if instr == after {
			break
		}
	}
	return false
}

// canElideBytesToStringCopy reports whether a []byte -> string conversion is
// consumed exclusively by a single read-only map lookup, map delete, or string
// comparison in the same basic block with no intervening mutating or
// synchronizing instructions. Such uses never retain the string header and
// cannot observe later mutations to the source byte slice, matching Go's
// slicebytetostringtmp optimization.
func canElideBytesToStringCopy(v *ssa.Convert) bool {
	if v == nil || v.Block() == nil {
		return false
	}
	dst, ok := types.Unalias(v.Type()).Underlying().(*types.Basic)
	if !ok || dst.Kind() != types.String {
		return false
	}
	src, ok := types.Unalias(v.X.Type()).Underlying().(*types.Slice)
	if !ok {
		return false
	}
	elem, ok := types.Unalias(src.Elem()).Underlying().(*types.Basic)
	if !ok || elem.Kind() != types.Byte {
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) != 1 {
		return false
	}
	ref := refs[0]
	if ref.Block() != v.Block() {
		return false
	}
	switch use := ref.(type) {
	case *ssa.Lookup:
		if use.Index != v {
			return false
		}
		if _, ok := types.Unalias(use.X.Type()).Underlying().(*types.Map); !ok {
			return false
		}
	case *ssa.BinOp:
		switch use.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
		default:
			return false
		}
		if use.X != v && use.Y != v {
			return false
		}
	case *ssa.Call:
		if use.Call.IsInvoke() {
			return false
		}
		bi, ok := use.Call.Value.(*ssa.Builtin)
		if !ok || bi.Name() != "delete" || len(use.Call.Args) != 2 || use.Call.Args[1] != v {
			return false
		}
	default:
		return false
	}
	return noMutatingInstrBetween(v, ref)
}

func noMutatingInstrBetween(from, to ssa.Instruction) bool {
	block := from.Block()
	if block == nil || block != to.Block() {
		return false
	}
	seenFrom := false
	for _, instr := range block.Instrs {
		if instr == from {
			seenFrom = true
			continue
		}
		if !seenFrom {
			continue
		}
		if instr == to {
			return true
		}
		switch ins := instr.(type) {
		case *ssa.DebugRef,
			*ssa.Field, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Index,
			*ssa.Extract, *ssa.Slice, *ssa.ChangeType, *ssa.ChangeInterface,
			*ssa.Convert, *ssa.BinOp:
		case *ssa.UnOp:
			if ins.Op == token.ARROW {
				return false
			}
		default:
			return false
		}
	}
	return false
}

// assertNilDerefBase uses pointer-returning checks to rewrite p.bvals. Keep its
// traversal in sync with emitNilDerefBaseCheck, which emits cold failure
// branches without replacing cached addresses for delayed receiver checks.
func (p *context) assertNilDerefBase(b llssa.Builder, addr ssa.Value) {
	switch addr := addr.(type) {
	case *ssa.UnOp:
		if addr.Op != token.MUL || isKnownNonNilAddr(addr.X) || isWrapNilCheckCall(addr.X) {
			return
		}
		p.compileCheckedDeref(b, addr)
	case *ssa.FieldAddr:
		if isKnownNonNilAddr(addr.X) || isWrapNilCheckCall(addr.X) {
			return
		}
		p.assertNilDerefBase(b, addr.X)
		base := p.compileValue(b, addr.X)
		if isPointerGoType(addr.X.Type()) {
			base = b.NilDerefCheck(base)
		}
		p.bvals[addr] = b.FieldAddr(base, addr.Field)
	}
}

func (p *context) jumpTo(v *ssa.Jump) llssa.BasicBlock {
	succs := v.Block().Succs
	return p.coroV2BlockTarget(v.Block(), succs[0])
}

func (p *context) getDebugLocScope(v *ssa.Function, pos token.Pos) *types.Scope {
	if v.Object() == nil {
		return nil
	}
	funcScope := v.Object().(*types.Func).Scope()
	if funcScope == nil {
		return nil
	}
	return funcScope.Innermost(pos)
}

func (p *context) compileInstr(b llssa.Builder, instr ssa.Instruction) {
	if _, ok := p.staticInitInstrs[instr]; ok {
		return
	}
	if p.options.Debug && instr.Parent().Origin() == nil {
		if _, isDebugRef := instr.(*ssa.DebugRef); !isDebugRef {
			scope := p.getDebugLocScope(instr.Parent(), instr.Pos())
			if scope != nil {
				diScope := b.DIScope(p.fn, scope)
				pos := p.fset.Position(instr.Pos())
				b.DISetCurrentDebugLocation(diScope, pos)
			}
		}
	}
	if iv, ok := instr.(instrOrValue); ok {
		p.compileInstrOrValue(b, iv, false)
		return
	}
	switch v := instr.(type) {
	case *ssa.Store:
		if p.coroV2CapturedParam(v.Addr) != nil {
			return
		}
		if _, ok := p.staticInitStores[v]; ok {
			return
		}
		va := v.Addr
		if va, ok := va.(*ssa.IndexAddr); ok {
			if args, ok := p.isVArgs(va.X); ok { // varargs: this is a varargs store
				idx := intVal(va.Index)
				val := v.Val
				if vi, ok := val.(*ssa.MakeInterface); ok {
					val = vi.X
				}
				args[idx] = p.compileValue(b, val)
				return
			}
		}
		if isBlankFieldStore(va) {
			_ = p.compileValue(b, v.Val)
			return
		}
		if p.rewrites != nil {
			if g, ok := va.(*ssa.Global); ok {
				if _, ok := p.rewriteInitStore(v, g); ok {
					return
				}
			}
		}
		ptr := p.compileValue(b, va)
		val := p.compileValue(b, v.Val)
		// Windows access violations report the faulting store PC. Preserve that
		// exact source site for the SEH fault bridge without adding one carrier
		// record per potential pointer store to ELF and Mach-O binaries, whose
		// existing fault paths do not require this Windows-specific metadata.
		if p.prog.Target().GOOS == "windows" && !isKnownNonNilAddr(va) && !isWrapNilCheckCall(va) {
			p.recordPanicSite(b, v.Pos())
		}
		p.emitCoroV2NilDerefCheck(b, va, ptr, v.Pos())
		store := b.Store(ptr, val)
		if p.isRecoverSlotAddr(va) {
			store.SetVolatile(true)
		}
	case *ssa.Jump:
		p.coroV2MaybePreemptBackEdge(v.Block(), v.Pos())
		jmpb := p.jumpTo(v)
		b.Jump(jmpb)
	case *ssa.Return:
		if p.coroV2 != nil {
			p.coroV2Return(b, v)
			return
		}
		runDefers := p.returnNeedsImplicitRunDefers(v)
		if runDefers {
			p.spillImplicitDeferResults(b, v)
			p.recordPanicLocation(b, v.Pos())
			p.emitPCLineLabel(b, p.deferRunPos(v.Pos()))
			b.RunDefers()
		}
		var results []llssa.Expr
		if n := len(v.Results); n > 0 {
			results = make([]llssa.Expr, n)
			for i, r := range v.Results {
				// A deferred call may change a named result independently of the
				// SSA value in Return.Results. An unnamed result, conversely,
				// must retain its pre-defer SSA value even though that value may
				// not dominate the shared RunDefers continuation. Reload either
				// kind from its entry-block storage after RunDefers.
				if runDefers {
					if slot := p.namedResultSlot(i); slot != nil {
						results[i] = b.Load(p.compileValue(b, slot))
						continue
					}
					results[i] = b.Load(p.implicitDeferResultSlot(i))
					continue
				}
				results[i] = p.compileValue(b, r)
			}
		}
		if p.shouldTrackCallerFrames() {
			p.popCallerLocationFrame(b)
		}
		p.leaveExportedLocalContext(b)
		b.Return(results...)
	case *ssa.If:
		p.coroV2MaybePreemptBackEdge(v.Block(), v.Pos())
		succs := v.Block().Succs
		if p.coroV2LiveBlocks != nil {
			if idx, ok := corov2.LiveIfTarget(v.Cond); ok {
				b.Jump(p.coroV2BlockTarget(v.Block(), succs[idx]))
				return
			}
		}
		var cond llssa.Expr
		if p.coroV2 != nil {
			cond = p.coroV2.preemptValue[coroV2LatchValue{v.Block(), v.Cond}]
		}
		if cond == llssa.Nil {
			cond = p.compileValue(b, v.Cond)
		}
		thenb := p.coroV2BlockTarget(v.Block(), succs[0])
		elseb := p.coroV2BlockTarget(v.Block(), succs[1])
		b.If(cond, thenb, elseb)
	case *ssa.MapUpdate:
		m := p.compileValue(b, v.Map)
		key := p.compileValue(b, v.Key)
		val := p.compileValue(b, v.Value)
		p.recordPanicSite(b, v.Pos())
		b.MapUpdate(m, key, val)
	case *ssa.Defer:
		p.checkMethodCallReceiver(b, &v.Call)
		if p.coroV2 != nil {
			p.coroV2Defer(b, v)
			return
		}
		if p.coroV2PlainDefer != nil && v == p.coroV2PlainDefer {
			p.storeCoroV2PlainDeferArgs(b, v, p.coroV2PlainDeferSlot)
			return
		}
		if v.DeferStack != nil {
			p.callDeferStack(b, p.blkInfos[v.Block().Index].Kind, &v.Call, v.DeferStack, v.Parent())
			return
		}
		p.call(b, p.blkInfos[v.Block().Index].Kind, &v.Call)
	case *ssa.Go:
		p.checkMethodCallReceiver(b, &v.Call)
		if p.coroV2Enabled() {
			p.coroV2Go(b, v)
			return
		}
		p.call(b, llssa.Go, &v.Call)
	case *ssa.RunDefers:
		if p.coroV2 != nil {
			p.coroV2RunDefers(b, v)
			return
		}
		if p.coroV2Enabled() {
			if p.coroV2PlainDefer != nil && p.coroV2PlainDefer.Block().Dominates(v.Block()) {
				p.callCoroV2PlainDefer(b, p.coroV2PlainDefer, p.coroV2PlainDeferSlot)
			}
			return
		}
		p.recordPanicLocation(b, v.Pos())
		p.emitPCLineLabel(b, p.deferRunPos(v.Pos()))
		b.RunDefers()
	case *ssa.Panic:
		if p.coroV2 != nil && !p.coroV2.tailOnly {
			p.coroV2Panic(b, v)
			return
		}
		arg := p.compileValue(b, v.X)
		p.recordPanicLocation(b, v.Pos())
		// panic is not a Call instruction, so callEx's statement anchor
		// does not cover it; the panic snapshot attributes the panicking
		// frame to this pc (issue5856 wants the panic line, not the
		// nearest call's).
		p.emitPCLineLabel(b, v.Pos())
		b.Panic(arg)
	case *ssa.Send:
		if p.coroV2 != nil {
			p.coroV2Send(b, v)
			return
		}
		ch := p.compileValue(b, v.Chan)
		x := p.compileValue(b, v.X)
		p.recordPanicSite(b, v.Pos())
		b.Send(ch, x)
	case *ssa.DebugRef:
		if p.options.DebugSymbols && v.Parent().Origin() == nil {
			p.debugRef(b, v)
		}
	default:
		panic(fmt.Sprintf("compileInstr: unknown instr - %T\n", instr))
	}
}

func (p *context) getLocalVariable(b llssa.Builder, fn *ssa.Function, v *types.Var) llssa.DIVar {
	if p.debugDIVars != nil {
		if div, ok := p.debugDIVars[v]; ok {
			return div
		}
	}
	pos := p.fset.Position(v.Pos())
	t := p.type_(v.Type(), llssa.InGo)
	scope := b.DIScope(p.fn, v.Parent())
	div := b.DIVarAuto(scope, pos, v.Name(), t)
	if p.debugDIVars != nil {
		p.debugDIVars[v] = div
	}
	return div
}

func (p *context) compileFunction(v *ssa.Function) (goFn llssa.Function, pyFn llssa.PyObjRef, kind int) {
	// TODO(xsw) v.Pkg == nil: means auto generated function?
	if v.Pkg == p.goPkg || v.Pkg == nil {
		// function in this package
		goFn, pyFn, kind = p.compileFuncDecl(p.pkg, v)
		if kind != ignoredFunc {
			return
		}
	}
	return p.funcOf(v)
}

func (p *context) compileValue(b llssa.Builder, v ssa.Value) llssa.Expr {
	if iv, ok := v.(instrOrValue); ok {
		return p.compileInstrOrValue(b, iv, true)
	}
	switch v := v.(type) {
	case *ssa.Parameter:
		if val, ok := p.bvals[v]; ok {
			return val
		}
		if p.coroV2SpecParamIdx != nil {
			if idx, ok := p.coroV2SpecParamIdx[v]; ok {
				return b.Param(idx)
			}
		}
		fn := v.Parent()
		for idx, param := range fn.Params {
			if param == v {
				return b.Param(idx)
			}
		}
	case *ssa.Function:
		if _, _, ftype := p.funcName(v); ftype == llgoInstr {
			v = ssawrap.MakeCallWrapper(p.goProg, v)
		}
		if p.coroV2Enabled() {
			if p.inCFunc {
				if p.coroV2FuncIsAsync(v) {
					aFn, _, ftype := p.compileFunction(v)
					if ftype == goFunc && aFn != nil {
						_, plainName, _ := p.funcName(v)
						sig := p.patchType(v.Signature).(*types.Signature)
						bridge := p.pkg.EmitCoroV2AsyncToPlainBridge(plainName, sig, aFn)
						return bridge.Expr
					}
				}
			} else if expr, ok := p.coroV2FuncVal(v); ok {
				return expr
			}
		}
		aFn, pyFn, _ := p.compileFunction(v)
		if aFn != nil {
			return aFn.Expr
		}
		return pyFn.Expr
	case *ssa.Global:
		varName := v.Name()
		val := p.varOf(b, v)
		if isCgoVar(varName) {
			p.cgoSymbols = append(p.cgoSymbols, val.Name())
		}
		if p.options.DebugSymbols && p.localityAllowsGlobalDebug(v) {
			pos := p.fset.Position(v.Pos())
			b.DIGlobal(val, v.Name(), pos)
		}
		return val
	case *ssa.Const:
		t := types.Default(v.Type())
		bg := llssa.InGo
		if p.inCFunc {
			bg = llssa.InC
		}
		return b.Const(v.Value, p.type_(t, bg))
	case *ssa.FreeVar:
		if val, ok := p.bvals[v]; ok {
			return val
		}
		fn := v.Parent()
		for idx, freeVar := range fn.FreeVars {
			if freeVar == v {
				if p.canElideZeroSizedClosureEnv(fn) {
					return p.elidedZeroSizedFreeVar(b, v)
				}
				return p.fn.FreeVar(b, idx)
			}
		}
	}
	panic(fmt.Sprintf("compileValue: unknown value - %T\n", v))
}

// isBlankFieldStore also recognizes stores into descendants of an aggregate
// blank field. IndexAddr is followed only through an array's in-place storage,
// never through a slice header into its separately allocated backing array.
// The caller still evaluates the stored value for side effects.
func isBlankFieldStore(addr ssa.Value) bool {
	for {
		switch current := addr.(type) {
		case *ssa.FieldAddr:
			_, st, ok := fieldAddrStruct(current)
			if !ok {
				return false
			}
			if st.Field(current.Field).Name() == "_" {
				return true
			}
			addr = current.X
		case *ssa.IndexAddr:
			if current.X == nil || current.X.Type() == nil {
				return false
			}
			ptr, ok := current.X.Type().Underlying().(*types.Pointer)
			if !ok {
				return false
			}
			if _, ok := ptr.Elem().Underlying().(*types.Array); !ok {
				return false
			}
			addr = current.X
		default:
			return false
		}
	}
}

const rangeOverFuncYieldSynthetic = "range-over-func yield"

func (p *context) rangeFuncCallNeedsDeferDrain(call *ssa.CallCommon) bool {
	for _, arg := range call.Args {
		closure, ok := arg.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		fn, ok := closure.Fn.(*ssa.Function)
		if !ok || fn.Synthetic != rangeOverFuncYieldSynthetic {
			continue
		}
		if p.functionHasExplicitStackDefer(fn) {
			return true
		}
	}
	return false
}

// Explicit defer stacks live in nested yield closures, but their drain point
// belongs to the enclosing function immediately after the rangefunc call.
func (p *context) functionHasExplicitStackDefer(fn *ssa.Function) bool {
	if p.stackDefers == nil {
		p.stackDefers = make(map[*ssa.Function]bool)
	}
	return p.functionHasExplicitStackDeferSeen(fn, make(map[*ssa.Function]bool))
}

func (p *context) functionHasExplicitStackDeferSeen(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if fn == nil || seen[fn] {
		return false
	}
	if p.stackDefers == nil {
		p.stackDefers = make(map[*ssa.Function]bool)
	}
	if has, ok := p.stackDefers[fn]; ok {
		return has
	}
	seen[fn] = true
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if d, ok := instr.(*ssa.Defer); ok && d.DeferStack != nil {
				p.stackDefers[fn] = true
				return true
			}
		}
	}
	for _, child := range fn.AnonFuncs {
		if p.functionHasExplicitStackDeferSeen(child, seen) {
			p.stackDefers[fn] = true
			return true
		}
	}
	p.stackDefers[fn] = false
	return false
}

// deferRunPos is where gc attributes a deferred function's caller frame:
// the function's closing brace — defers run at function exit, not at the
// defer statement (goroot issue14646, issue5856).
func (p *context) deferRunPos(fallback token.Pos) token.Pos {
	if p.goFn != nil {
		switch syntax := p.goFn.Syntax().(type) {
		case *ast.FuncDecl:
			if syntax.Body != nil && syntax.Body.Rbrace.IsValid() {
				return syntax.Body.Rbrace
			}
		case *ast.FuncLit:
			if syntax.Body != nil && syntax.Body.Rbrace.IsValid() {
				return syntax.Body.Rbrace
			}
		}
	}
	return fallback
}

// prepareImplicitDeferResults reserves entry-block storage for unnamed return
// values that must survive the shared range-defer dispatcher. Named results
// already have source-level slots that deferred calls are allowed to update.
func (p *context) prepareImplicitDeferResults(b llssa.Builder, fn *ssa.Function) {
	p.implicitDeferResults = nil
	if !p.functionHasExplicitStackDeferInAnon(fn) {
		return
	}
	results := fn.Signature.Results()
	p.implicitDeferResults = make([]llssa.Expr, results.Len())
	for i := 0; i < results.Len(); i++ {
		if p.namedResultSlot(i) == nil {
			p.implicitDeferResults[i] = b.Alloc(p.type_(results.At(i).Type(), llssa.InGo), false)
		}
	}
}

// spillImplicitDeferResults stores unnamed return values before RunDefers so
// its continuation can reload the pre-defer values from entry-block slots.
func (p *context) spillImplicitDeferResults(b llssa.Builder, ret *ssa.Return) {
	for i, result := range ret.Results {
		if p.namedResultSlot(i) == nil {
			b.Store(p.implicitDeferResultSlot(i), p.compileValue(b, result))
		}
	}
}

// implicitDeferResultSlot makes the entry-block preparation invariant explicit:
// compileBlock visits block 0 before any return block and reserves every unnamed
// result slot needed by the same memoized defer predicate used at the return.
func (p *context) implicitDeferResultSlot(index int) llssa.Expr {
	if index < 0 || index >= len(p.implicitDeferResults) {
		panic(fmt.Sprintf("missing implicit defer result slot %d", index))
	}
	slot := p.implicitDeferResults[index]
	if slot.IsNil() {
		panic(fmt.Sprintf("missing implicit defer result slot %d", index))
	}
	return slot
}

func (p *context) returnNeedsImplicitRunDefers(ret *ssa.Return) bool {
	fn := ret.Parent()
	if fn == nil || fn.Synthetic != "" || ret.Block() == fn.Recover {
		return false
	}
	if previousNonDebugInstrIsRunDefers(ret) {
		return false
	}
	return p.functionHasExplicitStackDeferInAnon(fn)
}

// namedResultSlot returns the allocation for fn's named result at index.
// The SSA Function API exposes result variables through their source-level
// Alloc instructions, while Return.Results only exposes the values currently
// used to form a particular return tuple.
func (p *context) namedResultSlot(index int) *ssa.Alloc {
	fn := p.goFn
	if fn == nil || index < 0 || index >= fn.Signature.Results().Len() {
		return nil
	}
	result := fn.Signature.Results().At(index)
	if result.Name() == "" {
		return nil
	}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			alloc, ok := instr.(*ssa.Alloc)
			if ok && alloc.Comment == result.Name() && alloc.Pos() == result.Pos() {
				return alloc
			}
		}
	}
	return nil
}

func previousNonDebugInstrIsRunDefers(ret *ssa.Return) bool {
	block := ret.Block()
	if block == nil {
		return false
	}
	for i := len(block.Instrs) - 1; i >= 0; i-- {
		instr := block.Instrs[i]
		if instr == ret {
			continue
		}
		if _, ok := instr.(*ssa.DebugRef); ok {
			continue
		}
		_, ok := instr.(*ssa.RunDefers)
		return ok
	}
	return false
}

func (p *context) functionHasExplicitStackDeferInAnon(fn *ssa.Function) bool {
	if p.anonDefers == nil {
		p.anonDefers = make(map[*ssa.Function]bool)
	}
	return p.functionHasExplicitStackDeferInAnonSeen(fn, make(map[*ssa.Function]bool))
}

func (p *context) functionHasExplicitStackDeferInAnonSeen(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if fn == nil || seen[fn] {
		return false
	}
	if p.anonDefers == nil {
		p.anonDefers = make(map[*ssa.Function]bool)
	}
	if has, ok := p.anonDefers[fn]; ok {
		return has
	}
	seen[fn] = true
	for _, child := range fn.AnonFuncs {
		if p.functionHasExplicitStackDeferSeen(child, seen) {
			p.anonDefers[fn] = true
			return true
		}
	}
	p.anonDefers[fn] = false
	return false
}

func (p *context) compileVArg(ret []llssa.Expr, b llssa.Builder, v ssa.Value) []llssa.Expr {
	_ = b
	switch v := v.(type) {
	case *ssa.Slice: // varargs: this is a varargs slice
		if args, ok := p.isVArgs(v.X); ok {
			return append(ret, args...)
		}
	case *ssa.Const:
		if v.Value == nil {
			return ret
		}
	case *ssa.Parameter:
		if llssa.HasNameValist(v.Parent().Signature) {
			return ret
		}
	}
	panic(fmt.Sprintf("compileVArg: unknown value - %T\n", v))
}

func (p *context) compileValues(b llssa.Builder, vals []ssa.Value, hasVArg int) []llssa.Expr {
	n := len(vals) - hasVArg
	ret := make([]llssa.Expr, n)
	for i := 0; i < n; i++ {
		ret[i] = p.compileValue(b, vals[i])
	}
	if hasVArg > 0 {
		ret = p.compileVArg(ret, b, vals[n])
	}
	return ret
}

// -----------------------------------------------------------------------------

// Patch is a patch of some package.
type Patch struct {
	Alt   *ssa.Package
	Types *types.Package
}

// Patches is patches of some packages.
type Patches = map[string]Patch

// NewPackage compiles a Go package to LLVM IR package.
// Deprecated: use NewPackageExWithEmbedMetaOptions with explicit Options.
func NewPackage(prog llssa.Program, pkg *ssa.Package, files []*ast.File) (ret llssa.Package, err error) {
	ret, _, err = NewPackageEx(prog, nil, nil, pkg, files)
	return
}

// NewPackageEx and NewPackage compile as a one-shot compilation: each
// call gets fresh caller-tracking memoization. Multi-package drivers
// use NewPackageExWithEmbed with a shared CallerTracking instead.

// NewPackageEx compiles a Go package to LLVM IR package.
//
// Parameters:
//   - prog: target LLVM SSA program context
//   - patches: optional package patches applied during compilation
//   - rewrites: per-package string initializers rewritten at compile time
//   - pkg: SSA package to compile
//   - files: parsed AST files that belong to the package
//
// The rewrites map uses short variable names (without package qualifier) and
// only affects string-typed globals defined in the current package.
// Deprecated: use NewPackageExWithEmbedMetaOptions with explicit Options.
func NewPackageEx(prog llssa.Program, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File) (ret llssa.Package, externs []string, err error) {
	return newPackageEx(prog, nil, patches, rewrites, pkg, files, nil, false, Options{})
}

// NewPackageExWithEmbed compiles a package using pre-loaded go:embed metadata.
//
// This avoids re-scanning directives when the caller already loaded them.
// ct carries the compilation-scoped caller-tracking memoization; drivers
// compiling multiple packages pass the same instance for every package
// of one compilation (like patches). nil means one-shot: a fresh
// instance is created for this call.
// Deprecated: use NewPackageExWithEmbedMetaOptions with explicit Options.
func NewPackageExWithEmbed(prog llssa.Program, ct *CallerTracking, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File, embedMap goembed.VarMap) (ret llssa.Package, externs []string, err error) {
	return newPackageEx(prog, ct, patches, rewrites, pkg, files, &embedMap, false, Options{})
}

// NewPackageExWithEmbedMeta compiles a package and optionally collects metadata.
// Deprecated: use NewPackageExWithEmbedMetaOptions with explicit Options.
func NewPackageExWithEmbedMeta(prog llssa.Program, ct *CallerTracking, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File, embedMap goembed.VarMap, metaCollect bool) (ret llssa.Package, externs []string, err error) {
	return newPackageEx(prog, ct, patches, rewrites, pkg, files, &embedMap, metaCollect, Options{})
}

// NewPackageExWithEmbedMetaOptions is NewPackageExWithEmbedMeta with explicit
// per-package frontend options.
func NewPackageExWithEmbedMetaOptions(prog llssa.Program, ct *CallerTracking, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File, embedMap goembed.VarMap, metaCollect bool, options Options) (ret llssa.Package, externs []string, err error) {
	return newPackageEx(prog, ct, patches, rewrites, pkg, files, &embedMap, metaCollect, options)
}

func newPackageEx(prog llssa.Program, ct *CallerTracking, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File, embedMap *goembed.VarMap, metaCollect bool, options Options) (ret llssa.Package, externs []string, err error) {
	pkgProg := pkg.Prog
	pkgTypes := pkg.Pkg
	oldTypes := pkgTypes
	pkgName, pkgPath := pkgTypes.Name(), llssa.PathOf(pkgTypes)
	patch, hasPatch := patches[pkgPath]
	if hasPatch {
		pkgTypes = patch.Types
		pkg.Pkg = pkgTypes
		patch.Alt.Pkg = pkgTypes
	}
	if !options.PreloadedSyntax {
		if err = ParsePkgSyntaxWithOptions(prog, pkgProg.Fset, pkgTypes, files, options); err != nil {
			return nil, nil, err
		}
	}
	if err = prog.ValidateLocalitiesFor(pkgTypes); err != nil {
		return nil, nil, err
	}
	if err = validateLocalInitializers(prog, pkgTypes); err != nil {
		return nil, nil, err
	}
	if pkgPath == llssa.PkgRuntime {
		prog.SetRuntime(pkgTypes)
	}
	ret = prog.NewPackageEx(pkgName, pkgPath, metaCollect)
	if options.Debug {
		ret.InitDebug(pkgName, pkgPath, pkgProg.Fset)
		defer ret.FinalizeDebug()
	}

	if ct == nil {
		ct = NewCallerTracking()
	}
	ctx := &context{
		prog:             prog,
		pkg:              ret,
		fset:             pkgProg.Fset,
		goProg:           pkgProg,
		goTyps:           pkgTypes,
		goPkg:            pkg,
		files:            files,
		patches:          patches,
		options:          options,
		skips:            make(map[string]none),
		vargs:            make(map[*ssa.Alloc][]llssa.Expr),
		funcs:            make(map[*ssa.Function]llssa.Function),
		linkOnceFns:      make(map[*ssa.Function]none),
		recoverFacts:     ct.recoverAnalysis(),
		coroV2Analyzer:   ct.coroV2Analyzer(makeCoroV2Resolver(prog, pkgProg, patches)),
		addrOfFieldAddrs: collectAddrOfFieldSelectors(files),
		loaded: map[*types.Package]*pkgInfo{
			types.Unsafe: {kind: PkgDeclOnly}, // TODO(xsw): PkgNoInit or PkgDeclOnly?
		},
		cgoSymbols: make([]string, 0, 128),
		rewrites:   rewrites,

		trackCallerFrames:  filesUseRuntimeCaller(files) || packageUsesRuntimeCaller(ct, pkg),
		runtimeCallerFuncs: runtimeCallerFuncSet(ct, pkg),
		panicSiteFuncs:     recoverPanicSiteFuncSet(ct, pkg),
	}
	if embedMap != nil {
		ctx.embedMap = *embedMap
	} else {
		ctx.embedMap, err = goembed.LoadDirectives(ctx.fset, files)
		if err != nil {
			panic(err)
		}
	}
	ctx.initPyModule()
	ctx.initFiles(pkgPath, files, pkgName == "C")
	ctx.prog.SetPatch(ctx.patchType)
	ctx.prog.SetCompileMethods(ctx.checkCompileMethods)
	ret.SetResolveLinkname(ctx.resolveLinkname)

	if hasPatch {
		skips := ctx.skips
		typepatch.Merge(pkgTypes, oldTypes, skips, ctx.skipall)
		ctx.skips = nil
		ctx.state = pkgInPatch
		if _, ok := skips["init"]; ok || ctx.skipall {
			ctx.state |= pkgFNoOldInit
		}
		processPkg(ctx, ret, patch.Alt)
		ctx.state = pkgHasPatch
		ctx.skips = skips
	}
	if !ctx.skipall {
		processPkg(ctx, ret, pkg)
	}
	for len(ctx.inits) > 0 {
		inits := ctx.inits
		ctx.inits = nil
		for _, ini := range inits {
			ini()
		}
	}
	if fn := ctx.initAfter; fn != nil {
		ctx.initAfter = nil
		fn()
	}
	ret.MaterializePreserveSyms()
	if metaCollect {
		if err := ret.FinishMetaCollection(); err != nil {
			return nil, nil, fmt.Errorf("build meta for %s: %w", pkgPath, err)
		}
	}
	externs = ctx.cgoSymbols
	return
}

func initFnNameOfHasPatch(name string) string {
	return name + "$hasPatch"
}

func processPkg(ctx *context, ret llssa.Package, pkg *ssa.Package) {
	type namedMember struct {
		name string
		val  ssa.Member
	}

	ctx.collectStaticGlobalInits(pkg)
	ctx.collectInitStructValues(pkg)
	ctx.collectCoroV2UnsafeGlobalAddrs(pkg)

	members := make([]*namedMember, 0, len(pkg.Members))
	skips := ctx.skips
	for name, v := range pkg.Members {
		if _, ok := skips[name]; !ok {
			members = append(members, &namedMember{name, v})
		}
	}
	sort.Slice(members, func(i, j int) bool {
		return members[i].name < members[j].name
	})
	localGlobals := make([]*ssa.Global, 0)
	for _, m := range members {
		global, ok := m.val.(*ssa.Global)
		if !ok || isCgoFuncPtrVar(global.Name()) {
			continue
		}
		localGlobals = append(localGlobals, global)
	}
	// Address accessors and replay guards must exist before any function body
	// can reference a local package variable, regardless of member sort order.
	ctx.prepareLocalVariables(ret, localGlobals)

	for _, m := range members {
		member := m.val
		switch member := member.(type) {
		case *ssa.Function:
			if strings.HasSuffix(member.Name(), "_trampoline") {
				continue
			}
			if member.TypeParams() != nil || member.TypeArgs() != nil {
				// TODO(xsw): don't compile generic functions
				// Do not try to build generic (non-instantiated) functions.
				continue
			}
			ctx.compileFuncDecl(ret, member)
		case *ssa.Type:
			ctx.compileType(ret, member)
		case *ssa.Global:
			if !isCgoFuncPtrVar(member.Name()) {
				ctx.compileGlobal(ret, member)
			}
		}
	}
}

func (p *context) type_(typ types.Type, bg llssa.Background) llssa.Type {
	return p.prog.Type(p.patchType(typ), bg)
}

func (p *context) patchType(typ types.Type) (r types.Type) {
	r, _ = p._patchType(typ)
	return
}

func (p *context) _patchType(typ types.Type) (types.Type, bool) {
	switch typ := typ.(type) {
	case *types.Pointer:
		if t, ok := p._patchType(typ.Elem()); ok {
			return types.NewPointer(t), true
		}
	case *types.Slice:
		if t, ok := p._patchType(typ.Elem()); ok {
			return types.NewSlice(t), true
		}
	case *types.Array:
		if t, ok := p._patchType(typ.Elem()); ok {
			return types.NewArray(t, typ.Len()), true
		}
	case *types.Map:
		var patched bool
		key := typ.Key()
		elem := typ.Elem()
		if t, ok := p._patchType(key); ok {
			key = t
			patched = true
		}
		if t, ok := p._patchType(elem); ok {
			elem = t
			patched = true
		}
		if patched {
			return types.NewMap(key, elem), true
		}
	case *types.Chan:
		if t, ok := p._patchType(typ.Elem()); ok {
			return types.NewChan(typ.Dir(), t), true
		}
	case *types.Struct:
		var patched bool
		vars := make([]*types.Var, typ.NumFields())
		tags := make([]string, typ.NumFields())
		for i := 0; i < typ.NumFields(); i++ {
			v := typ.Field(i)
			if t, ok := p._patchType(v.Type()); ok {
				vars[i] = types.NewField(v.Pos(), v.Pkg(), v.Name(), t, v.Anonymous())
				patched = true
			} else {
				vars[i] = v
			}
			tags[i] = typ.Tag(i)
		}
		if patched {
			return types.NewStruct(vars, tags), true
		}
	case *types.Named:
		if t, ok := p.patchLocalGenericNamed(typ); ok {
			return t, true
		}
		o := typ.Obj()
		if pkg := o.Pkg(); pkg != nil {
			if typepatch.IsPatched(pkg) {
				if patch, ok := p.patches[pkg.Path()]; ok {
					if obj := patch.Types.Scope().Lookup(o.Name()); obj != nil {
						raw := p.prog.Type(instantiate(obj.Type(), typ), llssa.InGo).RawType()
						return raw, typ != raw
					}
				}
			} else if p.coroV2Enabled() && strings.HasPrefix(pkg.Path(), "github.com/xgo-dev/llgo/runtime/internal/lib/") {
				// Map patch.Alt named types (e.g. runtime/internal/lib/reflect.Value)
				// onto patch.Types so AvailableExternally emission of patched stdlib
				// helpers matches the caller's patched type identity.
				if patch, ok := p.patches[llssa.PathOf(pkg)]; ok && patch.Types != nil && pkg != patch.Types {
					if obj := patch.Types.Scope().Lookup(o.Name()); obj != nil {
						raw := p.prog.Type(instantiate(obj.Type(), typ), llssa.InGo).RawType()
						return raw, typ != raw
					}
				}
			}
		}
	case *types.Tuple:
		var patched bool
		vars := make([]*types.Var, typ.Len())
		for i := 0; i < typ.Len(); i++ {
			v := typ.At(i)
			if t, ok := p._patchType(v.Type()); ok {
				vars[i] = types.NewVar(v.Pos(), v.Pkg(), v.Name(), t)
				patched = true
			} else {
				vars[i] = v
			}
		}
		if patched {
			return types.NewTuple(vars...), true
		}
	case *types.Signature:
		params, ok1 := p._patchType(typ.Params())
		results, ok2 := p._patchType(typ.Results())
		if ok1 || ok2 {
			return types.NewSignature(typ.Recv(), params.(*types.Tuple), results.(*types.Tuple), typ.Variadic()), true
		}
	}
	return typ, false
}

func (p *context) patchLocalGenericNamed(t *types.Named) (*types.Named, bool) {
	if p.goFn == nil || len(p.goFn.TypeArgs()) == 0 || !p.isGenericLocalType(t.Obj()) {
		return nil, false
	}
	if isPatchedLocalGenericName(t.Obj().Name()) {
		return nil, false
	}
	// The generated name already carries the local type's complete identity.
	// Keep this detached object positionless so ABI naming does not append a
	// loader-relative token.Pos that changes between package-cache processes.
	obj := types.NewTypeName(token.NoPos, t.Obj().Pkg(), p.localNamedName(t, false), nil)
	return types.NewNamed(obj, t.Underlying(), nil), true
}

func isPatchedLocalGenericName(name string) bool {
	// The patched name embeds type arguments in brackets. Go identifiers cannot
	// contain '[', so this also prevents repeatedly expanding the generated name.
	return strings.Contains(name, "[")
}

func (p *context) localNamedName(t *types.Named, suffix bool) string {
	obj := t.Obj()
	name := obj.Name()
	if isPatchedLocalGenericName(name) {
		return name
	}
	outer := p.localTypeOuterArgs(obj)
	own := typeListArgs(t.TypeArgs(), p.typeArgName)
	switch {
	case len(outer) != 0 && len(own) != 0:
		name += "[" + strings.Join(outer, ",") + ";" + strings.Join(own, ",") + "]"
	case len(outer) != 0:
		name += "[" + strings.Join(outer, ",") + "]"
	case len(own) != 0:
		name += "[" + strings.Join(own, ",") + "]"
	}
	if suffix {
		if n := p.localTypeOrdinal(obj); n != 0 {
			name += "·" + strconv.Itoa(n)
		}
	}
	return name
}

func (p *context) localTypeOuterArgs(obj types.Object) []string {
	// localNamedName is also used by non-local type arguments, so keep this
	// guard here even though patchLocalGenericNamed has already checked it.
	if p.goFn == nil || len(p.goFn.TypeArgs()) == 0 || !p.isGenericLocalType(obj) {
		return nil
	}
	args := p.goFn.TypeArgs()
	ret := make([]string, len(args))
	for i, arg := range args {
		ret[i] = p.typeArgName(arg)
	}
	return ret
}

func typeListArgs(list *types.TypeList, nameOf func(types.Type) string) []string {
	if list == nil {
		return nil
	}
	ret := make([]string, list.Len())
	for i := 0; i < list.Len(); i++ {
		ret[i] = nameOf(list.At(i))
	}
	return ret
}

func (p *context) typeArgName(t types.Type) string {
	// Keep this formatter aligned with ssa/abi.typeArgString; this variant must
	// additionally encode local generic type names while patching frontend types.
	switch t := t.(type) {
	case *types.Alias:
		return p.typeArgName(types.Unalias(t))
	case *types.Basic:
		return t.String()
	case *types.Named:
		name := p.localNamedName(t, p.isLocalType(t.Obj()))
		if pkg := t.Obj().Pkg(); pkg != nil {
			return reflectTypeArgPkgPath(pkg) + "." + name
		}
		return name
	case *types.Pointer:
		return "*" + p.typeArgName(t.Elem())
	case *types.Slice:
		return "[]" + p.typeArgName(t.Elem())
	case *types.Array:
		return fmt.Sprintf("[%v]%s", t.Len(), p.typeArgName(t.Elem()))
	case *types.Map:
		return fmt.Sprintf("map[%s]%s", p.typeArgName(t.Key()), p.typeArgName(t.Elem()))
	case *types.Chan:
		s := chanDirName(t.Dir())
		elem := p.typeArgName(t.Elem())
		if t.Dir() == types.SendRecv {
			if ch, ok := t.Elem().(*types.Chan); ok && ch.Dir() == types.RecvOnly {
				elem = "(" + elem + ")"
			}
		}
		return fmt.Sprintf("%s %s", s, elem)
	default:
		return types.TypeString(t, reflectTypeArgPkgPath)
	}
}

func chanDirName(dir types.ChanDir) string {
	switch dir {
	case types.SendRecv:
		return "chan"
	case types.SendOnly:
		return "chan<-"
	case types.RecvOnly:
		return "<-chan"
	default:
		panic("invalid channel direction")
	}
}

func reflectTypeArgPkgPath(pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	if pkg.Path() == "command-line-arguments" && pkg.Name() != "" {
		return pkg.Name()
	}
	return llssa.PathOf(pkg)
}

func (p *context) isGenericLocalType(obj types.Object) bool {
	if !p.isLocalType(obj) {
		return false
	}
	if obj.Parent() == nil {
		return p.inCurrentFunction(obj.Pos())
	}
	for scope := obj.Parent(); scope != nil; scope = scope.Parent() {
		if pkg := obj.Pkg(); pkg != nil && scope == pkg.Scope() {
			return false
		}
		if scopeHasTypeParams(scope) {
			return true
		}
	}
	return false
}

func (p *context) isLocalType(obj types.Object) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	parent := obj.Parent()
	if parent == nil {
		return obj.Pos().IsValid()
	}
	return parent != obj.Pkg().Scope()
}

func scopeHasTypeParams(scope *types.Scope) bool {
	for _, name := range scope.Names() {
		if isTypeParamObject(scope.Lookup(name)) {
			return true
		}
	}
	return false
}

func (p *context) localTypeOrdinal(obj types.Object) int {
	scope := obj.Parent()
	if scope == nil || !obj.Pos().IsValid() {
		return p.localTypeOrdinalBySyntax(obj.Pos())
	}
	n := 0
	for _, name := range scope.Names() {
		o := scope.Lookup(name)
		if _, ok := o.(*types.TypeName); !ok || isTypeParamObject(o) {
			continue
		}
		if pos := o.Pos(); pos.IsValid() && pos <= obj.Pos() {
			n++
		}
	}
	return n
}

func (p *context) inCurrentFunction(pos token.Pos) bool {
	return p.enclosingFunctionSyntax(pos) != nil
}

func (p *context) localTypeOrdinalBySyntax(pos token.Pos) int {
	syntax := p.enclosingFunctionSyntax(pos)
	if syntax == nil {
		return 0
	}
	n := 0
	ast.Inspect(syntax, func(node ast.Node) bool {
		spec, ok := node.(*ast.TypeSpec)
		if !ok {
			return true
		}
		if spec.Name != nil && spec.Name.Pos().IsValid() && spec.Name.Pos() <= pos {
			n++
		}
		return true
	})
	return n
}

func (p *context) enclosingFunctionSyntax(pos token.Pos) ast.Node {
	if !pos.IsValid() {
		return nil
	}
	// Instantiated local types may lose their scope parent while a nested
	// closure still refers to a declaration in its enclosing generic function.
	for fn := p.goFn; fn != nil; fn = fn.Parent() {
		syntaxFn := fn
		if origin := fn.Origin(); origin != nil {
			syntaxFn = origin
		}
		if syntax := syntaxFn.Syntax(); syntax != nil && syntax.Pos() <= pos && pos <= syntax.End() {
			return syntax
		}
	}
	return nil
}

func isTypeParamObject(obj types.Object) bool {
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return false
	}
	_, ok = tn.Type().(*types.TypeParam)
	return ok
}

func instantiate(orig types.Type, t *types.Named) (typ types.Type) {
	typ, _ = llssa.Instantiate(orig, t)
	return
}

func (p *context) resolveLinkname(name string) string {
	if link, ok := p.prog.Linkname(name); ok {
		prefix, ltarget, _ := strings.Cut(link, ".")
		if prefix != "C" {
			panic("resolveLinkname: invalid link: " + link)
		}
		return ltarget
	}
	return name
}

// checkCompileMethods ensures that methods referenced from ABI method tables
// are available to the linker. Generic instances and anonymous structural
// types are emitted in the current SSA package. Package-level non-generic
// named types normally have source methods emitted by their defining package,
// but promoted wrappers can be synthesized only when a use-site asks for a
// method table, so emit those wrappers on demand.
func (p *context) checkCompileMethods(pkg llssa.Package, typ types.Type) {
	nt := typ
retry:
	switch t := types.Unalias(nt).(type) {
	case *types.Named:
		if t.TypeArgs() == nil {
			obj := t.Obj()
			// skip package-level type
			if obj.Parent() == obj.Pkg().Scope() {
				p.compileSyntheticMethods(pkg, typ)
				return
			}
		}
		p.compileMethods(pkg, typ)
	case *types.Struct:
		p.compileMethods(pkg, typ)
	case *types.Pointer:
		nt = t.Elem()
		goto retry
	}
}

// -----------------------------------------------------------------------------
