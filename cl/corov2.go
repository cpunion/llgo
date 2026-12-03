package cl

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/cl/blocks"
	llabi "github.com/xgo-dev/llgo/internal/abi"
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
	deferHead       llvm.Value // alloca ptr (*deferNode) for linked defers
	deferActive     llvm.Value // alloca i1 for a single nonrepeating defer
	deferCapture    llvm.Value // capture storage for the single defer
	deferInUnw      llvm.Value // alloca i1
	deferRetIdx     llvm.Value // alloca i32
	runDefersBlk    llvm.BasicBlock
	deferSites      []coroV2DeferSite
	deferConts      []llvm.BasicBlock
	faultJmpEmitted bool

	// tailOnly marks Async functions whose only suspending operations are direct
	// tail calls (no defers, no recover, no loop back-edges, no chan/select).
	// They obey the exact $async ABI with zero coroutine frame allocation.
	tailOnly      bool
	tailCalls     map[*ssa.Call]bool
	tailBlocks    map[*ssa.BasicBlock]bool
	preemptValue  map[coroV2LatchValue]llssa.Expr
	headerPreempt map[*ssa.BasicBlock]bool

	// Lazy coroutine entry: when fastBlks != nil, fast-prefix blocks execute
	// before llvm.coro.begin and return via EmitCoroV2TailReturn (zero frame!).
	// Transitions into lazySlowEntries route through lazyEnterRaw (coro.begin).
	fastBlks        []bool
	lazySlowEntries []*ssa.BasicBlock
	lazySlowIdx     map[*ssa.BasicBlock]int
	lazyTrampRaw    []llvm.BasicBlock
	lazyTrampBlks   []llssa.BasicBlock
	lazyFastDomAll  []bool
	lazyCrossVal    map[ssa.Value]llssa.Expr
	lazyEnterRaw    llvm.BasicBlock
	lazyEnterBlk    llssa.BasicBlock
	fastLpadBlk     llvm.BasicBlock

	// Two-Phase Read-Only Fast-Path Wrapper: fn is a plain non-coroutine $async
	// function executing an acyclic read-only guard -> pure commit fast DAG,
	// tail-calling fastSlowFn (the unmodified coroutine) on any fallback edge.
	fastWrapBlks    []bool
	fastFallbackRaw llvm.BasicBlock
	fastFallbackBlk llssa.BasicBlock
	fastSlowFn      llssa.Function

	// Single-Suspending-Call Synchronous-Completion Fast Path: fn is a plain
	// non-coroutine $async function executing on the native stack when its sole
	// suspending call completes synchronously, and tail-calling syncSuspFn (a
	// cold lazy continuation coroutine) only if the child actually suspends.
	syncFastPlan    *coroV2SyncFastCallPlan
	syncSuspFn      llssa.Function
	syncDesc        llvm.Value
	syncFallbackRaw llvm.BasicBlock
	syncFallbackBlk llssa.BasicBlock
	syncOutLocal    llssa.Expr

	// On-Stack-Replacement (OSR) Fast-Path Wrapper: fn runs all pure blocks
	// reachable from Blocks[0] (including bounded pure stdlib loops and diamonds
	// where cold async blocks merge back into pure blocks) with zero coroutine
	// frame, tail-calling osrSlowFn only on entry to a non-pure slowEntry.
	osrFastPlan      *coroV2OSRPlan
	osrSlowFn        llssa.Function
	osrFastSlots     map[ssa.Value]coroV2OSRSlot
	osrCopyAllocs    map[*ssa.Alloc]coroV2OSRSlot
	osrDeferSlots    []coroV2OSRSlot
	osrDeferActive   llvm.Value
	osrSyncDidSlot   llvm.Value
	osrExitRaw       []llvm.BasicBlock
	osrExitBlks      []llssa.BasicBlock
	osrExitPhis      map[*ssa.Phi]llvm.Value
	osrSlowPlan      *coroV2OSRPlan
	osrSlowSlots     map[ssa.Value]coroV2OSRSlot
	osrEnterRaw      []llvm.BasicBlock
	osrSlowSePhiVals []llssa.Expr
	osrSuspEndBBs    []llvm.BasicBlock
	osrSuspVals      []llvm.Value
	osrB0TailBB      llvm.BasicBlock
	osrSlowSyncDone  []bool
}

type coroV2OSRSlot struct {
	ptr llvm.Value
	ty  llssa.Type
}

type coroV2OSRSyncCall struct {
	call       *ssa.Call
	blk        *ssa.BasicBlock
	idx        int
	sig        *types.Signature
	afterDefer bool
}

type coroV2OSRPlan struct {
	live             []bool
	fastBlks         []bool
	tailCalls        map[*ssa.Call]bool
	tailBlocks       map[*ssa.BasicBlock]bool
	syncCalls        []coroV2OSRSyncCall
	syncCallMap      map[*ssa.CallCommon]int
	b0FirstSyncIdx   int
	syncCallReenters bool
	plainDefer       *ssa.Defer
	plainDeferBlk    *ssa.BasicBlock
	plainDeferAsync  bool
	plainDeferSig    *types.Signature
	osrZeroAllocs    []*ssa.Alloc
	osrZeroAllocSet  map[*ssa.Alloc]bool
	slowEntries      []*ssa.BasicBlock
	slowEntryID      map[*ssa.BasicBlock]int
	slowReach        []bool
	osrVals          []ssa.Value
	osrValIdx        map[ssa.Value]int
	osrValShared     []bool
	osrValUsedByExit [][]bool
	osrCopyAllocs         []*ssa.Alloc
	osrCopyAllocSet       map[*ssa.Alloc]bool
	osrReadonlyCopyAllocs map[*ssa.Alloc]*ssa.Store
	sePhis                []*ssa.Phi
	sePhiIdx         map[*ssa.Phi]int
	osrSig           *types.Signature
}

type coroV2LatchValue struct {
	latch *ssa.BasicBlock
	value ssa.Value
}

type coroV2ROParamAlloc struct {
	alloc *ssa.Alloc
	param *ssa.Parameter
}

type coroV2SyncFastCallPlan struct {
	live          []bool
	fnLive        []bool
	callInstr     *ssa.Call
	callBlk       *ssa.BasicBlock
	callIdx       int
	resMode       llssa.CoroV2SyncResMode
	calleeSig     *types.Signature
	postBlks      []bool
	fastPostBlks  []bool
	hasColdPost   bool
	tailCalls     map[*ssa.Call]bool
	tailBlocks    map[*ssa.BasicBlock]bool
	liveAcross    []ssa.Value
	roParamAllocs []coroV2ROParamAlloc
	slabOutAlloc  *ssa.Alloc
	slabOutArgIdx int
	slabOutElemTy llssa.Type
	suspSig       *types.Signature
}

type coroV2DeferKind uint8

const (
	coroDeferDirectPlain coroV2DeferKind = iota
	coroDeferDirectAsync
	coroDeferClosure
	coroDeferIface
	coroDeferBuiltin
	coroDeferLLGoInstr
)

type coroV2DeferSite struct {
	id          uint32
	kind        coroV2DeferKind
	nodeTy      llssa.Type
	fnExpr      llssa.Expr       // static target (for direct calls)
	goFn        *ssa.Function    // static Go callee (for direct async recover analysis)
	origSig     *types.Signature // original Go signature
	builtinName string           // for defer close/delete/print/println/copy/clear
	llgoFtype   int              // for defer/go on llgo intrinsics (e.g. sync/atomic)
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
		// 2. Resolve cross-package //go:linkname declarations (forward and
		// reverse linknames on bodyless declarations, plus skipped runtime/cgo
		// overrides implemented in runtime).
		if f.Parent() == nil && f.Pkg != nil && f.Pkg.Pkg != nil && llProg != nil &&
			(len(f.Blocks) == 0 || f.Pkg.Pkg.Path() == "runtime/cgo") {
			orgName := funcName(f.Pkg.Pkg, f, false)
			// 2a. Reverse linknames (e.g. testing.testingSynctestTest ->
			// testing/synctest.testingSynctestTest, runtime.synctest_run ->
			// internal/synctest.Run, runtime.cgoNewHandle -> runtime/cgo.NewHandle).
			lookupByFullName := func(full string) *ssa.Function {
				dot := strings.LastIndexByte(full, '.')
				if dot <= 0 {
					return nil
				}
				pkgPath := full[:dot]
				short := full[dot+1:]
				if patch, ok := patches[pkgPath]; ok && patch.Alt != nil {
					if tf := patch.Alt.Func(short); tf != nil && len(tf.Blocks) > 0 {
						return tf
					}
				}
				if ssaProg != nil {
					for _, spkg := range ssaProg.AllPackages() {
						if spkg != nil && spkg.Pkg != nil && spkg.Pkg.Path() == pkgPath {
							if tf := spkg.Func(short); tf != nil && len(tf.Blocks) > 0 {
								return tf
							}
							break
						}
					}
				}
				return nil
			}
			// 2a. Explicit forward linknames on bodyless declarations take
			// precedence (e.g. internal/runtime/maps.typedmemmove ->
			// runtime/internal/runtime.Typedmemmove). Do NOT fall through to
			// reverse linknames if a distinct forward target is declared.
			if len(f.Blocks) == 0 {
				if target, ok := llProg.Linkname(orgName); ok && target != orgName {
					if tf := lookupByFullName(target); tf != nil {
						return tf
					}
					return f
				}
			}
			// 2b. Reverse linknames (e.g. testing.testingSynctestTest ->
			// testing/synctest.testingSynctestTest, runtime.synctest_run ->
			// internal/synctest.Run, runtime.cgoNewHandle -> runtime/cgo.NewHandle).
			for _, src := range llProg.LinknameSources(orgName) {
				if tf := lookupByFullName(src); tf != nil && tf != f {
					return tf
				}
			}
			// runtime/cgo is skipped by LLGo and implemented in runtime's
			// cgo_handle_llgo.go via reverse //go:linkname. Resolve it even
			// when the caller does not directly import runtime.
			if f.Pkg.Pkg.Path() == "runtime/cgo" {
				if rtPatch, ok := patches["runtime"]; ok && rtPatch.Alt != nil {
					switch orgName {
					case "runtime/cgo.NewHandle":
						if tf := rtPatch.Alt.Func("cgoNewHandle"); tf != nil && len(tf.Blocks) > 0 {
							return tf
						}
					case "runtime/cgo.Handle.Value":
						if tf := rtPatch.Alt.Func("cgoHandleValue"); tf != nil && len(tf.Blocks) > 0 {
							return tf
						}
					case "runtime/cgo.Handle.Delete":
						if tf := rtPatch.Alt.Func("cgoHandleDelete"); tf != nil && len(tf.Blocks) > 0 {
							return tf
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
	if p.prog.FuncInfoMetadataEnabled() && len(v.Blocks) > 0 {
		goName := name
		if pkgTypes != nil {
			goName = funcName(pkgTypes, v, false)
		}
		pos := p.funcInfoPosition(v)
		p.pkg.EmitFuncInfoFlags(thunk.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column, llssa.FuncInfoFlagWrapper)
	}
	return llssa.MakeCoroV2FuncValExpr(p.prog, thunk, sig), true
}

func (p *context) beginCoroV2Func(b llssa.Builder, fn llssa.Function, f *ssa.Function, sig *types.Signature) {
	p.beginCoroV2FuncEx(b, fn, f, sig, true)
}

func (p *context) beginCoroV2FuncEx(b llssa.Builder, fn llssa.Function, f *ssa.Function, sig *types.Signature, allowLazy bool) {
	ctx := p.prog.LLVMContext()
	b.SetBlock(fn.Block(0))

	if allowLazy {
		if tailCalls, tailBlocks, tailLive, ok := p.coroV2TailOnlyCalls(f); ok {
			b.EmitCoroV2TailPersonality(fn)
			lpadBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.tail.lpad")
			fn.SetCoroV2Lpad(lpadBlk)
			if !isCoroV2RecoverTransparent(f) {
				b.EmitCoroV2ClearPendingRecover(fn.CoroV2GParam().LLVMValue())
			}
			p.coroV2LiveBlocks = tailLive
			p.coroV2 = &coroV2FuncState{
				fn:         fn,
				goFn:       f,
				origSig:    sig,
				lpadBlk:    lpadBlk,
				tailOnly:   true,
				tailCalls:  tailCalls,
				tailBlocks: tailBlocks,
			}
			return
		}
	}

	goName := fn.Name()
	if pkgTypes, _, _ := p.funcName(f); pkgTypes != nil {
		goName = funcName(pkgTypes, f, false)
	} else if p.goTyps != nil {
		goName = funcName(p.goTyps, f, false)
	}
	pos := p.funcInfoPosition(f)
	if p.prog.FuncInfoMetadataEnabled() {
		// Emit .resume funcinfo directly on presplit coroutines (both $async and
		// $async.slow) so warm-cache builds—which snapshot funcinfo from the
		// pre-split module—produce the exact same table as cold post-split builds.
		if (p.prog.Target().GOOS == "windows" || p.coroV2Enabled()) && isRecoverTransparentWrapper(f) {
			p.pkg.EmitFuncInfoFlags(fn.Name()+".resume", funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column, llssa.FuncInfoFlagWrapper)
		} else {
			p.pkg.EmitFuncInfo(fn.Name()+".resume", funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
		}
	}
	desc := p.pkg.EmitCoroV2FrameDesc(goName, pos.Filename)

	if allowLazy {
		if fastBlks, slowEntries, lazyTailCalls, lazyTailBlocks := p.coroV2LazyEntryPlan(f); len(slowEntries) > 0 {
			if !isCoroV2RecoverTransparent(f) {
				b.EmitCoroV2ClearPendingRecover(fn.CoroV2GParam().LLVMValue())
			}
			enterRaw := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.enter")
			fastLpadBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.fast.lpad")
			lpadBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.lpad")
			unwindBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.unwind")

			slowIdx := make(map[*ssa.BasicBlock]int, len(slowEntries))
			for j, se := range slowEntries {
				slowIdx[se] = j
			}

			var (
				trampRaw   []llvm.BasicBlock
				trampBlks  []llssa.BasicBlock
				fastDomAll []bool
				exitID     llvm.Value
			)
			if len(slowEntries) > 1 {
				trampRaw = make([]llvm.BasicBlock, len(slowEntries))
				trampBlks = make([]llssa.BasicBlock, len(slowEntries))
				ib := b.LLVMBuilder()
				for j := range slowEntries {
					tr := ctx.AddBasicBlock(fn.LLVMValue(), fmt.Sprintf("corov2.enter.tramp.%d", j))
					ib.SetInsertPointAtEnd(tr)
					ib.CreateBr(enterRaw)
					trampRaw[j] = tr
					trampBlks[j] = fn.WrapCoroV2RawBlock(tr)
				}
				ib.SetInsertPointAtEnd(enterRaw)
				i32Ty := p.prog.Int32().LLVMType()
				exitID = ib.CreatePHI(i32Ty, "corov2.enter.id")
				idVals := make([]llvm.Value, len(slowEntries))
				for j := range slowEntries {
					idVals[j] = llvm.ConstInt(i32Ty, uint64(j), false)
				}
				exitID.AddIncoming(idVals, trampRaw)

				// Precompute which fast blocks dominate all fast->slow boundary preds.
				var boundaryPreds []*ssa.BasicBlock
				seenPred := make([]bool, len(f.Blocks))
				for _, se := range slowEntries {
					for _, pred := range se.Preds {
						if fastBlks[pred.Index] && !seenPred[pred.Index] {
							seenPred[pred.Index] = true
							boundaryPreds = append(boundaryPreds, pred)
						}
					}
				}
				fastDomAll = make([]bool, len(f.Blocks))
				for _, blk := range f.Blocks {
					if !fastBlks[blk.Index] {
						continue
					}
					domAll := true
					for _, bp := range boundaryPreds {
						if !blk.Dominates(bp) {
							domAll = false
							break
						}
					}
					fastDomAll[blk.Index] = domAll
				}
			}

			coro := b.BeginCoroV2At(fn, fn.Block(0).FirstLLVMBlock(), enterRaw, fn.CoroV2GParam(), fn.CoroV2ResParam(), desc, true)
			st := &coroV2FuncState{
				coro:            coro,
				fn:              fn,
				goFn:            f,
				origSig:         sig,
				lpadBlk:         lpadBlk,
				unwindBlk:       unwindBlk,
				tailCalls:       lazyTailCalls,
				tailBlocks:      lazyTailBlocks,
				fastBlks:        fastBlks,
				lazySlowEntries: slowEntries,
				lazySlowIdx:     slowIdx,
				lazyTrampRaw:    trampRaw,
				lazyTrampBlks:   trampBlks,
				lazyFastDomAll:  fastDomAll,
				lazyEnterRaw:    enterRaw,
				lazyEnterBlk:    fn.WrapCoroV2RawBlock(enterRaw),
				fastLpadBlk:     fastLpadBlk,
				headerPreempt:   coroV2ComputeHeaderPreempt(f, fastBlks, nil),
			}
			p.coroV2 = st

			// Initialize defer state slots inside coro.BodyStart() so fast paths
			// never touch deferHead/deferInUnw/deferRetIdx, then dispatch to slowEntries.
			if funcHasDefer(f) {
				st.initDeferSlots(b)
			}
			if len(slowEntries) == 1 {
				b.LLVMBuilder().CreateBr(fn.Block(slowEntries[0].Index).FirstLLVMBlock())
			} else {
				ib := b.LLVMBuilder()
				i32Ty := p.prog.Int32().LLVMType()
				sw := ib.CreateSwitch(exitID, fn.Block(slowEntries[0].Index).FirstLLVMBlock(), len(slowEntries)-1)
				for j := 1; j < len(slowEntries); j++ {
					sw.AddCase(llvm.ConstInt(i32Ty, uint64(j), false), fn.Block(slowEntries[j].Index).FirstLLVMBlock())
				}
			}

			// Restore builder to function entry block (block 0) and attach fastLpad.
			b.SetBlock(fn.Block(0))
			fn.SetCoroV2Lpad(fastLpadBlk)
			return
		}
	}

	coro := b.BeginCoroV2(fn, fn.CoroV2GParam(), fn.CoroV2ResParam(), desc, true)

	lpadBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.lpad")
	unwindBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.unwind")
	fn.SetCoroV2Lpad(lpadBlk)

	st := &coroV2FuncState{
		coro:          coro,
		fn:            fn,
		goFn:          f,
		origSig:       sig,
		lpadBlk:       lpadBlk,
		unwindBlk:     unwindBlk,
		headerPreempt: coroV2ComputeHeaderPreempt(f, nil, nil),
	}
	p.coroV2 = st

	// If this function calls recover(), claim any pending direct-defer token
	// right at entry before nested calls can clear or steal it. Otherwise clear
	// PendingRecover so a deferred function without recover() cannot leak its
	// token to nested callees (Go spec + GOROOT issue73916/recover.go).
	if p.functionUsesRecover(f) {
		st.recoverTok = coro.EmitBindRecover()
	} else if !isCoroV2RecoverTransparent(f) {
		coro.EmitClearPendingRecover()
	}

	// Pre-allocate defer state slots if the function contains any Defer/RunDefers.
	if funcHasDefer(f) {
		st.initDeferSlots(b)
	}
}

// coroV2TailOnlyCalls reports whether Async function f has no defers, no
// recover, no loop back-edges, no chan/select/special-runtime suspends, and
// every suspending call is a direct tail call (either returning immediately or
// jumping directly to a pure Phi+Return block) whose results match f's Return
// verbatim (or are discarded by a void caller). Such functions (e.g.
// sync.Mutex.Lock, sync.Once.Do, internal/poll.FD.{writeUnlock,readUnlock,decref},
// net.TCPConn.Read, os.File.read/write/seek) execute with zero coroutine frame
// while obeying the exact $async ABI.
func (p *context) coroV2TailOnlyCalls(f *ssa.Function) (map[*ssa.Call]bool, map[*ssa.BasicBlock]bool, []bool, bool) {
	if f == nil || len(f.Blocks) == 0 || f.Recover != nil {
		return nil, nil, nil, false
	}
	if f.Name() == "init" || strings.HasPrefix(f.Name(), "init$") {
		return nil, nil, nil, false
	}
	if p.pkg != nil && p.pkg.Path() == "main" && f.Name() == "main" {
		return nil, nil, nil, false
	}
	if funcHasDefer(f) || p.functionUsesRecover(f) {
		return nil, nil, nil, false
	}
	live := corov2.LiveBlocks(f)
	fRes := p.patchType(f.Signature).(*types.Signature).Results()
	var tailCalls map[*ssa.Call]bool
	var tailBlocks map[*ssa.BasicBlock]bool

	isSpecialRuntime := func(cv *ssa.Function) bool {
		if cv == nil || cv.Pkg == nil || cv.Pkg.Pkg == nil {
			return false
		}
		switch cv.Pkg.Pkg.Path() {
		case "runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime",
			"github.com/xgo-dev/llgo/runtime/internal/runtime":
			switch cv.Name() {
			case "Gosched", "coroV2Suspend", "Goexit":
				return true
			}
		case "time", "github.com/xgo-dev/llgo/runtime/internal/lib/time":
			if cv.Name() == "Sleep" {
				return true
			}
		case "internal/poll":
			if cv.Name() == "runtime_corov2_pollSuspend" || cv.Name() == "runtime_corov2_pollWaitStart" {
				return true
			}
		}
		return false
	}

	// Never tail-call with an argument derived from a non-heap stack alloca,
	// because a suspended tail callee outlives this function's native stack frame.
	argUsesLocalAlloca := func(val ssa.Value) bool {
		seen := map[ssa.Value]bool{}
		work := []ssa.Value{val}
		for len(work) > 0 {
			cur := work[len(work)-1]
			work = work[:len(work)-1]
			if cur == nil || seen[cur] {
				continue
			}
			seen[cur] = true
			switch x := cur.(type) {
			case *ssa.Alloc:
				if !x.Heap {
					return true
				}
			case *ssa.FieldAddr:
				work = append(work, x.X)
			case *ssa.IndexAddr:
				work = append(work, x.X)
			case *ssa.Slice:
				work = append(work, x.X)
			case *ssa.Convert:
				work = append(work, x.X)
			case *ssa.ChangeType:
				work = append(work, x.X)
			case *ssa.Phi:
				work = append(work, x.Edges...)
			}
		}
		return false
	}

	// resolvePureJumpReturn checks whether a *ssa.Jump from curBlk lands on a
	// pure Return block containing ONLY Phi/DebugRef/Return instructions, and
	// returns (ret, predIdx, ok) where retBlk.Preds[predIdx] == curBlk uniquely.
	resolvePureJumpReturn := func(curBlk *ssa.BasicBlock) (*ssa.Return, *ssa.BasicBlock, int, bool) {
		if len(curBlk.Succs) != 1 {
			return nil, nil, -1, false
		}
		retBlk := curBlk.Succs[0]
		if retBlk == nil || retBlk == curBlk || !live[retBlk.Index] || retBlk.Dominates(curBlk) {
			return nil, nil, -1, false
		}
		var ret *ssa.Return
		for _, ins := range retBlk.Instrs {
			switch t := ins.(type) {
			case *ssa.Phi, *ssa.DebugRef:
			case *ssa.Return:
				if ret != nil {
					return nil, nil, -1, false
				}
				ret = t
			default:
				return nil, nil, -1, false
			}
		}
		if ret == nil {
			return nil, nil, -1, false
		}
		predIdx := -1
		for i, pred := range retBlk.Preds {
			if pred == curBlk {
				if predIdx >= 0 {
					return nil, nil, -1, false
				}
				predIdx = i
			}
		}
		if predIdx < 0 {
			return nil, nil, -1, false
		}
		return ret, retBlk, predIdx, true
	}

	// checkSoleConsumer verifies val's sole non-debug referrer is consumer (either
	// ret directly, or a Phi in retBlk referencing val strictly on predIdx).
	checkSoleConsumer := func(val ssa.Value, consumer ssa.Instruction, retBlk *ssa.BasicBlock, predIdx int) bool {
		refs, ok := nonDebugReferrers(val)
		if !ok || len(refs) != 1 || refs[0] != consumer {
			return false
		}
		if phi, ok := consumer.(*ssa.Phi); ok {
			if phi.Block() != retBlk || predIdx < 0 || predIdx >= len(phi.Edges) || phi.Edges[predIdx] != val {
				return false
			}
			for i, edge := range phi.Edges {
				if i != predIdx && edge == val {
					return false
				}
			}
		}
		return true
	}

	pkgPath := ""
	if f.Pkg != nil && f.Pkg.Pkg != nil {
		pkgPath = llssa.PathOf(f.Pkg.Pkg)
	} else if p.pkg != nil {
		pkgPath = p.pkg.Path()
	}
	allowPureLoops := corov2.IsLeafLoopPlainPkg(pkgPath)

	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		if !allowPureLoops {
			for _, s := range blk.Succs {
				if s.Dominates(blk) {
					return nil, nil, nil, false
				}
			}
		}
		for idx, ins := range blk.Instrs {
			switch iv := ins.(type) {
			case *ssa.Defer, *ssa.RunDefers, *ssa.Send, *ssa.Select:
				return nil, nil, nil, false
			case *ssa.UnOp:
				if iv.Op == token.ARROW {
					return nil, nil, nil, false
				}
			case *ssa.Call:
				var (
					isSuspending bool
					calleeSig    *types.Signature
				)
				if mthd := iv.Call.Method; mthd != nil {
					if p.reflectTypeMethodCheck(&iv.Call, mthd).Kind != 0 {
						return nil, nil, nil, false
					}
					isSuspending = true
					calleeSig = p.patchType(mthd.Type()).(*types.Signature)
				} else {
					kind := p.funcKind(iv.Call.Value)
					if kind == fnIgnore {
						continue
					}
					switch cv := iv.Call.Value.(type) {
					case *ssa.Builtin:
						if cv.Name() == "recover" || cv.Name() == "ssa:deferstack" {
							return nil, nil, nil, false
						}
					case *ssa.Function:
						if isSpecialRuntime(cv) {
							return nil, nil, nil, false
						}
						_, _, ftype := p.funcName(cv)
						if ftype == goFunc && p.coroV2FuncIsAsync(cv) && !p.coroV2CanSpecializePlainCall(cv, &iv.Call) {
							if cv.Pkg != nil && cv.Pkg.Pkg != nil && cv.Pkg.Pkg.Path() == "reflect" {
								return nil, nil, nil, false
							}
							isSuspending = true
							calleeSig = p.patchType(cv.Signature).(*types.Signature)
						}
					default:
						// Dynamic closure/funcval call (skip //llgo:type C function pointers).
						if _, ok := iv.Call.Value.Type().Underlying().(*types.Signature); ok {
							if !p.type_(iv.Call.Value.Type(), llssa.InGo).IsFuncPtr() {
								isSuspending = true
								calleeSig = p.patchType(iv.Call.Signature()).(*types.Signature)
							}
						}
					}
				}
				if !isSuspending {
					continue
				}
				// Verify no stack alloca escapes into this suspending tail call.
				if iv.Call.IsInvoke() && argUsesLocalAlloca(iv.Call.Value) {
					return nil, nil, nil, false
				}
				for _, arg := range iv.Call.Args {
					if argUsesLocalAlloca(arg) {
						return nil, nil, nil, false
					}
				}
				// Verify iv is immediately followed by Extract/DebugRef and either
				// Return or a pure Jump to a Phi+Return block forwarding iv's exact
				// results in order with identical types (or discarding in void f).
				var (
					ret      *ssa.Return
					jmp      *ssa.Jump
					retBlk   *ssa.BasicBlock
					predIdx  = -1
					extracts = map[*ssa.Extract]bool{}
				)
				for _, tail := range blk.Instrs[idx+1:] {
					switch t := tail.(type) {
					case *ssa.DebugRef:
					case *ssa.Extract:
						if t.Tuple != iv {
							return nil, nil, nil, false
						}
						extracts[t] = true
					case *ssa.Return:
						if ret != nil || jmp != nil {
							return nil, nil, nil, false
						}
						ret = t
					case *ssa.Jump:
						if ret != nil || jmp != nil {
							return nil, nil, nil, false
						}
						jmp = t
					default:
						return nil, nil, nil, false
					}
				}
				if jmp != nil {
					var ok bool
					ret, retBlk, predIdx, ok = resolvePureJumpReturn(blk)
					if !ok {
						return nil, nil, nil, false
					}
				}
				if ret == nil {
					return nil, nil, nil, false
				}
				cRes := calleeSig.Results()
				if len(ret.Results) != fRes.Len() {
					return nil, nil, nil, false
				}
				if fRes.Len() == 0 {
					// Void caller: either void callee or discarded callee result(s);
					// coroV2TryTailCall passes res=null so callee never touches res.
					refs, ok := nonDebugReferrers(iv)
					if !ok {
						return nil, nil, nil, false
					}
					for _, r := range refs {
						ex, isEx := r.(*ssa.Extract)
						if !isEx || !extracts[ex] {
							return nil, nil, nil, false
						}
						exRefs, exOK := nonDebugReferrers(ex)
						if !exOK || len(exRefs) != 0 {
							return nil, nil, nil, false
						}
					}
				} else {
					if cRes.Len() != fRes.Len() {
						return nil, nil, nil, false
					}
					for k := 0; k < fRes.Len(); k++ {
						if !types.Identical(cRes.At(k).Type(), fRes.At(k).Type()) {
							return nil, nil, nil, false
						}
					}
					resolveRetVal := func(rv ssa.Value) (ssa.Value, ssa.Instruction, bool) {
						if retBlk != nil {
							if phi, ok := rv.(*ssa.Phi); ok && phi.Block() == retBlk {
								if predIdx < 0 || predIdx >= len(phi.Edges) {
									return nil, nil, false
								}
								return phi.Edges[predIdx], phi, true
							}
						}
						return rv, ret, true
					}
					switch len(ret.Results) {
					case 1:
						v0, consumer, ok := resolveRetVal(ret.Results[0])
						if !ok || v0 != iv || !checkSoleConsumer(iv, consumer, retBlk, predIdx) {
							return nil, nil, nil, false
						}
					default:
						for k, rv := range ret.Results {
							vk, consumer, ok := resolveRetVal(rv)
							if !ok {
								return nil, nil, nil, false
							}
							ex, ok := vk.(*ssa.Extract)
							if !ok || !extracts[ex] || ex.Index != k {
								return nil, nil, nil, false
							}
							if !checkSoleConsumer(ex, consumer, retBlk, predIdx) {
								return nil, nil, nil, false
							}
						}
						if refs, ok := nonDebugReferrers(iv); !ok || len(refs) != len(extracts) {
							return nil, nil, nil, false
						}
					}
				}
				if tailCalls == nil {
					tailCalls = make(map[*ssa.Call]bool, 2)
					tailBlocks = make(map[*ssa.BasicBlock]bool, 2)
				}
				tailCalls[iv] = true
				tailBlocks[blk] = true
			}
		}
	}

	// Recompute reachable blocks without following outgoing edges of tailBlocks
	// (which now return directly), so any Jump->Return block whose live
	// predecessors were all tail-terminated is cleanly pruned without empty Phis.
	tailLive := make([]bool, len(f.Blocks))
	tailLive[0] = true
	work := []*ssa.BasicBlock{f.Blocks[0]}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		if tailBlocks[cur] {
			continue
		}
		for _, succ := range cur.Succs {
			if !live[succ.Index] || !corov2.LiveEdge(cur, succ) || tailLive[succ.Index] {
				continue
			}
			tailLive[succ.Index] = true
			work = append(work, succ)
		}
	}
	return tailCalls, tailBlocks, tailLive, true
}

// coroV2TryTailCall lowers a verified suspending tail call inside a tailOnly
// Async function or a lazy-entry fast-prefix block, forwarding (g, res)
// directly with zero coroutine frame.
func (p *context) coroV2TryTailCall(b llssa.Builder, instr ssa.Instruction) bool {
	if p.coroV2 == nil || (!p.coroV2.tailOnly && p.coroV2.fastBlks == nil) {
		return false
	}
	callInstr, ok := instr.(*ssa.Call)
	if !ok || !p.coroV2.tailCalls[callInstr] {
		return false
	}
	st := p.coroV2
	call := &callInstr.Call
	p.checkMethodCallReceiver(b, call)
	p.emitPCLineLabel(b, call.Pos())
	discardRes := st.origSig.Results() == nil || st.origSig.Results().Len() == 0

	if mthd := call.Method; mthd != nil {
		o := p.compileValue(b, call.Value)
		im := b.ImethodLocal(o, mthd)
		hasVArg := fnNormal
		if llssa.HasNameValist(call.Signature()) {
			hasVArg = fnHasVArg
		}
		args := p.compileValues(b, call.Args, hasVArg)
		origSig := p.patchType(mthd.Type()).(*types.Signature)
		b.EmitCoroV2TailCallIfaceMethod(st.fn, im, origSig, args, discardRes)
		return true
	}

	kind := p.funcKind(call.Value)
	switch cv := call.Value.(type) {
	case *ssa.Function:
		aFn, _, _ := p.compileFunction(cv)
		args := p.compileValues(b, call.Args, kind)
		origSig := p.patchType(cv.Signature).(*types.Signature)
		b.EmitCoroV2TailCallAsync(st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, args, discardRes)
		return true
	default:
		fn := p.compileValue(b, cv)
		args := p.compileDynamicCallValues(b, call, kind)
		origSig := p.patchType(call.Signature()).(*types.Signature)
		b.EmitCoroV2TailCallClosure(st.fn, fn, origSig, args, discardRes)
		return true
	}
}

// coroV2LazyEntryPlan finds an acyclic pure fast-path prefix starting at
// f.Blocks[0] containing >=1 Return and a unique slow-path entry block
// dominating all suspending/defer/loop blocks. When present, llvm.coro.begin
// is placed in a pre-header before slowEntry so fast paths allocate zero frame.
// Direct matching-result tail-async exit blocks (no outgoing edges, no local
// stack allocas escaping) are also included in fastBlks so functions with only
// a rare non-tail slow branch (e.g. encoding/json/v2.makeStringArshaler$1)
// never allocate a coroutine frame on their normal or tail-call paths.
func (p *context) coroV2LazyEntryPlan(f *ssa.Function) ([]bool, []*ssa.BasicBlock, map[*ssa.Call]bool, map[*ssa.BasicBlock]bool) {
	if f == nil || len(f.Blocks) < 2 {
		return nil, nil, nil, nil
	}
	if f.Name() == "init" || strings.HasPrefix(f.Name(), "init$") {
		return nil, nil, nil, nil
	}
	if p.pkg != nil && p.pkg.Path() == "main" && f.Name() == "main" {
		return nil, nil, nil, nil
	}
	if p.functionUsesRecover(f) {
		return nil, nil, nil, nil
	}
	allowTailExits := !p.needsPCLineNoInline(f) && !hasNoInlineDirective(f)
	if allowTailExits {
		if pkgTypes, _, _ := p.funcName(f); needsRuntimeStackNoInline(pkgTypes, f) {
			allowTailExits = false
		}
	}
	fRes := p.patchType(f.Signature).(*types.Signature).Results()
	argUsesLocalAlloca := func(val ssa.Value) bool {
		seen := map[ssa.Value]bool{}
		work := []ssa.Value{val}
		for len(work) > 0 {
			cur := work[len(work)-1]
			work = work[:len(work)-1]
			if cur == nil || seen[cur] {
				continue
			}
			seen[cur] = true
			switch x := cur.(type) {
			case *ssa.Alloc:
				if !x.Heap {
					return true
				}
			case *ssa.FieldAddr:
				work = append(work, x.X)
			case *ssa.IndexAddr:
				work = append(work, x.X)
			case *ssa.Slice:
				work = append(work, x.X)
			case *ssa.Convert:
				work = append(work, x.X)
			case *ssa.ChangeType:
				work = append(work, x.X)
			case *ssa.Phi:
				work = append(work, x.Edges...)
			case *ssa.MakeInterface:
				work = append(work, x.X)
			}
		}
		return false
	}
	// Walk the exact CFG emitted by compileBlock (all blocks reachable from
	// Blocks[0] via Succs, without pruning constant branches since Async
	// functions leave p.coroV2LiveBlocks == nil). This guarantees every LLVM
	// CFG path leaving fastBlks passes exclusively through slowEntry.
	n := len(f.Blocks)
	reach := make([]bool, n)
	rwork := []*ssa.BasicBlock{f.Blocks[0]}
	reach[0] = true
	for len(rwork) > 0 {
		cur := rwork[len(rwork)-1]
		rwork = rwork[:len(rwork)-1]
		for _, succ := range cur.Succs {
			if !reach[succ.Index] {
				reach[succ.Index] = true
				rwork = append(rwork, succ)
			}
		}
	}
	isSpecialRuntime := func(cv *ssa.Function) bool {
		if cv == nil || cv.Pkg == nil || cv.Pkg.Pkg == nil {
			return false
		}
		switch cv.Pkg.Pkg.Path() {
		case "runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime",
			"github.com/xgo-dev/llgo/runtime/internal/runtime":
			switch cv.Name() {
			case "Gosched", "coroV2Suspend", "Goexit":
				return true
			}
		case "time", "github.com/xgo-dev/llgo/runtime/internal/lib/time":
			if cv.Name() == "Sleep" {
				return true
			}
		case "internal/poll":
			if cv.Name() == "runtime_corov2_pollSuspend" || cv.Name() == "runtime_corov2_pollWaitStart" {
				return true
			}
		}
		return false
	}
	pkgPath := ""
	if f.Pkg != nil && f.Pkg.Pkg != nil {
		pkgPath = llssa.PathOf(f.Pkg.Pkg)
	} else if p.pkg != nil {
		pkgPath = p.pkg.Path()
	}
	allowPureLoops := corov2.IsLeafLoopPlainPkg(pkgPath)
	candTailCalls := make([]*ssa.Call, n)
	blockIsPure := func(blk *ssa.BasicBlock) bool {
		if blk == f.Recover || (!allowPureLoops && isBlockInLoop(blk)) {
			return false
		}
		var blkTail *ssa.Call
		for idx, ins := range blk.Instrs {
			switch iv := ins.(type) {
			case *ssa.Defer, *ssa.RunDefers, *ssa.Send, *ssa.Select, *ssa.Panic:
				return false
			case *ssa.Range:
				// Allowed in fastBlks only if every use (*ssa.Next) stays strictly
				// inside fastBlks (verified below after fastBlks is computed).
			case *ssa.UnOp:
				if iv.Op == token.ARROW {
					return false
				}
			case *ssa.Call:
				var (
					isSusp    bool
					calleeSig *types.Signature
				)
				if mthd := iv.Call.Method; mthd != nil {
					if p.reflectTypeMethodCheck(&iv.Call, mthd).Kind != 0 {
						return false
					}
					isSusp = true
					calleeSig = p.patchType(mthd.Type()).(*types.Signature)
				} else {
					if p.funcKind(iv.Call.Value) == fnIgnore {
						continue
					}
					switch cv := iv.Call.Value.(type) {
					case *ssa.Builtin:
						if cv.Name() == "recover" || cv.Name() == "ssa:deferstack" {
							return false
						}
					case *ssa.Function:
						if isSpecialRuntime(cv) {
							return false
						}
						_, _, ftype := p.funcName(cv)
						switch ftype {
						case llgoAlloca, llgoAllocaCStr, llgoAllocaCStrs, llgoSigsetjmp:
							return false
						case goFunc:
							if p.coroV2FuncIsAsync(cv) && !p.coroV2CanSpecializePlainCall(cv, &iv.Call) {
								if cv.Pkg != nil && cv.Pkg.Pkg != nil && cv.Pkg.Pkg.Path() == "reflect" {
									return false
								}
								isSusp = true
								calleeSig = p.patchType(cv.Signature).(*types.Signature)
							}
						}
					default:
						if _, ok := iv.Call.Value.Type().Underlying().(*types.Signature); ok {
							if !p.type_(iv.Call.Value.Type(), llssa.InGo).IsFuncPtr() {
								isSusp = true
								calleeSig = p.patchType(iv.Call.Signature()).(*types.Signature)
							}
						}
					}
				}
				if !isSusp {
					continue
				}
				// Allow a direct tail-async exit block (no outgoing edges,
				// matching results, no escaping stack alloca) as a pure fast exit.
				if !allowTailExits || blk == f.Blocks[0] || len(blk.Succs) != 0 || blkTail != nil {
					return false
				}
				if iv.Call.IsInvoke() && argUsesLocalAlloca(iv.Call.Value) {
					return false
				}
				for _, arg := range iv.Call.Args {
					if argUsesLocalAlloca(arg) {
						return false
					}
				}
				var ret *ssa.Return
				extracts := map[*ssa.Extract]bool{}
				for _, tail := range blk.Instrs[idx+1:] {
					switch t := tail.(type) {
					case *ssa.DebugRef:
					case *ssa.Extract:
						if t.Tuple != iv {
							return false
						}
						extracts[t] = true
					case *ssa.Return:
						if ret != nil {
							return false
						}
						ret = t
					default:
						return false
					}
				}
				if ret == nil || len(ret.Results) != fRes.Len() {
					return false
				}
				cRes := calleeSig.Results()
				if fRes.Len() == 0 {
					refs, ok := nonDebugReferrers(iv)
					if !ok {
						return false
					}
					for _, r := range refs {
						ex, isEx := r.(*ssa.Extract)
						if !isEx || !extracts[ex] {
							return false
						}
						exRefs, exOK := nonDebugReferrers(ex)
						if !exOK || len(exRefs) != 0 {
							return false
						}
					}
				} else {
					if cRes.Len() != fRes.Len() {
						return false
					}
					for k := 0; k < fRes.Len(); k++ {
						if !types.Identical(cRes.At(k).Type(), fRes.At(k).Type()) {
							return false
						}
					}
					if len(ret.Results) == 1 {
						if ret.Results[0] != iv {
							return false
						}
						refs, ok := nonDebugReferrers(iv)
						if !ok || len(refs) != 1 || refs[0] != ret {
							return false
						}
					} else {
						for k, rv := range ret.Results {
							ex, ok := rv.(*ssa.Extract)
							if !ok || !extracts[ex] || ex.Index != k {
								return false
							}
							exRefs, exOK := nonDebugReferrers(ex)
							if !exOK || len(exRefs) != 1 || exRefs[0] != ret {
								return false
							}
						}
						refs, ok := nonDebugReferrers(iv)
						if !ok || len(refs) != len(extracts) {
							return false
						}
					}
				}
				blkTail = iv
			}
		}
		candTailCalls[blk.Index] = blkTail
		return true
	}

	if !blockIsPure(f.Blocks[0]) {
		return nil, nil, nil, nil
	}
	pure := make([]bool, n)
	livePreds := make([]int, n)
	for _, blk := range f.Blocks {
		if !reach[blk.Index] {
			continue
		}
		pure[blk.Index] = blockIsPure(blk)
		for _, pred := range blk.Preds {
			if reach[pred.Index] {
				livePreds[blk.Index]++
			}
		}
	}
	if livePreds[0] != 0 {
		return nil, nil, nil, nil
	}

	fastBlks := make([]bool, n)
	hasFastRet := false
	if allowPureLoops {
		// Forward closure from all non-pure blocks: any block NOT reachable
		// from a non-pure block stays in fastBlks, guaranteeing that no edge
		// can ever re-enter fastBlks from slowBlks while permitting bounded
		// pure stdlib loops (e.g. CanonicalMIMEHeaderKey, ReadSlice) to run
		// frameless before coro.begin.
		notFast := make([]bool, n)
		var nfQueue []*ssa.BasicBlock
		for _, blk := range f.Blocks {
			if reach[blk.Index] && !pure[blk.Index] {
				notFast[blk.Index] = true
				nfQueue = append(nfQueue, blk)
			}
		}
		for len(nfQueue) > 0 {
			cur := nfQueue[0]
			nfQueue = nfQueue[1:]
			for _, succ := range cur.Succs {
				if reach[succ.Index] && !notFast[succ.Index] {
					notFast[succ.Index] = true
					nfQueue = append(nfQueue, succ)
				}
			}
		}
		if notFast[0] {
			return nil, nil, nil, nil
		}
		for _, blk := range f.Blocks {
			if reach[blk.Index] && !notFast[blk.Index] {
				fastBlks[blk.Index] = true
				if candTailCalls[blk.Index] != nil {
					hasFastRet = true
				} else if len(blk.Instrs) > 0 {
					if _, ok := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return); ok {
						hasFastRet = true
					}
				}
			}
		}
	} else {
		fastSeen := make([]int, n)
		fastBlks[0] = true
		queue := []*ssa.BasicBlock{f.Blocks[0]}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if candTailCalls[cur.Index] != nil {
				hasFastRet = true
			} else if len(cur.Instrs) > 0 {
				if _, ok := cur.Instrs[len(cur.Instrs)-1].(*ssa.Return); ok {
					hasFastRet = true
				}
			}
			for _, succ := range cur.Succs {
				if !reach[succ.Index] {
					continue
				}
				fastSeen[succ.Index]++
				if !fastBlks[succ.Index] && pure[succ.Index] && fastSeen[succ.Index] == livePreds[succ.Index] {
					fastBlks[succ.Index] = true
					queue = append(queue, succ)
				}
			}
		}
	}
	if !hasFastRet {
		return nil, nil, nil, nil
	}

	seenSlow := make([]bool, n)
	var slowEntries []*ssa.BasicBlock
	for _, blk := range f.Blocks {
		if !fastBlks[blk.Index] {
			continue
		}
		for _, succ := range blk.Succs {
			if !reach[succ.Index] || fastBlks[succ.Index] || seenSlow[succ.Index] {
				continue
			}
			if succ == f.Blocks[0] || succ == f.Recover {
				return nil, nil, nil, nil
			}
			seenSlow[succ.Index] = true
			slowEntries = append(slowEntries, succ)
			if len(slowEntries) > 16 {
				return nil, nil, nil, nil
			}
		}
	}
	if len(slowEntries) == 0 {
		return nil, nil, nil, nil
	}
	// Soundness invariant for LLVM CoroSplit with lazy coro.begin:
	// Any stack alloca (!v.Heap) defined in fastBlks whose address is taken
	// (anything other than direct Load / Store-to-Addr) must have all transitive
	// uses confined strictly inside fastBlks; otherwise a derived pointer or
	// slice captured before coro.begin could dangle after the first suspend.
	for _, blk := range f.Blocks {
		if !fastBlks[blk.Index] {
			continue
		}
		for _, ins := range blk.Instrs {
			if rng, ok := ins.(*ssa.Range); ok {
				if !coroV2ValueStaysInBlocks(rng, fastBlks) {
					return nil, nil, nil, nil
				}
				continue
			}
			alloc, ok := ins.(*ssa.Alloc)
			if !ok || alloc.Heap {
				continue
			}
			if !p.coroV2FastAllocSafeAcrossCoroBegin(alloc, fastBlks) {
				return nil, nil, nil, nil
			}
		}
	}
	var tailCalls map[*ssa.Call]bool
	var tailBlocks map[*ssa.BasicBlock]bool
	for _, blk := range f.Blocks {
		if fastBlks[blk.Index] && candTailCalls[blk.Index] != nil {
			if tailCalls == nil {
				tailCalls = make(map[*ssa.Call]bool, 4)
				tailBlocks = make(map[*ssa.BasicBlock]bool, 4)
			}
			tailCalls[candTailCalls[blk.Index]] = true
			tailBlocks[blk] = true
		}
	}
	return fastBlks, slowEntries, tailCalls, tailBlocks
}

// coroV2FastAllocSafeAcrossCoroBegin reports whether a stack-local *ssa.Alloc
// in fastBlks can never leak a derived stack address across coro.begin into
// slowBlks. Either it is accessed solely via direct loads and stores (no
// address escapes), or it neither escapes nor has any use outside fastBlks.
func (p *context) coroV2FastAllocSafeAcrossCoroBegin(alloc *ssa.Alloc, fastBlks []bool) bool {
	refs, ok := nonDebugReferrers(alloc)
	if !ok {
		return false
	}
	directOnly := true
	for _, ref := range refs {
		switch r := ref.(type) {
		case *ssa.UnOp:
			if r.Op != token.MUL || r.X != alloc {
				directOnly = false
			}
		case *ssa.Store:
			if r.Addr != alloc || r.Val == alloc {
				directOnly = false
			}
		default:
			directOnly = false
		}
	}
	if directOnly {
		return true
	}
	if isBlockInLoop(alloc.Block()) {
		return false
	}
	return coroV2ValueStaysInBlocks(alloc, fastBlks) && p.coroV2ValueDoesNotEscape(alloc, 0, false)
}

// coroV2ValueStaysInBlocks conservatively reports whether root and all values
// transitively derived from it are used strictly within allowedBlks.
func coroV2ValueStaysInBlocks(root ssa.Value, allowedBlks []bool) bool {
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
			blk := ref.Block()
			if blk == nil || blk.Index < 0 || blk.Index >= len(allowedBlks) || !allowedBlks[blk.Index] {
				return false
			}
			switch r := ref.(type) {
			case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.ChangeType, *ssa.Convert, *ssa.Phi:
				if val, ok := r.(ssa.Value); ok && !seen[val] {
					seen[val] = true
					work = append(work, val)
				}
			case *ssa.Call:
				// If the call returns a pointer/slice/interface/struct, trace its result too.
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.Store:
				if r.Addr != cur || r.Val == cur {
					return false
				}
			case *ssa.UnOp:
				if r.Op != token.MUL || r.X != cur {
					return false
				}
			case *ssa.BinOp:
				if r.Op != token.EQL && r.Op != token.NEQ {
					return false
				}
			case *ssa.Lookup:
			default:
				return false
			}
		}
	}
	return true
}

func (p *context) coroV2BlockTarget(from, to *ssa.BasicBlock) llssa.BasicBlock {
	if st := p.coroV2; st != nil {
		if st.osrFastPlan != nil {
			if !st.osrFastPlan.fastBlks[to.Index] {
				if idx, ok := st.osrFastPlan.slowEntryID[to]; ok {
					return st.osrExitBlks[idx]
				}
			}
			return p.fn.Block(to.Index)
		}
		if st.fastWrapBlks != nil {
			if !st.fastWrapBlks[to.Index] || to.Dominates(from) {
				return st.fastFallbackBlk
			}
			return p.fn.Block(to.Index)
		}
		if !st.syncFallbackRaw.IsNil() && st.syncFastPlan != nil &&
			(from == st.syncFastPlan.callBlk || st.syncFastPlan.fastPostBlks[from.Index]) &&
			!st.syncFastPlan.fastPostBlks[to.Index] {
			return st.syncFallbackBlk
		}
		if st.fastBlks != nil && st.fastBlks[from.Index] {
			if idx, ok := st.lazySlowIdx[to]; ok {
				if len(st.lazyTrampBlks) > 0 {
					return st.lazyTrampBlks[idx]
				}
				return st.lazyEnterBlk
			}
		}
	}
	return p.fn.Block(to.Index)
}

// beginCoroV2FastWrapper configures fn as a plain non-coroutine $async entry
// wrapper that runs the verified acyclic fast DAG (fastBlks) with zero frame
// allocation and tail-forwards to slowFn on any fallback edge.
func (p *context) beginCoroV2FastWrapper(b llssa.Builder, fn, slowFn llssa.Function, f *ssa.Function, sig *types.Signature, fastBlks []bool) {
	ctx := p.prog.LLVMContext()
	b.SetBlock(fn.Block(0))
	b.EmitCoroV2TailPersonality(fn)
	lpadBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.fast.lpad")
	fallbackRaw := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.fast.slow")
	fn.SetCoroV2Lpad(lpadBlk)
	if !isCoroV2RecoverTransparent(f) {
		b.EmitCoroV2ClearPendingRecover(fn.CoroV2GParam().LLVMValue())
	}
	p.coroV2 = &coroV2FuncState{
		fn:              fn,
		goFn:            f,
		origSig:         sig,
		lpadBlk:         lpadBlk,
		tailOnly:        true,
		fastWrapBlks:    fastBlks,
		fastFallbackRaw: fallbackRaw,
		fastFallbackBlk: fn.WrapCoroV2RawBlock(fallbackRaw),
		fastSlowFn:      slowFn,
	}
}

// coroV2SingleCallSyncFastPlan identifies compact Async functions with no
// defer/recover/chan/select/panic whose ONLY suspending operation is a single
// non-loop *ssa.Call (direct, interface invoke, or closure) whose block
// dominates its entire post-call continuation. Such functions (e.g.
// net.(*conn).Read/Write, net.(*netFD).Read/Write, checkConnErrorWriter.Write,
// persistConnWriter.Write, bufio.(*Writer).Flush, canonicalMIMEHeaderKey) run
// with zero coroutine frame whenever the child completes synchronously, and
// lazily spawn a tiny cold .susp continuation coroutine only on real suspension.
func (p *context) coroV2SingleCallSyncFastPlan(f *ssa.Function) *coroV2SyncFastCallPlan {
	if f == nil || len(f.Blocks) == 0 || f.Recover != nil {
		return nil
	}
	if f.Name() == "init" || strings.HasPrefix(f.Name(), "init$") {
		return nil
	}
	if p.pkg != nil && p.pkg.Path() == "main" && f.Name() == "main" {
		return nil
	}
	if funcHasDefer(f) || p.functionUsesRecover(f) {
		return nil
	}
	if _, _, _, ok := p.coroV2TailOnlyCalls(f); ok {
		return nil
	}

	pkgPath := ""
	if f.Pkg != nil && f.Pkg.Pkg != nil {
		pkgPath = llssa.PathOf(f.Pkg.Pkg)
	} else if p.pkg != nil {
		pkgPath = p.pkg.Path()
	}
	allowLeafLoops := corov2.IsLeafLoopPlainPkg(pkgPath)
	allowStdlibSyncFast := allowLeafLoops || pkgPath == "io"

	live := corov2.LiveBlocks(f)
	n := len(f.Blocks)
	liveBlks, liveInstrs := 0, 0

	isSpecialRuntime := func(cv *ssa.Function) bool {
		if cv == nil || cv.Pkg == nil || cv.Pkg.Pkg == nil {
			return false
		}
		switch cv.Pkg.Pkg.Path() {
		case "runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime",
			"github.com/xgo-dev/llgo/runtime/internal/runtime":
			switch cv.Name() {
			case "Gosched", "coroV2Suspend", "Goexit":
				return true
			}
		case "time", "github.com/xgo-dev/llgo/runtime/internal/lib/time":
			if cv.Name() == "Sleep" {
				return true
			}
		case "internal/poll":
			if cv.Name() == "runtime_corov2_pollSuspend" || cv.Name() == "runtime_corov2_pollWaitStart" {
				return true
			}
		}
		return false
	}

	argUsesLocalAlloca := func(val ssa.Value) bool {
		seen := map[ssa.Value]bool{}
		work := []ssa.Value{val}
		for len(work) > 0 {
			cur := work[len(work)-1]
			work = work[:len(work)-1]
			if cur == nil || seen[cur] {
				continue
			}
			seen[cur] = true
			switch x := cur.(type) {
			case *ssa.Alloc:
				if !x.Heap {
					return true
				}
			case *ssa.FieldAddr:
				work = append(work, x.X)
			case *ssa.IndexAddr:
				work = append(work, x.X)
			case *ssa.Slice:
				work = append(work, x.X)
			case *ssa.Convert:
				work = append(work, x.X)
			case *ssa.ChangeType:
				work = append(work, x.X)
			case *ssa.Phi:
				work = append(work, x.Edges...)
			}
		}
		return false
	}

	// coroV2ReadOnlyParamAlloca checks whether a non-heap local *ssa.Alloc in
	// Blocks[0] is strictly a read-only copy of a single *ssa.Parameter (e.g.
	// Go SSA's value-receiver spill `t0 = local T (w); *t0 = w` in
	// persistConnWriter.Write and checkConnErrorWriter.Write).
	roParamAllocaOf := func(alloc *ssa.Alloc, cBlk *ssa.BasicBlock, cIdx int) *ssa.Parameter {
		if alloc == nil || alloc.Heap || alloc.Block() != f.Blocks[0] {
			return nil
		}
		refs, ok := nonDebugReferrers(alloc)
		if !ok || len(refs) == 0 {
			return nil
		}
		var initParam *ssa.Parameter
		var checkReadOnly func(v ssa.Value) bool
		checkReadOnly = func(v ssa.Value) bool {
			rfs, ok := nonDebugReferrers(v)
			if !ok {
				return false
			}
			for _, r := range rfs {
				switch u := r.(type) {
				case *ssa.UnOp:
					if u.Op != token.MUL || u.X != v {
						return false
					}
				case *ssa.FieldAddr:
					if u.X != v || !checkReadOnly(u) {
						return false
					}
				case *ssa.IndexAddr:
					if u.X != v || !checkReadOnly(u) {
						return false
					}
				default:
					return false
				}
			}
			return true
		}
		for _, r := range refs {
			switch u := r.(type) {
			case *ssa.Store:
				if u.Addr != alloc || u.Val == alloc || initParam != nil {
					return nil
				}
				param, ok := u.Val.(*ssa.Parameter)
				if !ok || u.Block() != f.Blocks[0] {
					return nil
				}
				if cBlk == f.Blocks[0] {
					stIdx := -1
					for i, ins := range f.Blocks[0].Instrs {
						if ins == u {
							stIdx = i
							break
						}
					}
					if stIdx < 0 || stIdx >= cIdx {
						return nil
					}
				}
				initParam = param
			case *ssa.UnOp:
				if u.Op != token.MUL || u.X != alloc {
					return nil
				}
			case *ssa.FieldAddr:
				if u.X != alloc || !checkReadOnly(u) {
					return nil
				}
			case *ssa.IndexAddr:
				if u.X != alloc || !checkReadOnly(u) {
					return nil
				}
			default:
				return nil
			}
		}
		return initParam
	}

	type suspSite struct {
		call *ssa.Call
		blk  *ssa.BasicBlock
		idx  int
		sig  *types.Signature
	}
	var suspSites []suspSite
	blkHasSusp := make([]bool, n)
	blkHasPanic := make([]bool, n)

	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		liveBlks++
		if !allowLeafLoops {
			for _, s := range blk.Succs {
				if live[s.Index] && corov2.LiveEdge(blk, s) && s.Dominates(blk) {
					return nil
				}
			}
		}
		for idx, ins := range blk.Instrs {
			if _, isDbg := ins.(*ssa.DebugRef); !isDbg {
				liveInstrs++
			}
			switch iv := ins.(type) {
			case *ssa.Defer, *ssa.RunDefers, *ssa.Send, *ssa.Select, *ssa.Range, *ssa.Next:
				return nil
			case *ssa.Panic:
				blkHasPanic[blk.Index] = true
			case *ssa.UnOp:
				if iv.Op == token.ARROW {
					return nil
				}
			case *ssa.Call:
				var (
					isSusp bool
					csig   *types.Signature
				)
				if mthd := iv.Call.Method; mthd != nil {
					if !allowStdlibSyncFast || p.reflectTypeMethodCheck(&iv.Call, mthd).Kind != 0 {
						// User interface dispatch cannot be proven non-cyclic (an
						// implementation may re-enter f), so retain coroutine lowering.
						return nil
					}
					isSusp = true
					csig = p.patchType(mthd.Type()).(*types.Signature)
				} else {
					kind := p.funcKind(iv.Call.Value)
					if kind == fnIgnore {
						continue
					}
					switch cv := iv.Call.Value.(type) {
					case *ssa.Builtin:
						if cv.Name() == "recover" || cv.Name() == "ssa:deferstack" {
							return nil
						}
					case *ssa.Function:
						if isSpecialRuntime(cv) {
							return nil
						}
						_, _, ftype := p.funcName(cv)
						switch ftype {
						case llgoAlloca, llgoAllocaCStr, llgoAllocaCStrs, llgoSigsetjmp:
							return nil
						case goFunc:
							if p.coroV2FuncIsAsync(cv) && !p.coroV2CanSpecializePlainCall(cv, &iv.Call) {
								if cv.Pkg != nil && cv.Pkg.Pkg != nil && cv.Pkg.Pkg.Path() == "reflect" {
									return nil
								}
								isSusp = true
								csig = p.patchType(cv.Signature).(*types.Signature)
							}
						}
					default:
						if _, ok := iv.Call.Value.Type().Underlying().(*types.Signature); ok {
							if !p.type_(iv.Call.Value.Type(), llssa.InGo).IsFuncPtr() {
								// Indirect closure / function-value calls cannot be
								// proven non-cyclic, so retain coroutine lowering.
								return nil
							}
						}
					}
				}
				if isSusp {
					suspSites = append(suspSites, suspSite{call: iv, blk: blk, idx: idx, sig: csig})
					blkHasSusp[blk.Index] = true
				}
			}
		}
	}
	if len(suspSites) == 0 || liveBlks > 56 || liveInstrs > 320 {
		return nil
	}

	// Helper matching a direct tail-call exit block (no outgoing edges,
	// matching results, no escaping local stack alloca) so cold pre-call
	// error returns (e.g. return newInvalidFormatError(...)) stay frameless.
	fSigPre := p.patchType(f.Signature).(*types.Signature)
	fResPre := fSigPre.Results()
	matchDirectTailExit := func(ss suspSite) bool {
		blk := ss.blk
		if blk == f.Blocks[0] || len(blk.Succs) != 0 || blkHasPanic[blk.Index] {
			return false
		}
		iv := ss.call
		if iv.Call.IsInvoke() && argUsesLocalAlloca(iv.Call.Value) {
			return false
		}
		for _, arg := range iv.Call.Args {
			if argUsesLocalAlloca(arg) {
				return false
			}
		}
		var ret *ssa.Return
		extracts := map[*ssa.Extract]bool{}
		for _, tail := range blk.Instrs[ss.idx+1:] {
			switch t := tail.(type) {
			case *ssa.DebugRef:
			case *ssa.Extract:
				if t.Tuple != iv {
					return false
				}
				extracts[t] = true
			case *ssa.Return:
				if ret != nil {
					return false
				}
				ret = t
			default:
				return false
			}
		}
		if ret == nil || len(ret.Results) != fResPre.Len() {
			return false
		}
		cRes := ss.sig.Results()
		if fResPre.Len() == 0 {
			refs, ok := nonDebugReferrers(iv)
			if !ok {
				return false
			}
			for _, r := range refs {
				ex, isEx := r.(*ssa.Extract)
				if !isEx || !extracts[ex] {
					return false
				}
				exRefs, exOK := nonDebugReferrers(ex)
				if !exOK || len(exRefs) != 0 {
					return false
				}
			}
			return true
		}
		if cRes.Len() != fResPre.Len() {
			return false
		}
		for k := 0; k < fResPre.Len(); k++ {
			if !types.Identical(cRes.At(k).Type(), fResPre.At(k).Type()) {
				return false
			}
		}
		if len(ret.Results) == 1 {
			if ret.Results[0] != iv {
				return false
			}
			refs, ok := nonDebugReferrers(iv)
			return ok && len(refs) == 1 && refs[0] == ret
		}
		for k, rv := range ret.Results {
			ex, ok := rv.(*ssa.Extract)
			if !ok || !extracts[ex] || ex.Index != k {
				return false
			}
			exRefs, exOK := nonDebugReferrers(ex)
			if !exOK || len(exRefs) != 1 || exRefs[0] != ret {
				return false
			}
		}
		refs, ok := nonDebugReferrers(iv)
		return ok && len(refs) == len(extracts)
	}

	// Find the unique earliest suspending call C: reachable from Blocks[0]
	// without crossing any other suspending block or panic block. Cold pre-call
	// direct tail-call exit blocks are lowered directly as tail calls on fn.
	var (
		callInstr  *ssa.Call
		callBlk    *ssa.BasicBlock
		callIdx    int
		calleeSig  *types.Signature
		tailCalls  map[*ssa.Call]bool
		tailBlocks map[*ssa.BasicBlock]bool
	)
	if len(suspSites) == 1 {
		callInstr = suspSites[0].call
		callBlk = suspSites[0].blk
		callIdx = suspSites[0].idx
		calleeSig = suspSites[0].sig
		if blkHasPanic[callBlk.Index] {
			return nil
		}
	} else {
		blkSuspCount := make([]int, n)
		blkFirstSite := make([]suspSite, n)
		for _, ss := range suspSites {
			blkSuspCount[ss.blk.Index]++
			if blkSuspCount[ss.blk.Index] == 1 {
				blkFirstSite[ss.blk.Index] = ss
			}
		}
		// BFS from Blocks[0] stopping at any block with suspending calls or panics.
		seen := make([]bool, n)
		q := []*ssa.BasicBlock{f.Blocks[0]}
		seen[0] = true
		var firstSuspBlk *ssa.BasicBlock
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			if blkHasPanic[cur.Index] {
				return nil
			}
			if blkHasSusp[cur.Index] {
				if blkSuspCount[cur.Index] == 1 && matchDirectTailExit(blkFirstSite[cur.Index]) {
					if tailCalls == nil {
						tailCalls = make(map[*ssa.Call]bool, 4)
						tailBlocks = make(map[*ssa.BasicBlock]bool, 4)
					}
					tailCalls[blkFirstSite[cur.Index].call] = true
					tailBlocks[cur] = true
					continue
				}
				if firstSuspBlk == nil {
					firstSuspBlk = cur
				} else if firstSuspBlk != cur {
					return nil
				}
				continue
			}
			for _, s := range cur.Succs {
				if live[s.Index] && corov2.LiveEdge(cur, s) && !seen[s.Index] {
					seen[s.Index] = true
					q = append(q, s)
				}
			}
		}
		if firstSuspBlk == nil {
			return nil
		}
		if blkSuspCount[firstSuspBlk.Index] != 1 {
			return nil // two suspending calls in callBlk itself
		}
		ss := blkFirstSite[firstSuspBlk.Index]
		callInstr = ss.call
		callBlk = ss.blk
		callIdx = ss.idx
		calleeSig = ss.sig
	}
	if callInstr == nil || isBlockInLoop(callBlk) {
		return nil
	}
	// Verify the sole non-tail suspending call executed on fn's native stack is
	// provably acyclic (pre-call tail exits use zero stack and cold post-call
	// blocks run inside suspFn's coroutine frame).
	if callInstr.Call.Method == nil {
		if cv, ok := callInstr.Call.Value.(*ssa.Function); ok {
			acyclic := p.coroV2Analyzer.IsProvenAcyclicCall(f, cv)
			if !acyclic && allowStdlibSyncFast {
				acyclic = p.coroV2Analyzer.IsProvenStaticAcyclicCall(f, cv)
			}
			if !acyclic && p.coroV2IsSyncOnceDo(cv, &callInstr.Call) {
				var cbFn *ssa.Function
				switch cb := callInstr.Call.Args[1].(type) {
				case *ssa.Function:
					cbFn = cb
				case *ssa.MakeClosure:
					cbFn, _ = cb.Fn.(*ssa.Function)
				}
				if cbFn != nil && p.coroV2Analyzer.IsProvenAcyclicCall(f, cbFn) {
					acyclic = true
				}
			}
			if !acyclic {
				return nil
			}
		}
	}
	if !allowLeafLoops {
		color := make([]uint8, n)
		var hasCycle func(*ssa.BasicBlock) bool
		hasCycle = func(b *ssa.BasicBlock) bool {
			color[b.Index] = 1
			for _, s := range b.Succs {
				if !live[s.Index] || !corov2.LiveEdge(b, s) {
					continue
				}
				if color[s.Index] == 1 {
					return true
				}
				if color[s.Index] == 0 && hasCycle(s) {
					return true
				}
			}
			color[b.Index] = 2
			return false
		}
		if hasCycle(f.Blocks[0]) {
			return nil
		}
	}

	// Verify no local stack alloca escapes into callInstr.
	if callInstr.Call.IsInvoke() && argUsesLocalAlloca(callInstr.Call.Value) {
		return nil
	}
	for _, arg := range callInstr.Call.Args {
		if argUsesLocalAlloca(arg) {
			return nil
		}
	}

	// Compute postBlks: blocks strictly reachable from callBlk's live successors.
	postBlks := make([]bool, n)
	var work []*ssa.BasicBlock
	for _, s := range callBlk.Succs {
		if live[s.Index] && corov2.LiveEdge(callBlk, s) && !postBlks[s.Index] {
			postBlks[s.Index] = true
			work = append(work, s)
		}
	}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		if cur == callBlk {
			return nil
		}
		for _, s := range cur.Succs {
			if !live[s.Index] || !corov2.LiveEdge(cur, s) {
				continue
			}
			if s == callBlk {
				return nil
			}
			if !postBlks[s.Index] {
				postBlks[s.Index] = true
				work = append(work, s)
			}
		}
	}

	// Verify all secondary suspending/panic blocks lie strictly inside postBlks
	// (or are pre-call direct tail-call exit blocks), callBlk strictly dominates
	// postBlks, and post-call size fits budget.
	hasColdPost := false
	coldBlk := make([]bool, n)
	for _, blk := range f.Blocks {
		if !live[blk.Index] || blk == callBlk || tailBlocks[blk] {
			continue
		}
		if blkHasSusp[blk.Index] || blkHasPanic[blk.Index] {
			if !postBlks[blk.Index] {
				return nil
			}
			coldBlk[blk.Index] = true
			hasColdPost = true
		}
	}
	postCount, postInstrs := 0, 0
	for _, ins := range callBlk.Instrs[callIdx+1:] {
		if _, isDbg := ins.(*ssa.DebugRef); !isDbg {
			postInstrs++
		}
	}
	for _, blk := range f.Blocks {
		if !postBlks[blk.Index] {
			continue
		}
		postCount++
		hasPhi := len(blk.Instrs) > 0
		if hasPhi {
			_, hasPhi = blk.Instrs[0].(*ssa.Phi)
		}
		for _, pred := range blk.Preds {
			if !live[pred.Index] || !corov2.LiveEdge(pred, blk) {
				continue
			}
			if pred != callBlk && !postBlks[pred.Index] {
				if hasPhi || len(blk.Succs) != 0 {
					return nil
				}
			}
		}
		for _, ins := range blk.Instrs {
			if _, isDbg := ins.(*ssa.DebugRef); !isDbg {
				postInstrs++
			}
		}
	}
	if postCount > 45 || postInstrs > 240 {
		return nil
	}

	// Detect an optional small (<= 16 B) pointer-free non-escaping out-param
	// *ssa.Alloc (e.g. `var flags jsonwire.ValueFlags; xd.ReadValue(&flags)` in
	// encoding/json/v2 arshalers) so we can place it inside the same g.SlabCur
	// bump right after calleeRes instead of heap-allocating it.
	var (
		slabOutAlloc  *ssa.Alloc
		slabOutArgIdx = -1
		slabOutElemTy llssa.Type
	)
	if callInstr.Call.Method == nil && callInstr.Call.StaticCallee() != nil {
		for ai, arg := range callInstr.Call.Args {
			al, ok := arg.(*ssa.Alloc)
			if !ok || !al.Heap || al.Block() == nil || isBlockInLoop(al.Block()) {
				continue
			}
			if !al.Block().Dominates(callBlk) {
				continue
			}
			ptrT, ok := al.Type().(*types.Pointer)
			if !ok {
				continue
			}
			elemGoTy := p.patchType(ptrT.Elem())
			if !isStrictlyPointerFreeGlobalType(elemGoTy) {
				continue
			}
			elemLLTy := p.type_(elemGoTy, llssa.InGo)
			if sz := p.prog.SizeOf(elemLLTy); sz == 0 || sz > 16 {
				continue
			}
			alRefs, ok := nonDebugReferrers(al)
			if !ok {
				continue
			}
			callRefCnt := 0
			validOut := true
			for _, r := range alRefs {
				if r == callInstr {
					callRefCnt++
					continue
				}
				rb := r.Block()
				if rb == nil {
					validOut = false
					break
				}
				inPost := postBlks[rb.Index]
				if rb == callBlk {
					rIdx := -1
					for k, ins := range callBlk.Instrs {
						if ins == r {
							rIdx = k
							break
						}
					}
					inPost = rIdx > callIdx
				}
				if !inPost {
					validOut = false
					break
				}
				switch u := r.(type) {
				case *ssa.UnOp:
					if u.Op != token.MUL || u.X != al {
						validOut = false
					}
				case *ssa.Store:
					if u.Addr != al || u.Val == al {
						validOut = false
					}
				default:
					validOut = false
				}
				if !validOut {
					break
				}
			}
			if validOut && callRefCnt == 1 && p.coroV2ValueDoesNotEscapeEx(al, 0, true, false, nil) {
				slabOutAlloc = al
				slabOutArgIdx = ai
				slabOutElemTy = elemLLTy
				break
			}
		}
	}

	// Determine callee result storage mode.
	fSig := p.patchType(f.Signature).(*types.Signature)
	fRes := fSig.Results()
	cRes := calleeSig.Results()
	cRetTy := p.prog.RetType(calleeSig)
	var cRetSz uint64
	if cRetTy != p.prog.Void() {
		cRetSz = p.prog.SizeOf(cRetTy)
	}
	refs, ok := nonDebugReferrers(callInstr)
	if !ok {
		return nil
	}

	var resMode llssa.CoroV2SyncResMode
	switch {
	case slabOutAlloc != nil:
		if cRetSz > 64 {
			return nil
		}
		resMode = llssa.CoroV2SyncResSlabTemp
	case cRes.Len() == 0 || len(refs) == 0 || cRetSz == 0:
		resMode = llssa.CoroV2SyncResVoid
	case fRes != nil && cRes.Len() == fRes.Len():
		same := true
		for k := 0; k < fRes.Len(); k++ {
			if !types.Identical(cRes.At(k).Type(), fRes.At(k).Type()) {
				same = false
				break
			}
		}
		if same {
			resMode = llssa.CoroV2SyncResReuseCaller
		} else if cRetSz <= 64 {
			resMode = llssa.CoroV2SyncResSlabTemp
		} else {
			return nil
		}
	case cRetSz <= 64:
		resMode = llssa.CoroV2SyncResSlabTemp
	default:
		return nil
	}

	// If postBlks contains cold secondary suspending/panic blocks (e.g.
	// checkConnErrorWriter.Write calling w.c.cancelCtx() on err != nil, or
	// bufio.(*Reader).ReadLine's cold rewind panic), compute the strictly
	// read-only/commit fast post-call DAG for fn; any edge leaving fastPostBlks
	// tail-calls suspFn(..., skipSusp=true) cleanly.
	var fastPostBlks []bool
	fnLive := live
	if hasColdPost {
		if callInstr.Call.Method == nil && callInstr.Call.StaticCallee() == nil {
			return nil // avoid explicit-env 2-branch closure fallback
		}
		// Tail of callBlk after callInstr must be strictly read-only.
		for _, ins := range callBlk.Instrs[callIdx+1:] {
			if !p.coroV2InstrIsReadOnly(ins, 0) {
				return nil
			}
		}
		postRO := make([]bool, n)
		postCommit := make([]bool, n)
		for _, blk := range f.Blocks {
			if !postBlks[blk.Index] || coldBlk[blk.Index] {
				continue
			}
			isRO := true
			for _, ins := range blk.Instrs {
				if !p.coroV2InstrIsReadOnly(ins, 0) {
					isRO = false
					break
				}
			}
			postRO[blk.Index] = isRO
		}
		changed := true
		for changed {
			changed = false
			for _, blk := range f.Blocks {
				if !postBlks[blk.Index] || coldBlk[blk.Index] || postCommit[blk.Index] {
					continue
				}
				if len(blk.Succs) == 0 {
					if len(blk.Instrs) > 0 {
						if _, isRet := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return); isRet {
							postCommit[blk.Index] = true
							changed = true
						}
					}
					continue
				}
				allC, hasS := true, false
				for _, s := range blk.Succs {
					if !live[s.Index] || !corov2.LiveEdge(blk, s) {
						continue
					}
					hasS = true
					if s.Dominates(blk) || !postCommit[s.Index] {
						allC = false
						break
					}
				}
				if allC && hasS {
					postCommit[blk.Index] = true
					changed = true
				}
			}
		}
		reachFP := make([]bool, n)
		var fpq []*ssa.BasicBlock
		for _, s := range callBlk.Succs {
			if live[s.Index] && corov2.LiveEdge(callBlk, s) && (postRO[s.Index] || postCommit[s.Index]) && !reachFP[s.Index] {
				reachFP[s.Index] = true
				fpq = append(fpq, s)
			}
		}
		for len(fpq) > 0 {
			cur := fpq[0]
			fpq = fpq[1:]
			for _, s := range cur.Succs {
				if !live[s.Index] || !corov2.LiveEdge(cur, s) || s.Dominates(cur) || reachFP[s.Index] {
					continue
				}
				if postRO[s.Index] || postCommit[s.Index] {
					reachFP[s.Index] = true
					fpq = append(fpq, s)
				}
			}
		}
		errType := types.Universe.Lookup("error").Type()
		isErrOnlyPostRet := func(blk *ssa.BasicBlock, ret *ssa.Return) bool {
			if len(ret.Results) == 0 || fRes == nil || fRes.Len() == 0 {
				return false
			}
			last := len(ret.Results) - 1
			if !types.Identical(fRes.At(last).Type(), errType) {
				return false
			}
			ev := ret.Results[last]
			if c, ok := ev.(*ssa.Const); ok && c.IsNil() {
				return false
			}
			// If every live fast predecessor enters blk strictly when ev != nil,
			// this return only fires on the error path (never on success).
			checked := false
			for _, pred := range blk.Preds {
				if !live[pred.Index] || !corov2.LiveEdge(pred, blk) {
					continue
				}
				if pred != callBlk && !reachFP[pred.Index] {
					continue
				}
				if len(pred.Instrs) == 0 {
					return false
				}
				br, ok := pred.Instrs[len(pred.Instrs)-1].(*ssa.If)
				if !ok {
					return false
				}
				bin, ok := br.Cond.(*ssa.BinOp)
				if !ok || (bin.Op != token.NEQ && bin.Op != token.EQL) {
					return false
				}
				var tested ssa.Value
				if c, ok := bin.Y.(*ssa.Const); ok && c.IsNil() {
					tested = bin.X
				} else if c, ok := bin.X.(*ssa.Const); ok && c.IsNil() {
					tested = bin.Y
				} else {
					return false
				}
				if tested != ev {
					return false
				}
				isNonNilEdge := (bin.Op == token.NEQ && len(pred.Succs) > 0 && pred.Succs[0] == blk) ||
					(bin.Op == token.EQL && len(pred.Succs) > 1 && pred.Succs[1] == blk)
				if !isNonNilEdge {
					return false
				}
				checked = true
			}
			return checked
		}
		usefulFP := make([]bool, n)
		hasFastRet := false
		hasNonErrFastRet := false
		for _, blk := range f.Blocks {
			if reachFP[blk.Index] && postCommit[blk.Index] && len(blk.Instrs) > 0 {
				if ret, isRet := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return); isRet {
					usefulFP[blk.Index] = true
					hasFastRet = true
					if !isErrOnlyPostRet(blk, ret) {
						hasNonErrFastRet = true
					}
				}
			}
		}
		if !hasFastRet || !hasNonErrFastRet {
			return nil
		}
		changed = true
		for changed {
			changed = false
			for _, blk := range f.Blocks {
				if !reachFP[blk.Index] || usefulFP[blk.Index] {
					continue
				}
				for _, s := range blk.Succs {
					if live[s.Index] && corov2.LiveEdge(blk, s) && !s.Dominates(blk) && usefulFP[s.Index] {
						usefulFP[blk.Index] = true
						changed = true
						break
					}
				}
			}
		}
		// Close usefulFP forward over commit blocks so no commit block falls back.
		changed = true
		for changed {
			changed = false
			for _, blk := range f.Blocks {
				if !usefulFP[blk.Index] || !postCommit[blk.Index] {
					continue
				}
				for _, s := range blk.Succs {
					if live[s.Index] && corov2.LiveEdge(blk, s) && !s.Dominates(blk) && !usefulFP[s.Index] {
						if !postCommit[s.Index] {
							return nil
						}
						usefulFP[s.Index] = true
						changed = true
					}
				}
			}
		}
		// Ensure callBlk has at least one successor in usefulFP and every exit
		// from usefulFP leaves a read-only block, and Phis have live preds.
		callHasFast := false
		hasFb := false
		for _, s := range callBlk.Succs {
			if !live[s.Index] || !corov2.LiveEdge(callBlk, s) {
				continue
			}
			if usefulFP[s.Index] {
				callHasFast = true
			} else {
				hasFb = true
			}
		}
		if !callHasFast {
			return nil
		}
		for _, blk := range f.Blocks {
			if !usefulFP[blk.Index] {
				continue
			}
			for _, s := range blk.Succs {
				if !live[s.Index] || !corov2.LiveEdge(blk, s) {
					continue
				}
				if !usefulFP[s.Index] {
					if postCommit[blk.Index] || !postRO[blk.Index] {
						return nil
					}
					hasFb = true
				}
			}
			for _, ins := range blk.Instrs {
				if _, ok := ins.(*ssa.Phi); !ok {
					break
				}
				valid := 0
				for _, pred := range blk.Preds {
					if (pred == callBlk || usefulFP[pred.Index]) && corov2.LiveEdge(pred, blk) {
						valid++
					}
				}
				if valid == 0 {
					return nil
				}
			}
		}
		if !hasFb {
			return nil
		}
		fastPostBlks = usefulFP
		fnLive = make([]bool, n)
		for i := range live {
			if postBlks[i] {
				fnLive[i] = fastPostBlks[i]
			} else {
				fnLive[i] = live[i]
			}
		}
	}

	// Collect all SSA values defined before callInstr that are live in the
	// post-call continuation (callBlk after callIdx and postBlks).
	preCallIdx := make(map[ssa.Value]int, callIdx)
	for i := 0; i < callIdx; i++ {
		if val, ok := callBlk.Instrs[i].(ssa.Value); ok {
			preCallIdx[val] = i
		}
	}
	seenLive := map[ssa.Value]bool{}
	seenROAlloc := map[*ssa.Alloc]bool{}
	var liveAcross []ssa.Value
	var roParamAllocs []coroV2ROParamAlloc
	var opsBuf [8]*ssa.Value
	var collectVal func(val ssa.Value) bool
	collectVal = func(val ssa.Value) bool {
		if val == nil || val == callInstr || (slabOutAlloc != nil && val == slabOutAlloc) || seenLive[val] {
			return true
		}
		switch v := val.(type) {
		case *ssa.Const, *ssa.Global, *ssa.Function, *ssa.Builtin:
			return true
		case *ssa.FreeVar:
			seenLive[val] = true
			liveAcross = append(liveAcross, val)
			return true
		case *ssa.Parameter:
			seenLive[val] = true
			liveAcross = append(liveAcross, val)
			return true
		case ssa.Instruction:
			vb := v.Block()
			if vb == nil {
				return false
			}
			if vb == callBlk {
				if _, isPre := preCallIdx[val]; !isPre {
					return true
				}
			} else if postBlks[vb.Index] {
				return true
			}
			if alloc, isAlloc := v.(*ssa.Alloc); isAlloc && !alloc.Heap {
				if param := roParamAllocaOf(alloc, callBlk, callIdx); param != nil {
					if !seenROAlloc[alloc] {
						seenROAlloc[alloc] = true
						roParamAllocs = append(roParamAllocs, coroV2ROParamAlloc{alloc: alloc, param: param})
					}
					if !seenLive[param] {
						seenLive[param] = true
						liveAcross = append(liveAcross, param)
					}
					return true
				}
				return false
			}
			// emitNilDerefBaseCheck may walk FieldAddr/MUL chains during method/deref
			// compilation in suspFn, so ensure any pre-call base pointer is also live.
			switch u := v.(type) {
			case *ssa.FieldAddr:
				if !isKnownNonNilAddr(u.X) && !isWrapNilCheckCall(u.X) {
					if !collectVal(u.X) {
						return false
					}
				}
			case *ssa.UnOp:
				if u.Op == token.MUL && !isKnownNonNilAddr(u.X) && !isWrapNilCheckCall(u.X) {
					if !collectVal(u.X) {
						return false
					}
				}
			}
			seenLive[val] = true
			liveAcross = append(liveAcross, val)
			return true
		default:
			return false
		}
	}
	collectFromInstr := func(ins ssa.Instruction) bool {
		if _, isDbg := ins.(*ssa.DebugRef); isDbg {
			return true
		}
		for _, opPtr := range ins.Operands(opsBuf[:0]) {
			if opPtr == nil || *opPtr == nil {
				continue
			}
			if !collectVal(*opPtr) {
				return false
			}
		}
		return true
	}
	for _, ins := range callBlk.Instrs[callIdx+1:] {
		if !collectFromInstr(ins) {
			return nil
		}
	}
	for _, blk := range f.Blocks {
		if !postBlks[blk.Index] {
			continue
		}
		for _, ins := range blk.Instrs {
			if !collectFromInstr(ins) {
				return nil
			}
		}
	}
	if len(liveAcross) > 12 {
		return nil
	}
	for _, val := range liveAcross {
		if argUsesLocalAlloca(val) {
			return nil
		}
		if _, isTuple := val.Type().(*types.Tuple); isTuple {
			return nil
		}
		if p.prog.SizeOf(p.type_(val.Type(), llssa.InGo)) == 0 {
			return nil
		}
	}

	ptrTy := types.Typ[types.UnsafePointer]
	suspParams := make([]*types.Var, 0, 3+len(liveAcross))
	suspParams = append(suspParams, types.NewParam(token.NoPos, nil, "$savedCur", ptrTy))
	if resMode != llssa.CoroV2SyncResVoid {
		suspParams = append(suspParams, types.NewParam(token.NoPos, nil, "$slot", ptrTy))
	}
	if hasColdPost {
		suspParams = append(suspParams, types.NewParam(token.NoPos, nil, "$skipSusp", types.Typ[types.Bool]))
	}
	for i, v := range liveAcross {
		suspParams = append(suspParams, types.NewParam(token.NoPos, nil, fmt.Sprintf("$live%d", i), p.patchType(v.Type())))
	}
	suspSig := types.NewSignatureType(nil, nil, nil, types.NewTuple(suspParams...), fRes, false)

	return &coroV2SyncFastCallPlan{
		live:          live,
		fnLive:        fnLive,
		callInstr:     callInstr,
		callBlk:       callBlk,
		callIdx:       callIdx,
		resMode:       resMode,
		calleeSig:     calleeSig,
		postBlks:      postBlks,
		fastPostBlks:  fastPostBlks,
		hasColdPost:   hasColdPost,
		tailCalls:     tailCalls,
		tailBlocks:    tailBlocks,
		liveAcross:    liveAcross,
		roParamAllocs: roParamAllocs,
		slabOutAlloc:  slabOutAlloc,
		slabOutArgIdx: slabOutArgIdx,
		slabOutElemTy: slabOutElemTy,
		suspSig:       suspSig,
	}
}

func (p *context) coroV2GoDisplayName(fn llssa.Function, f *ssa.Function) string {
	goName := fn.Name()
	if pkgTypes, _, _ := p.funcName(f); pkgTypes != nil {
		goName = funcName(pkgTypes, f, false)
	} else if p.goTyps != nil {
		goName = funcName(p.goTyps, f, false)
	}
	return goName
}

// beginCoroV2SyncFast configures fn as a plain non-coroutine $async function
// executing the full function on the native stack when plan.callInstr completes
// synchronously, tail-calling suspFn only when the child actually suspends.
func (p *context) beginCoroV2SyncFast(
	b llssa.Builder, fn, suspFn llssa.Function, f *ssa.Function, sig *types.Signature, plan *coroV2SyncFastCallPlan,
) {
	ctx := p.prog.LLVMContext()
	b.SetBlock(fn.Block(0))
	b.EmitCoroV2TailPersonality(fn)
	lpadBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.sf.lpad")
	fn.SetCoroV2Lpad(lpadBlk)
	if !isCoroV2RecoverTransparent(f) {
		b.EmitCoroV2ClearPendingRecover(fn.CoroV2GParam().LLVMValue())
	}
	goName := p.coroV2GoDisplayName(fn, f)
	pos := p.funcInfoPosition(f)
	desc := p.pkg.EmitCoroV2FrameDesc(goName, pos.Filename)
	var fbRaw llvm.BasicBlock
	var fbBlk llssa.BasicBlock
	if plan.hasColdPost {
		fbRaw = ctx.AddBasicBlock(fn.LLVMValue(), "corov2.sf.cold")
		fbBlk = fn.WrapCoroV2RawBlock(fbRaw)
	}
	var outLocal llssa.Expr
	if plan.slabOutAlloc != nil {
		slot := b.LLVMBuilder().CreateAlloca(plan.slabOutElemTy.LLVMType(), "corov2.sf.outlocal")
		b.LLVMBuilder().CreateStore(llvm.ConstNull(plan.slabOutElemTy.LLVMType()), slot)
		outLocal = llssa.MakeRawExpr(slot, p.prog.Pointer(plan.slabOutElemTy))
	}
	p.coroV2 = &coroV2FuncState{
		fn:              fn,
		goFn:            f,
		origSig:         sig,
		lpadBlk:         lpadBlk,
		tailOnly:        true,
		tailCalls:       plan.tailCalls,
		tailBlocks:      plan.tailBlocks,
		syncFastPlan:    plan,
		syncSuspFn:      suspFn,
		syncDesc:        desc,
		syncFallbackRaw: fbRaw,
		syncFallbackBlk: fbBlk,
		syncOutLocal:    outLocal,
	}
}

// beginCoroV2SyncSusp builds the cold lazy continuation coroutine for plan:
// allocates its coroutine frame, immediately suspends awaiting the already-
// suspended child, and on resume loads the child result (zeroing slab temp if
// used), checks panic, binds liveAcross parameters, and positions b ready to
// compile callBlk.Instrs[callIdx+1:].
func (p *context) beginCoroV2SyncSusp(
	b llssa.Builder, suspFn llssa.Function, f *ssa.Function, sig *types.Signature, plan *coroV2SyncFastCallPlan,
) {
	ctx := p.prog.LLVMContext()
	b.SetBlock(suspFn.Block(0))

	goName := p.coroV2GoDisplayName(suspFn, f)
	pos := p.funcInfoPosition(f)
	if p.prog.FuncInfoMetadataEnabled() {
		if (p.prog.Target().GOOS == "windows" || p.coroV2Enabled()) && isRecoverTransparentWrapper(f) {
			p.pkg.EmitFuncInfoFlags(suspFn.Name()+".resume", funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column, llssa.FuncInfoFlagWrapper)
		} else {
			p.pkg.EmitFuncInfo(suspFn.Name()+".resume", funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
		}
	}
	desc := p.pkg.EmitCoroV2FrameDesc(goName, pos.Filename)
	coro := b.BeginCoroV2Susp(suspFn, suspFn.CoroV2GParam(), suspFn.CoroV2ResParam(), desc, true)
	coro.SetSuspSavedCur(suspFn.Param(0).LLVMValue())

	lpadBlk := ctx.AddBasicBlock(suspFn.LLVMValue(), "corov2.lpad")
	unwindBlk := ctx.AddBasicBlock(suspFn.LLVMValue(), "corov2.unwind")
	suspFn.SetCoroV2Lpad(lpadBlk)

	st := &coroV2FuncState{
		coro:      coro,
		fn:        suspFn,
		goFn:      f,
		origSig:   sig,
		lpadBlk:   lpadBlk,
		unwindBlk: unwindBlk,
	}
	p.coroV2 = st

	if plan.callBlk.Index != 0 {
		b.LLVMBuilder().CreateBr(suspFn.Block(plan.callBlk.Index).FirstLLVMBlock())
		b.SetBlock(suspFn.Block(plan.callBlk.Index))
	}

	callLine := p.coroV2Line(plan.callInstr.Pos())
	paramOff := 1
	if plan.resMode != llssa.CoroV2SyncResVoid {
		paramOff = 2
	}
	if plan.hasColdPost {
		skipVal := suspFn.Param(paramOff).LLVMValue()
		paramOff++
		doSuspBlk := ctx.AddBasicBlock(suspFn.LLVMValue(), "corov2.susp.do")
		afterSuspBlk := ctx.AddBasicBlock(suspFn.LLVMValue(), "corov2.susp.after")
		b.LLVMBuilder().CreateCondBr(skipVal, afterSuspBlk, doSuspBlk)

		b.SetCoroV2RawBlock(doSuspBlk)
		coro.EmitSuspendPoint(callLine)
		b.LLVMBuilder().CreateBr(afterSuspBlk)

		b.SetCoroV2RawBlock(afterSuspBlk)
	} else {
		coro.EmitSuspendPoint(callLine)
	}

	cRetTy := p.prog.RetType(plan.calleeSig)
	hasNonZeroRet := cRetTy != p.prog.Void() && p.prog.SizeOf(cRetTy) > 0
	switch plan.resMode {
	case llssa.CoroV2SyncResSlabTemp:
		slot := suspFn.Param(1).LLVMValue()
		var loaded llvm.Value
		var resSz16 uint64
		if hasNonZeroRet {
			resSz16 = (uint64(p.prog.SizeOf(cRetTy)) + 15) &^ 15
			loaded = b.LLVMBuilder().CreateLoad(cRetTy.LLVMType(), slot, "corov2.susp.val")
		}
		if plan.slabOutAlloc != nil {
			outPtr := slot
			if resSz16 > 0 {
				outPtr = b.LLVMBuilder().CreateInBoundsGEP(
					p.prog.Byte().LLVMType(), slot,
					[]llvm.Value{llvm.ConstInt(p.prog.Int32().LLVMType(), resSz16, false)},
					"corov2.susp.outptr",
				)
			}
			outVal := b.LLVMBuilder().CreateLoad(plan.slabOutElemTy.LLVMType(), outPtr, "corov2.susp.outval")
			localSlot := coro.EntryAlloca(plan.slabOutElemTy.LLVMType(), "corov2.susp.out")
			b.LLVMBuilder().CreateStore(outVal, localSlot)
			p.bvals[plan.slabOutAlloc] = llssa.MakeRawExpr(localSlot, p.prog.Pointer(plan.slabOutElemTy))
			coro.EmitZeroSlabTemp(slot, resSz16+16)
		} else if hasNonZeroRet {
			coro.EmitZeroSlabTemp(slot, uint64(p.prog.SizeOf(cRetTy)))
		}
		coro.EmitCheckPanic(unwindBlk)
		if hasNonZeroRet {
			p.bvals[plan.callInstr] = llssa.MakeRawExpr(loaded, cRetTy)
		} else if cRetTy != p.prog.Void() {
			p.bvals[plan.callInstr] = p.prog.Zero(cRetTy)
		}
	case llssa.CoroV2SyncResReuseCaller:
		slot := suspFn.Param(1).LLVMValue()
		coro.EmitCheckPanic(unwindBlk)
		if hasNonZeroRet {
			loaded := b.LLVMBuilder().CreateLoad(cRetTy.LLVMType(), slot, "corov2.susp.val")
			p.bvals[plan.callInstr] = llssa.MakeRawExpr(loaded, cRetTy)
		} else if cRetTy != p.prog.Void() {
			p.bvals[plan.callInstr] = p.prog.Zero(cRetTy)
		}
	default:
		coro.EmitCheckPanic(unwindBlk)
		if cRetTy != p.prog.Void() {
			p.bvals[plan.callInstr] = p.prog.Zero(cRetTy)
		}
	}

	var paramIdxMap map[*ssa.Parameter]int
	for i, val := range plan.liveAcross {
		if param, ok := val.(*ssa.Parameter); ok {
			if paramIdxMap == nil {
				paramIdxMap = make(map[*ssa.Parameter]int, len(plan.liveAcross))
			}
			paramIdxMap[param] = paramOff + i
		} else {
			p.bvals[val] = suspFn.Param(paramOff + i)
		}
	}
	p.coroV2SpecParamIdx = paramIdxMap
	for _, ra := range plan.roParamAllocs {
		elemTy := p.type_(ra.param.Type(), llssa.InGo)
		localSlot := coro.EntryAlloca(elemTy.LLVMType(), "corov2.susp.roparam")
		b.LLVMBuilder().CreateStore(suspFn.Param(paramIdxMap[ra.param]).LLVMValue(), localSlot)
		p.bvals[ra.alloc] = llssa.MakeRawExpr(localSlot, p.prog.Pointer(elemTy))
	}
}

func (p *context) coroV2IsSyncOnceDo(cv *ssa.Function, call *ssa.CallCommon) bool {
	if cv == nil || cv.Name() != "Do" || cv.Pkg == nil || cv.Pkg.Pkg == nil || len(call.Args) != 2 {
		return false
	}
	if strings.TrimPrefix(cv.Pkg.Pkg.Path(), "github.com/xgo-dev/llgo/runtime/internal/lib/") != "sync" {
		return false
	}
	if cv.Signature == nil || cv.Signature.Recv() == nil || cv.Signature.Results().Len() != 0 {
		return false
	}
	ptr, ok := cv.Signature.Recv().Type().(*types.Pointer)
	if !ok {
		return false
	}
	st, ok := ptr.Elem().Underlying().(*types.Struct)
	if !ok || st.NumFields() == 0 {
		return false
	}
	for i := 0; i < st.NumFields(); i++ {
		fld := st.Field(i)
		ft := p.patchType(fld.Type())
		sz := p.prog.SizeOf(p.type_(ft, llssa.InGo))
		if sz == 0 {
			continue
		}
		return fld.Name() == "done" && sz == 4
	}
	return false
}

// coroV2IsSyncMutexOp reports whether cv is sync.(*Mutex).Lock/Unlock or
// internal/sync.(*Mutex).Lock/Unlock whose receiver struct starts with the
// 4-byte int32 state word at offset 0 (directly or via an embedded Mutex).
func (p *context) coroV2IsSyncMutexOp(cv *ssa.Function, call *ssa.CallCommon) (isLock bool, ok bool) {
	if cv == nil || cv.Pkg == nil || cv.Pkg.Pkg == nil || len(call.Args) != 1 {
		return false, false
	}
	switch cv.Name() {
	case "Lock":
		isLock = true
	case "Unlock":
		isLock = false
	default:
		return false, false
	}
	pkgPath := strings.TrimPrefix(cv.Pkg.Pkg.Path(), "github.com/xgo-dev/llgo/runtime/internal/lib/")
	if pkgPath != "sync" && pkgPath != "internal/sync" {
		return false, false
	}
	if cv.Signature == nil || cv.Signature.Recv() == nil || cv.Signature.Results().Len() != 0 {
		return false, false
	}
	ptr, isPtr := cv.Signature.Recv().Type().(*types.Pointer)
	if !isPtr {
		return false, false
	}
	named, isNamed := types.Unalias(ptr.Elem()).(*types.Named)
	if !isNamed || named.Obj() == nil || named.Obj().Name() != "Mutex" {
		return false, false
	}
	// Peel through embedded struct wrappers (sync.Mutex embeds internal/sync.Mutex)
	// to confirm the first non-zero-sized field at offset 0 is the 4-byte state int32.
	t := p.patchType(ptr.Elem())
	for depth := 0; depth < 3; depth++ {
		st, isSt := t.Underlying().(*types.Struct)
		if !isSt || st.NumFields() == 0 {
			return false, false
		}
		var first *types.Var
		for i := 0; i < st.NumFields(); i++ {
			fld := st.Field(i)
			ft := p.patchType(fld.Type())
			if p.prog.SizeOf(p.type_(ft, llssa.InGo)) == 0 {
				continue
			}
			first = fld
			break
		}
		if first == nil {
			return false, false
		}
		ft := p.patchType(first.Type())
		if first.Name() == "state" && p.prog.SizeOf(p.type_(ft, llssa.InGo)) == 4 {
			if b, isBasic := ft.Underlying().(*types.Basic); isBasic && b.Kind() == types.Int32 {
				return isLock, true
			}
			return false, false
		}
		t = ft
	}
	return false, false
}

// isCoroV2DeferredOnceClosure reports whether mc is a MakeClosure whose only
// non-debug use is as the callback argument (Args[1]) of a guarded
// sync.(*Once).Do call in the same basic block, with immutable SSA bindings
// and no value-receiver nil check. Deferring MakeClosure emission into the
// cold done==0 branch avoids heap-allocating bound-method closures on the
// initialized fast path (e.g. strings.(*Replacer).Replace).
func (p *context) isCoroV2DeferredOnceClosure(mc *ssa.MakeClosure) bool {
	if !p.coroV2Enabled() || p.coroV2 == nil || p.coroV2.tailOnly || p.coroV2.osrFastPlan != nil || p.coroV2.fastWrapBlks != nil {
		return false
	}
	if mc == nil || mc.Block() == nil {
		return false
	}
	if bound, ok := mc.Fn.(*ssa.Function); ok {
		if _, needNil := boundValueReceiverNilDerefArg(bound, mc.Bindings); needNil {
			return false
		}
	}
	refs, ok := nonDebugReferrers(mc)
	if !ok || len(refs) != 1 {
		return false
	}
	call, ok := refs[0].(*ssa.Call)
	if !ok || call.Block() != mc.Block() || call.Call.IsInvoke() || len(call.Call.Args) != 2 || call.Call.Args[1] != mc {
		return false
	}
	cv, ok := call.Call.Value.(*ssa.Function)
	if !ok || !p.coroV2IsSyncOnceDo(cv, &call.Call) {
		return false
	}
	if p.coroV2.syncFastPlan != nil && call != p.coroV2.syncFastPlan.callInstr {
		return false
	}
	if p.coroV2.fastBlks != nil && p.coroV2.fastBlks[mc.Block().Index] {
		return false
	}
	for _, bnd := range mc.Bindings {
		switch bnd.(type) {
		case *ssa.Parameter, *ssa.Global, *ssa.FreeVar:
		case *ssa.Alloc:
		default:
			return false
		}
	}
	return true
}

func (p *context) compileOnceClosureArg(b llssa.Builder, arg ssa.Value) llssa.Expr {
	if mc, ok := arg.(*ssa.MakeClosure); ok && p.isCoroV2DeferredOnceClosure(mc) {
		return p.compileClosureExpr(b, mc)
	}
	return p.compileValue(b, arg)
}

func (p *context) coroV2TrySyncFastCall(b llssa.Builder, call *ssa.CallCommon) (llssa.Expr, bool) {
	st := p.coroV2
	if st == nil || st.syncFastPlan == nil || call != &st.syncFastPlan.callInstr.Call {
		return llssa.Nil, false
	}
	plan := st.syncFastPlan
	line := p.coroV2Line(call.Pos())

	// Compile liveAcross values in the dominating block before branching.
	liveArgs := make([]llssa.Expr, len(plan.liveAcross))
	for i, v := range plan.liveAcross {
		liveArgs[i] = p.compileValue(b, v)
	}

	if mthd := call.Method; mthd != nil {
		o := p.compileValue(b, call.Value)
		im := b.ImethodLocal(o, mthd)
		hasVArg := fnNormal
		if llssa.HasNameValist(call.Signature()) {
			hasVArg = fnHasVArg
		}
		args := p.compileValues(b, call.Args, hasVArg)
		origSig := p.patchType(mthd.Type()).(*types.Signature)
		return b.EmitCoroV2SyncFastCallIfaceMethod(
			st.fn, im, origSig, args, plan.resMode, st.syncSuspFn, plan.suspSig, liveArgs, st.syncDesc, line, st.syncFallbackRaw,
		), true
	}

	kind := p.funcKind(call.Value)
	switch cv := call.Value.(type) {
	case *ssa.Function:
		aFn, _, _ := p.compileFunction(cv)
		origSig := p.patchType(cv.Signature).(*types.Signature)
		if p.coroV2IsSyncOnceDo(cv, call) {
			oncePtr := p.compileValue(b, call.Args[0])
			b.EmitCoroV2OnceDoGuard(oncePtr, func() {
				fnArg := p.compileOnceClosureArg(b, call.Args[1])
				b.EmitCoroV2SyncFastCall(
					st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, []llssa.Expr{oncePtr, fnArg},
					plan.resMode, st.syncSuspFn, plan.suspSig, liveArgs, st.syncDesc, line, st.syncFallbackRaw,
				)
			})
			return llssa.Nil, true
		}
		if isLock, ok := p.coroV2IsSyncMutexOp(cv, call); ok {
			muPtr := p.compileValue(b, call.Args[0])
			emitSlow := func() {
				b.EmitCoroV2SyncFastCall(
					st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, []llssa.Expr{muPtr},
					plan.resMode, st.syncSuspFn, plan.suspSig, liveArgs, st.syncDesc, line, st.syncFallbackRaw,
				)
			}
			if isLock {
				b.EmitCoroV2MutexLockGuard(muPtr, emitSlow)
			} else {
				b.EmitCoroV2MutexUnlockGuard(muPtr, emitSlow)
			}
			return llssa.Nil, true
		}
		args := p.compileValues(b, call.Args, kind)
		if plan.slabOutAlloc != nil {
			return b.EmitCoroV2SyncFastCallEx(
				st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, args, plan.resMode,
				st.syncSuspFn, plan.suspSig, liveArgs, st.syncDesc, line, st.syncFallbackRaw,
				st.syncOutLocal.LLVMValue(), plan.slabOutElemTy, plan.slabOutArgIdx,
			), true
		}
		return b.EmitCoroV2SyncFastCall(
			st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, args, plan.resMode, st.syncSuspFn, plan.suspSig, liveArgs, st.syncDesc, line, st.syncFallbackRaw,
		), true
	default:
		fn := p.compileValue(b, cv)
		args := p.compileDynamicCallValues(b, call, kind)
		origSig := p.patchType(call.Signature()).(*types.Signature)
		return b.EmitCoroV2SyncFastCallClosure(
			st.fn, fn, origSig, args, plan.resMode, st.syncSuspFn, plan.suspSig, liveArgs, st.syncDesc, line, st.syncFallbackRaw,
		), true
	}
}

// coroV2FastWrapperPlan computes a provably-bounded, safely-reversible
// Two-Phase Read-Only Fast-Path DAG for Async function f:
//   - guardBlks: strictly acyclic, strictly read-only blocks (zero non-local
//     writes, zero heap allocations, zero async/defer/panic/loop ops). Any edge
//     leaving the fast DAG safely tail-calls the unmodified coroutine slowFn.
//   - commitBlks: strictly acyclic pure blocks from which every path ends in
//     *ssa.Return inside commitBlks (no fallback possible, so Plain writes are
//     safe and return directly via EmitCoroV2TailReturn with zero frame).
//
// Returns nil when f is already tailOnly, has no non-error fast-return path,
// exceeds the compact size budget, or fails any soundness check.
func (p *context) coroV2FastWrapperPlan(f *ssa.Function) []bool {
	if f == nil || len(f.Blocks) < 2 || f.Recover != nil {
		return nil
	}
	if f.Name() == "init" || strings.HasPrefix(f.Name(), "init$") {
		return nil
	}
	if p.pkg != nil && p.pkg.Path() == "main" && f.Name() == "main" {
		return nil
	}
	if p.functionUsesRecover(f) {
		return nil
	}
	if _, _, _, ok := p.coroV2TailOnlyCalls(f); ok {
		return nil
	}

	n := len(f.Blocks)
	isSpecialRuntime := func(cv *ssa.Function) bool {
		if cv == nil || cv.Pkg == nil || cv.Pkg.Pkg == nil {
			return false
		}
		switch cv.Pkg.Pkg.Path() {
		case "runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime",
			"github.com/xgo-dev/llgo/runtime/internal/runtime":
			switch cv.Name() {
			case "Gosched", "coroV2Suspend", "Goexit":
				return true
			}
		case "time", "github.com/xgo-dev/llgo/runtime/internal/lib/time":
			if cv.Name() == "Sleep" {
				return true
			}
		case "internal/poll":
			if cv.Name() == "runtime_corov2_pollSuspend" || cv.Name() == "runtime_corov2_pollWaitStart" {
				return true
			}
		}
		return false
	}

	blockPure := func(blk *ssa.BasicBlock) bool {
		if blk == f.Recover {
			return false
		}
		for _, ins := range blk.Instrs {
			switch iv := ins.(type) {
			case *ssa.Defer, *ssa.RunDefers, *ssa.Send, *ssa.Select, *ssa.Panic, *ssa.Range, *ssa.Next:
				return false
			case *ssa.UnOp:
				if iv.Op == token.ARROW {
					return false
				}
			case *ssa.Call:
				if iv.Call.Method != nil {
					return false
				}
				if p.funcKind(iv.Call.Value) == fnIgnore {
					continue
				}
				switch cv := iv.Call.Value.(type) {
				case *ssa.Builtin:
					if cv.Name() == "recover" || cv.Name() == "ssa:deferstack" {
						return false
					}
				case *ssa.Function:
					if isSpecialRuntime(cv) {
						return false
					}
					_, _, ftype := p.funcName(cv)
					switch ftype {
					case llgoAlloca, llgoAllocaCStr, llgoAllocaCStrs, llgoSigsetjmp:
						return false
					case goFunc:
						if p.coroV2FuncIsAsync(cv) && !p.coroV2CanSpecializePlainCall(cv, &iv.Call) {
							return false
						}
					}
				default:
					if _, ok := iv.Call.Value.Type().Underlying().(*types.Signature); ok {
						if !p.type_(iv.Call.Value.Type(), llssa.InGo).IsFuncPtr() {
							return false
						}
					}
				}
			}
		}
		return true
	}

	pure := make([]bool, n)
	ro := make([]bool, n)
	for _, blk := range f.Blocks {
		if !blockPure(blk) {
			continue
		}
		pure[blk.Index] = true
		isRO := true
		for _, ins := range blk.Instrs {
			if !p.coroV2InstrIsReadOnly(ins, 0) {
				isRO = false
				break
			}
		}
		ro[blk.Index] = isRO
	}
	if !ro[0] {
		return nil
	}

	// 1. Forward BFS from b0 along live non-back-edges through (ro || pure) to
	// identify candidate blocks, then restrict to blocks that can enter via ro.
	errType := types.Universe.Lookup("error").Type()
	isSuccessRet := func(ret *ssa.Return, allowed []bool) bool {
		res := f.Signature.Results()
		if res == nil || res.Len() == 0 {
			return true
		}
		lastT := res.At(res.Len() - 1).Type()
		if !types.Identical(lastT, errType) {
			return true
		}
		v := ret.Results[len(ret.Results)-1]
		if c, ok := v.(*ssa.Const); ok {
			return c.IsNil()
		}
		if phi, ok := v.(*ssa.Phi); ok {
			pb := phi.Block()
			for i, pred := range pb.Preds {
				if allowed != nil && (!allowed[pred.Index] || pb.Dominates(pred) || !corov2.LiveEdge(pred, pb)) {
					continue
				}
				if c, ok := phi.Edges[i].(*ssa.Const); ok && c.IsNil() {
					return true
				}
			}
		}
		return false
	}

	// 2. Compute commitBlks: acyclic pure blocks from which EVERY live outgoing
	// edge stays inside commitBlks and terminates in *ssa.Return.
	commit := make([]bool, n)
	changed := true
	for changed {
		changed = false
		for _, blk := range f.Blocks {
			if !pure[blk.Index] || commit[blk.Index] {
				continue
			}
			if len(blk.Succs) == 0 {
				if len(blk.Instrs) > 0 {
					if _, isRet := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return); isRet {
						commit[blk.Index] = true
						changed = true
					}
				}
				continue
			}
			allC := true
			hasLiveSucc := false
			for _, s := range blk.Succs {
				if !corov2.LiveEdge(blk, s) {
					continue
				}
				hasLiveSucc = true
				if s.Dominates(blk) || !commit[s.Index] {
					allC = false
					break
				}
			}
			if allC && hasLiveSucc {
				commit[blk.Index] = true
				changed = true
			}
		}
	}
	if commit[0] {
		return nil
	}

	// 3. Forward BFS from b0 along live non-back-edges through (ro || commit).
	reachFast := make([]bool, n)
	reachFast[0] = true
	q := []*ssa.BasicBlock{f.Blocks[0]}
	for len(q) > 0 {
		cur := q[0]
		q = q[1:]
		for _, s := range cur.Succs {
			if !corov2.LiveEdge(cur, s) || s.Dominates(cur) || reachFast[s.Index] {
				continue
			}
			if ro[s.Index] || commit[s.Index] {
				reachFast[s.Index] = true
				q = append(q, s)
			}
		}
	}

	// 4. Backward reachability to at least one success-Return commit block.
	useful := make([]bool, n)
	for _, blk := range f.Blocks {
		if !reachFast[blk.Index] || !commit[blk.Index] || len(blk.Instrs) == 0 {
			continue
		}
		if ret, ok := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return); ok && isSuccessRet(ret, reachFast) {
			useful[blk.Index] = true
		}
	}
	changed = true
	for changed {
		changed = false
		for _, blk := range f.Blocks {
			if !reachFast[blk.Index] || useful[blk.Index] {
				continue
			}
			for _, s := range blk.Succs {
				if corov2.LiveEdge(blk, s) && !s.Dominates(blk) && useful[s.Index] {
					useful[blk.Index] = true
					changed = true
					break
				}
			}
		}
	}
	if !useful[0] {
		return nil
	}
	// Close useful forward over commit subgraphs so no commit block can ever
	// exit to fallbackBlk after side effects have occurred.
	changed = true
	for changed {
		changed = false
		for _, blk := range f.Blocks {
			if !useful[blk.Index] || !commit[blk.Index] {
				continue
			}
			for _, s := range blk.Succs {
				if corov2.LiveEdge(blk, s) && !s.Dominates(blk) && !useful[s.Index] {
					if !commit[s.Index] {
						return nil
					}
					useful[s.Index] = true
					changed = true
				}
			}
		}
	}

	// 5. Verify strict acyclicity (handles even irreducible goto cycles),
	// presence of a fallback edge, Phi predecessor availability, and size budget.
	color := make([]uint8, n)
	var hasCycle func(b *ssa.BasicBlock) bool
	hasCycle = func(b *ssa.BasicBlock) bool {
		color[b.Index] = 1
		for _, s := range b.Succs {
			if !corov2.LiveEdge(b, s) || !useful[s.Index] || s.Dominates(b) {
				continue
			}
			if color[s.Index] == 1 {
				return true
			}
			if color[s.Index] == 0 && hasCycle(s) {
				return true
			}
		}
		color[b.Index] = 2
		return false
	}
	if hasCycle(f.Blocks[0]) {
		return nil
	}

	fastCount, totalInstrs := 0, 0
	hasFallback := false
	for _, blk := range f.Blocks {
		if !useful[blk.Index] {
			continue
		}
		fastCount++
		totalInstrs += len(blk.Instrs)
		if !commit[blk.Index] && !ro[blk.Index] {
			return nil
		}
		for _, s := range blk.Succs {
			if !corov2.LiveEdge(blk, s) {
				continue
			}
			if !useful[s.Index] || s.Dominates(blk) {
				if commit[blk.Index] {
					return nil
				}
				hasFallback = true
			}
		}
		for _, ins := range blk.Instrs {
			phi, ok := ins.(*ssa.Phi)
			if !ok {
				break
			}
			validPreds := 0
			for _, pred := range blk.Preds {
				if useful[pred.Index] && !blk.Dominates(pred) && corov2.LiveEdge(pred, blk) {
					validPreds++
				}
			}
			if validPreds == 0 {
				return nil
			}
			_ = phi
		}
	}
	if !hasFallback || fastCount > 28 || totalInstrs > 180 {
		return nil
	}
	return useful
}

func coroV2IsLocalStackAddr(v ssa.Value) bool {
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Alloc:
			return !x.Heap
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		default:
			return false
		}
	}
	return false
}

func (p *context) coroV2InstrIsReadOnly(ins ssa.Instruction, depth int) bool {
	switch iv := ins.(type) {
	case *ssa.Store:
		return coroV2IsLocalStackAddr(iv.Addr)
	case *ssa.Alloc:
		return !iv.Heap
	case *ssa.MapUpdate, *ssa.Go, *ssa.Defer, *ssa.RunDefers, *ssa.Send, *ssa.Select,
		*ssa.Panic, *ssa.Range, *ssa.Next,
		*ssa.MakeSlice, *ssa.MakeMap, *ssa.MakeChan, *ssa.MakeClosure, *ssa.MakeInterface:
		return false
	case *ssa.Convert:
		// Disallow string <-> []byte/[]rune conversions in guard blocks so no
		// heap allocation can occur before committing to the fast path.
		src := iv.X.Type().Underlying()
		dst := iv.Type().Underlying()
		_, srcStr := src.(*types.Basic)
		_, dstStr := dst.(*types.Basic)
		_, srcSl := src.(*types.Slice)
		_, dstSl := dst.(*types.Slice)
		if (srcStr && dstSl) || (srcSl && dstStr) {
			return false
		}
		return true
	case *ssa.UnOp:
		return iv.Op != token.ARROW
	case *ssa.Call:
		if iv.Call.Method != nil {
			return false
		}
		if p.funcKind(iv.Call.Value) == fnIgnore {
			return true
		}
		switch cv := iv.Call.Value.(type) {
		case *ssa.Builtin:
			switch cv.Name() {
			case "len", "cap", "min", "max", "complex", "real", "imag":
				return true
			default:
				return false
			}
		case *ssa.Function:
			if cv.Pkg != nil && cv.Pkg.Pkg != nil {
				pp := cv.Pkg.Pkg.Path()
				if pp == "sync/atomic" || pp == "internal/runtime/atomic" {
					return strings.HasPrefix(cv.Name(), "Load")
				}
			}
			_, _, ftype := p.funcName(cv)
			if ftype != goFunc {
				return false
			}
			if p.coroV2FuncIsAsync(cv) {
				return false
			}
			return p.coroV2FuncIsReadOnly(cv, depth+1)
		default:
			return false
		}
	default:
		return true
	}
}

func (p *context) coroV2FuncIsReadOnly(f *ssa.Function, depth int) bool {
	if f == nil || p.coroV2FuncIsAsync(f) {
		return false
	}
	if p.coroV2ReadOnly == nil {
		p.coroV2ReadOnly = make(map[*ssa.Function]bool, 64)
	}
	if res, ok := p.coroV2ReadOnly[f]; ok {
		return res
	}
	if f.Pkg != nil && f.Pkg.Pkg != nil {
		pp := f.Pkg.Pkg.Path()
		if pp == "sync/atomic" || pp == "internal/runtime/atomic" {
			ok := strings.HasPrefix(f.Name(), "Load")
			p.coroV2ReadOnly[f] = ok
			return ok
		}
	}
	if len(f.Blocks) == 0 {
		ok := f.Pkg != nil && f.Pkg.Pkg != nil && f.Pkg.Pkg.Path() == "internal/bytealg"
		p.coroV2ReadOnly[f] = ok
		return ok
	}
	if depth > 4 {
		return false
	}
	// Mark false conservatively while inspecting to break any cycle.
	p.coroV2ReadOnly[f] = false
	live := corov2.LiveBlocks(f)
	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		for _, ins := range blk.Instrs {
			if !p.coroV2InstrIsReadOnly(ins, depth) {
				return false
			}
		}
	}
	p.coroV2ReadOnly[f] = true
	return true
}

func llvmBlockTargets(src, dst llvm.BasicBlock) int {
	if src.IsNil() || dst.IsNil() {
		return 0
	}
	term := src.LastInstruction()
	if term.IsNil() {
		return 0
	}
	n := term.SuccessorsCount()
	cnt := 0
	for i := 0; i < n; i++ {
		if term.Successor(i) == dst {
			cnt++
		}
	}
	return cnt
}

// coroV2LazyCrossValue routes an SSA value defined in a non-dominating fastBlk
// through a Phi at the top of st.lazyEnterRaw when referenced from slowBlks in
// a multi-exit lazy-entry coroutine.
func (p *context) coroV2LazyCrossValue(st *coroV2FuncState, iv instrOrValue, orig llssa.Expr) llssa.Expr {
	if len(st.lazySlowEntries) <= 1 || orig.IsNil() || orig.LLVMValue().IsNil() || !orig.LLVMValue().IsAConstant().IsNil() {
		return orig
	}
	curBlk := p.locality.function.block
	if curBlk == nil || st.fastBlks[curBlk.Index] {
		return orig
	}
	defInstr, ok := iv.(ssa.Instruction)
	if !ok || defInstr.Block() == nil {
		return orig
	}
	defBlk := defInstr.Block()
	if !st.fastBlks[defBlk.Index] || st.lazyFastDomAll[defBlk.Index] {
		return orig
	}
	// Non-heap local allocas live in the function entry block (EntryAlloca) and
	// already dominate lazyEnterRaw.
	if alloc, isAlloc := iv.(*ssa.Alloc); isAlloc && !alloc.Heap {
		return orig
	}
	val, ok := iv.(ssa.Value)
	if !ok {
		return orig
	}
	if cached, ok := st.lazyCrossVal[val]; ok {
		return cached
	}

	phiB := p.prog.LLVMContext().NewBuilder()
	defer phiB.Dispose()
	first := st.lazyEnterRaw.FirstInstruction()
	if !first.IsNil() {
		phiB.SetInsertPointBefore(first)
	} else {
		phiB.SetInsertPointAtEnd(st.lazyEnterRaw)
	}
	llTy := orig.LLVMType()
	enterPhi := phiB.CreatePHI(llTy, "corov2.cross.phi")
	wrapped := llssa.MakeRawExpr(enterPhi, orig.Type)
	if st.lazyCrossVal == nil {
		st.lazyCrossVal = make(map[ssa.Value]llssa.Expr, 8)
	}
	st.lazyCrossVal[val] = wrapped

	p.phis = append(p.phis, func() {
		undef := llvm.Undef(llTy)
		inVals := make([]llvm.Value, len(st.lazySlowEntries))
		for j, se := range st.lazySlowEntries {
			tramp := st.lazyTrampRaw[j]
			var activePreds []*ssa.BasicBlock
			var activeBBs []llvm.BasicBlock
			seenBB := make(map[llvm.BasicBlock]bool)
			allDom := true
			anyDom := false
			for _, pred := range se.Preds {
				if !st.fastBlks[pred.Index] {
					continue
				}
				bb := p.fn.Block(pred.Index).LastLLVMBlock()
				edges := llvmBlockTargets(bb, tramp)
				if edges == 0 || seenBB[bb] {
					continue
				}
				seenBB[bb] = true
				dom := defBlk.Dominates(pred)
				if dom {
					anyDom = true
				} else {
					allDom = false
				}
				for e := 0; e < edges; e++ {
					activePreds = append(activePreds, pred)
					activeBBs = append(activeBBs, bb)
				}
			}
			switch {
			case len(activePreds) == 0 || !anyDom:
				inVals[j] = undef
			case allDom:
				inVals[j] = orig.LLVMValue()
			default:
				tb := p.prog.LLVMContext().NewBuilder()
				tFirst := tramp.FirstInstruction()
				if !tFirst.IsNil() {
					tb.SetInsertPointBefore(tFirst)
				} else {
					tb.SetInsertPointAtEnd(tramp)
				}
				tPhi := tb.CreatePHI(llTy, "corov2.tramp.phi")
				tb.Dispose()
				tVals := make([]llvm.Value, len(activePreds))
				for i, pred := range activePreds {
					if defBlk.Dominates(pred) {
						tVals[i] = orig.LLVMValue()
					} else {
						tVals[i] = undef
					}
				}
				tPhi.AddIncoming(tVals, activeBBs)
				inVals[j] = tPhi
			}
		}
		enterPhi.AddIncoming(inVals, st.lazyTrampRaw)
	})
	return wrapped
}

// coroV2WireLazySlowPhi wires incoming edges for a *ssa.Phi in one of
// st.lazySlowEntries, merging edges from st.fastBlks at the top of
// st.lazyEnterRaw (before coro.id) and feeding the merged value into the slow
// entry from st.coro.BodyStart().
func (p *context) coroV2WireLazySlowPhi(
	b llssa.Builder,
	st *coroV2FuncState,
	v *ssa.Phi,
	phi llssa.Phi,
	phiTy llssa.Type,
	live []bool,
) {
	preds := v.Block().Preds
	edges := v.Edges
	var fastPreds []*ssa.BasicBlock
	var fastEdges []ssa.Value
	var slowPredSSAs []*ssa.BasicBlock
	var slowPreds []llssa.BasicBlock
	var slowEdges []ssa.Value
	for i, pred := range preds {
		if live != nil && (!live[pred.Index] || !corov2.LiveEdge(pred, v.Block())) {
			continue
		}
		if st.fastBlks[pred.Index] {
			fastPreds = append(fastPreds, pred)
			fastEdges = append(fastEdges, edges[i])
		} else {
			slowPredSSAs = append(slowPredSSAs, pred)
			slowPreds = append(slowPreds, p.fn.Block(pred.Index))
			slowEdges = append(slowEdges, edges[i])
		}
	}
	inVals := make([]llvm.Value, 0, len(slowPreds)+1)
	inBlks := make([]llvm.BasicBlock, 0, len(slowPreds)+1)
	oldLocalBlk := p.locality.function.block
	if len(st.lazySlowEntries) == 1 {
		if len(fastPreds) == 1 {
			fpBlk := p.fn.Block(fastPreds[0].Index)
			p.fn.SetCoroV2Lpad(st.fastLpadBlk)
			p.locality.function.block = fastPreds[0]
			b.SetBlockEx(fpBlk, llssa.BeforeLast, false)
			val := b.CheckExpr(p.compileValue(b, fastEdges[0]), phiTy)
			inVals = append(inVals, val.LLVMValue())
			inBlks = append(inBlks, st.coro.BodyStart())
		} else if len(fastPreds) > 1 {
			ib := b.LLVMBuilder()
			first := st.lazyEnterRaw.FirstInstruction()
			if !first.IsNil() {
				ib.SetInsertPointBefore(first)
			} else {
				ib.SetInsertPointAtEnd(st.lazyEnterRaw)
			}
			enterPhi := ib.CreatePHI(phiTy.LLVMType(), "corov2.enter.phi")
			eVals := make([]llvm.Value, len(fastPreds))
			eBlks := make([]llvm.BasicBlock, len(fastPreds))
			p.fn.SetCoroV2Lpad(st.fastLpadBlk)
			for i, fp := range fastPreds {
				fpBlk := p.fn.Block(fp.Index)
				p.locality.function.block = fp
				b.SetBlockEx(fpBlk, llssa.BeforeLast, false)
				eVals[i] = b.CheckExpr(p.compileValue(b, fastEdges[i]), phiTy).LLVMValue()
				eBlks[i] = fpBlk.LastLLVMBlock()
			}
			enterPhi.AddIncoming(eVals, eBlks)
			inVals = append(inVals, enterPhi)
			inBlks = append(inBlks, st.coro.BodyStart())
		}
	} else if len(fastPreds) > 0 {
		entryIdx := st.lazySlowIdx[v.Block()]
		tramp := st.lazyTrampRaw[entryIdx]
		llTy := phiTy.LLVMType()
		var trampVal llvm.Value
		if len(fastPreds) == 1 {
			fpBlk := p.fn.Block(fastPreds[0].Index)
			p.fn.SetCoroV2Lpad(st.fastLpadBlk)
			p.locality.function.block = fastPreds[0]
			b.SetBlockEx(fpBlk, llssa.BeforeLast, false)
			trampVal = b.CheckExpr(p.compileValue(b, fastEdges[0]), phiTy).LLVMValue()
		} else {
			tb := p.prog.LLVMContext().NewBuilder()
			tFirst := tramp.FirstInstruction()
			if !tFirst.IsNil() {
				tb.SetInsertPointBefore(tFirst)
			} else {
				tb.SetInsertPointAtEnd(tramp)
			}
			tPhi := tb.CreatePHI(llTy, "corov2.tramp.phi")
			tb.Dispose()
			tVals := make([]llvm.Value, len(fastPreds))
			tBlks := make([]llvm.BasicBlock, len(fastPreds))
			p.fn.SetCoroV2Lpad(st.fastLpadBlk)
			for i, fp := range fastPreds {
				fpBlk := p.fn.Block(fp.Index)
				p.locality.function.block = fp
				b.SetBlockEx(fpBlk, llssa.BeforeLast, false)
				tVals[i] = b.CheckExpr(p.compileValue(b, fastEdges[i]), phiTy).LLVMValue()
				tBlks[i] = fpBlk.LastLLVMBlock()
			}
			tPhi.AddIncoming(tVals, tBlks)
			trampVal = tPhi
		}
		eb := p.prog.LLVMContext().NewBuilder()
		eFirst := st.lazyEnterRaw.FirstInstruction()
		if !eFirst.IsNil() {
			eb.SetInsertPointBefore(eFirst)
		} else {
			eb.SetInsertPointAtEnd(st.lazyEnterRaw)
		}
		enterPhi := eb.CreatePHI(llTy, "corov2.enter.phi")
		eb.Dispose()
		undef := llvm.Undef(llTy)
		eVals := make([]llvm.Value, len(st.lazyTrampRaw))
		for j := range st.lazyTrampRaw {
			if j == entryIdx {
				eVals[j] = trampVal
			} else {
				eVals[j] = undef
			}
		}
		enterPhi.AddIncoming(eVals, st.lazyTrampRaw)
		inVals = append(inVals, enterPhi)
		inBlks = append(inBlks, st.coro.BodyStart())
	}
	p.fn.SetCoroV2Lpad(st.lpadBlk)
	for i, spBlk := range slowPreds {
		p.locality.function.block = slowPredSSAs[i]
		b.SetBlockEx(spBlk, llssa.BeforeLast, false)
		inVals = append(inVals, b.CheckExpr(p.compileValue(b, slowEdges[i]), phiTy).LLVMValue())
		inBlks = append(inBlks, spBlk.LastLLVMBlock())
	}
	p.locality.function.block = oldLocalBlk
	if len(inVals) > 0 {
		phi.LLVMValue().AddIncoming(inVals, inBlks)
	}
}

func funcHasDefer(f *ssa.Function) bool {
	live := corov2.LiveBlocks(f)
	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		for _, ins := range blk.Instrs {
			switch iv := ins.(type) {
			case *ssa.Defer:
				return true
			case *ssa.Call:
				if bi, ok := iv.Call.Value.(*ssa.Builtin); ok && bi.Name() == "ssa:deferstack" {
					return true
				}
			}
		}
	}
	return false
}

// hasSingleCoroV2Defer checks every syntactic site, including dead blocks
// that lowering may still visit. An explicit defer stack can receive calls
// from another function, so it always requires the linked representation.
func hasSingleCoroV2Defer(f *ssa.Function) bool {
	live := corov2.LiveBlocks(f)
	var site *ssa.Defer
	for _, blk := range f.Blocks {
		for _, instr := range blk.Instrs {
			switch x := instr.(type) {
			case *ssa.Defer:
				if site != nil || x.DeferStack != nil || !live[blk.Index] {
					return false
				}
				site = x
			case *ssa.Call:
				if b, ok := x.Call.Value.(*ssa.Builtin); ok && b.Name() == "ssa:deferstack" {
					return false
				}
			}
		}
	}
	return site != nil && !coroV2BlockInLoop(site.Block())
}

func (st *coroV2FuncState) initDeferSlots(b llssa.Builder) {
	if !st.runDefersBlk.IsNil() {
		return
	}
	prog := b.Prog
	ctx := prog.LLVMContext()
	ptrTy := prog.VoidPtr().LLVMType()
	i1Ty := prog.Bool().LLVMType()
	i32Ty := prog.Int32().LLVMType()

	if hasSingleCoroV2Defer(st.goFn) {
		st.deferActive = st.coro.EntryAlloca(i1Ty, "corov2.defer.active")
	} else {
		st.deferHead = st.coro.EntryAlloca(ptrTy, "corov2.defer.head")
	}
	st.deferInUnw = st.coro.EntryAlloca(i1Ty, "corov2.defer.inunwind")
	st.deferRetIdx = st.coro.EntryAlloca(i32Ty, "corov2.defer.retidx")
	st.runDefersBlk = ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.rundefers")

	// Always place the initial stores at the start of coro.BodyStart() so they
	// dominate every possible read (corov2.rundefers, corov2.unwind, defer
	// push/pop) even when initDeferSlots is triggered lazily from a dead
	// constant-false branch (e.g. `if false { defer ... }`) pruned by
	// funcHasDefer's corov2.LiveBlocks walk.
	initB := ctx.NewBuilder()
	defer initB.Dispose()
	bodyStart := st.coro.BodyStart()
	ins := bodyStart.FirstInstruction()
	for !ins.IsNil() && !ins.IsAPHINode().IsNil() {
		ins = llvm.NextInstruction(ins)
	}
	if !ins.IsNil() {
		initB.SetInsertPointBefore(ins)
	} else {
		initB.SetInsertPointAtEnd(bodyStart)
	}
	if !st.deferActive.IsNil() {
		initB.CreateStore(llvm.ConstInt(i1Ty, 0, false), st.deferActive)
	} else {
		initB.CreateStore(llvm.ConstNull(ptrTy), st.deferHead)
	}
	initB.CreateStore(llvm.ConstInt(i1Ty, 0, false), st.deferInUnw)
	initB.CreateStore(llvm.ConstInt(i32Ty, 0, false), st.deferRetIdx)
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
	if st.tailOnly {
		if st.osrFastPlan != nil {
			p.finishCoroV2OSRFastWrapper(b, st, f)
		} else if !st.fastFallbackRaw.IsNil() {
			b.SetCoroV2ScratchBlock(st.fastFallbackRaw)
			b.EmitCoroV2TailForward(st.fn, st.fastSlowFn)
		}
		ib.SetInsertPointAtEnd(st.lpadBlk)
		lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
		lp := ib.CreateLandingPad(lpTy, 0, "corov2.tail.lp")
		lp.SetCleanup(true)
		if st.osrFastPlan != nil && !st.osrDeferActive.IsNil() {
			i1Ty := prog.Bool().LLVMType()
			lpadDeferBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.osr.lpad.defer")
			lpadRetBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.osr.lpad.ret")
			lpadDoneBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.osr.lpad.done")
			act := ib.CreateLoad(i1Ty, st.osrDeferActive, "corov2.osr.dact.val")
			ib.CreateCondBr(act, lpadDeferBlk, lpadRetBlk)

			b.SetCoroV2ScratchBlock(lpadDeferBlk)
			ib.CreateStore(llvm.ConstInt(i1Ty, 0, false), st.osrDeferActive)
			st.fn.SetCoroV2Lpad(lpadDoneBlk)
			p.callCoroV2PlainDefer(b, st.osrFastPlan.plainDefer, st.osrDeferSlots)
			ib.CreateBr(lpadRetBlk)

			ib.SetInsertPointAtEnd(lpadRetBlk)
			ib.CreateRet(llvm.ConstNull(ptrTy))

			ib.SetInsertPointAtEnd(lpadDoneBlk)
			lp2 := ib.CreateLandingPad(lpTy, 0, "corov2.tail.lp2")
			lp2.SetCleanup(true)
			ib.CreateRet(llvm.ConstNull(ptrTy))
		} else {
			ib.CreateRet(llvm.ConstNull(ptrTy))
		}
		st.fn.SetCoroV2Lpad(llvm.BasicBlock{})
		return
	}
	if !st.fastLpadBlk.IsNil() {
		ib.SetInsertPointAtEnd(st.fastLpadBlk)
		lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
		lp := ib.CreateLandingPad(lpTy, 0, "corov2.fast.lp")
		lp.SetCleanup(true)
		ib.CreateRet(llvm.ConstNull(ptrTy))
	}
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

func funcUsesDeferStack(f *ssa.Function) bool {
	if f == nil {
		return false
	}
	for _, blk := range f.Blocks {
		for _, ins := range blk.Instrs {
			if c, ok := ins.(*ssa.Call); ok {
				if bi, ok := c.Call.Value.(*ssa.Builtin); ok && bi.Name() == "ssa:deferstack" {
					return true
				}
			}
		}
	}
	return false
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

	i1Ty := prog.Bool().LLVMType()
	single := !st.deferActive.IsNil()
	var nodePtr, siteID llvm.Value
	ib.SetInsertPointAtEnd(st.runDefersBlk)
	if single {
		active := ib.CreateLoad(i1Ty, st.deferActive, "defer.active")
		ib.CreateCondBr(active, deferPopBlk, deferDoneBlk)
		ib.SetInsertPointAtEnd(deferPopBlk)
		ib.CreateStore(llvm.ConstInt(i1Ty, 0, false), st.deferActive)
		nodePtr = st.deferCapture
	} else {
		nodePtr = ib.CreateLoad(ptrTy, st.deferHead, "defer.node")
		isEmpty := ib.CreateICmp(llvm.IntEQ, nodePtr, nullPtr, "defer.empty")
		ib.CreateCondBr(isEmpty, deferDoneBlk, deferPopBlk)

		// The linked header holds the previous node and the site ID.
		hdrTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
		ib.SetInsertPointAtEnd(deferPopBlk)
		prevPtr := ib.CreateStructGEP(hdrTy, nodePtr, 0, "defer.prev.ptr")
		prev := ib.CreateLoad(ptrTy, prevPtr, "defer.prev")
		ib.CreateStore(prev, st.deferHead)
		idPtr := ib.CreateStructGEP(hdrTy, nodePtr, 1, "defer.id.ptr")
		siteID = ib.CreateLoad(i32Ty, idPtr, "defer.id")
	}
	needRecoverArm := false
	if !single && funcUsesDeferStack(f) {
		needRecoverArm = true
	}
	if !needRecoverArm {
		for _, site := range st.deferSites {
			switch site.kind {
			case coroDeferDirectPlain:
				// Plain callees cannot call recover() and do not poll g.Panicking.
			case coroDeferBuiltin:
				if site.builtinName == "recover" {
					needRecoverArm = true
				}
			default:
				// Async callees poll g.Panicking after sub-calls, so ArmRecover must
				// temporarily save/clear g.Panicking during defer execution even if
				// the deferred function itself does not call recover().
				needRecoverArm = true
			}
			if needRecoverArm {
				break
			}
		}
	}
	var savedTok llvm.Value
	if needRecoverArm {
		savedTok = st.coro.EmitArmRecover()
	}
	deferPos := p.deferRunPos(token.NoPos)
	st.fn.SetCoroV2Lpad(deferLpadBlk)

	var sw llvm.Value
	if !single {
		sw = ib.CreateSwitch(siteID, deferAfterBlk, len(st.deferSites)+1)
		// Site 0 is a closure registered through ssa:deferstack.
		extCaseBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.ext")
		sw.AddCase(llvm.ConstInt(i32Ty, 0, false), extCaseBlk)
		b.SetCoroV2ScratchBlock(extCaseBlk)
		extClosTy := prog.Type(llssa.NoArgsNoRet, llssa.InGo)
		extNodeTy := prog.Struct(prog.VoidPtr(), prog.Uint32(), extClosTy)
		extNode := llssa.MakeRawExpr(nodePtr, prog.Pointer(extNodeTy))
		extFn := b.Load(b.FieldAddr(extNode, 2))
		p.lastPCLineFile = ""
		p.lastPCLineLine = 0
		p.emitPCLineLabel(b, deferPos)
		st.coro.EmitCallClosure(extFn, llssa.NoArgsNoRet, nil, endLine, deferAfterBlk)
		ib.CreateBr(deferAfterBlk)
	} else if len(st.deferSites) == 0 {
		// The compiler may ignore a deferred call to a marker function.
		ib.CreateBr(deferAfterBlk)
	}

	for _, site := range st.deferSites {
		argOff := 0
		if !single {
			caseBlk := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.defer.case."+strconv.Itoa(int(site.id)))
			sw.AddCase(llvm.ConstInt(i32Ty, uint64(site.id), false), caseBlk)
			b.SetCoroV2ScratchBlock(caseBlk)
			argOff = 2
		} else {
			b.SetCoroV2ScratchBlock(ib.GetInsertBlock())
		}
		nodeExpr := llssa.MakeRawExpr(nodePtr, prog.Pointer(site.nodeTy))
		// Load the captured values separately. Extracting one field from a
		// whole-node load can leave a large aggregate live across the nil
		// check of the deferred function and expand it into many registers.
		var dynFn llssa.Expr
		if site.hasDynFn {
			dynFn = b.Load(b.FieldAddr(nodeExpr, argOff))
			argOff++
		}
		args := make([]llssa.Expr, len(site.argTypes))
		for i := range site.argTypes {
			args[i] = b.Load(b.FieldAddr(nodeExpr, argOff+i))
			llabi.MarkDeferredArgumentCopy(ctx, args[i].LLVMValue())
		}

		p.lastPCLineFile = ""
		p.lastPCLineLine = 0
		p.emitPCLineLabel(b, deferPos)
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
			if site.builtinName == "recover" {
				if !st.recoverTok.IsNil() {
					st.coro.EmitRecover(st.recoverTok)
				}
			} else {
				b.Call(llssa.Builtin(site.builtinName), args...)
			}
		case coroDeferLLGoInstr:
			p.coroV2CallLLGoInstr(b, site.llgoFtype, args)
		}
		curBlk := ib.GetInsertBlock()
		last := curBlk.LastInstruction()
		if last.IsNil() || (last.IsAUnreachableInst().IsNil() && last.IsAReturnInst().IsNil() && last.IsABranchInst().IsNil()) {
			ib.CreateBr(deferAfterBlk)
		}
	}
	st.fn.SetCoroV2Lpad(st.lpadBlk)

	// Catch any Plain panic raised inside a deferred function so we still disarm
	// recover and run all remaining defers in LIFO order.
	ib.SetInsertPointAtEnd(deferLpadBlk)
	lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	lp := ib.CreateLandingPad(lpTy, 0, "defer.lp")
	lp.SetCleanup(true)
	ib.CreateBr(deferAfterBlk)

	ib.SetInsertPointAtEnd(deferAfterBlk)
	if needRecoverArm {
		st.coro.EmitDisarmRecover(savedTok)
	}
	if single {
		ib.CreateBr(deferDoneBlk)
	} else {
		ib.CreateBr(st.runDefersBlk)
	}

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

func (p *context) initCoroV2PlainDeferSlots(b llssa.Builder, d *ssa.Defer) {
	ib := b.LLVMBuilder()
	slots := make([]coroV2OSRSlot, len(d.Call.Args))
	for i, arg := range d.Call.Args {
		ty := p.type_(arg.Type(), llssa.InGo)
		llTy := ty.LLVMType()
		ptr := ib.CreateAlloca(llTy, "corov2.pdef.a"+strconv.Itoa(i))
		ib.CreateStore(llvm.ConstNull(llTy), ptr)
		slots[i] = coroV2OSRSlot{ptr: ptr, ty: ty}
	}
	p.coroV2PlainDeferSlot = slots
}

func (p *context) storeCoroV2PlainDeferArgs(b llssa.Builder, d *ssa.Defer, slots []coroV2OSRSlot) {
	ib := b.LLVMBuilder()
	for i, arg := range d.Call.Args {
		val := p.compileValue(b, arg)
		ib.CreateStore(val.LLVMValue(), slots[i].ptr)
	}
}

func (p *context) callCoroV2PlainDefer(b llssa.Builder, d *ssa.Defer, slots []coroV2OSRSlot) {
	cv := d.Call.Value.(*ssa.Function)
	fn, _, ftype := p.compileFunction(cv)
	if ftype != goFunc {
		panic("corov2 plain inline defer: expected goFunc callee")
	}
	ib := b.LLVMBuilder()
	args := make([]llssa.Expr, len(slots))
	for i, s := range slots {
		v := ib.CreateLoad(s.ty.LLVMType(), s.ptr, "")
		args[i] = llssa.MakeRawExpr(v, s.ty)
	}
	b.Call(fn.Expr, args...)
}

func (p *context) coroV2Defer(b llssa.Builder, v *ssa.Defer) {
	if st := p.coroV2; st != nil && st.osrFastPlan != nil && v == st.osrFastPlan.plainDefer {
		p.storeCoroV2PlainDeferArgs(b, v, st.osrDeferSlots)
		if !st.osrDeferActive.IsNil() {
			b.LLVMBuilder().CreateStore(llvm.ConstInt(p.prog.Bool().LLVMType(), 1, false), st.osrDeferActive)
		}
		return
	}
	if v.DeferStack != nil {
		p.coroV2DeferExternal(b, v)
		return
	}
	st := p.coroV2
	st.initDeferSlots(b)
	call := &v.Call
	line := p.coroV2Line(v.Pos())

	var (
		kind        coroV2DeferKind
		fnExpr      llssa.Expr
		goCallee    *ssa.Function
		dynFn       llssa.Expr
		origSig     *types.Signature
		builtinName string
		llgoFtype   int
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
			aFn, pyFn, ftype := p.compileFunction(cv)
			if ftype == cFunc || ftype == stdcallFunc {
				p.inCFunc = true
				args = p.compileValues(b, call.Args, fnKind)
				p.inCFunc = false
			} else {
				args = p.compileValues(b, call.Args, fnKind)
			}
			origSig = p.patchType(cv.Signature).(*types.Signature)
			switch {
			case ftype == goFunc && p.coroV2FuncIsAsync(cv):
				kind = coroDeferDirectAsync
				fnExpr = aFn.Expr
				goCallee = cv
			case ftype == pyFunc && pyFn != nil:
				kind = coroDeferDirectPlain
				fnExpr = pyFn.Expr
			case aFn != nil:
				kind = coroDeferDirectPlain
				fnExpr = aFn.Expr
			default:
				kind = coroDeferLLGoInstr
				llgoFtype = ftype
			}
		default:
			kind = coroDeferClosure
			dynFn = p.compileValue(b, call.Value)
			origSig = p.patchType(call.Signature()).(*types.Signature)
			args = p.compileDynamicCallValues(b, call, fnKind)
			hasDynFn = true
		}
	}

	// Single-site defers need only the captures. A linked defer also stores
	// the previous node and the site ID for the dispatcher.
	single := !st.deferActive.IsNil()
	if single && !st.deferCapture.IsNil() && len(st.deferSites) == 1 && st.osrSlowPlan != nil && v == st.osrSlowPlan.plainDefer {
		// In OSR slow companions where both deferPushBB and plainDeferBlk can
		// execute the same single defer on mutually exclusive entry paths,
		// reuse the existing capture slot and defer site without duplicating it.
		ib := b.LLVMBuilder()
		nodeLLTy := st.deferSites[0].nodeTy.LLVMType()
		off := 0
		if hasDynFn {
			ib.CreateStore(dynFn.LLVMValue(), ib.CreateStructGEP(nodeLLTy, st.deferCapture, off, ""))
			off++
		}
		for i, a := range args {
			ib.CreateStore(a.LLVMValue(), ib.CreateStructGEP(nodeLLTy, st.deferCapture, off+i, ""))
		}
		ib.CreateStore(llvm.ConstInt(p.prog.Bool().LLVMType(), 1, false), st.deferActive)
		return
	}
	fieldTypes := make([]llssa.Type, 0, 3+len(args))
	if !single {
		fieldTypes = append(fieldTypes, p.prog.VoidPtr(), p.prog.Uint32())
	}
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
		goFn:        goCallee,
		origSig:     origSig,
		builtinName: builtinName,
		llgoFtype:   llgoFtype,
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
	nodeLLTy := nodeTy.LLVMType()
	off := 0
	if !single {
		ptrTy := p.prog.VoidPtr().LLVMType()
		oldHead := ib.CreateLoad(ptrTy, st.deferHead, "defer.old_head")
		ib.CreateStore(oldHead, ib.CreateStructGEP(nodeLLTy, nodePtr, 0, ""))
		ib.CreateStore(llvm.ConstInt(p.prog.Uint32().LLVMType(), uint64(siteID), false), ib.CreateStructGEP(nodeLLTy, nodePtr, 1, ""))
		off = 2
	}
	if hasDynFn {
		ib.CreateStore(dynFn.LLVMValue(), ib.CreateStructGEP(nodeLLTy, nodePtr, off, ""))
		off++
	}
	for i, a := range args {
		ib.CreateStore(a.LLVMValue(), ib.CreateStructGEP(nodeLLTy, nodePtr, off+i, ""))
	}
	if single {
		st.deferCapture = nodePtr
		ib.CreateStore(llvm.ConstInt(p.prog.Bool().LLVMType(), 1, false), st.deferActive)
	} else {
		ib.CreateStore(nodePtr, st.deferHead)
	}

	if st.goFn.Recover != nil && !st.faultJmpEmitted && v.Block() == st.goFn.Blocks[0] {
		st.faultJmpEmitted = true
		st.coro.EmitArmFaultJmp(st.unwindBlk)
	}
}

// coroV2DeferExternal lowers `defer call` targeting an explicit outer
// ssa:deferstack (used by Go 1.23+ range-over-func loop-body defers) by
// pushing a siteID==0 closure node onto the outer coroutine's deferHead list.
func (p *context) coroV2DeferExternal(b llssa.Builder, v *ssa.Defer) {
	call := &v.Call
	line := p.coroV2Line(v.Pos())
	stackPtr := p.compileValue(b, v.DeferStack)

	var (
		kind        coroV2DeferKind
		fnExpr      llssa.Expr
		dynFn       llssa.Expr
		origSig     *types.Signature
		builtinName string
		llgoFtype   int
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
			aFn, pyFn, ftype := p.compileFunction(cv)
			if ftype == cFunc || ftype == stdcallFunc {
				p.inCFunc = true
				args = p.compileValues(b, call.Args, fnKind)
				p.inCFunc = false
			} else {
				args = p.compileValues(b, call.Args, fnKind)
			}
			origSig = p.patchType(cv.Signature).(*types.Signature)
			switch {
			case ftype == goFunc && p.coroV2FuncIsAsync(cv):
				kind = coroDeferDirectAsync
				fnExpr = aFn.Expr
			case ftype == pyFunc && pyFn != nil:
				kind = coroDeferDirectPlain
				fnExpr = pyFn.Expr
			case aFn != nil:
				kind = coroDeferDirectPlain
				fnExpr = aFn.Expr
			default:
				kind = coroDeferLLGoInstr
				llgoFtype = ftype
			}
		default:
			kind = coroDeferClosure
			dynFn = p.compileValue(b, call.Value)
			origSig = p.patchType(call.Signature()).(*types.Signature)
			args = p.compileDynamicCallValues(b, call, fnKind)
			hasDynFn = true
		}
	}

	ib := b.LLVMBuilder()
	ptrTy := p.prog.VoidPtr().LLVMType()
	extClosTy := p.prog.Type(llssa.NoArgsNoRet, llssa.InGo)

	var closVal llvm.Value
	if kind == coroDeferClosure && len(args) == 0 {
		closVal = dynFn.LLVMValue()
	} else {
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
		var envPtr llvm.Value = llvm.ConstNull(ptrTy)
		var envVar *types.Var
		var recTy llssa.Type
		if len(fieldTypes) > 0 {
			recTy = p.prog.Struct(fieldTypes...)
			recAlloc := b.AllocU(recTy)
			recVal := llvm.Undef(recTy.LLVMType())
			for i, fv := range fieldVals {
				recVal = ib.CreateInsertValue(recVal, fv, i, "")
			}
			ib.CreateStore(recVal, recAlloc.LLVMValue())
			envPtr = recAlloc.LLVMValue()
			envVar = types.NewVar(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
		}

		p.coroV2GoSeq++
		wrapName := fmt.Sprintf("%s._llgo_coro_defer$%d$async", p.pkg.Path(), p.coroV2GoSeq)
		wrapFn := p.pkg.NewCoroV2Func(wrapName, llssa.NoArgsNoRet, envVar, false)
		wrapFn.MakeBlocks(1)
		p.emitCoroV2WrapperFuncInfo(wrapName, true)

		wb := wrapFn.NewBuilder()
		wb.SetBlock(wrapFn.Block(0))
		desc := p.pkg.EmitCoroV2FrameDesc(wrapName, p.funcInfoPosition(p.goFn).Filename)
		wc := wb.BeginCoroV2(wrapFn, wrapFn.CoroV2GParam(), wrapFn.CoroV2ResParam(), desc, true)

		ctx := p.prog.LLVMContext()
		wLpad := ctx.AddBasicBlock(wrapFn.LLVMValue(), "corov2.extdefer.lpad")
		wUnw := ctx.AddBasicBlock(wrapFn.LLVMValue(), "corov2.extdefer.unwind")
		wrapFn.SetCoroV2Lpad(wLpad)

		var unpackedDyn llssa.Expr
		unpackedArgs := make([]llssa.Expr, len(args))
		if len(fieldTypes) > 0 {
			rawEnv := wrapFn.LLVMValue().Param(0)
			recExpr := llssa.MakeRawExpr(rawEnv, p.prog.Pointer(recTy))
			recVal := wb.Load(recExpr)
			off := 0
			if hasDynFn {
				unpackedDyn = wb.Field(recVal, 0)
				off = 1
			}
			for i := range args {
				unpackedArgs[i] = wb.Field(recVal, off+i)
			}
		}

		switch kind {
		case coroDeferDirectPlain:
			wb.Call(fnExpr, unpackedArgs...)
		case coroDeferDirectAsync:
			wc.EmitCallAsync(fnExpr.LLVMValue(), fnExpr.LLVMType(), llvm.Value{}, origSig, unpackedArgs, line, wUnw)
		case coroDeferClosure:
			wc.EmitCallClosure(unpackedDyn, origSig, unpackedArgs, line, wUnw)
		case coroDeferIface:
			wc.EmitCallIfaceMethod(unpackedDyn, origSig, unpackedArgs, line, wUnw)
		case coroDeferBuiltin:
			if builtinName == "recover" {
				wc.EmitRecover(wc.EmitBindRecover())
			} else {
				wb.Call(llssa.Builtin(builtinName), unpackedArgs...)
			}
		case coroDeferLLGoInstr:
			p.coroV2CallLLGoInstr(wb, llgoFtype, unpackedArgs)
		}
		wc.EmitReturn(llvm.Value{})

		wib := wb.LLVMBuilder()
		wib.SetInsertPointAtEnd(wLpad)
		lpTy := ctx.StructType([]llvm.Type{ptrTy, p.prog.Int32().LLVMType()}, false)
		lp := wib.CreateLandingPad(lpTy, 0, "lp")
		lp.SetCleanup(true)
		wib.CreateBr(wUnw)

		wib.SetInsertPointAtEnd(wUnw)
		wc.EmitPushTrace(line)
		wc.EmitReturn(llvm.Value{})

		wc.Finish()
		wb.EndBuild()

		closVal = llvm.Undef(extClosTy.LLVMType())
		closVal = ib.CreateInsertValue(closVal, wrapFn.LLVMValue(), 0, "")
		closVal = ib.CreateInsertValue(closVal, envPtr, 1, "")
	}

	extNodeTy := p.prog.Struct(p.prog.VoidPtr(), p.prog.Uint32(), extClosTy)
	nodePtr := b.AllocU(extNodeTy).LLVMValue()
	oldHead := ib.CreateLoad(ptrTy, stackPtr.LLVMValue(), "extdefer.old")

	nodeVal := llvm.Undef(extNodeTy.LLVMType())
	nodeVal = ib.CreateInsertValue(nodeVal, oldHead, 0, "")
	nodeVal = ib.CreateInsertValue(nodeVal, llvm.ConstInt(p.prog.Uint32().LLVMType(), 0, false), 1, "")
	nodeVal = ib.CreateInsertValue(nodeVal, closVal, 2, "")
	ib.CreateStore(nodeVal, nodePtr)
	ib.CreateStore(nodePtr, stackPtr.LLVMValue())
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

func (p *context) coroV2EmitOSRFastAsyncDefer(b llssa.Builder, rd *ssa.RunDefers) {
	st := p.coroV2
	plan := st.osrFastPlan
	d := plan.plainDefer
	cv := d.Call.Value.(*ssa.Function)
	dFn, _, _ := p.compileFunction(cv)
	dOrigSig := plan.plainDeferSig
	ib := b.LLVMBuilder()
	deferArgs := make([]llssa.Expr, len(st.osrDeferSlots))
	for i, s := range st.osrDeferSlots {
		val := ib.CreateLoad(s.ty.LLVMType(), s.ptr, "")
		deferArgs[i] = llssa.MakeRawExpr(val, s.ty)
	}
	line := p.coroV2Line(d.Pos())
	deferSuspID := len(plan.slowEntries) + len(plan.syncCalls)
	b.EmitCoroV2OSRSyncCall(
		st.fn, dFn.LLVMValue(), dFn.LLVMType(), llvm.Value{}, dOrigSig, deferArgs, st.syncDesc, line,
		func(savedCur, slot llvm.Value) {
			// Evaluate the block's post-RunDefers loads and write the return
			// values to fn.CoroV2ResParam() before tail-calling osrFn's
			// defer-suspend entry.
			rb := rd.Block()
			rdIdx := -1
			for idx, ins := range rb.Instrs {
				if ins == rd {
					rdIdx = idx
					break
				}
			}
			var retIns *ssa.Return
			localVals := make(map[ssa.Value]llssa.Expr, 4)
			for _, ins := range rb.Instrs[rdIdx+1:] {
				switch iv := ins.(type) {
				case *ssa.DebugRef:
				case *ssa.UnOp:
					if iv.Op == token.MUL {
						addr := p.compileValue(b, iv.X)
						localVals[iv] = b.Load(addr)
					}
				case *ssa.Return:
					retIns = iv
				}
			}
			if retIns != nil && len(retIns.Results) > 0 {
				resExprs := make([]llssa.Expr, len(retIns.Results))
				for i, rv := range retIns.Results {
					if lv, ok := localVals[rv]; ok {
						resExprs[i] = lv
					} else {
						resExprs[i] = p.compileValue(b, rv)
					}
				}
				p.coroV2StoreFastResults(b, st.fn, st.origSig, resExprs)
			}
			extra := make([]llvm.Value, 0, len(plan.osrVals)+len(plan.osrCopyAllocs)+len(plan.sePhis)+2)
			for _, v := range plan.osrVals {
				extra = append(extra, llvm.ConstNull(p.type_(v.Type(), llssa.InGo).LLVMType()))
			}
			for _, al := range plan.osrCopyAllocs {
				elemTy := p.type_(p.patchType(al.Type().(*types.Pointer).Elem()), llssa.InGo)
				extra = append(extra, llvm.ConstNull(elemTy.LLVMType()))
			}
			for _, phi := range plan.sePhis {
				extra = append(extra, llvm.ConstNull(p.type_(phi.Type(), llssa.InGo).LLVMType()))
			}
			extra = append(extra, savedCur, slot)
			b.EmitCoroV2OSRCall(st.fn, st.osrSlowFn, deferSuspID, extra)
		},
		nil,
	)
}

func (p *context) coroV2StoreFastResults(b llssa.Builder, fn llssa.Function, sig *types.Signature, results []llssa.Expr) {
	retTy := p.prog.RetType(sig)
	if retTy == p.prog.Void() || p.prog.SizeOf(retTy) == 0 {
		return
	}
	var retVal llvm.Value
	if len(results) == 1 {
		retVal = results[0].LLVMValue()
	} else {
		retVal = llvm.Undef(retTy.LLVMType())
		ib := b.LLVMBuilder()
		for i, r := range results {
			retVal = ib.CreateInsertValue(retVal, r.LLVMValue(), i, "")
		}
	}
	resParam := fn.CoroV2ResParam().LLVMValue()
	ib := b.LLVMBuilder()
	ctx := p.prog.LLVMContext()
	isNull := ib.CreateIsNull(resParam, "")
	writeBB := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.osr.dret.write")
	doneBB := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.osr.dret.done")
	ib.CreateCondBr(isNull, doneBB, writeBB)
	ib.SetInsertPointAtEnd(writeBB)
	ib.CreateStore(retVal, resParam)
	ib.CreateBr(doneBB)
	b.SetCoroV2ScratchBlock(doneBB)
}

func (p *context) coroV2RunDefers(b llssa.Builder, v *ssa.RunDefers) {
	st := p.coroV2
	if st.osrFastPlan != nil {
		if st.osrFastPlan.plainDefer != nil && v != nil && st.osrFastPlan.plainDeferBlk.Dominates(v.Block()) {
			if st.osrFastPlan.plainDeferAsync {
				p.coroV2EmitOSRFastAsyncDefer(b, v)
			} else {
				if !st.osrDeferActive.IsNil() {
					b.LLVMBuilder().CreateStore(llvm.ConstInt(p.prog.Bool().LLVMType(), 0, false), st.osrDeferActive)
				}
				p.callCoroV2PlainDefer(b, st.osrFastPlan.plainDefer, st.osrDeferSlots)
			}
		}
		return
	}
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
	if st.tailOnly || (st.fastBlks != nil && st.fastBlks[v.Block().Index]) {
		b.EmitCoroV2TailReturn(st.fn, st.origSig, results)
		return
	}
	if p.returnNeedsImplicitRunDefers(v) {
		ib := b.LLVMBuilder()
		slots := make([]llvm.Value, len(results))
		for i, r := range results {
			if p.prog.SizeOf(r.Type) > 0 {
				slot := st.coro.EntryAlloca(r.LLVMType(), "corov2.ret.spill")
				ib.CreateStore(r.LLVMValue(), slot)
				slots[i] = slot
			}
		}
		p.coroV2RunDefers(b, nil)
		ib = b.LLVMBuilder()
		for i, r := range results {
			if !slots[i].IsNil() {
				results[i] = llssa.MakeRawExpr(ib.CreateLoad(r.LLVMType(), slots[i], "corov2.ret.val"), r.Type)
			}
		}
	}
	st.coro.EmitReturnExprs(st.origSig, results)
}

func (p *context) coroV2Panic(b llssa.Builder, v *ssa.Panic) {
	arg := p.compileValue(b, v.X)
	p.emitPCLineLabel(b, v.Pos())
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
	if p.coroV2.syncFastPlan != nil {
		if r, ok := p.coroV2TrySyncFastCall(b, call); ok {
			return r, true
		}
	}
	if p.coroV2.osrFastPlan != nil && len(p.coroV2.osrFastPlan.syncCallMap) > 0 {
		if syncIdx, ok := p.coroV2.osrFastPlan.syncCallMap[call]; ok {
			return p.coroV2EmitOSRFastSyncCall(b, call, syncIdx), true
		}
	}
	if p.coroV2.osrSlowPlan != nil && len(p.coroV2.osrSlowPlan.syncCallMap) > 0 {
		if syncIdx, ok := p.coroV2.osrSlowPlan.syncCallMap[call]; ok && !p.coroV2.osrSlowSyncDone[syncIdx] {
			return p.coroV2EmitOSRSlowSyncCall(b, act, call, syncIdx), true
		}
	}
	if p.coroV2.tailOnly {
		if call.Method == nil {
			if cv, ok := call.Value.(*ssa.Function); ok {
				if specFn, keepIdx, ok := p.coroV2TrySpecializePlainCall(cv, call); ok {
					filtered := make([]ssa.Value, len(keepIdx))
					for i, idx := range keepIdx {
						filtered[i] = call.Args[idx]
					}
					cArgs := p.compileValues(b, filtered, fnNormal)
					return b.Call(specFn.Expr, cArgs...), true
				}
			}
		}
		return llssa.Nil, false
	}
	st := p.coroV2
	line := p.coroV2Line(call.Pos())

	if mthd := call.Method; mthd != nil {
		reflectCheck := p.reflectTypeMethodCheck(call, mthd)
		o := p.compileValue(b, call.Value)
		im := b.ImethodLocal(o, mthd)
		hasVArg := fnNormal
		if llssa.HasNameValist(call.Signature()) {
			hasVArg = fnHasVArg
		}
		args := p.compileValues(b, call.Args, hasVArg)
		origSig := p.patchType(mthd.Type()).(*types.Signature)
		ret := st.coro.EmitCallIfaceMethod(im, origSig, args, line, st.unwindBlk)
		b.EmitReflectTypeMethodCheckedLoad(ret, reflectCheck)
		return ret, true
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
		if cv.Name() == "ssa:deferstack" {
			st.initDeferSlots(b)
			return llssa.MakeRawExpr(st.deferHead, p.prog.VoidPtr()), true
		}
		return llssa.Nil, false

	case *ssa.Function:
		// Recognize direct suspending runtime/time intrinsics so Gosched/Goexit/Sleep
		// suspend natively without needing OS threads.
		if handled, ret := p.coroV2TrySpecialRuntimeCall(b, cv, call, line); handled {
			return ret, true
		}
		if specFn, keepIdx, ok := p.coroV2TrySpecializePlainCall(cv, call); ok {
			filtered := make([]ssa.Value, len(keepIdx))
			for i, idx := range keepIdx {
				filtered[i] = call.Args[idx]
			}
			cArgs := p.compileValues(b, filtered, fnNormal)
			return b.Call(specFn.Expr, cArgs...), true
		}
		aFn, _, ftype := p.compileFunction(cv)
		if ftype != goFunc || !p.coroV2FuncIsAsync(cv) {
			return llssa.Nil, false
		}
		if p.coroV2IsSyncOnceDo(cv, call) {
			oncePtr := p.compileValue(b, call.Args[0])
			origSig := p.patchType(cv.Signature).(*types.Signature)
			b.EmitCoroV2OnceDoGuard(oncePtr, func() {
				fnArg := p.compileOnceClosureArg(b, call.Args[1])
				st.coro.EmitCallAsync(aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, []llssa.Expr{oncePtr, fnArg}, line, st.unwindBlk)
			})
			return llssa.Nil, true
		}
		if isLock, ok := p.coroV2IsSyncMutexOp(cv, call); ok {
			muPtr := p.compileValue(b, call.Args[0])
			origSig := p.patchType(cv.Signature).(*types.Signature)
			emitSlow := func() {
				st.coro.EmitCallAsync(aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, []llssa.Expr{muPtr}, line, st.unwindBlk)
			}
			if isLock {
				b.EmitCoroV2MutexLockGuard(muPtr, emitSlow)
			} else {
				b.EmitCoroV2MutexUnlockGuard(muPtr, emitSlow)
			}
			return llssa.Nil, true
		}
		args := p.compileValues(b, call.Args, kind)
		var reflectCheck llssa.ReflectMethodCheck
		if p.pkg.Path() != "reflect" {
			reflectCheck = b.CheckReflect(aFn.Expr, args)
		}
		origSig := p.patchType(cv.Signature).(*types.Signature)
		ret := st.coro.EmitCallAsync(aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, args, line, st.unwindBlk)
		b.EmitReflectValueMethodCheckedLoad(ret, reflectCheck)
		return ret, true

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
	case "internal/poll":
		if name == "runtime_corov2_pollSuspend" {
			st.coro.EmitSuspendPoint(line)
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
		if p.coroV2.tailOnly {
			parentG = p.coroV2.fn.CoroV2GParam().LLVMValue()
		} else {
			parentG = p.coroV2.coro.G()
		}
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
					trampName := p.nextCoroV2GoTrampolineName()
					if p.coroV2FuncIsAsync(cv) {
						trampFn = p.pkg.EmitCoroV2AsyncGoTrampoline(trampName, targetFn, false)
					} else {
						trampFn = p.pkg.EmitCoroV2PlainGoTrampoline(trampName, targetFn, false)
					}
					p.emitCoroV2WrapperFuncInfo(trampName, false)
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
						trampName := p.nextCoroV2GoTrampolineName()
						if p.coroV2FuncIsAsync(methodFn) {
							trampFn = p.pkg.EmitCoroV2AsyncGoArg1Trampoline(trampName, targetFn)
						} else {
							trampFn = p.pkg.EmitCoroV2PlainGoArg1Trampoline(trampName, targetFn)
						}
						p.emitCoroV2WrapperFuncInfo(trampName, false)
						b.EmitCoroV2Spawn(parentG, trampFn.LLVMValue(), recvExpr.LLVMValue())
						return
					}
				}
				targetFn, _, ftype := p.compileFunction(goFn)
				if ftype == goFunc && targetFn != nil {
					closExpr := p.compileValue(b, cv)
					ctxPtr := b.LLVMBuilder().CreateExtractValue(closExpr.LLVMValue(), 1, "go.ctx")
					var trampFn llssa.Function
					trampName := p.nextCoroV2GoTrampolineName()
					if p.coroV2FuncIsAsync(goFn) {
						trampFn = p.pkg.EmitCoroV2AsyncGoTrampoline(trampName, targetFn, targetFn.NeedsEnv())
					} else {
						trampFn = p.pkg.EmitCoroV2PlainGoTrampoline(trampName, targetFn, targetFn.NeedsEnv())
					}
					p.emitCoroV2WrapperFuncInfo(trampName, false)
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
				trampName := p.nextCoroV2GoTrampolineName()
				if p.coroV2FuncIsAsync(cv) {
					trampFn = p.pkg.EmitCoroV2AsyncGoArg1Trampoline(trampName, targetFn)
				} else {
					trampFn = p.pkg.EmitCoroV2PlainGoArg1Trampoline(trampName, targetFn)
				}
				p.emitCoroV2WrapperFuncInfo(trampName, false)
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
		llgoFtype   int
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
			aFn, pyFn, ftype := p.compileFunction(cv)
			if ftype == cFunc || ftype == stdcallFunc {
				p.inCFunc = true
				args = p.compileValues(b, call.Args, fnKind)
				p.inCFunc = false
			} else {
				args = p.compileValues(b, call.Args, fnKind)
			}
			origSig = p.patchType(cv.Signature).(*types.Signature)
			switch {
			case ftype == goFunc && p.coroV2FuncIsAsync(cv):
				kind = coroDeferDirectAsync
				staticFn = aFn.Expr
			case ftype == pyFunc && pyFn != nil:
				kind = coroDeferDirectPlain
				staticFn = pyFn.Expr
			case aFn != nil:
				kind = coroDeferDirectPlain
				staticFn = aFn.Expr
			default:
				kind = coroDeferLLGoInstr
				llgoFtype = ftype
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
	p.emitCoroV2WrapperFuncInfo(trampName, true)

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
	case coroDeferLLGoInstr:
		p.coroV2CallLLGoInstr(tb, llgoFtype, unpackedArgs)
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

func (p *context) emitCoroV2WrapperFuncInfo(sym string, hasResume bool) {
	if !p.prog.FuncInfoMetadataEnabled() {
		return
	}
	p.pkg.EmitFuncInfoFlags(sym, sym, "", 0, 0, llssa.FuncInfoFlagWrapper)
	if hasResume {
		p.pkg.EmitFuncInfoFlags(sym+".resume", sym, "", 0, 0, llssa.FuncInfoFlagWrapper)
	}
}

func (p *context) coroV2CallLLGoInstr(b llssa.Builder, ftype int, args []llssa.Expr) {
	switch ftype {
	case llgoSkip:
	case llgoUnreachable:
		b.Unreachable()
	case llgoBoolToUint8:
		p.boolToUint8(b, args)
	case llgoFloat32FromBits:
		p.bitCastIntrinsic(b, args, types.Typ[types.Float32], "math.Float32frombits")
	case llgoFloat32Bits:
		p.bitCastIntrinsic(b, args, types.Typ[types.Uint32], "math.Float32bits")
	case llgoFloat64FromBits:
		p.bitCastIntrinsic(b, args, types.Typ[types.Float64], "math.Float64frombits")
	case llgoFloat64Bits:
		p.bitCastIntrinsic(b, args, types.Typ[types.Uint64], "math.Float64bits")
	case llgoAtomicLoad:
		p.atomicLoad(b, args)
	case llgoAtomicStore:
		p.atomicStore(b, args)
	case llgoAtomicCmpXchg:
		p.atomicCmpXchg(b, args)
	case llgoAtomicCmpXchgOK:
		p.atomicCmpXchgOK(b, args)
	case llgoAtomicAddReturnNew:
		b.BinOp(token.ADD, p.atomic(b, llssa.OpAdd, args), args[1])
	default:
		if ftype >= llgoAtomicOpBase && ftype <= llgoAtomicOpLast {
			p.atomic(b, llssa.AtomicOp(ftype-llgoAtomicOpBase), args)
		} else {
			panic(fmt.Sprintf("corov2: unsupported llgo intrinsic ftype %d in defer/go", ftype))
		}
	}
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

// coroV2ComputeHeaderPreempt returns loop headers in f that have >= 2 live
// back-edges inside the split-coroutine region. Emitting one shared
// EmitPreemptCheck after Phis at the loop header avoids duplicating N separate
// coro.suspend points, frame spills, and .resume switch cases for multi-continue
// loops (e.g. encoding/json/v2.makeStructArshaler, net/http.Header.writeSubset).
func coroV2ComputeHeaderPreempt(f *ssa.Function, fastBlks, fastWrapBlks []bool) map[*ssa.BasicBlock]bool {
	if f == nil || len(f.Blocks) < 2 {
		return nil
	}
	if f.Pkg != nil && f.Pkg.Pkg != nil && corov2.IsBoundedStdlibLoopPkg(llssa.PathOf(f.Pkg.Pkg)) {
		return nil
	}
	counts := make(map[*ssa.BasicBlock]int, 4)
	for _, from := range f.Blocks {
		if (fastBlks != nil && fastBlks[from.Index]) || (fastWrapBlks != nil && fastWrapBlks[from.Index]) {
			continue
		}
		for _, header := range from.Succs {
			if header == f.Blocks[0] || !header.Dominates(from) {
				continue
			}
			if (fastBlks != nil && fastBlks[header.Index]) || (fastWrapBlks != nil && fastWrapBlks[header.Index]) {
				continue
			}
			counts[header]++
		}
	}
	var merged map[*ssa.BasicBlock]bool
	for h, cnt := range counts {
		if cnt >= 2 {
			if merged == nil {
				merged = make(map[*ssa.BasicBlock]bool, 4)
			}
			merged[h] = true
		}
	}
	return merged
}

// coroV2MaybePreemptBackEdge inserts a 1-load cooperative preemption check
// before any true loop back-edge (target dominates source) in an Async function.
func (p *context) coroV2MaybePreemptBackEdge(from *ssa.BasicBlock, pos token.Pos) {
	st := p.coroV2
	if st == nil || st.tailOnly || from == nil || (st.fastBlks != nil && st.fastBlks[from.Index]) {
		return
	}
	if p.pkg != nil && corov2.IsBoundedStdlibLoopPkg(p.pkg.Path()) {
		return
	}
	for _, header := range from.Succs {
		if !header.Dominates(from) {
			continue
		}
		if st.headerPreempt[header] {
			continue
		}
		outer := coroV2IsOuterLoop(header)
		var values []ssa.Value
		var carry []llssa.Expr
		// Splitting the edge pays off for a single-block outer loop. In
		// an inner loop the new join can otherwise inhibit register reuse.
		if outer && header == from && len(from.Succs) == 2 && st.fastBlks == nil && st.fastWrapBlks == nil {
			values, carry = p.coroV2PreemptLatchValues(from)
		}
		merged := st.coro.EmitPreemptCheck(p.coroV2Line(pos), outer, carry)
		if len(merged) != 0 && st.preemptValue == nil {
			st.preemptValue = make(map[coroV2LatchValue]llssa.Expr)
		}
		for i, v := range values {
			st.preemptValue[coroV2LatchValue{from, v}] = merged[i]
		}
		return
	}
}

// coroV2PreemptLatchValues selects scalar latch definitions whose only
// post-poll uses are the latch condition and its outgoing phi edges.
func (p *context) coroV2PreemptLatchValues(latch *ssa.BasicBlock) ([]ssa.Value, []llssa.Expr) {
	var values []ssa.Value
	var carry []llssa.Expr
	add := func(v ssa.Value) {
		if len(values) == 4 {
			return
		}
		for _, value := range values {
			if v == value {
				return
			}
		}
		def, ok := v.(ssa.Instruction)
		if !ok || def.Block() != latch || v.Referrers() == nil {
			return
		}
		basic, ok := v.Type().Underlying().(*types.Basic)
		if !ok || basic.Info()&(types.IsBoolean|types.IsInteger|types.IsFloat) == 0 {
			return
		}
		for _, use := range *v.Referrers() {
			switch x := use.(type) {
			case *ssa.Phi:
				for i, edge := range x.Edges {
					if edge == v && x.Block().Preds[i] != latch {
						return
					}
				}
			case *ssa.DebugRef:
			default:
				if use.Block() != latch {
					return
				}
			}
		}
		if value, ok := p.bvals[v]; ok {
			values = append(values, v)
			carry = append(carry, value)
		}
	}
	for _, target := range latch.Succs {
		for i, pred := range target.Preds {
			if pred != latch {
				continue
			}
			for _, ins := range target.Instrs {
				phi, ok := ins.(*ssa.Phi)
				if !ok {
					break
				}
				add(phi.Edges[i])
			}
		}
	}
	if branch, ok := latch.Instrs[len(latch.Instrs)-1].(*ssa.If); ok {
		add(branch.Cond)
	}
	return values, carry
}

// coroV2IsOuterLoop is true when the header is outside every enclosing
// natural loop. For each dominating header, walk backwards from its latches.
func coroV2IsOuterLoop(header *ssa.BasicBlock) bool {
	for outer := header.Idom(); outer != nil; outer = outer.Idom() {
		var work []*ssa.BasicBlock
		for _, pred := range outer.Preds {
			if pred != outer && outer.Dominates(pred) {
				work = append(work, pred)
			}
		}
		if len(work) == 0 {
			continue
		}
		seen := make(map[*ssa.BasicBlock]bool)
		for len(work) != 0 {
			b := work[len(work)-1]
			work = work[:len(work)-1]
			if b == header {
				return false
			}
			if b == outer || seen[b] || !outer.Dominates(b) {
				continue
			}
			seen[b] = true
			work = append(work, b.Preds...)
		}
	}
	return true
}

// isCoroV2AbiClosureVal reports whether a Plain closure call invokes a Go
// closure supplied by non-runtime packages (abi.Type.Equal, abi.MapType.Hasher,
// tls.slot.destructor, or clite/debug.StackTrace callback) using the universal
// Async closure ABI.
func isCoroV2AbiClosureVal(pkgPath string, v ssa.Value) bool {
	if pkgPath == "github.com/xgo-dev/llgo/runtime/internal/clite/debug" {
		return true
	}
	unop, ok := v.(*ssa.UnOp)
	if !ok || unop.Op != token.MUL {
		return false
	}
	fa, ok := unop.X.(*ssa.FieldAddr)
	if !ok {
		return false
	}
	ptr, ok := fa.X.Type().Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	strct, ok := named.Underlying().(*types.Struct)
	if !ok || fa.Field < 0 || fa.Field >= strct.NumFields() {
		return false
	}
	fieldName := strct.Field(fa.Field).Name()
	switch named.Obj().Pkg().Path() {
	case "github.com/xgo-dev/llgo/runtime/abi":
		return (named.Obj().Name() == "Type" && fieldName == "Equal") ||
			(named.Obj().Name() == "MapType" && fieldName == "Hasher")
	case "github.com/xgo-dev/llgo/runtime/internal/clite/tls":
		return named.Obj().Name() == "slot" && fieldName == "destructor"
	}
	return false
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

// isCoroV2KnownNonNilAddr reports whether v is guaranteed non-nil at runtime
// (stack/heap Alloc, Global, closure FreeVar cell, bounds-checked slice
// IndexAddr, or FieldAddr/IndexAddr derived from one).
func isCoroV2KnownNonNilAddr(v ssa.Value) bool {
	switch v := v.(type) {
	case *ssa.Alloc, *ssa.Global, *ssa.FreeVar:
		return true
	case *ssa.FieldAddr:
		return isCoroV2KnownNonNilAddr(v.X)
	case *ssa.IndexAddr:
		if _, isSlice := types.Unalias(v.X.Type()).Underlying().(*types.Slice); isSlice {
			return true
		}
		return isCoroV2KnownNonNilAddr(v.X)
	}
	return false
}

// emitCoroV2NilDerefCheck emits a cold software nil check before a pointer
// load or store in Route B mode so nil dereferences unwind deterministically
// through LLVM invoke landing pads rather than relying on asynchronous
// hardware-signal unwinding past epilogues or Async coroutine frames.
// isCoroV2RecoverTransparent reports whether fn is a compiler- or reflect-owned
// forwarding frame that must not clear g.PendingRecover on entry (so direct
// `defer i.M()` / `defer reflect.MakeFunc(...)()` / `defer rv.Method(0).Interface().(func())()`
// still permit recover() in the target). reflect.Value.Call / CallSlice clear
// PendingRecover explicitly because indirect reflect calls must not recover.
func isCoroV2RecoverTransparent(fn *ssa.Function) bool {
	if isRecoverTransparentWrapper(fn) {
		return true
	}
	if fn == nil {
		return false
	}
	pkgObj := fn.Pkg
	for cur := fn; pkgObj == nil && cur != nil; cur = cur.Parent() {
		pkgObj = cur.Pkg
	}
	if pkgObj == nil || pkgObj.Pkg == nil {
		return false
	}
	pkgPath := llssa.PathOf(pkgObj.Pkg)
	if pkgPath == "reflect" || pkgPath == "github.com/xgo-dev/llgo/runtime/internal/lib/reflect" {
		// Value.Call and Value.CallSlice explicitly clear PendingRecover via
		// reflectBeforeDirectCall(); all other reflect helpers on the MakeFunc /
		// methodValueCall forwarding path (ffiToValue, toFFIArg, reflectInvokeFFI,
		// valueInterface/makeMethodValue closures, Value.call, etc.) must preserve
		// PendingRecover for direct `defer rv.Method(0).Interface().(func())()`.
		return fn.Name() != "Call" && fn.Name() != "CallSlice"
	}
	return false
}

func (p *context) emitCoroV2NilDerefCheck(b llssa.Builder, addr ssa.Value, ptr llssa.Expr, pos token.Pos) {
	if !p.coroV2Enabled() || isCoroV2KnownNonNilAddr(addr) || isWrapNilCheckCall(addr) {
		return
	}
	if p.pkg != nil && corov2.IsRuntimeCorePkg(p.pkg.Path()) {
		return
	}
	switch a := addr.(type) {
	case *ssa.FieldAddr:
		if isPointerGoType(a.X.Type()) {
			checkPos := a.Pos()
			if !checkPos.IsValid() {
				checkPos = pos
			}
			p.emitCoroV2NilDerefCheck(b, a.X, p.compileValue(b, a.X), checkPos)
		}
		return
	case *ssa.IndexAddr:
		if isPointerGoType(a.X.Type()) {
			checkPos := a.Pos()
			if !checkPos.IsValid() {
				checkPos = pos
			}
			p.emitCoroV2NilDerefCheck(b, a.X, p.compileValue(b, a.X), checkPos)
		}
		return
	}
	curBlk := p.locality.function.block
	if curBlk != nil {
		hasRecover := p.goFn != nil && p.goFn.Recover != nil
		for _, checkedBlk := range p.coroV2NonNilChecked[addr] {
			if checkedBlk == curBlk || (!hasRecover && checkedBlk.Dominates(curBlk)) {
				return
			}
		}
	}
	p.assertNilDerefAt(b, ptr, pos)
	if curBlk != nil {
		if p.coroV2NonNilChecked == nil {
			p.coroV2NonNilChecked = make(map[ssa.Value][]*ssa.BasicBlock, 8)
		}
		p.coroV2NonNilChecked[addr] = append(p.coroV2NonNilChecked[addr], curBlk)
	}
}

// assertNilDerefAt emits a cold nil check and anchors a PC-line label inside
// the cold panic block when caller/panic tracking is active, so LLVM block
// placement cannot misattribute the nil-deref return PC to an adjacent block.
func (p *context) assertNilDerefAt(b llssa.Builder, ptr llssa.Expr, pos token.Pos) {
	if pos.IsValid() && p.shouldTrackCallerFrames() && (p.coroV2Enabled() || p.panicSiteFuncs[p.goFn]) {
		b.AssertNilDerefWithHook(ptr, func() {
			p.lastPCLineFile = ""
			p.lastPCLineLine = 0
			p.emitPCLineLabel(b, pos)
		})
		p.lastPCLineFile = ""
		p.lastPCLineLine = 0
		return
	}
	b.AssertNilDeref(ptr)
}

func coroV2ParamCallOnly(param *ssa.Parameter) bool {
	if param == nil {
		return false
	}
	refs := param.Referrers()
	if refs == nil || len(*refs) == 0 {
		return false
	}
	hasCall := false
	for _, r := range *refs {
		if _, isDbg := r.(*ssa.DebugRef); isDbg {
			continue
		}
		call, ok := r.(*ssa.Call)
		if !ok || call.Call.IsInvoke() || call.Call.Value != param {
			return false
		}
		for _, arg := range call.Call.Args {
			if arg == param {
				return false
			}
		}
		hasCall = true
	}
	return hasCall
}

// coroV2SpecializePlainPlan checks whether a same-package call to a small Async
// helper passing concrete static Plain function argument(s) (e.g.
// internal/poll.ignoringEINTRIO(syscall.Read/Write/ReadDirent, ...)) can be
// monomorphized into a provably Plain internal clone with zero coroutine frame.
func (p *context) coroV2SpecializePlainPlan(
	callee *ssa.Function, call *ssa.CallCommon,
) (bound map[*ssa.Parameter]*ssa.Function, boundIdx []int, keepIdx []int, live []bool, ok bool) {
	if !p.coroV2Enabled() || callee == nil || call == nil || call.IsInvoke() {
		return nil, nil, nil, nil, false
	}
	if p.pkg != nil && corov2.IsRuntimeCorePkg(p.pkg.Path()) {
		return nil, nil, nil, nil, false
	}
	if callee.Pkg != p.goPkg || len(callee.Blocks) == 0 || len(callee.FreeVars) > 0 {
		return nil, nil, nil, nil, false
	}
	if callee.Signature == nil || callee.Signature.Recv() != nil || callee.Signature.Variadic() {
		return nil, nil, nil, nil, false
	}
	if len(call.Args) != len(callee.Params) {
		return nil, nil, nil, nil, false
	}
	if callee.Recover != nil || isCgoExternSymbol(callee) || callee.Name() == "init" || strings.HasPrefix(callee.Name(), "init$") {
		return nil, nil, nil, nil, false
	}
	if p.funcKind(callee) != fnNormal {
		return nil, nil, nil, nil, false
	}
	_, _, ftype := p.funcName(callee)
	if ftype != goFunc || !p.coroV2FuncIsAsync(callee) || p.functionUsesRecover(callee) {
		return nil, nil, nil, nil, false
	}

	live = corov2.LiveBlocks(callee)
	liveBlks, liveInstrs := 0, 0
	for _, blk := range callee.Blocks {
		if !live[blk.Index] {
			continue
		}
		liveBlks++
		for _, ins := range blk.Instrs {
			if _, isDbg := ins.(*ssa.DebugRef); !isDbg {
				liveInstrs++
			}
		}
	}
	if liveBlks > 8 || liveInstrs > 48 {
		return nil, nil, nil, nil, false
	}

	for i, arg := range call.Args {
		param := callee.Params[i]
		canBind := false
		if argFn, isFn := arg.(*ssa.Function); isFn && argFn != nil && len(argFn.FreeVars) == 0 {
			if _, _, argFType := p.funcName(argFn); argFType == goFunc && p.funcKind(argFn) == fnNormal && !p.coroV2FuncIsAsync(argFn) {
				if _, isSig := param.Type().Underlying().(*types.Signature); isSig &&
					types.Identical(p.patchType(argFn.Signature), p.patchType(param.Type().Underlying())) &&
					coroV2ParamCallOnly(param) {
					if bound == nil {
						bound = make(map[*ssa.Parameter]*ssa.Function, 1)
					}
					bound[param] = argFn
					boundIdx = append(boundIdx, i)
					canBind = true
				}
			}
		}
		if !canBind {
			keepIdx = append(keepIdx, i)
		}
	}
	if len(bound) == 0 {
		return nil, nil, nil, nil, false
	}
	if p.coroV2Analyzer.MaySuspendWithStaticParams(callee, bound) {
		return nil, nil, nil, nil, false
	}
	return bound, boundIdx, keepIdx, live, true
}

func (p *context) coroV2CanSpecializePlainCall(callee *ssa.Function, call *ssa.CallCommon) bool {
	_, _, _, _, ok := p.coroV2SpecializePlainPlan(callee, call)
	return ok
}

// coroV2TrySpecializePlainCall gets or emits a deduplicated internal Plain
// specialization of callee with static Plain function parameters bound to their
// concrete targets, returning the specialized function and remaining arg indices.
func (p *context) coroV2TrySpecializePlainCall(callee *ssa.Function, call *ssa.CallCommon) (llssa.Function, []int, bool) {
	bound, boundIdx, keepIdx, live, ok := p.coroV2SpecializePlainPlan(callee, call)
	if !ok {
		return nil, nil, false
	}
	pkgTypes, calleeName, _ := p.funcName(callee)
	var key strings.Builder
	key.WriteString(calleeName)
	key.WriteString("$corov2spec")
	for _, idx := range boundIdx {
		_, targetName, _ := p.funcName(bound[callee.Params[idx]])
		key.WriteString("$p")
		key.WriteString(strconv.Itoa(idx))
		key.WriteByte('=')
		key.WriteString(targetName)
	}
	specName := key.String()
	if p.coroV2SpecFuncs == nil {
		p.coroV2SpecFuncs = make(map[string]llssa.Function, 4)
	}
	if existing, exists := p.coroV2SpecFuncs[specName]; exists {
		return existing, keepIdx, true
	}

	origSig := p.patchType(callee.Signature).(*types.Signature)
	keptVars := make([]*types.Var, len(keepIdx))
	paramIdxMap := make(map[*ssa.Parameter]int, len(keepIdx))
	for newIdx, oldIdx := range keepIdx {
		param := callee.Params[oldIdx]
		keptVars[newIdx] = types.NewParam(param.Pos(), nil, param.Name(), p.patchType(param.Type()))
		paramIdxMap[param] = newIdx
	}
	specSig := types.NewSignatureType(nil, nil, nil, types.NewTuple(keptVars...), origSig.Results(), false)

	specFn := p.pkg.NewFuncEx(specName, specSig, llssa.InGo, false, false)
	specFn.LLVMValue().SetLinkage(llvm.InternalLinkage)
	if disableInline || hasNoInlineDirective(callee) || needsRuntimeStackNoInline(pkgTypes, callee) || p.needsPCLineNoInline(callee) {
		specFn.Inline(llssa.NoInline)
	}
	specFn.MakeBlocks(len(callee.Blocks))
	if p.prog.FuncInfoMetadataEnabled() {
		goName := calleeName
		if pkgTypes != nil {
			goName = funcName(pkgTypes, callee, false)
		}
		pos := p.funcInfoPosition(callee)
		p.pkg.EmitFuncInfo(specFn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
	}
	p.coroV2SpecFuncs[specName] = specFn

	savedState := p.state
	p.inits = append(p.inits, func() {
		oldFn, oldGoFn := p.fn, p.goFn
		oldMethodNil, oldRecvNil := p.methodNilDerefChecks, p.recvNilDerefChecks
		oldCallerMark := p.callerFrameMark
		oldLocality := p.locality.function
		oldRecoverSlots, oldImplicitDefers := p.recoverSlots, p.implicitDeferResults
		oldGCRoots, oldGCClosRoot := p.gcRoots, p.gcClosureRoot
		oldSafeEntry, oldSafepoints := p.safepointEntry, p.safepoints
		oldCoroV2, oldCoroV2Live := p.coroV2, p.coroV2LiveBlocks
		oldSpecMap, oldSpecIdx := p.coroV2SpecParamMap, p.coroV2SpecParamIdx
		oldDebug, oldDebugSyms := p.options.Debug, p.options.DebugSymbols
		oldDIVars, oldAllocVars := p.debugDIVars, p.debugAllocVars
		oldBvals, oldPhis, oldBlkInfos := p.bvals, p.phis, p.blkInfos
		oldReadonlyCaptured := p.readonlyCaptured
		oldStaticVarargs, oldStaticVarargsSkip := p.coroV2StaticVarargs, p.coroV2StaticVarargsSkip
		oldState := p.state
		defer func() {
			p.fn, p.goFn = oldFn, oldGoFn
			p.methodNilDerefChecks, p.recvNilDerefChecks = oldMethodNil, oldRecvNil
			p.callerFrameMark = oldCallerMark
			p.locality.function = oldLocality
			p.recoverSlots, p.implicitDeferResults = oldRecoverSlots, oldImplicitDefers
			p.gcRoots, p.gcClosureRoot = oldGCRoots, oldGCClosRoot
			p.safepointEntry, p.safepoints = oldSafeEntry, oldSafepoints
			p.coroV2, p.coroV2LiveBlocks = oldCoroV2, oldCoroV2Live
			p.coroV2SpecParamMap, p.coroV2SpecParamIdx = oldSpecMap, oldSpecIdx
			p.options.Debug, p.options.DebugSymbols = oldDebug, oldDebugSyms
			p.debugDIVars, p.debugAllocVars = oldDIVars, oldAllocVars
			p.bvals, p.phis, p.blkInfos = oldBvals, oldPhis, oldBlkInfos
			p.readonlyCaptured = oldReadonlyCaptured
			p.coroV2StaticVarargs, p.coroV2StaticVarargsSkip = oldStaticVarargs, oldStaticVarargsSkip
			p.state = oldState
		}()

		p.fn = specFn
		p.goFn = callee
		p.coroV2 = nil
		p.coroV2LiveBlocks = live
		p.coroV2SpecParamMap = bound
		p.coroV2SpecParamIdx = paramIdxMap
		p.options.Debug = false
		p.options.DebugSymbols = false
		p.debugDIVars = nil
		p.debugAllocVars = nil
		p.callerFrameMark = llssa.Nil
		p.locality.function = localityFunction{}
		p.state = savedState
		p.recoverSlots = nil
		p.phis = nil
		p.prepareExportedLocalContext(callee)
		p.bvals = make(map[ssa.Value]llssa.Expr)
		p.readonlyCaptured = nil
		p.coroV2StaticVarargs = nil
		p.coroV2StaticVarargsSkip = nil
		p.methodNilDerefChecks, p.recvNilDerefChecks = collectMethodNilDerefChecks(callee, p.options.ReceiverNilChecks)
		p.prepareCooperativeSafepoints(callee, false)
		p.prepareGCRoots(callee, false)

		b := specFn.NewBuilder()
		p.initGCRoots(b, callee)
		off := make([]int, len(callee.Blocks))
		for i, block := range callee.Blocks {
			off[i] = p.compilePhis(b, block)
		}
		p.blkInfos = blocks.Infos(callee.Blocks)
		for i := 0; i >= 0; i = p.blkInfos[i].Next {
			p.compileBlock(b, callee.Blocks[i], off[i], false)
		}
		for _, phi := range p.phis {
			phi()
		}
		b.EndBuild()
	})
	return specFn, keepIdx, true
}

// coroV2TryEmitAvailableExternally emits a small cross-package Plain callee's
// body into the current LLVM module with AvailableExternallyLinkage and
// inlinehint so LLVM can inline hot cross-package helpers (e.g. jsonwire,
// jsonflags, reflect.Value, httpguts, internal/abi) just like Go's cmd/compile,
// while discarding any uninlined copies before code generation.
func (p *context) coroV2TryEmitAvailableExternally(fn *ssa.Function, aFn llssa.Function) {
	if !p.coroV2Enabled() || disableInline || fn == nil || aFn == nil || aFn.HasBody() {
		return
	}
	if p.coroV2AvailExtDepth >= 3 || fn.Pkg == nil || fn.Pkg == p.goPkg || fn.Pkg.Pkg == nil {
		return
	}
	if p.pkg != nil && corov2.IsRuntimeCorePkg(p.pkg.Path()) {
		return
	}
	declName := aFn.Name()
	if p.coroV2AvailExtDone != nil && p.coroV2AvailExtDone[declName] {
		return
	}
	if p.coroV2AvailExtDone == nil {
		p.coroV2AvailExtDone = make(map[string]bool, 32)
	}
	p.coroV2AvailExtDone[declName] = true

	if !aFn.LLVMValue().IsDeclaration() {
		return
	}
	resolved, live, tinyAcyclic := p.coroV2CanEmitAvailableExternally(fn)
	if resolved == nil {
		return
	}

	aFn.MakeBlocks(len(resolved.Blocks))
	llFn := aFn.LLVMValue()
	llFn.SetLinkage(llvm.AvailableExternallyLinkage)
	if tinyAcyclic {
		llFn.AddFunctionAttr(p.prog.LLVMContext().CreateEnumAttribute(llvm.AttributeKindID("alwaysinline"), 0))
	} else {
		llFn.AddFunctionAttr(p.prog.LLVMContext().CreateEnumAttribute(llvm.AttributeKindID("inlinehint"), 0))
	}

	depth := p.coroV2AvailExtDepth + 1
	p.inits = append(p.inits, func() {
		oldFn, oldGoFn := p.fn, p.goFn
		oldMethodNil, oldRecvNil := p.methodNilDerefChecks, p.recvNilDerefChecks
		oldCallerMark := p.callerFrameMark
		oldLocality := p.locality.function
		oldRecoverSlots, oldImplicitDefers := p.recoverSlots, p.implicitDeferResults
		oldGCRoots, oldGCClosRoot := p.gcRoots, p.gcClosureRoot
		oldSafeEntry, oldSafepoints := p.safepointEntry, p.safepoints
		oldCoroV2, oldCoroV2Live := p.coroV2, p.coroV2LiveBlocks
		oldNonNil := p.coroV2NonNilChecked
		oldSpecMap, oldSpecIdx := p.coroV2SpecParamMap, p.coroV2SpecParamIdx
		oldDebug, oldDebugSyms := p.options.Debug, p.options.DebugSymbols
		oldDIVars, oldAllocVars := p.debugDIVars, p.debugAllocVars
		oldBvals, oldPhis, oldBlkInfos := p.bvals, p.phis, p.blkInfos
		oldReadonlyCaptured := p.readonlyCaptured
		oldStaticVarargs, oldStaticVarargsSkip := p.coroV2StaticVarargs, p.coroV2StaticVarargsSkip
		oldRewrites := p.rewrites
		oldStaticStores, oldStaticInstrs := p.staticInitStores, p.staticInitInstrs
		oldInAvailExt, oldDepth := p.coroV2InAvailExt, p.coroV2AvailExtDepth
		defer func() {
			p.fn, p.goFn = oldFn, oldGoFn
			p.methodNilDerefChecks, p.recvNilDerefChecks = oldMethodNil, oldRecvNil
			p.callerFrameMark = oldCallerMark
			p.locality.function = oldLocality
			p.recoverSlots, p.implicitDeferResults = oldRecoverSlots, oldImplicitDefers
			p.gcRoots, p.gcClosureRoot = oldGCRoots, oldGCClosRoot
			p.safepointEntry, p.safepoints = oldSafeEntry, oldSafepoints
			p.coroV2, p.coroV2LiveBlocks = oldCoroV2, oldCoroV2Live
			p.coroV2NonNilChecked = oldNonNil
			p.coroV2SpecParamMap, p.coroV2SpecParamIdx = oldSpecMap, oldSpecIdx
			p.options.Debug, p.options.DebugSymbols = oldDebug, oldDebugSyms
			p.debugDIVars, p.debugAllocVars = oldDIVars, oldAllocVars
			p.bvals, p.phis, p.blkInfos = oldBvals, oldPhis, oldBlkInfos
			p.readonlyCaptured = oldReadonlyCaptured
			p.coroV2StaticVarargs, p.coroV2StaticVarargsSkip = oldStaticVarargs, oldStaticVarargsSkip
			p.rewrites = oldRewrites
			p.staticInitStores, p.staticInitInstrs = oldStaticStores, oldStaticInstrs
			p.coroV2InAvailExt, p.coroV2AvailExtDepth = oldInAvailExt, oldDepth
		}()

		p.fn = aFn
		p.goFn = resolved
		p.coroV2 = nil
		p.coroV2LiveBlocks = live
		p.coroV2NonNilChecked = nil
		p.coroV2SpecParamMap = nil
		p.coroV2SpecParamIdx = nil
		p.coroV2InAvailExt = true
		p.coroV2AvailExtDepth = depth
		p.options.Debug = false
		p.options.DebugSymbols = false
		p.debugDIVars = nil
		p.debugAllocVars = nil
		p.callerFrameMark = llssa.Nil
		p.locality.function = localityFunction{}
		p.recoverSlots = nil
		p.implicitDeferResults = nil
		p.rewrites = nil
		p.staticInitStores = nil
		p.staticInitInstrs = nil
		p.phis = nil
		p.bvals = make(map[ssa.Value]llssa.Expr)
		p.readonlyCaptured = nil
		p.coroV2StaticVarargs = nil
		p.coroV2StaticVarargsSkip = nil
		p.methodNilDerefChecks, p.recvNilDerefChecks = collectMethodNilDerefChecks(resolved, p.options.ReceiverNilChecks)
		p.prepareCooperativeSafepoints(resolved, false)
		p.prepareGCRoots(resolved, false)

		b := aFn.NewBuilder()
		p.initGCRoots(b, resolved)
		off := make([]int, len(resolved.Blocks))
		for i, block := range resolved.Blocks {
			off[i] = p.compilePhis(b, block)
		}
		p.blkInfos = blocks.Infos(resolved.Blocks)
		for i := 0; i >= 0; i = p.blkInfos[i].Next {
			p.compileBlock(b, resolved.Blocks[i], off[i], false)
		}
		for _, phi := range p.phis {
			phi()
		}
		b.EndBuild()
	})
}

func (p *context) coroV2CanEmitAvailableExternally(fn *ssa.Function) (*ssa.Function, []bool, bool) {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return nil, nil, false
	}
	pkgPath := llssa.PathOf(fn.Pkg.Pkg)
	if (corov2.IsRuntimeCorePkg(pkgPath) && pkgPath != "github.com/xgo-dev/llgo/runtime/abi") ||
		pkgPath == "unsafe" || pkgPath == "C" || pkgPath == "runtime/cgo" ||
		pkgPath == "runtime" || pkgPath == "syscall" ||
		strings.HasPrefix(pkgPath, "internal/syscall/") {
		return nil, nil, false
	}
	if p.needsLinkOnce(fn) {
		return nil, nil, false
	}
	resolved := fn
	if patch, ok := p.patches[pkgPath]; ok && patch.Alt != nil && patch.Alt != fn.Pkg {
		resolved = resolveCoroV2InPatchedPkg(fn.Prog, patch, fn)
		if resolved == nil {
			return nil, nil, false
		}
	}
	if resolved.Pkg == nil || resolved.Pkg.Pkg == nil || len(resolved.Blocks) == 0 {
		return nil, nil, false
	}
	if len(resolved.FreeVars) > 0 || len(resolved.AnonFuncs) > 0 || resolved.Synthetic != "" || resolved.Parent() != nil {
		return nil, nil, false
	}
	if resolved.Recover != nil || isCgoExternSymbol(resolved) || resolved.Name() == "init" || strings.HasPrefix(resolved.Name(), "init$") {
		return nil, nil, false
	}
	if p.needsLinkOnce(resolved) || p.funcKind(resolved) != fnNormal {
		return nil, nil, false
	}
	pkgTypes, _, ftype := p.funcName(resolved)
	if ftype != goFunc || p.coroV2FuncIsAsync(resolved) {
		return nil, nil, false
	}
	if hasNoInlineDirective(resolved) || needsRuntimeStackNoInline(pkgTypes, resolved) || p.needsPCLineNoInline(resolved) {
		return nil, nil, false
	}
	if decl, ok := resolved.Syntax().(*ast.FuncDecl); ok {
		fullName, _ := astFuncName(llssa.PathOf(pkgTypes), decl)
		if p.prog.HasClosureEnvDirective(p.goProg.Fset, fullName, decl.Pos()) {
			return nil, nil, false
		}
	}
	if p.prog != nil {
		orgName := funcName(resolved.Pkg.Pkg, resolved, false)
		if target, ok := p.prog.Linkname(orgName); ok && target != orgName {
			return nil, nil, false
		}
		if p.prog.HasLinknameTarget(orgName) {
			return nil, nil, false
		}
		if fn != resolved {
			fnOrg := funcName(fn.Pkg.Pkg, fn, false)
			if target, ok := p.prog.Linkname(fnOrg); ok && target != fnOrg {
				return nil, nil, false
			}
			if p.prog.HasLinknameTarget(fnOrg) {
				return nil, nil, false
			}
		}
	}
	if !types.Identical(p.patchType(resolved.Signature), p.patchType(fn.Signature)) {
		return nil, nil, false
	}

	isSafeAvailExtIntrinsic := func(cf int) bool {
		switch cf {
		case llgoAtomicLoad, llgoAtomicStore, llgoAtomicCmpXchg,
			llgoAtomicXchg, llgoAtomicAdd, llgoAtomicSub,
			llgoAtomicAnd, llgoAtomicNand, llgoAtomicOr, llgoAtomicXor,
			llgoAtomicMax, llgoAtomicMin, llgoAtomicUMax, llgoAtomicUMin,
			llgoAtomicCmpXchgOK, llgoAtomicAddReturnNew,
			llgoStringData, llgoString, llgoAdvance, llgoIndex:
			return true
		}
		return false
	}

	live := corov2.LiveBlocks(resolved)
	liveBlks, liveInstrs := 0, 0
	hasBackEdge := false
	var ops []*ssa.Value
	for _, blk := range resolved.Blocks {
		if !live[blk.Index] {
			continue
		}
		liveBlks++
		if liveBlks > 32 {
			return nil, nil, false
		}
		for _, succ := range blk.Succs {
			if live[succ.Index] && succ.Dominates(blk) {
				hasBackEdge = true
			}
		}
		for _, ins := range blk.Instrs {
			if _, isDbg := ins.(*ssa.DebugRef); isDbg {
				continue
			}
			liveInstrs++
			if liveInstrs > 170 {
				return nil, nil, false
			}
			switch iv := ins.(type) {
			case *ssa.Defer, *ssa.Go, *ssa.Send, *ssa.Select, *ssa.MakeClosure, *ssa.RunDefers:
				return nil, nil, false
			case *ssa.Call:
				if iv.Call.IsInvoke() {
					return nil, nil, false
				}
				switch cv := iv.Call.Value.(type) {
				case *ssa.Builtin:
					if cv.Name() == "recover" || cv.Name() == "ssa:deferstack" {
						return nil, nil, false
					}
				case *ssa.Function:
					if cv.Pkg == nil || cv.Pkg.Pkg == nil {
						return nil, nil, false
					}
					cp := llssa.PathOf(cv.Pkg.Pkg)
					if cp == "runtime" || cp == "unsafe" || cp == "C" {
						return nil, nil, false
					}
					_, _, cf := p.funcName(cv)
					if isSafeAvailExtIntrinsic(cf) {
						break
					}
					if cf != goFunc || len(cv.FreeVars) > 0 || isCgoExternSymbol(cv) || p.funcKind(cv) != fnNormal || p.coroV2FuncIsAsync(cv) {
						return nil, nil, false
					}
				default:
					return nil, nil, false
				}
			}
			ops = ins.Operands(ops[:0])
			for _, opPtr := range ops {
				if opPtr == nil || *opPtr == nil {
					continue
				}
				switch op := (*opPtr).(type) {
				case *ssa.Global:
					if isCgoVar(op.Name()) || op.Pkg == nil || op.Pkg.Pkg == nil {
						return nil, nil, false
					}
					_, vt, _ := p.varName(p.ensureLoaded(op.Pkg.Pkg), op)
					if vt != goVar {
						return nil, nil, false
					}
				case *ssa.Function:
					if call, ok := ins.(*ssa.Call); !ok || call.Call.Value != op {
						return nil, nil, false
					}
				}
			}
		}
	}
	if liveBlks == 0 {
		return nil, nil, false
	}
	tinyAcyclic := !hasBackEdge && liveBlks <= 20 && liveInstrs <= 64
	return resolved, live, tinyAcyclic
}

// coroV2OSRFastWrapperPlan identifies Async functions in IsLeafLoopPlainPkg
// whose pure prefix from Blocks[0] reaches at least one Return and overlaps
// with blocks reachable from non-pure slowEntries (e.g. loop headers or post-if
// merges such as internal/poll.(*fdMutex).rwlock, encoding/json/jsontext.PeekKind,
// consumeObject, consumeValue, ReadValue, and jsonopts.(*Struct).Join).
//
// The fast wrapper (fn$async) executes the pure fastBlks DAG/loops on the native
// stack with zero coroutine allocation, and performs On-Stack Replacement (OSR)
// by tail-calling a cold coroutine companion (fn$async.osr) only when execution
// reaches a non-pure slowEntry.
func (p *context) coroV2OSRFastWrapperPlan(f *ssa.Function, noTailCalls bool) *coroV2OSRPlan {
	if f == nil || len(f.Blocks) <= 1 || len(f.Blocks) > 260 {
		return nil
	}
	if f.Name() == "init" || strings.HasPrefix(f.Name(), "init$") {
		return nil
	}
	if p.pkg != nil && p.pkg.Path() == "main" && f.Name() == "main" {
		return nil
	}
	if p.functionUsesRecover(f) {
		return nil
	}
	hasDefer := funcHasDefer(f)
	if !hasDefer && f.Recover != nil {
		return nil
	}
	pkgPath := ""
	if f.Pkg != nil && f.Pkg.Pkg != nil {
		pkgPath = llssa.PathOf(f.Pkg.Pkg)
	} else if p.pkg != nil {
		pkgPath = p.pkg.Path()
	}
	allowPureFastLoops := corov2.IsLeafLoopPlainPkg(pkgPath)
	allowStdlibOSR := allowPureFastLoops || pkgPath == "io"
	if !allowStdlibOSR && len(f.Blocks) > 48 {
		return nil
	}
	if hasDefer && !allowPureFastLoops {
		return nil
	}
	if _, _, _, ok := p.coroV2TailOnlyCalls(f); ok {
		return nil
	}

	live := corov2.LiveBlocks(f)
	n := len(f.Blocks)
	fRes := p.patchType(f.Signature).(*types.Signature).Results()

	// If f has a defer, allow OSR only when f has exactly ONE non-loop static
	// Plain *ssa.Defer whose RunDefers sites are either dominated by the defer
	// block or unreachable from it. Blocks after the defer are kept in fastBlks
	// only if provably non-panicking; any panicking/suspending block becomes a
	// slowEntry where osrFn pushes the defer before entering the slow block.
	var (
		plainDefer      *ssa.Defer
		plainDeferBlk   *ssa.BasicBlock
		plainDeferAsync bool
		plainDeferSig   *types.Signature
		afterDefer      []bool
		nonNilAtDefer   map[ssa.Value]bool
	)
	if hasDefer {
		for _, blk := range f.Blocks {
			if !live[blk.Index] {
				continue
			}
			for _, ins := range blk.Instrs {
				d, ok := ins.(*ssa.Defer)
				if !ok {
					continue
				}
				if plainDefer != nil || d.DeferStack != nil || d.Call.IsInvoke() || isBlockInLoop(blk) {
					return nil
				}
				cv, ok := d.Call.Value.(*ssa.Function)
				if !ok || cv == nil {
					return nil
				}
				_, _, ftype := p.funcName(cv)
				if ftype != goFunc {
					return nil
				}
				dAsync := p.coroV2FuncIsAsync(cv)
				if dAsync {
					if !p.coroV2Analyzer.IsProvenAcyclicCall(f, cv) && !p.coroV2Analyzer.IsProvenStaticAcyclicCall(f, cv) {
						return nil
					}
					dSig := p.patchType(cv.Signature).(*types.Signature)
					dRetTy := p.prog.RetType(dSig)
					if dRetTy != p.prog.Void() && p.prog.SizeOf(dRetTy) > 64 {
						return nil
					}
					plainDeferSig = dSig
				}
				plainDefer = d
				plainDeferBlk = blk
				plainDeferAsync = dAsync
			}
		}
		if plainDefer == nil {
			return nil
		}
		afterDefer = make([]bool, n)
		afterDefer[plainDeferBlk.Index] = true
		dq := []*ssa.BasicBlock{plainDeferBlk}
		for len(dq) > 0 {
			cur := dq[0]
			dq = dq[1:]
			for _, s := range cur.Succs {
				if live[s.Index] && corov2.LiveEdge(cur, s) && !afterDefer[s.Index] {
					afterDefer[s.Index] = true
					dq = append(dq, s)
				}
			}
		}
		for _, blk := range f.Blocks {
			if !live[blk.Index] {
				continue
			}
			for idx, ins := range blk.Instrs {
				if _, ok := ins.(*ssa.RunDefers); ok {
					if afterDefer[blk.Index] && !plainDeferBlk.Dominates(blk) {
						return nil
					}
					if plainDeferAsync && plainDeferBlk.Dominates(blk) {
						// Verify every instruction after RunDefers in blk is a pure
						// local-alloca load or the terminating Return so async defer
						// suspension can write return values before tail-calling osrFn.
						sawRet := false
						for _, tail := range blk.Instrs[idx+1:] {
							switch t := tail.(type) {
							case *ssa.DebugRef:
							case *ssa.UnOp:
								if t.Op != token.MUL {
									return nil
								}
								if al, ok := t.X.(*ssa.Alloc); !ok || al.Heap {
									return nil
								}
							case *ssa.Return:
								if sawRet {
									return nil
								}
								sawRet = true
							default:
								return nil
							}
						}
						if !sawRet {
							return nil
						}
					}
				}
			}
		}
		nonNilAtDefer = corov2.CollectNonNilPtrsBeforeDefer(f, plainDefer, live)
	}
	isSpecialRuntime := func(cv *ssa.Function) bool {
		if cv == nil || cv.Pkg == nil || cv.Pkg.Pkg == nil {
			return false
		}
		switch cv.Pkg.Pkg.Path() {
		case "runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime",
			"github.com/xgo-dev/llgo/runtime/internal/runtime":
			switch cv.Name() {
			case "Gosched", "coroV2Suspend", "Goexit":
				return true
			}
		case "time", "github.com/xgo-dev/llgo/runtime/internal/lib/time":
			if cv.Name() == "Sleep" {
				return true
			}
		case "internal/poll":
			if cv.Name() == "runtime_corov2_pollSuspend" || cv.Name() == "runtime_corov2_pollWaitStart" {
				return true
			}
		}
		return false
	}
	argUsesLocalAlloca := func(val ssa.Value) bool {
		seen := map[ssa.Value]bool{}
		work := []ssa.Value{val}
		for len(work) > 0 {
			cur := work[len(work)-1]
			work = work[:len(work)-1]
			if cur == nil || seen[cur] {
				continue
			}
			seen[cur] = true
			switch x := cur.(type) {
			case *ssa.Alloc:
				if !x.Heap {
					return true
				}
			case *ssa.FieldAddr:
				work = append(work, x.X)
			case *ssa.IndexAddr:
				work = append(work, x.X)
			case *ssa.Slice:
				work = append(work, x.X)
			case *ssa.Convert:
				work = append(work, x.X)
			case *ssa.ChangeType:
				work = append(work, x.X)
			case *ssa.Phi:
				work = append(work, x.Edges...)
			}
		}
		return false
	}

	if plainDefer != nil {
		for _, arg := range plainDefer.Call.Args {
			if argUsesLocalAlloca(arg) {
				return nil
			}
		}
	}

	isLenOf := func(v, x ssa.Value) bool {
		c, ok := v.(*ssa.Call)
		if !ok || c.Call.IsInvoke() || len(c.Call.Args) != 1 || c.Call.Args[0] != x {
			return false
		}
		bi, ok := c.Call.Value.(*ssa.Builtin)
		return ok && bi.Name() == "len"
	}
	isNonNegIntConst := func(v ssa.Value) (int64, bool) {
		c, ok := v.(*ssa.Const)
		if !ok || c.Value == nil {
			return 0, false
		}
		n, ok := constant.Int64Val(c.Value)
		return n, ok && n >= 0
	}
	// domEdgeCond checks whether every path to blk goes through an If condition
	// matching pred(cond, takenTrue).
	hasDomIf := func(blk *ssa.BasicBlock, pred func(cond *ssa.BinOp, takenTrue bool) bool) bool {
		cur := blk
		for cur != nil && len(cur.Preds) == 1 {
			pr := cur.Preds[0]
			if len(pr.Instrs) > 0 {
				if ifi, ok := pr.Instrs[len(pr.Instrs)-1].(*ssa.If); ok && len(pr.Succs) == 2 {
					if bin, ok := ifi.Cond.(*ssa.BinOp); ok {
						if pr.Succs[0] == cur && pred(bin, true) {
							return true
						}
						if pr.Succs[1] == cur && pred(bin, false) {
							return true
						}
					}
				}
			}
			cur = pr
		}
		return false
	}
	isSafeAfterDeferSlice := func(sl *ssa.Slice) bool {
		if sl == nil || sl.Max != nil {
			return false
		}
		if _, isSlice := sl.X.Type().Underlying().(*types.Slice); !isSlice {
			return false
		}
		// Pattern 1: p[:C] where C >= 0 and guarded by len(p) > C or len(p) >= C.
		if sl.Low == nil && sl.High != nil {
			if cVal, ok := isNonNegIntConst(sl.High); ok {
				if hasDomIf(sl.Block(), func(bin *ssa.BinOp, takenTrue bool) bool {
					if !takenTrue {
						return false
					}
					if (bin.Op == token.GTR || bin.Op == token.GEQ) && isLenOf(bin.X, sl.X) {
						if k, ok := isNonNegIntConst(bin.Y); ok && k >= cVal {
							return true
						}
					}
					return false
				}) {
					return true
				}
			}
		}
		// Pattern 2: p[low:high] where high is len(p) or Phi(len(p), low+C guarded by len(p)-low > C),
		// and low is a loop Phi initialized to 0 whose step only adds n with 0 < n <= high-low.
		if sl.Low != nil && sl.High != nil {
			// Verify high <= len(p) and (if high == low+C) low <= high.
			highOK := false
			if isLenOf(sl.High, sl.X) {
				highOK = true
			} else if hPhi, ok := sl.High.(*ssa.Phi); ok {
				highOK = true
				for i, edge := range hPhi.Edges {
					if isLenOf(edge, sl.X) {
						continue
					}
					add, ok := edge.(*ssa.BinOp)
					if !ok || add.Op != token.ADD || add.X != sl.Low {
						highOK = false
						break
					}
					cVal, ok := isNonNegIntConst(add.Y)
					if !ok {
						highOK = false
						break
					}
					predBlk := hPhi.Block().Preds[i]
					guarded := hasDomIf(predBlk, func(bin *ssa.BinOp, takenTrue bool) bool {
						if !takenTrue || (bin.Op != token.GTR && bin.Op != token.GEQ) {
							return false
						}
						sub, ok := bin.X.(*ssa.BinOp)
						if !ok || sub.Op != token.SUB || !isLenOf(sub.X, sl.X) || sub.Y != sl.Low {
							return false
						}
						k, ok := isNonNegIntConst(bin.Y)
						return ok && k >= cVal
					})
					if !guarded {
						highOK = false
						break
					}
				}
			}
			if !highOK {
				return false
			}
			// Verify 0 <= low <= high inductively.
			lowPhi, ok := sl.Low.(*ssa.Phi)
			if !ok {
				if c, ok := isNonNegIntConst(sl.Low); ok && c == 0 {
					return true
				}
				return false
			}
			var checkLowVal func(v ssa.Value, depth int) bool
			checkLowVal = func(v ssa.Value, depth int) bool {
				if depth > 3 {
					return false
				}
				if v == lowPhi {
					return true
				}
				if c, ok := isNonNegIntConst(v); ok && c == 0 {
					return true
				}
				if p2, ok := v.(*ssa.Phi); ok {
					for _, e := range p2.Edges {
						if !checkLowVal(e, depth+1) {
							return false
						}
					}
					return true
				}
				if add, ok := v.(*ssa.BinOp); ok && add.Op == token.ADD && add.X == lowPhi {
					step := add.Y
					// Require step > 0 and !(step > high - low) dominating add.Block().
					posOK := hasDomIf(add.Block(), func(bin *ssa.BinOp, takenTrue bool) bool {
						if !takenTrue || bin.Op != token.GTR || bin.X != step {
							return false
						}
						c, ok := isNonNegIntConst(bin.Y)
						return ok && c == 0
					})
					boundOK := hasDomIf(add.Block(), func(bin *ssa.BinOp, takenTrue bool) bool {
						if takenTrue || bin.Op != token.GTR || bin.X != step {
							return false
						}
						sub, ok := bin.Y.(*ssa.BinOp)
						return ok && sub.Op == token.SUB && sub.X == sl.High && sub.Y == lowPhi
					})
					return posOK && boundOK
				}
				return false
			}
			allLowOK := true
			for _, e := range lowPhi.Edges {
				if !checkLowVal(e, 0) {
					allLowOK = false
					break
				}
			}
			if allLowOK {
				return true
			}
		}
		return false
	}

	type osrSyncCand struct {
		call       *ssa.Call
		idx        int
		sig        *types.Signature
		inLoop     bool
		afterDefer bool
	}
	pure := make([]bool, n)
	candTailCalls := make([]*ssa.Call, n)
	candSyncCalls := make([][]osrSyncCand, n)
	candSyncRetOk := make([]bool, n)
	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		isPure := true
		inLoop := isBlockInLoop(blk)
		// A loop-contained syncCall block is allowed when it has no entry Phis
		// (a 1-bit didSync guard ensures at most 1 native-stack iteration, with
		// iteration 2+ OSR-tail-calling osrFn at blk).
		hasEntryPhi := len(blk.Instrs) > 0
		if hasEntryPhi {
			_, hasEntryPhi = blk.Instrs[0].(*ssa.Phi)
		}
		canSyncCand := false
		maxSyncPerBlk := 2
		if inLoop {
			canSyncCand = plainDefer == nil && blk != f.Blocks[0] && !hasEntryPhi
			maxSyncPerBlk = 1
		} else if plainDefer == nil || !plainDeferAsync {
			canSyncCand = true
		} else if blk == f.Blocks[0] && plainDeferBlk != f.Blocks[0] {
			canSyncCand = true
			maxSyncPerBlk = 1
		}
		inAfterDefer := plainDefer != nil && afterDefer[blk.Index]
		seenPlainDefer := inAfterDefer && blk != plainDeferBlk
		var blkSyncs []osrSyncCand
		var blkTail *ssa.Call
		for idx, ins := range blk.Instrs {
			if plainDefer != nil && ins == plainDefer {
				seenPlainDefer = true
				continue
			}
			if seenPlainDefer && plainDeferAsync {
				if _, isRD := ins.(*ssa.RunDefers); !isRD {
					if sl, isSl := ins.(*ssa.Slice); isSl {
						if !isSafeAfterDeferSlice(sl) {
							isPure = false
							canSyncCand = false
							break
						}
					} else if !corov2.IsProvablyNonPanickingInstr(ins, nonNilAtDefer, 0) {
						isPure = false
						canSyncCand = false
						break
					}
				}
			}
			switch iv := ins.(type) {
			case *ssa.Defer, *ssa.Go, *ssa.Send, *ssa.Select:
				isPure = false
				canSyncCand = false
			case *ssa.MakeClosure:
				if !allowPureFastLoops {
					isPure = false
					canSyncCand = false
				} else {
					for _, bind := range iv.Bindings {
						if argUsesLocalAlloca(bind) {
							isPure = false
							canSyncCand = false
							break
						}
					}
				}
			case *ssa.RunDefers:
				if plainDefer == nil {
					isPure = false
					canSyncCand = false
				}
			case *ssa.Panic:
				if seenPlainDefer && plainDeferAsync {
					isPure = false
				}
				canSyncCand = false
			case *ssa.UnOp:
				if iv.Op == token.ARROW {
					isPure = false
					canSyncCand = false
				}
			case *ssa.Call:
				var (
					isSusp    bool
					calleeSig *types.Signature
					directCV  *ssa.Function
				)
				if mthd := iv.Call.Method; mthd != nil {
					if p.reflectTypeMethodCheck(&iv.Call, mthd).Kind != 0 {
						isPure = false
						canSyncCand = false
						break
					}
					isSusp = true
					calleeSig = p.patchType(mthd.Type()).(*types.Signature)
				} else {
					if p.funcKind(iv.Call.Value) == fnIgnore {
						break
					}
					switch cv := iv.Call.Value.(type) {
					case *ssa.Builtin:
						if cv.Name() == "recover" || cv.Name() == "ssa:deferstack" {
							isPure = false
							canSyncCand = false
						}
					case *ssa.Function:
						if isSpecialRuntime(cv) {
							isPure = false
							canSyncCand = false
							break
						}
						_, _, ftype := p.funcName(cv)
						switch ftype {
						case llgoAlloca, llgoAllocaCStr, llgoAllocaCStrs, llgoSigsetjmp:
							isPure = false
							canSyncCand = false
						case goFunc:
							if p.coroV2FuncIsAsync(cv) && !p.coroV2CanSpecializePlainCall(cv, &iv.Call) {
								if cv.Pkg != nil && cv.Pkg.Pkg != nil && cv.Pkg.Pkg.Path() == "reflect" {
									isPure = false
									canSyncCand = false
									break
								}
								isSusp = true
								calleeSig = p.patchType(cv.Signature).(*types.Signature)
								directCV = cv
							}
						}
					default:
						if _, ok := iv.Call.Value.Type().Underlying().(*types.Signature); ok {
							if !p.type_(iv.Call.Value.Type(), llssa.InGo).IsFuncPtr() {
								isSusp = true
								calleeSig = p.patchType(iv.Call.Signature()).(*types.Signature)
							}
						}
					}
				}
				if !isSusp {
					break
				}
				// Check if this suspending call qualifies as a sync-fast call
				// candidate for OSR (direct proven-acyclic, stdlib interface
				// invoke, or stdlib closure/funcval call; return size <= 64 B,
				// no local alloca args).
				if canSyncCand {
					isValidTarget := false
					if len(blkSyncs) < maxSyncPerBlk {
						if directCV != nil {
							isValidTarget = p.coroV2Analyzer.IsProvenAcyclicCall(f, directCV) ||
								p.coroV2Analyzer.IsProvenStaticAcyclicCall(f, directCV)
						} else if allowStdlibOSR && !argUsesLocalAlloca(iv.Call.Value) {
							isValidTarget = true
						}
					}
					if !isValidTarget {
						canSyncCand = false
					} else {
						cRetTy := p.prog.RetType(calleeSig)
						if cRetTy != p.prog.Void() && p.prog.SizeOf(cRetTy) > 64 {
							canSyncCand = false
						} else {
							for _, arg := range iv.Call.Args {
								if argUsesLocalAlloca(arg) {
									canSyncCand = false
									break
								}
							}
							if canSyncCand {
								blkSyncs = append(blkSyncs, osrSyncCand{
									call:       iv,
									idx:        idx,
									sig:        calleeSig,
									inLoop:     inLoop,
									afterDefer: seenPlainDefer,
								})
							}
						}
					}
				}
				if blk == f.Blocks[0] || len(blk.Succs) != 0 || blkTail != nil {
					isPure = false
					continue
				}
				if iv.Call.IsInvoke() && argUsesLocalAlloca(iv.Call.Value) {
					isPure = false
					continue
				}
				for _, arg := range iv.Call.Args {
					if argUsesLocalAlloca(arg) {
						isPure = false
						break
					}
				}
				if !isPure {
					continue
				}
				var ret *ssa.Return
				extracts := map[*ssa.Extract]bool{}
				for _, tail := range blk.Instrs[idx+1:] {
					switch t := tail.(type) {
					case *ssa.DebugRef:
					case *ssa.Extract:
						if t.Tuple != iv {
							isPure = false
						} else {
							extracts[t] = true
						}
					case *ssa.Return:
						if ret != nil {
							isPure = false
						} else {
							ret = t
						}
					default:
						isPure = false
					}
					if !isPure {
						break
					}
				}
				if !isPure || ret == nil || len(ret.Results) != fRes.Len() {
					isPure = false
					continue
				}
				cRes := calleeSig.Results()
				if fRes.Len() == 0 {
					refs, ok := nonDebugReferrers(iv)
					if !ok {
						isPure = false
						continue
					}
					for _, r := range refs {
						ex, isEx := r.(*ssa.Extract)
						if !isEx || !extracts[ex] {
							isPure = false
							break
						}
						exRefs, exOK := nonDebugReferrers(ex)
						if !exOK || len(exRefs) != 0 {
							isPure = false
							break
						}
					}
				} else {
					if cRes.Len() != fRes.Len() {
						isPure = false
						continue
					}
					for k := 0; k < fRes.Len(); k++ {
						if !types.Identical(cRes.At(k).Type(), fRes.At(k).Type()) {
							isPure = false
							break
						}
					}
					if !isPure {
						continue
					}
					if len(ret.Results) == 1 {
						if ret.Results[0] != iv {
							isPure = false
							continue
						}
						refs, ok := nonDebugReferrers(iv)
						if !ok || len(refs) != 1 || refs[0] != ret {
							isPure = false
							continue
						}
					} else {
						for k, rv := range ret.Results {
							ex, ok := rv.(*ssa.Extract)
							if !ok || !extracts[ex] || ex.Index != k {
								isPure = false
								break
							}
							exRefs, exOK := nonDebugReferrers(ex)
							if !exOK || len(exRefs) != 1 || exRefs[0] != ret {
								isPure = false
								break
							}
						}
						if !isPure {
							continue
						}
						refs, ok := nonDebugReferrers(iv)
						if !ok || len(refs) != len(extracts) {
							isPure = false
							continue
						}
					}
				}
				if isPure {
					blkTail = iv
				}
			}
			if !isPure && !canSyncCand {
				break
			}
		}
		if isPure && blkTail != nil && noTailCalls {
			isPure = false
			if canSyncCand && len(blkSyncs) > 0 {
				candSyncRetOk[blk.Index] = true
			}
		}
		pure[blk.Index] = isPure
		if isPure {
			candTailCalls[blk.Index] = blkTail
		} else if canSyncCand && len(blkSyncs) > 0 {
			candSyncCalls[blk.Index] = blkSyncs
		}
	}
	var (
		syncCalls        []coroV2OSRSyncCall
		syncCallReenters bool
	)
	if !pure[0] {
		if len(candSyncCalls[0]) == 0 {
			return nil
		}
		// Allow sync-fast calls in Blocks[0] (e.g. fd.readLock(),
		// GetBufferedEncoder + marshalEncode, PeekKind) provided Blocks[0]'s
		// live successors have no entry Phis.
		for _, s := range f.Blocks[0].Succs {
			if live[s.Index] && corov2.LiveEdge(f.Blocks[0], s) && len(s.Instrs) > 0 {
				if _, isPhi := s.Instrs[0].(*ssa.Phi); isPhi {
					return nil
				}
			}
		}
		for _, sc0 := range candSyncCalls[0] {
			syncCalls = append(syncCalls, coroV2OSRSyncCall{
				call:       sc0.call,
				blk:        f.Blocks[0],
				idx:        sc0.idx,
				sig:        sc0.sig,
				afterDefer: sc0.afterDefer,
			})
		}
	}

	// BFS from Blocks[0] staying strictly inside pure blocks.
	fastBlks := make([]bool, n)
	fastBlks[0] = true
	q := []*ssa.BasicBlock{f.Blocks[0]}
	hasFastLoop := false
	hasFastTail := false
	for len(q) > 0 {
		cur := q[0]
		q = q[1:]
		if candTailCalls[cur.Index] != nil {
			hasFastTail = true
		}
		for _, succ := range cur.Succs {
			if !live[succ.Index] || !corov2.LiveEdge(cur, succ) {
				continue
			}
			if pure[succ.Index] {
				if succ.Dominates(cur) {
					hasFastLoop = true
				}
				if !fastBlks[succ.Index] {
					fastBlks[succ.Index] = true
					q = append(q, succ)
				}
			}
		}
	}
	// Require either a direct tail-call fast exit or a non-error fast return
	// so functions whose only fast return is an error check (e.g. ReadValue's
	// cached peekErr check) do not pay an extra OSR wrapper call on every hit.
	errType := types.Universe.Lookup("error").Type()
	isAllocMayHoldSuccessErr := func(al *ssa.Alloc, blks []bool) bool {
		if al == nil || al.Heap {
			return false
		}
		refs, ok := nonDebugReferrers(al)
		if !ok {
			return false
		}
		for _, r := range refs {
			st, ok := r.(*ssa.Store)
			if !ok || st.Addr != al || st.Block() == nil || !blks[st.Block().Index] {
				continue
			}
			if c, ok := st.Val.(*ssa.Const); ok && c.IsNil() {
				return true
			}
			if _, isCall := st.Val.(*ssa.Call); isCall {
				return true
			}
			if _, isEx := st.Val.(*ssa.Extract); isEx {
				return true
			}
		}
		return false
	}
	isBlockSuccessFastRet := func(blk *ssa.BasicBlock, blks []bool) bool {
		if candSyncRetOk[blk.Index] {
			return true
		}
		if len(blk.Instrs) == 0 || candTailCalls[blk.Index] != nil {
			return false
		}
		ret, isRet := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return)
		if !isRet {
			return false
		}
		if fRes == nil || fRes.Len() == 0 || !types.Identical(fRes.At(fRes.Len()-1).Type(), errType) {
			return true
		}
		v := ret.Results[len(ret.Results)-1]
		if c, ok := v.(*ssa.Const); ok && c.IsNil() {
			return true
		}
		if plainDefer != nil && plainDeferBlk.Dominates(blk) {
			if u, ok := v.(*ssa.UnOp); ok && u.Op == token.MUL {
				// Trace `*t_ret = val` stored earlier in the same return block.
				foundLocalStore := false
				for k := len(blk.Instrs) - 2; k >= 0; k-- {
					if st, ok := blk.Instrs[k].(*ssa.Store); ok && st.Addr == u.X {
						foundLocalStore = true
						if c, ok := st.Val.(*ssa.Const); ok && c.IsNil() {
							return true
						}
						if _, isCall := st.Val.(*ssa.Call); isCall {
							return true
						}
						if _, isEx := st.Val.(*ssa.Extract); isEx {
							return true
						}
						if u2, isMul := st.Val.(*ssa.UnOp); isMul && u2.Op == token.MUL {
							if al2, ok := u2.X.(*ssa.Alloc); ok && isAllocMayHoldSuccessErr(al2, blks) {
								return true
							}
						}
						break
					}
				}
				if !foundLocalStore {
					if al, ok := u.X.(*ssa.Alloc); ok && isAllocMayHoldSuccessErr(al, blks) {
						return true
					}
				}
			}
		}
		if phi, ok := v.(*ssa.Phi); ok {
			pb := phi.Block()
			for i, pred := range pb.Preds {
				if !blks[pred.Index] || !corov2.LiveEdge(pred, pb) {
					continue
				}
				if c, ok := phi.Edges[i].(*ssa.Const); ok && c.IsNil() {
					return true
				}
			}
		}
		return false
	}
	checkHasSuccessFastRet := func(blks []bool) bool {
		for _, blk := range f.Blocks {
			if blks[blk.Index] && isBlockSuccessFastRet(blk, blks) {
				return true
			}
		}
		return false
	}
	hasSuccessFastRet := checkHasSuccessFastRet(fastBlks)
	if plainDeferAsync && !hasSuccessFastRet && !hasFastTail {
		return nil
	}

	// Check whether fastBlks (excluding an optional excludedBlk) contains any cycle.
	hasCycleWithout := func(blks []bool, excluded *ssa.BasicBlock) bool {
		color := make([]uint8, n)
		var dfs func(*ssa.BasicBlock) bool
		dfs = func(b *ssa.BasicBlock) bool {
			color[b.Index] = 1
			for _, s := range b.Succs {
				if !live[s.Index] || !corov2.LiveEdge(b, s) || !blks[s.Index] || s == excluded {
					continue
				}
				if color[s.Index] == 1 {
					return true
				}
				if color[s.Index] == 0 && dfs(s) {
					return true
				}
			}
			color[b.Index] = 2
			return false
		}
		return dfs(f.Blocks[0])
	}

	// First, greedily expand fastBlks across up to 8 acyclic sync-call blocks
	// that can reach a success return or tail call (e.g. marshalEncode,
	// unmarshalDecode, CheckNextValue, context.WithDeadlineCause).
	const maxOSRSyncCalls = 8
	if !plainDeferAsync && len(syncCalls) < maxOSRSyncCalls {
		candAllowed := func(cands []osrSyncCand) bool {
			return len(cands) > 0 && !cands[0].inLoop
		}
		acycEligible := make([]bool, n)
		for _, blk := range f.Blocks {
			if !live[blk.Index] {
				continue
			}
			if pure[blk.Index] || candAllowed(candSyncCalls[blk.Index]) {
				acycEligible[blk.Index] = true
			}
		}
		reachesSuccess := make([]bool, n)
		for _, blk := range f.Blocks {
			if !acycEligible[blk.Index] {
				continue
			}
			if candTailCalls[blk.Index] != nil || isBlockSuccessFastRet(blk, acycEligible) {
				reachesSuccess[blk.Index] = true
			}
		}
		for changed := true; changed; {
			changed = false
			for _, blk := range f.Blocks {
				if !acycEligible[blk.Index] || reachesSuccess[blk.Index] {
					continue
				}
				for _, s := range blk.Succs {
					if live[s.Index] && corov2.LiveEdge(blk, s) && reachesSuccess[s.Index] {
						reachesSuccess[blk.Index] = true
						changed = true
						break
					}
				}
			}
		}
		for len(syncCalls) < maxOSRSyncCalls {
			var chosen *ssa.BasicBlock
			var chosenBlks []bool
			var chosenLoop, chosenTail bool
			for _, blk := range f.Blocks {
				if !fastBlks[blk.Index] {
					continue
				}
				for _, succ := range blk.Succs {
					if !live[succ.Index] || !corov2.LiveEdge(blk, succ) || fastBlks[succ.Index] {
						continue
					}
					cands := candSyncCalls[succ.Index]
					if !candAllowed(cands) || !reachesSuccess[succ.Index] {
						continue
					}
					if len(syncCalls)+len(cands) > maxOSRSyncCalls {
						continue
					}
					tryBlks := append([]bool(nil), fastBlks...)
					tryBlks[succ.Index] = true
					tryLoop, tryTail := hasFastLoop, hasFastTail
					tq := []*ssa.BasicBlock{succ}
					reentered := false
					for len(tq) > 0 {
						c := tq[0]
						tq = tq[1:]
						if candTailCalls[c.Index] != nil {
							tryTail = true
						}
						for _, s2 := range c.Succs {
							if !live[s2.Index] || !corov2.LiveEdge(c, s2) {
								continue
							}
							if s2 == succ {
								reentered = true
								continue
							}
							if pure[s2.Index] {
								if s2.Dominates(c) {
									tryLoop = true
								}
								if !tryBlks[s2.Index] {
									tryBlks[s2.Index] = true
									tq = append(tq, s2)
								}
							}
						}
					}
					if reentered {
						continue
					}
					if !allowPureFastLoops && hasCycleWithout(tryBlks, nil) {
						continue
					}
					if chosen == nil || succ.Index < chosen.Index {
						chosen = succ
						chosenBlks = tryBlks
						chosenLoop = tryLoop
						chosenTail = tryTail
					}
				}
			}
			if chosen == nil {
				break
			}
			for _, sc := range candSyncCalls[chosen.Index] {
				syncCalls = append(syncCalls, coroV2OSRSyncCall{
					call:       sc.call,
					blk:        chosen,
					idx:        sc.idx,
					sig:        sc.sig,
					afterDefer: sc.afterDefer,
				})
			}
			fastBlks = chosenBlks
			hasFastLoop = chosenLoop
			hasFastTail = chosenTail
		}
		hasSuccessFastRet = checkHasSuccessFastRet(fastBlks)
	}

	// If no acyclic syncCalls were added and plainDefer == nil, check if a
	// single loop-contained sync-fast call block (e.g. io.ReadAtLeast's r.Read)
	// reaches a success fast return.
	needSyncCall := !hasSuccessFastRet && !hasFastTail
	allowCompactLoopSync := allowPureFastLoops && len(f.Blocks) <= 12
	if allowStdlibOSR && len(syncCalls) == 0 && plainDefer == nil && (needSyncCall || (pkgPath == "io" && len(f.Blocks) <= 32) || allowCompactLoopSync) {
		var chosen *ssa.BasicBlock
		var chosenBlks []bool
		var chosenLoop, chosenTail, chosenReenters bool
		for _, blk := range f.Blocks {
			if !fastBlks[blk.Index] {
				continue
			}
			for _, succ := range blk.Succs {
				if !live[succ.Index] || !corov2.LiveEdge(blk, succ) || fastBlks[succ.Index] {
					continue
				}
				cands := candSyncCalls[succ.Index]
				if len(cands) != 1 || !cands[0].inLoop {
					continue
				}
				sc := cands[0]
				// Simulate extending fastBlks through succ + pure blocks reachable from succ.
				tryBlks := append([]bool(nil), fastBlks...)
				tryBlks[succ.Index] = true
				tryLoop, tryTail := hasFastLoop, hasFastTail
				tq := []*ssa.BasicBlock{succ}
				reentered := false
				for len(tq) > 0 {
					c := tq[0]
					tq = tq[1:]
					if candTailCalls[c.Index] != nil {
						tryTail = true
					}
					for _, s2 := range c.Succs {
						if !live[s2.Index] || !corov2.LiveEdge(c, s2) {
							continue
						}
						if s2 == succ {
							reentered = true
							continue
						}
						if pure[s2.Index] {
							if s2.Dominates(c) {
								tryLoop = true
							}
							if !tryBlks[s2.Index] {
								tryBlks[s2.Index] = true
								tq = append(tq, s2)
							}
						}
					}
				}
				if !reentered && sc.inLoop {
					rvis := make([]bool, n)
					rq := make([]*ssa.BasicBlock, 0, 8)
					for _, s2 := range succ.Succs {
						if live[s2.Index] && corov2.LiveEdge(succ, s2) && tryBlks[s2.Index] {
							if s2 == succ {
								reentered = true
								break
							}
							if !rvis[s2.Index] {
								rvis[s2.Index] = true
								rq = append(rq, s2)
							}
						}
					}
					for !reentered && len(rq) > 0 {
						c := rq[0]
						rq = rq[1:]
						for _, s2 := range c.Succs {
							if !live[s2.Index] || !corov2.LiveEdge(c, s2) || !tryBlks[s2.Index] {
								continue
							}
							if s2 == succ {
								reentered = true
								break
							}
							if !rvis[s2.Index] {
								rvis[s2.Index] = true
								rq = append(rq, s2)
							}
						}
					}
				}
				if !allowPureFastLoops && hasCycleWithout(tryBlks, succ) {
					continue
				}
				if !checkHasSuccessFastRet(tryBlks) && !tryTail {
					continue
				}
				if chosen != nil && chosen != succ {
					chosen = nil
					break
				}
				chosen = succ
				chosenBlks = tryBlks
				chosenLoop = tryLoop
				chosenTail = tryTail
				chosenReenters = reentered
			}
		}
		if chosen != nil {
			sc := candSyncCalls[chosen.Index][0]
			syncCalls = append(syncCalls, coroV2OSRSyncCall{
				call:       sc.call,
				blk:        chosen,
				idx:        sc.idx,
				sig:        sc.sig,
				afterDefer: sc.afterDefer,
			})
			syncCallReenters = chosenReenters
			fastBlks = chosenBlks
			hasFastLoop = chosenLoop
			hasFastTail = chosenTail
			hasSuccessFastRet = true
		}
	}
	if !hasSuccessFastRet && !hasFastTail {
		return nil
	}
	if !allowStdlibOSR && len(syncCalls) < 2 {
		return nil
	}
	var excludedCycleBlk *ssa.BasicBlock
	if syncCallReenters && len(syncCalls) == 1 {
		excludedCycleBlk = syncCalls[0].blk
	}
	if !allowPureFastLoops && (len(syncCalls) == 0 && hasFastLoop || hasCycleWithout(fastBlks, excludedCycleBlk)) {
		return nil
	}

	// Sort syncCalls deterministically by (blk.Index, idx) ascending and build
	// lookup maps.
	sort.Slice(syncCalls, func(i, j int) bool {
		if syncCalls[i].blk.Index != syncCalls[j].blk.Index {
			return syncCalls[i].blk.Index < syncCalls[j].blk.Index
		}
		return syncCalls[i].idx < syncCalls[j].idx
	})
	var syncCallMap map[*ssa.CallCommon]int
	var syncCallBlkMap map[*ssa.BasicBlock][]int
	b0FirstSyncIdx := -1
	if len(syncCalls) > 0 {
		syncCallMap = make(map[*ssa.CallCommon]int, len(syncCalls))
		syncCallBlkMap = make(map[*ssa.BasicBlock][]int, len(syncCalls))
		for k := range syncCalls {
			sc := syncCalls[k]
			syncCallMap[&sc.call.Call] = k
			syncCallBlkMap[sc.blk] = append(syncCallBlkMap[sc.blk], k)
			if sc.blk == f.Blocks[0] && b0FirstSyncIdx < 0 {
				b0FirstSyncIdx = k
			}
		}
	}

	// Collect non-fast slowEntries reachable directly from fastBlks.
	slowEntryID := make(map[*ssa.BasicBlock]int, 4)
	var slowEntries []*ssa.BasicBlock
	for _, blk := range f.Blocks {
		if !fastBlks[blk.Index] {
			continue
		}
		for _, succ := range blk.Succs {
			if !live[succ.Index] || !corov2.LiveEdge(blk, succ) || fastBlks[succ.Index] {
				continue
			}
			if _, seen := slowEntryID[succ]; seen {
				continue
			}
			if succ == f.Blocks[0] || succ == f.Recover {
				return nil
			}
			slowEntryID[succ] = len(slowEntries)
			slowEntries = append(slowEntries, succ)
			if len(slowEntries) > 24 {
				return nil
			}
		}
	}
	if syncCallReenters && len(syncCalls) == 1 {
		scBlk := syncCalls[0].blk
		if _, seen := slowEntryID[scBlk]; !seen {
			slowEntryID[scBlk] = len(slowEntries)
			slowEntries = append(slowEntries, scBlk)
		}
	}
	if plainDefer != nil {
		if !fastBlks[plainDeferBlk.Index] {
			return nil
		}
		// If the post-defer region contains a loop, require that at least one
		// in-loop block in fastBlks can exit the loop within fastBlks (i.e. has
		// a non-loop fast successor), so we don't wrap functions whose loop body
		// unconditionally suspends (e.g. js/wasm FD.Write calling ignoringEINTRIO$async).
		hasAfterLoop, hasFastLoopExit := false, false
		for _, blk := range f.Blocks {
			if live[blk.Index] && afterDefer[blk.Index] && isBlockInLoop(blk) {
				hasAfterLoop = true
				if fastBlks[blk.Index] {
					for _, s := range blk.Succs {
						if live[s.Index] && corov2.LiveEdge(blk, s) && fastBlks[s.Index] && !isBlockInLoop(s) {
							hasFastLoopExit = true
							break
						}
					}
					if hasFastLoopExit {
						break
					}
				}
			}
		}
		if hasAfterLoop && !hasFastLoopExit {
			return nil
		}
	}
	if len(slowEntries) == 0 && len(syncCalls) == 0 && !plainDeferAsync {
		return nil
	}

	// BFS from slowEntries (plus every syncCall block) along all live edges to find slowReach.
	slowReach := make([]bool, n)
	sq := make([]*ssa.BasicBlock, 0, len(slowEntries)+len(syncCalls))
	for _, se := range slowEntries {
		slowReach[se.Index] = true
		sq = append(sq, se)
	}
	for _, sc := range syncCalls {
		if !slowReach[sc.blk.Index] {
			slowReach[sc.blk.Index] = true
			sq = append(sq, sc.blk)
		}
	}
	for len(sq) > 0 {
		cur := sq[0]
		sq = sq[1:]
		for _, succ := range cur.Succs {
			if !live[succ.Index] || !corov2.LiveEdge(cur, succ) {
				continue
			}
			if !slowReach[succ.Index] {
				slowReach[succ.Index] = true
				sq = append(sq, succ)
			}
		}
	}
	if slowReach[0] {
		if b0FirstSyncIdx < 0 {
			return nil
		}
		for _, blk := range f.Blocks {
			if !slowReach[blk.Index] {
				continue
			}
			for _, s := range blk.Succs {
				if live[s.Index] && corov2.LiveEdge(blk, s) && s == f.Blocks[0] {
					return nil
				}
			}
		}
	}
	if plainDefer != nil && f.Recover != nil {
		slowReach[f.Recover.Index] = true
	}
	// If any syncCall block has entry Phis, ensure it is also reachable from at
	// least one slowReach predecessor so osrFn's Phi nodes have valid incoming edges.
	for scBlk := range syncCallBlkMap {
		if len(scBlk.Instrs) > 0 {
			if _, hasPhi := scBlk.Instrs[0].(*ssa.Phi); hasPhi {
				hasSlowPred := false
				for _, pred := range scBlk.Preds {
					if live[pred.Index] && corov2.LiveEdge(pred, scBlk) && slowReach[pred.Index] {
						hasSlowPred = true
						break
					}
				}
				if !hasSlowPred {
					return nil
				}
			}
		}
	}
	hasOverlap := false
	for i := 0; i < n; i++ {
		if fastBlks[i] && slowReach[i] {
			hasOverlap = true
			break
		}
	}
	if !hasOverlap && !hasFastLoop && len(syncCalls) == 0 && plainDefer == nil && len(f.FreeVars) == 0 {
		// Acyclic non-overlapping fast prefix on non-closures is already handled by FastWrapper / LazyEntry.
		return nil
	}

	// Compute fastBlks that can reach any slowEntry or syncCall block (reverse BFS).
	canReachSlow := make([]bool, n)
	var revQ []*ssa.BasicBlock
	for _, blk := range f.Blocks {
		if !fastBlks[blk.Index] {
			continue
		}
		if len(syncCallBlkMap[blk]) > 0 {
			canReachSlow[blk.Index] = true
			revQ = append(revQ, blk)
			continue
		}
		for _, s := range blk.Succs {
			if live[s.Index] && corov2.LiveEdge(blk, s) && !fastBlks[s.Index] {
				canReachSlow[blk.Index] = true
				revQ = append(revQ, blk)
				break
			}
		}
	}
	for len(revQ) > 0 {
		cur := revQ[0]
		revQ = revQ[1:]
		for _, pred := range cur.Preds {
			if fastBlks[pred.Index] && live[pred.Index] && corov2.LiveEdge(pred, cur) && !canReachSlow[pred.Index] {
				canReachSlow[pred.Index] = true
				revQ = append(revQ, pred)
			}
		}
	}

	// Identify non-heap entry-block allocas (e.g. go/ssa's implicit defer return
	// slots `t0 = local int ()`) that are never written on any path that can
	// reach a slowEntry. osrFn allocates its own zero-initialized copies.
	var osrZeroAllocs []*ssa.Alloc
	var osrZeroAllocSet map[*ssa.Alloc]bool
	for _, ins := range f.Blocks[0].Instrs {
		al, ok := ins.(*ssa.Alloc)
		if !ok || al.Heap {
			continue
		}
		refs, ok := nonDebugReferrers(al)
		if !ok {
			continue
		}
		usedInSlow := false
		valid := true
		for _, r := range refs {
			rb := r.Block()
			if rb != nil && slowReach[rb.Index] {
				usedInSlow = true
			}
			switch u := r.(type) {
			case *ssa.UnOp:
				if u.Op != token.MUL || u.X != al {
					valid = false
				}
			case *ssa.Store:
				if u.Addr != al || u.Val == al {
					valid = false
				} else if rb != nil && fastBlks[rb.Index] && canReachSlow[rb.Index] {
					valid = false
				}
			default:
				valid = false
			}
			if !valid {
				break
			}
		}
		if valid && usedInSlow {
			if osrZeroAllocSet == nil {
				osrZeroAllocSet = make(map[*ssa.Alloc]bool, 4)
			}
			osrZeroAllocSet[al] = true
			osrZeroAllocs = append(osrZeroAllocs, al)
		}
	}

	// Verify no local stack alloca (!Heap) defined in fastBlks is used in slowReach,
	// and collect slowEntry Phis and live-in OSR values defined in fastBlks.
	sePhiIdx := make(map[*ssa.Phi]int, 4)
	var sePhis []*ssa.Phi
	for _, se := range slowEntries {
		for _, ins := range se.Instrs {
			phi, ok := ins.(*ssa.Phi)
			if !ok {
				break
			}
			hasFastPred := false
			for i, pred := range se.Preds {
				if live[pred.Index] && corov2.LiveEdge(pred, se) && fastBlks[pred.Index] {
					hasFastPred = true
					edgeVal := phi.Edges[i]
					if argUsesLocalAlloca(edgeVal) {
						return nil
					}
				}
			}
			if hasFastPred {
				if _, isTup := phi.Type().(*types.Tuple); isTup {
					return nil
				}
				sePhiIdx[phi] = len(sePhis)
				sePhis = append(sePhis, phi)
			}
		}
	}

	// Build instruction index map for every block containing syncCalls (plus b0
	// for checking entry alloc positions).
	syncBlkInstrIdx := make(map[*ssa.BasicBlock]map[ssa.Value]int, len(syncCallBlkMap)+1)
	for scBlk := range syncCallBlkMap {
		im := make(map[ssa.Value]int, len(scBlk.Instrs))
		for i, ins := range scBlk.Instrs {
			if val, ok := ins.(ssa.Value); ok {
				im[val] = i
			}
		}
		syncBlkInstrIdx[scBlk] = im
	}

	var osrReadonlyCopyAllocs map[*ssa.Alloc]*ssa.Store
	canOSRCopyAlloc := func(al *ssa.Alloc) bool {
		if al == nil || al.Block() == nil {
			return false
		}
		db := al.Block()
		if !fastBlks[db.Index] || isBlockInLoop(db) {
			return false
		}
		ptrT, ok := al.Type().(*types.Pointer)
		if !ok {
			return false
		}
		elemTy := p.type_(p.patchType(ptrT.Elem()), llssa.InGo)
		if sz := p.prog.SizeOf(elemTy); sz == 0 || sz > 64 {
			return false
		}
		if al.Heap {
			if init, ok := p.coroV2ReadonlyCaptureInit(al, elemTy); ok {
				if osrReadonlyCopyAllocs == nil {
					osrReadonlyCopyAllocs = make(map[*ssa.Alloc]*ssa.Store, 2)
				}
				osrReadonlyCopyAllocs[al] = init
				return true
			}
			if slowReach[db.Index] {
				return false
			}
		} else {
			// Allow non-heap entry-block local slots (e.g. go/ssa's named
			// return slots in functions with defer) to be copied by value on
			// OSR exits when all uses across the function are direct loads/stores
			// and the alloc precedes b0's earliest syncCall.
			if db != f.Blocks[0] {
				return false
			}
			if b0FirstSyncIdx >= 0 {
				if alIdx, ok := syncBlkInstrIdx[f.Blocks[0]][al]; !ok || alIdx >= syncCalls[b0FirstSyncIdx].idx {
					return false
				}
			}
		}
		refs, ok := nonDebugReferrers(al)
		if !ok {
			return false
		}
		for _, r := range refs {
			rb := r.Block()
			if al.Heap && (rb == nil || !fastBlks[rb.Index]) {
				continue
			}
			switch u := r.(type) {
			case *ssa.UnOp:
				if u.Op != token.MUL || u.X != al {
					return false
				}
			case *ssa.Store:
				if u.Addr != al || u.Val == al {
					return false
				}
			default:
				return false
			}
		}
		if !al.Heap {
			return true
		}
		return p.coroV2ValueDoesNotEscapeEx(al, 0, true, false, nil)
	}

	osrValIdx := make(map[ssa.Value]int, 8)
	var osrVals []ssa.Value
	var osrValShared []bool
	var osrCopyAllocs []*ssa.Alloc
	var osrCopyAllocSet map[*ssa.Alloc]bool
	usedInBlk := make([][]int, n)
	usedInSyncPost := make([][]int, len(syncCalls))
	var opsBuf [8]*ssa.Value
	// recordVal ensures val (if defined in fastBlks) is transported to osrFn and
	// records its usage in userBlk (when syncPostIdx < 0) or in
	// usedInSyncPost[syncPostIdx] (when syncPostIdx >= 0). forceSameBlk must be
	// true when defBlk == userBlk still requires OSR transport (e.g. a value
	// defined before a syncCall in the same block and used after it, or a
	// Phi edge).
	var recordVal func(val ssa.Value, userBlk *ssa.BasicBlock, forceSameBlk bool, syncPostIdx int) bool
	recordVal = func(val ssa.Value, userBlk *ssa.BasicBlock, forceSameBlk bool, syncPostIdx int) bool {
		if val == nil {
			return true
		}
		switch v := val.(type) {
		case *ssa.Parameter, *ssa.Const, *ssa.Global, *ssa.Function, *ssa.Builtin:
			return true
		case *ssa.FreeVar:
			if p.prog.SizeOf(p.type_(v.Type(), llssa.InGo)) == 0 {
				return false
			}
			vIdx, exists := osrValIdx[val]
			if !exists {
				vIdx = len(osrVals)
				osrValIdx[val] = vIdx
				osrVals = append(osrVals, val)
				osrValShared = append(osrValShared, false)
			}
			if syncPostIdx >= 0 {
				usedInSyncPost[syncPostIdx] = append(usedInSyncPost[syncPostIdx], vIdx)
			} else if userBlk != nil {
				usedInBlk[userBlk.Index] = append(usedInBlk[userBlk.Index], vIdx)
			}
			return true
		case ssa.Instruction:
			defBlk := v.Block()
			if defBlk == nil {
				return false
			}
			if !fastBlks[defBlk.Index] {
				return true
			}
			if !forceSameBlk && defBlk == userBlk {
				// Defined earlier in the exact same slowReach block with no
				// intervening syncCall: always recomputed locally before use.
				return true
			}
			if al, isAl := v.(*ssa.Alloc); isAl && osrZeroAllocSet[al] {
				return true
			}
			if al, isAl := v.(*ssa.Alloc); isAl && canOSRCopyAlloc(al) {
				if !osrCopyAllocSet[al] {
					if osrCopyAllocSet == nil {
						osrCopyAllocSet = make(map[*ssa.Alloc]bool, 4)
					}
					osrCopyAllocSet[al] = true
					osrCopyAllocs = append(osrCopyAllocs, al)
				}
				return true
			}
			if argUsesLocalAlloca(val) {
				// Stack alloca (or derived address) from fastWrap cannot cross into osrFn frame.
				return false
			}
			if _, isTup := val.Type().(*types.Tuple); isTup {
				return false
			}
			vIdx, exists := osrValIdx[val]
			if !exists {
				// emitNilDerefBaseCheck may walk FieldAddr/MUL chains inside osrFn,
				// so ensure any fast-block base pointer is also transported.
				switch u := v.(type) {
				case *ssa.FieldAddr:
					if !isKnownNonNilAddr(u.X) && !isWrapNilCheckCall(u.X) {
						if !recordVal(u.X, userBlk, forceSameBlk, syncPostIdx) {
							return false
						}
					}
				case *ssa.UnOp:
					if u.Op == token.MUL && !isKnownNonNilAddr(u.X) && !isWrapNilCheckCall(u.X) {
						if !recordVal(u.X, userBlk, forceSameBlk, syncPostIdx) {
							return false
						}
					}
				}
				vIdx = len(osrVals)
				osrValIdx[val] = vIdx
				osrVals = append(osrVals, val)
				osrValShared = append(osrValShared, slowReach[defBlk.Index])
			} else {
				// Ensure base pointers are also marked used for this exit.
				switch u := v.(type) {
				case *ssa.FieldAddr:
					if !isKnownNonNilAddr(u.X) && !isWrapNilCheckCall(u.X) {
						if !recordVal(u.X, userBlk, forceSameBlk, syncPostIdx) {
							return false
						}
					}
				case *ssa.UnOp:
					if u.Op == token.MUL && !isKnownNonNilAddr(u.X) && !isWrapNilCheckCall(u.X) {
						if !recordVal(u.X, userBlk, forceSameBlk, syncPostIdx) {
							return false
						}
					}
				}
			}
			if syncPostIdx >= 0 {
				usedInSyncPost[syncPostIdx] = append(usedInSyncPost[syncPostIdx], vIdx)
			} else if userBlk != nil {
				usedInBlk[userBlk.Index] = append(usedInBlk[userBlk.Index], vIdx)
			}
			return true
		default:
			return false
		}
	}
	for _, blk := range f.Blocks {
		if !slowReach[blk.Index] {
			continue
		}
		scs := syncCallBlkMap[blk]
		instrIdx := syncBlkInstrIdx[blk]
		for idx, ins := range blk.Instrs {
			if _, isDbg := ins.(*ssa.DebugRef); isDbg {
				continue
			}
			if phi, isPhi := ins.(*ssa.Phi); isPhi {
				for i, pred := range blk.Preds {
					if !live[pred.Index] || !corov2.LiveEdge(pred, blk) || !slowReach[pred.Index] {
						continue
					}
					if !recordVal(phi.Edges[i], pred, true, -1) {
						return nil
					}
				}
				continue
			}
			for _, opPtr := range ins.Operands(opsBuf[:0]) {
				if opPtr == nil || *opPtr == nil {
					continue
				}
				op := *opPtr
				if len(scs) == 0 {
					if !recordVal(op, blk, false, -1) {
						return nil
					}
					continue
				}
				if defIns, ok := op.(ssa.Instruction); ok && defIns.Block() == blk {
					// Operand defined earlier in the same syncCall block:
					// transport it for every syncCall k strictly between defIdx and idx.
					defIdx, hasDef := instrIdx[op]
					if !hasDef {
						continue
					}
					for _, k := range scs {
						scIdx := syncCalls[k].idx
						if defIdx < scIdx && scIdx < idx {
							if !recordVal(op, blk, true, k) {
								return nil
							}
						}
					}
					continue
				}
				// Operand defined outside blk (or FreeVar): record for blk top
				// AND for every syncCall k in blk preceding idx.
				if !recordVal(op, blk, false, -1) {
					return nil
				}
				for _, k := range scs {
					if syncCalls[k].idx < idx {
						if !recordVal(op, blk, true, k) {
							return nil
						}
					}
				}
			}
		}
	}
	if plainDefer != nil {
		for _, se := range slowEntries {
			if plainDeferBlk.Dominates(se) {
				for _, arg := range plainDefer.Call.Args {
					if !recordVal(arg, se, false, -1) {
						return nil
					}
				}
			}
		}
		for k, sc := range syncCalls {
			if sc.afterDefer {
				for _, arg := range plainDefer.Call.Args {
					if !recordVal(arg, sc.blk, true, k) {
						return nil
					}
				}
			}
		}
	}
	if len(osrVals)+len(osrCopyAllocs)+len(sePhis) > 48 {
		return nil
	}

	// Compute conservative per-exit liveness of osrVals so cold OSR exits and
	// sync-call suspension paths pass ConstNull for dead osrVals instead of
	// keeping unrelated fast-path values live across calls on the native stack.
	numExits := len(slowEntries) + len(syncCalls)
	osrValUsedByExit := make([][]bool, numExits)
	for j, se := range slowEntries {
		used := make([]bool, len(osrVals))
		vis := make([]bool, n)
		vis[se.Index] = true
		wq := []*ssa.BasicBlock{se}
		for len(wq) > 0 {
			cur := wq[0]
			wq = wq[1:]
			for _, vi := range usedInBlk[cur.Index] {
				used[vi] = true
			}
			for _, k := range syncCallBlkMap[cur] {
				for _, vi := range usedInSyncPost[k] {
					used[vi] = true
				}
			}
			for _, s := range cur.Succs {
				if live[s.Index] && corov2.LiveEdge(cur, s) && slowReach[s.Index] && !vis[s.Index] {
					vis[s.Index] = true
					wq = append(wq, s)
				}
			}
		}
		osrValUsedByExit[j] = used
	}
	for k, sc := range syncCalls {
		used := make([]bool, len(osrVals))
		for _, vi := range usedInSyncPost[k] {
			used[vi] = true
		}
		vis := make([]bool, n)
		var wq []*ssa.BasicBlock
		for _, s := range sc.blk.Succs {
			if live[s.Index] && corov2.LiveEdge(sc.blk, s) && slowReach[s.Index] && !vis[s.Index] {
				vis[s.Index] = true
				wq = append(wq, s)
			}
		}
		for len(wq) > 0 {
			cur := wq[0]
			wq = wq[1:]
			for _, vi := range usedInBlk[cur.Index] {
				used[vi] = true
			}
			for _, k2 := range syncCallBlkMap[cur] {
				for _, vi := range usedInSyncPost[k2] {
					used[vi] = true
				}
			}
			for _, s := range cur.Succs {
				if live[s.Index] && corov2.LiveEdge(cur, s) && slowReach[s.Index] && !vis[s.Index] {
					vis[s.Index] = true
					wq = append(wq, s)
				}
			}
		}
		// Values defined in sc.blk at or after sc.idx have not yet been computed
		// when suspending at sc, so pass ConstNull from fastWrap (osrSlowFn will
		// recompute and publish them after resuming from sc).
		if !syncCallReenters {
			im := syncBlkInstrIdx[sc.blk]
			for vi, v := range osrVals {
				if defIns, ok := v.(ssa.Instruction); ok && defIns.Block() == sc.blk {
					if defIdx, hasDef := im[v]; hasDef && defIdx >= sc.idx {
						used[vi] = false
					}
				}
			}
		}
		osrValUsedByExit[len(slowEntries)+k] = used
	}

	// Build OSR companion signature:
	//   (entryID int32, origParams..., osrVals..., osrCopyAllocs..., sePhis... [, $savedCur ptr, $slot ptr]) -> origResults.
	origSig := p.patchType(f.Signature).(*types.Signature)
	extraSync := 0
	if len(syncCalls) > 0 || plainDeferAsync {
		extraSync = 2
	}
	paramVars := make([]*types.Var, 0, 1+len(f.Params)+len(osrVals)+len(osrCopyAllocs)+len(sePhis)+extraSync)
	paramVars = append(paramVars, types.NewParam(token.NoPos, nil, "$entry", types.Typ[types.Int32]))
	for _, prm := range f.Params {
		paramVars = append(paramVars, types.NewParam(prm.Pos(), nil, prm.Name(), p.patchType(prm.Type())))
	}
	for i, v := range osrVals {
		paramVars = append(paramVars, types.NewParam(token.NoPos, nil, "$osr"+strconv.Itoa(i), p.patchType(v.Type())))
	}
	for i, al := range osrCopyAllocs {
		elemGoTy := p.patchType(al.Type().(*types.Pointer).Elem())
		paramVars = append(paramVars, types.NewParam(token.NoPos, nil, "$ca"+strconv.Itoa(i), elemGoTy))
	}
	for i, phi := range sePhis {
		paramVars = append(paramVars, types.NewParam(token.NoPos, nil, "$phi"+strconv.Itoa(i), p.patchType(phi.Type())))
	}
	if len(syncCalls) > 0 || plainDeferAsync {
		ptrTy := types.Typ[types.UnsafePointer]
		paramVars = append(paramVars,
			types.NewParam(token.NoPos, nil, "$savedCur", ptrTy),
			types.NewParam(token.NoPos, nil, "$slot", ptrTy),
		)
	}
	osrSig := types.NewSignatureType(nil, nil, nil, types.NewTuple(paramVars...), origSig.Results(), false)

	var tailCalls map[*ssa.Call]bool
	var tailBlocks map[*ssa.BasicBlock]bool
	for _, blk := range f.Blocks {
		if fastBlks[blk.Index] && candTailCalls[blk.Index] != nil {
			if tailCalls == nil {
				tailCalls = make(map[*ssa.Call]bool, 4)
				tailBlocks = make(map[*ssa.BasicBlock]bool, 4)
			}
			tailCalls[candTailCalls[blk.Index]] = true
			tailBlocks[blk] = true
		}
	}

	return &coroV2OSRPlan{
		live:             live,
		fastBlks:         fastBlks,
		tailCalls:        tailCalls,
		tailBlocks:       tailBlocks,
		syncCalls:        syncCalls,
		syncCallMap:      syncCallMap,
		b0FirstSyncIdx:   b0FirstSyncIdx,
		syncCallReenters: syncCallReenters,
		plainDefer:       plainDefer,
		plainDeferBlk:    plainDeferBlk,
		plainDeferAsync:  plainDeferAsync,
		plainDeferSig:    plainDeferSig,
		osrZeroAllocs:    osrZeroAllocs,
		osrZeroAllocSet:  osrZeroAllocSet,
		slowEntries:      slowEntries,
		slowEntryID:      slowEntryID,
		slowReach:        slowReach,
		osrVals:          osrVals,
		osrValIdx:        osrValIdx,
		osrValShared:     osrValShared,
		osrValUsedByExit: osrValUsedByExit,
		osrCopyAllocs:         osrCopyAllocs,
		osrCopyAllocSet:       osrCopyAllocSet,
		osrReadonlyCopyAllocs: osrReadonlyCopyAllocs,
		sePhis:                sePhis,
		sePhiIdx:         sePhiIdx,
		osrSig:           osrSig,
	}
}

func (p *context) beginCoroV2OSRFastWrapper(
	b llssa.Builder, fn, osrFn llssa.Function, f *ssa.Function, sig *types.Signature, plan *coroV2OSRPlan,
) {
	ctx := p.prog.LLVMContext()
	b.SetBlock(fn.Block(0))
	b.EmitCoroV2TailPersonality(fn)
	lpadBlk := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.osr.lpad")
	fn.SetCoroV2Lpad(lpadBlk)
	if !isCoroV2RecoverTransparent(f) {
		b.EmitCoroV2ClearPendingRecover(fn.CoroV2GParam().LLVMValue())
	}

	var syncDesc llvm.Value
	if len(plan.syncCalls) > 0 || plan.plainDeferAsync {
		goName := p.coroV2GoDisplayName(fn, f)
		pos := p.funcInfoPosition(f)
		syncDesc = p.pkg.EmitCoroV2FrameDesc(goName, pos.Filename)
	}

	ib := b.LLVMBuilder()
	for _, fv := range f.FreeVars {
		// Materialize closure env loads in Blocks[0] so they dominate all cold
		// OSR exit, Once.Do slow, and sync-call suspension blocks.
		p.compileValue(b, fv)
	}
	fastSlots := make(map[ssa.Value]coroV2OSRSlot, len(plan.osrVals))
	for i, v := range plan.osrVals {
		if _, isFV := v.(*ssa.FreeVar); isFV {
			continue
		}
		ty := p.type_(v.Type(), llssa.InGo)
		llTy := ty.LLVMType()
		slot := ib.CreateAlloca(llTy, "corov2.osr.f"+strconv.Itoa(i))
		ib.CreateStore(llvm.ConstNull(llTy), slot)
		fastSlots[v] = coroV2OSRSlot{ptr: slot, ty: ty}
	}
	var copyAllocs map[*ssa.Alloc]coroV2OSRSlot
	if len(plan.osrCopyAllocs) > 0 {
		copyAllocs = make(map[*ssa.Alloc]coroV2OSRSlot, len(plan.osrCopyAllocs))
		for i, al := range plan.osrCopyAllocs {
			elemTy := p.type_(p.patchType(al.Type().(*types.Pointer).Elem()), llssa.InGo)
			llTy := elemTy.LLVMType()
			slot := ib.CreateAlloca(llTy, "corov2.osr.ca"+strconv.Itoa(i))
			ib.CreateStore(llvm.ConstNull(llTy), slot)
			copyAllocs[al] = coroV2OSRSlot{ptr: slot, ty: elemTy}
		}
	}
	if len(plan.osrReadonlyCopyAllocs) > 0 {
		if p.readonlyCaptured == nil {
			p.readonlyCaptured = make(map[*ssa.Alloc]readonlyCaptureInfo, len(plan.osrReadonlyCopyAllocs))
		}
		for al, init := range plan.osrReadonlyCopyAllocs {
			if plan.osrCopyAllocSet[al] {
				p.readonlyCaptured[al] = readonlyCaptureInfo{
					initVal:    init.Val,
					elideAlloc: false,
				}
			}
		}
	}

	var deferSlots []coroV2OSRSlot
	var deferActive llvm.Value
	if plan.plainDefer != nil {
		deferSlots = make([]coroV2OSRSlot, len(plan.plainDefer.Call.Args))
		for i, arg := range plan.plainDefer.Call.Args {
			ty := p.type_(arg.Type(), llssa.InGo)
			llTy := ty.LLVMType()
			slot := ib.CreateAlloca(llTy, "corov2.osr.da"+strconv.Itoa(i))
			ib.CreateStore(llvm.ConstNull(llTy), slot)
			deferSlots[i] = coroV2OSRSlot{ptr: slot, ty: ty}
		}
		if !plan.plainDeferAsync {
			i1Ty := p.prog.Bool().LLVMType()
			deferActive = ib.CreateAlloca(i1Ty, "corov2.osr.dact")
			ib.CreateStore(llvm.ConstInt(i1Ty, 0, false), deferActive)
		}
	}
	var syncDidSlot llvm.Value
	if plan.syncCallReenters {
		i1Ty := p.prog.Bool().LLVMType()
		syncDidSlot = ib.CreateAlloca(i1Ty, "corov2.osr.didsync")
		ib.CreateStore(llvm.ConstInt(i1Ty, 0, false), syncDidSlot)
	}

	exitRaw := make([]llvm.BasicBlock, len(plan.slowEntries))
	exitBlks := make([]llssa.BasicBlock, len(plan.slowEntries))
	for j := range plan.slowEntries {
		rb := ctx.AddBasicBlock(fn.LLVMValue(), "corov2.osr.exit."+strconv.Itoa(j))
		exitRaw[j] = rb
		exitBlks[j] = fn.WrapCoroV2RawBlock(rb)
	}
	exitPhis := make(map[*ssa.Phi]llvm.Value, len(plan.sePhis))
	for _, phi := range plan.sePhis {
		j := plan.slowEntryID[phi.Block()]
		pb := ctx.NewBuilder()
		pb.SetInsertPointAtEnd(exitRaw[j])
		ty := p.type_(phi.Type(), llssa.InGo)
		exitPhis[phi] = pb.CreatePHI(ty.LLVMType(), "corov2.osr.phi")
		pb.Dispose()
	}

	p.coroV2 = &coroV2FuncState{
		fn:             fn,
		goFn:           f,
		origSig:        sig,
		lpadBlk:        lpadBlk,
		tailOnly:       true,
		tailCalls:      plan.tailCalls,
		tailBlocks:     plan.tailBlocks,
		syncDesc:       syncDesc,
		osrFastPlan:    plan,
		osrSlowFn:      osrFn,
		osrFastSlots:   fastSlots,
		osrCopyAllocs:  copyAllocs,
		osrDeferSlots:  deferSlots,
		osrDeferActive: deferActive,
		osrSyncDidSlot: syncDidSlot,
		osrExitRaw:     exitRaw,
		osrExitBlks:    exitBlks,
		osrExitPhis:    exitPhis,
	}
}

func (p *context) coroV2EmitOSRFastSyncCall(b llssa.Builder, call *ssa.CallCommon, syncIdx int) llssa.Expr {
	st := p.coroV2
	plan := st.osrFastPlan
	sc := plan.syncCalls[syncIdx]
	line := p.coroV2Line(call.Pos())
	ib := b.LLVMBuilder()
	exitID := len(plan.slowEntries) + syncIdx
	emitSusp := func(savedCur, slot llvm.Value) {
		extra := make([]llvm.Value, 0, len(plan.osrVals)+len(plan.osrCopyAllocs)+len(plan.sePhis)+2)
		suspUsed := plan.osrValUsedByExit[exitID]
		for i, v := range plan.osrVals {
			if !suspUsed[i] {
				ty := p.type_(v.Type(), llssa.InGo)
				extra = append(extra, llvm.ConstNull(ty.LLVMType()))
				continue
			}
			if _, isFV := v.(*ssa.FreeVar); isFV {
				extra = append(extra, p.compileValue(b, v).LLVMValue())
				continue
			}
			s := st.osrFastSlots[v]
			extra = append(extra, ib.CreateLoad(s.ty.LLVMType(), s.ptr, ""))
		}
		for _, al := range plan.osrCopyAllocs {
			s := st.osrCopyAllocs[al]
			extra = append(extra, ib.CreateLoad(s.ty.LLVMType(), s.ptr, ""))
		}
		for _, phi := range plan.sePhis {
			ty := p.type_(phi.Type(), llssa.InGo)
			extra = append(extra, llvm.ConstNull(ty.LLVMType()))
		}
		extra = append(extra, savedCur, slot)
		b.EmitCoroV2OSRCall(st.fn, st.osrSlowFn, exitID, extra)
	}
	var onPanic func()
	if sc.afterDefer && plan.plainDefer != nil && !plan.plainDeferAsync {
		onPanic = func() {
			if !st.osrDeferActive.IsNil() {
				b.LLVMBuilder().CreateStore(llvm.ConstInt(p.prog.Bool().LLVMType(), 0, false), st.osrDeferActive)
			}
			p.callCoroV2PlainDefer(b, plan.plainDefer, st.osrDeferSlots)
		}
	}
	if mthd := call.Method; mthd != nil {
		o := p.compileValue(b, call.Value)
		im := b.ImethodLocal(o, mthd)
		hasVArg := fnNormal
		if llssa.HasNameValist(call.Signature()) {
			hasVArg = fnHasVArg
		}
		args := p.compileValues(b, call.Args, hasVArg)
		origSig := p.patchType(mthd.Type()).(*types.Signature)
		return b.EmitCoroV2OSRSyncCallIfaceMethod(st.fn, im, origSig, args, st.syncDesc, line, emitSusp, onPanic)
	}
	if cv, ok := call.Value.(*ssa.Function); ok {
		aFn, _, _ := p.compileFunction(cv)
		origSig := p.patchType(cv.Signature).(*types.Signature)
		if p.coroV2IsSyncOnceDo(cv, call) {
			oncePtr := p.compileValue(b, call.Args[0])
			b.EmitCoroV2OnceDoGuard(oncePtr, func() {
				fnArg := p.compileOnceClosureArg(b, call.Args[1])
				b.EmitCoroV2OSRSyncCall(
					st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, []llssa.Expr{oncePtr, fnArg}, st.syncDesc, line, emitSusp, onPanic,
				)
			})
			return llssa.Nil
		}
		if isLock, ok := p.coroV2IsSyncMutexOp(cv, call); ok {
			muPtr := p.compileValue(b, call.Args[0])
			emitSlow := func() {
				b.EmitCoroV2OSRSyncCall(
					st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, []llssa.Expr{muPtr}, st.syncDesc, line, emitSusp, onPanic,
				)
			}
			if isLock {
				b.EmitCoroV2MutexLockGuard(muPtr, emitSlow)
			} else {
				b.EmitCoroV2MutexUnlockGuard(muPtr, emitSlow)
			}
			return llssa.Nil
		}
		args := p.compileValues(b, call.Args, p.funcKind(call.Value))
		return b.EmitCoroV2OSRSyncCall(
			st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, args, st.syncDesc, line, emitSusp, onPanic,
		)
	}
	fnExpr := p.compileValue(b, call.Value)
	args := p.compileDynamicCallValues(b, call, p.funcKind(call.Value))
	origSig := p.patchType(call.Signature()).(*types.Signature)
	return b.EmitCoroV2OSRSyncCallClosure(st.fn, fnExpr, origSig, args, st.syncDesc, line, emitSusp, onPanic)
}

func (p *context) coroV2EmitOSRSlowSyncCall(b llssa.Builder, act llssa.DoAction, call *ssa.CallCommon, syncIdx int) llssa.Expr {
	st := p.coroV2
	plan := st.osrSlowPlan
	sc := plan.syncCalls[syncIdx]
	st.osrSlowSyncDone[syncIdx] = true
	normalVal, _ := p.coroV2TryCall(b, act, call)

	ctx := p.prog.LLVMContext()
	ib := b.LLVMBuilder()
	normalEndBB := ib.GetInsertBlock()
	contBB := ctx.AddBasicBlock(st.fn.LLVMValue(), "corov2.osr.sync_cont."+strconv.Itoa(syncIdx))
	ib.CreateBr(contBB)

	ib.SetInsertPointAtEnd(st.osrSuspEndBBs[syncIdx])
	ib.CreateBr(contBB)

	b.SetCoroV2RawBlock(contBB)
	cRetTy := p.prog.RetType(sc.sig)
	if cRetTy != p.prog.Void() && p.prog.SizeOf(cRetTy) > 0 {
		phi := ib.CreatePHI(cRetTy.LLVMType(), "corov2.osr.sync_val."+strconv.Itoa(syncIdx))
		phi.AddIncoming([]llvm.Value{normalVal.LLVMValue(), st.osrSuspVals[syncIdx]}, []llvm.BasicBlock{normalEndBB, st.osrSuspEndBBs[syncIdx]})
		return llssa.MakeRawExpr(phi, cRetTy)
	}
	return normalVal
}

func (p *context) finishCoroV2OSRFastWrapper(b llssa.Builder, st *coroV2FuncState, f *ssa.Function) {
	plan := st.osrFastPlan
	oldLocalBlk := p.locality.function.block
	defer func() {
		p.locality.function.block = oldLocalBlk
	}()

	// Wire exit Phi nodes for each slowEntry Phi from its fastBlks predecessors.
	for _, phi := range plan.sePhis {
		se := phi.Block()
		j := plan.slowEntryID[se]
		exitBB := st.osrExitRaw[j]
		llPhi := st.osrExitPhis[phi]
		var inVals []llvm.Value
		var inBlks []llvm.BasicBlock
		seenBB := make(map[llvm.BasicBlock]bool)
		for i, pred := range se.Preds {
			if !plan.live[pred.Index] || !corov2.LiveEdge(pred, se) || !plan.fastBlks[pred.Index] {
				continue
			}
			predBlk := st.fn.Block(pred.Index)
			bb := predBlk.LastLLVMBlock()
			edges := llvmBlockTargets(bb, exitBB)
			if edges == 0 || seenBB[bb] {
				continue
			}
			seenBB[bb] = true
			p.locality.function.block = pred
			b.SetBlockEx(predBlk, llssa.BeforeLast, false)
			phiTy := p.type_(phi.Type(), llssa.InGo)
			val := b.CheckExpr(p.compileValue(b, phi.Edges[i]), phiTy)
			for e := 0; e < edges; e++ {
				inVals = append(inVals, val.LLVMValue())
				inBlks = append(inBlks, bb)
			}
		}
		if len(inBlks) > 0 {
			llPhi.AddIncoming(inVals, inBlks)
		}
	}

	// Emit the OSR tail-call in each exit trampoline block.
	ib := b.LLVMBuilder()
	nullPtr := llvm.ConstNull(p.prog.VoidPtr().LLVMType())
	for j, se := range plan.slowEntries {
		exitBB := st.osrExitRaw[j]
		b.SetCoroV2ScratchBlock(exitBB)
		extra := make([]llvm.Value, 0, len(plan.osrVals)+len(plan.osrCopyAllocs)+len(plan.sePhis)+2)
		exitUsed := plan.osrValUsedByExit[j]
		for i, v := range plan.osrVals {
			if !exitUsed[i] {
				ty := p.type_(v.Type(), llssa.InGo)
				extra = append(extra, llvm.ConstNull(ty.LLVMType()))
				continue
			}
			if _, isFV := v.(*ssa.FreeVar); isFV {
				extra = append(extra, p.compileValue(b, v).LLVMValue())
				continue
			}
			slot := st.osrFastSlots[v]
			extra = append(extra, ib.CreateLoad(slot.ty.LLVMType(), slot.ptr, ""))
		}
		for _, al := range plan.osrCopyAllocs {
			slot := st.osrCopyAllocs[al]
			extra = append(extra, ib.CreateLoad(slot.ty.LLVMType(), slot.ptr, ""))
		}
		for _, phi := range plan.sePhis {
			if phi.Block() == se {
				extra = append(extra, st.osrExitPhis[phi])
			} else {
				ty := p.type_(phi.Type(), llssa.InGo)
				extra = append(extra, llvm.ConstNull(ty.LLVMType()))
			}
		}
		if len(plan.syncCalls) > 0 || plan.plainDeferAsync {
			extra = append(extra, nullPtr, nullPtr)
		}
		b.EmitCoroV2OSRCall(st.fn, st.osrSlowFn, j, extra)
	}
}

func (p *context) beginCoroV2OSRSlow(
	b llssa.Builder, osrFn llssa.Function, f *ssa.Function, sig *types.Signature, plan *coroV2OSRPlan,
) {
	ctx := p.prog.LLVMContext()
	b.SetBlock(osrFn.Block(0))

	goName := p.coroV2GoDisplayName(osrFn, f)
	pos := p.funcInfoPosition(f)
	if p.prog.FuncInfoMetadataEnabled() {
		if (p.prog.Target().GOOS == "windows" || p.coroV2Enabled()) && isRecoverTransparentWrapper(f) {
			p.pkg.EmitFuncInfoFlags(osrFn.Name()+".resume", funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column, llssa.FuncInfoFlagWrapper)
		} else {
			p.pkg.EmitFuncInfo(osrFn.Name()+".resume", funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
		}
	}
	desc := p.pkg.EmitCoroV2FrameDesc(goName, pos.Filename)
	coro := b.BeginCoroV2(osrFn, osrFn.CoroV2GParam(), osrFn.CoroV2ResParam(), desc, true)

	lpadBlk := ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.lpad")
	unwindBlk := ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.unwind")
	osrFn.SetCoroV2Lpad(lpadBlk)

	// Map original Go parameters to osrFn params [1 .. 1+len(f.Params)-1].
	if len(f.Params) > 0 {
		paramIdxMap := make(map[*ssa.Parameter]int, len(f.Params))
		for i, prm := range f.Params {
			paramIdxMap[prm] = 1 + i
		}
		p.coroV2SpecParamIdx = paramIdxMap
	}

	// Bind osrVals: non-shared values bind directly in p.bvals; shared values
	// live in entry-block allocas initialized from osrFn params (promoted by SROA).
	ib := b.LLVMBuilder()
	osrBase := 1 + len(f.Params)
	var slowSlots map[ssa.Value]coroV2OSRSlot
	for i, v := range plan.osrVals {
		pExpr := osrFn.Param(osrBase + i)
		if !plan.osrValShared[i] {
			p.bvals[v] = pExpr
			continue
		}
		if slowSlots == nil {
			slowSlots = make(map[ssa.Value]coroV2OSRSlot, len(plan.osrVals))
		}
		slotPtr := coro.EntryAlloca(pExpr.LLVMType(), "corov2.osr.s"+strconv.Itoa(i))
		ib.CreateStore(pExpr.LLVMValue(), slotPtr)
		slowSlots[v] = coroV2OSRSlot{ptr: slotPtr, ty: pExpr.Type}
	}

	copyAllocBase := osrBase + len(plan.osrVals)
	for i, al := range plan.osrCopyAllocs {
		pExpr := osrFn.Param(copyAllocBase + i)
		slotPtr := coro.EntryAlloca(pExpr.LLVMType(), "corov2.osr.ca"+strconv.Itoa(i))
		ib.CreateStore(pExpr.LLVMValue(), slotPtr)
		p.bvals[al] = llssa.MakeRawExpr(slotPtr, p.prog.Pointer(pExpr.Type))
	}
	if len(plan.osrReadonlyCopyAllocs) > 0 {
		if p.readonlyCaptured == nil {
			p.readonlyCaptured = make(map[*ssa.Alloc]readonlyCaptureInfo, len(plan.osrReadonlyCopyAllocs))
		}
		for al, init := range plan.osrReadonlyCopyAllocs {
			if plan.osrCopyAllocSet[al] {
				p.readonlyCaptured[al] = readonlyCaptureInfo{
					initVal:    init.Val,
					elideAlloc: false,
				}
			}
		}
	}

	for i, al := range plan.osrZeroAllocs {
		elemTy := p.type_(p.patchType(al.Type().(*types.Pointer).Elem()), llssa.InGo)
		llTy := elemTy.LLVMType()
		slotPtr := coro.EntryAlloca(llTy, "corov2.osr.za"+strconv.Itoa(i))
		ib.CreateStore(llvm.ConstNull(llTy), slotPtr)
		p.bvals[al] = llssa.MakeRawExpr(slotPtr, p.prog.Pointer(elemTy))
	}

	sePhiBase := copyAllocBase + len(plan.osrCopyAllocs)
	sePhiVals := make([]llssa.Expr, len(plan.sePhis))
	for i := range plan.sePhis {
		sePhiVals[i] = osrFn.Param(sePhiBase + i)
	}

	enterRaw := make([]llvm.BasicBlock, len(plan.slowEntries))
	for j, se := range plan.slowEntries {
		tb := ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.osr.enter."+strconv.Itoa(j))
		enterRaw[j] = tb
		eb := ctx.NewBuilder()
		eb.SetInsertPointAtEnd(tb)
		eb.CreateBr(osrFn.Block(se.Index).FirstLLVMBlock())
		eb.Dispose()
	}

	var domSlowEntries []int
	var nonDomSlowEntries []int
	if plan.plainDefer != nil {
		for j, se := range plan.slowEntries {
			if plan.plainDeferBlk.Dominates(se) {
				domSlowEntries = append(domSlowEntries, j)
			} else {
				nonDomSlowEntries = append(nonDomSlowEntries, j)
			}
		}
	}

	var (
		deferPushBB  llvm.BasicBlock
		deferSuspRaw llvm.BasicBlock
		savedCurVal  llvm.Value
		slotVal      llvm.Value
	)
	if len(plan.syncCalls) > 0 || plan.plainDeferAsync {
		syncBase := sePhiBase + len(plan.sePhis)
		savedCurVal = osrFn.Param(syncBase).LLVMValue()
		slotVal = osrFn.Param(syncBase + 1).LLVMValue()
		coro.SetSuspSavedCur(savedCurVal)
	}
	if len(domSlowEntries) > 0 {
		deferPushBB = ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.osr.defer_push")
	}
	suspEnterRaws := make([]llvm.BasicBlock, len(plan.syncCalls))
	for k := range plan.syncCalls {
		suspEnterRaws[k] = ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.osr.susp."+strconv.Itoa(k))
	}
	if plan.plainDeferAsync {
		deferSuspRaw = ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.osr.defer_susp")
	}

	// Build unified entry dispatch over all slow entries, syncCall suspends, and async defer suspend.
	type entryCase struct {
		id  int
		blk llvm.BasicBlock
	}
	var cases []entryCase
	if !deferPushBB.IsNil() {
		for _, j := range domSlowEntries {
			cases = append(cases, entryCase{j, deferPushBB})
		}
		for _, j := range nonDomSlowEntries {
			cases = append(cases, entryCase{j, enterRaw[j]})
		}
	} else {
		for j := range plan.slowEntries {
			cases = append(cases, entryCase{j, enterRaw[j]})
		}
	}
	nextID := len(plan.slowEntries)
	for k := range plan.syncCalls {
		cases = append(cases, entryCase{nextID, suspEnterRaws[k]})
		nextID++
	}
	if !deferSuspRaw.IsNil() {
		cases = append(cases, entryCase{nextID, deferSuspRaw})
		nextID++
	}
	if len(cases) == 1 {
		ib.CreateBr(cases[0].blk)
	} else {
		entryID := osrFn.Param(0).LLVMValue()
		i32Ty := p.prog.Int32().LLVMType()
		sw := ib.CreateSwitch(entryID, cases[0].blk, len(cases)-1)
		for _, c := range cases[1:] {
			sw.AddCase(llvm.ConstInt(i32Ty, uint64(c.id), false), c.blk)
		}
	}

	st := &coroV2FuncState{
		coro:             coro,
		fn:               osrFn,
		goFn:             f,
		origSig:          sig,
		lpadBlk:          lpadBlk,
		unwindBlk:        unwindBlk,
		osrSlowPlan:      plan,
		osrSlowSlots:     slowSlots,
		osrEnterRaw:      enterRaw,
		osrSlowSePhiVals: sePhiVals,
		osrSuspEndBBs:    make([]llvm.BasicBlock, len(plan.syncCalls)),
		osrSuspVals:      make([]llvm.Value, len(plan.syncCalls)),
		osrSlowSyncDone:  make([]bool, len(plan.syncCalls)),
	}
	p.coroV2 = st

	for k, sc := range plan.syncCalls {
		// Populate each cold suspension-resume entry block: push plainDefer if
		// this syncCall occurs after it, suspend waiting for the child started
		// by fn, then load and zero the slab result temp.
		b.SetCoroV2ScratchBlock(suspEnterRaws[k])
		if sc.afterDefer && plan.plainDefer != nil {
			p.coroV2Defer(b, plan.plainDefer)
		}
		coro.EmitSuspendPoint(p.coroV2Line(sc.call.Pos()))
		cRetTy := p.prog.RetType(sc.sig)
		var suspVal llvm.Value
		if cRetTy != p.prog.Void() && p.prog.SizeOf(cRetTy) > 0 {
			suspVal = ib.CreateLoad(cRetTy.LLVMType(), slotVal, "corov2.osr.susp_val."+strconv.Itoa(k))
			if p.prog.CoroV2CanReuseCallerResSlot(sig, sc.sig) {
				nullPtr := llvm.ConstNull(p.prog.VoidPtr().LLVMType())
				resIsNull := ib.CreateICmp(llvm.IntEQ, coro.ResPtr(), nullPtr, "corov2.osr.res_null."+strconv.Itoa(k))
				zeroBB := ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.osr.zero_slot."+strconv.Itoa(k))
				afterZeroBB := ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.osr.after_zero."+strconv.Itoa(k))
				ib.CreateCondBr(resIsNull, zeroBB, afterZeroBB)

				b.SetCoroV2ScratchBlock(zeroBB)
				coro.EmitZeroSlabTemp(slotVal, uint64(p.prog.SizeOf(cRetTy)))
				ib.CreateBr(afterZeroBB)

				b.SetCoroV2ScratchBlock(afterZeroBB)
			} else {
				coro.EmitZeroSlabTemp(slotVal, uint64(p.prog.SizeOf(cRetTy)))
			}
		}
		coro.EmitCheckPanic(unwindBlk)
		st.osrSuspEndBBs[k] = ib.GetInsertBlock()
		st.osrSuspVals[k] = suspVal
		if k == plan.b0FirstSyncIdx {
			osrB0TailBB := ctx.AddBasicBlock(osrFn.LLVMValue(), "corov2.osr.b0_tail")
			ib.CreateBr(osrB0TailBB)
			st.osrB0TailBB = osrB0TailBB
			var scExpr llssa.Expr
			if cRetTy != p.prog.Void() && p.prog.SizeOf(cRetTy) > 0 {
				scExpr = llssa.MakeRawExpr(suspVal, cRetTy)
			} else if cRetTy != p.prog.Void() {
				scExpr = p.prog.Zero(cRetTy)
			}
			if !scExpr.IsNil() {
				p.bvals[sc.call] = scExpr
				b.SetCoroV2ScratchBlock(osrB0TailBB)
				p.coroV2PublishOSRSlot(b, sc.call, scExpr)
			}
		}
	}
	if !deferSuspRaw.IsNil() {
		b.SetCoroV2ScratchBlock(deferSuspRaw)
		coro.EmitSuspendPoint(p.coroV2Line(plan.plainDefer.Pos()))
		dRetTy := p.prog.RetType(plan.plainDeferSig)
		if dRetTy != p.prog.Void() && p.prog.SizeOf(dRetTy) > 0 {
			coro.EmitZeroSlabTemp(slotVal, uint64(p.prog.SizeOf(dRetTy)))
		}
		coro.EmitCheckPanic(unwindBlk)
		coro.EmitReturn(llvm.Value{})
	}
	if !deferPushBB.IsNil() {
		b.SetCoroV2ScratchBlock(deferPushBB)
		p.coroV2Defer(b, plan.plainDefer)
		if len(domSlowEntries) == 1 {
			ib.CreateBr(enterRaw[domSlowEntries[0]])
		} else {
			entryID := osrFn.Param(0).LLVMValue()
			i32Ty := p.prog.Int32().LLVMType()
			sw := ib.CreateSwitch(entryID, enterRaw[domSlowEntries[0]], len(domSlowEntries)-1)
			for _, j := range domSlowEntries[1:] {
				sw.AddCase(llvm.ConstInt(i32Ty, uint64(j), false), enterRaw[j])
			}
		}
	}
}

func (p *context) coroV2PublishOSRSlot(b llssa.Builder, val ssa.Value, expr llssa.Expr) {
	st := p.coroV2
	if st == nil || expr.IsNil() || expr.LLVMValue().IsNil() {
		return
	}
	if st.osrFastSlots != nil {
		if slot, ok := st.osrFastSlots[val]; ok {
			coerced := b.CheckExpr(expr, slot.ty)
			b.LLVMBuilder().CreateStore(coerced.LLVMValue(), slot.ptr)
		}
	}
	if st.osrSlowSlots != nil {
		if slot, ok := st.osrSlowSlots[val]; ok {
			coerced := b.CheckExpr(expr, slot.ty)
			b.LLVMBuilder().CreateStore(coerced.LLVMValue(), slot.ptr)
		}
	}
}

func (p *context) coroV2LoadOSRSlot(b llssa.Builder, val ssa.Value) (llssa.Expr, bool) {
	st := p.coroV2
	if st == nil || st.osrSlowSlots == nil {
		return llssa.Nil, false
	}
	slot, ok := st.osrSlowSlots[val]
	if !ok {
		return llssa.Nil, false
	}
	loaded := b.LLVMBuilder().CreateLoad(slot.ty.LLVMType(), slot.ptr, "")
	return llssa.MakeRawExpr(loaded, slot.ty), true
}

func (p *context) coroV2WireOSRSlowPhi(
	b llssa.Builder,
	st *coroV2FuncState,
	v *ssa.Phi,
	phi llssa.Phi,
	live []bool,
) {
	plan := st.osrSlowPlan
	preds := v.Block().Preds
	edges := v.Edges
	inVals := make([]llvm.Value, 0, len(preds)+1)
	inBlks := make([]llvm.BasicBlock, 0, len(preds)+1)
	oldLocalBlk := p.locality.function.block
	for i, pred := range preds {
		if live != nil && (!live[pred.Index] || !corov2.LiveEdge(pred, v.Block())) {
			continue
		}
		if st.tailBlocks[pred] {
			continue
		}
		blk := p.fn.Block(pred.Index)
		var val llssa.Expr
		if carried, ok := st.preemptValue[coroV2LatchValue{pred, edges[i]}]; ok {
			val = carried
		} else {
			p.locality.function.block = pred
			b.SetBlockEx(blk, llssa.BeforeLast, false)
			val = b.CheckExpr(p.compileValue(b, edges[i]), phi.Type)
		}
		inVals = append(inVals, val.LLVMValue())
		inBlks = append(inBlks, blk.LastLLVMBlock())
	}
	p.locality.function.block = oldLocalBlk
	if idx, ok := plan.sePhiIdx[v]; ok {
		j := plan.slowEntryID[v.Block()]
		inVals = append(inVals, st.osrSlowSePhiVals[idx].LLVMValue())
		inBlks = append(inBlks, st.osrEnterRaw[j])
	}
	if len(inBlks) > 0 {
		phi.LLVMValue().AddIncoming(inVals, inBlks)
	}
}

func (p *context) coroV2SetInlineHint(fn llssa.Function) {
	fn.LLVMValue().AddFunctionAttr(p.prog.LLVMContext().CreateEnumAttribute(llvm.AttributeKindID("inlinehint"), 0))
}

func (p *context) coroV2SetAlwaysInline(fn llssa.Function) {
	fn.LLVMValue().AddFunctionAttr(p.prog.LLVMContext().CreateEnumAttribute(llvm.AttributeKindID("alwaysinline"), 0))
}

// coroV2PlainInlineLevel returns 2 (alwaysinline) for tiny acyclic non-recursive
// Plain functions (e.g. slices.Grow, uintSet.insert, cmp.Or, atomic.Pointer)
// that LLVM's -Os OptSizeThreshold would otherwise leave uninlined, 1 (inlinehint)
// for slightly larger compact acyclic Plain helpers, and 0 otherwise.
func coroV2PlainInlineLevel(f *ssa.Function) int {
	if f == nil || len(f.Blocks) == 0 || len(f.Blocks) > 12 {
		return 0
	}
	if f.Name() == "init" || strings.HasPrefix(f.Name(), "init$") || f.Name() == "main" {
		return 0
	}
	live := corov2.LiveBlocks(f)
	liveBlks, liveInstrs := 0, 0
	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		liveBlks++
		for _, succ := range blk.Succs {
			if live[succ.Index] && succ.Dominates(blk) {
				return 0
			}
		}
		for _, ins := range blk.Instrs {
			if _, isDbg := ins.(*ssa.DebugRef); isDbg {
				continue
			}
			liveInstrs++
			if liveInstrs > 64 {
				return 0
			}
			switch iv := ins.(type) {
			case *ssa.Defer, *ssa.Go, *ssa.Send, *ssa.Select, *ssa.RunDefers:
				return 0
			case *ssa.Call:
				if iv.Call.StaticCallee() == f {
					return 0
				}
			}
		}
	}
	if liveBlks == 0 {
		return 0
	}
	if liveBlks <= 6 && liveInstrs <= 24 {
		return 3
	}
	if liveBlks <= 8 && liveInstrs <= 40 {
		return 2
	}
	return 1
}

// tryCoroV2InlineSingleAllocCtor promotes a call to a small 1-block Plain
// constructor (e.g. json.NewEncoder, bytes.NewReader) into a frame/stack-local
// AllocEntry slot when interprocedural escape analysis proves the returned
// pointer does not escape the caller.
func (p *context) tryCoroV2InlineSingleAllocCtor(b llssa.Builder, call *ssa.Call) (llssa.Expr, bool) {
	if !p.coroV2Enabled() || disableInline || p.coroV2InAvailExt || call == nil || call.Call.IsInvoke() {
		return llssa.Nil, false
	}
	if p.options.Debug || p.options.DebugSymbols {
		return llssa.Nil, false
	}
	st := p.coroV2
	if st != nil && st.tailOnly {
		return llssa.Nil, false
	}
	rawCallee := call.Call.StaticCallee()
	if rawCallee == nil || rawCallee == p.goFn || rawCallee.Pkg == nil || rawCallee.Pkg.Pkg == nil {
		return llssa.Nil, false
	}
	callee := p.resolveNonRedirectedGoCallee(rawCallee)
	if callee == nil || callee == p.goFn || callee.Pkg == nil || callee.Pkg.Pkg == nil {
		return llssa.Nil, false
	}
	pkgPath := llssa.PathOf(callee.Pkg.Pkg)
	if corov2.IsRuntimeCorePkg(pkgPath) || pkgPath == "unsafe" || pkgPath == "C" || pkgPath == "runtime" || pkgPath == "syscall" {
		return llssa.Nil, false
	}
	if len(callee.Blocks) != 1 || len(callee.FreeVars) > 0 || callee.Recover != nil || callee.Synthetic != "" ||
		isCgoExternSymbol(callee) || hasNoInlineDirective(callee) || p.funcKind(callee) != fnNormal ||
		p.coroV2FuncIsAsync(callee) || len(callee.Params) != len(call.Call.Args) {
		return llssa.Nil, false
	}
	if _, _, ftype := p.funcName(callee); ftype != goFunc {
		return llssa.Nil, false
	}
	blk := callee.Blocks[0]
	if len(blk.Instrs) == 0 || len(blk.Instrs) > 32 {
		return llssa.Nil, false
	}
	retIns, ok := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return)
	if !ok || len(retIns.Results) != 1 {
		return llssa.Nil, false
	}
	alloc, ok := retIns.Results[0].(*ssa.Alloc)
	if !ok || !alloc.Heap || alloc.Block() != blk {
		return llssa.Nil, false
	}
	ptrTy, ok := p.patchType(alloc.Type()).(*types.Pointer)
	if !ok || !types.Identical(ptrTy, p.patchType(call.Type())) {
		return llssa.Nil, false
	}
	for i, param := range callee.Params {
		if !types.Identical(p.patchType(param.Type()), p.patchType(call.Call.Args[i].Type())) {
			return llssa.Nil, false
		}
	}
	elem := p.type_(ptrTy.Elem(), llssa.InGo)
	if sz := p.prog.SizeOf(elem); sz == 0 || sz > 512 {
		return llssa.Nil, false
	}
	// Verify every instruction in the constructor is pure and cannot leak alloc.
	derived := map[ssa.Value]bool{alloc: true}
	var ops []*ssa.Value
	for _, ins := range blk.Instrs[:len(blk.Instrs)-1] {
		switch iv := ins.(type) {
		case *ssa.DebugRef:
			continue
		case *ssa.Alloc:
			if iv != alloc {
				return llssa.Nil, false
			}
		case *ssa.FieldAddr:
			if derived[iv.X] {
				derived[iv] = true
			}
		case *ssa.Store:
			if derived[iv.Val] || !derived[iv.Addr] {
				return llssa.Nil, false
			}
		case *ssa.UnOp:
			if iv.Op == token.ARROW {
				return llssa.Nil, false
			}
			if derived[iv.X] && iv.Op != token.MUL {
				return llssa.Nil, false
			}
		case *ssa.BinOp:
			if iv.Op == token.QUO || iv.Op == token.REM || derived[iv.X] || derived[iv.Y] {
				return llssa.Nil, false
			}
		case *ssa.Convert, *ssa.ChangeType, *ssa.ChangeInterface, *ssa.MakeInterface, *ssa.Extract, *ssa.Field:
			ops = ins.Operands(ops[:0])
			for _, op := range ops {
				if op != nil && derived[*op] {
					return llssa.Nil, false
				}
			}
		case *ssa.Call:
			if iv.Call.IsInvoke() {
				return llssa.Nil, false
			}
			for _, arg := range iv.Call.Args {
				if derived[arg] {
					return llssa.Nil, false
				}
			}
			switch cv := iv.Call.Value.(type) {
			case *ssa.Builtin:
				if cv.Name() != "len" && cv.Name() != "cap" {
					return llssa.Nil, false
				}
			case *ssa.Function:
				if cv == callee || cv == p.goFn || cv.Pkg == nil || cv.Pkg.Pkg == nil {
					return llssa.Nil, false
				}
				if isCgoExternSymbol(cv) || p.funcKind(cv) != fnNormal || p.coroV2FuncIsAsync(cv) {
					return llssa.Nil, false
				}
				if _, _, cf := p.funcName(cv); cf != goFunc {
					return llssa.Nil, false
				}
			default:
				return llssa.Nil, false
			}
		default:
			return llssa.Nil, false
		}
	}
	if st != nil && st.fastBlks != nil && st.fastBlks[call.Block().Index] {
		if !coroV2ValueStaysInBlocks(call, st.fastBlks) {
			return llssa.Nil, false
		}
	}
	inLoop := isBlockInLoop(call.Block())
	frameLocal := st != nil && st.coro != nil && (st.fastBlks == nil || !st.fastBlks[call.Block().Index])
	if !p.coroV2ValueDoesNotEscapeEx(call, 0, frameLocal, inLoop, nil) {
		return llssa.Nil, false
	}

	// Evaluate caller arguments before mutating bvals, allocate slot in entry
	// block, and zero-initialize at the call site (sound even inside loops).
	argVals := make([]llssa.Expr, len(call.Call.Args))
	for i, arg := range call.Call.Args {
		argVals[i] = p.compileValue(b, arg)
	}
	slot := b.AllocEntry(elem)
	b.Store(slot, p.prog.Zero(elem))

	for i, param := range callee.Params {
		p.bvals[param] = argVals[i]
	}
	p.bvals[alloc] = slot
	defer func() {
		for _, param := range callee.Params {
			delete(p.bvals, param)
		}
		for _, ins := range blk.Instrs {
			if val, ok := ins.(ssa.Value); ok {
				delete(p.bvals, val)
			}
		}
	}()
	for _, ins := range blk.Instrs[:len(blk.Instrs)-1] {
		if ins == alloc {
			continue
		}
		if _, isDbg := ins.(*ssa.DebugRef); isDbg {
			continue
		}
		p.compileInstr(b, ins)
	}
	return slot, true
}

type coroV2StaticVarargsPlan struct {
	initInstrs []ssa.Instruction
}

// planCoroV2StaticConstVarargs promotes heap-allocated read-only constant/global
// varargs arrays (e.g. [1]Options{DefaultOptionsV1()} in encoding/json.Marshal
// and Unmarshal) into a lock-free once-initialized private global so repeated
// calls perform zero heap allocation even in tailOnly Async wrappers.
func (p *context) planCoroV2StaticConstVarargs(f *ssa.Function) {
	if f == nil || len(f.Blocks) == 0 || p.coroV2InAvailExt {
		return
	}
	for _, blk := range f.Blocks {
		if len(blk.Instrs) == 0 {
			continue
		}
		posOf := make(map[ssa.Instruction]int, len(blk.Instrs))
		for idx, ins := range blk.Instrs {
			posOf[ins] = idx
		}
		for _, ins := range blk.Instrs {
			v, ok := ins.(*ssa.Alloc)
			if !ok || !v.Heap {
				continue
			}
			plan := p.tryPlanCoroV2StaticConstVarargs(v, blk, posOf)
			if plan == nil {
				continue
			}
			if p.coroV2StaticVarargs == nil {
				p.coroV2StaticVarargs = make(map[*ssa.Alloc]*coroV2StaticVarargsPlan)
				p.coroV2StaticVarargsSkip = make(map[ssa.Instruction]bool)
			}
			p.coroV2StaticVarargs[v] = plan
			for _, skipIns := range plan.initInstrs {
				p.coroV2StaticVarargsSkip[skipIns] = true
			}
		}
	}
}

func (p *context) tryPlanCoroV2StaticConstVarargs(v *ssa.Alloc, blk *ssa.BasicBlock, posOf map[ssa.Instruction]int) *coroV2StaticVarargsPlan {
	ptrTy, ok := v.Type().(*types.Pointer)
	if !ok {
		return nil
	}
	arrTy, ok := types.Unalias(ptrTy.Elem()).Underlying().(*types.Array)
	if !ok || arrTy.Len() <= 0 || arrTy.Len() > 4 {
		return nil
	}
	elem := p.type_(ptrTy.Elem(), llssa.InGo)
	if sz := p.prog.SizeOf(elem); sz == 0 || sz > 64 {
		return nil
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) == 0 {
		return nil
	}
	var sliceInstr *ssa.Slice
	var callInstr *ssa.Call
	var callArgIdx int
	seenIdx := make(map[int64]bool, arrTy.Len())
	initSet := make(map[ssa.Instruction]bool)
	var storeVals []ssa.Value

	for _, ref := range refs {
		if ref.Block() != blk {
			return nil
		}
		switch r := ref.(type) {
		case *ssa.IndexAddr:
			if r.X != v {
				return nil
			}
			cIdx, ok := r.Index.(*ssa.Const)
			if !ok || cIdx.Value == nil {
				return nil
			}
			idxVal, exact := constant.Int64Val(cIdx.Value)
			if !exact || idxVal < 0 || idxVal >= arrTy.Len() || seenIdx[idxVal] {
				return nil
			}
			seenIdx[idxVal] = true
			idxRefs, ok := nonDebugReferrers(r)
			if !ok || len(idxRefs) != 1 {
				return nil
			}
			st, ok := idxRefs[0].(*ssa.Store)
			if !ok || st.Block() != blk || st.Addr != r || st.Val == r || st.Val == v {
				return nil
			}
			initSet[r] = true
			initSet[st] = true
			storeVals = append(storeVals, st.Val)
		case *ssa.Slice:
			if r.X != v || r.Low != nil || r.High != nil || r.Max != nil || sliceInstr != nil {
				return nil
			}
			sliceInstr = r
			slRefs, ok := nonDebugReferrers(r)
			if !ok || len(slRefs) != 1 {
				return nil
			}
			call, ok := slRefs[0].(*ssa.Call)
			if !ok || call.Block() != blk || call.Call.IsInvoke() {
				return nil
			}
			found := -1
			for ai, a := range call.Call.Args {
				if a == r {
					if found >= 0 {
						return nil
					}
					found = ai
				}
			}
			if found < 0 {
				return nil
			}
			callInstr = call
			callArgIdx = found
		default:
			return nil
		}
	}
	if sliceInstr == nil || callInstr == nil || len(storeVals) == 0 {
		return nil
	}
	callPos := posOf[callInstr]
	for ins := range initSet {
		if posOf[ins] >= callPos {
			return nil
		}
	}
	callee := callInstr.Call.StaticCallee()
	if callee == nil {
		return nil
	}
	callee = p.resolveNonRedirectedGoCallee(callee)
	if callee == nil || callArgIdx >= len(callee.Params) {
		return nil
	}
	if !p.coroV2SliceParamReadOnly(callee.Params[callArgIdx], 0, nil) {
		return nil
	}

	// Verify every stored value is static/constant and collect any single-use
	// defining instructions in blk into initSet so they run only once.
	var collectCone func(val ssa.Value) bool
	collectCone = func(val ssa.Value) bool {
		if !p.coroV2IsStaticConstValue(val, 0) {
			return false
		}
		ins, isIns := val.(ssa.Instruction)
		if !isIns {
			return true
		}
		if ins.Block() != blk {
			return false
		}
		if initSet[ins] {
			return true
		}
		// Must not overlap with an already-planned static varargs alloc.
		if p.coroV2StaticVarargsSkip != nil && p.coroV2StaticVarargsSkip[ins] {
			return false
		}
		if posOf[ins] >= callPos {
			return false
		}
		// Ensure all non-debug referrers of ins stay inside initSet.
		iRefs, ok := nonDebugReferrers(val)
		if !ok || len(iRefs) == 0 {
			return false
		}
		for _, ir := range iRefs {
			if !initSet[ir] {
				return false
			}
		}
		initSet[ins] = true
		var ops []*ssa.Value
		ops = ins.Operands(ops)
		for _, opPtr := range ops {
			if opPtr == nil || *opPtr == nil {
				continue
			}
			op := *opPtr
			if call, isCall := ins.(*ssa.Call); isCall && op == call.Call.Value {
				continue
			}
			if !collectCone(op) {
				return false
			}
		}
		return true
	}
	for _, sv := range storeVals {
		if !collectCone(sv) {
			return nil
		}
	}

	initInstrs := make([]ssa.Instruction, 0, len(initSet))
	for _, ins := range blk.Instrs {
		if initSet[ins] {
			initInstrs = append(initInstrs, ins)
		}
	}
	return &coroV2StaticVarargsPlan{initInstrs: initInstrs}
}

func (p *context) coroV2IsStaticConstValue(val ssa.Value, depth int) bool {
	if val == nil || depth > 4 {
		return false
	}
	switch v := val.(type) {
	case *ssa.Const, *ssa.Global, *ssa.Function:
		return true
	case *ssa.MakeInterface:
		return p.coroV2IsStaticConstValue(v.X, depth+1)
	case *ssa.ChangeType:
		return p.coroV2IsStaticConstValue(v.X, depth+1)
	case *ssa.ChangeInterface:
		return p.coroV2IsStaticConstValue(v.X, depth+1)
	case *ssa.Convert:
		return p.coroV2IsStaticConstValue(v.X, depth+1)
	case *ssa.FieldAddr:
		return p.coroV2IsStaticConstValue(v.X, depth+1)
	case *ssa.IndexAddr:
		_, ok := v.Index.(*ssa.Const)
		return ok && p.coroV2IsStaticConstValue(v.X, depth+1)
	case *ssa.Call:
		if v.Call.IsInvoke() || len(v.Call.Args) != 0 {
			return false
		}
		callee := v.Call.StaticCallee()
		if callee == nil {
			return false
		}
		callee = p.resolveNonRedirectedGoCallee(callee)
		if callee == nil || len(callee.Blocks) != 1 || p.coroV2FuncIsAsync(callee) {
			return false
		}
		blk := callee.Blocks[0]
		if len(blk.Instrs) == 0 {
			return false
		}
		ret, ok := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return)
		if !ok || len(ret.Results) != 1 {
			return false
		}
		for _, ins := range blk.Instrs[:len(blk.Instrs)-1] {
			switch ins.(type) {
			case *ssa.DebugRef, *ssa.MakeInterface, *ssa.ChangeType, *ssa.ChangeInterface, *ssa.Convert, *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Call:
			default:
				return false
			}
		}
		return p.coroV2IsStaticConstValue(ret.Results[0], depth+1)
	default:
		return false
	}
}

func (p *context) coroV2SliceParamReadOnly(root ssa.Value, depth int, visiting map[*ssa.Parameter]bool) bool {
	if depth > 6 {
		return false
	}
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
			case *ssa.Phi:
				if !seen[r] {
					seen[r] = true
					work = append(work, r)
				}
			case *ssa.IndexAddr:
				if r.X != cur {
					return false
				}
				// Element address may only be loaded (read by value), never stored or escaped.
				idxRefs, ok := nonDebugReferrers(r)
				if !ok {
					return false
				}
				for _, ir := range idxRefs {
					un, ok := ir.(*ssa.UnOp)
					if !ok || un.Op != token.MUL || un.X != r {
						return false
					}
				}
			case *ssa.BinOp:
				if r.Op != token.EQL && r.Op != token.NEQ {
					return false
				}
			case *ssa.Call:
				if r.Call.IsInvoke() {
					return false
				}
				if bi, ok := r.Call.Value.(*ssa.Builtin); ok {
					switch bi.Name() {
					case "len", "cap":
						continue
					default:
						return false
					}
				}
				if r.Call.Value == cur {
					return false
				}
				callee := r.Call.StaticCallee()
				if callee == nil {
					return false
				}
				callee = p.resolveNonRedirectedGoCallee(callee)
				if callee == nil {
					return false
				}
				for i, arg := range r.Call.Args {
					if arg != cur {
						continue
					}
					if i >= len(callee.Params) {
						return false
					}
					param := callee.Params[i]
					if visiting != nil && visiting[param] {
						continue
					}
					if visiting == nil {
						visiting = make(map[*ssa.Parameter]bool, 8)
					}
					visiting[param] = true
					ok := p.coroV2SliceParamReadOnly(param, depth+1, visiting)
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
