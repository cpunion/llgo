// Package abi contains target-independent lowering for LLGo's internal ABI.
package abi

import "github.com/xgo-dev/llvm"

const (
	// MaxStackVarSize matches cmd/compile's default limit for explicitly
	// declared variables. Values larger than this must not live on LLGo's
	// fixed native stack.
	MaxStackVarSize uint64 = 128 * 1024
	// MaxImplicitStackVarSize matches cmd/compile's default limit for
	// compiler-generated temporaries.
	MaxImplicitStackVarSize uint64 = 64 * 1024

	deferredCopyMetadata = "llgo.defer.arg.copy"
	runtimeAllocU        = "github.com/xgo-dev/llgo/runtime/internal/runtime.AllocU"
)

// LowerLargeAggregates converts oversized direct aggregate returns and copies
// to indirect memory operations before target-specific C ABI lowering runs.
func LowerLargeAggregates(td llvm.TargetData, m llvm.Module) {
	l := largeAggregateLowerer{td: td}
	l.transformModule(m)
}

// MarkDeferredArgumentCopy identifies a byte-array capture whose C ABI copies
// can otherwise be expanded into thousands of registers during instruction
// selection. Marking the load leaves it available for targets that pass it
// directly instead of materializing a store.
func MarkDeferredArgumentCopy(ctx llvm.Context, load llvm.Value) {
	typ := load.Type()
	if typ.TypeKind() == llvm.ArrayTypeKind && typ.ElementType() == ctx.Int8Type() && typ.ArrayLength() >= 8192 {
		load.SetMetadata(ctx.MDKindID(deferredCopyMetadata), ctx.MDNode(nil))
	}
}

// LowerLargeAggregateCopies converts remaining oversized (>64 KiB) copies and
// marked deferred-argument copies materialized by C ABI lowering into memory
// intrinsics before LLVM -O2 runs.
func LowerLargeAggregateCopies(td llvm.TargetData, m llvm.Module) {
	l := largeAggregateLowerer{td: td}
	l.transformStoredLoads(m, true)
}

type largeAggregateLowerer struct {
	td llvm.TargetData
}

func (l largeAggregateLowerer) isLargeAggregate(typ llvm.Type) bool {
	switch typ.TypeKind() {
	case llvm.ArrayTypeKind, llvm.StructTypeKind:
		return l.td.TypeAllocSize(typ) > MaxImplicitStackVarSize
	}
	return false
}

func (l largeAggregateLowerer) indirectType(ctx llvm.Context, typ llvm.Type) llvm.Type {
	params := append([]llvm.Type{llvm.PointerType(typ.ReturnType(), 0)}, typ.ParamTypes()...)
	return llvm.FunctionType(ctx.VoidType(), params, typ.IsFunctionVarArg())
}

func (l largeAggregateLowerer) transformModule(m llvm.Module) {
	var calls []llvm.Value
	var funcs []llvm.Value
	for fn := m.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if fn.IntrinsicID() == 0 && l.isLargeAggregate(fn.GlobalValueType().ReturnType()) {
			funcs = append(funcs, fn)
		}
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			for instr := bb.FirstInstruction(); !instr.IsNil(); instr = llvm.NextInstruction(instr) {
				isCall := !instr.IsACallInst().IsNil()
				isInvoke := !instr.IsAInvokeInst().IsNil()
				if (isCall || isInvoke) &&
					instr.CalledValue().IntrinsicID() == 0 &&
					l.isLargeAggregate(instr.CalledFunctionType().ReturnType()) {
					calls = append(calls, instr)
				}
			}
		}
	}
	for _, call := range calls {
		l.transformCall(m, call)
	}
	for _, fn := range funcs {
		l.transformFunc(m, fn)
	}
	l.transformStoredLoads(m, false)
}

// transformStoredLoads prevents a large aggregate load from reaching
// SelectionDAG as one enormous SSA value. Lower an adjacent load/store pair
// directly to memmove. When the value is stored later or more than once,
// preserve Go assignment semantics by taking one snapshot at the original
// load and copying that snapshot to every destination at the original sites.
func (l largeAggregateLowerer) transformStoredLoads(m llvm.Module, lowerDeferred bool) {
	deferredKind := m.Context().MDKindID(deferredCopyMetadata)
	var loads []llvm.Value
	for fn := m.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			for instr := bb.FirstInstruction(); !instr.IsNil(); instr = llvm.NextInstruction(instr) {
				load := instr.IsALoadInst()
				if !load.IsNil() && !load.IsVolatile() &&
					(l.isLargeAggregate(load.Type()) || (lowerDeferred && !load.Metadata(deferredKind).IsNil())) {
					if _, ok := storedLoadUsers(load); ok {
						loads = append(loads, load)
					}
				}
			}
		}
	}
	for _, load := range loads {
		l.transformStoredLoad(m, load)
	}
}

func storedLoadUsers(load llvm.Value) ([]llvm.Value, bool) {
	var stores []llvm.Value
	for use := load.FirstUse(); !use.IsNil(); use = use.NextUse() {
		store := use.User().IsAStoreInst()
		if store.IsNil() || store.IsVolatile() || store.Operand(0) != load {
			return nil, false
		}
		stores = append(stores, store)
	}
	return stores, len(stores) != 0
}

func (l largeAggregateLowerer) transformStoredLoad(m llvm.Module, load llvm.Value) {
	stores, ok := storedLoadUsers(load)
	if !ok {
		return
	}
	ctx := m.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	typ := load.Type()

	b.SetInsertPointBefore(load)
	if len(stores) == 1 && llvm.NextInstruction(load) == stores[0] {
		copy := l.callMemmove(ctx, b, stores[0].Operand(1), load.Operand(0), typ)
		copy.InstructionSetDebugLoc(load.InstructionDebugLoc())
		stores[0].EraseFromParentAsInstruction()
		load.EraseFromParentAsInstruction()
		return
	}
	snapshot := l.allocResult(m, ctx, b, typ)
	copy := l.callMemcpy(ctx, b, snapshot, load.Operand(0), typ)
	copy.InstructionSetDebugLoc(load.InstructionDebugLoc())
	for _, store := range stores {
		b.SetInsertPointBefore(store)
		copy := l.callMemcpy(ctx, b, store.Operand(1), snapshot, typ)
		copy.InstructionSetDebugLoc(store.InstructionDebugLoc())
		store.EraseFromParentAsInstruction()
	}
	load.EraseFromParentAsInstruction()
}

func (l largeAggregateLowerer) transformCall(m llvm.Module, call llvm.Value) {
	ctx := m.Context()
	oldType := call.CalledFunctionType()
	retType := oldType.ReturnType()
	newType := l.indirectType(ctx, oldType)
	b := ctx.NewBuilder()
	defer b.Dispose()
	b.SetInsertPointBefore(call)

	isInvoke := !call.IsAInvokeInst().IsNil()
	result := l.allocResult(m, ctx, b, retType)
	fixedCount := oldType.ParamTypesCount()
	params := make([]llvm.Value, 1, fixedCount+1)
	params[0] = result
	reflectMethodByName := call.GetCallSiteStringAttribute(-1, "llgo.reflect.methodbyname")
	reflectNameParam := -1
	for i := 0; i < fixedCount; i++ {
		params = append(params, call.Operand(i))
		if !call.GetCallSiteStringAttribute(i+1, "llgo.reflect.methodbyname.name").IsNil() {
			reflectNameParam = i + 2
		}
	}
	if oldType.IsFunctionVarArg() {
		tailOperands := 1
		if isInvoke {
			tailOperands = 3
		}
		for i, n := fixedCount, call.OperandsCount()-tailOperands; i < n; i++ {
			params = append(params, call.Operand(i))
		}
	}

	var newCall, value llvm.Value
	if isInvoke {
		normalDest := call.Successor(0)
		unwindDest := call.Successor(1)
		origPred := call.InstructionParent()
		fn := origPred.Parent()
		// Place the post-invoke load on an invoke-dedicated normal edge so
		// it never executes on unwind and dominates its uses even when
		// normalDest has multiple predecessors or PHI nodes.
		splitCont := ctx.AddBasicBlock(fn, "abi.invoke.ok")
		if firstNormal := normalDest.FirstInstruction(); !firstNormal.IsNil() && !firstNormal.IsAPHINode().IsNil() {
			pb := ctx.NewBuilder()
			defer pb.Dispose()
			var oldPhis []llvm.Value
			for cur := firstNormal; !cur.IsNil() && !cur.IsAPHINode().IsNil(); cur = llvm.NextInstruction(cur) {
				oldPhis = append(oldPhis, cur)
			}
			for _, oldPhi := range oldPhis {
				pb.SetInsertPointBefore(oldPhi)
				newPhi := pb.CreatePHI(oldPhi.Type(), oldPhi.Name())
				cnt := oldPhi.IncomingCount()
				vals := make([]llvm.Value, cnt)
				blks := make([]llvm.BasicBlock, cnt)
				for i := 0; i < cnt; i++ {
					vals[i] = oldPhi.IncomingValue(i)
					blk := oldPhi.IncomingBlock(i)
					if blk == origPred {
						blk = splitCont
					}
					blks[i] = blk
				}
				newPhi.AddIncoming(vals, blks)
				oldPhi.ReplaceAllUsesWith(newPhi)
				oldPhi.EraseFromParentAsInstruction()
			}
		}
		newCall = b.CreateInvoke(newType, call.CalledValue(), params, splitCont, unwindDest, "")
		b.SetInsertPointAtEnd(splitCont)
		value = b.CreateLoad(retType, result, "")
		value.InstructionSetDebugLoc(call.InstructionDebugLoc())
		b.CreateBr(normalDest)
	} else {
		newCall = llvm.CreateCall(b, newType, call.CalledValue(), params)
		value = b.CreateLoad(retType, result, "")
		value.InstructionSetDebugLoc(call.InstructionDebugLoc())
	}

	newCall.AddCallSiteAttribute(1, sretAttribute(ctx, retType))
	copyClosureEnvCallAttrs(call, newCall, 1)
	if !reflectMethodByName.IsNil() {
		newCall.AddCallSiteAttribute(-1, reflectMethodByName)
	}
	if reflectNameParam >= 0 {
		newCall.AddCallSiteAttribute(reflectNameParam, ctx.CreateStringAttribute(
			"llgo.reflect.methodbyname.name", "1",
		))
	}
	newCall.SetInstructionCallConv(call.InstructionCallConv())
	newCall.InstructionSetDebugLoc(call.InstructionDebugLoc())

	call.ReplaceAllUsesWith(value)
	call.EraseFromParentAsInstruction()
	l.rewriteStoredResult(ctx, value, result, retType)
}

func funcHasLandingPad(fn llvm.Value) bool {
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		for ins := bb.FirstInstruction(); !ins.IsNil(); ins = llvm.NextInstruction(ins) {
			if ins.InstructionOpcode() == llvm.LandingPad {
				return true
			}
		}
	}
	return false
}

func (l largeAggregateLowerer) transformFunc(m llvm.Module, fn llvm.Value) {
	ctx := m.Context()
	oldType := fn.GlobalValueType()
	retType := oldType.ReturnType()
	newType := l.indirectType(ctx, oldType)
	name := fn.Name()
	fn.SetName("")
	nfn := llvm.AddFunction(m, name, newType)
	nfn.SetLinkage(fn.Linkage())
	nfn.SetComdat(fn.Comdat())
	nfn.SetFunctionCallConv(fn.FunctionCallConv())
	nfn.AddAttributeAtIndex(1, sretAttribute(ctx, retType))
	for _, attr := range fn.GetFunctionAttributes() {
		nfn.AddFunctionAttr(attr)
	}
	for i := 0; i < oldType.ParamTypesCount(); i++ {
		for _, attr := range fn.GetAttributesAtIndex(i + 1) {
			nfn.AddAttributeAtIndex(i+2, attr)
		}
	}
	if sp := fn.Subprogram(); !sp.IsNil() {
		nfn.SetSubprogram(sp)
	}

	if !fn.IsDeclaration() {
		var blocks []llvm.BasicBlock
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			blocks = append(blocks, bb)
		}
		for _, bb := range blocks {
			bb.RemoveFromParent()
			llvm.AppendExistingBasicBlock(nfn, bb)
		}
		for i := 0; i < oldType.ParamTypesCount(); i++ {
			fn.Param(i).ReplaceAllUsesWith(nfn.Param(i + 1))
		}
		l.rewriteReturns(ctx, nfn, retType)
		if pers := m.NamedFunction("__gcc_personality_v0"); !pers.IsNil() && funcHasLandingPad(nfn) {
			nfn.SetPersonality(pers)
		}
	}

	fn.ReplaceAllUsesWith(nfn)
	fn.EraseFromParentAsFunction()
}

func (l largeAggregateLowerer) rewriteReturns(ctx llvm.Context, fn llvm.Value, retType llvm.Type) {
	var returns []llvm.Value
	var selfCopies [][2]llvm.Value
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		for instr := bb.FirstInstruction(); !instr.IsNil(); instr = llvm.NextInstruction(instr) {
			if !instr.IsAReturnInst().IsNil() {
				returns = append(returns, instr)
				continue
			}
			store := instr.IsAStoreInst()
			if store.IsNil() || store.IsVolatile() {
				continue
			}
			load := store.Operand(0).IsALoadInst()
			if !load.IsNil() && !load.IsVolatile() && l.isLargeAggregate(load.Type()) &&
				store.Operand(1) == load.Operand(0) && hasSingleUse(load, store) {
				selfCopies = append(selfCopies, [2]llvm.Value{load, store})
			}
		}
	}
	for _, copy := range selfCopies {
		copy[1].EraseFromParentAsInstruction()
		copy[0].EraseFromParentAsInstruction()
	}

	b := ctx.NewBuilder()
	defer b.Dispose()
	result := fn.Param(0)
	for _, ret := range returns {
		value := ret.Operand(0)
		load := value.IsALoadInst()
		if !load.IsNil() && !load.IsVolatile() && hasSingleUse(load, ret) {
			// Copy at the original load so a later source mutation cannot change
			// the already-evaluated return value (issue #1608).
			b.SetInsertPointBefore(load)
			l.callMemcpy(ctx, b, result, load.Operand(0), retType)
			b.SetInsertPointBefore(ret)
			b.CreateRetVoid()
			ret.EraseFromParentAsInstruction()
			load.EraseFromParentAsInstruction()
			continue
		}
		b.SetInsertPointBefore(ret)
		b.CreateStore(value, result)
		b.CreateRetVoid()
		ret.EraseFromParentAsInstruction()
	}
}

func (l largeAggregateLowerer) rewriteStoredResult(ctx llvm.Context, value, result llvm.Value, typ llvm.Type) {
	var stores []llvm.Value
	for use := value.FirstUse(); !use.IsNil(); use = use.NextUse() {
		store := use.User().IsAStoreInst()
		if store.IsNil() || store.IsVolatile() || store.Operand(0) != value {
			return
		}
		stores = append(stores, store)
	}
	b := ctx.NewBuilder()
	defer b.Dispose()
	for _, store := range stores {
		b.SetInsertPointBefore(store)
		l.callMemcpy(ctx, b, store.Operand(1), result, typ)
		store.EraseFromParentAsInstruction()
	}
	if len(stores) != 0 || value.FirstUse().IsNil() {
		value.EraseFromParentAsInstruction()
	}
}

func (l largeAggregateLowerer) allocResult(m llvm.Module, ctx llvm.Context, b llvm.Builder, typ llvm.Type) llvm.Value {
	intType := ctx.IntType(l.td.PointerSize() * 8)
	ptrType := llvm.PointerType(ctx.Int8Type(), 0)
	fnType := llvm.FunctionType(ptrType, []llvm.Type{intType}, false)
	fn := m.NamedFunction(runtimeAllocU)
	if fn.IsNil() {
		fn = llvm.AddFunction(m, runtimeAllocU, fnType)
	}
	size := llvm.ConstInt(intType, l.td.TypeAllocSize(typ), false)
	return llvm.CreateCall(b, fnType, fn, []llvm.Value{size})
}

func (l largeAggregateLowerer) callMemcpy(ctx llvm.Context, b llvm.Builder, dst, src llvm.Value, typ llvm.Type) llvm.Value {
	return l.callMemoryCopy(ctx, b, "llvm.memcpy", dst, src, typ)
}

func (l largeAggregateLowerer) callMemmove(ctx llvm.Context, b llvm.Builder, dst, src llvm.Value, typ llvm.Type) llvm.Value {
	return l.callMemoryCopy(ctx, b, "llvm.memmove", dst, src, typ)
}

func (l largeAggregateLowerer) callMemoryCopy(ctx llvm.Context, b llvm.Builder, intrinsic string, dst, src llvm.Value, typ llvm.Type) llvm.Value {
	size := llvm.ConstInt(ctx.IntType(l.td.PointerSize()*8), l.td.TypeAllocSize(typ), false)
	return b.CreateIntrinsic(ctx.VoidType(), llvm.LookupIntrinsicID(intrinsic), []llvm.Value{
		dst, src, size, llvm.ConstInt(ctx.Int1Type(), 0, false),
	}, "")
}

func sretAttribute(ctx llvm.Context, typ llvm.Type) llvm.Attribute {
	return ctx.CreateTypeAttribute(llvm.AttributeKindID("sret"), typ)
}

func copyClosureEnvCallAttrs(from, to llvm.Value, paramOffset int) {
	for i := 0; i < from.CalledFunctionType().ParamTypesCount(); i++ {
		for _, name := range []string{"nest", "swiftself"} {
			kind := llvm.AttributeKindID(name)
			if attr := from.GetCallSiteEnumAttribute(i+1, kind); !attr.IsNil() {
				to.AddCallSiteAttribute(i+1+paramOffset, attr)
			}
		}
	}
}

func hasSingleUse(value, user llvm.Value) bool {
	use := value.FirstUse()
	return !use.IsNil() && use.User() == user && use.NextUse().IsNil()
}
