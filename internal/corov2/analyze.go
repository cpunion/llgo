package corov2

import (
	"go/ast"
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

	// Cooperative preemption: any CFG cycle (loop) needs a preemption check.
	if hasCFGBackEdge(fn) {
		return true, nil
	}

	for _, blk := range fn.Blocks {
		for _, instr := range blk.Instrs {
			switch ins := instr.(type) {
			case *ssa.Send, *ssa.Select:
				return true, nil
			case *ssa.Defer, *ssa.RunDefers:
				// Keeping defer/recover exclusively in Async preserves the
				// strict Async* -> Plain* two-layer unwind invariant.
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
	return false, callees
}

func inspectCall(call *ssa.CallCommon) (mustSuspend bool, staticCallee *ssa.Function) {
	if call.IsInvoke() {
		// Interface method dispatch uses uniform Async ABI.
		return true, nil
	}
	if b, ok := call.Value.(*ssa.Builtin); ok {
		if b.Name() == "recover" {
			return true, nil
		}
		return false, nil
	}
	if callee := call.StaticCallee(); callee != nil {
		return false, callee
	}
	// Indirect function value / closure call uses uniform Async ABI.
	return true, nil
}

// hasCFGBackEdge reports whether fn's CFG contains any cycle (loop).
func hasCFGBackEdge(fn *ssa.Function) bool {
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
		for _, succ := range b.Succs {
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
	for _, b := range fn.Blocks {
		if state[b.Index] == unvisited {
			if dfs(b) {
				return true
			}
		}
	}
	return false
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
		"net/textproto.readMIMEHeader":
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
			"timeSleep":
			return true
		}
	case "github.com/xgo-dev/llgo/runtime/internal/lib/time":
		return name == "Sleep"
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
