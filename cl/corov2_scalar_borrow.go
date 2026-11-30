package cl

import (
	"go/token"
	"go/types"

	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

// An address that is only borrowed by synchronous call/return edges has
// lifetime within the parent coroutine even if a borrower can suspend. Use
// one frame slot, zeroed at the allocation site each time it executes.
func (p *context) isCoroV2BorrowedScalarAlloc(alloc *ssa.Alloc, elem llssa.Type) bool {
	st := p.coroV2
	if !alloc.Heap || st == nil || st.coro == nil || st.tailOnly || st.fastBlks != nil {
		return false
	}
	basic, ok := elem.RawType().Underlying().(*types.Basic)
	if !ok || basic.Info()&(types.IsBoolean|types.IsNumeric) == 0 || basic.Kind() == types.Uintptr {
		return false
	}
	return p.coroV2ScalarAddressIsBorrowed(alloc)
}

func (p *context) coroV2ScalarAddressIsBorrowed(root ssa.Value) bool {
	const maxUses = 512
	budget := maxUses
	work := []ssa.Value{root}
	seen := map[ssa.Value]bool{root: true}
	for len(work) != 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		refs := cur.Referrers()
		if refs == nil {
			return false
		}
		for _, ref := range *refs {
			budget--
			if budget < 0 {
				return false
			}
			switch use := ref.(type) {
			case *ssa.DebugRef:
			case *ssa.UnOp:
				if use.Op != token.MUL || use.X != cur {
					return false
				}
			case *ssa.Store:
				if use.Addr != cur || use.Val == cur {
					return false
				}
			case *ssa.Call:
				if use.Call.IsInvoke() || use.Call.Value == cur {
					return false
				}
				callee := p.resolveNonRedirectedGoCallee(use.Call.StaticCallee())
				if callee == nil {
					return false
				}
				for i, arg := range use.Call.Args {
					if arg != cur {
						continue
					}
					if i >= len(callee.Params) || !types.Identical(cur.Type(), callee.Params[i].Type()) {
						return false
					}
					param := callee.Params[i]
					// Check every reachable parameter once, including in
					// recursive call chains. Success requires closing the
					// entire set of uses before accepting the root.
					if !seen[param] {
						seen[param] = true
						work = append(work, param)
					}
				}
			default:
				// Reject identity comparisons, loop-carried aliases,
				// unsafe conversions, returns, and asynchronous publication.
				return false
			}
		}
	}
	return true
}
