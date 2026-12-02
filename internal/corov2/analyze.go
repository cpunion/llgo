package corov2

import (
	"go/ast"
	"go/constant"
	"go/token"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/internal/directive"
	"golang.org/x/tools/go/ssa"
)

// Analyzer computes the single per-function MaySuspend bit bottom-up over
// Go SSA. The result for any function depends only on that function and its
// transitive imports, never on whole-program callers, so it is 100% invariant
// across per-package build caching.
type Analyzer struct {
	mu      sync.RWMutex
	cache   map[*ssa.Function]bool
	resolve func(*ssa.Function) *ssa.Function
}

// NewAnalyzer constructs an empty bottom-up suspension analyzer.
func NewAnalyzer() *Analyzer {
	return &Analyzer{
		cache: make(map[*ssa.Function]bool),
	}
}

// NewAnalyzerWithResolver constructs a suspension analyzer that resolves
// patched stdlib packages and cross-package //go:linkname declarations via
// resolve before inspecting function bodies.
func NewAnalyzerWithResolver(resolve func(*ssa.Function) *ssa.Function) *Analyzer {
	return &Analyzer{
		cache:   make(map[*ssa.Function]bool),
		resolve: resolve,
	}
}

func (a *Analyzer) resolveFn(fn *ssa.Function) *ssa.Function {
	if fn == nil || a.resolve == nil {
		return fn
	}
	if r := a.resolve(fn); r != nil {
		return r
	}
	return fn
}

// MaySuspend reports whether fn must be compiled with the Async coroutine ABI.
//
// Invariant: any function returning false ("Plain") NEVER suspends, NEVER
// invokes an Async callee (directly or indirectly), and NEVER executes defer
// or recover. Consequently the call stack is strictly two-layered:
//
//	Scheduler -> Async* -> Plain*
func (a *Analyzer) MaySuspend(fn *ssa.Function) bool {
	if fn == nil {
		return false
	}
	fn = a.resolveFn(fn)
	a.mu.RLock()
	if res, ok := a.cache[fn]; ok {
		a.mu.RUnlock()
		return res
	}
	a.mu.RUnlock()

	a.mu.Lock()
	defer a.mu.Unlock()
	if res, ok := a.cache[fn]; ok {
		return res
	}
	return a.analyzeLocked(fn)
}

// MaySuspendWithStaticParams reports whether fn may suspend when the specified
// function-typed parameters are bound to concrete static Plain functions.
//
// Soundness requirements:
//   - fn has a body, no FreeVars, and is not an AlwaysSuspend function.
//   - bound is non-empty; every bound parameter belongs to fn.Params and is
//     used exclusively as the direct call target of non-invoke *ssa.Call
//     instructions (never passed as an argument, stored, compared, or escaped).
//   - Every bound target is a non-nil, non-closure *ssa.Function distinct from
//     fn whose MaySuspend is false.
//   - Walking LiveBlocks(fn) finds no Send/Select/Defer/Recv, no other
//     suspending/dynamic/invoke calls, no direct or mutual recursion, and if fn
//     has a reachable CFG back-edge, funcPkgPath(fn) must satisfy
//     isLeafLoopPlainPkg.
func (a *Analyzer) MaySuspendWithStaticParams(fn *ssa.Function, bound map[*ssa.Parameter]*ssa.Function) bool {
	if fn == nil || len(bound) == 0 {
		return true
	}
	fn = a.resolveFn(fn)
	if fn == nil || len(fn.Blocks) == 0 || len(fn.FreeVars) > 0 || isAlwaysSuspendFunc(fn) {
		return true
	}
	paramSet := make(map[*ssa.Parameter]bool, len(fn.Params))
	for _, p := range fn.Params {
		paramSet[p] = true
	}
	for param, target := range bound {
		if !paramSet[param] || target == nil || len(target.FreeVars) > 0 {
			return true
		}
		resolved := a.resolveFn(target)
		if resolved == nil || resolved == fn || a.MaySuspend(resolved) {
			return true
		}
		refs := param.Referrers()
		if refs == nil {
			return true
		}
		for _, r := range *refs {
			if _, isDbg := r.(*ssa.DebugRef); isDbg {
				continue
			}
			call, ok := r.(*ssa.Call)
			if !ok || call.Call.IsInvoke() || call.Call.Value != param {
				return true
			}
			for _, arg := range call.Call.Args {
				if arg == param {
					return true
				}
			}
		}
	}

	reachable := LiveBlocks(fn)
	for _, blk := range fn.Blocks {
		if !reachable[blk.Index] {
			continue
		}
		for _, instr := range blk.Instrs {
			switch ins := instr.(type) {
			case *ssa.Send, *ssa.Select, *ssa.Defer:
				return true
			case *ssa.UnOp:
				if ins.Op == token.ARROW {
					return true
				}
			case *ssa.Call:
				if !ins.Call.IsInvoke() {
					if param, ok := ins.Call.Value.(*ssa.Parameter); ok {
						if _, isBound := bound[param]; isBound {
							continue
						}
					}
				}
				susp, callee := inspectCall(&ins.Call)
				if susp {
					return true
				}
				if callee != nil {
					callee = a.resolveFn(callee)
					if callee == fn || a.MaySuspend(callee) {
						return true
					}
				}
			}
		}
	}

	if hasReachableCFGBackEdge(fn, reachable) && !IsLeafLoopPlainPkg(funcPkgPath(fn)) {
		return true
	}
	return false
}

// IsProvenAcyclicCall reports whether calling static callee from Async caller
// is provably free of self-recursion, mutual recursion, static call cycles, and
// dynamic/interface/external callbacks that could re-enter caller on the native
// stack. Used to guard frameless synchronous fast-path wrappers so recursive
// or unprovably non-cyclic functions stay on the bounded-stack coroutine path.
func (a *Analyzer) IsProvenAcyclicCall(caller, callee *ssa.Function) bool {
	if caller == nil || callee == nil {
		return false
	}
	caller = a.resolveFn(caller)
	callee = a.resolveFn(callee)
	if caller == nil || callee == nil || callee == caller {
		return false
	}

	const maxVisited = 512
	visited := make(map[*ssa.Function]bool, 16)
	onStack := make(map[*ssa.Function]bool, 16)

	var dfs func(cur *ssa.Function) bool
	dfs = func(cur *ssa.Function) bool {
		if cur == nil {
			return false
		}
		cur = a.resolveFn(cur)
		if cur == nil || cur == caller || onStack[cur] {
			return false
		}
		if visited[cur] {
			return true
		}
		if len(visited) >= maxVisited {
			return false
		}
		// Plain functions can never call any Async function (including caller).
		if !a.MaySuspend(cur) {
			visited[cur] = true
			return true
		}
		// Leaf runtime suspend/park primitives never invoke user Go callbacks.
		if isLeafRuntimeSuspendFunc(cur) {
			visited[cur] = true
			return true
		}
		// Bodyless/external Async declarations outside the known leaf runtime
		// set cannot be proven non-cyclic.
		if len(cur.Blocks) == 0 {
			return false
		}

		onStack[cur] = true
		defer delete(onStack, cur)

		reachable := LiveBlocks(cur)
		for _, blk := range cur.Blocks {
			if !reachable[blk.Index] {
				continue
			}
			for _, instr := range blk.Instrs {
				var call *ssa.CallCommon
				switch ins := instr.(type) {
				case *ssa.Call:
					call = &ins.Call
				case *ssa.Defer:
					call = &ins.Call
				default:
					continue
				}
				if call.IsInvoke() {
					return false
				}
				if _, isBuiltin := call.Value.(*ssa.Builtin); isBuiltin {
					continue
				}
				sub, ok := call.Value.(*ssa.Function)
				if !ok || sub == nil {
					return false
				}
				sub = a.resolveFn(sub)
				if a.callSpecializedPlain(sub, call) {
					continue
				}
				if !dfs(sub) {
					return false
				}
			}
		}
		visited[cur] = true
		return true
	}

	return dfs(callee)
}

// IsProvenStaticAcyclicCall reports whether callee cannot reach caller or form
// a static recursion cycle along direct calls, treating interface invokes and
// indirect closure calls as external boundaries. Used for bounded stdlib I/O
// wrappers (e.g. bufio, io, net/textproto, net/http) where user callbacks still
// retain coroutine-frame trampoline protection.
func (a *Analyzer) IsProvenStaticAcyclicCall(caller, callee *ssa.Function) bool {
	if caller == nil || callee == nil {
		return false
	}
	caller = a.resolveFn(caller)
	callee = a.resolveFn(callee)
	if caller == nil || callee == nil || callee == caller {
		return false
	}

	const maxVisited = 512
	visited := make(map[*ssa.Function]bool, 16)
	onStack := make(map[*ssa.Function]bool, 16)

	var dfs func(cur *ssa.Function) bool
	dfs = func(cur *ssa.Function) bool {
		if cur == nil {
			return false
		}
		cur = a.resolveFn(cur)
		if cur == nil || cur == caller {
			return false
		}
		// Internal cycles strictly inside callee that do not pass through
		// caller already execute inside coroutine frames with trampoline
		// overflow protection and cannot re-enter caller.
		if visited[cur] || onStack[cur] {
			return true
		}
		if len(visited) >= maxVisited {
			return false
		}
		if !a.MaySuspend(cur) || isLeafRuntimeSuspendFunc(cur) {
			visited[cur] = true
			return true
		}
		if len(cur.Blocks) == 0 {
			visited[cur] = true
			return true
		}

		onStack[cur] = true
		defer delete(onStack, cur)

		reachable := LiveBlocks(cur)
		for _, blk := range cur.Blocks {
			if !reachable[blk.Index] {
				continue
			}
			for _, instr := range blk.Instrs {
				var call *ssa.CallCommon
				switch ins := instr.(type) {
				case *ssa.Call:
					call = &ins.Call
				case *ssa.Defer:
					call = &ins.Call
				default:
					continue
				}
				if call.IsInvoke() {
					continue
				}
				if _, isBuiltin := call.Value.(*ssa.Builtin); isBuiltin {
					continue
				}
				sub, ok := call.Value.(*ssa.Function)
				if !ok || sub == nil {
					continue
				}
				sub = a.resolveFn(sub)
				if a.callSpecializedPlain(sub, call) {
					continue
				}
				if !dfs(sub) {
					return false
				}
			}
		}
		visited[cur] = true
		return true
	}

	return dfs(callee)
}

func (a *Analyzer) callSpecializedPlain(sub *ssa.Function, call *ssa.CallCommon) bool {
	if sub == nil || len(sub.Params) == 0 || len(call.Args) != len(sub.Params) {
		return false
	}
	var bound map[*ssa.Parameter]*ssa.Function
	for i, arg := range call.Args {
		fnArg, ok := arg.(*ssa.Function)
		if !ok || fnArg == nil || len(fnArg.FreeVars) > 0 {
			continue
		}
		resolved := a.resolveFn(fnArg)
		if resolved == nil || a.MaySuspend(resolved) {
			continue
		}
		if bound == nil {
			bound = make(map[*ssa.Parameter]*ssa.Function, 2)
		}
		bound[sub.Params[i]] = resolved
	}
	if len(bound) == 0 {
		return false
	}
	return !a.MaySuspendWithStaticParams(sub, bound)
}

// isLeafRuntimeSuspendFunc reports whether fn is a low-level runtime/sync/poll
// suspend primitive that only parks or yields in the scheduler and never
// invokes arbitrary user Go callbacks.
func isLeafRuntimeSuspendFunc(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return false
	}
	pkgPath := fn.Pkg.Pkg.Path()
	name := fn.Name()
	switch pkgPath + "." + name {
	case "runtime.Gosched", "runtime.Goexit",
		"time.Sleep",
		"sync.runtime_Semacquire",
		"sync.runtime_SemacquireMutex",
		"sync.runtime_SemacquireRWMutexR",
		"sync.runtime_SemacquireRWMutex",
		"sync.runtime_SemacquireWaitGroup",
		"sync.runtime_notifyListWait",
		"internal/sync.runtime_SemacquireMutex",
		"internal/poll.runtime_Semacquire",
		"internal/poll.runtime_pollWait",
		"internal/poll.runtime_pollWaitCanceled",
		"internal/poll.runtime_corov2_pollSuspend",
		"os/signal.signal_recv",
		"os/signal.signalWaitUntilIdle",
		"runtime.signal_recv",
		"runtime.signalWaitUntilIdle":
		return true
	}
	switch pkgPath {
	case "github.com/xgo-dev/llgo/runtime/internal/lib/runtime":
		switch name {
		case "Gosched", "Goexit", "coroV2Suspend",
			"sync_runtime_Semacquire", "poll_runtime_Semacquire",
			"sync_runtime_SemacquireRWMutexR", "sync_runtime_SemacquireRWMutex",
			"sync_runtime_SemacquireWaitGroup", "runtime_SemacquireMutex",
			"sync_runtime_SemacquireMutex", "internal_sync_runtime_SemacquireMutex",
			"sync_runtime_notifyListWait",
			"poll_runtime_pollWait", "poll_runtime_pollWaitCanceled",
			"timeSleep":
			return true
		}
	case "github.com/xgo-dev/llgo/runtime/internal/lib/time":
		return name == "Sleep"
	}
	return false
}

func (a *Analyzer) analyzeLocked(root *ssa.Function) bool {
	// Tarjan SCC on the static call subgraph reachable from root.
	var (
		index   = 0
		indices = make(map[*ssa.Function]int)
		lowlink = make(map[*ssa.Function]int)
		onStack = make(map[*ssa.Function]bool)
		stack   []*ssa.Function
	)

	var strongConnect func(fn *ssa.Function) bool
	strongConnect = func(fn *ssa.Function) bool {
		if res, ok := a.cache[fn]; ok {
			return res
		}
		indices[fn] = index
		lowlink[fn] = index
		index++
		stack = append(stack, fn)
		onStack[fn] = true

		// Intrinsic / local reasons fn itself must be Async.
		localSuspend, callees := inspectLocal(fn)
		calleeSuspend := false

		for _, callee := range callees {
			callee = a.resolveFn(callee)
			if callee == nil {
				continue
			}
			if res, ok := a.cache[callee]; ok {
				if res {
					calleeSuspend = true
				}
				continue
			}
			if _, visited := indices[callee]; !visited {
				if strongConnect(callee) {
					calleeSuspend = true
				}
				if lowlink[callee] < lowlink[fn] {
					lowlink[fn] = lowlink[callee]
				}
			} else if onStack[callee] {
				if indices[callee] < lowlink[fn] {
					lowlink[fn] = indices[callee]
				}
			}
		}

		// If fn is the root of an SCC, finalize all members of this SCC.
		if lowlink[fn] == indices[fn] {
			var comp []*ssa.Function
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == fn {
					break
				}
			}
			// Determine SCC suspension status:
			// - any member locally suspending or calling a suspending callee
			// - or a recursive cycle (len(comp) > 1 or self-edge), unless
			//   explicitly excluded as runtime-internal/nosuspend, so unbounded
			//   Go recursion allocates frames in g.Arena and participates in
			//   cooperative preemption rather than overflowing the OS stack.
			sccSuspend := localSuspend || calleeSuspend
			if !sccSuspend {
				for _, m := range comp {
					mLocal, mCallees := inspectLocal(m)
					if mLocal {
						sccSuspend = true
						break
					}
					for _, c := range mCallees {
						c = a.resolveFn(c)
						if c == nil {
							continue
						}
						if res, ok := a.cache[c]; ok && res {
							sccSuspend = true
							break
						}
						if c == m && !isNeverSuspendFunc(m) {
							sccSuspend = true
							break
						}
					}
					if sccSuspend {
						break
					}
				}
			}
			if !sccSuspend && len(comp) > 1 {
				allNever := true
				for _, m := range comp {
					if !isNeverSuspendFunc(m) {
						allNever = false
						break
					}
				}
				if !allNever {
					sccSuspend = true
				}
			}
			for _, m := range comp {
				if isNeverSuspendFunc(m) {
					a.cache[m] = false
				} else {
					a.cache[m] = sccSuspend
				}
			}
			return a.cache[fn]
		}
		return localSuspend || calleeSuspend
	}

	return strongConnect(root)
}

// LiveIfTarget reports whether cond is a constant boolean and returns the
// single live successor index (0 for true, 1 for false).
func LiveIfTarget(cond ssa.Value) (int, bool) {
	c, ok := cond.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.Bool {
		return 0, false
	}
	if constant.BoolVal(c.Value) {
		return 0, true
	}
	return 1, true
}

func liveSuccs(blk *ssa.BasicBlock) []*ssa.BasicBlock {
	if n := len(blk.Instrs); n > 0 && len(blk.Succs) == 2 {
		if ifIns, ok := blk.Instrs[n-1].(*ssa.If); ok {
			if idx, ok := LiveIfTarget(ifIns.Cond); ok {
				return blk.Succs[idx : idx+1]
			}
		}
	}
	return blk.Succs
}

// LiveEdge reports whether pred has a live control-flow edge to succ after
// pruning constant-boolean *ssa.If branches.
func LiveEdge(pred, succ *ssa.BasicBlock) bool {
	for _, s := range liveSuccs(pred) {
		if s == succ {
			return true
		}
	}
	return false
}

// LiveBlocks returns a bitset of basic blocks reachable from fn.Blocks[0]
// after pruning constant-boolean *ssa.If branches (e.g. `if race.Enabled`).
func LiveBlocks(fn *ssa.Function) []bool {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}
	reachable := make([]bool, len(fn.Blocks))
	work := []*ssa.BasicBlock{fn.Blocks[0]}
	reachable[fn.Blocks[0].Index] = true
	for len(work) > 0 {
		blk := work[len(work)-1]
		work = work[:len(work)-1]
		for _, succ := range liveSuccs(blk) {
			if !reachable[succ.Index] {
				reachable[succ.Index] = true
				work = append(work, succ)
			}
		}
	}
	return reachable
}

func inspectLocal(fn *ssa.Function) (maySuspend bool, callees []*ssa.Function) {
	if fn == nil {
		return false, nil
	}
	if isAlwaysSuspendFunc(fn) {
		return true, nil
	}
	if isNeverSuspendFunc(fn) {
		return false, nil
	}
	if len(fn.Blocks) == 0 {
		// External declaration (C, assembly, intrinsic) not in alwaysSuspend list.
		return false, nil
	}

	// Walk only live blocks reachable from entry (pruning constant-false
	// branches such as `if race.Enabled { defer race.Enable() }` in stdlib
	// sync primitives so dead branches never poison leaf functions as Async).
	reachable := LiveBlocks(fn)
	inlineDefer := InlinePlainDefer(fn)
	for _, blk := range fn.Blocks {
		if !reachable[blk.Index] {
			continue
		}
		for _, instr := range blk.Instrs {
			switch ins := instr.(type) {
			case *ssa.Send, *ssa.Select:
				return true, nil
			case *ssa.Defer:
				if ins == inlineDefer {
					if susp, callee := inspectCall(&ins.Call); susp {
						return true, nil
					} else if callee != nil {
						callees = append(callees, callee)
					}
					continue
				}
				// Keeping defer/recover exclusively in Async preserves the
				// strict Async* -> Plain* two-layer unwind invariant. A lone
				// reachable RunDefers left behind by a dead branch such as
				// `if race.Enabled { defer race.Enable() }` is a no-op.
				return true, nil
			case *ssa.UnOp:
				if ins.Op == token.ARROW {
					return true, nil
				}
			case *ssa.Call:
				if susp, callee := inspectCall(&ins.Call); susp {
					return true, nil
				} else if callee != nil {
					callees = append(callees, callee)
				}
			}
		}
	}

	// Cooperative preemption: loops in general Go code yield at back-edges.
	// Pure non-suspending leaf helpers in bounded stdlib packages (atomic CAS
	// loops, byte/string/UTF-8/JSON scanners, integer formatting, syscall
	// wrappers) stay Plain so LLVM can inline them without frame overhead;
	// any function in those packages that actually suspends, uses defer, or
	// invokes interfaces/closures/Async callees was already marked Async above.
	if hasReachableCFGBackEdge(fn, reachable) && !IsLeafLoopPlainPkg(funcPkgPath(fn)) {
		return true, nil
	}
	return false, callees
}

// IsLeafLoopPlainPkg reports whether bounded non-suspending leaf loops in
// pkgPath may stay Plain without cooperative preemption checks.
func IsLeafLoopPlainPkg(pkgPath string) bool {
	pkgPath = strings.TrimPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/internal/lib/")
	switch pkgPath {
	case "sync", "internal/sync", "sync/atomic", "internal/synctest",
		"internal/poll", "syscall", "os",
		"strconv", "internal/strconv",
		"unicode", "unicode/utf8", "unicode/latin1",
		"bytes", "strings", "internal/stringslite", "internal/bytealg",
		"encoding/binary", "encoding/json", "encoding/base64", "encoding/hex",
		"bufio", "math", "math/bits", "sort", "slices", "maps", "cmp",
		"hash", "time", "net", "net/netip", "net/textproto", "net/url",
		"net/http", "net/http/internal", "net/http/internal/ascii", "net/http/httptrace",
		"mime", "path", "reflect", "errors", "context",
		"internal/reflectlite", "internal/godebug",
		"internal/abi", "internal/cpu",
		"vendor/golang.org/x/net/http/httpguts":
		return true
	}
	return strings.HasPrefix(pkgPath, "encoding/json/") ||
		strings.HasPrefix(pkgPath, "internal/syscall/") ||
		strings.HasPrefix(pkgPath, "internal/runtime/") ||
		strings.HasPrefix(pkgPath, "hash/") ||
		strings.HasPrefix(pkgPath, "math/")
}

// IsBoundedStdlibLoopPkg reports whether loops in pkgPath are bounded stdlib
// data-processing/codec/parser loops (excluding network/HTTP server loops,
// sync/poll retry loops, etc.) that do not need cooperative back-edge
// preemption polls when compiled as Async coroutines.
func IsBoundedStdlibLoopPkg(pkgPath string) bool {
	pkgPath = strings.TrimPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/internal/lib/")
	switch pkgPath {
	case "strconv", "internal/strconv",
		"unicode", "unicode/utf8", "unicode/latin1",
		"bytes", "strings", "internal/stringslite", "internal/bytealg",
		"encoding/binary", "encoding/json", "encoding/base64", "encoding/hex",
		"bufio", "math", "math/bits", "sort", "slices", "maps", "cmp",
		"hash", "net/netip", "net/textproto", "net/url",
		"mime", "path":
		return true
	}
	return strings.HasPrefix(pkgPath, "encoding/json/") ||
		strings.HasPrefix(pkgPath, "hash/") ||
		strings.HasPrefix(pkgPath, "math/")
}

func inspectCall(call *ssa.CallCommon) (mustSuspend bool, staticCallee *ssa.Function) {
	if call.IsInvoke() {
		// Interface method dispatch uses uniform Async ABI.
		return true, nil
	}
	if b, ok := call.Value.(*ssa.Builtin); ok {
		if b.Name() == "recover" || b.Name() == "ssa:deferstack" {
			return true, nil
		}
		return false, nil
	}
	if callee, ok := call.Value.(*ssa.Function); ok {
		return false, callee
	}
	// Indirect function value / closure call uses uniform Async ABI.
	return true, nil
}

// hasReachableCFGBackEdge reports whether the reachable CFG of fn contains any cycle.
func hasReachableCFGBackEdge(fn *ssa.Function, reachable []bool) bool {
	n := len(fn.Blocks)
	if n == 0 {
		return false
	}
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := make([]uint8, n)
	var dfs func(b *ssa.BasicBlock) bool
	dfs = func(b *ssa.BasicBlock) bool {
		state[b.Index] = visiting
		for _, succ := range liveSuccs(b) {
			if !reachable[succ.Index] {
				continue
			}
			switch state[succ.Index] {
			case visiting:
				return true
			case unvisited:
				if dfs(succ) {
					return true
				}
			}
		}
		state[b.Index] = done
		return false
	}
	return dfs(fn.Blocks[0])
}

// IsAlwaysSuspendSymbol reports whether a fully-qualified Go symbol name
// (including cross-package //go:linkname targets) is a known suspending runtime
// entrypoint that must use the Async ABI on both caller and callee sides.
func IsAlwaysSuspendSymbol(sym string) bool {
	switch sym {
	case "runtime.Gosched", "runtime.Goexit",
		"time.Sleep",
		"sync.runtime_Semacquire",
		"sync.runtime_SemacquireMutex",
		"sync.runtime_SemacquireRWMutexR",
		"sync.runtime_SemacquireRWMutex",
		"sync.runtime_SemacquireWaitGroup",
		"sync.runtime_notifyListWait",
		"internal/sync.runtime_SemacquireMutex",
		"internal/poll.runtime_Semacquire",
		"internal/poll.runtime_pollWait",
		"internal/poll.runtime_pollWaitCanceled",
		"internal/poll.runtime_corov2_pollSuspend",
		"net/textproto.readMIMEHeader",
		"reflect.coroV2ChanSend",
		"reflect.coroV2ChanRecv",
		"reflect.coroV2Select",
		"reflect.coroV2CallAfter",
		"os/signal.signal_recv",
		"os/signal.signalWaitUntilIdle",
		"runtime.signal_recv",
		"runtime.signalWaitUntilIdle",
		"internal/synctest.Run",
		"internal/synctest.inBubble",
		"testing/synctest.testingSynctestTest":
		return true
	}
	return false
}

func isAlwaysSuspendFunc(fn *ssa.Function) bool {
	if fn == nil || fn.Pkg == nil || fn.Pkg.Pkg == nil {
		return false
	}
	pkgPath := fn.Pkg.Pkg.Path()
	name := fn.Name()
	if IsAlwaysSuspendSymbol(pkgPath + "." + name) {
		return true
	}
	switch pkgPath {
	case "github.com/xgo-dev/llgo/runtime/internal/lib/runtime":
		switch name {
		case "Gosched", "Goexit", "coroV2Suspend",
			"sync_runtime_Semacquire", "poll_runtime_Semacquire",
			"sync_runtime_SemacquireRWMutexR", "sync_runtime_SemacquireRWMutex",
			"sync_runtime_SemacquireWaitGroup", "runtime_SemacquireMutex",
			"sync_runtime_SemacquireMutex", "internal_sync_runtime_SemacquireMutex",
			"sync_runtime_notifyListWait",
			"poll_runtime_pollWait", "poll_runtime_pollWaitCanceled",
			"timeSleep",
			"reflect_chanSend", "reflect_chanRecv", "reflect_select", "reflect_coroV2CallAfter":
			return true
		}
	case "github.com/xgo-dev/llgo/runtime/internal/lib/time":
		return name == "Sleep"
	case "github.com/xgo-dev/llgo/runtime/internal/lib/reflect", "reflect":
		switch name {
		case "reflectChanSend", "reflectChanRecv", "reflectSelect", "reflectCoroV2CallAfter":
			return true
		}
	}
	return false
}

// IsRuntimeCorePkg reports whether pkgPath is a low-level LLGo runtime core
// package that executes underneath the coroutine scheduler (so its own
// functions and internal hooks always use the Plain ABI).
func IsRuntimeCorePkg(pkgPath string) bool {
	if pkgPath == "" {
		return false
	}
	return strings.HasPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/internal/corov2") ||
		strings.HasPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/internal/clite") ||
		strings.HasPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/internal/sync") ||
		strings.HasPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/internal/thread") ||
		pkgPath == "github.com/xgo-dev/llgo/runtime/abi" ||
		strings.HasPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/abi/") ||
		pkgPath == "github.com/xgo-dev/llgo/runtime/internal/runtime" ||
		strings.HasPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/internal/runtime/")
}

func funcPkgPath(fn *ssa.Function) string {
	if fn == nil {
		return ""
	}
	if fn.Pkg != nil && fn.Pkg.Pkg != nil {
		return fn.Pkg.Pkg.Path()
	}
	if orig := fn.Origin(); orig != nil && orig.Pkg != nil && orig.Pkg.Pkg != nil {
		return orig.Pkg.Pkg.Path()
	}
	if obj := fn.Object(); obj != nil && obj.Pkg() != nil {
		return obj.Pkg().Path()
	}
	if parent := fn.Parent(); parent != nil {
		return funcPkgPath(parent)
	}
	return ""
}

func isNeverSuspendFunc(fn *ssa.Function) bool {
	if fn == nil {
		return true
	}
	if hasFuncDirective(fn, "llgo:nosuspend") {
		return true
	}
	pkgPath := funcPkgPath(fn)
	if IsRuntimeCorePkg(pkgPath) {
		return true
	}
	// Plan9 assembly stubs (e.g. chacha8_stub.s) jump directly to leaf Go
	// fallback symbols using the Plain ABI.
	if pkgPath == "internal/chacha8rand" && fn.Name() == "block_generic" {
		return true
	}
	// Bounded finite-depth type-graph equality in reflect never suspends.
	trimmed := strings.TrimPrefix(pkgPath, "github.com/xgo-dev/llgo/runtime/internal/lib/")
	switch trimmed {
	case "reflect":
		switch fn.Name() {
		case "haveIdenticalType", "haveIdenticalUnderlyingType":
			return true
		}
	case "sync":
		switch fn.Name() {
		case "runtime_poolLocalAlloc", "runtime_poolLocalInit", "runtime_poolLocalGet", "runtime_poolLocalSet",
			"runtime_poolLocalPin", "runtime_poolLocalLen", "runtime_poolLocalAt":
			return true
		}
	case "runtime":
		switch fn.Name() {
		case "syncRuntimePoolLocalAlloc", "syncRuntimePoolLocalInit", "syncRuntimePoolLocalGet", "syncRuntimePoolLocalSet",
			"syncRuntimePoolLocalPin", "syncRuntimePoolLocalLen", "syncRuntimePoolLocalAt":
			return true
		}
	case "encoding/json/internal/jsonopts":
		// Internal stdlib option joining only invokes unexported internal
		// option helpers (ExperimentalSupportFormatTag / JoinUnknownOption)
		// that never suspend or invoke user callbacks.
		if fn.Name() == "Join" {
			return true
		}
	case "encoding/json/jsontext":
		// Unexported error-wrapping helper whose anonymous interface parameter
		// is only ever satisfied by *decoderState and *encoderState in this
		// package; all methods (options, offsetAt, AppendStackPointer) are Plain.
		if fn.Name() == "wrapSyntacticError" {
			return true
		}
	}
	return false
}

func hasFuncDirective(fn *ssa.Function, name string) bool {
	decl, _ := fn.Syntax().(*ast.FuncDecl)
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

// InlinePlainDefer checks whether fn (in IsLeafLoopPlainPkg) has a single
// non-loop static *ssa.Defer whose body after the defer is provably
// non-panicking and whose RunDefers sites are either dominated by the defer
// block or unreachable from it. Such defers can be lowered directly as inline
// calls at RunDefers, keeping fn Plain with zero coroutine/defer overhead.
func InlinePlainDefer(fn *ssa.Function) *ssa.Defer {
	if fn == nil || len(fn.Blocks) == 0 || !IsLeafLoopPlainPkg(funcPkgPath(fn)) {
		return nil
	}
	if funcUsesRecoverBuiltin(fn) {
		return nil
	}
	reachable := LiveBlocks(fn)
	var def *ssa.Defer
	for _, blk := range fn.Blocks {
		if !reachable[blk.Index] {
			continue
		}
		for _, ins := range blk.Instrs {
			d, ok := ins.(*ssa.Defer)
			if !ok {
				continue
			}
			if def != nil || d.DeferStack != nil || d.Call.IsInvoke() {
				return nil
			}
			cv, ok := d.Call.Value.(*ssa.Function)
			if !ok || cv == nil || isAlwaysSuspendFunc(cv) {
				return nil
			}
			def = d
		}
	}
	if def == nil {
		return nil
	}
	dBlk := def.Block()
	if blockCanReachSelf(dBlk, reachable) {
		return nil
	}
	afterDefer := reachableFromBlock(fn, dBlk, reachable)
	for _, blk := range fn.Blocks {
		if !reachable[blk.Index] {
			continue
		}
		for _, ins := range blk.Instrs {
			if _, ok := ins.(*ssa.RunDefers); ok {
				if afterDefer[blk.Index] && !dBlk.Dominates(blk) {
					return nil
				}
			}
		}
	}
	nonNil := CollectNonNilPtrsBeforeDefer(fn, def, reachable)
	for _, blk := range fn.Blocks {
		if !afterDefer[blk.Index] {
			continue
		}
		seenDef := blk != dBlk
		for _, ins := range blk.Instrs {
			if ins == def {
				seenDef = true
				continue
			}
			if !seenDef {
				continue
			}
			if !IsProvablyNonPanickingInstr(ins, nonNil, 0) {
				return nil
			}
		}
	}
	return def
}

func funcUsesRecoverBuiltin(fn *ssa.Function) bool {
	for _, blk := range fn.Blocks {
		for _, ins := range blk.Instrs {
			c, ok := ins.(*ssa.Call)
			if !ok || c.Call.IsInvoke() {
				continue
			}
			if bi, ok := c.Call.Value.(*ssa.Builtin); ok && bi.Name() == "recover" {
				return true
			}
		}
	}
	return false
}

func blockCanReachSelf(target *ssa.BasicBlock, reachable []bool) bool {
	fn := target.Parent()
	vis := make([]bool, len(fn.Blocks))
	work := make([]*ssa.BasicBlock, 0, 8)
	for _, s := range liveSuccs(target) {
		if !reachable[s.Index] {
			continue
		}
		if s == target {
			return true
		}
		if !vis[s.Index] {
			vis[s.Index] = true
			work = append(work, s)
		}
	}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		for _, s := range liveSuccs(cur) {
			if !reachable[s.Index] {
				continue
			}
			if s == target {
				return true
			}
			if !vis[s.Index] {
				vis[s.Index] = true
				work = append(work, s)
			}
		}
	}
	return false
}

func reachableFromBlock(fn *ssa.Function, start *ssa.BasicBlock, reachable []bool) []bool {
	out := make([]bool, len(fn.Blocks))
	out[start.Index] = true
	work := []*ssa.BasicBlock{start}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		for _, s := range liveSuccs(cur) {
			if reachable[s.Index] && !out[s.Index] {
				out[s.Index] = true
				work = append(work, s)
			}
		}
	}
	return out
}

// funcEntryDerefsParam0 reports whether fn's entry block unconditionally
// dereferences fn.Params[0] (e.g. (*FD).incref, (*FD).readLock, (*FD).writeLock).
func funcEntryDerefsParam0(fn *ssa.Function, depth int) bool {
	if fn == nil || len(fn.Blocks) == 0 || len(fn.Params) == 0 || depth > 2 {
		return false
	}
	p0 := fn.Params[0]
	for _, ins := range fn.Blocks[0].Instrs {
		switch iv := ins.(type) {
		case *ssa.FieldAddr:
			if iv.X == p0 {
				return true
			}
		case *ssa.UnOp:
			if iv.Op == token.MUL && iv.X == p0 {
				return true
			}
		case *ssa.Store:
			if iv.Addr == p0 {
				return true
			}
		case *ssa.Call:
			if !iv.Call.IsInvoke() && len(iv.Call.Args) > 0 && iv.Call.Args[0] == p0 {
				if cv, ok := iv.Call.Value.(*ssa.Function); ok && funcEntryDerefsParam0(cv, depth+1) {
					return true
				}
			}
		}
	}
	return false
}

// CollectNonNilPtrsBeforeDefer returns the set of pointer SSA values guaranteed
// non-nil by the time def executes (via dominating dereferences or method calls
// whose entry block unconditionally dereferences its receiver).
func CollectNonNilPtrsBeforeDefer(fn *ssa.Function, def *ssa.Defer, reachable []bool) map[ssa.Value]bool {
	nonNil := make(map[ssa.Value]bool, 4)
	dBlk := def.Block()
	recordInstr := func(ins ssa.Instruction) {
		switch iv := ins.(type) {
		case *ssa.FieldAddr:
			nonNil[iv.X] = true
		case *ssa.UnOp:
			if iv.Op == token.MUL {
				nonNil[iv.X] = true
			}
		case *ssa.Store:
			nonNil[iv.Addr] = true
		case *ssa.Call:
			if !iv.Call.IsInvoke() && len(iv.Call.Args) > 0 {
				if cv, ok := iv.Call.Value.(*ssa.Function); ok && funcEntryDerefsParam0(cv, 0) {
					nonNil[iv.Call.Args[0]] = true
				}
			}
		}
	}
	for _, blk := range fn.Blocks {
		if !reachable[blk.Index] || !blk.Dominates(dBlk) {
			continue
		}
		for _, ins := range blk.Instrs {
			if ins == def {
				break
			}
			recordInstr(ins)
		}
	}
	return nonNil
}

func isKnownNonNilPtr(v ssa.Value, nonNil map[ssa.Value]bool) bool {
	for v != nil {
		if nonNil[v] {
			return true
		}
		switch x := v.(type) {
		case *ssa.Alloc, *ssa.Global:
			return true
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		default:
			return false
		}
	}
	return false
}

func isKnownNonPanickingCall(call *ssa.CallCommon, nonNil map[ssa.Value]bool, depth int) bool {
	if call.IsInvoke() {
		return false
	}
	if bi, ok := call.Value.(*ssa.Builtin); ok {
		switch bi.Name() {
		case "len", "cap", "min", "max", "real", "imag", "complex":
			return true
		}
		return false
	}
	cv, ok := call.Value.(*ssa.Function)
	if !ok || cv == nil || isAlwaysSuspendFunc(cv) {
		return false
	}
	pkg := strings.TrimPrefix(funcPkgPath(cv), "github.com/xgo-dev/llgo/runtime/internal/lib/")
	switch pkg {
	case "internal/poll":
		switch cv.Name() {
		case "runtime_pollReset", "runtime_pollSetDeadline", "runtime_pollUnblock",
			"runtime_pollClose", "runtime_isPollServerDescriptor",
			"prepare", "prepareRead", "prepareWrite", "pollable":
			return true
		case "ignoringEINTRIO":
			if len(call.Args) >= 1 {
				if fnArg, ok := call.Args[0].(*ssa.Function); ok {
					fpkg := strings.TrimPrefix(funcPkgPath(fnArg), "github.com/xgo-dev/llgo/runtime/internal/lib/")
					if fpkg == "syscall" && (fnArg.Name() == "Read" || fnArg.Name() == "Write") {
						return true
					}
				}
			}
		}
	case "syscall":
		switch cv.Name() {
		case "Read", "Write", "Seek", "Syscall", "Syscall6", "RawSyscall", "RawSyscall6":
			return true
		}
	case "runtime":
		switch cv.Name() {
		case "KeepAlive":
			return true
		}
	}
	if len(cv.Blocks) == 0 || depth >= 3 {
		return false
	}
	if !IsLeafLoopPlainPkg(funcPkgPath(cv)) {
		return false
	}
	subNonNil := make(map[ssa.Value]bool, len(cv.Params))
	for i, prm := range cv.Params {
		if i < len(call.Args) && isKnownNonNilPtr(call.Args[i], nonNil) {
			subNonNil[prm] = true
		}
	}
	subReach := LiveBlocks(cv)
	for _, blk := range cv.Blocks {
		if !subReach[blk.Index] {
			continue
		}
		for _, ins := range blk.Instrs {
			if !IsProvablyNonPanickingInstr(ins, subNonNil, depth+1) {
				return false
			}
		}
	}
	return true
}

// IsProvablyNonPanickingInstr reports whether ins cannot trigger a Go runtime
// panic given the set of pointer values guaranteed non-nil.
func IsProvablyNonPanickingInstr(ins ssa.Instruction, nonNil map[ssa.Value]bool, depth int) bool {
	switch iv := ins.(type) {
	case *ssa.DebugRef, *ssa.Phi, *ssa.Extract, *ssa.Convert, *ssa.ChangeType,
		*ssa.MakeInterface, *ssa.Jump, *ssa.If, *ssa.Return, *ssa.RunDefers, *ssa.Alloc:
		return true
	case *ssa.BinOp:
		return iv.Op != token.QUO && iv.Op != token.REM
	case *ssa.UnOp:
		if iv.Op == token.ARROW {
			return false
		}
		if iv.Op == token.MUL {
			return isKnownNonNilPtr(iv.X, nonNil)
		}
		return true
	case *ssa.FieldAddr:
		return isKnownNonNilPtr(iv.X, nonNil)
	case *ssa.Store:
		return isKnownNonNilPtr(iv.Addr, nonNil)
	case *ssa.Call:
		return isKnownNonPanickingCall(&iv.Call, nonNil, depth)
	default:
		return false
	}
}
