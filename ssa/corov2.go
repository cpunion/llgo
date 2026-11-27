package ssa

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"

	"github.com/xgo-dev/llvm"
)

// CoroV2LoweringPipeline lowers presplit LLVM coroutines for a single package
// module before normal LLVM optimization passes run.
const CoroV2LoweringPipeline = "coro-early,cgscc(coro-split,function(simplifycfg<no-simplify-cond-branch;no-speculate-blocks>)),coro-cleanup"

// CoroV2PostCleanupPipeline folds allocation branches exposed by coro-cleanup
// before default<O2> runs.
const CoroV2PostCleanupPipeline = "function<eager-inv>(early-cse,simplifycfg<no-simplify-cond-branch;no-speculate-blocks>),globaldce"

// Offsets of hot fields in runtime/internal/corov2.G.
// Must match runtime/internal/corov2/g.go!
const (
	CoroV2OffsetPreempt   = 0 // uint32
	CoroV2OffsetPanicking = 4 // uint8
	CoroV2OffsetGoexiting = 5 // uint8
	CoroV2OffsetCompleted = 6 // uint8
)

// CoroV2FrameSize is the byte size of runtime/internal/corov2.Frame:
//
//	{ Handle ptr, Parent ptr, Desc ptr, Line uint32, _pad uint32 }
//
// Allocated inline inside each coroutine frame so suspending requires zero
// extra heap allocations.
func (p Program) coroV2FrameType() llvm.Type {
	ptrTy := p.VoidPtr().ll
	i32Ty := p.tyInt32()
	return p.ctx.StructType([]llvm.Type{ptrTy, ptrTy, ptrTy, i32Ty}, false)
}

// CoroV2Builder manages LLVM 22 presplitcoroutine IR construction for one
// eager-start, null-on-sync-return Async function:
//
//	define ptr @fn$async([ptr swiftself/nest %env], ptr %g, ptr %res, goArgs...)
//
// Semantics:
//   - No initial suspend, no final suspend.
//   - Returning NULL means the call completed synchronously (result stored into
//     *%res if non-void).
//   - Returning non-NULL handle means the call suspended and already pushed its
//     inline Frame onto g's suspend chain.
//   - When a resumed frame finishes, it frees its arena memory, stores 1 into
//     g.Completed (offset 6), and executes llvm.coro.end.
type CoroV2Builder struct {
	b           Builder
	fn          Function
	gParam      llvm.Value
	resParam    llvm.Value
	descGlobal  llvm.Value // *corov2.FrameDesc constant global (may be null)
	id          llvm.Value // token from llvm.coro.id
	handle      llvm.Value // ptr from llvm.coro.begin
	resumedSlot llvm.Value // alloca i1: false in ramp, true once suspended
	frameSlot   llvm.Value // alloca %corov2.Frame: lives inside coro frame

	entryBlk   llvm.BasicBlock
	bodyStart  llvm.BasicBlock
	suspendBlk llvm.BasicBlock
	cleanupBlk llvm.BasicBlock
	retBlk     llvm.BasicBlock
	finished   bool
}

// CoroV2AsyncSig constructs the physical Go-level types.Signature for an Async
// function: func(g unsafe.Pointer, res unsafe.Pointer, goParams...) unsafe.Pointer.
// Closure env (if any) is attached via NewEnvFunc exactly like stock LLGo.
func CoroV2AsyncSig(orig *types.Signature) *types.Signature {
	ptrTy := types.Typ[types.UnsafePointer]
	var vars []*types.Var
	vars = append(vars,
		types.NewParam(token.NoPos, nil, "$g", ptrTy),
		types.NewParam(token.NoPos, nil, "$res", ptrTy),
	)
	if recv := orig.Recv(); recv != nil {
		vars = append(vars, recv)
	}
	in := orig.Params()
	for i := 0; i < in.Len(); i++ {
		vars = append(vars, in.At(i))
	}
	out := types.NewTuple(types.NewParam(token.NoPos, nil, "", ptrTy))
	return types.NewSignatureType(nil, nil, nil, types.NewTuple(vars...), out, false)
}

// NewCoroV2Func declares an Async coroutine function using the eager-start
// ABI: ([env], g ptr, res ptr, goParams...) -> ptr.
func (p Package) NewCoroV2Func(
	name string, origSig *types.Signature, env *types.Var, instantiated bool,
) Function {
	asyncSig := CoroV2AsyncSig(origSig)
	var fn Function
	if env != nil {
		fn = p.NewEnvFunc(name, asyncSig, InGo, env, instantiated)
	} else {
		fn = p.NewFuncEx(name, asyncSig, InGo, false, instantiated)
	}
	return fn
}

// BeginCoroV2 initializes fn as an LLVM 22 presplitcoroutine with eager start
// and null-on-sync-return semantics.
//
// Callers must invoke BeginCoroV2 on fn's entry block (index 0) AFTER placing
// any function-wide static allocas if desired, or allocate additional static
// allocas using CoroV2Builder.EntryAlloca (which always inserts at the top of
// the entry block before llvm.coro.id).
//
// Returns the builder positioned at bodyStart, ready for Go SSA blocks.
func (b Builder) BeginCoroV2(fn Function, gParam, resParam Expr, descGlobal llvm.Value, attachPersonality bool) *CoroV2Builder {
	prog := b.Prog
	ctx := prog.ctx

	// Mark presplitcoroutine attribute required by LLVM CoroSplit.
	presplitKind := llvm.AttributeKindID("presplitcoroutine")
	if presplitKind == 0 {
		panic(fmt.Sprintf("ssa: LLVM %s lacks presplitcoroutine attribute", llvm.Version))
	}
	fn.impl.AddFunctionAttr(ctx.CreateEnumAttribute(presplitKind, 0))

	if attachPersonality {
		pers := b.Pkg.coroV2PersonalityFunc()
		fn.impl.SetPersonality(pers)
	}

	entryBlk := b.impl.GetInsertBlock()
	allocBlk := ctx.AddBasicBlock(fn.impl, "corov2.alloc")
	beginBlk := ctx.AddBasicBlock(fn.impl, "corov2.begin")
	bodyStart := ctx.AddBasicBlock(fn.impl, "corov2.body")
	suspendBlk := ctx.AddBasicBlock(fn.impl, "corov2.suspend")
	cleanupBlk := ctx.AddBasicBlock(fn.impl, "corov2.cleanup")
	retBlk := ctx.AddBasicBlock(fn.impl, "corov2.ret")

	ptrTy := prog.VoidPtr().ll
	i1Ty := prog.Bool().ll
	i32Ty := prog.tyInt32()
	nullPtr := llvm.ConstNull(ptrTy)

	// Static allocas in entry BEFORE llvm.coro.id so CoroSplit can hoist them
	// into the coroutine frame cleanly.
	resumedSlot := b.impl.CreateAlloca(i1Ty, "corov2.resumed")
	b.impl.CreateStore(llvm.ConstInt(i1Ty, 0, false), resumedSlot)
	frameSlot := b.impl.CreateAlloca(prog.coroV2FrameType(), "corov2.frame")

	id := b.coroV2Intrinsic(
		"llvm.coro.id",
		ctx.TokenType(),
		[]llvm.Value{llvm.ConstInt(i32Ty, 16, false), nullPtr, nullPtr, nullPtr},
		"corov2.id",
	)
	needAlloc := b.coroV2Intrinsic(
		"llvm.coro.alloc",
		i1Ty,
		[]llvm.Value{id},
		"corov2.need_alloc",
	)
	b.impl.CreateCondBr(needAlloc, allocBlk, beginBlk)

	// corov2.alloc: allocate frame from per-G LIFO arena.
	b.impl.SetInsertPointAtEnd(allocBlk)
	uptrTy := prog.Uintptr().ll
	sz := b.coroV2Intrinsic("llvm.coro.size", uptrTy, nil, "corov2.size")
	al := b.coroV2Intrinsic("llvm.coro.align", uptrTy, nil, "corov2.align")
	allocFn, allocFnTy := b.Pkg.coroV2AllocHook()
	mem := b.impl.CreateCall(allocFnTy, allocFn, []llvm.Value{gParam.impl, sz, al}, "corov2.mem")
	b.impl.CreateBr(beginBlk)

	// corov2.begin: create handle and jump straight to bodyStart (eager start!).
	b.impl.SetInsertPointAtEnd(beginBlk)
	storage := b.impl.CreatePHI(ptrTy, "corov2.storage")
	storage.AddIncoming([]llvm.Value{nullPtr, mem}, []llvm.BasicBlock{entryBlk, allocBlk})
	hdl := b.coroV2Intrinsic("llvm.coro.begin", ptrTy, []llvm.Value{id, storage}, "corov2.hdl")
	b.impl.CreateBr(bodyStart)

	if descGlobal.IsNil() {
		descGlobal = nullPtr
	}

	c := &CoroV2Builder{
		b:           b,
		fn:          fn,
		gParam:      gParam.impl,
		resParam:    resParam.impl,
		descGlobal:  descGlobal,
		id:          id,
		handle:      hdl,
		resumedSlot: resumedSlot,
		frameSlot:   frameSlot,
		entryBlk:    entryBlk,
		bodyStart:   bodyStart,
		suspendBlk:  suspendBlk,
		cleanupBlk:  cleanupBlk,
		retBlk:      retBlk,
	}

	b.impl.SetInsertPointAtEnd(bodyStart)
	return c
}

// EntryAlloca inserts a static alloca at the very beginning of the coroutine's
// entry block (strictly before llvm.coro.id), guaranteeing CoroSplit safety.
func (c *CoroV2Builder) EntryAlloca(ty llvm.Type, name string) llvm.Value {
	savedBlk := c.b.impl.GetInsertBlock()
	first := c.entryBlk.FirstInstruction()
	if !first.IsNil() {
		c.b.impl.SetInsertPointBefore(first)
	} else {
		c.b.impl.SetInsertPointAtEnd(c.entryBlk)
	}
	v := c.b.impl.CreateAlloca(ty, name)
	if !savedBlk.IsNil() {
		c.b.impl.SetInsertPointAtEnd(savedBlk)
	}
	return v
}

// G returns the raw LLVM ptr value for %g.
func (c *CoroV2Builder) G() llvm.Value { return c.gParam }

// ResPtr returns the raw LLVM ptr value for %res.
func (c *CoroV2Builder) ResPtr() llvm.Value { return c.resParam }

// Handle returns the raw LLVM ptr coroutine handle.
func (c *CoroV2Builder) Handle() llvm.Value { return c.handle }

// BodyStart returns the basic block immediately after llvm.coro.begin.
func (c *CoroV2Builder) BodyStart() llvm.BasicBlock { return c.bodyStart }

// EmitSuspendPoint emits a non-final coroutine suspension point at the current
// builder insertion point:
//  1. Publishes this frame (c.frameSlot, c.handle, c.descGlobal, line) onto g's
//     suspend chain via __llgo_coro_push_frame.
//  2. Marks c.resumedSlot = true.
//  3. Calls llvm.coro.suspend(none, false):
//     - -1 (ramp/suspend): branches to corov2.suspend (returns %hdl).
//     -  0 (resumed):      continues at returned resumeBlk!
//     -  1 (destroyed):    branches to corov2.cleanup (frees frame & ends).
//
// Upon return, the builder insertion point is positioned at resumeBlk.
func (c *CoroV2Builder) EmitSuspendPoint(line uint32) llvm.BasicBlock {
	b := c.b
	prog := b.Prog
	ctx := prog.ctx

	pushFn, pushFnTy := b.Pkg.coroV2PushFrameHook()
	b.impl.CreateCall(pushFnTy, pushFn, []llvm.Value{
		c.gParam,
		c.frameSlot,
		c.handle,
		c.descGlobal,
		llvm.ConstInt(prog.tyInt32(), uint64(line), false),
	}, "")
	b.impl.CreateStore(llvm.ConstInt(prog.Bool().ll, 1, false), c.resumedSlot)

	tok := b.coroV2Intrinsic(
		"llvm.coro.suspend",
		prog.Byte().ll,
		[]llvm.Value{llvm.ConstNull(ctx.TokenType()), llvm.ConstInt(prog.Bool().ll, 0, false)},
		"corov2.susp",
	)
	resumeBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.resume")
	sw := b.impl.CreateSwitch(tok, c.suspendBlk, 2)
	sw.AddCase(llvm.ConstInt(prog.Byte().ll, 0, false), resumeBlk)
	sw.AddCase(llvm.ConstInt(prog.Byte().ll, 1, false), c.cleanupBlk)

	b.impl.SetInsertPointAtEnd(resumeBlk)
	return resumeBlk
}

// EmitAwaitChild emits the conditional suspend check after an eager-start
// Async call returned childHandle:
//
//	if childHandle != null { EmitSuspendPoint(line) }
//
// Positioned at the merge continuation block on return.
func (c *CoroV2Builder) EmitAwaitChild(childHandle llvm.Value, line uint32) llvm.BasicBlock {
	b := c.b
	ctx := b.Prog.ctx
	ptrTy := b.Prog.VoidPtr().ll

	suspEdge := ctx.AddBasicBlock(c.fn.impl, "corov2.await.susp")
	contBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.await.cont")

	isSusp := b.impl.CreateICmp(llvm.IntNE, childHandle, llvm.ConstNull(ptrTy), "corov2.is_susp")
	b.impl.CreateCondBr(isSusp, suspEdge, contBlk)

	b.impl.SetInsertPointAtEnd(suspEdge)
	c.EmitSuspendPoint(line)
	b.impl.CreateBr(contBlk)

	b.impl.SetInsertPointAtEnd(contBlk)
	return contBlk
}

// EmitPreemptCheck emits a single-load cooperative preemption check:
//
//	if *(uint32*)(%g + 0) != 0 { __llgo_coro_yield(%g); suspend }
func (c *CoroV2Builder) EmitPreemptCheck(line uint32) llvm.BasicBlock {
	b := c.b
	ctx := b.Prog.ctx
	i32Ty := b.Prog.tyInt32()

	preemptVal := b.impl.CreateLoad(i32Ty, c.gParam, "corov2.preempt")
	needYield := b.impl.CreateICmp(llvm.IntNE, preemptVal, llvm.ConstInt(i32Ty, 0, false), "corov2.need_yield")

	yieldBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.yield")
	contBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.yield.cont")
	b.impl.CreateCondBr(needYield, yieldBlk, contBlk)

	b.impl.SetInsertPointAtEnd(yieldBlk)
	yieldFn, yieldFnTy := b.Pkg.coroV2YieldHook()
	b.impl.CreateCall(yieldFnTy, yieldFn, []llvm.Value{c.gParam}, "")
	c.EmitSuspendPoint(line)
	b.impl.CreateBr(contBlk)

	b.impl.SetInsertPointAtEnd(contBlk)
	return contBlk
}

// EmitLoadPanicking loads g.Panicking (uint8 at offset 4) and returns an i1
// indicating whether panic/Goexit unwinding is active.
func (c *CoroV2Builder) EmitLoadPanicking() llvm.Value {
	b := c.b
	i8Ty := b.Prog.Byte().ll
	ptr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(b.Prog.tyInt32(), CoroV2OffsetPanicking, false),
	}, "corov2.panicking.ptr")
	val := b.impl.CreateLoad(i8Ty, ptr, "corov2.panicking")
	return b.impl.CreateICmp(llvm.IntNE, val, llvm.ConstInt(i8Ty, 0, false), "corov2.is_panicking")
}

// EmitReturn branches from the current block to the shared coroutine
// completion block (corov2.ret), optionally storing retVal into *%res first.
func (c *CoroV2Builder) EmitReturn(retVal llvm.Value) {
	if !retVal.IsNil() {
		c.b.impl.CreateStore(retVal, c.resParam)
	}
	c.b.impl.CreateBr(c.retBlk)
}

// Finish emits the corov2.ret, corov2.cleanup, and corov2.suspend epilogue
// blocks. Must be called exactly once after all body blocks are emitted.
func (c *CoroV2Builder) Finish() {
	if c.finished {
		return
	}
	c.finished = true

	b := c.b
	prog := b.Prog
	ctx := prog.ctx
	ptrTy := prog.VoidPtr().ll
	i8Ty := prog.Byte().ll
	i1Ty := prog.Bool().ll
	nullPtr := llvm.ConstNull(ptrTy)

	freeFn, freeFnTy := b.Pkg.coroV2FreeHook()

	// 1. corov2.ret: free frame if non-null, mark g.Completed=1 if resumed,
	// then merge into the single corov2.end block returning NULL.
	freeBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.free")
	doneBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.done")
	markBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.mark")
	doneExitBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.done.exit")
	endBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.end")

	b.impl.SetInsertPointAtEnd(c.retBlk)
	fmem := b.coroV2Intrinsic("llvm.coro.free", ptrTy, []llvm.Value{c.id, c.handle}, "corov2.fmem")
	fnn := b.impl.CreateICmp(llvm.IntNE, fmem, nullPtr, "corov2.fnn")
	b.impl.CreateCondBr(fnn, freeBlk, doneBlk)

	b.impl.SetInsertPointAtEnd(freeBlk)
	b.impl.CreateCall(freeFnTy, freeFn, []llvm.Value{c.gParam, fmem}, "")
	b.impl.CreateBr(doneBlk)

	b.impl.SetInsertPointAtEnd(doneBlk)
	wasRes := b.impl.CreateLoad(i1Ty, c.resumedSlot, "corov2.was_resumed")
	b.impl.CreateCondBr(wasRes, markBlk, doneExitBlk)

	b.impl.SetInsertPointAtEnd(markBlk)
	compPtr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(prog.tyInt32(), CoroV2OffsetCompleted, false),
	}, "corov2.completed.ptr")
	b.impl.CreateStore(llvm.ConstInt(i8Ty, 1, false), compPtr)
	b.impl.CreateBr(doneExitBlk)

	// 2. corov2.cleanup: external destroy path (frees frame and merges to doneExitBlk).
	cfreeBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.cleanup.free")

	b.impl.SetInsertPointAtEnd(c.cleanupBlk)
	cmem := b.coroV2Intrinsic("llvm.coro.free", ptrTy, []llvm.Value{c.id, c.handle}, "corov2.cmem")
	cnn := b.impl.CreateICmp(llvm.IntNE, cmem, nullPtr, "corov2.cnn")
	b.impl.CreateCondBr(cnn, cfreeBlk, doneExitBlk)

	b.impl.SetInsertPointAtEnd(cfreeBlk)
	b.impl.CreateCall(freeFnTy, freeFn, []llvm.Value{c.gParam, cmem}, "")
	b.impl.CreateBr(doneExitBlk)

	b.impl.SetInsertPointAtEnd(doneExitBlk)
	b.impl.CreateBr(endBlk)

	// 3. corov2.suspend: every suspend default edge lands here and merges into
	// corov2.end returning non-null handle.
	b.impl.SetInsertPointAtEnd(c.suspendBlk)
	b.impl.CreateBr(endBlk)

	// 4. Single llvm.coro.end fallthrough block:
	//    - Ramp sync completion returns NULL.
	//    - Ramp suspend returns %hdl (non-null).
	//    - .resume/.destroy clones turn llvm.coro.end into ret void.
	b.impl.SetInsertPointAtEnd(endBlk)
	retPhi := b.impl.CreatePHI(ptrTy, "corov2.retval")
	retPhi.AddIncoming([]llvm.Value{nullPtr, c.handle}, []llvm.BasicBlock{doneExitBlk, c.suspendBlk})
	b.coroV2Intrinsic("llvm.coro.end", prog.Void().ll, []llvm.Value{c.handle, llvm.ConstInt(i1Ty, 0, false), llvm.ConstNull(ctx.TokenType())}, "")
	b.impl.CreateRet(retPhi)
}

// EmitCoroV2Resume emits llvm.coro.resume(handle).
func (b Builder) EmitCoroV2Resume(handle llvm.Value) {
	b.coroV2Intrinsic("llvm.coro.resume", b.Prog.Void().ll, []llvm.Value{handle}, "")
}

// EmitCoroV2Destroy emits llvm.coro.destroy(handle).
func (b Builder) EmitCoroV2Destroy(handle llvm.Value) {
	b.coroV2Intrinsic("llvm.coro.destroy", b.Prog.Void().ll, []llvm.Value{handle}, "")
}

// LowerCoroV2Module runs LLVM 22's coroutine splitting pipeline on mod and
// verifies that no presplit llvm.coro.* intrinsics remain live.
func LowerCoroV2Module(prog Program, mod llvm.Module) error {
	mod.SetDataLayout(prog.DataLayout())
	mod.SetTarget(prog.Target().Spec().Triple)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		return fmt.Errorf("verify module before corov2 split: %w", err)
	}
	pbo := llvm.NewPassBuilderOptions()
	defer pbo.Dispose()
	if err := mod.RunPasses(CoroV2LoweringPipeline, prog.TargetMachine(), pbo); err != nil {
		return fmt.Errorf("run corov2 lowering pipeline: %w", err)
	}
	if err := mod.RunPasses(CoroV2PostCleanupPipeline, prog.TargetMachine(), pbo); err != nil {
		return fmt.Errorf("run corov2 post-cleanup pipeline: %w", err)
	}
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		return fmt.Errorf("verify module after corov2 split: %w", err)
	}
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if strings.HasPrefix(fn.Name(), "llvm.coro.") && !fn.FirstUse().IsNil() {
			return fmt.Errorf("corov2 intrinsic %q still has live uses after lowering", fn.Name())
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Low-level intrinsic and runtime hook declarations

func (b Builder) coroV2Intrinsic(base string, retTy llvm.Type, args []llvm.Value, name string) llvm.Value {
	mod := b.Pkg.mod
	fullName := base
	switch base {
	case "llvm.coro.size", "llvm.coro.align":
		if b.Prog.PointerSize() == 8 {
			fullName = base + ".i64"
		} else {
			fullName = base + ".i32"
		}
	}
	argTys := make([]llvm.Type, len(args))
	for i, a := range args {
		argTys[i] = a.Type()
	}
	fnTy := llvm.FunctionType(retTy, argTys, false)
	fn := mod.NamedFunction(fullName)
	if fn.IsNil() {
		fn = llvm.AddFunction(mod, fullName, fnTy)
	}
	return b.impl.CreateCall(fnTy, fn, args, name)
}

func (p Package) declareCoroV2Hook(name string, retTy llvm.Type, argTys []llvm.Type) (llvm.Value, llvm.Type) {
	fnTy := llvm.FunctionType(retTy, argTys, false)
	fn := p.mod.NamedFunction(name)
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, name, fnTy)
	}
	return fn, fnTy
}

func (p Package) coroV2AllocHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	uptrTy := p.Prog.Uintptr().ll
	return p.declareCoroV2Hook("__llgo_coro_alloc", ptrTy, []llvm.Type{ptrTy, uptrTy, uptrTy})
}

func (p Package) coroV2FreeHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_free", p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy})
}

func (p Package) coroV2PushFrameHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	i32Ty := p.Prog.tyInt32()
	return p.declareCoroV2Hook("__llgo_coro_push_frame", p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy, ptrTy, ptrTy, i32Ty})
}

func (p Package) coroV2YieldHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_yield", p.Prog.Void().ll, []llvm.Type{ptrTy})
}

func (p Package) coroV2PersonalityFunc() llvm.Value {
	fnTy := llvm.FunctionType(p.Prog.tyInt32(), nil, true)
	fn := p.mod.NamedFunction("__gcc_personality_v0")
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, "__gcc_personality_v0", fnTy)
	}
	return fn
}
