package cl

import (
	"fmt"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/corov2"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
)

// coroV2FuncState tracks per-function lowering state while compiling one Async
// coroutine function in Route B mode.
type coroV2FuncState struct {
	coro      *llssa.CoroV2Builder
	fn        llssa.Function
	goFn      *ssa.Function
	origSig   *types.Signature
	lpadBlk   llvm.BasicBlock
	unwindBlk llvm.BasicBlock

	// Recover token bound at entry of a deferred function that calls recover().
	recoverTok llvm.Value

	// Frame-local defer stack (lazily created when the function contains Defer
	// or RunDefers).
	deferHead    llvm.Value // alloca ptr (*deferNode)
	deferInUnw   llvm.Value // alloca i1
	deferRetIdx  llvm.Value // alloca i32
	runDefersBlk llvm.BasicBlock
	deferSites   []coroV2DeferSite
	deferConts   []llvm.BasicBlock
}

type coroV2DeferKind uint8

const (
	coroDeferDirectPlain coroV2DeferKind = iota
	coroDeferDirectAsync
	coroDeferClosure
	coroDeferIface
	coroDeferBuiltin
)

type coroV2DeferSite struct {
	id          uint32
	kind        coroV2DeferKind
	nodeTy      llssa.Type
	fnExpr      llssa.Expr       // static target (for direct calls)
	origSig     *types.Signature // original Go signature
	builtinName string           // for defer close/delete/print/println/copy/clear
	argTypes    []llssa.Type
	hasDynFn    bool // true when node field 2 stores closure or imethod pair
	line        uint32
}

func (p *context) coroV2Enabled() bool {
	return p.options.CoroV2 && p.prog.CoroV2Enabled()
}

func (p *context) coroV2FuncIsAsync(f *ssa.Function) bool {
	if !p.coroV2Enabled() || f == nil {
		return false
	}
	if p.pkg != nil && corov2.IsRuntimeCorePkg(p.pkg.Path()) {
		return false
	}
	if p.coroV2Analyzer == nil {
		p.coroV2Analyzer = corov2.NewAnalyzerWithResolver(makeCoroV2Resolver(p.prog, p.goProg, p.patches))
	}
	if len(f.Blocks) == 0 {
		if _, name, ftype := p.funcName(f); ftype == goFunc && corov2.IsAlwaysSuspendSymbol(name) {
			return true
		}
	}
	return p.coroV2Analyzer.MaySuspend(f)
}

// makeCoroV2Resolver builds a concurrency-safe function resolver shared across
// all package compilation workers. It maps functions in patched stdlib packages
// (e.g. reflect, runtime -> runtime/internal/lib/*) and bodyless //go:linkname
// declarations to their real compiled SSA bodies so callers and definitions
// always compute the exact same MaySuspend bit.
func makeCoroV2Resolver(llProg llssa.Program, ssaProg *ssa.Program, patches Patches) func(*ssa.Function) *ssa.Function {
	return func(f *ssa.Function) *ssa.Function {
		if f == nil {
			return nil
		}
		// 1. Resolve patched packages (e.g. reflect, runtime) using immutable
		// patch.Alt.Members so concurrent package compilation never races.
		// Use llssa.PathOf because compiling a patched package rewrites
		// pkg.Pkg to patch.Types whose raw Path() carries the alt prefix.
		if f.Pkg != nil && f.Pkg.Pkg != nil && len(patches) > 0 {
			if patch, ok := patches[llssa.PathOf(f.Pkg.Pkg)]; ok && patch.Alt != nil && patch.Alt != f.Pkg {
				if resolved := resolveCoroV2InPatchedPkg(ssaProg, patch, f); resolved != nil {
					return resolved
				}
			}
		}
		// 2. Resolve bodyless cross-package //go:linkname declarations.
		if len(f.Blocks) == 0 && f.Parent() == nil && f.Pkg != nil && f.Pkg.Pkg != nil && llProg != nil {
			orgName := funcName(f.Pkg.Pkg, f, false)
			if target, ok := llProg.Linkname(orgName); ok {
				if dot := strings.LastIndexByte(target, '.'); dot > 0 {
					targetPkgPath := target[:dot]
					targetShort := target[dot+1:]
					if patch, ok := patches[targetPkgPath]; ok && patch.Alt != nil {
						if tf := patch.Alt.Func(targetShort); tf != nil && len(tf.Blocks) > 0 {
							return tf
						}
					}
					if ssaProg != nil {
						for _, spkg := range ssaProg.AllPackages() {
							if spkg != nil && spkg.Pkg != nil && spkg.Pkg.Path() == targetPkgPath {
								if tf := spkg.Func(targetShort); tf != nil && len(tf.Blocks) > 0 {
									return tf
								}
								break
							}
						}
					}
				}
			}
		}
		return f
	}
}

func resolveCoroV2InPatchedPkg(prog *ssa.Program, patch Patch, f *ssa.Function) *ssa.Function {
	if patch.Alt == nil || f == nil {
		return nil
	}
	if f.Signature == nil || f.Signature.Recv() == nil {
		if tf := patch.Alt.Func(f.Name()); tf != nil {
			return tf
		}
		return nil
	}
	recvTy := f.Signature.Recv().Type()
	named := recvNamedOk(recvTy)
	if named == nil || named.Obj() == nil {
		return nil
	}
	st := patch.Alt.Type(named.Obj().Name())
	if st == nil || prog == nil {
		return nil
	}
	origNamed, ok := st.Type().(*types.Named)
	if !ok {
		return nil
	}
	for i := 0; i < origNamed.NumMethods(); i++ {
		m := origNamed.Method(i)
		if m.Name() == f.Name() {
			if tf := prog.FuncValue(m); tf != nil {
				return tf
			}
			break
		}
	}
	t := types.Type(origNamed)
	if _, isPtr := types.Unalias(recvTy).(*types.Pointer); isPtr {
		t = types.NewPointer(t)
	}
	if sel := types.NewMethodSet(t).Lookup(origNamed.Obj().Pkg(), f.Name()); sel != nil {
		if methObj, ok := sel.Obj().(*types.Func); ok {
			return prog.FuncValue(methObj)
		}
	}
	return nil
}

func (p *context) coroV2Line(pos token.Pos) uint32 {
	if !pos.IsValid() || p.fset == nil {
		return 0
	}
	line := p.fset.Position(pos).Line
	if line < 0 {
		return 0
	}
	return uint32(line)
}

// coroV2NeedsAsyncThunk reports whether a Plain Go function must eagerly emit
// its 8-line $async adapter in its defining package (for interface method
// tables, package init, or main.main).
func (p *context) coroV2NeedsAsyncThunk(pkgTypes *types.Package, f *ssa.Function, sig *types.Signature, isInit bool) bool {
	if f == nil || len(f.Blocks) == 0 {
		return false
	}
	if isInit || sig.Recv() != nil {
		return true
	}
	if pkgTypes != nil && pkgTypes.Name() == "main" && f.Name() == "main" {
		return true
	}
	return false
}

// coroV2FuncVal returns an Expr whose underlying LLVM symbol is @fn$async
// (emitting a linkonce_odr $async thunk on demand if v is a Plain function),
// while preserving the original Go signature on Expr.Type so MakeClosure,
// funcval conversions, and MakeInterface work seamlessly.
func (p *context) coroV2FuncVal(v *ssa.Function) (llssa.Expr, bool) {
	if p.pkg != nil && corov2.IsRuntimeCorePkg(p.pkg.Path()) {
		// Low-level runtime core packages (corov2, runtime/internal/runtime)
		// invoke their internal function values (Hooks, StartFn, abi.Type.Equal)
		// using the Plain closure ABI.
		return llssa.Nil, false
	}
	pkgTypes, name, ftype := p.funcName(v)
	if ftype != goFunc {
		return llssa.Nil, false
	}
	_ = pkgTypes
	sig := p.patchType(v.Signature).(*types.Signature)
	asyncName := name + "$async"

	if p.coroV2FuncIsAsync(v) {
		aFn, _, kind := p.compileFunction(v)
		if kind != goFunc || aFn == nil {
			return llssa.Nil, false
		}
		return llssa.MakeCoroV2FuncValExpr(p.prog, aFn, sig), true
	}

	// Plain function taken as a value/closure: ensure a $async thunk exists.
	if existing := p.pkg.FuncOf(asyncName); existing != nil {
		return llssa.MakeCoroV2FuncValExpr(p.prog, existing, sig), true
	}
	plainFn, _, kind := p.compileFunction(v)
	if kind != goFunc || plainFn == nil {
		return llssa.Nil, false
	}
	var envVar *types.Var
	if plainFn.NeedsEnv() {
		envVar = types.NewVar(token.NoPos, nil, "$env", plainFn.EnvType().RawType())
	}
	thunk := p.pkg.EmitCoroV2PlainThunk(asyncName, sig, plainFn, envVar, true)
	return llssa.MakeCoroV2FuncValExpr(p.prog, thunk, sig), true
}

func (p *context) beginCoroV2Func(b llssa.Builder, fn llssa.Function, f *ssa.Function, sig *types.Signature) {
	ctx := p.prog.LLVMContext()
	b.SetBlock(fn.Block(0))

	goName := fn.Name()
	if p.goTyps != nil {
		goName = funcName(p.goTyps, f, false)
	}
	pos := p.funcInfoPosition(f)
	desc := p.pkg.EmitCoroV2FrameDesc(goName, pos.Filename)

	coro := b.BeginCoroV2(fn, fn.CoroV2GParam(), fn.CoroV2ResParam(), desc, true)

	lpadBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.lpad")
	unwindBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.unwind")
	fn.SetCoroV2Lpad(lpadBlk)

	st := &coroV2FuncState{
		coro:      coro,
		fn:        fn,
		goFn:      f,
		origSig:   sig,
		lpadBlk:   lpadBlk,
		unwindBlk: unwindBlk,
	}
	p.coroV2 = st

	// If this function calls recover(), claim any pending direct-defer token
	// right at entry before nested calls can clear or steal it.
	if p.functionUsesRecover(f) {
		st.recoverTok = coro.EmitBindRecover()
	}

	// Pre-allocate defer state slots if the function contains any Defer/RunDefers.
	if funcHasDefer(f) {
		st.initDeferSlots(b)
	}
}

func funcHasDefer(f *ssa.Function) bool {
	live := corov2.LiveBlocks(f)
	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		for _, ins := range blk.Instrs {
			if _, ok := ins.(*ssa.Defer); ok {
				return true
			}
		}
	}
	return false
}

func (st *coroV2FuncState) initDeferSlots(b llssa.Builder) {
	if !st.deferHead.IsNil() {
		return
	}
	prog := b.Prog
	ctx := prog.LLVMContext()
	ptrTy := prog.VoidPtr().LLVMType()
	i1Ty := prog.Bool().LLVMType()
	i32Ty := prog.Int32().LLVMType()

	st.deferHead = st.coro.EntryAlloca(ptrTy, "corov2.defer.head")
	st.deferInUnw = st.coro.EntryAlloca(i1Ty, "corov2.defer.inunwind")
	st.deferRetIdx = st.coro.EntryAlloca(i32Ty, "corov2.defer.retidx")
	st.runDefersBlk = ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.rundefers")

	ib := b.LLVMBuilder()
	ib.CreateStore(llvm.ConstNull(ptrTy), st.deferHead)
	ib.CreateStore(llvm.ConstInt(i1Ty, 0, false), st.deferInUnw)
	ib.CreateStore(llvm.ConstInt(i32Ty, 0, false), st.deferRetIdx)
}

func (p *context) finishCoroV2Func(b llssa.Builder, f *ssa.Function) {
	st := p.coroV2
	if st == nil {
		return
	}
	prog := p.prog
	ctx := prog.LLVMContext()
	ib := b.LLVMBuilder()
	ptrTy := prog.VoidPtr().LLVMType()
	i32Ty := prog.Int32().LLVMType()
	i1Ty := prog.Bool().LLVMType()

	// 1. corov2.lpad: catches _Unwind_ForcedUnwind raised by Plain panics/Goexit.
	ib.SetInsertPointAtEnd(st.lpadBlk)
	lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	lp := ib.CreateLandingPad(lpTy, 0, "corov2.lp")
	lp.SetCleanup(true)
	ib.CreateBr(st.unwindBlk)

	// 2. corov2.unwind: run frame-local defers (if any) or push trace & return null.
	ib.SetInsertPointAtEnd(st.unwindBlk)
	endLine := p.coroV2Line(p.deferRunPos(f.Pos()))
	if !st.runDefersBlk.IsNil() {
		ib.CreateStore(llvm.ConstInt(i1Ty, 1, false), st.deferInUnw)
		ib.CreateBr(st.runDefersBlk)
		p.emitCoroV2RunDefersBody(b, st, f, endLine)
	} else {
		st.coro.EmitPushTrace(endLine)
		st.coro.EmitReturn(llvm.Value{})
	}

	st.coro.Finish()
}

func (p *context) emitCoroV2RunDefersBody(b llssa.Builder, st *coroV2FuncState, f *ssa.Function, endLine uint32) {
	prog := p.prog
	ctx := prog.LLVMContext()
	ib := b.LLVMBuilder()
	ptrTy := prog.VoidPtr().LLVMType()
	i32Ty := prog.Int32().LLVMType()
	nullPtr := llvm.ConstNull(ptrTy)

	deferDoneBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.done")
	deferPopBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.pop")
	deferAfterBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.after")
	deferLpadBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.lpad")

	// Loop header: check if deferHead == nil.
	ib.SetInsertPointAtEnd(st.runDefersBlk)
	nodePtr := ib.CreateLoad(ptrTy, st.deferHead, "defer.node")
	isEmpty := ib.CreateICmp(llvm.IntEQ, nodePtr, nullPtr, "defer.empty")
	ib.CreateCondBr(isEmpty, deferDoneBlk, deferPopBlk)

	// Pop node: prev is at field 0 (ptr), siteID is at field 1 (i32).
	hdrTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	ib.SetInsertPointAtEnd(deferPopBlk)
	prevPtr := ib.CreateStructGEP(hdrTy, nodePtr, 0, "defer.prev.ptr")
	prevVal := ib.CreateLoad(ptrTy, prevPtr, "defer.prev")
	ib.CreateStore(prevVal, st.deferHead)

	idPtr := ib.CreateStructGEP(hdrTy, nodePtr, 1, "defer.id.ptr")
	siteID := ib.CreateLoad(i32Ty, idPtr, "defer.id")
	savedTok := st.coro.EmitArmRecover()

	sw := ib.CreateSwitch(siteID, deferAfterBlk, len(st.deferSites))
	savedLpad := st.lpadBlk
	st.fn.SetCoroV2Lpad(deferLpadBlk)

	for _, site := range st.deferSites {
		caseBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.case."+strconv.Itoa(int(site.id)))
		sw.AddCase(llvm.ConstInt(i32Ty, uint64(site.id), false), caseBlk)
		b.SetCoroV2ScratchBlock(caseBlk)

		nodeExpr := llssa.MakeRawExpr(nodePtr, prog.Pointer(site.nodeTy))
		nodeVal := b.Load(nodeExpr)
		argOff := 2
		var dynFn llssa.Expr
		if site.hasDynFn {
			dynFn = b.Field(nodeVal, 2)
			argOff = 3
		}
		args := make([]llssa.Expr, len(site.argTypes))
		for i := range site.argTypes {
			args[i] = b.Field(nodeVal, argOff+i)
		}

		switch site.kind {
		case coroDeferDirectPlain:
			b.Call(site.fnExpr, args...)
		case coroDeferDirectAsync:
			st.coro.EmitCallAsync(site.fnExpr.LLVMValue(), site.fnExpr.LLVMType(), llvm.Value{}, site.origSig, args, site.line, deferAfterBlk)
		case coroDeferClosure:
			st.coro.EmitCallClosure(dynFn, site.origSig, args, site.line, deferAfterBlk)
		case coroDeferIface:
			st.coro.EmitCallIfaceMethod(dynFn, site.origSig, args, site.line, deferAfterBlk)
		case coroDeferBuiltin:
			b.Call(llssa.Builtin(site.builtinName), args...)
		}
		curBlk := ib.GetInsertBlock()
		last := curBlk.LastInstruction()
		if last.IsNil() || (last.IsAUnreachableInst().IsNil() && last.IsAReturnInst().IsNil() && last.IsABranchInst().IsNil()) {
			ib.CreateBr(deferAfterBlk)
		}
	}
	st.fn.SetCoroV2Lpad(savedLpad)

	// Catch any Plain panic raised inside a deferred function so we still disarm
	// recover and run all remaining defers in LIFO order.
	ib.SetInsertPointAtEnd(deferLpadBlk)
	lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	lp := ib.CreateLandingPad(lpTy, 0, "defer.lp")
	lp.SetCleanup(true)
	ib.CreateBr(deferAfterBlk)

	// Disarm recover token and loop back for the next deferred call.
	ib.SetInsertPointAtEnd(deferAfterBlk)
	st.coro.EmitDisarmRecover(savedTok)
	ib.CreateBr(st.runDefersBlk)

	// All defers completed. Check if still panicking/Goexiting or recovered.
	ib.SetInsertPointAtEnd(deferDoneBlk)
	stillPanBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.still_panic")
	cleanDoneBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.clean")
	isPan := st.coro.EmitLoadPanicking()
	ib.CreateCondBr(isPan, stillPanBlk, cleanDoneBlk)

	ib.SetInsertPointAtEnd(stillPanBlk)
	st.coro.EmitPushTrace(endLine)
	st.coro.EmitReturn(llvm.Value{})

	ib.SetInsertPointAtEnd(cleanDoneBlk)
	recoveredBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.recovered")
	normalContBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.normal_cont")
	wasUnw := ib.CreateLoad(prog.Bool().LLVMType(), st.deferInUnw, "defer.was_unw")
	ib.CreateCondBr(wasUnw, recoveredBlk, normalContBlk)

	ib.SetInsertPointAtEnd(recoveredBlk)
	if f.Recover != nil {
		ib.CreateBr(st.fn.Block(f.Recover.Index).FirstLLVMBlock())
	} else {
		st.coro.EmitReturn(llvm.Value{})
	}

	ib.SetInsertPointAtEnd(normalContBlk)
	if len(st.deferConts) == 0 {
		st.coro.EmitReturn(llvm.Value{})
	} else if len(st.deferConts) == 1 {
		ib.CreateBr(st.deferConts[0])
	} else {
		idx := ib.CreateLoad(i32Ty, st.deferRetIdx, "defer.retidx")
		rsw := ib.CreateSwitch(idx, st.deferConts[0], len(st.deferConts)-1)
		for i := 1; i < len(st.deferConts); i++ {
			rsw.AddCase(llvm.ConstInt(i32Ty, uint64(i), false), st.deferConts[i])
		}
	}
}

func (p *context) coroV2Defer(b llssa.Builder, v *ssa.Defer) {
	st := p.coroV2
	st.initDeferSlots(b)
	call := &v.Call
	line := p.coroV2Line(v.Pos())

	var (
		kind        coroV2DeferKind
		fnExpr      llssa.Expr
		dynFn       llssa.Expr
		origSig     *types.Signature
		builtinName string
		args        []llssa.Expr
		hasDynFn    bool
	)

	if mthd := call.Method; mthd != nil {
		kind = coroDeferIface
		o := p.compileValue(b, call.Value)
		dynFn = b.Imethod(o, mthd)
		origSig = p.patchType(mthd.Type()).(*types.Signature)
		hasVArg := fnNormal
		if llssa.HasNameValist(call.Signature()) {
			hasVArg = fnHasVArg
		}
		args = p.compileValues(b, call.Args, hasVArg)
		hasDynFn = true
	} else {
		fnKind := p.funcKind(call.Value)
		if fnKind == fnIgnore {
			return
		}
		switch cv := call.Value.(type) {
		case *ssa.Builtin:
			kind = coroDeferBuiltin
			builtinName = cv.Name()
			args = p.compileValues(b, call.Args, fnKind)
		case *ssa.Function:
			aFn, _, ftype := p.compileFunction(cv)
			args = p.compileValues(b, call.Args, fnKind)
			origSig = p.patchType(cv.Signature).(*types.Signature)
			if ftype == goFunc && p.coroV2FuncIsAsync(cv) {
				kind = coroDeferDirectAsync
				fnExpr = aFn.Expr
			} else {
				kind = coroDeferDirectPlain
				fnExpr = aFn.Expr
			}
		default:
			kind = coroDeferClosure
			dynFn = p.compileValue(b, call.Value)
			origSig = p.patchType(call.Signature()).(*types.Signature)
			args = p.compileDynamicCallValues(b, call, fnKind)
			hasDynFn = true
		}
	}

	// Build defer node struct type: { prev ptr, siteID uint32, [dynFn,] arg0, ... }
	fieldTypes := make([]llssa.Type, 0, 3+len(args))
	fieldTypes = append(fieldTypes, p.prog.VoidPtr(), p.prog.Uint32())
	if hasDynFn {
		fieldTypes = append(fieldTypes, dynFn.Type)
	}
	argTypes := make([]llssa.Type, len(args))
	for i, a := range args {
		argTypes[i] = a.Type
		fieldTypes = append(fieldTypes, a.Type)
	}
	nodeTy := p.prog.Struct(fieldTypes...)
	siteID := uint32(len(st.deferSites) + 1)
	st.deferSites = append(st.deferSites, coroV2DeferSite{
		id:          siteID,
		kind:        kind,
		nodeTy:      nodeTy,
		fnExpr:      fnExpr,
		origSig:     origSig,
		builtinName: builtinName,
		argTypes:    argTypes,
		hasDynFn:    hasDynFn,
		line:        line,
	})

	// Allocate defer node inside the coroutine frame (zero GC_malloc!) when
	// this defer is not inside a loop; only loop-executed defers need heap nodes.
	var nodePtr llvm.Value
	if !coroV2BlockInLoop(v.Block()) {
		nodePtr = st.coro.EntryAlloca(nodeTy.LLVMType(), "corov2.defer.node")
	} else {
		nodePtr = b.AllocU(nodeTy).LLVMValue()
	}
	ib := b.LLVMBuilder()
	ptrTy := p.prog.VoidPtr().LLVMType()
	oldHead := ib.CreateLoad(ptrTy, st.deferHead, "defer.old_head")

	nodeVal := llvm.Undef(nodeTy.LLVMType())
	nodeVal = ib.CreateInsertValue(nodeVal, oldHead, 0, "")
	nodeVal = ib.CreateInsertValue(nodeVal, llvm.ConstInt(p.prog.Uint32().LLVMType(), uint64(siteID), false), 1, "")
	off := 2
	if hasDynFn {
		nodeVal = ib.CreateInsertValue(nodeVal, dynFn.LLVMValue(), 2, "")
		off = 3
	}
	for i, a := range args {
		nodeVal = ib.CreateInsertValue(nodeVal, a.LLVMValue(), off+i, "")
	}
	ib.CreateStore(nodeVal, nodePtr)
	ib.CreateStore(nodePtr, st.deferHead)
}

func coroV2BlockInLoop(start *ssa.BasicBlock) bool {
	if start == nil {
		return true
	}
	visited := make(map[*ssa.BasicBlock]bool)
	stack := append([]*ssa.BasicBlock(nil), start.Succs...)
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == start {
			return true
		}
		if visited[cur] {
			continue
		}
		visited[cur] = true
		stack = append(stack, cur.Succs...)
	}
	return false
}

func (p *context) coroV2RunDefers(b llssa.Builder, v *ssa.RunDefers) {
	st := p.coroV2
	if st.runDefersBlk.IsNil() {
		return
	}
	prog := p.prog
	ctx := prog.LLVMContext()
	ib := b.LLVMBuilder()
	contID := len(st.deferConts)
	contBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.after_defers."+strconv.Itoa(contID))
	st.deferConts = append(st.deferConts, contBlk)

	ib.CreateStore(llvm.ConstInt(prog.Bool().LLVMType(), 0, false), st.deferInUnw)
	ib.CreateStore(llvm.ConstInt(prog.Int32().LLVMType(), uint64(contID), false), st.deferRetIdx)
	ib.CreateBr(st.runDefersBlk)

	b.SetCoroV2RawBlock(contBlk)
}

func (p *context) coroV2Return(b llssa.Builder, v *ssa.Return) {
	st := p.coroV2
	results := make([]llssa.Expr, len(v.Results))
	for i, r := range v.Results {
		results[i] = p.compileValue(b, r)
	}
	st.coro.EmitReturnExprs(st.origSig, results)
}

func (p *context) coroV2Panic(b llssa.Builder, v *ssa.Panic) {
	arg := p.compileValue(b, v.X)
	p.coroV2.coro.EmitPanic(arg, p.coroV2.unwindBlk)
}

func (p *context) coroV2Send(b llssa.Builder, v *ssa.Send) {
	ch := p.compileValue(b, v.Chan)
	x := p.compileValue(b, v.X)
	p.coroV2.coro.EmitChanSend(ch, x, p.coroV2Line(v.Pos()), p.coroV2.unwindBlk)
}

func (p *context) coroV2Recv(b llssa.Builder, v *ssa.UnOp) llssa.Expr {
	ch := p.compileValue(b, v.X)
	return p.coroV2.coro.EmitChanRecv(ch, v.CommaOk, p.coroV2Line(v.Pos()))
}

func (p *context) coroV2Select(b llssa.Builder, v *ssa.Select) llssa.Expr {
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
	return p.coroV2.coro.EmitSelect(states, v.Blocking, p.coroV2Line(v.Pos()), p.coroV2.unwindBlk)
}

func (p *context) coroV2Recover(b llssa.Builder) llssa.Expr {
	st := p.coroV2
	if st.recoverTok.IsNil() {
		return p.prog.Zero(p.prog.Any())
	}
	return st.coro.EmitRecover(st.recoverTok)
}

// coroV2TryCall handles Async direct calls, closure/funcval calls, interface
// invokes, recover(), and special suspending runtime calls inside an Async
// function. Returns (ret, true) if handled, or (Nil, false) to fall through to
// stock Plain call lowering (which auto-emits invoke -> lpad).
func (p *context) coroV2TryCall(b llssa.Builder, act llssa.DoAction, call *ssa.CallCommon) (llssa.Expr, bool) {
	if p.coroV2 == nil || act != llssa.Call {
		return llssa.Nil, false
	}
	st := p.coroV2
	line := p.coroV2Line(call.Pos())

	if mthd := call.Method; mthd != nil {
		o := p.compileValue(b, call.Value)
		im := b.Imethod(o, mthd)
		hasVArg := fnNormal
		if llssa.HasNameValist(call.Signature()) {
			hasVArg = fnHasVArg
		}
		args := p.compileValues(b, call.Args, hasVArg)
		origSig := p.patchType(mthd.Type()).(*types.Signature)
		return st.coro.EmitCallIfaceMethod(im, origSig, args, line, st.unwindBlk), true
	}

	kind := p.funcKind(call.Value)
	if kind == fnIgnore {
		return llssa.Nil, true
	}

	switch cv := call.Value.(type) {
	case *ssa.Builtin:
		if cv.Name() == "recover" {
			return p.coroV2Recover(b), true
		}
		return llssa.Nil, false

	case *ssa.Function:
		// Recognize direct suspending runtime/time intrinsics so Gosched/Goexit/Sleep
		// suspend natively without needing OS threads.
		if handled, ret := p.coroV2TrySpecialRuntimeCall(b, cv, call, line); handled {
			return ret, true
		}
		aFn, _, ftype := p.compileFunction(cv)
		if ftype != goFunc || !p.coroV2FuncIsAsync(cv) {
			return llssa.Nil, false
		}
		args := p.compileValues(b, call.Args, kind)
		origSig := p.patchType(cv.Signature).(*types.Signature)
		return st.coro.EmitCallAsync(aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, args, line, st.unwindBlk), true

	default:
		// Indirect function value / closure call. C function pointers
		// (//llgo:type C, vkFuncPtr) are not closures and fall through to
		// stock Plain call lowering (which auto-emits invoke -> lpad).
		fn := p.compileValue(b, cv)
		if !fn.IsClosure() {
			return llssa.Nil, false
		}
		args := p.compileDynamicCallValues(b, call, kind)
		origSig := p.patchType(call.Signature()).(*types.Signature)
		return st.coro.EmitCallClosure(fn, origSig, args, line, st.unwindBlk), true
	}
}

func (p *context) coroV2TrySpecialRuntimeCall(b llssa.Builder, cv *ssa.Function, call *ssa.CallCommon, line uint32) (bool, llssa.Expr) {
	if cv == nil || cv.Pkg == nil || cv.Pkg.Pkg == nil {
		return false, llssa.Nil
	}
	pkgPath := cv.Pkg.Pkg.Path()
	name := cv.Name()
	st := p.coroV2
	switch pkgPath {
	case "runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime",
		"github.com/xgo-dev/llgo/runtime/internal/runtime":
		switch name {
		case "Gosched":
			st.coro.EmitYield(line)
			return true, llssa.Nil
		case "coroV2Suspend":
			st.coro.EmitSuspendPoint(line)
			return true, llssa.Nil
		case "Goexit":
			st.coro.EmitGoexit(st.unwindBlk)
			// Goexit is a terminator; create unreachable dummy continuation block
			// if subsequent Go SSA instructions exist in the same block.
			deadBlk := p.prog.LLVMContext().AddBasicBlock(st.fn.LLVMValue(), "corov2.after_goexit")
			b.SetCoroV2RawBlock(deadBlk)
			return true, llssa.Nil
		}
	case "time", "github.com/xgo-dev/llgo/runtime/internal/lib/time":
		if name == "Sleep" && len(call.Args) == 1 {
			dur := p.compileValue(b, call.Args[0])
			durI64 := b.Convert(p.prog.Int64(), dur)
			st.coro.EmitSleep(durI64, line)
			return true, llssa.Nil
		}
	}
	return false, llssa.Nil
}

// coroV2Go lowers `go f(args...)` from either a Plain or Async caller by
// packing captured arguments into a GC-scanned startup record and emitting a
// tiny entry trampoline scheduled via __llgo_coro_spawn.
func (p *context) coroV2Go(b llssa.Builder, v *ssa.Go) {
	call := &v.Call
	line := p.coroV2Line(v.Pos())

	var parentG llvm.Value
	if p.coroV2 != nil {
		parentG = p.coroV2.coro.G()
	}

	// Zero-overhead fast paths for 0-argument static functions, 0-argument
	// MakeClosure (`go func() { ... }()`, `go wg.Done()`), and 1-pointer-arg
	// static functions (`go handle(conn)`): emit non-coroutine direct/tail
	// trampolines (zero trampoline frame!) and avoid heap startup/closure
	// allocations whenever possible.
	if call.Method == nil && len(call.Args) == 0 {
		switch cv := call.Value.(type) {
		case *ssa.Function:
			if p.funcKind(cv) == fnNormal {
				targetFn, _, ftype := p.compileFunction(cv)
				if ftype == goFunc && targetFn != nil && !targetFn.NeedsEnv() {
					var trampFn llssa.Function
					if p.coroV2FuncIsAsync(cv) {
						trampFn = p.pkg.EmitCoroV2AsyncGoTrampoline(p.nextCoroV2GoTrampolineName(), targetFn, false)
					} else {
						trampFn = p.pkg.EmitCoroV2PlainGoTrampoline(p.nextCoroV2GoTrampolineName(), targetFn, false)
					}
					b.EmitCoroV2Spawn(parentG, trampFn.LLVMValue(), llvm.Value{})
					return
				}
			}
		case *ssa.MakeClosure:
			if goFn, ok := cv.Fn.(*ssa.Function); ok && p.funcKind(goFn) == fnNormal {
				// Fast path for `go recv.Method()` ($bound wrapper with 1 pointer binding):
				// call the underlying method directly with recv in argPtr — zero MakeClosure AllocU!
				if methodFn := unwrapBoundNoArgPtrMethod(goFn, cv); methodFn != nil && p.funcKind(methodFn) == fnNormal {
					targetFn, _, ftype := p.compileFunction(methodFn)
					if ftype == goFunc && targetFn != nil && !targetFn.NeedsEnv() {
						recvExpr := p.compileValue(b, cv.Bindings[0])
						var trampFn llssa.Function
						if p.coroV2FuncIsAsync(methodFn) {
							trampFn = p.pkg.EmitCoroV2AsyncGoArg1Trampoline(p.nextCoroV2GoTrampolineName(), targetFn)
						} else {
							trampFn = p.pkg.EmitCoroV2PlainGoArg1Trampoline(p.nextCoroV2GoTrampolineName(), targetFn)
						}
						b.EmitCoroV2Spawn(parentG, trampFn.LLVMValue(), recvExpr.LLVMValue())
						return
					}
				}
				targetFn, _, ftype := p.compileFunction(goFn)
				if ftype == goFunc && targetFn != nil {
					closExpr := p.compileValue(b, cv)
					ctxPtr := b.LLVMBuilder().CreateExtractValue(closExpr.LLVMValue(), 1, "go.ctx")
					var trampFn llssa.Function
					if p.coroV2FuncIsAsync(goFn) {
						trampFn = p.pkg.EmitCoroV2AsyncGoTrampoline(p.nextCoroV2GoTrampolineName(), targetFn, targetFn.NeedsEnv())
					} else {
						trampFn = p.pkg.EmitCoroV2PlainGoTrampoline(p.nextCoroV2GoTrampolineName(), targetFn, targetFn.NeedsEnv())
					}
					b.EmitCoroV2Spawn(parentG, trampFn.LLVMValue(), ctxPtr)
					return
				}
			}
		}
	}
	if call.Method == nil && len(call.Args) == 1 {
		if cv, ok := call.Value.(*ssa.Function); ok && p.funcKind(cv) == fnNormal && isSinglePtrType(call.Args[0].Type()) {
			targetFn, _, ftype := p.compileFunction(cv)
			if ftype == goFunc && targetFn != nil && !targetFn.NeedsEnv() {
				argExpr := p.compileValue(b, call.Args[0])
				var trampFn llssa.Function
				if p.coroV2FuncIsAsync(cv) {
					trampFn = p.pkg.EmitCoroV2AsyncGoArg1Trampoline(p.nextCoroV2GoTrampolineName(), targetFn)
				} else {
					trampFn = p.pkg.EmitCoroV2PlainGoArg1Trampoline(p.nextCoroV2GoTrampolineName(), targetFn)
				}
				b.EmitCoroV2Spawn(parentG, trampFn.LLVMValue(), argExpr.LLVMValue())
				return
			}
		}
	}

	var (
		kind        coroV2DeferKind
		staticFn    llssa.Expr
		dynFn       llssa.Expr
		origSig     *types.Signature
		builtinName string
		args        []llssa.Expr
		hasDynFn    bool
	)

	if mthd := call.Method; mthd != nil {
		kind = coroDeferIface
		o := p.compileValue(b, call.Value)
		dynFn = b.Imethod(o, mthd)
		origSig = p.patchType(mthd.Type()).(*types.Signature)
		hasVArg := fnNormal
		if llssa.HasNameValist(call.Signature()) {
			hasVArg = fnHasVArg
		}
		args = p.compileValues(b, call.Args, hasVArg)
		hasDynFn = true
	} else {
		fnKind := p.funcKind(call.Value)
		if fnKind == fnIgnore {
			return
		}
		switch cv := call.Value.(type) {
		case *ssa.Builtin:
			kind = coroDeferBuiltin
			builtinName = cv.Name()
			args = p.compileValues(b, call.Args, fnKind)
		case *ssa.Function:
			aFn, _, ftype := p.compileFunction(cv)
			args = p.compileValues(b, call.Args, fnKind)
			origSig = p.patchType(cv.Signature).(*types.Signature)
			if ftype == goFunc && p.coroV2FuncIsAsync(cv) {
				kind = coroDeferDirectAsync
				staticFn = aFn.Expr
			} else {
				kind = coroDeferDirectPlain
				staticFn = aFn.Expr
			}
		default:
			kind = coroDeferClosure
			dynFn = p.compileValue(b, call.Value)
			origSig = p.patchType(call.Signature()).(*types.Signature)
			args = p.compileDynamicCallValues(b, call, fnKind)
			hasDynFn = true
		}
	}

	// Build startup arg record (only if needed).
	var fieldTypes []llssa.Type
	var fieldVals []llvm.Value
	if hasDynFn {
		fieldTypes = append(fieldTypes, dynFn.Type)
		fieldVals = append(fieldVals, dynFn.LLVMValue())
	}
	for _, a := range args {
		fieldTypes = append(fieldTypes, a.Type)
		fieldVals = append(fieldVals, a.LLVMValue())
	}

	var argPtr llvm.Value
	var recTy llssa.Type
	if len(fieldTypes) > 0 {
		recTy = p.prog.Struct(fieldTypes...)
		recAlloc := b.AllocU(recTy)
		ib := b.LLVMBuilder()
		recVal := llvm.Undef(recTy.LLVMType())
		for i, fv := range fieldVals {
			recVal = ib.CreateInsertValue(recVal, fv, i, "")
		}
		ib.CreateStore(recVal, recAlloc.LLVMValue())
		argPtr = recAlloc.LLVMValue()
	}

	// Emit tiny Async entry trampoline: func(g, res, argPtr) -> hdl.
	trampSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewParam(token.NoPos, nil, "$arg", types.Typ[types.UnsafePointer])),
		nil, false)
	trampName := p.nextCoroV2GoTrampolineName()
	trampFn := p.pkg.NewCoroV2Func(trampName, trampSig, nil, false)
	trampFn.MakeBlocks(1)

	tb := trampFn.NewBuilder()
	tb.SetBlock(trampFn.Block(0))
	desc := p.pkg.EmitCoroV2FrameDesc(trampName, p.funcInfoPosition(p.goFn).Filename)
	tc := tb.BeginCoroV2(trampFn, trampFn.CoroV2GParam(), trampFn.CoroV2ResParam(), desc, true)

	ctx := p.prog.LLVMContext()
	tLpad := ctx.AddBasicBlock(trampFn.LLVMValue(), "corov2.go.lpad")
	tUnw := ctx.AddBasicBlock(trampFn.LLVMValue(), "corov2.go.unwind")
	trampFn.SetCoroV2Lpad(tLpad)

	var unpackedDyn llssa.Expr
	unpackedArgs := make([]llssa.Expr, len(args))
	if len(fieldTypes) > 0 {
		rawArg := trampFn.Param(0).LLVMValue()
		recExpr := llssa.MakeRawExpr(rawArg, p.prog.Pointer(recTy))
		recVal := tb.Load(recExpr)
		off := 0
		if hasDynFn {
			unpackedDyn = tb.Field(recVal, 0)
			off = 1
		}
		for i := range args {
			unpackedArgs[i] = tb.Field(recVal, off+i)
		}
	}

	switch kind {
	case coroDeferDirectPlain:
		tb.Call(staticFn, unpackedArgs...)
	case coroDeferDirectAsync:
		tc.EmitCallAsync(staticFn.LLVMValue(), staticFn.LLVMType(), llvm.Value{}, origSig, unpackedArgs, line, tUnw)
	case coroDeferClosure:
		tc.EmitCallClosure(unpackedDyn, origSig, unpackedArgs, line, tUnw)
	case coroDeferIface:
		tc.EmitCallIfaceMethod(unpackedDyn, origSig, unpackedArgs, line, tUnw)
	case coroDeferBuiltin:
		tb.Call(llssa.Builtin(builtinName), unpackedArgs...)
	}
	tc.EmitReturn(llvm.Value{})

	tib := tb.LLVMBuilder()
	tib.SetInsertPointAtEnd(tLpad)
	lpTy := ctx.StructType([]llvm.Type{p.prog.VoidPtr().LLVMType(), p.prog.Int32().LLVMType()}, false)
	lp := tib.CreateLandingPad(lpTy, 0, "lp")
	lp.SetCleanup(true)
	tib.CreateBr(tUnw)

	tib.SetInsertPointAtEnd(tUnw)
	tc.EmitPushTrace(line)
	tc.EmitReturn(llvm.Value{})

	tc.Finish()
	tb.EndBuild()

	b.EmitCoroV2Spawn(parentG, trampFn.LLVMValue(), argPtr)
}

func (p *context) nextCoroV2GoTrampolineName() string {
	p.coroV2GoSeq++
	return fmt.Sprintf("%s._llgo_coro_go$%d$async", p.pkg.Path(), p.coroV2GoSeq)
}

func isSinglePtrType(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Pointer:
		return true
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	}
	return false
}

// unwrapBoundNoArgPtrMethod recognizes Go SSA's synthetic 0-argument bound
// method wrapper (e.g. `go wg.Done()` -> `(*sync.WaitGroup).Done$bound`)
// whose single free variable is a pointer receiver passed directly to the
// underlying method, allowing coroV2Go to skip MakeClosure heap allocation.
func unwrapBoundNoArgPtrMethod(boundFn *ssa.Function, mc *ssa.MakeClosure) *ssa.Function {
	if boundFn == nil || mc == nil || len(mc.Bindings) != 1 || len(boundFn.FreeVars) != 1 || len(boundFn.Params) != 0 {
		return nil
	}
	if !strings.HasSuffix(boundFn.Name(), "$bound") || len(boundFn.Blocks) != 1 {
		return nil
	}
	if !isSinglePtrType(mc.Bindings[0].Type()) {
		return nil
	}
	blk := boundFn.Blocks[0]
	var loaded ssa.Value
	var target *ssa.Function
	for _, ins := range blk.Instrs {
		switch iv := ins.(type) {
		case *ssa.DebugRef:
			continue
		case *ssa.UnOp:
			if iv.Op == token.MUL && iv.X == boundFn.FreeVars[0] && loaded == nil {
				loaded = iv
				continue
			}
			return nil
		case *ssa.Call:
			if target != nil || iv.Call.IsInvoke() || len(iv.Call.Args) != 1 {
				return nil
			}
			callee := iv.Call.StaticCallee()
			if callee == nil || loaded == nil || iv.Call.Args[0] != loaded {
				return nil
			}
			if !isSinglePtrType(callee.Params[0].Type()) {
				return nil
			}
			target = callee
		case *ssa.Return:
			if target == nil {
				return nil
			}
			return target
		default:
			return nil
		}
	}
	return nil
}

// coroV2MaybePreemptBackEdge inserts a 1-load cooperative preemption check
// before any loop back-edge in an Async function.
func (p *context) coroV2MaybePreemptBackEdge(fromIdx int, succs []*ssa.BasicBlock, pos token.Pos) {
	if p.coroV2 == nil {
		return
	}
	for _, s := range succs {
		if s.Index <= fromIdx {
			p.coroV2.coro.EmitPreemptCheck(p.coroV2Line(pos))
			return
		}
	}
}

func (p *context) coroV2CallHasPatchInit(b llssa.Builder) {
	base := strings.TrimSuffix(p.fn.Name(), "$async")
	initFnNameOld := initFnNameOfHasPatch(base) + "$async"
	fnOld := p.pkg.NewCoroV2Func(initFnNameOld, llssa.NoArgsNoRet, nil, false)
	if p.coroV2 != nil {
		p.coroV2.coro.EmitCallAsync(fnOld.LLVMValue(), fnOld.LLVMType(), llvm.Value{}, llssa.NoArgsNoRet, nil, 0, p.coroV2.unwindBlk)
		return
	}
	// Plain init calling Plain hasPatch init.
	plainOld := p.pkg.NewFunc(initFnNameOfHasPatch(base), llssa.NoArgsNoRet, llssa.InC)
	b.Call(plainOld.Expr)
}
