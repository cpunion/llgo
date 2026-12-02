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

// CoroV2PreSplitPipeline promotes non-escaping scalar allocas in presplit
// coroutines (excluding returns_twice and >64 KiB aggregate functions) before
// coro-split lays out coroutine frames.
//
// Deliberately uses mem2reg instead of sroa/early-cse/instsimplify:
//   - early-cse and instsimplify cause CoroSplit to eagerly load and spill
//     adjacent select receive slots before the case switch, which -O2 widens
//     into 128-bit SIMD loads/stores (ldr q0 / ext.16b / str q0) causing Apple
//     Silicon store-to-load forwarding stalls.
//   - sroa splits aggregate stores into insertvalue -> extractvalue -> store
//     chains, triggering an LLVM 22 CoroFrame escape-tracking blindspot that
//     can leave escaped allocas on the native stack across suspension points.
const CoroV2PreSplitPipeline = "function(mem2reg)"

// CoroV2SplitPipeline splits presplit coroutines and cleans up coro intrinsics.
const CoroV2SplitPipeline = "cgscc(coro-split,function(simplifycfg<no-simplify-cond-branch;no-speculate-blocks>)),coro-cleanup"

// CoroV2PostCleanupPipeline folds allocation branches exposed by coro-cleanup
// before default<O2> runs.
const CoroV2PostCleanupPipeline = "function<eager-inv>(early-cse,simplifycfg<no-simplify-cond-branch;no-speculate-blocks>),globaldce"

// Offsets of hot fields in runtime/internal/corov2.G.
// Must match runtime/internal/corov2/g.go!
const (
	CoroV2OffsetPreempt      = 0 // uint32
	CoroV2OffsetPanicking    = 4 // uint8
	CoroV2OffsetGoexiting    = 5 // uint8
	CoroV2OffsetCompleted    = 6 // uint8
	CoroV2OffsetPanicOnFault = 7 // uint8
	CoroV2OffsetSlabCur      = 8 // unsafe.Pointer (SlabEnd at 8+ptrSize, FaultJmp at 8+2*ptrSize)
)

// EnableCoroV2 enables Route B minimal stackless LLVM coroutine lowering.
func (p Program) EnableCoroV2(v bool) {
	p.enableCoroV2 = v
}

// CoroV2DarwinNoPtrBSSSection is the Mach-O zerofill section used on Darwin
// arm64 native CoroV2 builds for compiler-owned, zero-initialized globals
// proven to hold no GC pointers.
const CoroV2DarwinNoPtrBSSSection = "__DATA,__llgo_noptrbss,zerofill"

// CoroV2DarwinNoPtrDataSection is the Mach-O regular data section used on
// Darwin arm64 native CoroV2 builds for compiler-owned, statically initialized
// globals proven to hold no GC pointers.
const CoroV2DarwinNoPtrDataSection = "__DATA,__llgo_noptrdata"

// CoroV2Enabled reports whether Route B minimal stackless coroutines are active.
func (p Program) CoroV2Enabled() bool {
	return p.enableCoroV2
}

// CoroV2DarwinNoPtrBSS reports whether Darwin arm64 native CoroV2 noptrbss
// section placement is active for this Program.
func (p Program) CoroV2DarwinNoPtrBSS() bool {
	return p.enableCoroV2 &&
		p.target != nil &&
		p.target.Target == "" &&
		p.target.effectiveGOOS() == "darwin" &&
		p.target.effectiveGOARCH() == "arm64"
}

// LLVMContext returns the underlying LLVM context.
func (p Program) LLVMContext() llvm.Context { return p.ctx }

// coroV2RetType returns the lowered InGo LLGo return Type for Go signature sig,
// converting returned Go function values into {fn, env} closures just like
// Program.FuncDecl(..., InGo).
func (p Program) coroV2RetType(sig *types.Signature) Type {
	declSig := p.FuncDecl(sig, InGo).raw.Type.(*types.Signature)
	return p.retType(declSig)
}

// RetType returns the lowered InGo LLGo return Type for Go signature sig.
func (p Program) RetType(sig *types.Signature) Type { return p.coroV2RetType(sig) }

// LLVMType returns the underlying LLVM type.
func (t Type) LLVMType() llvm.Type { return t.ll }

// LLVMValue returns the underlying LLVM value.
func (e Expr) LLVMValue() llvm.Value { return e.impl }

// LLVMType returns the underlying LLVM type of e.
func (e Expr) LLVMType() llvm.Type { return e.Type.ll }

// IsClosure reports whether e is a Go function value / closure pair {code, env}.
func (e Expr) IsClosure() bool { return e.Type != nil && e.Type.kind == vkClosure }

// IsFuncPtr reports whether t is a raw C/ABI function pointer (//llgo:type C).
func (t Type) IsFuncPtr() bool { return t != nil && t.kind == vkFuncPtr }

// LLVMBuilder returns the underlying LLVM IR builder.
func (b Builder) LLVMBuilder() llvm.Builder { return b.impl }

// FirstLLVMBlock returns the first underlying LLVM basic block of a logical block.
func (b BasicBlock) FirstLLVMBlock() llvm.BasicBlock { return b.first }

// LastLLVMBlock returns the current tail LLVM basic block of a logical block.
func (b BasicBlock) LastLLVMBlock() llvm.BasicBlock { return b.last }

// WrapCoroV2RawBlock wraps a raw LLVM basic block as a logical BasicBlock so
// Jump/If helpers can branch directly to synthetic coroutine entry blocks.
func (fn Function) WrapCoroV2RawBlock(blk llvm.BasicBlock) BasicBlock {
	return &aBasicBlock{first: blk, last: blk, fn: fn, idx: -1}
}

// SetCoroV2RawBlock positions b at raw LLVM block blk and updates b.blk.last.
func (b Builder) SetCoroV2RawBlock(blk llvm.BasicBlock) {
	if b.blk != nil {
		b.blk.last = blk
	}
	b.impl.SetInsertPointAtEnd(blk)
}

// SetCoroV2ScratchBlock positions b at raw LLVM block blk using a detached
// logical BasicBlock so invoke continuations update the scratch block without
// mutating any Go SSA block or appending an empty LLVM block to the function.
func (b Builder) SetCoroV2ScratchBlock(blk llvm.BasicBlock) {
	b.blk = &aBasicBlock{first: blk, last: blk, fn: b.Func, idx: -1}
	b.impl.SetInsertPointAtEnd(blk)
}

// EmitCoroV2OSRSyncReentryGuard splits the current block so a loop-contained
// OSR sync-call block executes at most once on the native stack; any second
// entry branches to exitBB to tail-call the OSR coroutine companion.
func (b Builder) EmitCoroV2OSRSyncReentryGuard(fn Function, didSlot llvm.Value, exitBB llvm.BasicBlock) {
	prog := b.Prog
	ctx := prog.ctx
	i1Ty := prog.Bool().ll
	did := b.impl.CreateLoad(i1Ty, didSlot, "corov2.osr.did")
	runBB := ctx.AddBasicBlock(fn.impl, "corov2.osr.sync_run")
	b.impl.CreateCondBr(did, exitBB, runBB)
	b.impl.SetInsertPointAtEnd(runBB)
	if b.blk != nil {
		b.blk.last = runBB
	}
	b.impl.CreateStore(llvm.ConstInt(i1Ty, 1, false), didSlot)
}

// MakeRawExpr wraps a raw LLVM value with an LLGo Type.
func MakeRawExpr(v llvm.Value, t Type) Expr {
	return Expr{v, t}
}

// MakeCoroV2FuncValExpr builds a vkFuncDecl Expr whose LLVM value is the
// $async symbol of fn while carrying the original Go signature origSig on Type.
func MakeCoroV2FuncValExpr(prog Program, fn Function, origSig *types.Signature) Expr {
	declTy := prog.FuncDecl(origSig, InGo)
	return Expr{fn.impl, declTy}
}

func (p Program) coroV2FrameType() llvm.Type {
	ptrTy := p.VoidPtr().ll
	i32Ty := p.tyInt32()
	return p.ctx.StructType([]llvm.Type{ptrTy, ptrTy, ptrTy, i32Ty}, false)
}

func (p Program) coroV2SelectOpType() llvm.Type {
	ptrTy := p.VoidPtr().ll
	return p.ctx.StructType([]llvm.Type{ptrTy, ptrTy, p.Bool().ll}, false)
}

func (p Program) coroV2WaiterStorageType() llvm.Type {
	return llvm.ArrayType(p.Uintptr().ll, 8)
}

func (p Program) coroV2SelectStateStorageType() llvm.Type {
	return llvm.ArrayType(p.Uintptr().ll, 4)
}

func (p Program) coroV2TimerStorageType() llvm.Type {
	// Matches runtime/internal/corov2.Timer: 6*ptrSize + 24 bytes (72 on 64-bit,
	// 48 on 32-bit), 8-byte aligned.
	return llvm.ArrayType(p.tyInt64(), int(p.PointerSize()+3)-int(p.PointerSize()/4))
}

// CoroV2Builder manages LLVM 22 presplitcoroutine IR construction for one
// eager-start, null-on-sync-return Async function:
//
//	define ptr @fn$async([ptr swiftself/nest %env], ptr %g, ptr %res, goArgs...)
type CoroV2Builder struct {
	b             Builder
	fn            Function
	gParam        llvm.Value
	resParam      llvm.Value
	descGlobal    llvm.Value // *corov2.FrameDesc constant global (may be null)
	id            llvm.Value // token from llvm.coro.id
	handle        llvm.Value // ptr from llvm.coro.begin
	resumedSlot   llvm.Value // alloca i1: false in ramp, true once suspended
	frameSlot     llvm.Value // alloca %corov2.Frame: lives inside coro frame
	faultJmpArmed llvm.Value // optional alloca i1: true when g.FaultJmp was pushed
	savedFaultJmp llvm.Value // optional alloca ptr: previous g.FaultJmp
	suspSavedCur  llvm.Value // optional ptr: saved g.SlabCur for lazy .susp continuation

	// Shared per-coroutine scratch slots reused across mutually exclusive
	// sequential async operations (EmitCallAsync, EmitChanSend/Recv value,
	// EmitSleep timer) and channel waiters so large coroutines do not pay
	// one permanent frame slot per callsite.
	callResSlot     llvm.Value // placeholder alloca i8; upgraded to [maxSize x i8] in Finish()
	callResMaxSize  uint64
	callResMaxAlign int
	waiterSlot      llvm.Value // shared alloca coroV2WaiterStorageType for ChanSend/ChanRecv
	timerSlot       llvm.Value // placeholder alloca i8 for EmitSleep; merged into waiterSlot/callResSlot in Finish()
	ifaceDataSlot   llvm.Value // shared alloca ptr for direct-iface method call receiver boxing

	allocaBlk  llvm.BasicBlock // function entry block where static allocas live
	entryBlk   llvm.BasicBlock // block containing llvm.coro.id / alloc / begin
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
	if existing := p.fns[name]; existing != nil {
		return existing
	}
	asyncSig := CoroV2AsyncSig(origSig)
	var fn Function
	if env != nil {
		fn = p.NewEnvFunc(name, asyncSig, InGo, env, instantiated)
	} else {
		fn = p.NewFuncEx(name, asyncSig, InGo, false, instantiated)
	}
	fn.coroV2ParamOffset = 2
	fn.coroV2OrigSig = origSig
	return fn
}

// NewCoroV2SlowFunc declares the private/internal coroutine companion for a
// zero-frame Two-Phase Fast-Path wrapper. It shares the exact $async ABI and
// is marked noinline so LLVM keeps coroutine frame setup out of the fast entry.
func (p Package) NewCoroV2SlowFunc(
	name string, origSig *types.Signature, instantiated bool,
) Function {
	fn := p.NewCoroV2Func(name, origSig, nil, instantiated)
	if !instantiated {
		fn.impl.SetLinkage(llvm.InternalLinkage)
	}
	fn.Inline(NoInline)
	fn.impl.AddFunctionAttr(p.Prog.ctx.CreateEnumAttribute(llvm.AttributeKindID("cold"), 0))
	return fn
}

// EmitCoroV2PlainThunk emits a tiny non-coroutine $async adapter wrapping a
// Plain function so it can be called uniformly through funcvals, closures,
// interface method tables, and init/main dispatch.
//
//	define [linkonce_odr] ptr @foo$async([env], ptr %g, ptr %res, args...) personality @__gcc_personality_v0 {
//	  %r = invoke <ret> @foo([env], args...) to label %ok unwind label %lpad
//	ok:
//	  store <ret> %r, ptr %res
//	  ret ptr null
//	lpad:
//	  landingpad { ptr, i32 } cleanup
//	  ret ptr null
//	}
func (p Package) EmitCoroV2PlainThunk(
	asyncName string, origSig *types.Signature, plainFn Function, env *types.Var, linkOnce bool,
) Function {
	thunk := p.NewCoroV2Func(asyncName, origSig, env, linkOnce)
	if thunk.HasBody() {
		return thunk
	}
	if linkOnce {
		p.setODRLinkage(thunk.impl, llvm.LinkOnceODRLinkage)
	}
	thunk.MakeBlocks(1)
	prog := p.Prog
	ctx := prog.ctx
	b := thunk.NewBuilder()
	defer b.EndBuild()
	b.SetBlock(thunk.Block(0))

	thunk.impl.SetPersonality(p.coroV2PersonalityFunc())

	ptrTy := prog.VoidPtr().ll
	i32Ty := prog.tyInt32()
	nullPtr := llvm.ConstNull(ptrTy)

	// Collect physical arguments for plainFn: [env,] goArgs...
	nGoArgs := len(thunk.params) - 2
	var callArgs []llvm.Value
	if env != nil {
		callArgs = append(callArgs, thunk.impl.Param(0))
	}
	for i := 0; i < nGoArgs; i++ {
		callArgs = append(callArgs, thunk.Param(i).impl)
	}

	okBlk := ctx.AddBasicBlock(thunk.impl, "thunk.ok")
	lpadBlk := ctx.AddBasicBlock(thunk.impl, "thunk.lpad")

	inv := b.impl.CreateInvoke(plainFn.Type.ll, plainFn.impl, callArgs, okBlk, lpadBlk, "")
	if env != nil {
		prog.markClosureEnvCall(inv, 0)
	}

	b.impl.SetInsertPointAtEnd(okBlk)
	retTy := prog.coroV2RetType(origSig)
	if retTy != prog.Void() && prog.SizeOf(retTy) > 0 {
		resPtr := thunk.CoroV2ResParam().impl
		nonNullRes := b.impl.CreateICmp(llvm.IntNE, resPtr, nullPtr, "res.nonnull")
		storeBlk := ctx.AddBasicBlock(thunk.impl, "thunk.store")
		doneBlk := ctx.AddBasicBlock(thunk.impl, "thunk.done")
		b.impl.CreateCondBr(nonNullRes, storeBlk, doneBlk)

		b.impl.SetInsertPointAtEnd(storeBlk)
		b.impl.CreateStore(inv, resPtr)
		b.impl.CreateBr(doneBlk)

		b.impl.SetInsertPointAtEnd(doneBlk)
	}
	b.impl.CreateRet(nullPtr)

	b.impl.SetInsertPointAtEnd(lpadBlk)
	lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	lp := b.impl.CreateLandingPad(lpTy, 0, "lp")
	lp.SetCleanup(true)
	b.impl.CreateRet(nullPtr)

	return thunk
}

// EmitCoroV2PlainGoTrampoline emits a minimal non-coroutine entry trampoline
// func(g, res, arg) -> null that invokes a 0-argument Plain function directly
// (passing arg as its closure env if hasEnv is true). Avoiding presplitcoroutine
// here eliminates frame allocation/free overhead for non-suspending goroutines.
func (p Package) EmitCoroV2PlainGoTrampoline(name string, plainFn Function, hasEnv bool) Function {
	trampSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewParam(token.NoPos, nil, "$arg", types.Typ[types.UnsafePointer])),
		nil, false)
	tramp := p.NewCoroV2Func(name, trampSig, nil, false)
	tramp.MakeBlocks(1)
	prog := p.Prog
	ctx := prog.ctx
	b := tramp.NewBuilder()
	defer b.EndBuild()
	b.SetBlock(tramp.Block(0))

	tramp.impl.SetPersonality(p.coroV2PersonalityFunc())

	ptrTy := prog.VoidPtr().ll
	i32Ty := prog.tyInt32()
	nullPtr := llvm.ConstNull(ptrTy)

	var callArgs []llvm.Value
	if hasEnv {
		callArgs = []llvm.Value{tramp.Param(0).impl}
	}
	okBlk := ctx.AddBasicBlock(tramp.impl, "go.ok")
	lpadBlk := ctx.AddBasicBlock(tramp.impl, "go.lpad")
	inv := b.impl.CreateInvoke(plainFn.Type.ll, plainFn.impl, callArgs, okBlk, lpadBlk, "")
	if hasEnv {
		prog.markClosureEnvCall(inv, 0)
	}

	b.impl.SetInsertPointAtEnd(okBlk)
	b.impl.CreateRet(nullPtr)

	b.impl.SetInsertPointAtEnd(lpadBlk)
	lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	lp := b.impl.CreateLandingPad(lpTy, 0, "lp")
	lp.SetCleanup(true)
	b.impl.CreateRet(nullPtr)
	return tramp
}

// EmitCoroV2PlainGoArg1Trampoline emits a minimal non-coroutine entry
// trampoline func(g, res, arg) -> null invoking a 1-pointer-argument Plain
// function directly (e.g. (*sync.WaitGroup).Done(&wg) or go f(ptr)) with zero
// closure or startup-record heap allocation.
func (p Package) EmitCoroV2PlainGoArg1Trampoline(name string, plainFn Function) Function {
	trampSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewParam(token.NoPos, nil, "$arg", types.Typ[types.UnsafePointer])),
		nil, false)
	tramp := p.NewCoroV2Func(name, trampSig, nil, false)
	tramp.MakeBlocks(1)
	prog := p.Prog
	ctx := prog.ctx
	b := tramp.NewBuilder()
	defer b.EndBuild()
	b.SetBlock(tramp.Block(0))

	tramp.impl.SetPersonality(p.coroV2PersonalityFunc())

	ptrTy := prog.VoidPtr().ll
	i32Ty := prog.tyInt32()
	nullPtr := llvm.ConstNull(ptrTy)

	okBlk := ctx.AddBasicBlock(tramp.impl, "go.ok")
	lpadBlk := ctx.AddBasicBlock(tramp.impl, "go.lpad")
	b.impl.CreateInvoke(plainFn.Type.ll, plainFn.impl, []llvm.Value{tramp.Param(0).impl}, okBlk, lpadBlk, "")

	b.impl.SetInsertPointAtEnd(okBlk)
	b.impl.CreateRet(nullPtr)

	b.impl.SetInsertPointAtEnd(lpadBlk)
	lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	lp := b.impl.CreateLandingPad(lpTy, 0, "lp")
	lp.SetCleanup(true)
	b.impl.CreateRet(nullPtr)
	return tramp
}

// EmitCoroV2AsyncGoTrampoline emits a minimal non-coroutine tail trampoline
// func(g, res, arg) -> hdl calling a 0-argument Async function (optionally
// passing arg as its closure env) and returning its coroutine handle directly.
// Skipping presplitcoroutine eliminates one coroutine frame per goroutine.
func (p Package) EmitCoroV2AsyncGoTrampoline(name string, asyncFn Function, hasEnv bool) Function {
	trampSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewParam(token.NoPos, nil, "$arg", types.Typ[types.UnsafePointer])),
		nil, false)
	tramp := p.NewCoroV2Func(name, trampSig, nil, false)
	tramp.MakeBlocks(1)
	prog := p.Prog
	b := tramp.NewBuilder()
	defer b.EndBuild()
	b.SetBlock(tramp.Block(0))

	nullPtr := llvm.ConstNull(prog.VoidPtr().ll)
	var callArgs []llvm.Value
	if hasEnv {
		callArgs = append(callArgs, tramp.Param(0).impl)
	}
	callArgs = append(callArgs, tramp.CoroV2GParam().impl, nullPtr)
	hdl := b.impl.CreateCall(asyncFn.Type.ll, asyncFn.impl, callArgs, "go.hdl")
	if hasEnv {
		prog.markClosureEnvCall(hdl, 0)
	}
	b.impl.CreateRet(hdl)
	return tramp
}

// EmitCoroV2AsyncGoArg1Trampoline emits a minimal non-coroutine tail trampoline
// func(g, res, arg) -> hdl calling a 1-pointer-argument Async function directly.
func (p Package) EmitCoroV2AsyncGoArg1Trampoline(name string, asyncFn Function) Function {
	trampSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewParam(token.NoPos, nil, "$arg", types.Typ[types.UnsafePointer])),
		nil, false)
	tramp := p.NewCoroV2Func(name, trampSig, nil, false)
	tramp.MakeBlocks(1)
	prog := p.Prog
	b := tramp.NewBuilder()
	defer b.EndBuild()
	b.SetBlock(tramp.Block(0))

	nullPtr := llvm.ConstNull(prog.VoidPtr().ll)
	hdl := b.impl.CreateCall(asyncFn.Type.ll, asyncFn.impl, []llvm.Value{
		tramp.CoroV2GParam().impl,
		nullPtr,
		tramp.Param(0).impl,
	}, "go.hdl")
	b.impl.CreateRet(hdl)
	return tramp
}

// EmitCoroV2AsyncToPlainBridge emits a tiny Plain wrapper at plainName calling
// asyncFn synchronously using __llgo_coro_current_g(). Used for non-suspending
// cross-package //go:linkname functions (like syscall.runtime_envs) whose
// bodyless declarations in callers use the Plain ABI while their definitions
// happen to contain a loop.
func (p Package) EmitCoroV2AsyncToPlainBridge(
	plainName string, origSig *types.Signature, asyncFn Function,
) Function {
	if existing := p.fns[plainName]; existing != nil {
		return existing
	}
	plain := p.NewFuncEx(plainName, origSig, InGo, false, false)
	plain.MakeBlocks(1)
	prog := p.Prog
	b := plain.NewBuilder()
	defer b.EndBuild()
	b.SetBlock(plain.Block(0))

	ptrTy := prog.VoidPtr().ll
	i32Ty := prog.tyInt32()
	nullPtr := llvm.ConstNull(ptrTy)
	curGFn, curGFnTy := p.declareCoroV2Hook("__llgo_coro_current_g", ptrTy, nil)
	gVal := b.impl.CreateCall(curGFnTy, curGFn, nil, "cur.g")

	// Suppress cooperative loop preemption during synchronous Plain->Async
	// bridge execution so the callee cannot return a suspended handle.
	savedPreempt := b.impl.CreateAlloca(i32Ty, "bridge.preempt")
	b.impl.CreateStore(llvm.ConstInt(i32Ty, 0, false), savedPreempt)
	hasG := b.impl.CreateICmp(llvm.IntNE, gVal, nullPtr, "bridge.hasg")
	saveBlk := prog.ctx.AddBasicBlock(plain.impl, "bridge.save_preempt")
	callBlk := prog.ctx.AddBasicBlock(plain.impl, "bridge.call")
	restoreBlk := prog.ctx.AddBasicBlock(plain.impl, "bridge.restore_preempt")
	doneBlk := prog.ctx.AddBasicBlock(plain.impl, "bridge.done")
	b.impl.CreateCondBr(hasG, saveBlk, callBlk)

	b.impl.SetInsertPointAtEnd(saveBlk)
	oldPreempt := b.impl.CreateLoad(i32Ty, gVal, "bridge.old_preempt")
	b.impl.CreateStore(oldPreempt, savedPreempt)
	b.impl.CreateStore(llvm.ConstInt(i32Ty, 0, false), gVal)
	b.impl.CreateBr(callBlk)

	b.impl.SetInsertPointAtEnd(callBlk)
	retTy := prog.coroV2RetType(origSig)
	resSlot := nullPtr
	hasNonZeroRet := retTy != prog.Void() && prog.SizeOf(retTy) > 0
	if hasNonZeroRet {
		resSlot = b.impl.CreateAlloca(retTy.ll, "bridge.res")
	}

	callArgs := make([]llvm.Value, 0, len(plain.params)+2)
	callArgs = append(callArgs, gVal, resSlot)
	for i := range plain.params {
		callArgs = append(callArgs, plain.Param(i).impl)
	}
	b.impl.CreateCall(asyncFn.Type.ll, asyncFn.impl, callArgs, "")
	b.impl.CreateCondBr(hasG, restoreBlk, doneBlk)

	b.impl.SetInsertPointAtEnd(restoreBlk)
	restored := b.impl.CreateLoad(i32Ty, savedPreempt, "bridge.restored_preempt")
	b.impl.CreateStore(restored, gVal)
	b.impl.CreateBr(doneBlk)

	b.impl.SetInsertPointAtEnd(doneBlk)
	if retTy == prog.Void() {
		b.impl.CreateRetVoid()
	} else if !hasNonZeroRet {
		b.impl.CreateRet(llvm.ConstNull(retTy.ll))
	} else {
		b.impl.CreateRet(b.impl.CreateLoad(retTy.ll, resSlot, "bridge.val"))
	}
	return plain
}

type coroV2DescKey struct {
	name string
	file string
}

func (p Program) coroV2ColdTextSection() string {
	target := p.Target()
	if target == nil || target.Target != "" || target.GOARCH == "wasm" {
		return ""
	}
	switch target.effectiveGOOS() {
	case "darwin", "ios":
		return "__TEXT,__text_cold,regular,pure_instructions"
	case "linux", "freebsd", "netbsd", "openbsd", "dragonfly", "android":
		return ".text.cold"
	}
	return ""
}

func (p Program) coroV2ColdConstSection() string {
	target := p.Target()
	if target == nil || target.Target != "" || target.GOARCH == "wasm" {
		return ""
	}
	switch target.effectiveGOOS() {
	case "darwin", "ios":
		return "__TEXT,__const_cold"
	case "linux", "freebsd", "netbsd", "openbsd", "dragonfly", "android":
		return ".rodata.cold"
	}
	return ""
}

// isCoroV2ColdFunctionName classifies strictly cold coroutine split helpers
// (.destroy/.cleanup/.slow) and one-time package init functions that should
// live in the cold text section so hot functions pack densely on 16 KiB pages
// and L1 I-cache lines. Hot-I/O .osr and .susp continuations (e.g.
// internal/poll.(*FD).Read$async.osr.resume, net.(*conn).Read$async.susp.resume)
// remain in the hot text section alongside their $async parents to avoid
// cross-section iTLB misses.
func isCoroV2ColdFunctionName(name string) (coldSection, coldAttr bool) {
	if strings.HasSuffix(name, ".destroy") || strings.HasSuffix(name, ".cleanup") {
		return true, true
	}
	if strings.Contains(name, "$async.slow") {
		return true, false
	}
	// Package-level init functions run once at startup; avoid matching struct
	// methods named init (e.g. (*T).init).
	if !strings.Contains(name, ").init") &&
		(strings.HasSuffix(name, ".init") ||
			strings.HasSuffix(name, ".init$after") ||
			strings.Contains(name, ".init$") ||
			strings.Contains(name, ".init#")) {
		return true, false
	}
	return false, false
}

func placeCoroV2ColdFunctions(prog Program, mod llvm.Module) {
	coldTextSect := prog.coroV2ColdTextSection()
	coldKind := llvm.AttributeKindID("cold")
	minSizeKind := llvm.AttributeKindID("minsize")
	optNoneKind := llvm.AttributeKindID("optnone")
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if fn.IsDeclaration() || fn.Section() != "" {
			continue
		}
		coldSect, coldAttr := isCoroV2ColdFunctionName(fn.Name())
		if !coldSect {
			continue
		}
		if coldTextSect != "" {
			fn.SetSection(coldTextSect)
		}
		if coldAttr && fn.GetEnumFunctionAttribute(coldKind).IsNil() {
			fn.AddFunctionAttr(prog.ctx.CreateEnumAttribute(coldKind, 0))
		}
		// Cleanup helpers and package initialization don't need the loop
		// expansion and inlining heuristics of the production hot path.
		// A slow companion can also implement the common path, so leave
		// its optimization attributes alone.
		if coldTextSect != "" && !strings.Contains(fn.Name(), "$async.slow") && fn.GetEnumFunctionAttribute(optNoneKind).IsNil() &&
			fn.GetEnumFunctionAttribute(minSizeKind).IsNil() {
			fn.AddFunctionAttr(prog.ctx.CreateEnumAttribute(minSizeKind, 0))
		}
	}
}

// EmitCoroV2FrameDesc emits a private constant corov2.FrameDesc{Name, File}
// global in p, deduplicated per (goName, fileName).
func (p Package) EmitCoroV2FrameDesc(goName, fileName string) llvm.Value {
	key := coroV2DescKey{name: goName, file: fileName}
	if p.coroV2Descs == nil {
		p.coroV2Descs = make(map[coroV2DescKey]llvm.Value, 16)
	}
	if cached, ok := p.coroV2Descs[key]; ok {
		return cached
	}
	prog := p.Prog
	nameVal := p.constGoString(goName)
	fileVal := p.constGoString(fileName)
	descTy := prog.ctx.StructType([]llvm.Type{nameVal.Type(), fileVal.Type()}, false)
	g := llvm.AddGlobal(p.mod, descTy, ".corov2.desc")
	g.SetInitializer(prog.ctx.ConstStruct([]llvm.Value{nameVal, fileVal}, false))
	g.SetGlobalConstant(true)
	g.SetLinkage(llvm.PrivateLinkage)
	p.coroV2Descs[key] = g
	return g
}

func (p Package) constGoString(s string) llvm.Value {
	prog := p.Prog
	ptrTy := prog.VoidPtr().ll
	intTy := prog.Int().ll
	var dataPtr llvm.Value
	if len(s) == 0 {
		dataPtr = llvm.ConstNull(ptrTy)
	} else {
		if p.coroV2Strs == nil {
			p.coroV2Strs = make(map[string]llvm.Value, 16)
		}
		if cached, ok := p.coroV2Strs[s]; ok {
			dataPtr = cached
		} else {
			strConst := prog.ctx.ConstString(s, false)
			g := llvm.AddGlobal(p.mod, strConst.Type(), ".corov2.str")
			g.SetInitializer(strConst)
			g.SetGlobalConstant(true)
			g.SetUnnamedAddr(true)
			g.SetLinkage(llvm.PrivateLinkage)
			if sect := prog.coroV2ColdConstSection(); sect != "" {
				g.SetSection(sect)
			}
			p.coroV2Strs[s] = g
			dataPtr = g
		}
	}
	return prog.ctx.ConstStruct([]llvm.Value{
		dataPtr,
		llvm.ConstInt(intTy, uint64(len(s)), false),
	}, false)
}

// BeginCoroV2 initializes fn as an LLVM 22 presplitcoroutine with eager start
// and null-on-sync-return semantics starting at the current insert block.
func (b Builder) BeginCoroV2(fn Function, gParam, resParam Expr, descGlobal llvm.Value, attachPersonality bool) *CoroV2Builder {
	cur := b.impl.GetInsertBlock()
	return b.beginCoroV2(fn, cur, cur, gParam, resParam, descGlobal, attachPersonality, true, true)
}

// BeginCoroV2Susp initializes a cold lazy .susp continuation coroutine. Unlike
// BeginCoroV2, it never emits a slab-overflow EmitYield because the goroutine
// is already unwinding a suspended child and suspends immediately on entry.
func (b Builder) BeginCoroV2Susp(fn Function, gParam, resParam Expr, descGlobal llvm.Value, attachPersonality bool) *CoroV2Builder {
	cur := b.impl.GetInsertBlock()
	return b.beginCoroV2(fn, cur, cur, gParam, resParam, descGlobal, attachPersonality, true, false)
}

// BeginCoroV2At initializes fn as a lazy presplitcoroutine whose static allocas
// live in funcEntryBlk while llvm.coro.id/alloc/begin execute only upon entering
// coroEnterBlk. Fast-path returns in blocks before coroEnterBlk pay zero frame
// allocation or cleanup cost.
func (b Builder) BeginCoroV2At(
	fn Function, funcEntryBlk, coroEnterBlk llvm.BasicBlock,
	gParam, resParam Expr, descGlobal llvm.Value, attachPersonality bool,
) *CoroV2Builder {
	return b.beginCoroV2(fn, funcEntryBlk, coroEnterBlk, gParam, resParam, descGlobal, attachPersonality, false, true)
}

func (b Builder) beginCoroV2(
	fn Function, funcEntryBlk, entryBlk llvm.BasicBlock,
	gParam, resParam Expr, descGlobal llvm.Value, attachPersonality bool, updateCurBlk bool, allowSlowYield bool,
) *CoroV2Builder {
	prog := b.Prog
	ctx := prog.ctx

	presplitKind := llvm.AttributeKindID("presplitcoroutine")
	if presplitKind == 0 {
		panic(fmt.Sprintf("ssa: LLVM %s lacks presplitcoroutine attribute", llvm.Version))
	}
	fn.impl.AddFunctionAttr(ctx.CreateEnumAttribute(presplitKind, 0))

	if attachPersonality {
		pers := b.Pkg.coroV2PersonalityFunc()
		fn.impl.SetPersonality(pers)
	}

	b.impl.SetInsertPointAtEnd(entryBlk)
	allocBlk := ctx.AddBasicBlock(fn.impl, "corov2.alloc")
	allocFastBlk := ctx.AddBasicBlock(fn.impl, "corov2.alloc.fast")
	allocSlowBlk := ctx.AddBasicBlock(fn.impl, "corov2.alloc.slow")
	beginBlk := ctx.AddBasicBlock(fn.impl, "corov2.begin")
	bodyStart := ctx.AddBasicBlock(fn.impl, "corov2.body")
	suspendBlk := ctx.AddBasicBlock(fn.impl, "corov2.suspend")
	cleanupBlk := ctx.AddBasicBlock(fn.impl, "corov2.cleanup")
	retBlk := ctx.AddBasicBlock(fn.impl, "corov2.ret")

	ptrTy := prog.VoidPtr().ll
	i8Ty := prog.Byte().ll
	i1Ty := prog.Bool().ll
	i32Ty := prog.tyInt32()
	nullPtr := llvm.ConstNull(ptrTy)

	allocaAtEntry := func(ty llvm.Type, name string) llvm.Value {
		first := funcEntryBlk.FirstInstruction()
		if !first.IsNil() {
			b.impl.SetInsertPointBefore(first)
		} else {
			b.impl.SetInsertPointAtEnd(funcEntryBlk)
		}
		v := b.impl.CreateAlloca(ty, name)
		b.impl.SetInsertPointAtEnd(entryBlk)
		return v
	}

	resumedSlot := allocaAtEntry(i1Ty, "corov2.resumed")
	frameSlot := allocaAtEntry(prog.coroV2FrameType(), "corov2.frame")
	b.impl.CreateStore(llvm.ConstInt(i1Ty, 0, false), resumedSlot)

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

	// Inline 5-instruction LIFO bump-pointer fast path on G.SlabCur/SlabEnd.
	b.impl.SetInsertPointAtEnd(allocBlk)
	uptrTy := prog.Uintptr().ll
	sz := b.coroV2Intrinsic("llvm.coro.size", uptrTy, nil, "corov2.size")
	al := b.coroV2Intrinsic("llvm.coro.align", uptrTy, nil, "corov2.align")
	sz16 := b.impl.CreateAnd(
		b.impl.CreateAdd(sz, llvm.ConstInt(uptrTy, 15, false), "corov2.sz.p15"),
		llvm.ConstInt(uptrTy, ^uint64(15), false),
		"corov2.sz16",
	)
	alOK := b.impl.CreateICmp(llvm.IntULE, al, llvm.ConstInt(uptrTy, 16, false), "corov2.al.ok")
	slabCurPtr := b.impl.CreateInBoundsGEP(i8Ty, gParam.impl, []llvm.Value{
		llvm.ConstInt(i32Ty, CoroV2OffsetSlabCur, false),
	}, "corov2.scur.ptr")
	slabEndPtr := b.impl.CreateInBoundsGEP(i8Ty, gParam.impl, []llvm.Value{
		llvm.ConstInt(i32Ty, uint64(CoroV2OffsetSlabCur+prog.PointerSize()), false),
	}, "corov2.send.ptr")
	curVal := b.impl.CreateLoad(ptrTy, slabCurPtr, "corov2.scur")
	endVal := b.impl.CreateLoad(ptrTy, slabEndPtr, "corov2.send")
	curNN := b.impl.CreateICmp(llvm.IntNE, curVal, nullPtr, "corov2.scur.nn")
	nxtVal := b.impl.CreateGEP(i8Ty, curVal, []llvm.Value{sz16}, "corov2.snxt")
	fits := b.impl.CreateICmp(llvm.IntULE, nxtVal, endVal, "corov2.sfits")
	fastOK := b.impl.CreateAnd(alOK, b.impl.CreateAnd(curNN, fits, "corov2.scond"), "corov2.fastok")
	b.impl.CreateCondBr(fastOK, allocFastBlk, allocSlowBlk)

	b.impl.SetInsertPointAtEnd(allocFastBlk)
	b.impl.CreateStore(nxtVal, slabCurPtr)
	b.impl.CreateBr(beginBlk)

	b.impl.SetInsertPointAtEnd(allocSlowBlk)
	allocFn, allocFnTy := b.Pkg.coroV2AllocHook()
	smem := b.impl.CreateCall(allocFnTy, allocFn, []llvm.Value{gParam.impl, sz16, al}, "corov2.smem")
	b.impl.CreateBr(beginBlk)

	b.impl.SetInsertPointAtEnd(beginBlk)
	storage := b.impl.CreatePHI(ptrTy, "corov2.storage")
	storage.AddIncoming(
		[]llvm.Value{nullPtr, curVal, smem},
		[]llvm.BasicBlock{entryBlk, allocFastBlk, allocSlowBlk},
	)
	didSlow := b.impl.CreatePHI(i1Ty, "corov2.slow")
	didSlow.AddIncoming(
		[]llvm.Value{llvm.ConstInt(i1Ty, 0, false), llvm.ConstInt(i1Ty, 0, false), llvm.ConstInt(i1Ty, 1, false)},
		[]llvm.BasicBlock{entryBlk, allocFastBlk, allocSlowBlk},
	)
	hdl := b.coroV2Intrinsic("llvm.coro.begin", ptrTy, []llvm.Value{id, storage}, "corov2.hdl")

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
		allocaBlk:   funcEntryBlk,
		entryBlk:    entryBlk,
		bodyStart:   bodyStart,
		suspendBlk:  suspendBlk,
		cleanupBlk:  cleanupBlk,
		retBlk:      retBlk,
	}
	fn.coroV2 = c

	if allowSlowYield {
		// Only on the cold slab-overflow path (didSlow == true), check if
		// coroV2AllocHook requested a trampoline unwind (deep recursion) and yield
		// once so the C call stack resets to depth 0. LLVM jump-threads the fast
		// inline bump path straight into bodyStart with zero overhead.
		slowCheckBlk := ctx.AddBasicBlock(fn.impl, "corov2.slow.check")
		slowPreemptBlk := ctx.AddBasicBlock(fn.impl, "corov2.slow.preempt")
		slowYieldBlk := ctx.AddBasicBlock(fn.impl, "corov2.slow.yield")
		b.impl.CreateCondBr(didSlow, slowCheckBlk, bodyStart)

		b.impl.SetInsertPointAtEnd(slowCheckBlk)
		gNN := b.impl.CreateICmp(llvm.IntNE, gParam.impl, nullPtr, "corov2.slow.gnn")
		b.impl.CreateCondBr(gNN, slowPreemptBlk, bodyStart)

		b.impl.SetInsertPointAtEnd(slowPreemptBlk)
		preemptVal := b.impl.CreateLoad(i32Ty, gParam.impl, "corov2.slow.preempt")
		needYield := b.impl.CreateICmp(llvm.IntEQ, preemptVal, llvm.ConstInt(i32Ty, coroV2NormalPreempt, false), "corov2.slow.yield")
		b.impl.CreateCondBr(needYield, slowYieldBlk, bodyStart)

		b.impl.SetInsertPointAtEnd(slowYieldBlk)
		savedBlk := b.blk
		b.blk = nil
		c.EmitYield(0)
		b.blk = savedBlk
		b.impl.CreateBr(bodyStart)
	} else {
		b.impl.CreateBr(bodyStart)
	}

	if updateCurBlk && b.blk != nil {
		b.blk.last = bodyStart
	}
	b.impl.SetInsertPointAtEnd(bodyStart)
	return c
}

// EmitCoroV2ClearPendingRecover clears g.PendingRecover (1-byte store) for a
// non-coroutine tail-async function that has no CoroV2Builder.
func (b Builder) EmitCoroV2ClearPendingRecover(gParam llvm.Value) {
	prog := b.Prog
	off := llvm.ConstInt(prog.tyInt32(), uint64(CoroV2OffsetSlabCur+3*prog.PointerSize()), false)
	ptr := b.impl.CreateInBoundsGEP(prog.tyInt8(), gParam, []llvm.Value{off}, "corov2.pending_rec.ptr")
	b.impl.CreateStore(llvm.ConstInt(prog.tyInt8(), 0, false), ptr)
}

// EmitCoroV2TailReturn packs Go return expressions into fn's %res slot (when
// non-null) and returns ptr null directly without a coroutine frame.
func (b Builder) EmitCoroV2TailReturn(fn Function, origSig *types.Signature, results []Expr) {
	prog := b.Prog
	ptrTy := prog.VoidPtr().ll
	nullPtr := llvm.ConstNull(ptrTy)
	declSig := prog.FuncDecl(origSig, InGo).raw.Type.(*types.Signature)
	tret := declSig.Results()
	var retVal llvm.Value
	switch len(results) {
	case 0:
	case 1:
		retVal = checkExpr(results[0], tret.At(0).Type(), b).impl
	default:
		n := tret.Len()
		typs := make([]Type, n)
		for i := 0; i < n; i++ {
			typs[i] = prog.Type(tret.At(i).Type(), InC)
		}
		typ := prog.Struct(typs...)
		retVal = b.aggregateValue(typ, llvmParams(0, results, tret, b)...).impl
	}
	if !retVal.IsNil() && prog.td.TypeAllocSize(retVal.Type()) > 0 {
		resParam := fn.CoroV2ResParam().impl
		ctx := prog.ctx
		nonNull := b.impl.CreateICmp(llvm.IntNE, resParam, nullPtr, "corov2.res.nn")
		stBlk := ctx.AddBasicBlock(fn.impl, "corov2.tailret.store")
		doneBlk := ctx.AddBasicBlock(fn.impl, "corov2.tailret.done")
		b.impl.CreateCondBr(nonNull, stBlk, doneBlk)
		b.impl.SetInsertPointAtEnd(stBlk)
		b.impl.CreateStore(retVal, resParam)
		b.impl.CreateBr(doneBlk)
		b.impl.SetInsertPointAtEnd(doneBlk)
	}
	b.impl.CreateRet(nullPtr)
}

// EmitCoroV2TailCallAsync forwards (g, res, args...) directly to an Async
// callee in tail position and returns its handle with zero coroutine frame.
// When discardRes is true (void caller discarding callee results), null is
// passed as res so the callee never writes to caller's result slot.
func (b Builder) EmitCoroV2TailCallAsync(
	fn Function,
	callee llvm.Value,
	calleeTy llvm.Type,
	envVal llvm.Value,
	origSig *types.Signature,
	args []Expr,
	discardRes bool,
) {
	prog := b.Prog
	asyncSig := CoroV2AsyncSig(origSig)
	loweredSig := prog.FuncDecl(asyncSig, InGo).raw.Type.(*types.Signature)
	goParams := loweredSig.Params()
	var callArgs []llvm.Value
	if !envVal.IsNil() {
		callArgs = append(callArgs, envVal)
	}
	resVal := fn.CoroV2ResParam().impl
	if discardRes {
		resVal = llvm.ConstNull(prog.VoidPtr().ll)
	}
	callArgs = append(callArgs, fn.CoroV2GParam().impl, resVal)
	for i, arg := range args {
		v := arg
		if i+2 < goParams.Len() {
			v = checkExpr(arg, goParams.At(i+2).Type(), b)
		}
		callArgs = append(callArgs, v.impl)
	}
	hdl := b.impl.CreateCall(calleeTy, callee, callArgs, "corov2.tail")
	if !envVal.IsNil() {
		prog.markClosureEnvCall(hdl, 0)
	}
	b.impl.CreateRet(hdl)
}

// EmitCoroV2TailForward forwards every raw LLVM parameter of fn verbatim to
// slowFn (which has the identical $async LLVM signature) as a tail call.
func (b Builder) EmitCoroV2TailForward(fn, slowFn Function) {
	n := fn.impl.ParamsCount()
	args := make([]llvm.Value, n)
	for i := 0; i < n; i++ {
		args[i] = fn.impl.Param(i)
	}
	hdl := b.impl.CreateCall(slowFn.Type.ll, slowFn.impl, args, "corov2.slow")
	hdl.SetTailCall(true)
	b.impl.CreateRet(hdl)
}

// EmitCoroV2OSRCall tail-calls an OSR slow coroutine companion from a plain
// fast-wrapper, forwarding (g, res), entryID, all original Go params, and the
// live OSR values/Phis.
func (b Builder) EmitCoroV2OSRCall(fn, osrFn Function, entryID int, extraArgs []llvm.Value) {
	goStart := fn.coroV2ParamOffset
	if fn.env != nil {
		goStart++
	}
	fnCount := fn.impl.ParamsCount()
	args := make([]llvm.Value, 0, 3+(fnCount-goStart)+len(extraArgs))
	args = append(args,
		fn.CoroV2GParam().impl,
		fn.CoroV2ResParam().impl,
		llvm.ConstInt(b.Prog.Int32().ll, uint64(entryID), false),
	)
	for i := goStart; i < fnCount; i++ {
		args = append(args, fn.impl.Param(i))
	}
	args = append(args, extraArgs...)
	hdl := b.impl.CreateCall(osrFn.Type.ll, osrFn.impl, args, "corov2.osr")
	hdl.SetTailCall(true)
	b.impl.CreateRet(hdl)
}

// EmitCoroV2OSRSyncCall executes an Async callee synchronously from an OSR
// fast wrapper using a temporary slab result slot. If the callee completes
// synchronously (nil handle), the slot is zeroed and popped and execution
// continues on the native stack; if it suspends, emitSuspTail is invoked
// inside the cold suspension block with (savedCur, slot) to tail-call the OSR
// companion at its suspend-resume entry. If the callee panics synchronously
// (g.panicking != 0), onPanic (if non-nil) runs before returning null.
// CoroV2CanReuseCallerResSlot reports whether an OSR fast wrapper with
// callerSig may pass its own non-null $res slot directly to an async callee
// with calleeSig instead of bump-allocating, zeroing, and freeing a slab temp.
func (p Program) CoroV2CanReuseCallerResSlot(callerSig, calleeSig *types.Signature) bool {
	if callerSig == nil || calleeSig == nil {
		return false
	}
	calleeRet := p.RetType(calleeSig)
	if calleeRet == p.Void() || p.SizeOf(calleeRet) <= 0 {
		return false
	}
	callerRet := p.RetType(callerSig)
	if callerRet == p.Void() || p.SizeOf(callerRet) <= 0 {
		return false
	}
	return p.SizeOf(calleeRet) <= p.SizeOf(callerRet) && p.AlignOf(calleeRet) <= p.AlignOf(callerRet)
}

func (b Builder) EmitCoroV2OSRSyncCall(
	fn Function,
	callee llvm.Value,
	calleeTy llvm.Type,
	envVal llvm.Value,
	origSig *types.Signature,
	args []Expr,
	descGlobal llvm.Value,
	line uint32,
	emitSuspTail func(savedCur, slot llvm.Value),
	onPanic func(),
) Expr {
	prog := b.Prog
	ctx := prog.ctx
	ptrTy := prog.VoidPtr().ll
	i8Ty := prog.Byte().ll
	i32Ty := prog.tyInt32()
	uptrTy := prog.Uintptr().ll
	i1Ty := prog.Bool().ll
	nullPtr := llvm.ConstNull(ptrTy)

	gParam := fn.CoroV2GParam().impl
	retTy := prog.RetType(origSig)
	hasNonZeroRet := retTy != prog.Void() && prog.SizeOf(retTy) > 0
	reuseCaller := hasNonZeroRet && prog.CoroV2CanReuseCallerResSlot(fn.CoroV2OrigSig(), origSig)

	slabCurPtr := b.impl.CreateInBoundsGEP(i8Ty, gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, CoroV2OffsetSlabCur, false),
	}, "corov2.osrf.scur.ptr")
	savedCur := b.impl.CreateLoad(ptrTy, slabCurPtr, "corov2.osrf.scur")

	slot := nullPtr
	var sz16 uint64
	var reuseResNN llvm.Value
	if hasNonZeroRet {
		sz16 = (uint64(prog.SizeOf(retTy)) + 15) &^ 15
		szVal := llvm.ConstInt(uptrTy, sz16, false)
		if reuseCaller {
			resParam := fn.CoroV2ResParam().impl
			curBlk := b.impl.GetInsertBlock()
			reuseResNN = b.impl.CreateICmp(llvm.IntNE, resParam, nullPtr, "corov2.osrf.res.nn")
			allocSlow := ctx.AddBasicBlock(fn.impl, "corov2.osrf.alloc_nullres")
			haveBlk := ctx.AddBasicBlock(fn.impl, "corov2.osrf.have_slot")
			b.impl.CreateCondBr(reuseResNN, haveBlk, allocSlow)

			b.impl.SetInsertPointAtEnd(allocSlow)
			allocFn, allocFnTy := b.Pkg.coroV2AllocHook()
			smem := b.impl.CreateCall(allocFnTy, allocFn, []llvm.Value{gParam, szVal, llvm.ConstInt(uptrTy, 16, false)}, "corov2.osrf.smem")
			b.impl.CreateBr(haveBlk)

			b.impl.SetInsertPointAtEnd(haveBlk)
			if b.blk != nil {
				b.blk.last = haveBlk
			}
			phi := b.impl.CreatePHI(ptrTy, "corov2.osrf.slot")
			phi.AddIncoming([]llvm.Value{resParam, smem}, []llvm.BasicBlock{curBlk, allocSlow})
			slot = phi
		} else {
			slabEndPtr := b.impl.CreateInBoundsGEP(i8Ty, gParam, []llvm.Value{
				llvm.ConstInt(i32Ty, uint64(CoroV2OffsetSlabCur+prog.PointerSize()), false),
			}, "corov2.osrf.send.ptr")
			endVal := b.impl.CreateLoad(ptrTy, slabEndPtr, "corov2.osrf.send")
			curNN := b.impl.CreateICmp(llvm.IntNE, savedCur, nullPtr, "corov2.osrf.scur.nn")
			nxtVal := b.impl.CreateGEP(i8Ty, savedCur, []llvm.Value{szVal}, "corov2.osrf.snxt")
			fits := b.impl.CreateICmp(llvm.IntULE, nxtVal, endVal, "corov2.osrf.sfits")
			fastOK := b.impl.CreateAnd(curNN, fits, "corov2.osrf.fastok")

			bumpFast := ctx.AddBasicBlock(fn.impl, "corov2.osrf.bump_fast")
			bumpSlow := ctx.AddBasicBlock(fn.impl, "corov2.osrf.bump_slow")
			haveBlk := ctx.AddBasicBlock(fn.impl, "corov2.osrf.have_slot")
			b.impl.CreateCondBr(fastOK, bumpFast, bumpSlow)

			b.impl.SetInsertPointAtEnd(bumpFast)
			b.impl.CreateStore(nxtVal, slabCurPtr)
			b.impl.CreateBr(haveBlk)

			b.impl.SetInsertPointAtEnd(bumpSlow)
			allocFn, allocFnTy := b.Pkg.coroV2AllocHook()
			smem := b.impl.CreateCall(allocFnTy, allocFn, []llvm.Value{gParam, szVal, llvm.ConstInt(uptrTy, 16, false)}, "corov2.osrf.smem")
			b.impl.CreateBr(haveBlk)

			b.impl.SetInsertPointAtEnd(haveBlk)
			if b.blk != nil {
				b.blk.last = haveBlk
			}
			phi := b.impl.CreatePHI(ptrTy, "corov2.osrf.slot")
			phi.AddIncoming([]llvm.Value{savedCur, smem}, []llvm.BasicBlock{bumpFast, bumpSlow})
			slot = phi
		}
	}

	asyncSig := CoroV2AsyncSig(origSig)
	loweredSig := prog.FuncDecl(asyncSig, InGo).raw.Type.(*types.Signature)
	goParams := loweredSig.Params()
	callArgs := make([]llvm.Value, 0, 3+len(args))
	if !envVal.IsNil() {
		callArgs = append(callArgs, envVal)
	}
	callArgs = append(callArgs, gParam, slot)
	for i, arg := range args {
		v := arg
		if i+2 < goParams.Len() {
			v = checkExpr(arg, goParams.At(i+2).Type(), b)
		}
		callArgs = append(callArgs, v.impl)
	}

	childHdl := b.impl.CreateCall(calleeTy, callee, callArgs, "corov2.osrf.child")
	if !envVal.IsNil() {
		prog.markClosureEnvCall(childHdl, 0)
	}

	suspBlk := ctx.AddBasicBlock(fn.impl, "corov2.osrf.susp")
	syncBlk := ctx.AddBasicBlock(fn.impl, "corov2.osrf.sync")
	panicBlk := ctx.AddBasicBlock(fn.impl, "corov2.osrf.panic")
	okBlk := ctx.AddBasicBlock(fn.impl, "corov2.osrf.ok")

	isSusp := b.impl.CreateICmp(llvm.IntNE, childHdl, nullPtr, "corov2.osrf.is_susp")
	b.impl.CreateCondBr(isSusp, suspBlk, syncBlk)

	b.impl.SetInsertPointAtEnd(suspBlk)
	emitSuspTail(savedCur, slot)

	b.impl.SetInsertPointAtEnd(syncBlk)
	var loadedVal llvm.Value
	if hasNonZeroRet {
		loadedVal = b.impl.CreateLoad(retTy.ll, slot, "corov2.osrf.val")
		memsetName := "llvm.memset.p0.i64"
		if prog.PointerSize() != 8 {
			memsetName = "llvm.memset.p0.i32"
		}
		memsetFnTy := llvm.FunctionType(prog.Void().ll, []llvm.Type{ptrTy, i8Ty, uptrTy, i1Ty}, false)
		memsetFn := b.Pkg.mod.NamedFunction(memsetName)
		if memsetFn.IsNil() {
			memsetFn = llvm.AddFunction(b.Pkg.mod, memsetName, memsetFnTy)
		}
		szVal := llvm.ConstInt(uptrTy, sz16, false)
		if reuseCaller {
			freeNullRes := ctx.AddBasicBlock(fn.impl, "corov2.osrf.free_nullres")
			afterPop := ctx.AddBasicBlock(fn.impl, "corov2.osrf.after_pop")
			b.impl.CreateCondBr(reuseResNN, afterPop, freeNullRes)

			b.impl.SetInsertPointAtEnd(freeNullRes)
			b.impl.CreateCall(memsetFnTy, memsetFn, []llvm.Value{
				slot,
				llvm.ConstInt(i8Ty, 0, false),
				szVal,
				llvm.ConstInt(i1Ty, 0, false),
			}, "")
			freeFn, freeFnTy := b.Pkg.coroV2FreeHook()
			b.impl.CreateCall(freeFnTy, freeFn, []llvm.Value{gParam, slot, szVal}, "")
			b.impl.CreateBr(afterPop)

			b.impl.SetInsertPointAtEnd(afterPop)
		} else {
			b.impl.CreateCall(memsetFnTy, memsetFn, []llvm.Value{
				slot,
				llvm.ConstInt(i8Ty, 0, false),
				szVal,
				llvm.ConstInt(i1Ty, 0, false),
			}, "")
			fcur := b.impl.CreateLoad(ptrTy, slabCurPtr, "corov2.osrf.fcur")
			fexp := b.impl.CreateGEP(i8Ty, slot, []llvm.Value{szVal}, "corov2.osrf.fexp")
			flifo := b.impl.CreateICmp(llvm.IntEQ, fcur, fexp, "corov2.osrf.flifo")
			popFast := ctx.AddBasicBlock(fn.impl, "corov2.osrf.pop_fast")
			popSlow := ctx.AddBasicBlock(fn.impl, "corov2.osrf.pop_slow")
			afterPop := ctx.AddBasicBlock(fn.impl, "corov2.osrf.after_pop")
			b.impl.CreateCondBr(flifo, popFast, popSlow)

			b.impl.SetInsertPointAtEnd(popFast)
			b.impl.CreateStore(slot, slabCurPtr)
			b.impl.CreateBr(afterPop)

			b.impl.SetInsertPointAtEnd(popSlow)
			freeFn, freeFnTy := b.Pkg.coroV2FreeHook()
			b.impl.CreateCall(freeFnTy, freeFn, []llvm.Value{gParam, slot, szVal}, "")
			b.impl.CreateBr(afterPop)

			b.impl.SetInsertPointAtEnd(afterPop)
		}
	}
	panPtr := b.impl.CreateInBoundsGEP(i8Ty, gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, CoroV2OffsetPanicking, false),
	}, "corov2.osrf.pan.ptr")
	panVal := b.impl.CreateLoad(i8Ty, panPtr, "corov2.osrf.pan")
	isPan := b.impl.CreateICmp(llvm.IntNE, panVal, llvm.ConstInt(i8Ty, 0, false), "corov2.osrf.is_pan")
	b.impl.CreateCondBr(isPan, panicBlk, okBlk)

	b.impl.SetInsertPointAtEnd(panicBlk)
	if !descGlobal.IsNil() {
		traceFn, traceFnTy := b.Pkg.coroV2PushTraceHook()
		b.impl.CreateCall(traceFnTy, traceFn, []llvm.Value{
			gParam, descGlobal, llvm.ConstInt(i32Ty, uint64(line), false),
		}, "")
	}
	if onPanic != nil {
		savedBlk := b.blk
		b.SetCoroV2ScratchBlock(panicBlk)
		onPanic()
		b.impl.CreateRet(nullPtr)
		b.blk = savedBlk
	} else {
		b.impl.CreateRet(nullPtr)
	}

	b.impl.SetInsertPointAtEnd(okBlk)
	if b.blk != nil {
		b.blk.last = okBlk
	}
	if retTy == prog.Void() {
		return Nil
	}
	if !hasNonZeroRet {
		return prog.Zero(retTy)
	}
	return Expr{loadedVal, retTy}
}

// EmitCoroV2OSRSyncCallIfaceMethod invokes a single interface method callee
// synchronously from an OSR fast wrapper.
func (b Builder) EmitCoroV2OSRSyncCallIfaceMethod(
	fn Function,
	imethodExpr Expr,
	origSig *types.Signature,
	args []Expr,
	descGlobal llvm.Value,
	line uint32,
	emitSuspTail func(savedCur, slot llvm.Value),
	onPanic func(),
) Expr {
	prog := b.Prog
	codeExpr := b.Field(imethodExpr, 0)
	recvData := b.Field(imethodExpr, 1)

	recvParam := types.NewParam(token.NoPos, nil, "$recv", types.Typ[types.UnsafePointer])
	withRecvSig := FuncAddCtx(recvParam, origSig)
	asyncSig := CoroV2AsyncSig(withRecvSig)
	calleeTy := prog.FuncDecl(asyncSig, InGo).ll

	allArgs := make([]Expr, 0, len(args)+1)
	allArgs = append(allArgs, recvData)
	allArgs = append(allArgs, args...)
	return b.EmitCoroV2OSRSyncCall(fn, codeExpr.impl, calleeTy, llvm.Value{}, withRecvSig, allArgs, descGlobal, line, emitSuspTail, onPanic)
}

// EmitCoroV2OSRSyncCallClosure invokes a closure/funcval callee synchronously
// from an OSR fast wrapper.
func (b Builder) EmitCoroV2OSRSyncCallClosure(
	fn Function,
	closureExpr Expr,
	origSig *types.Signature,
	args []Expr,
	descGlobal llvm.Value,
	line uint32,
	emitSuspTail func(savedCur, slot llvm.Value),
	onPanic func(),
) Expr {
	prog := b.Prog
	codeExpr := b.Field(closureExpr, 0)
	envExpr := b.Field(closureExpr, 1)
	b.AssertNilDeref(codeExpr)

	asyncSig := CoroV2AsyncSig(origSig)
	envParam := types.NewParam(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	envSig := FuncAddCtx(envParam, asyncSig)
	envFnTy := prog.FuncDecl(envSig, InGo).ll

	if prog.closureEnvABI() != closureEnvExplicit {
		hiddenCode := b.hideClosureCodeIdentity(codeExpr)
		return b.EmitCoroV2OSRSyncCall(fn, hiddenCode.impl, envFnTy, envExpr.impl, origSig, args, descGlobal, line, emitSuspTail, onPanic)
	}
	ctx := prog.ctx
	noEnvFnTy := prog.FuncDecl(asyncSig, InGo).ll
	isNull := b.impl.CreateICmp(llvm.IntEQ, envExpr.impl, llvm.ConstNull(prog.VoidPtr().ll), "osrf.env.null")
	noEnvBlk := ctx.AddBasicBlock(fn.impl, "osrf.clos.noenv")
	withEnvBlk := ctx.AddBasicBlock(fn.impl, "osrf.clos.env")
	mergeBlk := ctx.AddBasicBlock(fn.impl, "osrf.clos.merge")
	b.impl.CreateCondBr(isNull, noEnvBlk, withEnvBlk)

	b.impl.SetInsertPointAtEnd(noEnvBlk)
	if b.blk != nil {
		b.blk.last = noEnvBlk
	}
	r1 := b.EmitCoroV2OSRSyncCall(fn, codeExpr.impl, noEnvFnTy, llvm.Value{}, origSig, args, descGlobal, line, emitSuspTail, onPanic)
	endNoEnv := b.impl.GetInsertBlock()
	b.impl.CreateBr(mergeBlk)

	b.impl.SetInsertPointAtEnd(withEnvBlk)
	if b.blk != nil {
		b.blk.last = withEnvBlk
	}
	r2 := b.EmitCoroV2OSRSyncCall(fn, codeExpr.impl, envFnTy, envExpr.impl, origSig, args, descGlobal, line, emitSuspTail, onPanic)
	endWithEnv := b.impl.GetInsertBlock()
	b.impl.CreateBr(mergeBlk)

	b.impl.SetInsertPointAtEnd(mergeBlk)
	if b.blk != nil {
		b.blk.last = mergeBlk
	}
	retTy := prog.RetType(origSig)
	if retTy == prog.Void() {
		return Nil
	}
	if prog.SizeOf(retTy) == 0 {
		return prog.Zero(retTy)
	}
	phi := b.impl.CreatePHI(retTy.ll, "osrf.clos.res")
	phi.AddIncoming([]llvm.Value{r1.impl, r2.impl}, []llvm.BasicBlock{endNoEnv, endWithEnv})
	return Expr{phi, retTy}
}

// EmitCoroV2TailCallClosure tail-calls a Go closure/funcval from a tail-async
// function, forwarding (g, res) directly.
func (b Builder) EmitCoroV2TailCallClosure(
	fn Function,
	closureExpr Expr,
	origSig *types.Signature,
	args []Expr,
	discardRes bool,
) {
	prog := b.Prog
	codeExpr := b.Field(closureExpr, 0)
	envExpr := b.Field(closureExpr, 1)
	b.AssertNilDeref(codeExpr)

	asyncSig := CoroV2AsyncSig(origSig)
	envParam := types.NewParam(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	envSig := FuncAddCtx(envParam, asyncSig)
	envFnTy := prog.FuncDecl(envSig, InGo).ll

	if prog.closureEnvABI() != closureEnvExplicit {
		hiddenCode := b.hideClosureCodeIdentity(codeExpr)
		b.EmitCoroV2TailCallAsync(fn, hiddenCode.impl, envFnTy, envExpr.impl, origSig, args, discardRes)
		return
	}
	ctx := prog.ctx
	noEnvFnTy := prog.FuncDecl(asyncSig, InGo).ll
	isNull := b.impl.CreateICmp(llvm.IntEQ, envExpr.impl, llvm.ConstNull(prog.VoidPtr().ll), "env.null")
	noEnvBlk := ctx.AddBasicBlock(fn.impl, "tail.noenv")
	withEnvBlk := ctx.AddBasicBlock(fn.impl, "tail.env")
	b.impl.CreateCondBr(isNull, noEnvBlk, withEnvBlk)
	b.impl.SetInsertPointAtEnd(noEnvBlk)
	b.EmitCoroV2TailCallAsync(fn, codeExpr.impl, noEnvFnTy, llvm.Value{}, origSig, args, discardRes)
	b.impl.SetInsertPointAtEnd(withEnvBlk)
	b.EmitCoroV2TailCallAsync(fn, codeExpr.impl, envFnTy, envExpr.impl, origSig, args, discardRes)
}

// EmitCoroV2TailCallIfaceMethod tail-calls an interface method pair {ifn, data}
// from a tail-async function, forwarding (g, res) directly.
func (b Builder) EmitCoroV2TailCallIfaceMethod(
	fn Function,
	imethodExpr Expr,
	origSig *types.Signature,
	args []Expr,
	discardRes bool,
) {
	prog := b.Prog
	codeExpr := b.Field(imethodExpr, 0)
	recvData := b.Field(imethodExpr, 1)

	recvParam := types.NewParam(token.NoPos, nil, "$recv", types.Typ[types.UnsafePointer])
	withRecvSig := FuncAddCtx(recvParam, origSig)
	asyncSig := CoroV2AsyncSig(withRecvSig)
	calleeTy := prog.FuncDecl(asyncSig, InGo).ll

	allArgs := make([]Expr, 0, len(args)+1)
	allArgs = append(allArgs, recvData)
	allArgs = append(allArgs, args...)
	b.EmitCoroV2TailCallAsync(fn, codeExpr.impl, calleeTy, llvm.Value{}, withRecvSig, allArgs, discardRes)
}

// CoroV2SyncResMode selects how a single-suspending-call non-coroutine fast
// function provides result storage for its sole suspending callee.
type CoroV2SyncResMode uint8

const (
	CoroV2SyncResVoid CoroV2SyncResMode = iota
	CoroV2SyncResReuseCaller
	CoroV2SyncResSlabTemp
)

// EmitCoroV2SyncFastCall invokes a single suspending callee directly from a
// plain non-coroutine $async function. On synchronous completion (childHdl ==
// null) it stays on the native stack with zero coroutine frame allocation; on
// cold suspension (childHdl != null) it tail-calls suspFn(g, res, savedCur,
// [slot,] liveArgs...) which lazily allocates its coroutine frame and suspends.
// EmitCoroV2OnceDoGuard emits an inline acquire load of sync.Once.done (uint32
// at offset 0), running emitSlow only when done == 0 and skipping the async
// sync.(*Once).Do call completely on the initialized fast path.
func (b Builder) EmitCoroV2OnceDoGuard(oncePtr Expr, emitSlow func()) {
	ctx := b.Prog.ctx
	fn := b.Func.impl
	i32Ty := b.Prog.tyInt32()
	done := b.impl.CreateLoad(i32Ty, oncePtr.impl, "corov2.once.done")
	done.SetOrdering(llvm.AtomicOrderingAcquire)
	done.SetAlignment(4)
	isZero := b.impl.CreateICmp(llvm.IntEQ, done, llvm.ConstInt(i32Ty, 0, false), "corov2.once.zero")
	slowBB := ctx.AddBasicBlock(fn, "corov2.once.slow")
	contBB := ctx.AddBasicBlock(fn, "corov2.once.cont")
	b.impl.CreateCondBr(isZero, slowBB, contBB)

	b.impl.SetInsertPointAtEnd(slowBB)
	if b.blk != nil {
		b.blk.last = slowBB
	}
	emitSlow()
	if cur := b.impl.GetInsertBlock(); !bbHasTerminator(cur) {
		b.impl.CreateBr(contBB)
	}

	b.impl.SetInsertPointAtEnd(contBB)
	if b.blk != nil {
		b.blk.last = contBB
	}
}

// EmitCoroV2MutexLockGuard emits an inline atomic CAS (0 -> 1, acquire) on
// sync.Mutex.state (int32 at offset 0), running emitSlow only when contended.
func (b Builder) EmitCoroV2MutexLockGuard(muPtr Expr, emitSlow func()) {
	ctx := b.Prog.ctx
	fn := b.Func.impl
	i32Ty := b.Prog.tyInt32()
	b.AssertNilDeref(muPtr)
	cas := b.impl.CreateAtomicCmpXchg(
		muPtr.impl,
		llvm.ConstInt(i32Ty, 0, false),
		llvm.ConstInt(i32Ty, 1, false),
		llvm.AtomicOrderingAcquire,
		llvm.AtomicOrderingMonotonic,
		false,
	)
	cas.SetAlignment(4)
	ok := b.impl.CreateExtractValue(cas, 1, "corov2.mu.lock.ok")
	slowBB := ctx.AddBasicBlock(fn, "corov2.mu.lock.slow")
	contBB := ctx.AddBasicBlock(fn, "corov2.mu.lock.cont")
	b.impl.CreateCondBr(ok, contBB, slowBB)

	b.impl.SetInsertPointAtEnd(slowBB)
	if b.blk != nil {
		b.blk.last = slowBB
	}
	emitSlow()
	if cur := b.impl.GetInsertBlock(); !bbHasTerminator(cur) {
		b.impl.CreateBr(contBB)
	}

	b.impl.SetInsertPointAtEnd(contBB)
	if b.blk != nil {
		b.blk.last = contBB
	}
}

// EmitCoroV2MutexUnlockGuard emits an inline atomic CAS (1 -> 0, release) on
// sync.Mutex.state (int32 at offset 0). When uncontended, unlocks in one
// instruction; when waiters/starving/double-unlock is present, state is
// unchanged and emitSlow invokes the full Unlock path safely.
func (b Builder) EmitCoroV2MutexUnlockGuard(muPtr Expr, emitSlow func()) {
	ctx := b.Prog.ctx
	fn := b.Func.impl
	i32Ty := b.Prog.tyInt32()
	b.AssertNilDeref(muPtr)
	cas := b.impl.CreateAtomicCmpXchg(
		muPtr.impl,
		llvm.ConstInt(i32Ty, 1, false),
		llvm.ConstInt(i32Ty, 0, false),
		llvm.AtomicOrderingRelease,
		llvm.AtomicOrderingMonotonic,
		false,
	)
	cas.SetAlignment(4)
	ok := b.impl.CreateExtractValue(cas, 1, "corov2.mu.unlock.ok")
	slowBB := ctx.AddBasicBlock(fn, "corov2.mu.unlock.slow")
	contBB := ctx.AddBasicBlock(fn, "corov2.mu.unlock.cont")
	b.impl.CreateCondBr(ok, contBB, slowBB)

	b.impl.SetInsertPointAtEnd(slowBB)
	if b.blk != nil {
		b.blk.last = slowBB
	}
	emitSlow()
	if cur := b.impl.GetInsertBlock(); !bbHasTerminator(cur) {
		b.impl.CreateBr(contBB)
	}

	b.impl.SetInsertPointAtEnd(contBB)
	if b.blk != nil {
		b.blk.last = contBB
	}
}

func bbHasTerminator(bb llvm.BasicBlock) bool {
	last := bb.LastInstruction()
	if last.IsNil() {
		return false
	}
	switch last.InstructionOpcode() {
	case llvm.Ret, llvm.Br, llvm.Switch, llvm.IndirectBr, llvm.Invoke, llvm.Unreachable, llvm.Resume:
		return true
	}
	return false
}

func (b Builder) EmitCoroV2SyncFastCall(
	fn Function,
	callee llvm.Value,
	calleeTy llvm.Type,
	envVal llvm.Value,
	origSig *types.Signature,
	args []Expr,
	resMode CoroV2SyncResMode,
	suspFn Function,
	suspOrigSig *types.Signature,
	liveArgs []Expr,
	descGlobal llvm.Value,
	line uint32,
	fallbackRaw llvm.BasicBlock,
) Expr {
	return b.EmitCoroV2SyncFastCallEx(
		fn, callee, calleeTy, envVal, origSig, args, resMode,
		suspFn, suspOrigSig, liveArgs, descGlobal, line, fallbackRaw,
		llvm.Value{}, nil, -1,
	)
}

func (b Builder) EmitCoroV2SyncFastCallEx(
	fn Function,
	callee llvm.Value,
	calleeTy llvm.Type,
	envVal llvm.Value,
	origSig *types.Signature,
	args []Expr,
	resMode CoroV2SyncResMode,
	suspFn Function,
	suspOrigSig *types.Signature,
	liveArgs []Expr,
	descGlobal llvm.Value,
	line uint32,
	fallbackRaw llvm.BasicBlock,
	outLocalPtr llvm.Value,
	outElemTy Type,
	outArgIdx int,
) Expr {
	prog := b.Prog
	ctx := prog.ctx
	ptrTy := prog.VoidPtr().ll
	i8Ty := prog.Byte().ll
	i1Ty := prog.Bool().ll
	i32Ty := prog.tyInt32()
	uptrTy := prog.Uintptr().ll
	nullPtr := llvm.ConstNull(ptrTy)

	gParam := fn.CoroV2GParam().impl
	resParam := fn.CoroV2ResParam().impl
	retTy := prog.coroV2RetType(origSig)
	hasNonZeroRet := retTy != prog.Void() && prog.SizeOf(retTy) > 0
	hasOut := outElemTy != nil && outArgIdx >= 0

	slabCurPtr := b.impl.CreateInBoundsGEP(i8Ty, gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, CoroV2OffsetSlabCur, false),
	}, "corov2.sf.scur.ptr")
	savedCur := b.impl.CreateLoad(ptrTy, slabCurPtr, "corov2.sf.saved_cur")

	var slot llvm.Value = nullPtr
	var outPtr llvm.Value = nullPtr
	var resSz16, totalSz16 uint64
	switch resMode {
	case CoroV2SyncResVoid:
		slot = nullPtr
	case CoroV2SyncResReuseCaller:
		if hasNonZeroRet {
			curBlk := b.impl.GetInsertBlock()
			allocBlk := ctx.AddBasicBlock(fn.impl, "corov2.sf.alloc_res")
			haveBlk := ctx.AddBasicBlock(fn.impl, "corov2.sf.have_res")
			resNN := b.impl.CreateICmp(llvm.IntNE, resParam, nullPtr, "corov2.sf.res.nn")
			b.impl.CreateCondBr(resNN, haveBlk, allocBlk)

			b.impl.SetInsertPointAtEnd(allocBlk)
			if b.blk != nil {
				b.blk.last = allocBlk
			}
			heapSlot := b.AllocU(retTy).impl
			allocEnd := b.impl.GetInsertBlock()
			b.impl.CreateBr(haveBlk)

			b.impl.SetInsertPointAtEnd(haveBlk)
			if b.blk != nil {
				b.blk.last = haveBlk
			}
			phi := b.impl.CreatePHI(ptrTy, "corov2.sf.slot")
			phi.AddIncoming([]llvm.Value{resParam, heapSlot}, []llvm.BasicBlock{curBlk, allocEnd})
			slot = phi
		}
	case CoroV2SyncResSlabTemp:
		if hasNonZeroRet {
			resSz16 = (uint64(prog.SizeOf(retTy)) + 15) &^ 15
		}
		totalSz16 = resSz16
		if hasOut {
			totalSz16 += 16
		}
		if totalSz16 > 0 {
			szVal := llvm.ConstInt(uptrTy, totalSz16, false)
			slabEndPtr := b.impl.CreateInBoundsGEP(i8Ty, gParam, []llvm.Value{
				llvm.ConstInt(i32Ty, uint64(CoroV2OffsetSlabCur+prog.PointerSize()), false),
			}, "corov2.sf.send.ptr")
			endVal := b.impl.CreateLoad(ptrTy, slabEndPtr, "corov2.sf.send")
			curNN := b.impl.CreateICmp(llvm.IntNE, savedCur, nullPtr, "corov2.sf.scur.nn")
			nxtVal := b.impl.CreateGEP(i8Ty, savedCur, []llvm.Value{szVal}, "corov2.sf.snxt")
			fits := b.impl.CreateICmp(llvm.IntULE, nxtVal, endVal, "corov2.sf.sfits")
			fastOK := b.impl.CreateAnd(curNN, fits, "corov2.sf.fastok")

			bumpFast := ctx.AddBasicBlock(fn.impl, "corov2.sf.bump_fast")
			bumpSlow := ctx.AddBasicBlock(fn.impl, "corov2.sf.bump_slow")
			haveBlk := ctx.AddBasicBlock(fn.impl, "corov2.sf.have_slot")
			b.impl.CreateCondBr(fastOK, bumpFast, bumpSlow)

			b.impl.SetInsertPointAtEnd(bumpFast)
			b.impl.CreateStore(nxtVal, slabCurPtr)
			b.impl.CreateBr(haveBlk)

			b.impl.SetInsertPointAtEnd(bumpSlow)
			allocFn, allocFnTy := b.Pkg.coroV2AllocHook()
			smem := b.impl.CreateCall(allocFnTy, allocFn, []llvm.Value{gParam, szVal, llvm.ConstInt(uptrTy, 16, false)}, "corov2.sf.smem")
			b.impl.CreateBr(haveBlk)

			b.impl.SetInsertPointAtEnd(haveBlk)
			if b.blk != nil {
				b.blk.last = haveBlk
			}
			phi := b.impl.CreatePHI(ptrTy, "corov2.sf.slot")
			phi.AddIncoming([]llvm.Value{savedCur, smem}, []llvm.BasicBlock{bumpFast, bumpSlow})
			slot = phi
			if hasOut {
				if resSz16 > 0 {
					outPtr = b.impl.CreateInBoundsGEP(i8Ty, slot, []llvm.Value{
						llvm.ConstInt(i32Ty, resSz16, false),
					}, "corov2.sf.outptr")
				} else {
					outPtr = slot
				}
				b.impl.CreateStore(llvm.ConstNull(outElemTy.ll), outPtr)
			}
		}
	}

	asyncSig := CoroV2AsyncSig(origSig)
	loweredSig := prog.FuncDecl(asyncSig, InGo).raw.Type.(*types.Signature)
	goParams := loweredSig.Params()
	var callArgs []llvm.Value
	if !envVal.IsNil() {
		callArgs = append(callArgs, envVal)
	}
	resArg := slot
	if !hasNonZeroRet {
		resArg = nullPtr
	}
	callArgs = append(callArgs, gParam, resArg)
	for i, arg := range args {
		if hasOut && i == outArgIdx {
			callArgs = append(callArgs, outPtr)
			continue
		}
		v := arg
		if i+2 < goParams.Len() {
			v = checkExpr(arg, goParams.At(i+2).Type(), b)
		}
		callArgs = append(callArgs, v.impl)
	}

	// Prepare suspFn arguments in the dominating block before branching.
	suspAsyncSig := CoroV2AsyncSig(suspOrigSig)
	suspLowered := prog.FuncDecl(suspAsyncSig, InGo).raw.Type.(*types.Signature)
	suspParams := suspLowered.Params()
	suspArgs := make([]llvm.Value, 0, 5+len(liveArgs))
	suspArgs = append(suspArgs, gParam, resParam, savedCur)
	argBase := 3
	if resMode != CoroV2SyncResVoid {
		suspArgs = append(suspArgs, slot)
		argBase = 4
	}
	skipIdx := -1
	if !fallbackRaw.IsNil() {
		skipIdx = len(suspArgs)
		suspArgs = append(suspArgs, llvm.ConstInt(i1Ty, 0, false))
		argBase++
	}
	for i, la := range liveArgs {
		v := la
		if argBase+i < suspParams.Len() {
			v = checkExpr(la, suspParams.At(argBase+i).Type(), b)
		}
		suspArgs = append(suspArgs, v.impl)
	}

	childHdl := b.impl.CreateCall(calleeTy, callee, callArgs, "corov2.sf.child")
	if !envVal.IsNil() {
		prog.markClosureEnvCall(childHdl, 0)
	}

	suspBlk := ctx.AddBasicBlock(fn.impl, "corov2.sf.susp")
	syncBlk := ctx.AddBasicBlock(fn.impl, "corov2.sf.sync")
	panicBlk := ctx.AddBasicBlock(fn.impl, "corov2.sf.panic")
	okBlk := ctx.AddBasicBlock(fn.impl, "corov2.sf.ok")

	isSusp := b.impl.CreateICmp(llvm.IntNE, childHdl, nullPtr, "corov2.sf.is_susp")
	b.impl.CreateCondBr(isSusp, suspBlk, syncBlk)

	// Cold suspension path: tail-call the lazy continuation coroutine.
	b.impl.SetInsertPointAtEnd(suspBlk)
	suspHdl := b.impl.CreateCall(suspFn.Type.ll, suspFn.impl, suspArgs, "corov2.sf.susp_hdl")
	suspHdl.SetTailCall(true)
	b.impl.CreateRet(suspHdl)

	// Hot synchronous-completion path: release slab temp (if any), check panic.
	b.impl.SetInsertPointAtEnd(syncBlk)
	var loadedVal llvm.Value
	var loadedOut llvm.Value
	if resMode == CoroV2SyncResSlabTemp && totalSz16 > 0 {
		if hasNonZeroRet {
			loadedVal = b.impl.CreateLoad(retTy.ll, slot, "corov2.sf.val")
		}
		if hasOut {
			loadedOut = b.impl.CreateLoad(outElemTy.ll, outPtr, "corov2.sf.outval")
			b.impl.CreateStore(loadedOut, outLocalPtr)
		}
		memsetName := "llvm.memset.p0.i64"
		if prog.PointerSize() != 8 {
			memsetName = "llvm.memset.p0.i32"
		}
		memsetFnTy := llvm.FunctionType(prog.Void().ll, []llvm.Type{ptrTy, i8Ty, uptrTy, i1Ty}, false)
		memsetFn := b.Pkg.mod.NamedFunction(memsetName)
		if memsetFn.IsNil() {
			memsetFn = llvm.AddFunction(b.Pkg.mod, memsetName, memsetFnTy)
		}
		szVal := llvm.ConstInt(uptrTy, totalSz16, false)
		b.impl.CreateCall(memsetFnTy, memsetFn, []llvm.Value{
			slot,
			llvm.ConstInt(i8Ty, 0, false),
			szVal,
			llvm.ConstInt(i1Ty, 0, false),
		}, "")
		fcur := b.impl.CreateLoad(ptrTy, slabCurPtr, "corov2.sf.fcur")
		fexp := b.impl.CreateGEP(i8Ty, slot, []llvm.Value{szVal}, "corov2.sf.fexp")
		flifo := b.impl.CreateICmp(llvm.IntEQ, fcur, fexp, "corov2.sf.flifo")
		popFast := ctx.AddBasicBlock(fn.impl, "corov2.sf.pop_fast")
		popSlow := ctx.AddBasicBlock(fn.impl, "corov2.sf.pop_slow")
		afterPop := ctx.AddBasicBlock(fn.impl, "corov2.sf.after_pop")
		b.impl.CreateCondBr(flifo, popFast, popSlow)

		b.impl.SetInsertPointAtEnd(popFast)
		b.impl.CreateStore(slot, slabCurPtr)
		b.impl.CreateBr(afterPop)

		b.impl.SetInsertPointAtEnd(popSlow)
		freeFn, freeFnTy := b.Pkg.coroV2FreeHook()
		b.impl.CreateCall(freeFnTy, freeFn, []llvm.Value{gParam, slot, szVal}, "")
		b.impl.CreateBr(afterPop)

		b.impl.SetInsertPointAtEnd(afterPop)
	}
	panPtr := b.impl.CreateInBoundsGEP(i8Ty, gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, CoroV2OffsetPanicking, false),
	}, "corov2.sf.pan.ptr")
	panVal := b.impl.CreateLoad(i8Ty, panPtr, "corov2.sf.pan")
	isPan := b.impl.CreateICmp(llvm.IntNE, panVal, llvm.ConstInt(i8Ty, 0, false), "corov2.sf.is_pan")
	b.impl.CreateCondBr(isPan, panicBlk, okBlk)

	// Optional cold post-call fallback path (child already finished synchronously,
	// so skipSusp=true skips EmitSuspendPoint and runs the full post-call body).
	// Emitted after syncBlk so loadedVal/loadedOut (for CoroV2SyncResSlabTemp) dominate it.
	if !fallbackRaw.IsNil() && fallbackRaw.FirstInstruction().IsNil() {
		fbArgs := append([]llvm.Value(nil), suspArgs...)
		fbArgs[skipIdx] = llvm.ConstInt(i1Ty, 1, false)
		b.impl.SetInsertPointAtEnd(fallbackRaw)
		if resMode == CoroV2SyncResSlabTemp && totalSz16 > 0 {
			fbSaved := b.impl.CreateLoad(ptrTy, slabCurPtr, "corov2.sf.fb_saved")
			allocFn, allocFnTy := b.Pkg.coroV2AllocHook()
			fbSlot := b.impl.CreateCall(allocFnTy, allocFn, []llvm.Value{
				gParam, llvm.ConstInt(uptrTy, totalSz16, false), llvm.ConstInt(uptrTy, 16, false),
			}, "corov2.sf.fb_slot")
			if hasNonZeroRet {
				b.impl.CreateStore(loadedVal, fbSlot)
			}
			if hasOut {
				fbOutPtr := fbSlot
				if resSz16 > 0 {
					fbOutPtr = b.impl.CreateInBoundsGEP(i8Ty, fbSlot, []llvm.Value{
						llvm.ConstInt(i32Ty, resSz16, false),
					}, "corov2.sf.fb_outptr")
				}
				b.impl.CreateStore(loadedOut, fbOutPtr)
			}
			fbArgs[2] = fbSaved
			fbArgs[3] = fbSlot
		} else {
			fbArgs[2] = nullPtr
		}
		fbHdl := b.impl.CreateCall(suspFn.Type.ll, suspFn.impl, fbArgs, "corov2.sf.fb_hdl")
		fbHdl.SetTailCall(true)
		b.impl.CreateRet(fbHdl)
	}

	b.impl.SetInsertPointAtEnd(panicBlk)
	if !descGlobal.IsNil() {
		traceFn, traceFnTy := b.Pkg.coroV2PushTraceHook()
		b.impl.CreateCall(traceFnTy, traceFn, []llvm.Value{
			gParam, descGlobal, llvm.ConstInt(i32Ty, uint64(line), false),
		}, "")
	}
	b.impl.CreateRet(nullPtr)

	b.impl.SetInsertPointAtEnd(okBlk)
	if b.blk != nil {
		b.blk.last = okBlk
	}
	if resMode == CoroV2SyncResVoid || retTy == prog.Void() {
		if retTy == prog.Void() {
			return Nil
		}
		return prog.Zero(retTy)
	}
	if !hasNonZeroRet {
		return prog.Zero(retTy)
	}
	if resMode == CoroV2SyncResReuseCaller {
		loadedVal = b.impl.CreateLoad(retTy.ll, slot, "corov2.sf.val")
	}
	return Expr{loadedVal, retTy}
}

// EmitCoroV2SyncFastCallIfaceMethod invokes a single interface method callee
// directly from a plain non-coroutine $async function.
func (b Builder) EmitCoroV2SyncFastCallIfaceMethod(
	fn Function,
	imethodExpr Expr,
	origSig *types.Signature,
	args []Expr,
	resMode CoroV2SyncResMode,
	suspFn Function,
	suspOrigSig *types.Signature,
	liveArgs []Expr,
	descGlobal llvm.Value,
	line uint32,
	fallbackRaw llvm.BasicBlock,
) Expr {
	prog := b.Prog
	codeExpr := b.Field(imethodExpr, 0)
	recvData := b.Field(imethodExpr, 1)

	recvParam := types.NewParam(token.NoPos, nil, "$recv", types.Typ[types.UnsafePointer])
	withRecvSig := FuncAddCtx(recvParam, origSig)
	asyncSig := CoroV2AsyncSig(withRecvSig)
	calleeTy := prog.FuncDecl(asyncSig, InGo).ll

	allArgs := make([]Expr, 0, len(args)+1)
	allArgs = append(allArgs, recvData)
	allArgs = append(allArgs, args...)
	return b.EmitCoroV2SyncFastCall(fn, codeExpr.impl, calleeTy, llvm.Value{}, withRecvSig, allArgs, resMode, suspFn, suspOrigSig, liveArgs, descGlobal, line, fallbackRaw)
}

// EmitCoroV2SyncFastCallClosure invokes a single closure/funcval callee
// directly from a plain non-coroutine $async function.
func (b Builder) EmitCoroV2SyncFastCallClosure(
	fn Function,
	closureExpr Expr,
	origSig *types.Signature,
	args []Expr,
	resMode CoroV2SyncResMode,
	suspFn Function,
	suspOrigSig *types.Signature,
	liveArgs []Expr,
	descGlobal llvm.Value,
	line uint32,
	fallbackRaw llvm.BasicBlock,
) Expr {
	prog := b.Prog
	codeExpr := b.Field(closureExpr, 0)
	envExpr := b.Field(closureExpr, 1)
	b.AssertNilDeref(codeExpr)

	asyncSig := CoroV2AsyncSig(origSig)
	envParam := types.NewParam(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	envSig := FuncAddCtx(envParam, asyncSig)
	envFnTy := prog.FuncDecl(envSig, InGo).ll

	if prog.closureEnvABI() != closureEnvExplicit {
		hiddenCode := b.hideClosureCodeIdentity(codeExpr)
		return b.EmitCoroV2SyncFastCall(fn, hiddenCode.impl, envFnTy, envExpr.impl, origSig, args, resMode, suspFn, suspOrigSig, liveArgs, descGlobal, line, fallbackRaw)
	}
	ctx := prog.ctx
	noEnvFnTy := prog.FuncDecl(asyncSig, InGo).ll
	isNull := b.impl.CreateICmp(llvm.IntEQ, envExpr.impl, llvm.ConstNull(prog.VoidPtr().ll), "sf.env.null")
	noEnvBlk := ctx.AddBasicBlock(fn.impl, "sf.clos.noenv")
	withEnvBlk := ctx.AddBasicBlock(fn.impl, "sf.clos.env")
	mergeBlk := ctx.AddBasicBlock(fn.impl, "sf.clos.merge")
	b.impl.CreateCondBr(isNull, noEnvBlk, withEnvBlk)

	b.impl.SetInsertPointAtEnd(noEnvBlk)
	if b.blk != nil {
		b.blk.last = noEnvBlk
	}
	r1 := b.EmitCoroV2SyncFastCall(fn, codeExpr.impl, noEnvFnTy, llvm.Value{}, origSig, args, resMode, suspFn, suspOrigSig, liveArgs, descGlobal, line, fallbackRaw)
	endNoEnv := b.impl.GetInsertBlock()
	b.impl.CreateBr(mergeBlk)

	b.impl.SetInsertPointAtEnd(withEnvBlk)
	if b.blk != nil {
		b.blk.last = withEnvBlk
	}
	r2 := b.EmitCoroV2SyncFastCall(fn, codeExpr.impl, envFnTy, envExpr.impl, origSig, args, resMode, suspFn, suspOrigSig, liveArgs, descGlobal, line, fallbackRaw)
	endWithEnv := b.impl.GetInsertBlock()
	b.impl.CreateBr(mergeBlk)

	b.impl.SetInsertPointAtEnd(mergeBlk)
	if b.blk != nil {
		b.blk.last = mergeBlk
	}
	retTy := prog.coroV2RetType(origSig)
	if retTy == prog.Void() {
		return Nil
	}
	if resMode == CoroV2SyncResVoid || prog.SizeOf(retTy) == 0 {
		return prog.Zero(retTy)
	}
	phi := b.impl.CreatePHI(retTy.ll, "sf.clos.res")
	phi.AddIncoming([]llvm.Value{r1.impl, r2.impl}, []llvm.BasicBlock{endNoEnv, endWithEnv})
	return Expr{phi, retTy}
}

// EmitCoroV2TailPersonality attaches the cleanup personality function to a
// non-coroutine tail-async function so Plain panics unwind cleanly into lpad.
func (b Builder) EmitCoroV2TailPersonality(fn Function) {
	fn.impl.SetPersonality(b.Pkg.coroV2PersonalityFunc())
}

// EmitClearPendingRecover clears g.PendingRecover (1-byte store) at the entry
// of a non-recover Async function so a direct deferred call's recover token
// cannot leak into sub-calls made by that deferred function.
func (c *CoroV2Builder) EmitClearPendingRecover() {
	b := c.b
	i8Ty := b.Prog.Byte().ll
	off := uint64(CoroV2OffsetSlabCur + 3*b.Prog.PointerSize())
	ptr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(b.Prog.tyInt32(), off, false),
	}, "corov2.pendrec.ptr")
	b.impl.CreateStore(llvm.ConstInt(i8Ty, 0, false), ptr)
}

// IfaceDataSlot returns a shared coroutine-frame pointer slot used to box
// direct-iface receiver values across synchronous interface method calls.
func (c *CoroV2Builder) IfaceDataSlot() llvm.Value {
	if c.ifaceDataSlot.IsNil() {
		c.ifaceDataSlot = c.EntryAlloca(c.b.Prog.tyVoidPtr(), "corov2.iface.data")
	}
	return c.ifaceDataSlot
}

// EntryAlloca inserts a static alloca at the very beginning of the function's
// entry block (strictly before llvm.coro.id), guaranteeing CoroSplit safety.
func (c *CoroV2Builder) EntryAlloca(ty llvm.Type, name string) llvm.Value {
	savedBlk := c.b.impl.GetInsertBlock()
	targetBlk := c.allocaBlk
	if targetBlk.IsNil() {
		targetBlk = c.entryBlk
	}
	first := targetBlk.FirstInstruction()
	if !first.IsNil() {
		c.b.impl.SetInsertPointBefore(first)
	} else {
		c.b.impl.SetInsertPointAtEnd(targetBlk)
	}
	v := c.b.impl.CreateAlloca(ty, name)
	if !savedBlk.IsNil() {
		c.b.impl.SetInsertPointAtEnd(savedBlk)
	}
	return v
}

// sharedCallResSlot returns a single per-coroutine scratch alloca reused across
// mutually exclusive sequential async operations (EmitCallAsync result,
// EmitChanSend/Recv element staging, EmitSleep timer storage). Finish() upgrades
// the placeholder i8 alloca to [callResMaxSize x i8] aligned to callResMaxAlign.
func (c *CoroV2Builder) sharedCallResSlot(ty llvm.Type) llvm.Value {
	sz := c.b.Prog.td.TypeAllocSize(ty)
	align := c.b.Prog.td.ABITypeAlignment(ty)
	if align < 1 {
		align = 1
	}
	if sz > c.callResMaxSize {
		c.callResMaxSize = sz
	}
	if align > c.callResMaxAlign {
		c.callResMaxAlign = align
	}
	if c.callResSlot.IsNil() {
		c.callResSlot = c.EntryAlloca(c.b.Prog.Byte().ll, "corov2.call.res")
	}
	return c.callResSlot
}

// sharedWaiterSlot returns a single per-coroutine Waiter storage alloca reused
// across sequential EmitChanSend and EmitChanRecv operations (separate from
// callResSlot because value staging and waiter storage are simultaneously live
// during a single channel operation).
func (c *CoroV2Builder) sharedWaiterSlot() llvm.Value {
	if c.waiterSlot.IsNil() {
		c.waiterSlot = c.EntryAlloca(c.b.Prog.coroV2WaiterStorageType(), "corov2.waiter")
	}
	return c.waiterSlot
}

// sharedTimerSlot returns a placeholder alloca for EmitSleep timer storage.
// Finish() merges it into waiterSlot (when present, since channel wait and
// time.Sleep are mutually exclusive within one coroutine), otherwise into
// callResSlot (when present), otherwise upgrades it to coroV2TimerStorageType.
func (c *CoroV2Builder) sharedTimerSlot() llvm.Value {
	if c.timerSlot.IsNil() {
		c.timerSlot = c.EntryAlloca(c.b.Prog.Byte().ll, "corov2.timer")
	}
	return c.timerSlot
}

func (c *CoroV2Builder) updateCurBlock(blk llvm.BasicBlock) {
	if c.b.blk != nil {
		c.b.blk.last = blk
	}
	c.b.impl.SetInsertPointAtEnd(blk)
}

func (c *CoroV2Builder) G() llvm.Value              { return c.gParam }
func (c *CoroV2Builder) ResPtr() llvm.Value         { return c.resParam }
func (c *CoroV2Builder) Handle() llvm.Value         { return c.handle }
func (c *CoroV2Builder) Desc() llvm.Value           { return c.descGlobal }
func (c *CoroV2Builder) BodyStart() llvm.BasicBlock { return c.bodyStart }

// SetSuspSavedCur marks this coroutine as a cold lazy .susp continuation whose
// epilogue rewinds g.SlabCur back to savedCur via __llgo_coro_free_susp when
// it is the outermost .susp frame on g's slab.
func (c *CoroV2Builder) SetSuspSavedCur(savedCur llvm.Value) { c.suspSavedCur = savedCur }

// EmitZeroSlabTemp zeroes szBytes (rounded up to 16) at slot inside a .susp
// continuation so conservative GC never retains stale pointers from a slab temp.
func (c *CoroV2Builder) EmitZeroSlabTemp(slot llvm.Value, sizeBytes uint64) {
	if sizeBytes == 0 {
		return
	}
	sz16 := (sizeBytes + 15) &^ 15
	b := c.b
	prog := b.Prog
	ptrTy := prog.VoidPtr().ll
	i8Ty := prog.Byte().ll
	uptrTy := prog.Uintptr().ll
	i1Ty := prog.Bool().ll
	memsetName := "llvm.memset.p0.i64"
	if prog.PointerSize() != 8 {
		memsetName = "llvm.memset.p0.i32"
	}
	memsetFnTy := llvm.FunctionType(prog.Void().ll, []llvm.Type{ptrTy, i8Ty, uptrTy, i1Ty}, false)
	memsetFn := b.Pkg.mod.NamedFunction(memsetName)
	if memsetFn.IsNil() {
		memsetFn = llvm.AddFunction(b.Pkg.mod, memsetName, memsetFnTy)
	}
	b.impl.CreateCall(memsetFnTy, memsetFn, []llvm.Value{
		slot,
		llvm.ConstInt(i8Ty, 0, false),
		llvm.ConstInt(uptrTy, sz16, false),
		llvm.ConstInt(i1Ty, 0, false),
	}, "")
}

// EmitArmFaultJmp installs a zero-overhead-when-disabled sigsetjmp recovery
// guard for debug.SetPanicOnFault(true) inside Async functions that have a
// recover block. When g.PanicOnFault == 0 (the 99.999% fast path), it executes
// a single byte load + branch and never touches sigsetjmp or heap memory.
func (c *CoroV2Builder) EmitArmFaultJmp(unwindBlk llvm.BasicBlock) {
	b := c.b
	prog := b.Prog
	if prog.target.GOARCH == "wasm" || prog.target.Target != "" || prog.target.effectiveGOOS() == "windows" {
		return
	}
	ctx := prog.ctx
	i1Ty := prog.Bool().ll
	i8Ty := prog.Byte().ll
	i32Ty := prog.tyInt32()
	ptrTy := prog.VoidPtr().ll
	nullPtr := llvm.ConstNull(ptrTy)

	c.faultJmpArmed = c.EntryAlloca(i1Ty, "corov2.fault.armed")
	c.savedFaultJmp = c.EntryAlloca(ptrTy, "corov2.fault.saved")
	b.impl.CreateStore(llvm.ConstInt(i1Ty, 0, false), c.faultJmpArmed)
	b.impl.CreateStore(nullPtr, c.savedFaultJmp)

	pofPtr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, CoroV2OffsetPanicOnFault, false),
	}, "corov2.pof.ptr")
	pofVal := b.impl.CreateLoad(i8Ty, pofPtr, "corov2.pof")
	pofOn := b.impl.CreateICmp(llvm.IntNE, pofVal, llvm.ConstInt(i8Ty, 0, false), "corov2.pof.on")

	armBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.fault.arm")
	trippedBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.fault.tripped")
	contBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.fault.cont")
	b.impl.CreateCondBr(pofOn, armBlk, contBlk)

	b.impl.SetInsertPointAtEnd(armBlk)
	if b.blk != nil {
		b.blk.last = armBlk
	}
	faultOff := uint64(CoroV2OffsetSlabCur + 2*prog.PointerSize())
	fjPtr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, faultOff, false),
	}, "corov2.fj.ptr")
	oldFJ := b.impl.CreateLoad(ptrTy, fjPtr, "corov2.fj.old")
	b.impl.CreateStore(oldFJ, c.savedFaultJmp)
	jb := b.AllocU(prog.rtType("SigjmpBuf"))
	b.impl.CreateStore(jb.impl, fjPtr)
	b.impl.CreateStore(llvm.ConstInt(i1Ty, 1, false), c.faultJmpArmed)
	rc := b.Sigsetjmp(jb, prog.IntVal(0, prog.CInt()))
	didJump := b.impl.CreateICmp(llvm.IntNE, rc.impl, llvm.ConstInt(rc.impl.Type(), 0, false), "corov2.fj.jumped")
	b.impl.CreateCondBr(didJump, trippedBlk, contBlk)

	b.impl.SetInsertPointAtEnd(trippedBlk)
	restoredFJ := b.impl.CreateLoad(ptrTy, c.savedFaultJmp, "corov2.fj.rest")
	fjPtr2 := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, faultOff, false),
	}, "corov2.fj.ptr2")
	b.impl.CreateStore(restoredFJ, fjPtr2)
	b.impl.CreateStore(llvm.ConstInt(i1Ty, 0, false), c.faultJmpArmed)
	b.impl.CreateBr(unwindBlk)

	c.updateCurBlock(contBlk)
}

func (c *CoroV2Builder) emitDisarmFaultJmp() {
	if c.faultJmpArmed.IsNil() {
		return
	}
	b := c.b
	prog := b.Prog
	ctx := prog.ctx
	i1Ty := prog.Bool().ll
	i8Ty := prog.Byte().ll
	i32Ty := prog.tyInt32()
	ptrTy := prog.VoidPtr().ll

	armed := b.impl.CreateLoad(i1Ty, c.faultJmpArmed, "corov2.fj.is_armed")
	disarmBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.fault.disarm")
	afterBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.fault.after")
	b.impl.CreateCondBr(armed, disarmBlk, afterBlk)

	b.impl.SetInsertPointAtEnd(disarmBlk)
	faultOff := uint64(CoroV2OffsetSlabCur + 2*prog.PointerSize())
	fjPtr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, faultOff, false),
	}, "corov2.fj.dptr")
	oldFJ := b.impl.CreateLoad(ptrTy, c.savedFaultJmp, "corov2.fj.dold")
	b.impl.CreateStore(oldFJ, fjPtr)
	b.impl.CreateStore(llvm.ConstInt(i1Ty, 0, false), c.faultJmpArmed)
	b.impl.CreateBr(afterBlk)

	b.impl.SetInsertPointAtEnd(afterBlk)
}

// EmitSuspendPoint emits a non-final coroutine suspension point and positions
// the builder at the resume block.
func (c *CoroV2Builder) EmitSuspendPoint(line uint32) llvm.BasicBlock {
	b := c.b
	prog := b.Prog
	ctx := prog.ctx

	c.emitDisarmFaultJmp()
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

	c.updateCurBlock(resumeBlk)
	return resumeBlk
}

// EmitAwaitChild suspends if childHandle != null and resumes at contBlk.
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

	c.updateCurBlock(contBlk)
	return contBlk
}

// EmitCheckPanic branches to unwindBlk if g.Panicking != 0, otherwise falls
// through into a fresh continuation block.
func (c *CoroV2Builder) EmitCheckPanic(unwindBlk llvm.BasicBlock) llvm.BasicBlock {
	if unwindBlk.IsNil() {
		return c.b.impl.GetInsertBlock()
	}
	b := c.b
	ctx := b.Prog.ctx
	isPan := c.EmitLoadPanicking()
	okBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.no_panic")
	b.impl.CreateCondBr(isPan, unwindBlk, okBlk)
	c.updateCurBlock(okBlk)
	return okBlk
}

// Preemption modes shared with runtime/internal/corov2.
const (
	coroV2NormalPreempt = 1
	coroV2FairPreempt   = 2
)

// EmitPreemptCheck emits a cooperative preemption poll. A local fairness
// request may yield only at a qualifying loop boundary.
func (c *CoroV2Builder) EmitPreemptCheck(line uint32, fairBoundary bool, carry []Expr) []Expr {
	b := c.b
	ctx := b.Prog.ctx
	i32Ty := b.Prog.tyInt32()

	fastBlk := b.impl.GetInsertBlock()
	var fairBlk llvm.BasicBlock
	preemptVal := b.impl.CreateLoad(i32Ty, c.gParam, "corov2.preempt")
	yieldBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.yield")
	contBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.yield.cont")
	if fairBoundary {
		needYield := b.impl.CreateICmp(llvm.IntNE, preemptVal, llvm.ConstInt(i32Ty, 0, false), "corov2.need_yield")
		checkBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.yield.check")
		fairBlk = ctx.AddBasicBlock(c.fn.impl, "corov2.yield.fair")
		b.impl.CreateCondBr(needYield, checkBlk, contBlk)

		b.impl.SetInsertPointAtEnd(checkBlk)
		fair := b.impl.CreateICmp(llvm.IntEQ, preemptVal, llvm.ConstInt(i32Ty, coroV2FairPreempt, false), "corov2.fair")
		b.impl.CreateCondBr(fair, fairBlk, yieldBlk)

		b.impl.SetInsertPointAtEnd(fairBlk)
		pollFn, pollTy := b.Pkg.coroV2PollFairRoot()
		allow := b.impl.CreateCall(pollTy, pollFn, []llvm.Value{c.gParam, c.frameSlot}, "corov2.yield.allowed")
		b.impl.CreateCondBr(allow, yieldBlk, contBlk)
	} else {
		needYield := b.impl.CreateICmp(llvm.IntEQ, preemptVal, llvm.ConstInt(i32Ty, coroV2NormalPreempt, false), "corov2.need_yield")
		b.impl.CreateCondBr(needYield, yieldBlk, contBlk)
	}

	b.impl.SetInsertPointAtEnd(yieldBlk)
	slots := make([]llvm.Value, len(carry))
	for i, value := range carry {
		slot := c.EntryAlloca(value.ll, "corov2.yield.save")
		// Keep mem2reg from reintroducing an SSA use across the suspend.
		b.impl.CreateStore(value.impl, slot).SetVolatile(true)
		slots[i] = slot
	}
	yieldFn, yieldFnTy := b.Pkg.coroV2YieldHook()
	b.impl.CreateCall(yieldFnTy, yieldFn, []llvm.Value{c.gParam}, "")
	c.EmitSuspendPoint(line)
	resumeBlk := b.impl.GetInsertBlock()
	reloaded := make([]llvm.Value, len(carry))
	for i, value := range carry {
		load := b.impl.CreateLoad(value.ll, slots[i], "corov2.yield.reload")
		load.SetVolatile(true)
		reloaded[i] = load
	}
	b.impl.CreateBr(contBlk)

	c.updateCurBlock(contBlk)
	merged := make([]Expr, len(carry))
	for i, value := range carry {
		phi := b.impl.CreatePHI(value.ll, "corov2.yield.value")
		phi.AddIncoming([]llvm.Value{value.impl, reloaded[i]}, []llvm.BasicBlock{fastBlk, resumeBlk})
		if fairBoundary {
			phi.AddIncoming([]llvm.Value{value.impl}, []llvm.BasicBlock{fairBlk})
		}
		merged[i] = Expr{phi, value.Type}
	}
	return merged
}

// EmitYield unconditionally yields the current goroutine back to the scheduler.
func (c *CoroV2Builder) EmitYield(line uint32) {
	yieldFn, yieldFnTy := c.b.Pkg.coroV2YieldHook()
	c.b.impl.CreateCall(yieldFnTy, yieldFn, []llvm.Value{c.gParam}, "")
	c.EmitSuspendPoint(line)
}

// EmitSleep suspends the current goroutine for durNs nanoseconds (if durNs > 0).
func (c *CoroV2Builder) EmitSleep(durNs Expr, line uint32) {
	b := c.b
	ctx := b.Prog.ctx
	timerSlot := c.sharedTimerSlot()
	sleepFn, sleepFnTy := b.Pkg.coroV2SleepStartHook()
	done := b.impl.CreateCall(sleepFnTy, sleepFn, []llvm.Value{c.gParam, durNs.impl, timerSlot}, "corov2.sleep_done")
	suspBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.sleep.susp")
	contBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.sleep.cont")
	b.impl.CreateCondBr(done, contBlk, suspBlk)

	b.impl.SetInsertPointAtEnd(suspBlk)
	c.EmitSuspendPoint(line)
	b.impl.CreateBr(contBlk)

	c.updateCurBlock(contBlk)
}

// EmitLoadPanicking loads g.Panicking (uint8 at offset 4) and returns i1.
func (c *CoroV2Builder) EmitLoadPanicking() llvm.Value {
	b := c.b
	i8Ty := b.Prog.Byte().ll
	ptr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(b.Prog.tyInt32(), CoroV2OffsetPanicking, false),
	}, "corov2.panicking.ptr")
	val := b.impl.CreateLoad(i8Ty, ptr, "corov2.panicking")
	return b.impl.CreateICmp(llvm.IntNE, val, llvm.ConstInt(i8Ty, 0, false), "corov2.is_panicking")
}

// EmitCallAsync invokes an Async callee (direct or indirect, with optional
// swiftself/nest closure env), awaits suspension, checks panic, and returns
// the Go return value.
func (c *CoroV2Builder) EmitCallAsync(
	callee llvm.Value,
	calleeTy llvm.Type,
	envVal llvm.Value,
	origSig *types.Signature,
	args []Expr,
	line uint32,
	unwindBlk llvm.BasicBlock,
) Expr {
	b := c.b
	prog := b.Prog
	retTy := prog.coroV2RetType(origSig)

	ptrTy := prog.VoidPtr().ll
	resSlot := llvm.ConstNull(ptrTy)
	hasNonZeroRet := retTy != prog.Void() && prog.SizeOf(retTy) > 0
	if hasNonZeroRet {
		resSlot = c.sharedCallResSlot(retTy.ll)
	}

	// Build physical parameter list: [env,] g, resSlot, goArgs...
	// Use the lowered FuncDecl signature so checkExpr sees closure struct types
	// ({ptr, ptr}) and wraps bare vkFuncDecl arguments automatically.
	asyncSig := CoroV2AsyncSig(origSig)
	loweredSig := prog.FuncDecl(asyncSig, InGo).raw.Type.(*types.Signature)
	goParams := loweredSig.Params()
	var callArgs []llvm.Value
	if !envVal.IsNil() {
		callArgs = append(callArgs, envVal)
	}
	callArgs = append(callArgs, c.gParam, resSlot)
	for i, arg := range args {
		v := arg
		if i+2 < goParams.Len() {
			v = checkExpr(arg, goParams.At(i+2).Type(), b)
		}
		callArgs = append(callArgs, v.impl)
	}

	childHdl := b.impl.CreateCall(calleeTy, callee, callArgs, "corov2.child")
	if !envVal.IsNil() {
		prog.markClosureEnvCall(childHdl, 0)
	}
	c.EmitAwaitChild(childHdl, line)
	c.EmitCheckPanic(unwindBlk)

	if retTy == prog.Void() {
		return Nil
	}
	if !hasNonZeroRet {
		return prog.Zero(retTy)
	}
	return Expr{b.impl.CreateLoad(retTy.ll, resSlot, "corov2.call.val"), retTy}
}

// EmitCallClosure calls a Go function value / closure using the uniform Async
// ABI with hidden swiftself/nest environment transport.
func (c *CoroV2Builder) EmitCallClosure(
	closureExpr Expr,
	origSig *types.Signature,
	args []Expr,
	line uint32,
	unwindBlk llvm.BasicBlock,
) Expr {
	b := c.b
	prog := b.Prog
	codeExpr := b.Field(closureExpr, 0)
	envExpr := b.Field(closureExpr, 1)
	b.AssertNilDeref(codeExpr)

	asyncSig := CoroV2AsyncSig(origSig)
	envParam := types.NewParam(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	envSig := FuncAddCtx(envParam, asyncSig)
	envFnTy := prog.FuncDecl(envSig, InGo).ll

	if prog.closureEnvABI() != closureEnvExplicit {
		hiddenCode := b.hideClosureCodeIdentity(codeExpr)
		return c.EmitCallAsync(hiddenCode.impl, envFnTy, envExpr.impl, origSig, args, line, unwindBlk)
	}

	// Explicit-env fallback (WASM): branch on env != nil.
	ctx := prog.ctx
	noEnvFnTy := prog.FuncDecl(asyncSig, InGo).ll
	isNull := b.impl.CreateICmp(llvm.IntEQ, envExpr.impl, llvm.ConstNull(prog.VoidPtr().ll), "env.null")
	noEnvBlk := ctx.AddBasicBlock(c.fn.impl, "clos.noenv")
	withEnvBlk := ctx.AddBasicBlock(c.fn.impl, "clos.env")
	mergeBlk := ctx.AddBasicBlock(c.fn.impl, "clos.merge")
	b.impl.CreateCondBr(isNull, noEnvBlk, withEnvBlk)

	b.impl.SetInsertPointAtEnd(noEnvBlk)
	r1 := c.EmitCallAsync(codeExpr.impl, noEnvFnTy, llvm.Value{}, origSig, args, line, unwindBlk)
	endNoEnv := b.impl.GetInsertBlock()
	b.impl.CreateBr(mergeBlk)

	b.impl.SetInsertPointAtEnd(withEnvBlk)
	r2 := c.EmitCallAsync(codeExpr.impl, envFnTy, envExpr.impl, origSig, args, line, unwindBlk)
	endWithEnv := b.impl.GetInsertBlock()
	b.impl.CreateBr(mergeBlk)

	c.updateCurBlock(mergeBlk)
	retTy := prog.coroV2RetType(origSig)
	if retTy == prog.Void() {
		return Nil
	}
	if prog.SizeOf(retTy) == 0 {
		return prog.Zero(retTy)
	}
	phi := b.impl.CreatePHI(retTy.ll, "clos.res")
	phi.AddIncoming([]llvm.Value{r1.impl, r2.impl}, []llvm.BasicBlock{endNoEnv, endWithEnv})
	return Expr{phi, retTy}
}

// EmitCallIfaceMethod invokes an interface method pair {ifn, data} using the
// uniform Async ABI: ifn(g, resSlot, data, args...) -> childHdl.
func (c *CoroV2Builder) EmitCallIfaceMethod(
	imethodExpr Expr,
	origSig *types.Signature,
	args []Expr,
	line uint32,
	unwindBlk llvm.BasicBlock,
) Expr {
	b := c.b
	prog := b.Prog
	codeExpr := b.Field(imethodExpr, 0)
	recvData := b.Field(imethodExpr, 1)

	recvParam := types.NewParam(token.NoPos, nil, "$recv", types.Typ[types.UnsafePointer])
	withRecvSig := FuncAddCtx(recvParam, origSig)
	asyncSig := CoroV2AsyncSig(withRecvSig)
	calleeTy := prog.FuncDecl(asyncSig, InGo).ll

	allArgs := make([]Expr, 0, len(args)+1)
	allArgs = append(allArgs, recvData)
	allArgs = append(allArgs, args...)
	return c.EmitCallAsync(codeExpr.impl, calleeTy, llvm.Value{}, withRecvSig, allArgs, line, unwindBlk)
}

// EmitCoroV2PlainCallIfaceMethod invokes an interface method pair {ifn, data}
// from a Plain function (e.g. runtime/internal/runtime.printany) using the
// uniform Async itab ABI: ifn(curG, &res, data, args...) -> hdl.
func (b Builder) EmitCoroV2PlainCallIfaceMethod(
	imethodExpr Expr,
	origSig *types.Signature,
	args []Expr,
) Expr {
	prog := b.Prog
	ptrTy := prog.VoidPtr().ll
	codeExpr := b.Field(imethodExpr, 0)
	recvData := b.Field(imethodExpr, 1)

	recvParam := types.NewParam(token.NoPos, nil, "$recv", types.Typ[types.UnsafePointer])
	withRecvSig := FuncAddCtx(recvParam, origSig)
	asyncSig := CoroV2AsyncSig(withRecvSig)
	calleeTy := prog.FuncDecl(asyncSig, InGo).ll
	loweredSig := prog.FuncDecl(asyncSig, InGo).raw.Type.(*types.Signature)
	goParams := loweredSig.Params()

	curGFn, curGFnTy := b.Pkg.declareCoroV2Hook("__llgo_coro_current_g", ptrTy, nil)
	gVal := b.impl.CreateCall(curGFnTy, curGFn, nil, "corov2.curg")

	retTy := prog.coroV2RetType(origSig)
	resSlot := llvm.ConstNull(ptrTy)
	hasNonZeroRet := retTy != prog.Void() && prog.SizeOf(retTy) > 0
	if hasNonZeroRet {
		resSlot = b.impl.CreateAlloca(retTy.ll, "corov2.iface.res")
	}

	callArgs := make([]llvm.Value, 0, len(args)+3)
	callArgs = append(callArgs, gVal, resSlot, recvData.impl)
	for i, arg := range args {
		v := arg
		if i+3 < goParams.Len() {
			v = checkExpr(arg, goParams.At(i+3).Type(), b)
		}
		callArgs = append(callArgs, v.impl)
	}
	b.impl.CreateCall(calleeTy, codeExpr.impl, callArgs, "")

	if retTy == prog.Void() {
		return Nil
	}
	if !hasNonZeroRet {
		return prog.Zero(retTy)
	}
	return Expr{b.impl.CreateLoad(retTy.ll, resSlot, "corov2.iface.val"), retTy}
}

// coroV2RtThunk returns a linkonce_odr Plain $async thunk for a runtime core
// algorithm (e.g. memequal64, strequal, structequal, arrayequal, typehash) so
// abi.Type.Equal and abi.MapType.Hasher always obey the universal Async closure
// ABI across both runtime internals and stdlib packages (reflect, hash/maphash,
// unique).
func (p Package) coroV2RtThunk(fnName string, hasEnv bool) Expr {
	p.NeedRuntime = true
	fn := p.Prog.runtime().Scope().Lookup(fnName).(*types.Func)
	name := FullName(fn.Pkg(), fnName)
	if p.fnlink != nil {
		name = p.fnlink(name)
	}
	sig := fn.Type().(*types.Signature)
	var env *types.Var
	var plainFn Function
	if hasEnv {
		env = types.NewVar(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
		plainFn = p.NewEnvFunc(name, sig, InGo, env, false)
	} else {
		plainFn = p.NewFunc(name, sig, InGo)
	}
	thunk := p.EmitCoroV2PlainThunk(name+"$async", sig, plainFn, env, true)
	return MakeCoroV2FuncValExpr(p.Prog, thunk, sig)
}

// EmitCoroV2PlainCallAsyncClosure invokes a Go closure {fn$async, env} from a
// Plain function (e.g. runtime/internal/runtime calling abi.Type.Equal or
// abi.MapType.Hasher). It suppresses cooperative loop preemption during the
// synchronous call and re-raises forced unwind if the callee panicked.
func (b Builder) EmitCoroV2PlainCallAsyncClosure(
	closureExpr Expr,
	origSig *types.Signature,
	args []Expr,
) Expr {
	prog := b.Prog
	ctx := prog.ctx
	ptrTy := prog.VoidPtr().ll
	i32Ty := prog.tyInt32()
	i8Ty := prog.Byte().ll
	nullPtr := llvm.ConstNull(ptrTy)

	codeExpr := b.Field(closureExpr, 0)
	envExpr := b.Field(closureExpr, 1)
	b.AssertNilDeref(codeExpr)

	asyncSig := CoroV2AsyncSig(origSig)
	envParam := types.NewParam(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	envSig := FuncAddCtx(envParam, asyncSig)
	envFnTy := prog.FuncDecl(envSig, InGo).ll
	loweredSig := prog.FuncDecl(asyncSig, InGo).raw.Type.(*types.Signature)
	goParams := loweredSig.Params()

	curGFn, curGFnTy := b.Pkg.declareCoroV2Hook("__llgo_coro_current_g", ptrTy, nil)
	gVal := b.impl.CreateCall(curGFnTy, curGFn, nil, "corov2.curg")

	entryAlloca := func(ty llvm.Type, name string) llvm.Value {
		ab := ctx.NewBuilder()
		defer ab.Dispose()
		entry := b.Func.impl.EntryBasicBlock()
		if first := entry.FirstInstruction(); !first.IsNil() {
			ab.SetInsertPointBefore(first)
		} else {
			ab.SetInsertPointAtEnd(entry)
		}
		return ab.CreateAlloca(ty, name)
	}

	retTy := prog.coroV2RetType(origSig)
	resSlot := nullPtr
	hasNonZeroRet := retTy != prog.Void() && prog.SizeOf(retTy) > 0
	if hasNonZeroRet {
		resSlot = entryAlloca(retTy.ll, "corov2.clos.res")
		b.impl.CreateStore(llvm.ConstNull(retTy.ll), resSlot)
	}

	savedPreempt := entryAlloca(i32Ty, "corov2.clos.preempt")
	b.impl.CreateStore(llvm.ConstInt(i32Ty, 0, false), savedPreempt)
	hasG := b.impl.CreateICmp(llvm.IntNE, gVal, nullPtr, "corov2.clos.hasg")
	saveBlk := ctx.AddBasicBlock(b.Func.impl, "corov2.clos.save")
	callBlk := ctx.AddBasicBlock(b.Func.impl, "corov2.clos.call")
	checkBlk := ctx.AddBasicBlock(b.Func.impl, "corov2.clos.check")
	panicBlk := ctx.AddBasicBlock(b.Func.impl, "corov2.clos.panic")
	doneBlk := ctx.AddBasicBlock(b.Func.impl, "corov2.clos.done")
	b.impl.CreateCondBr(hasG, saveBlk, callBlk)

	b.impl.SetInsertPointAtEnd(saveBlk)
	oldPreempt := b.impl.CreateLoad(i32Ty, gVal, "corov2.clos.oldp")
	b.impl.CreateStore(oldPreempt, savedPreempt)
	b.impl.CreateStore(llvm.ConstInt(i32Ty, 0, false), gVal)
	b.impl.CreateBr(callBlk)

	b.impl.SetInsertPointAtEnd(callBlk)
	if b.blk != nil {
		b.blk.last = callBlk
	}
	checkedArgs := make([]llvm.Value, len(args))
	for i, arg := range args {
		v := arg
		if i+2 < goParams.Len() {
			v = checkExpr(arg, goParams.At(i+2).Type(), b)
		}
		checkedArgs[i] = v.impl
	}

	if prog.closureEnvABI() != closureEnvExplicit {
		hiddenCode := b.hideClosureCodeIdentity(codeExpr)
		callArgs := make([]llvm.Value, 0, len(checkedArgs)+3)
		callArgs = append(callArgs, envExpr.impl, gVal, resSlot)
		callArgs = append(callArgs, checkedArgs...)
		call := b.impl.CreateCall(envFnTy, hiddenCode.impl, callArgs, "")
		prog.markClosureEnvCall(call, 0)
		b.impl.CreateCondBr(hasG, checkBlk, doneBlk)
	} else {
		noEnvFnTy := prog.FuncDecl(asyncSig, InGo).ll
		isNullEnv := b.impl.CreateICmp(llvm.IntEQ, envExpr.impl, nullPtr, "corov2.clos.noenv")
		noEnvBlk := ctx.AddBasicBlock(b.Func.impl, "corov2.clos.call_noenv")
		withEnvBlk := ctx.AddBasicBlock(b.Func.impl, "corov2.clos.call_env")
		b.impl.CreateCondBr(isNullEnv, noEnvBlk, withEnvBlk)

		b.impl.SetInsertPointAtEnd(noEnvBlk)
		noEnvArgs := make([]llvm.Value, 0, len(checkedArgs)+2)
		noEnvArgs = append(noEnvArgs, gVal, resSlot)
		noEnvArgs = append(noEnvArgs, checkedArgs...)
		b.impl.CreateCall(noEnvFnTy, codeExpr.impl, noEnvArgs, "")
		b.impl.CreateCondBr(hasG, checkBlk, doneBlk)

		b.impl.SetInsertPointAtEnd(withEnvBlk)
		envArgs := make([]llvm.Value, 0, len(checkedArgs)+3)
		envArgs = append(envArgs, envExpr.impl, gVal, resSlot)
		envArgs = append(envArgs, checkedArgs...)
		b.impl.CreateCall(envFnTy, codeExpr.impl, envArgs, "")
		b.impl.CreateCondBr(hasG, checkBlk, doneBlk)
	}

	b.impl.SetInsertPointAtEnd(checkBlk)
	restored := b.impl.CreateLoad(i32Ty, savedPreempt, "corov2.clos.restp")
	b.impl.CreateStore(restored, gVal)
	panPtr := b.impl.CreateInBoundsGEP(i8Ty, gVal, []llvm.Value{
		llvm.ConstInt(i32Ty, CoroV2OffsetPanicking, false),
	}, "corov2.clos.panptr")
	panVal := b.impl.CreateLoad(i8Ty, panPtr, "corov2.clos.pan")
	isPan := b.impl.CreateICmp(llvm.IntNE, panVal, llvm.ConstInt(i8Ty, 0, false), "corov2.clos.ispan")
	b.impl.CreateCondBr(isPan, panicBlk, doneBlk)

	b.impl.SetInsertPointAtEnd(panicBlk)
	unwindFn := b.Pkg.cFunc("llgo_coro_forced_unwind", NoArgsNoRet)
	b.impl.CreateCall(unwindFn.Type.ll, unwindFn.impl, nil, "")
	b.impl.CreateUnreachable()

	b.impl.SetInsertPointAtEnd(doneBlk)
	if b.blk != nil {
		b.blk.last = doneBlk
	}
	if retTy == prog.Void() {
		return Nil
	}
	if !hasNonZeroRet {
		return prog.Zero(retTy)
	}
	return Expr{b.impl.CreateLoad(retTy.ll, resSlot, "corov2.clos.val"), retTy}
}

// EmitChanSend lowers `ch <- x` directly inside an Async coroutine.
func (c *CoroV2Builder) EmitChanSend(ch, x Expr, line uint32, unwindBlk llvm.BasicBlock) {
	b := c.b
	prog := b.Prog
	ctx := prog.ctx
	i32Ty := prog.tyInt32()

	valPtr := llvm.ConstNull(prog.VoidPtr().ll)
	if prog.SizeOf(x.Type) > 0 {
		slot := c.sharedCallResSlot(x.Type.ll)
		b.impl.CreateStore(x.impl, slot)
		valPtr = slot
	}
	waiterSlot := c.sharedWaiterSlot()

	startFn, startFnTy := b.Pkg.coroV2ChanSendStartHook()
	status := b.impl.CreateCall(startFnTy, startFn, []llvm.Value{c.gParam, ch.impl, valPtr, waiterSlot}, "send.st")

	parkBlk := ctx.AddBasicBlock(c.fn.impl, "send.park")
	closedBlk := ctx.AddBasicBlock(c.fn.impl, "send.closed")
	doneBlk := ctx.AddBasicBlock(c.fn.impl, "send.done")

	sw := b.impl.CreateSwitch(status, doneBlk, 2)
	sw.AddCase(llvm.ConstInt(i32Ty, 0, false), parkBlk)
	sw.AddCase(llvm.ConstInt(i32Ty, 2, false), closedBlk)

	b.impl.SetInsertPointAtEnd(parkBlk)
	c.EmitSuspendPoint(line)
	afterFn, afterFnTy := b.Pkg.coroV2ChanSendAfterHook()
	panicWake := b.impl.CreateCall(afterFnTy, afterFn, []llvm.Value{waiterSlot}, "send.pw")
	isClosed := b.impl.CreateICmp(llvm.IntNE, panicWake, llvm.ConstInt(i32Ty, 0, false), "send.is_closed")
	b.impl.CreateCondBr(isClosed, closedBlk, doneBlk)

	b.impl.SetInsertPointAtEnd(closedBlk)
	c.EmitPanicString("send on closed channel", unwindBlk)

	c.updateCurBlock(doneBlk)
}

// EmitChanRecv lowers `<-ch` directly inside an Async coroutine.
func (c *CoroV2Builder) EmitChanRecv(ch Expr, commaOk bool, line uint32) Expr {
	b := c.b
	prog := b.Prog
	ctx := prog.ctx
	i32Ty := prog.tyInt32()
	i1Ty := prog.Bool().ll
	etyp := prog.Elem(ch.Type)

	hasElem := prog.SizeOf(etyp) > 0
	var dstPtr llvm.Value
	if hasElem {
		dstPtr = c.sharedCallResSlot(etyp.ll)
	} else {
		dstPtr = llvm.ConstNull(prog.VoidPtr().ll)
	}
	waiterSlot := c.sharedWaiterSlot()

	startFn, startFnTy := b.Pkg.coroV2ChanRecvStartHook()
	status := b.impl.CreateCall(startFnTy, startFn, []llvm.Value{c.gParam, ch.impl, dstPtr, waiterSlot}, "recv.st")

	parkBlk := ctx.AddBasicBlock(c.fn.impl, "recv.park")
	okBlk := ctx.AddBasicBlock(c.fn.impl, "recv.ok")
	closedBlk := ctx.AddBasicBlock(c.fn.impl, "recv.closed")
	doneBlk := ctx.AddBasicBlock(c.fn.impl, "recv.done")

	sw := b.impl.CreateSwitch(status, closedBlk, 2)
	sw.AddCase(llvm.ConstInt(i32Ty, 0, false), parkBlk)
	sw.AddCase(llvm.ConstInt(i32Ty, 1, false), okBlk)

	b.impl.SetInsertPointAtEnd(parkBlk)
	c.EmitSuspendPoint(line)
	afterFn, afterFnTy := b.Pkg.coroV2ChanRecvAfterHook()
	wakeOK := b.impl.CreateCall(afterFnTy, afterFn, []llvm.Value{waiterSlot}, "recv.woke_ok")
	parkEnd := b.impl.GetInsertBlock()
	b.impl.CreateBr(doneBlk)

	b.impl.SetInsertPointAtEnd(okBlk)
	b.impl.CreateBr(doneBlk)

	b.impl.SetInsertPointAtEnd(closedBlk)
	b.impl.CreateBr(doneBlk)

	c.updateCurBlock(doneBlk)
	okPhi := b.impl.CreatePHI(i1Ty, "recv.ok.phi")
	okPhi.AddIncoming(
		[]llvm.Value{wakeOK, llvm.ConstInt(i1Ty, 1, false), llvm.ConstInt(i1Ty, 0, false)},
		[]llvm.BasicBlock{parkEnd, okBlk, closedBlk},
	)

	var val Expr
	if hasElem {
		val = Expr{b.impl.CreateLoad(etyp.ll, dstPtr, "recv.elem"), etyp}
	} else {
		val = prog.Zero(etyp)
	}
	if commaOk {
		t := prog.Struct(etyp, prog.Bool())
		return b.aggregateValue(t, val.impl, okPhi)
	}
	return val
}

// EmitSelect lowers Go `select` (both blocking and non-blocking) directly
// inside an Async coroutine with zero heap allocations.
func (c *CoroV2Builder) EmitSelect(states []*SelectState, blocking bool, line uint32, unwindBlk llvm.BasicBlock) Expr {
	b := c.b
	prog := b.Prog
	ctx := prog.ctx
	n := len(states)
	ptrTy := prog.VoidPtr().ll
	intTy := prog.Int().ll
	i32Ty := prog.tyInt32()
	i1Ty := prog.Bool().ll
	nullPtr := llvm.ConstNull(ptrTy)

	chosenSlot := c.EntryAlloca(intTy, "corov2.sel.chosen")
	recvOKSlot := c.EntryAlloca(i1Ty, "corov2.sel.recvok")
	b.impl.CreateStore(llvm.ConstInt(intTy, ^uint64(0), true), chosenSlot)
	b.impl.CreateStore(llvm.ConstInt(i1Ty, 0, false), recvOKSlot)

	opTy := prog.coroV2SelectOpType()
	var opsArr llvm.Value
	recvSlots := make([]llvm.Value, n)
	recvTypes := make([]Type, n)
	if n > 0 {
		opsArr = c.EntryAlloca(llvm.ArrayType(opTy, n), "corov2.sel.ops")
		for i, st := range states {
			var valPtr llvm.Value = nullPtr
			if st.Send {
				if prog.SizeOf(st.Value.Type) > 0 {
					slot := c.EntryAlloca(st.Value.Type.ll, "corov2.sel.sval")
					b.impl.CreateStore(st.Value.impl, slot)
					valPtr = slot
				}
			} else {
				etyp := prog.Elem(st.Chan.Type)
				recvTypes[i] = etyp
				if prog.SizeOf(etyp) > 0 {
					slot := c.EntryAlloca(etyp.ll, "corov2.sel.rval")
					b.impl.CreateStore(llvm.ConstNull(etyp.ll), slot)
					recvSlots[i] = slot
					valPtr = slot
				}
			}
			sendBit := uint64(0)
			if st.Send {
				sendBit = 1
			}
			opPtr := b.impl.CreateInBoundsGEP(opTy, opsArr, []llvm.Value{llvm.ConstInt(i32Ty, uint64(i), false)}, "")
			b.impl.CreateStore(st.Chan.impl, b.impl.CreateStructGEP(opTy, opPtr, 0, ""))
			b.impl.CreateStore(valPtr, b.impl.CreateStructGEP(opTy, opPtr, 1, ""))
			b.impl.CreateStore(llvm.ConstInt(i1Ty, sendBit, false), b.impl.CreateStructGEP(opTy, opPtr, 2, ""))
		}
	} else {
		opsArr = nullPtr
	}

	closedBlk := ctx.AddBasicBlock(c.fn.impl, "sel.closed")
	doneBlk := ctx.AddBasicBlock(c.fn.impl, "sel.done")

	if !blocking {
		tryFn, tryFnTy := b.Pkg.coroV2SelectTryHook()
		st := b.impl.CreateCall(tryFnTy, tryFn, []llvm.Value{
			c.gParam, opsArr, llvm.ConstInt(intTy, uint64(n), false), chosenSlot, recvOKSlot,
		}, "sel.try")
		isClosed := b.impl.CreateICmp(llvm.IntEQ, st, llvm.ConstInt(i32Ty, 2, false), "sel.closed_cmp")
		b.impl.CreateCondBr(isClosed, closedBlk, doneBlk)
	} else {
		stateSlot := c.EntryAlloca(prog.coroV2SelectStateStorageType(), "corov2.sel.state")
		var waitersArr llvm.Value = nullPtr
		if n > 0 {
			waitersArr = c.EntryAlloca(llvm.ArrayType(prog.coroV2WaiterStorageType(), n), "corov2.sel.waiters")
		}
		startFn, startFnTy := b.Pkg.coroV2SelectStartHook()
		st := b.impl.CreateCall(startFnTy, startFn, []llvm.Value{
			c.gParam, opsArr, llvm.ConstInt(intTy, uint64(n), false), stateSlot, waitersArr, chosenSlot, recvOKSlot,
		}, "sel.start")

		parkBlk := ctx.AddBasicBlock(c.fn.impl, "sel.park")
		sw := b.impl.CreateSwitch(st, doneBlk, 2)
		sw.AddCase(llvm.ConstInt(i32Ty, 0, false), parkBlk)
		sw.AddCase(llvm.ConstInt(i32Ty, 2, false), closedBlk)

		b.impl.SetInsertPointAtEnd(parkBlk)
		c.EmitSuspendPoint(line)
		afterFn, afterFnTy := b.Pkg.coroV2SelectAfterHook()
		pw := b.impl.CreateCall(afterFnTy, afterFn, []llvm.Value{
			stateSlot, waitersArr, llvm.ConstInt(intTy, uint64(n), false), chosenSlot, recvOKSlot,
		}, "sel.after")
		isClosed := b.impl.CreateICmp(llvm.IntNE, pw, llvm.ConstInt(i32Ty, 0, false), "sel.pw")
		b.impl.CreateCondBr(isClosed, closedBlk, doneBlk)
	}

	b.impl.SetInsertPointAtEnd(closedBlk)
	c.EmitPanicString("send on closed channel", unwindBlk)

	c.updateCurBlock(doneBlk)
	chosenVal := b.impl.CreateLoad(intTy, chosenSlot, "sel.chosen")
	recvOKVal := b.impl.CreateLoad(i1Ty, recvOKSlot, "sel.recvok")

	results := []llvm.Value{chosenVal, recvOKVal}
	typs := []Type{prog.Int(), prog.Bool()}
	for i, st := range states {
		if !st.Send {
			etyp := recvTypes[i]
			typs = append(typs, etyp)
			if !recvSlots[i].IsNil() {
				results = append(results, b.impl.CreateLoad(etyp.ll, recvSlots[i], "sel.rval"))
			} else {
				results = append(results, prog.Zero(etyp).impl)
			}
		}
	}
	return b.aggregateValue(prog.Struct(typs...), results...)
}

// EmitPanic initiates panic unwinding from inside an Async function.
func (c *CoroV2Builder) EmitPanic(val Expr, unwindBlk llvm.BasicBlock) {
	b := c.b
	panicFn, panicFnTy := b.Pkg.coroV2PanicHook()
	anyVal := checkExpr(val, b.Prog.Any().RawType(), b)
	b.impl.CreateCall(panicFnTy, panicFn, []llvm.Value{c.gParam, anyVal.impl}, "")
	b.impl.CreateBr(unwindBlk)
}

// EmitPanicString initiates a runtime string panic from inside an Async function.
func (c *CoroV2Builder) EmitPanicString(msg string, unwindBlk llvm.BasicBlock) {
	b := c.b
	fn, fnTy := b.Pkg.coroV2PanicStrHook()
	b.impl.CreateCall(fnTy, fn, []llvm.Value{c.gParam, b.Pkg.constGoString(msg)}, "")
	b.impl.CreateBr(unwindBlk)
}

// EmitGoexit initiates runtime.Goexit unwinding from inside an Async function.
func (c *CoroV2Builder) EmitGoexit(unwindBlk llvm.BasicBlock) {
	b := c.b
	fn, fnTy := b.Pkg.coroV2GoexitHook()
	b.impl.CreateCall(fnTy, fn, []llvm.Value{c.gParam}, "")
	b.impl.CreateBr(unwindBlk)
}

// EmitPushTrace records this frame onto g.PanicTrace during panic unwind.
func (c *CoroV2Builder) EmitPushTrace(line uint32) {
	fn, fnTy := c.b.Pkg.coroV2PushTraceHook()
	c.b.impl.CreateCall(fnTy, fn, []llvm.Value{
		c.gParam, c.descGlobal, llvm.ConstInt(c.b.Prog.tyInt32(), uint64(line), false),
	}, "")
}

// EmitArmRecover / EmitBindRecover / EmitDisarmRecover / EmitRecover implement
// exact Go recover() scoping across defer frames and suspension points.
func (c *CoroV2Builder) EmitArmRecover() llvm.Value {
	b := c.b
	prog := b.Prog
	ctx := prog.ctx
	i8Ty := prog.tyInt8()
	i32Ty := prog.tyInt32()
	uptrTy := prog.Uintptr().ll
	zero8 := llvm.ConstInt(i8Ty, 0, false)

	panPtr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, CoroV2OffsetPanicking, false),
	}, "corov2.arm.pan.ptr")
	pan := b.impl.CreateLoad(i8Ty, panPtr, "corov2.arm.pan")
	hpsPtr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(i32Ty, uint64(CoroV2OffsetSlabCur+3*prog.PointerSize()+1), false),
	}, "corov2.arm.hps.ptr")
	hps := b.impl.CreateLoad(i8Ty, hpsPtr, "corov2.arm.hps")
	needSlow := b.impl.CreateICmp(llvm.IntNE, b.impl.CreateOr(pan, hps, "corov2.arm.or"), zero8, "corov2.arm.slow")

	fastBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.arm.fast")
	slowBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.arm.slow")
	doneBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.arm.done")
	b.impl.CreateCondBr(needSlow, slowBlk, fastBlk)

	b.impl.SetInsertPointAtEnd(fastBlk)
	c.EmitClearPendingRecover()
	b.impl.CreateBr(doneBlk)

	b.impl.SetInsertPointAtEnd(slowBlk)
	fn, fnTy := b.Pkg.coroV2ArmRecoverHook()
	slowTok := b.impl.CreateCall(fnTy, fn, []llvm.Value{c.gParam}, "corov2.saved_tok")
	b.impl.CreateBr(doneBlk)

	c.updateCurBlock(doneBlk)
	phi := b.impl.CreatePHI(uptrTy, "corov2.arm.tok")
	phi.AddIncoming([]llvm.Value{llvm.ConstInt(uptrTy, 0, false), slowTok}, []llvm.BasicBlock{fastBlk, slowBlk})
	return phi
}

func (c *CoroV2Builder) EmitBindRecover() llvm.Value {
	fn, fnTy := c.b.Pkg.coroV2BindRecoverHook()
	return c.b.impl.CreateCall(fnTy, fn, []llvm.Value{c.gParam}, "corov2.my_tok")
}

func (c *CoroV2Builder) EmitDisarmRecover(savedTok llvm.Value) {
	b := c.b
	prog := b.Prog
	ctx := prog.ctx
	uptrTy := prog.Uintptr().ll
	c.EmitClearPendingRecover()
	isNZ := b.impl.CreateICmp(llvm.IntNE, savedTok, llvm.ConstInt(uptrTy, 0, false), "corov2.disarm.nz")
	slowBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.disarm.slow")
	doneBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.disarm.done")
	b.impl.CreateCondBr(isNZ, slowBlk, doneBlk)

	b.impl.SetInsertPointAtEnd(slowBlk)
	fn, fnTy := b.Pkg.coroV2DisarmRecoverHook()
	b.impl.CreateCall(fnTy, fn, []llvm.Value{c.gParam, savedTok}, "")
	b.impl.CreateBr(doneBlk)

	c.updateCurBlock(doneBlk)
}

func (c *CoroV2Builder) EmitRecover(myTok llvm.Value) Expr {
	fn, fnTy := c.b.Pkg.coroV2RecoverHook()
	v := c.b.impl.CreateCall(fnTy, fn, []llvm.Value{c.gParam, myTok}, "corov2.recovered")
	return Expr{v, c.b.Prog.Any()}
}

// EmitCoroV2Spawn calls __llgo_coro_spawn(parentGOrNil, entryFn, argPtr).
func (b Builder) EmitCoroV2Spawn(parentG llvm.Value, entryFn llvm.Value, argPtr llvm.Value) {
	if parentG.IsNil() {
		parentG = llvm.ConstNull(b.Prog.VoidPtr().ll)
	}
	if argPtr.IsNil() {
		argPtr = llvm.ConstNull(b.Prog.VoidPtr().ll)
	}
	fn, fnTy := b.Pkg.coroV2SpawnHook()
	b.impl.CreateCall(fnTy, fn, []llvm.Value{parentG, entryFn, argPtr}, "")
}

// EmitReturnExprs packs Go return expressions according to origSig's lowered
// InGo result types (matching Builder.Return) and branches to corov2.ret.
func (c *CoroV2Builder) EmitReturnExprs(origSig *types.Signature, results []Expr) {
	b := c.b
	prog := b.Prog
	declSig := prog.FuncDecl(origSig, InGo).raw.Type.(*types.Signature)
	tret := declSig.Results()
	switch len(results) {
	case 0:
		c.EmitReturn(llvm.Value{})
	case 1:
		raw := tret.At(0).Type()
		ret := checkExpr(results[0], raw, b)
		c.EmitReturn(ret.impl)
	default:
		n := tret.Len()
		typs := make([]Type, n)
		for i := 0; i < n; i++ {
			typs[i] = prog.Type(tret.At(i).Type(), InC)
		}
		typ := prog.Struct(typs...)
		expr := b.aggregateValue(typ, llvmParams(0, results, tret, b)...)
		c.EmitReturn(expr.impl)
	}
}

// EmitReturn branches from the current block to the shared coroutine
// completion block (corov2.ret), optionally storing retVal into *%res first.
func (c *CoroV2Builder) EmitReturn(retVal llvm.Value) {
	if !retVal.IsNil() && c.b.Prog.td.TypeAllocSize(retVal.Type()) > 0 {
		ptrTy := c.b.Prog.VoidPtr().ll
		ctx := c.b.Prog.ctx
		nonNull := c.b.impl.CreateICmp(llvm.IntNE, c.resParam, llvm.ConstNull(ptrTy), "corov2.res.nn")
		stBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.store")
		c.b.impl.CreateCondBr(nonNull, stBlk, c.retBlk)
		c.b.impl.SetInsertPointAtEnd(stBlk)
		c.b.impl.CreateStore(retVal, c.resParam)
		c.b.impl.CreateBr(c.retBlk)
		return
	}
	c.b.impl.CreateBr(c.retBlk)
}

// Finish emits the corov2.ret, corov2.cleanup, corov2.suspend, and single
// corov2.end epilogue blocks. Must be called once after all body blocks.
func (c *CoroV2Builder) Finish() {
	if c.finished {
		return
	}
	c.finished = true
	c.fn.coroV2Lpad = llvm.BasicBlock{}
	c.fn.coroV2 = nil

	b := c.b
	prog := b.Prog
	ctx := prog.ctx
	ptrTy := prog.VoidPtr().ll
	i8Ty := prog.Byte().ll
	i1Ty := prog.Bool().ll
	nullPtr := llvm.ConstNull(ptrTy)

	// Resolve EmitSleep timer storage before upgrading callResSlot: channel
	// waiters and EmitSleep are mutually exclusive, so reusing waiterSlot avoids
	// allocating a separate callResSlot in channel+sleep coroutines (allowing
	// them to fit inside G.inlineBuf with zero heap allocation).
	if !c.timerSlot.IsNil() {
		timerTy := prog.coroV2TimerStorageType()
		timerSz := prog.td.TypeAllocSize(timerTy)
		timerAlign := prog.td.ABITypeAlignment(timerTy)
		if timerAlign < 1 {
			timerAlign = 1
		}
		if !c.waiterSlot.IsNil() {
			waiterTy := prog.coroV2WaiterStorageType()
			waiterSz := prog.td.TypeAllocSize(waiterTy)
			waiterAlign := prog.td.ABITypeAlignment(waiterTy)
			sz := waiterSz
			if timerSz > sz {
				sz = timerSz
			}
			align := waiterAlign
			if timerAlign > align {
				align = timerAlign
			}
			realSlot := c.EntryAlloca(llvm.ArrayType(i8Ty, int(sz)), "corov2.waiter.buf")
			if align > 1 {
				realSlot.SetAlignment(align)
			}
			c.waiterSlot.ReplaceAllUsesWith(realSlot)
			c.waiterSlot.EraseFromParentAsInstruction()
			c.timerSlot.ReplaceAllUsesWith(realSlot)
			c.timerSlot.EraseFromParentAsInstruction()
			c.waiterSlot = realSlot
			c.timerSlot = realSlot
		} else if !c.callResSlot.IsNil() {
			if timerSz > c.callResMaxSize {
				c.callResMaxSize = timerSz
			}
			if timerAlign > c.callResMaxAlign {
				c.callResMaxAlign = timerAlign
			}
			c.timerSlot.ReplaceAllUsesWith(c.callResSlot)
			c.timerSlot.EraseFromParentAsInstruction()
			c.timerSlot = c.callResSlot
		} else {
			realSlot := c.EntryAlloca(timerTy, "corov2.timer.buf")
			c.timerSlot.ReplaceAllUsesWith(realSlot)
			c.timerSlot.EraseFromParentAsInstruction()
			c.timerSlot = realSlot
		}
	}

	// Upgrade the shared scratch alloca placeholder to the maximum size and ABI
	// alignment observed across all sequential async ops in this coroutine.
	if !c.callResSlot.IsNil() {
		sz := c.callResMaxSize
		if sz < 1 {
			sz = 1
		}
		realSlot := c.EntryAlloca(llvm.ArrayType(i8Ty, int(sz)), "corov2.call.res.buf")
		if c.callResMaxAlign > 1 {
			realSlot.SetAlignment(c.callResMaxAlign)
		}
		c.callResSlot.ReplaceAllUsesWith(realSlot)
		c.callResSlot.EraseFromParentAsInstruction()
		c.callResSlot = realSlot
	}

	freeFn, freeFnTy := b.Pkg.coroV2FreeHook()

	markBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.mark")
	freeCheckBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.free_check")
	freeBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.free")
	doneExitBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.done.exit")
	endBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.end")

	// Mark g.Completed = 1 BEFORE freeing (and zeroing!) the coroutine frame so
	// resumedSlot and c.gParam are never read after free.
	b.impl.SetInsertPointAtEnd(c.retBlk)
	c.emitDisarmFaultJmp()
	wasRes := b.impl.CreateLoad(i1Ty, c.resumedSlot, "corov2.was_resumed")
	b.impl.CreateCondBr(wasRes, markBlk, freeCheckBlk)

	b.impl.SetInsertPointAtEnd(markBlk)
	compPtr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
		llvm.ConstInt(prog.tyInt32(), CoroV2OffsetCompleted, false),
	}, "corov2.completed.ptr")
	b.impl.CreateStore(llvm.ConstInt(i8Ty, 1, false), compPtr)
	b.impl.CreateBr(freeCheckBlk)

	b.impl.SetInsertPointAtEnd(freeCheckBlk)
	fmem := b.coroV2Intrinsic("llvm.coro.free", ptrTy, []llvm.Value{c.id, c.handle}, "corov2.fmem")
	fnn := b.impl.CreateICmp(llvm.IntNE, fmem, nullPtr, "corov2.fnn")
	b.impl.CreateCondBr(fnn, freeBlk, doneExitBlk)

	b.impl.SetInsertPointAtEnd(freeBlk)
	uptrTy := prog.Uintptr().ll
	i32Ty := prog.tyInt32()
	fsz := b.coroV2Intrinsic("llvm.coro.size", uptrTy, nil, "corov2.fsize")
	fsz16 := b.impl.CreateAnd(
		b.impl.CreateAdd(fsz, llvm.ConstInt(uptrTy, 15, false), "corov2.fsz.p15"),
		llvm.ConstInt(uptrTy, ^uint64(15), false),
		"corov2.fsz16",
	)
	if !c.suspSavedCur.IsNil() {
		freeSuspFn, freeSuspFnTy := b.Pkg.coroV2FreeSuspHook()
		b.impl.CreateCall(freeSuspFnTy, freeSuspFn, []llvm.Value{c.gParam, fmem, fsz16, c.suspSavedCur}, "")
		b.impl.CreateBr(doneExitBlk)
	} else {
		freeFastBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.free_fast")
		freeSlowBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.ret.free_slow")

		fcurPtr := b.impl.CreateInBoundsGEP(i8Ty, c.gParam, []llvm.Value{
			llvm.ConstInt(i32Ty, CoroV2OffsetSlabCur, false),
		}, "corov2.fcur.ptr")
		fcur := b.impl.CreateLoad(ptrTy, fcurPtr, "corov2.fcur")
		fexp := b.impl.CreateGEP(i8Ty, fmem, []llvm.Value{fsz16}, "corov2.fexp")
		flifo := b.impl.CreateICmp(llvm.IntEQ, fcur, fexp, "corov2.flifo")
		b.impl.CreateCondBr(flifo, freeFastBlk, freeSlowBlk)

		b.impl.SetInsertPointAtEnd(freeFastBlk)
		memsetName := "llvm.memset.p0.i64"
		if prog.PointerSize() != 8 {
			memsetName = "llvm.memset.p0.i32"
		}
		memsetFnTy := llvm.FunctionType(prog.Void().ll, []llvm.Type{ptrTy, i8Ty, uptrTy, i1Ty}, false)
		memsetFn := b.Pkg.mod.NamedFunction(memsetName)
		if memsetFn.IsNil() {
			memsetFn = llvm.AddFunction(b.Pkg.mod, memsetName, memsetFnTy)
		}
		b.impl.CreateCall(memsetFnTy, memsetFn, []llvm.Value{
			fmem,
			llvm.ConstInt(i8Ty, 0, false),
			fsz16,
			llvm.ConstInt(i1Ty, 0, false),
		}, "")
		b.impl.CreateStore(fmem, fcurPtr)
		b.impl.CreateBr(doneExitBlk)

		b.impl.SetInsertPointAtEnd(freeSlowBlk)
		b.impl.CreateCall(freeFnTy, freeFn, []llvm.Value{c.gParam, fmem, fsz16}, "")
		b.impl.CreateBr(doneExitBlk)
	}

	cfreeBlk := ctx.AddBasicBlock(c.fn.impl, "corov2.cleanup.free")

	b.impl.SetInsertPointAtEnd(c.cleanupBlk)
	cmem := b.coroV2Intrinsic("llvm.coro.free", ptrTy, []llvm.Value{c.id, c.handle}, "corov2.cmem")
	cnn := b.impl.CreateICmp(llvm.IntNE, cmem, nullPtr, "corov2.cnn")
	b.impl.CreateCondBr(cnn, cfreeBlk, doneExitBlk)

	b.impl.SetInsertPointAtEnd(cfreeBlk)
	csz := b.coroV2Intrinsic("llvm.coro.size", uptrTy, nil, "corov2.csize")
	csz16 := b.impl.CreateAnd(
		b.impl.CreateAdd(csz, llvm.ConstInt(uptrTy, 15, false), "corov2.csz.p15"),
		llvm.ConstInt(uptrTy, ^uint64(15), false),
		"corov2.csz16",
	)
	b.impl.CreateCall(freeFnTy, freeFn, []llvm.Value{c.gParam, cmem, csz16}, "")
	b.impl.CreateBr(doneExitBlk)

	b.impl.SetInsertPointAtEnd(doneExitBlk)
	b.impl.CreateBr(endBlk)

	b.impl.SetInsertPointAtEnd(c.suspendBlk)
	b.impl.CreateBr(endBlk)

	b.impl.SetInsertPointAtEnd(endBlk)
	retPhi := b.impl.CreatePHI(ptrTy, "corov2.retval")
	retPhi.AddIncoming([]llvm.Value{nullPtr, c.handle}, []llvm.BasicBlock{doneExitBlk, c.suspendBlk})
	b.coroV2Intrinsic("llvm.coro.end", prog.Void().ll, []llvm.Value{c.handle, llvm.ConstInt(i1Ty, 0, false), llvm.ConstNull(ctx.TokenType())}, "")
	b.impl.CreateRet(retPhi)
}

// EmitCoroV2ResumeDestroyHelpers defines __llgo_coro_resume and
// __llgo_coro_destroy in the main entry module using LLVM's coroutine
// intrinsics (which coro-cleanup lowers into 2-instruction indirect jumps).
func (p Package) EmitCoroV2ResumeDestroyHelpers() {
	prog := p.Prog
	ctx := prog.ctx
	ptrTy := prog.VoidPtr().ll
	voidTy := prog.Void().ll
	helperTy := llvm.FunctionType(voidTy, []llvm.Type{ptrTy}, false)

	emit := func(sym, intr string) {
		if !p.mod.NamedFunction(sym).IsNil() {
			return
		}
		fn := llvm.AddFunction(p.mod, sym, helperTy)
		b := ctx.NewBuilder()
		defer b.Dispose()
		blk := ctx.AddBasicBlock(fn, "entry")
		b.SetInsertPointAtEnd(blk)
		intrFn := p.mod.NamedFunction(intr)
		if intrFn.IsNil() {
			intrFn = llvm.AddFunction(p.mod, intr, helperTy)
		}
		b.CreateCall(helperTy, intrFn, []llvm.Value{fn.Param(0)}, "")
		b.CreateRetVoid()
	}
	emit("__llgo_coro_resume", "llvm.coro.resume")
	emit("__llgo_coro_destroy", "llvm.coro.destroy")
}

// EmitCoroV2MainTask builds the root Async coroutine runtime.main$async
// that awaits each package init$async, main.init$async, and main.main$async
// via a compact constant function table and a single suspend loop.
func (p Package) EmitCoroV2MainTask(inits []string, mainInitName, mainMainName string) Function {
	fn := p.NewCoroV2Func("runtime.main$async", NoArgsNoRet, nil, false)
	fn.MakeBlocks(1)
	b := fn.NewBuilder()
	defer b.EndBuild()
	b.SetBlock(fn.Block(0))

	desc := p.EmitCoroV2FrameDesc("runtime.main", "<runtime>")
	c := b.BeginCoroV2(fn, fn.CoroV2GParam(), fn.CoroV2ResParam(), desc, true)

	ctx := p.Prog.ctx
	ptrTy := p.Prog.VoidPtr().ll
	i32Ty := p.Prog.tyInt32()
	unwindBlk := ctx.AddBasicBlock(fn.impl, "corov2.main.unwind")
	lpadBlk := ctx.AddBasicBlock(fn.impl, "corov2.main.lpad")
	fn.SetCoroV2Lpad(lpadBlk)

	asyncNoArgTy := p.Prog.FuncDecl(CoroV2AsyncSig(NoArgsNoRet), InGo).ll
	var syms []string
	for _, initSym := range inits {
		syms = append(syms, initSym+"$async")
	}
	if mainInitName != "" {
		syms = append(syms, mainInitName+"$async")
	}
	if mainMainName != "" {
		syms = append(syms, mainMainName+"$async")
	}
	if len(syms) > 0 {
		elems := make([]llvm.Value, len(syms))
		for i, sym := range syms {
			elems[i] = p.NewCoroV2Func(sym, NoArgsNoRet, nil, false).impl
		}
		tblVal := llvm.ConstArray(ptrTy, elems)
		tblGlobal := llvm.AddGlobal(p.mod, tblVal.Type(), ".corov2.main.tasks")
		tblGlobal.SetInitializer(tblVal)
		tblGlobal.SetGlobalConstant(true)
		tblGlobal.SetLinkage(llvm.PrivateLinkage)

		idxSlot := c.EntryAlloca(i32Ty, "corov2.main.idx")
		b.impl.CreateStore(llvm.ConstInt(i32Ty, 0, false), idxSlot)

		loopHdr := ctx.AddBasicBlock(fn.impl, "corov2.main.loop")
		loopBody := ctx.AddBasicBlock(fn.impl, "corov2.main.body")
		loopDone := ctx.AddBasicBlock(fn.impl, "corov2.main.done")
		b.impl.CreateBr(loopHdr)

		b.impl.SetInsertPointAtEnd(loopHdr)
		idxVal := b.impl.CreateLoad(i32Ty, idxSlot, "corov2.main.i")
		more := b.impl.CreateICmp(llvm.IntULT, idxVal, llvm.ConstInt(i32Ty, uint64(len(syms)), false), "corov2.main.more")
		b.impl.CreateCondBr(more, loopBody, loopDone)

		b.impl.SetInsertPointAtEnd(loopBody)
		if b.blk != nil {
			b.blk.last = loopBody
		}
		nextIdx := b.impl.CreateAdd(idxVal, llvm.ConstInt(i32Ty, 1, false), "corov2.main.next")
		b.impl.CreateStore(nextIdx, idxSlot)
		slotPtr := b.impl.CreateInBoundsGEP(tblVal.Type(), tblGlobal, []llvm.Value{
			llvm.ConstInt(i32Ty, 0, false),
			idxVal,
		}, "corov2.main.fnptr")
		callee := b.impl.CreateLoad(ptrTy, slotPtr, "corov2.main.fn")
		c.EmitCallAsync(callee, asyncNoArgTy, llvm.Value{}, NoArgsNoRet, nil, 0, unwindBlk)
		b.impl.CreateBr(loopHdr)

		b.impl.SetInsertPointAtEnd(loopDone)
		if b.blk != nil {
			b.blk.last = loopDone
		}
	}
	c.EmitReturn(llvm.Value{})

	b.impl.SetInsertPointAtEnd(lpadBlk)
	lpTy := ctx.StructType([]llvm.Type{ptrTy, i32Ty}, false)
	lp := b.impl.CreateLandingPad(lpTy, 0, "lp")
	lp.SetCleanup(true)
	b.impl.CreateBr(unwindBlk)

	b.impl.SetInsertPointAtEnd(unwindBlk)
	c.EmitPushTrace(0)
	c.EmitReturn(llvm.Value{})

	c.Finish()
	return fn
}

func fnCallsReturnsTwice(fn llvm.Value, retTwiceKind uint) bool {
	if fn.IsDeclaration() {
		return false
	}
	for _, bb := range fn.BasicBlocks() {
		for ins := bb.FirstInstruction(); !ins.IsNil(); ins = llvm.NextInstruction(ins) {
			op := ins.InstructionOpcode()
			if op != llvm.Call && op != llvm.Invoke {
				continue
			}
			callee := ins.CalledValue()
			if !callee.IsNil() && !callee.IsAFunction().IsNil() && !callee.GetEnumFunctionAttribute(retTwiceKind).IsNil() {
				return true
			}
		}
	}
	return false
}

func isZeroSizedAggregateType(td llvm.TargetData, ty llvm.Type) bool {
	if ty.IsNil() {
		return false
	}
	switch ty.TypeKind() {
	case llvm.StructTypeKind, llvm.ArrayTypeKind:
		return td.TypeAllocSize(ty) == 0
	default:
		return false
	}
}

// sanitizeCoroV2ZeroSizedValues replaces all uses of zero-sized aggregate
// parameters and SSA instructions inside presplit coroutines with
// zeroinitializer before coro-early/coro-split run. LLVM 22 CoroSplit can
// mis-spill/reload live-across-suspend zero-sized struct values ({}) as ptr
// when C-ABI AttrVoid elision has not yet removed empty parameters.
func sanitizeCoroV2ZeroSizedValues(td llvm.TargetData, mod llvm.Module, presplitKind uint) {
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if fn.IsDeclaration() || fn.GetEnumFunctionAttribute(presplitKind).IsNil() {
			continue
		}
		for _, param := range fn.Params() {
			ty := param.Type()
			if isZeroSizedAggregateType(td, ty) && !param.FirstUse().IsNil() {
				param.ReplaceAllUsesWith(llvm.ConstNull(ty))
			}
		}
		var erase []llvm.Value
		for _, bb := range fn.BasicBlocks() {
			for ins := bb.FirstInstruction(); !ins.IsNil(); ins = llvm.NextInstruction(ins) {
				ty := ins.Type()
				if !isZeroSizedAggregateType(td, ty) {
					continue
				}
				if !ins.FirstUse().IsNil() {
					ins.ReplaceAllUsesWith(llvm.ConstNull(ty))
				}
				switch ins.InstructionOpcode() {
				case llvm.PHI, llvm.ExtractValue, llvm.InsertValue:
					erase = append(erase, ins)
				case llvm.Load:
					if !ins.IsVolatile() {
						erase = append(erase, ins)
					}
				}
			}
		}
		for _, ins := range erase {
			if ins.FirstUse().IsNil() {
				ins.EraseFromParentAsInstruction()
			}
		}
	}
}

func fnHasOversizedAggregate(td llvm.TargetData, fn llvm.Value) bool {
	const maxPreSplitAggSize uint64 = 64 * 1024
	for _, p := range fn.Params() {
		ty := p.Type()
		if (ty.TypeKind() == llvm.StructTypeKind || ty.TypeKind() == llvm.ArrayTypeKind) && td.TypeAllocSize(ty) > maxPreSplitAggSize {
			return true
		}
	}
	for _, bb := range fn.BasicBlocks() {
		for ins := bb.FirstInstruction(); !ins.IsNil(); ins = llvm.NextInstruction(ins) {
			if alloca := ins.IsAAllocaInst(); !alloca.IsNil() {
				ty := alloca.AllocatedType()
				if (ty.TypeKind() == llvm.StructTypeKind || ty.TypeKind() == llvm.ArrayTypeKind) && td.TypeAllocSize(ty) > maxPreSplitAggSize {
					return true
				}
			}
		}
	}
	return false
}

const coroV2AllocaEscapePinName = "__llgo_corov2_alloca_escape"

// allocaEscapesViaExtractValue reports whether alloca flows (through pointer
// casts/GEPs/PHIs/selects) into an InsertValue whose aggregate result
// (through InsertValues/PHIs/selects) reaches an ExtractValue. LLVM 22's
// CoroFrame AllocaUseVisitor stops escape propagation at ExtractValueInst,
// which can otherwise leave such allocas on the native stack across suspends.
func allocaEscapesViaExtractValue(alloca llvm.Value) bool {
	ptrVisited := map[llvm.Value]bool{alloca: true}
	ptrQueue := []llvm.Value{alloca}
	aggVisited := map[llvm.Value]bool{}
	var aggQueue []llvm.Value

	for len(ptrQueue) > 0 {
		v := ptrQueue[0]
		ptrQueue = ptrQueue[1:]
		for u := v.FirstUse(); !u.IsNil(); u = u.NextUse() {
			usr := u.User()
			if usr.IsNil() || usr.IsAInstruction().IsNil() {
				continue
			}
			switch usr.InstructionOpcode() {
			case llvm.GetElementPtr, llvm.BitCast, llvm.PHI, llvm.Select:
				if !ptrVisited[usr] {
					ptrVisited[usr] = true
					ptrQueue = append(ptrQueue, usr)
				}
			case llvm.InsertValue:
				if !aggVisited[usr] {
					aggVisited[usr] = true
					aggQueue = append(aggQueue, usr)
				}
			}
		}
	}

	for len(aggQueue) > 0 {
		agg := aggQueue[0]
		aggQueue = aggQueue[1:]
		for u := agg.FirstUse(); !u.IsNil(); u = u.NextUse() {
			usr := u.User()
			if usr.IsNil() || usr.IsAInstruction().IsNil() {
				continue
			}
			switch usr.InstructionOpcode() {
			case llvm.ExtractValue:
				return true
			case llvm.InsertValue, llvm.PHI, llvm.Select:
				if !aggVisited[usr] {
					aggVisited[usr] = true
					aggQueue = append(aggQueue, usr)
				}
			}
		}
	}
	return false
}

// pinCoroV2AggregateEscapedAllocas inserts temporary escape-pin calls right
// after llvm.coro.begin for any presplit coroutine alloca that flows through
// insertvalue -> ... -> extractvalue so LLVM 22 CoroSplit is guaranteed to
// place the alloca in the coroutine frame. Calls and declaration are removed
// immediately after CoroV2SplitPipeline by unpinCoroV2AggregateEscapedAllocas.
func pinCoroV2AggregateEscapedAllocas(mod llvm.Module, presplitKind uint) {
	ctx := mod.Context()
	var pinFn llvm.Value
	var pinFnTy llvm.Type
	builder := ctx.NewBuilder()
	defer builder.Dispose()

	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if fn.IsDeclaration() || fn.GetEnumFunctionAttribute(presplitKind).IsNil() {
			continue
		}
		entry := fn.EntryBasicBlock()
		if entry.IsNil() {
			continue
		}
		var escaped []llvm.Value
		for ins := entry.FirstInstruction(); !ins.IsNil(); ins = llvm.NextInstruction(ins) {
			if alloca := ins.IsAAllocaInst(); !alloca.IsNil() {
				if allocaEscapesViaExtractValue(alloca) {
					escaped = append(escaped, alloca)
				}
			}
		}
		if len(escaped) == 0 {
			continue
		}
		var coroBegin llvm.Value
		for _, bb := range fn.BasicBlocks() {
			for ins := bb.FirstInstruction(); !ins.IsNil(); ins = llvm.NextInstruction(ins) {
				if ins.InstructionOpcode() == llvm.Call {
					callee := ins.CalledValue()
					if !callee.IsNil() && callee.Name() == "llvm.coro.begin" {
						coroBegin = ins
						break
					}
				}
			}
			if !coroBegin.IsNil() {
				break
			}
		}
		if coroBegin.IsNil() {
			continue
		}
		nextIns := llvm.NextInstruction(coroBegin)
		if nextIns.IsNil() {
			continue
		}
		if pinFn.IsNil() {
			ptrTy := llvm.PointerType(ctx.Int8Type(), 0)
			pinFnTy = llvm.FunctionType(ctx.VoidType(), []llvm.Type{ptrTy}, false)
			pinFn = mod.NamedFunction(coroV2AllocaEscapePinName)
			if pinFn.IsNil() {
				pinFn = llvm.AddFunction(mod, coroV2AllocaEscapePinName, pinFnTy)
			}
		}
		builder.SetInsertPointBefore(nextIns)
		for _, alloca := range escaped {
			builder.CreateCall(pinFnTy, pinFn, []llvm.Value{alloca}, "")
		}
	}
}

func unpinCoroV2AggregateEscapedAllocas(mod llvm.Module) {
	pinFn := mod.NamedFunction(coroV2AllocaEscapePinName)
	if pinFn.IsNil() {
		return
	}
	var calls []llvm.Value
	for u := pinFn.FirstUse(); !u.IsNil(); u = u.NextUse() {
		usr := u.User()
		if !usr.IsNil() && !usr.IsAInstruction().IsNil() {
			calls = append(calls, usr)
		}
	}
	for _, c := range calls {
		c.EraseFromParentAsInstruction()
	}
	pinFn.EraseFromParentAsFunction()
}

// LowerCoroV2Module runs LLVM 22's coroutine splitting pipeline on mod and
// verifies that no presplit llvm.coro.* intrinsics remain live.
func LowerCoroV2Module(prog Program, mod llvm.Module) error {
	mod.SetDataLayout(prog.DataLayout())
	mod.SetTarget(prog.Target().Spec().Triple)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
			if !fn.IsDeclaration() && llvm.VerifyFunction(fn, llvm.ReturnStatusAction) != nil {
				return fmt.Errorf("verify module before corov2 split (in %s): %w", fn.Name(), err)
			}
		}
		return fmt.Errorf("verify module before corov2 split: %w", err)
	}
	presplitKind := llvm.AttributeKindID("presplitcoroutine")
	sanitizeCoroV2ZeroSizedValues(prog.td, mod, presplitKind)

	pbo := llvm.NewPassBuilderOptions()
	defer pbo.Dispose()

	if err := mod.RunPasses("coro-early", prog.TargetMachine(), pbo); err != nil {
		return fmt.Errorf("run corov2 early pipeline: %w", err)
	}

	// Promote non-escaping allocas in presplit coroutines BEFORE coro-split
	// builds coroutine frames, while leaving non-coroutines, returns_twice
	// (sigsetjmp), and >64 KiB aggregate coroutines untouched.
	retTwiceKind := llvm.AttributeKindID("returns_twice")
	optNoneKind := llvm.AttributeKindID("optnone")
	noInlineKind := llvm.AttributeKindID("noinline")
	alwaysInlineKind := llvm.AttributeKindID("alwaysinline")
	optSizeKind := llvm.AttributeKindID("optsize")
	minSizeKind := llvm.AttributeKindID("minsize")

	type savedFnAttrs struct {
		fn              llvm.Value
		hadNoInline     bool
		hadAlwaysInline bool
		hadOptSize      bool
		hadMinSize      bool
	}
	var masked []savedFnAttrs
	hasEligibleCoro := false
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if fn.IsDeclaration() {
			continue
		}
		isCoro := !fn.GetEnumFunctionAttribute(presplitKind).IsNil()
		if isCoro && !fnCallsReturnsTwice(fn, retTwiceKind) && !fnHasOversizedAggregate(prog.td, fn) {
			hasEligibleCoro = true
			continue
		}
		if !fn.GetEnumFunctionAttribute(optNoneKind).IsNil() {
			continue
		}
		rec := savedFnAttrs{
			fn:              fn,
			hadNoInline:     !fn.GetEnumFunctionAttribute(noInlineKind).IsNil(),
			hadAlwaysInline: !fn.GetEnumFunctionAttribute(alwaysInlineKind).IsNil(),
			hadOptSize:      !fn.GetEnumFunctionAttribute(optSizeKind).IsNil(),
			hadMinSize:      !fn.GetEnumFunctionAttribute(minSizeKind).IsNil(),
		}
		if rec.hadAlwaysInline {
			fn.RemoveEnumFunctionAttribute(alwaysInlineKind)
		}
		if rec.hadOptSize {
			fn.RemoveEnumFunctionAttribute(optSizeKind)
		}
		if rec.hadMinSize {
			fn.RemoveEnumFunctionAttribute(minSizeKind)
		}
		if !rec.hadNoInline {
			fn.AddFunctionAttr(prog.ctx.CreateEnumAttribute(noInlineKind, 0))
		}
		fn.AddFunctionAttr(prog.ctx.CreateEnumAttribute(optNoneKind, 0))
		masked = append(masked, rec)
	}
	if hasEligibleCoro {
		if err := mod.RunPasses(CoroV2PreSplitPipeline, prog.TargetMachine(), pbo); err != nil {
			return fmt.Errorf("run corov2 pre-split pipeline: %w", err)
		}
	}
	for _, rec := range masked {
		rec.fn.RemoveEnumFunctionAttribute(optNoneKind)
		if !rec.hadNoInline {
			rec.fn.RemoveEnumFunctionAttribute(noInlineKind)
		}
		if rec.hadAlwaysInline {
			rec.fn.AddFunctionAttr(prog.ctx.CreateEnumAttribute(alwaysInlineKind, 0))
		}
		if rec.hadOptSize {
			rec.fn.AddFunctionAttr(prog.ctx.CreateEnumAttribute(optSizeKind, 0))
		}
		if rec.hadMinSize {
			rec.fn.AddFunctionAttr(prog.ctx.CreateEnumAttribute(minSizeKind, 0))
		}
	}

	pinCoroV2AggregateEscapedAllocas(mod, presplitKind)
	if err := mod.RunPasses(CoroV2SplitPipeline, prog.TargetMachine(), pbo); err != nil {
		unpinCoroV2AggregateEscapedAllocas(mod)
		return fmt.Errorf("run corov2 split pipeline: %w", err)
	}
	unpinCoroV2AggregateEscapedAllocas(mod)
	if err := mod.RunPasses(CoroV2PostCleanupPipeline, prog.TargetMachine(), pbo); err != nil {
		return fmt.Errorf("run corov2 post-cleanup pipeline: %w", err)
	}
	placeCoroV2ColdFunctions(prog, mod)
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
// Plain-call -> invoke helper inside Async functions

func (b Builder) shouldEmitCoroV2Invoke(fn Expr) bool {
	if b.Func == nil || b.Func.coroV2Lpad.IsNil() || b.blk == nil {
		return false
	}
	if fn.impl.IsNil() {
		return false
	}
	if !fn.impl.IsAFunction().IsNil() &&
		!fn.impl.GetEnumFunctionAttribute(llvm.AttributeKindID("nounwind")).IsNil() {
		return false
	}
	name := fn.impl.Name()
	if strings.HasPrefix(name, "llvm.") ||
		strings.HasPrefix(name, "__llgo_coro_") ||
		strings.HasSuffix(name, "$async") {
		return false
	}
	if name == "runtime.KeepAlive" ||
		strings.HasPrefix(name, "internal/bytealg.") ||
		strings.HasPrefix(name, "internal/runtime/atomic.") ||
		strings.HasPrefix(name, "github.com/xgo-dev/llgo/runtime/internal/sync/atomic.") {
		return false
	}
	switch name {
	case "memcmp", "memchr", "memcpy", "memmove", "memset",
		"strlen", "strnlen", "strcmp", "strncmp",
		"clock_gettime", "clock_gettime_nsec_np":
		return false
	}
	// Non-panicking runtime allocators/helpers must remain ordinary calls so
	// entry-block heap allocations (e.g. named results used by f.Recover)
	// strictly dominate corov2.lpad and corov2.unwind, and hot loops avoid
	// dead landing-pad edges and __gcc_except_tab LSDA bloat.
	if strings.HasPrefix(name, PkgRuntime+".") {
		short := strings.TrimPrefix(name, PkgRuntime+".")
		switch short {
		case "AllocZ", "AllocU", "AllocAtomicZ", "AllocAtomicU", "AllocRoot", "FreeRoot", "New", "NewArray",
			"Sigsetjmp", "Setjmp",
			"NewItab", "TryItab", "IfacePtrData", "IfacePtrDataLocal", "IfaceType", "EfaceType", "Implements",
			"MatchesClosure", "Typedmemmove", "Complex128Div",
			"strequal", "StringEqual", "StringLess", "StringCat",
			"StringToBytes", "StringToBytesWithLocal", "StringFromBytes",
			"StringFromRunes", "StringToRunes", "StringFrom", "StringFromCStr",
			"StringFromRune", "StringFromInt64", "StringFromUint64",
			"InitStringIter", "NewStringIter", "StringIterNext",
			"InitMapIter", "NewMapIter", "MapIterNext", "MapLen", "MapClear",
			"MapAccess1Fast32", "MapAccess2Fast32",
			"MapAccess1Fast64", "MapAccess2Fast64",
			"MapAccess1FastStr", "MapAccess2FastStr",
			"MapDeleteFast32", "MapDeleteFast64", "MapDeleteFastStr",
			"mapaccess1_faststr", "mapaccess2_faststr",
			"mapaccess1_fast32", "mapaccess2_fast32",
			"mapaccess1_fast64", "mapaccess2_fast64",
			"mapaccessSmallFastStr", "mapiterinit", "mapiternext",
			"SliceCopy", "SliceClear",
			"ChanLen", "ChanCap",
			"memequal", "memequal0", "memequal8", "memequal16", "memequal32",
			"memequal64", "memequal128", "memequalptr", "memequalzero",
			"memhash", "memhash0", "memhash8", "memhash16", "memhash32",
			"memhash64", "memhash128", "strhash",
			"fastrand", "fastrandn", "fastrand64",
			"GoString", "GoStringN", "GoBytes", "CString", "CBytes", "CStrCopy",
			"PrintBool", "PrintByte", "PrintInt", "PrintUint", "PrintHex",
			"PrintFloat", "PrintComplex", "PrintString", "PrintPointer",
			"PrintSlice", "PrintNL", "PrintSpace":
			return false
		}
	}
	return true
}

func (b Builder) emitCoroV2Invoke(fnTy llvm.Type, callee llvm.Value, args []llvm.Value) llvm.Value {
	contBlk := b.Prog.ctx.AddBasicBlock(b.Func.impl, "corov2.plain.ok")
	inv := b.impl.CreateInvoke(fnTy, callee, args, contBlk, b.Func.coroV2Lpad, "")
	b.blk.last = contBlk
	b.impl.SetInsertPointAtEnd(contBlk)
	return inv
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
	uptrTy := p.Prog.Uintptr().ll
	return p.declareCoroV2Hook("__llgo_coro_free", p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy, uptrTy})
}

func (p Package) coroV2FreeSuspHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	uptrTy := p.Prog.Uintptr().ll
	return p.declareCoroV2Hook("__llgo_coro_free_susp", p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy, uptrTy, ptrTy})
}

func (p Package) coroV2PushFrameHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	i32Ty := p.Prog.tyInt32()
	return p.declareCoroV2Hook("__llgo_coro_push_frame", p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy, ptrTy, ptrTy, i32Ty})
}

func (p Package) coroV2PollFairRoot() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_poll_fair_root", p.Prog.ctx.Int1Type(), []llvm.Type{ptrTy, ptrTy})
}

func (p Package) coroV2YieldHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_yield", p.Prog.Void().ll, []llvm.Type{ptrTy})
}

func (p Package) coroV2SpawnHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_spawn", p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy, ptrTy})
}

func (p Package) coroV2PanicHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_panic", p.Prog.Void().ll, []llvm.Type{ptrTy, p.Prog.Any().ll})
}

func (p Package) coroV2PanicStrHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	strTy := p.Prog.ctx.StructType([]llvm.Type{ptrTy, p.Prog.Int().ll}, false)
	return p.declareCoroV2Hook("__llgo_coro_panic_str", p.Prog.Void().ll, []llvm.Type{ptrTy, strTy})
}

func (p Package) coroV2GoexitHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_goexit", p.Prog.Void().ll, []llvm.Type{ptrTy})
}

func (p Package) coroV2ArmRecoverHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_arm_recover", p.Prog.Uintptr().ll, []llvm.Type{ptrTy})
}

func (p Package) coroV2BindRecoverHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_bind_recover", p.Prog.Uintptr().ll, []llvm.Type{ptrTy})
}

func (p Package) coroV2DisarmRecoverHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_disarm_recover", p.Prog.Void().ll, []llvm.Type{ptrTy, p.Prog.Uintptr().ll})
}

func (p Package) coroV2RecoverHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_recover", p.Prog.Any().ll, []llvm.Type{ptrTy, p.Prog.Uintptr().ll})
}

func (p Package) coroV2PushTraceHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	i32Ty := p.Prog.tyInt32()
	return p.declareCoroV2Hook("__llgo_coro_push_trace", p.Prog.Void().ll, []llvm.Type{ptrTy, ptrTy, i32Ty})
}

func (p Package) coroV2ChanSendStartHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_chan_send_start", p.Prog.tyInt32(), []llvm.Type{ptrTy, ptrTy, ptrTy, ptrTy})
}

func (p Package) coroV2ChanSendAfterHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_chan_send_after", p.Prog.tyInt32(), []llvm.Type{ptrTy})
}

func (p Package) coroV2ChanRecvStartHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_chan_recv_start", p.Prog.tyInt32(), []llvm.Type{ptrTy, ptrTy, ptrTy, ptrTy})
}

func (p Package) coroV2ChanRecvAfterHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_chan_recv_after", p.Prog.Bool().ll, []llvm.Type{ptrTy})
}

func (p Package) coroV2SelectTryHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_select_try", p.Prog.tyInt32(), []llvm.Type{ptrTy, ptrTy, p.Prog.Int().ll, ptrTy, ptrTy})
}

func (p Package) coroV2SelectStartHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_select_start", p.Prog.tyInt32(), []llvm.Type{ptrTy, ptrTy, p.Prog.Int().ll, ptrTy, ptrTy, ptrTy, ptrTy})
}

func (p Package) coroV2SelectAfterHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_select_after", p.Prog.tyInt32(), []llvm.Type{ptrTy, ptrTy, p.Prog.Int().ll, ptrTy, ptrTy})
}

func (p Package) coroV2SleepStartHook() (llvm.Value, llvm.Type) {
	ptrTy := p.Prog.VoidPtr().ll
	return p.declareCoroV2Hook("__llgo_coro_sleep_start", p.Prog.Bool().ll, []llvm.Type{ptrTy, p.Prog.Int64().ll, ptrTy})
}

func (p Package) coroV2PersonalityFunc() llvm.Value {
	fnTy := llvm.FunctionType(p.Prog.tyInt32(), nil, true)
	fn := p.mod.NamedFunction("__gcc_personality_v0")
	if fn.IsNil() {
		fn = llvm.AddFunction(p.mod, "__gcc_personality_v0", fnTy)
	}
	return fn
}

// SyscallErrnoLazy calls errnoFn only when r1 == -1, returning 0 otherwise,
// while preserving b.blk.last for downstream PHI resolution.
func (b Builder) SyscallErrnoLazy(r1, errnoFn Expr, uptr Type) Expr {
	prog := b.Prog
	minus1 := prog.IntVal(^uint64(0), uptr)
	cond := b.BinOp(token.EQL, r1, minus1)
	orig := b.impl.GetInsertBlock()
	updateTail := b.blk != nil && b.blk.last == orig
	var savedLast llvm.BasicBlock
	if b.blk != nil && !updateTail {
		savedLast = b.blk.last
	}
	blks := b.Func.MakeBlocks(2) // 0: errBlk, 1: doneBlk
	b.If(cond, blks[0], blks[1])
	b.SetBlockEx(blks[0], AtEnd, false)
	errno := b.Convert(uptr, b.Call(errnoFn))
	errEnd := b.impl.GetInsertBlock()
	b.Jump(blks[1])
	b.SetBlockEx(blks[1], AtEnd, false)
	phi := b.impl.CreatePHI(uptr.ll, "syscall.errno")
	phi.AddIncoming([]llvm.Value{prog.Zero(uptr).impl, errno.impl}, []llvm.BasicBlock{orig, errEnd})
	if updateTail {
		b.blk.last = blks[1].last
	} else if b.blk != nil {
		b.blk.last = savedLast
	}
	return Expr{phi, uptr}
}

// EmitOnceInitGlobal allocates a private writable global of type elem backed
// by a lock-free release/acquire one-time initialization guard (0=uninit,
// 1=init, 2=ready). initFn runs exactly once across all threads before any
// caller observes the returned pointer.
func (b Builder) EmitOnceInitGlobal(elem Type, initFn func(ptr Expr)) Expr {
	prog := b.Prog
	mod := b.Pkg.mod
	i32Ty := prog.tyInt32()

	dataGlobal := llvm.AddGlobal(mod, elem.ll, "__llgo_static_varargs")
	dataGlobal.SetInitializer(llvm.ConstNull(elem.ll))
	dataGlobal.SetLinkage(llvm.PrivateLinkage)
	if align := prog.AlignOf(elem); align > 0 {
		dataGlobal.SetAlignment(int(align))
	}

	stateGlobal := llvm.AddGlobal(mod, i32Ty, "__llgo_static_varargs_state")
	stateGlobal.SetInitializer(llvm.ConstInt(i32Ty, 0, false))
	stateGlobal.SetLinkage(llvm.PrivateLinkage)
	stateGlobal.SetAlignment(4)

	ptrExpr := Expr{dataGlobal, prog.Pointer(elem)}
	c0 := llvm.ConstInt(i32Ty, 0, false)
	c1 := llvm.ConstInt(i32Ty, 1, false)
	c2 := llvm.ConstInt(i32Ty, 2, false)

	orig := b.impl.GetInsertBlock()
	updateTail := b.blk != nil && b.blk.last == orig
	var savedLast llvm.BasicBlock
	if b.blk != nil && !updateTail {
		savedLast = b.blk.last
	}

	blks := b.Func.MakeBlocks(4) // 0: slow, 1: doInit, 2: wait, 3: cont
	stLoad := b.impl.CreateLoad(i32Ty, stateGlobal, "sv.state")
	stLoad.SetOrdering(llvm.AtomicOrderingAcquire)
	stLoad.SetAlignment(4)
	ready := b.impl.CreateICmp(llvm.IntEQ, stLoad, c2, "sv.ready")
	b.If(Expr{ready, prog.Bool()}, blks[3], blks[0])

	b.SetBlockEx(blks[0], AtEnd, false)
	cmpx := b.impl.CreateAtomicCmpXchg(stateGlobal, c0, c1, llvm.AtomicOrderingAcquireRelease, llvm.AtomicOrderingAcquire, false)
	won := b.impl.CreateExtractValue(cmpx, 1, "sv.won")
	b.If(Expr{won, prog.Bool()}, blks[1], blks[2])

	b.SetBlockEx(blks[1], AtEnd, false)
	initFn(ptrExpr)
	stStore := b.impl.CreateStore(c2, stateGlobal)
	stStore.SetOrdering(llvm.AtomicOrderingRelease)
	stStore.SetAlignment(4)
	b.Jump(blks[3])

	b.SetBlockEx(blks[2], AtEnd, false)
	stWait := b.impl.CreateLoad(i32Ty, stateGlobal, "sv.wait")
	stWait.SetOrdering(llvm.AtomicOrderingAcquire)
	stWait.SetAlignment(4)
	ready2 := b.impl.CreateICmp(llvm.IntEQ, stWait, c2, "sv.ready2")
	b.If(Expr{ready2, prog.Bool()}, blks[3], blks[2])

	b.SetBlockEx(blks[3], AtEnd, false)
	if updateTail {
		b.blk.last = blks[3].last
	} else if b.blk != nil {
		b.blk.last = savedLast
	}
	return ptrExpr
}
