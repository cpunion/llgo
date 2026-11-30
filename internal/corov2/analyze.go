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

	const maxVisited = 128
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

	const maxVisited = 128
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
	for _, blk := range fn.Blocks {
		if !reachable[blk.Index] {
			continue
		}
		for _, instr := range blk.Instrs {
			switch ins := instr.(type) {
			case *ssa.Send, *ssa.Select:
				return true, nil
			case *ssa.Defer:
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
		"hash", "time", "net/netip", "net/textproto", "net/url",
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
		case "runtime_poolLocalAlloc", "runtime_poolLocalInit", "runtime_poolLocalGet", "runtime_poolLocalSet":
			return true
		}
	case "runtime":
		switch fn.Name() {
		case "syncRuntimePoolLocalAlloc", "syncRuntimePoolLocalInit", "syncRuntimePoolLocalGet", "syncRuntimePoolLocalSet":
			return true
		}
	case "encoding/json/internal/jsonopts":
		// Internal stdlib option joining only invokes unexported internal
		// option helpers (ExperimentalSupportFormatTag / JoinUnknownOption)
		// that never suspend or invoke user callbacks.
		if fn.Name() == "Join" {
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
