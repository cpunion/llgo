package cl

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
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
	tailOnly     bool
	tailCalls    map[*ssa.Call]bool
	tailBlocks   map[*ssa.BasicBlock]bool
	preemptValue map[coroV2LatchValue]llssa.Expr

	readonlyCaptured map[*ssa.Alloc]ssa.Value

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

	// On-Stack-Replacement (OSR) Fast-Path Wrapper: fn runs all pure blocks
	// reachable from Blocks[0] (including bounded pure stdlib loops and diamonds
	// where cold async blocks merge back into pure blocks) with zero coroutine
	// frame, tail-calling osrSlowFn only on entry to a non-pure slowEntry.
	osrFastPlan      *coroV2OSRPlan
	osrSlowFn        llssa.Function
	osrFastSlots     map[ssa.Value]coroV2OSRSlot
	osrExitRaw       []llvm.BasicBlock
	osrExitBlks      []llssa.BasicBlock
	osrExitPhis      map[*ssa.Phi]llvm.Value
	osrSlowPlan      *coroV2OSRPlan
	osrSlowSlots     map[ssa.Value]coroV2OSRSlot
	osrEnterRaw      []llvm.BasicBlock
	osrSlowSePhiVals []llssa.Expr
}

type coroV2OSRSlot struct {
	ptr llvm.Value
	ty  llssa.Type
}

type coroV2OSRPlan struct {
	live         []bool
	fastBlks     []bool
	slowEntries  []*ssa.BasicBlock
	slowEntryID  map[*ssa.BasicBlock]int
	slowReach    []bool
	osrVals      []ssa.Value
	osrValIdx    map[ssa.Value]int
	osrValShared []bool
	sePhis       []*ssa.Phi
	sePhiIdx     map[*ssa.Phi]int
	osrSig       *types.Signature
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
	liveAcross    []ssa.Value
	roParamAllocs []coroV2ROParamAlloc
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
		coro:      coro,
		fn:        fn,
		goFn:      f,
		origSig:   sig,
		lpadBlk:   lpadBlk,
		unwindBlk: unwindBlk,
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

	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		for _, s := range blk.Succs {
			if s.Dominates(blk) {
				return nil, nil, nil, false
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
			case *ssa.Defer, *ssa.RunDefers, *ssa.Send, *ssa.Select, *ssa.Panic, *ssa.Range:
				// Exclude *ssa.Range because InitMapIter/InitStringIter captures the
				// native stack address of a stack alloca into an SSA value that must
				// survive across coro.begin into the loop header.
				return false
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
								acyclic := p.coroV2Analyzer.IsProvenAcyclicCall(f, cv)
								if !acyclic && allowStdlibSyncFast {
									acyclic = p.coroV2Analyzer.IsProvenStaticAcyclicCall(f, cv)
								}
								if !acyclic && p.coroV2IsSyncOnceDo(cv, &iv.Call) {
									var cbFn *ssa.Function
									switch cb := iv.Call.Args[1].(type) {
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
	if len(suspSites) == 0 || liveBlks > 40 || liveInstrs > 260 {
		return nil
	}

	// Find the unique earliest suspending call C: reachable from Blocks[0]
	// without crossing any other suspending block or panic block.
	var (
		callInstr *ssa.Call
		callBlk   *ssa.BasicBlock
		callIdx   int
		calleeSig *types.Signature
	)
	if len(suspSites) == 1 {
		callInstr = suspSites[0].call
		callBlk = suspSites[0].blk
		callIdx = suspSites[0].idx
		calleeSig = suspSites[0].sig
		if blkHasPanic[callBlk.Index] {
			return nil
		}
		for _, blk := range f.Blocks {
			if live[blk.Index] && blkHasPanic[blk.Index] {
				// handled below via cold post check if inside postBlks
			}
		}
	} else {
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
		for _, ss := range suspSites {
			if ss.blk == firstSuspBlk {
				if callInstr != nil {
					return nil // two suspending calls in callBlk itself
				}
				callInstr = ss.call
				callBlk = ss.blk
				callIdx = ss.idx
				calleeSig = ss.sig
			}
		}
	}
	if callInstr == nil || isBlockInLoop(callBlk) {
		return nil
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

	// Verify all secondary suspending/panic blocks lie strictly inside postBlks,
	// callBlk strictly dominates postBlks, and post-call size fits budget.
	hasColdPost := false
	coldBlk := make([]bool, n)
	for _, blk := range f.Blocks {
		if !live[blk.Index] || blk == callBlk {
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
	if postCount > 28 || postInstrs > 180 {
		return nil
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
	// checkConnErrorWriter.Write calling w.c.cancelCtx() on err != nil),
	// compute the strictly read-only/commit fast post-call DAG for fn; any edge
	// leaving fastPostBlks tail-calls suspFn(..., skipSusp=true) cleanly.
	var fastPostBlks []bool
	fnLive := live
	if hasColdPost {
		if resMode != llssa.CoroV2SyncResReuseCaller {
			return nil
		}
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
		usefulFP := make([]bool, n)
		hasFastRet := false
		for _, blk := range f.Blocks {
			if reachFP[blk.Index] && postCommit[blk.Index] && len(blk.Instrs) > 0 {
				if _, isRet := blk.Instrs[len(blk.Instrs)-1].(*ssa.Return); isRet {
					usefulFP[blk.Index] = true
					hasFastRet = true
				}
			}
		}
		if !hasFastRet {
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
	collectFromInstr := func(ins ssa.Instruction) bool {
		if _, isDbg := ins.(*ssa.DebugRef); isDbg {
			return true
		}
		for _, opPtr := range ins.Operands(opsBuf[:0]) {
			if opPtr == nil || *opPtr == nil {
				continue
			}
			val := *opPtr
			if val == callInstr || seenLive[val] {
				continue
			}
			switch v := val.(type) {
			case *ssa.Const, *ssa.Global, *ssa.Function, *ssa.Builtin:
				continue
			case *ssa.FreeVar:
				return false
			case *ssa.Parameter:
				seenLive[val] = true
				liveAcross = append(liveAcross, val)
			case ssa.Instruction:
				vb := v.Block()
				if vb == nil {
					return false
				}
				if vb == callBlk {
					if _, isPre := preCallIdx[val]; !isPre {
						continue
					}
				} else if postBlks[vb.Index] {
					continue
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
						continue
					}
					return false
				}
				seenLive[val] = true
				liveAcross = append(liveAcross, val)
			default:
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
	if len(liveAcross) > 8 {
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
		liveAcross:    liveAcross,
		roParamAllocs: roParamAllocs,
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
	p.coroV2 = &coroV2FuncState{
		fn:              fn,
		goFn:            f,
		origSig:         sig,
		lpadBlk:         lpadBlk,
		tailOnly:        true,
		syncFastPlan:    plan,
		syncSuspFn:      suspFn,
		syncDesc:        desc,
		syncFallbackRaw: fbRaw,
		syncFallbackBlk: fbBlk,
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
		if hasNonZeroRet {
			loaded = b.LLVMBuilder().CreateLoad(cRetTy.LLVMType(), slot, "corov2.susp.val")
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
				fnArg := p.compileValue(b, call.Args[1])
				b.EmitCoroV2SyncFastCall(
					st.fn, aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, []llssa.Expr{oncePtr, fnArg},
					plan.resMode, st.syncSuspFn, plan.suspSig, liveArgs, st.syncDesc, line, st.syncFallbackRaw,
				)
			})
			return llssa.Nil, true
		}
		args := p.compileValues(b, call.Args, kind)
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
			val := p.compileValue(b, fastEdges[0])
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
				eVals[i] = p.compileValue(b, fastEdges[i]).LLVMValue()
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
			trampVal = p.compileValue(b, fastEdges[0]).LLVMValue()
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
				tVals[i] = p.compileValue(b, fastEdges[i]).LLVMValue()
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
		inVals = append(inVals, p.compileValue(b, slowEdges[i]).LLVMValue())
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
		ib.CreateRet(llvm.ConstNull(ptrTy))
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
	needRecoverArm := !single
	if single {
		for _, site := range st.deferSites {
			if site.kind != coroDeferDirectPlain && !(site.kind == coroDeferBuiltin && site.builtinName != "recover") {
				needRecoverArm = true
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
			b.SetCoroV2ScratchBlock(deferPopBlk)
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

func (p *context) coroV2Defer(b llssa.Builder, v *ssa.Defer) {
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

	// Single-site defers need only the captures. A linked defer also stores
	// the previous node and the site ID for the dispatcher.
	single := !st.deferActive.IsNil()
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
				fnArg := p.compileValue(b, call.Args[1])
				st.coro.EmitCallAsync(aFn.LLVMValue(), aFn.LLVMType(), llvm.Value{}, origSig, []llssa.Expr{oncePtr, fnArg}, line, st.unwindBlk)
			})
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

// coroV2MaybePreemptBackEdge inserts a 1-load cooperative preemption check
// before any true loop back-edge (target dominates source) in an Async function.
func (p *context) coroV2MaybePreemptBackEdge(from *ssa.BasicBlock, pos token.Pos) {
	st := p.coroV2
	if st == nil || st.tailOnly || from == nil || (st.fastBlks != nil && st.fastBlks[from.Index]) {
		return
	}
	for _, header := range from.Succs {
		if !header.Dominates(from) {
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
	if p.coroV2AvailExtDepth >= 2 || fn.Pkg == nil || fn.Pkg == p.goPkg || fn.Pkg.Pkg == nil {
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

	live := corov2.LiveBlocks(resolved)
	liveBlks, liveInstrs := 0, 0
	hasBackEdge := false
	var ops []*ssa.Value
	for _, blk := range resolved.Blocks {
		if !live[blk.Index] {
			continue
		}
		liveBlks++
		if liveBlks > 24 {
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
			if liveInstrs > 135 {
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
					if cf != goFunc || len(cv.FreeVars) > 0 || isCgoExternSymbol(cv) || p.needsLinkOnce(cv) || p.funcKind(cv) != fnNormal || p.coroV2FuncIsAsync(cv) {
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
	tinyAcyclic := !hasBackEdge && liveBlks <= 3 && liveInstrs <= 20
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
func (p *context) coroV2OSRFastWrapperPlan(f *ssa.Function) *coroV2OSRPlan {
	if f == nil || len(f.Blocks) <= 1 || len(f.Blocks) > 200 || f.Recover != nil {
		return nil
	}
	if len(f.FreeVars) > 0 || f.Name() == "init" || strings.HasPrefix(f.Name(), "init$") {
		return nil
	}
	if p.pkg != nil && p.pkg.Path() == "main" && f.Name() == "main" {
		return nil
	}
	if funcHasDefer(f) || p.functionUsesRecover(f) {
		return nil
	}
	pkgPath := ""
	if f.Pkg != nil && f.Pkg.Pkg != nil {
		pkgPath = llssa.PathOf(f.Pkg.Pkg)
	} else if p.pkg != nil {
		pkgPath = p.pkg.Path()
	}
	if !corov2.IsLeafLoopPlainPkg(pkgPath) {
		return nil
	}
	if _, _, _, ok := p.coroV2TailOnlyCalls(f); ok {
		return nil
	}

	live := corov2.LiveBlocks(f)
	n := len(f.Blocks)
	pure := make([]bool, n)
	for _, blk := range f.Blocks {
		if !live[blk.Index] {
			continue
		}
		isPure := true
		for _, ins := range blk.Instrs {
			switch iv := ins.(type) {
			case *ssa.Defer, *ssa.RunDefers, *ssa.Go, *ssa.Send, *ssa.Select, *ssa.MakeClosure:
				isPure = false
			case *ssa.UnOp:
				if iv.Op == token.ARROW {
					isPure = false
				}
			case *ssa.Call:
				if iv.Call.IsInvoke() {
					isPure = false
					break
				}
				if p.funcKind(iv.Call.Value) == fnIgnore {
					break
				}
				switch cv := iv.Call.Value.(type) {
				case *ssa.Builtin:
					if cv.Name() == "recover" || cv.Name() == "ssa:deferstack" {
						isPure = false
					}
				case *ssa.Function:
					_, _, ftype := p.funcName(cv)
					switch ftype {
					case llgoAlloca, llgoAllocaCStr, llgoAllocaCStrs, llgoSigsetjmp:
						isPure = false
					case goFunc:
						if p.coroV2FuncIsAsync(cv) && !p.coroV2CanSpecializePlainCall(cv, &iv.Call) {
							isPure = false
						}
					}
				default:
					if _, ok := iv.Call.Value.Type().Underlying().(*types.Signature); ok {
						if !p.type_(iv.Call.Value.Type(), llssa.InGo).IsFuncPtr() {
							isPure = false
						}
					}
				}
			}
			if !isPure {
				break
			}
		}
		pure[blk.Index] = isPure
	}
	if !pure[0] {
		return nil
	}

	// BFS from Blocks[0] staying strictly inside pure blocks.
	fastBlks := make([]bool, n)
	fastBlks[0] = true
	q := []*ssa.BasicBlock{f.Blocks[0]}
	hasFastRet := false
	for len(q) > 0 {
		cur := q[0]
		q = q[1:]
		if len(cur.Instrs) > 0 {
			if _, isRet := cur.Instrs[len(cur.Instrs)-1].(*ssa.Return); isRet {
				hasFastRet = true
			}
		}
		for _, succ := range cur.Succs {
			if !live[succ.Index] || !corov2.LiveEdge(cur, succ) {
				continue
			}
			if pure[succ.Index] && !fastBlks[succ.Index] {
				fastBlks[succ.Index] = true
				q = append(q, succ)
			}
		}
	}
	if !hasFastRet {
		return nil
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
			if len(slowEntries) > 16 {
				return nil
			}
		}
	}
	if len(slowEntries) == 0 {
		return nil
	}

	// BFS from slowEntries along all live edges to find slowReach.
	slowReach := make([]bool, n)
	sq := make([]*ssa.BasicBlock, 0, len(slowEntries))
	for _, se := range slowEntries {
		slowReach[se.Index] = true
		sq = append(sq, se)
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
		return nil
	}
	hasOverlap := false
	for i := 0; i < n; i++ {
		if fastBlks[i] && slowReach[i] {
			hasOverlap = true
			break
		}
	}
	if !hasOverlap {
		// Non-overlapping fast prefix is already handled by FastWrapper / LazyEntry.
		return nil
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
					if alloc, isAlloc := edgeVal.(*ssa.Alloc); isAlloc && !alloc.Heap {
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

	osrValIdx := make(map[ssa.Value]int, 8)
	var osrVals []ssa.Value
	var osrValShared []bool
	var opsBuf [8]*ssa.Value
	recordVal := func(val ssa.Value, userBlk *ssa.BasicBlock, isPhiEdge bool) bool {
		if val == nil {
			return true
		}
		switch v := val.(type) {
		case *ssa.Parameter, *ssa.Const, *ssa.Global, *ssa.Function, *ssa.Builtin:
			return true
		case *ssa.FreeVar:
			return false
		case ssa.Instruction:
			defBlk := v.Block()
			if defBlk == nil {
				return false
			}
			if !fastBlks[defBlk.Index] {
				return true
			}
			if !isPhiEdge && defBlk == userBlk {
				// Defined earlier in the exact same slowReach block: always
				// recomputed locally before this use; never needs OSR transport.
				return true
			}
			if alloc, isAlloc := v.(*ssa.Alloc); isAlloc && !alloc.Heap {
				// Stack alloca from fastWrap cannot cross into osrFn frame.
				return false
			}
			if _, isTup := val.Type().(*types.Tuple); isTup {
				return false
			}
			if _, exists := osrValIdx[val]; !exists {
				osrValIdx[val] = len(osrVals)
				osrVals = append(osrVals, val)
				osrValShared = append(osrValShared, slowReach[defBlk.Index])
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
		for _, ins := range blk.Instrs {
			if _, isDbg := ins.(*ssa.DebugRef); isDbg {
				continue
			}
			if phi, isPhi := ins.(*ssa.Phi); isPhi {
				for i, pred := range blk.Preds {
					if !live[pred.Index] || !corov2.LiveEdge(pred, blk) || !slowReach[pred.Index] {
						continue
					}
					if !recordVal(phi.Edges[i], pred, true) {
						return nil
					}
				}
				continue
			}
			for _, opPtr := range ins.Operands(opsBuf[:0]) {
				if opPtr != nil && !recordVal(*opPtr, blk, false) {
					return nil
				}
			}
		}
	}
	if len(osrVals)+len(sePhis) > 20 {
		return nil
	}

	// Build OSR companion signature: (entryID int32, origParams..., osrVals..., sePhis...) -> origResults.
	origSig := p.patchType(f.Signature).(*types.Signature)
	paramVars := make([]*types.Var, 0, 1+len(f.Params)+len(osrVals)+len(sePhis))
	paramVars = append(paramVars, types.NewParam(token.NoPos, nil, "$entry", types.Typ[types.Int32]))
	for _, prm := range f.Params {
		paramVars = append(paramVars, types.NewParam(prm.Pos(), nil, prm.Name(), p.patchType(prm.Type())))
	}
	for i, v := range osrVals {
		paramVars = append(paramVars, types.NewParam(token.NoPos, nil, "$osr"+strconv.Itoa(i), p.patchType(v.Type())))
	}
	for i, phi := range sePhis {
		paramVars = append(paramVars, types.NewParam(token.NoPos, nil, "$phi"+strconv.Itoa(i), p.patchType(phi.Type())))
	}
	osrSig := types.NewSignatureType(nil, nil, nil, types.NewTuple(paramVars...), origSig.Results(), false)

	return &coroV2OSRPlan{
		live:         live,
		fastBlks:     fastBlks,
		slowEntries:  slowEntries,
		slowEntryID:  slowEntryID,
		slowReach:    slowReach,
		osrVals:      osrVals,
		osrValIdx:    osrValIdx,
		osrValShared: osrValShared,
		sePhis:       sePhis,
		sePhiIdx:     sePhiIdx,
		osrSig:       osrSig,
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

	ib := b.LLVMBuilder()
	fastSlots := make(map[ssa.Value]coroV2OSRSlot, len(plan.osrVals))
	for i, v := range plan.osrVals {
		ty := p.type_(v.Type(), llssa.InGo)
		llTy := ty.LLVMType()
		slot := ib.CreateAlloca(llTy, "corov2.osr.f"+strconv.Itoa(i))
		ib.CreateStore(llvm.ConstNull(llTy), slot)
		fastSlots[v] = coroV2OSRSlot{ptr: slot, ty: ty}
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
		fn:          fn,
		goFn:        f,
		origSig:     sig,
		lpadBlk:     lpadBlk,
		tailOnly:    true,
		osrFastPlan: plan,
		osrSlowFn:   osrFn,
		osrFastSlots: fastSlots,
		osrExitRaw:  exitRaw,
		osrExitBlks: exitBlks,
		osrExitPhis: exitPhis,
	}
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
			val := p.compileValue(b, phi.Edges[i])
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
	for j, se := range plan.slowEntries {
		exitBB := st.osrExitRaw[j]
		b.SetCoroV2ScratchBlock(exitBB)
		extra := make([]llvm.Value, 0, len(plan.osrVals)+len(plan.sePhis))
		for _, v := range plan.osrVals {
			slot := st.osrFastSlots[v]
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

	sePhiBase := osrBase + len(plan.osrVals)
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

	if len(plan.slowEntries) == 1 {
		ib.CreateBr(enterRaw[0])
	} else {
		entryID := osrFn.Param(0).LLVMValue()
		i32Ty := p.prog.Int32().LLVMType()
		sw := ib.CreateSwitch(entryID, enterRaw[0], len(plan.slowEntries))
		for j := 1; j < len(plan.slowEntries); j++ {
			sw.AddCase(llvm.ConstInt(i32Ty, uint64(j), false), enterRaw[j])
		}
	}

	p.coroV2 = &coroV2FuncState{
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
	}
}

func (p *context) coroV2PublishOSRSlot(b llssa.Builder, val ssa.Value, expr llssa.Expr) {
	st := p.coroV2
	if st == nil || expr.IsNil() || expr.LLVMValue().IsNil() {
		return
	}
	if st.osrFastSlots != nil {
		if slot, ok := st.osrFastSlots[val]; ok {
			b.LLVMBuilder().CreateStore(expr.LLVMValue(), slot.ptr)
		}
	}
	if st.osrSlowSlots != nil {
		if slot, ok := st.osrSlowSlots[val]; ok {
			b.LLVMBuilder().CreateStore(expr.LLVMValue(), slot.ptr)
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
			val = p.compileValue(b, edges[i])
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
