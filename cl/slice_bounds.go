package cl

import (
	"go/constant"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

func sliceIndexInRange(index *ssa.IndexAddr) bool {
	if _, ok := index.X.Type().Underlying().(*types.Slice); !ok ||
		!types.Identical(index.Index.Type(), types.Typ[types.Int]) ||
		!dominatingSliceBound(index.Block(), index.X, index.Index) {
		return false
	}
	if c, ok := index.Index.(*ssa.Const); ok {
		return constant.Sign(c.Value) >= 0
	}
	phi, ok := index.Index.(*ssa.Phi)
	if !ok {
		return false
	}
	// Induct on the phi's incoming edges. A guarded step by one is at most
	// len(slice), so the increment cannot overflow even at MaxInt.
	for i, edge := range phi.Edges {
		if c, ok := edge.(*ssa.Const); ok && constant.Sign(c.Value) >= 0 {
			continue
		}
		step, ok := edge.(*ssa.BinOp)
		if !ok || step.Op != token.ADD || step.X != phi {
			return false
		}
		one, ok := step.Y.(*ssa.Const)
		if !ok || !constant.Compare(one.Value, token.EQL, constant.MakeInt64(1)) ||
			!dominatingSliceBound(phi.Block().Preds[i], index.X, phi) {
			return false
		}
	}
	return true
}

// The selected branch must dominate the use and have a single predecessor.
// Merely dominating the use with the comparison block does not establish
// which branch was taken.
func dominatingSliceBound(block *ssa.BasicBlock, slice, index ssa.Value) bool {
	for child, parent := block, block.Idom(); parent != nil; child, parent = parent, parent.Idom() {
		if len(child.Preds) != 1 || len(parent.Succs) != 2 {
			continue
		}
		branch, ok := parent.Instrs[len(parent.Instrs)-1].(*ssa.If)
		if !ok {
			continue
		}
		cmp, ok := branch.Cond.(*ssa.BinOp)
		if !ok {
			continue
		}
		var limit ssa.Value
		switch {
		case cmp.Op == token.LSS && cmp.X == index && child == parent.Succs[0],
			cmp.Op == token.GEQ && cmp.X == index && child == parent.Succs[1]:
			limit = cmp.Y
		case cmp.Op == token.GTR && cmp.Y == index && child == parent.Succs[0],
			cmp.Op == token.LEQ && cmp.Y == index && child == parent.Succs[1]:
			limit = cmp.X
		}
		call, ok := limit.(*ssa.Call)
		if ok && len(call.Call.Args) == 1 && call.Call.Args[0] == slice {
			if builtin, ok := call.Call.Value.(*ssa.Builtin); ok && builtin.Name() == "len" {
				return true
			}
		}
	}
	return false
}
