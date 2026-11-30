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

// LowerLargeAggregateCopies converts remaining oversized (>64 KiB) copies,
// medium/large byte/scalar array aggregate copies (which SelectionDAG would
// otherwise expand into hundreds of scalar loads/stores), and marked
// deferred-argument copies materialized by C ABI lowering into memory
// intrinsics before LLVM optimization passes run.
func LowerLargeAggregateCopies(td llvm.TargetData, m llvm.Module) {
	l := largeAggregateLowerer{td: td}
	l.transformStructArrayCopies(m)
	l.transformStoredLoads(m, true)
}

const minMemCopyArraySize uint64 = 64

func (l largeAggregateLowerer) isLargeScalarArray(typ llvm.Type) bool {
	if typ.TypeKind() != llvm.ArrayTypeKind {
		return false
	}
	if typ.ArrayLength() < 16 {
		return false
	}
	elem := typ.ElementType()
	switch elem.TypeKind() {
	case llvm.IntegerTypeKind, llvm.FloatTypeKind, llvm.DoubleTypeKind, llvm.PointerTypeKind:
	default:
		return false
	}
	return l.td.TypeAllocSize(typ) >= minMemCopyArraySize
}

func (l largeAggregateLowerer) hasLargeScalarArrayField(typ llvm.Type) bool {
	if typ.TypeKind() != llvm.StructTypeKind {
		return false
	}
	n := typ.StructElementTypesCount()
	if n == 0 || n > 8 {
		return false
	}
	for _, et := range typ.StructElementTypes() {
		if l.isLargeScalarArray(et) {
			return true
		}
	}
	return false
}

// transformStructArrayCopies decomposes struct sret stores (insertvalue chains)
// and struct sret loads (extractvalue fans) containing large scalar arrays
// (e.g. Go 1.27 bytes.asciiSet = [256]bool returned as { [256 x i8], i1 }) into
// per-field operations + llvm.memmove so LLVM optimizes and inlines them instead
// of expanding 256 byte-by-byte scalar loads/stores.
func (l largeAggregateLowerer) transformStructArrayCopies(m llvm.Module) {
	// Eliminate trivial adjacent self-copies (`%v = load T, ptr %p; store T %v, ptr %p`)
	// emitted for Go named-return statements like `return as, true`. Leaving a
	// `[256 x i1]` self-store right before `llvm.memmove` lets MemCpyOpt forward
	// the scalarized aggregate load back into the sret destination!
	var deadSelfLoads []llvm.Value
	var deadSelfStores []llvm.Value
	var phiStores []llvm.Value
	var insertStores []llvm.Value
	var extractLoads []llvm.Value
	for fn := m.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			for instr := bb.FirstInstruction(); !instr.IsNil(); instr = llvm.NextInstruction(instr) {
				if st := instr.IsAStoreInst(); !st.IsNil() && !st.IsVolatile() {
					if ld := st.Operand(0).IsALoadInst(); !ld.IsNil() && !ld.IsVolatile() &&
						ld.Operand(0) == st.Operand(1) && ld.InstructionParent() == bb &&
						hasSingleUse(ld, st) && l.isLargeScalarArray(ld.Type()) {
						safe := true
						for mid := llvm.NextInstruction(ld); !mid.IsNil() && mid != st; mid = llvm.NextInstruction(mid) {
							if !isReadOnlyCopyBarrier(mid) {
								safe = false
								break
							}
						}
						if safe {
							deadSelfStores = append(deadSelfStores, st)
							deadSelfLoads = append(deadSelfLoads, ld)
							continue
						}
					}
					if l.hasLargeScalarArrayField(st.Operand(0).Type()) {
						if !st.Operand(0).IsAInsertValueInst().IsNil() {
							insertStores = append(insertStores, st)
						} else if !st.Operand(0).IsAPHINode().IsNil() {
							phiStores = append(phiStores, st)
						}
					}
				} else if ld := instr.IsALoadInst(); !ld.IsNil() && !ld.IsVolatile() {
					if l.hasLargeScalarArrayField(ld.Type()) {
						extractLoads = append(extractLoads, ld)
					}
				}
			}
		}
	}
	for _, st := range deadSelfStores {
		st.EraseFromParentAsInstruction()
	}
	for _, ld := range deadSelfLoads {
		ld.EraseFromParentAsInstruction()
	}
	for _, st := range phiStores {
		sunk := l.trySinkPhiStructStore(m, st)
		insertStores = append(insertStores, sunk...)
	}
	for _, st := range insertStores {
		l.tryDecomposeInsertValueStore(m, st)
	}
	for _, ld := range extractLoads {
		l.tryDecomposeExtractValueLoad(m, ld)
	}
}

// trySinkPhiStructStore sinks `store S %phi, ptr %dst` (produced when
// SimplifyCFG merges multiple `ret S` sites into `common.ret` before C-ABI
// lowers `ret S` to `sret` stores) back into each incoming predecessor block
// that branches unconditionally to the PHI's block, exposing the `insertvalue`
// chains to tryDecomposeInsertValueStore.
func (l largeAggregateLowerer) trySinkPhiStructStore(m llvm.Module, store llvm.Value) []llvm.Value {
	phi := store.Operand(0).IsAPHINode()
	dst := store.Operand(1)
	if phi.IsNil() || !hasSingleUse(phi, store) {
		return nil
	}
	parentBB := store.InstructionParent()
	if phi.InstructionParent() != parentBB {
		return nil
	}
	// dst must dominate every predecessor (argument or entry-block alloca).
	entryBB := parentBB.Parent().EntryBasicBlock()
	dstOK := !dst.IsAArgument().IsNil()
	if !dstOK {
		if a := dst.IsAAllocaInst(); !a.IsNil() && a.InstructionParent() == entryBB {
			dstOK = true
		}
	}
	if !dstOK {
		return nil
	}
	for mid := llvm.NextInstruction(phi); !mid.IsNil() && mid != store; mid = llvm.NextInstruction(mid) {
		if !isReadOnlyCopyBarrier(mid) {
			return nil
		}
	}
	n := phi.IncomingCount()
	if n == 0 {
		return nil
	}
	inVals := make([]llvm.Value, n)
	inBBs := make([]llvm.BasicBlock, n)
	seenBB := make(map[llvm.BasicBlock]bool, n)
	for i := 0; i < n; i++ {
		iv := phi.IncomingValue(i)
		bb := phi.IncomingBlock(i)
		if iv.IsAInsertValueInst().IsNil() || seenBB[bb] {
			return nil
		}
		term := bb.LastInstruction()
		if term.IsNil() || term.IsABranchInst().IsNil() || term.OperandsCount() != 1 {
			return nil
		}
		seenBB[bb] = true
		inVals[i] = iv
		inBBs[i] = bb
	}
	ctx := m.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	dbg := store.InstructionDebugLoc()
	sunk := make([]llvm.Value, 0, n)
	for i := 0; i < n; i++ {
		b.SetInsertPointBefore(inBBs[i].LastInstruction())
		ns := b.CreateStore(inVals[i], dst)
		ns.InstructionSetDebugLoc(dbg)
		sunk = append(sunk, ns)
	}
	store.EraseFromParentAsInstruction()
	phi.EraseFromParentAsInstruction()
	return sunk
}

func (l largeAggregateLowerer) tryDecomposeInsertValueStore(m llvm.Module, store llvm.Value) {
	agg := store.Operand(0)
	dst := store.Operand(1)
	structTy := agg.Type()
	nFields := structTy.StructElementTypesCount()
	fieldVals := make([]llvm.Value, nFields)
	var chain []llvm.Value
	cur := agg
	parentBB := store.InstructionParent()
	for {
		iv := cur.IsAInsertValueInst()
		if iv.IsNil() {
			break
		}
		if iv.InstructionParent() != parentBB {
			return
		}
		if len(chain) == 0 {
			if !hasSingleUse(iv, store) {
				return
			}
		} else if !hasSingleUse(iv, chain[len(chain)-1]) {
			return
		}
		indices := iv.Indices()
		if len(indices) != 1 || int(indices[0]) >= nFields {
			return
		}
		chain = append(chain, iv)
		idx := int(indices[0])
		if fieldVals[idx].IsNil() {
			fieldVals[idx] = iv.Operand(1)
		}
		cur = iv.Operand(0)
	}
	if len(chain) == 0 {
		return
	}
	baseIsUndef := cur.IsUndef()
	baseIsNull := cur.IsNull()
	if !baseIsUndef && !baseIsNull {
		return
	}
	// Check if any field comes from a single-use load of a large scalar array
	// separated from the store only by insertvalue instructions in the chain.
	inChain := make(map[llvm.Value]bool, len(chain))
	for _, iv := range chain {
		inChain[iv] = true
	}
	directLoads := make([]llvm.Value, nFields)
	for i, fv := range fieldVals {
		if fv.IsNil() {
			continue
		}
		ld := fv.IsALoadInst()
		if ld.IsNil() || ld.IsVolatile() || !l.isLargeScalarArray(ld.Type()) || ld.InstructionParent() != parentBB {
			continue
		}
		if ld.FirstUse().IsNil() || !ld.FirstUse().NextUse().IsNil() {
			continue
		}
		// Verify no instruction between ld and store can clobber ld's source.
		safe := true
		for ins := llvm.NextInstruction(ld); !ins.IsNil() && ins != store; ins = llvm.NextInstruction(ins) {
			if inChain[ins] || isReadOnlyCopyBarrier(ins) {
				continue
			}
			safe = false
			break
		}
		if safe {
			directLoads[i] = ld
		}
	}

	ctx := m.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	b.SetInsertPointBefore(store)
	dbg := store.InstructionDebugLoc()
	elemTypes := structTy.StructElementTypes()
	for i := 0; i < nFields; i++ {
		fv := fieldVals[i]
		if fv.IsNil() {
			if baseIsUndef {
				continue
			}
			fv = llvm.ConstNull(elemTypes[i])
		}
		fieldPtr := llvm.CreateStructGEP(b, structTy, dst, i)
		if !directLoads[i].IsNil() {
			cp := l.callMemmove(ctx, b, fieldPtr, directLoads[i].Operand(0), elemTypes[i])
			cp.InstructionSetDebugLoc(dbg)
		} else if baseIsNull && fieldVals[i].IsNil() && l.isLargeScalarArray(elemTypes[i]) {
			size := llvm.ConstInt(ctx.IntType(l.td.PointerSize()*8), l.td.TypeAllocSize(elemTypes[i]), false)
			ms := b.CreateIntrinsic(ctx.VoidType(), llvm.LookupIntrinsicID("llvm.memset"), []llvm.Value{
				fieldPtr, llvm.ConstInt(ctx.Int8Type(), 0, false), size, llvm.ConstInt(ctx.Int1Type(), 0, false),
			}, "")
			ms.InstructionSetDebugLoc(dbg)
		} else {
			st := b.CreateStore(fv, fieldPtr)
			st.InstructionSetDebugLoc(dbg)
		}
	}
	store.EraseFromParentAsInstruction()
	for _, iv := range chain {
		iv.EraseFromParentAsInstruction()
	}
	for _, ld := range directLoads {
		if !ld.IsNil() {
			ld.EraseFromParentAsInstruction()
		}
	}
}

func (l largeAggregateLowerer) tryDecomposeExtractValueLoad(m llvm.Module, load llvm.Value) {
	structTy := load.Type()
	src := load.Operand(0)
	parentBB := load.InstructionParent()
	var extracts []llvm.Value
	for use := load.FirstUse(); !use.IsNil(); use = use.NextUse() {
		ev := use.User().IsAExtractValueInst()
		if ev.IsNil() || ev.InstructionParent() != parentBB || len(ev.Indices()) != 1 {
			return
		}
		extracts = append(extracts, ev)
	}
	if len(extracts) == 0 {
		return
	}
	// Check whether every large-scalar-array extract is immediately stored with
	// no intervening memory-modifying instructions between load and store.
	type evStore struct {
		ev    llvm.Value
		idx   int
		store llvm.Value
	}
	var arrayStores []evStore
	var scalarExtracts []evStore
	isExtract := make(map[llvm.Value]bool, len(extracts))
	for _, ev := range extracts {
		isExtract[ev] = true
	}
	for _, ev := range extracts {
		idx := int(ev.Indices()[0])
		if l.isLargeScalarArray(ev.Type()) {
			u := ev.FirstUse()
			if u.IsNil() || !u.NextUse().IsNil() {
				return
			}
			st := u.User().IsAStoreInst()
			if st.IsNil() || st.IsVolatile() || st.Operand(0) != ev || st.InstructionParent() != parentBB {
				return
			}
			// Only allow pure/read-only instructions between load and st.
			for ins := llvm.NextInstruction(load); !ins.IsNil() && ins != st; ins = llvm.NextInstruction(ins) {
				if !isExtract[ins] && !isReadOnlyCopyBarrier(ins) {
					return
				}
			}
			arrayStores = append(arrayStores, evStore{ev: ev, idx: idx, store: st})
		} else {
			scalarExtracts = append(scalarExtracts, evStore{ev: ev, idx: idx})
		}
	}
	if len(arrayStores) == 0 {
		return
	}

	ctx := m.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	b.SetInsertPointBefore(load)
	dbg := load.InstructionDebugLoc()
	elemTypes := structTy.StructElementTypes()
	for _, se := range scalarExtracts {
		fp := llvm.CreateStructGEP(b, structTy, src, se.idx)
		fl := b.CreateLoad(elemTypes[se.idx], fp, "")
		fl.InstructionSetDebugLoc(dbg)
		se.ev.ReplaceAllUsesWith(fl)
	}
	for _, as := range arrayStores {
		b.SetInsertPointBefore(as.store)
		fp := llvm.CreateStructGEP(b, structTy, src, as.idx)
		cp := l.callMemmove(ctx, b, as.store.Operand(1), fp, elemTypes[as.idx])
		cp.InstructionSetDebugLoc(as.store.InstructionDebugLoc())
		as.store.EraseFromParentAsInstruction()
	}
	for _, ev := range extracts {
		ev.EraseFromParentAsInstruction()
	}
	load.EraseFromParentAsInstruction()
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
	var snapshot llvm.Value
	if l.isLargeAggregate(typ) {
		snapshot = l.allocResult(m, ctx, b, typ)
	} else {
		entry := load.InstructionParent().Parent().EntryBasicBlock()
		first := entry.FirstInstruction()
		if !first.IsNil() {
			b.SetInsertPointBefore(first)
		} else {
			b.SetInsertPointAtEnd(entry)
		}
		snapshot = b.CreateAlloca(typ, "llgo.copy.snap")
		b.SetInsertPointBefore(load)
	}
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

func isReadOnlyCopyBarrier(ins llvm.Value) bool {
	if ld := ins.IsALoadInst(); !ld.IsNil() {
		return !ld.IsVolatile()
	}
	if call := ins.IsACallInst(); !call.IsNil() {
		if !call.CalledValue().IsAInlineAsm().IsNil() {
			return true
		}
		if fn := call.CalledValue(); fn.IntrinsicID() != 0 {
			name := fn.Name()
			if len(name) >= 9 && name[:9] == "llvm.dbg." {
				return true
			}
		}
	}
	switch ins.InstructionOpcode() {
	case llvm.InsertValue, llvm.ExtractValue, llvm.GetElementPtr, llvm.BitCast,
		llvm.ZExt, llvm.SExt, llvm.Trunc, llvm.ICmp, llvm.FCmp, llvm.Select,
		llvm.Add, llvm.Sub, llvm.And, llvm.Or, llvm.Xor, llvm.Shl, llvm.LShr, llvm.AShr, llvm.PHI:
		return true
	}
	return false
}
