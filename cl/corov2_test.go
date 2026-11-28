package cl_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/cl"
	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestCoroV2CompileSmoke(t *testing.T) {
	const src = `package main

type Adder interface {
	Add(int) int
}

type Offset int

func (o Offset) Add(x int) int { return int(o) + x }

func plainAdd(a, b int) int { return a + b }

func plainPanic(s []int, i int) int { return s[i] }

func testRecoverAsync() (res int) {
	ch := make(chan int, 1)
	defer func() {
		ch <- 77
		if r := recover(); r != nil {
			res = <-ch + 100
		}
	}()
	return plainPanic([]int{1, 2}, 99)
}

func main() {
	ch := make(chan int)
	go func() {
		for i := 1; i <= 10; i++ {
			ch <- plainAdd(i, 10)
		}
		close(ch)
	}()
	sum := 0
	for v := range ch {
		sum += v
	}
	a := make(chan int, 1)
	b := make(chan int, 1)
	a <- 30
	b <- 12
	selSum := 0
	for i := 0; i < 2; i++ {
		select {
		case v := <-a:
			selSum += v
		case v := <-b:
			selSum += v
		}
	}
	var fn func(int, int) int = plainAdd
	var adder Adder = Offset(5)
	_ = fn(adder.Add(10), sum+selSum)
	_ = testRecoverAsync()
	println("COROV2_OK", sum, selSum)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage("main", "main"), []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatal(err)
	}

	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	prog.TypeSizes(types.SizesFor("gc", runtime.GOARCH))
	prog.EnableCoroV2(true)
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	prog.SetRuntime(rtPkg)

	lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, ssaPkg, []*ast.File{file}, nil, false,
		cl.Options{CoroV2: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v\nIR:\n%s", err, lpkg.String())
	}
	t.Logf("CoroV2 compile + split succeeded (%d bytes IR)", len(lpkg.String()))
}

func TestCoroV2FastWrapperSplit(t *testing.T) {
	const src = `package main

type State struct {
	ready bool
	val   int
	hits  int
}

// fastGuardMultiSlow has a read-only guard checking s.ready and s.val > 0,
// two distinct slow exits (panic and channel recv), and a mutating commit path
// (s.hits++) that returns without suspending.
func fastGuardMultiSlow(s *State, ch chan int) int {
	if s == nil {
		panic("nil state")
	}
	if !s.ready {
		return <-ch
	}
	if s.val < 0 {
		return <-ch + 1
	}
	s.hits++
	return s.val + s.hits
}

// mutatesBeforeSlow writes s.hits BEFORE checking whether to suspend, so the
// fast wrapper MUST reject it to avoid double-incrementing on fallback.
func mutatesBeforeSlow(s *State, ch chan int) int {
	s.hits++
	if !s.ready {
		return <-ch
	}
	return s.val + s.hits
}

func main() {
	ch := make(chan int, 2)
	ch <- 99
	s := &State{ready: true, val: 40}
	_ = fastGuardMultiSlow(s, ch)
	_ = mutatesBeforeSlow(s, ch)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage("main", "main"), []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatal(err)
	}

	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	prog.TypeSizes(types.SizesFor("gc", runtime.GOARCH))
	prog.EnableCoroV2(true)
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	prog.SetRuntime(rtPkg)

	lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, ssaPkg, []*ast.File{file}, nil, false,
		cl.Options{CoroV2: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v\nIR:\n%s", err, lpkg.String())
	}
	ir := lpkg.String()
	// fastGuardMultiSlow must be split into zero-frame wrapper + .slow coroutine.
	if !containsSubstr(ir, `"main.fastGuardMultiSlow$async.slow"`) {
		t.Fatalf("expected main.fastGuardMultiSlow$async.slow companion coroutine in IR")
	}
	if containsSubstr(ir, `"main.fastGuardMultiSlow$async.resume"`) {
		t.Fatalf("main.fastGuardMultiSlow$async wrapper should not be a split coroutine")
	}
	// mutatesBeforeSlow writes before slow branch: MUST NOT be split.
	if containsSubstr(ir, `"main.mutatesBeforeSlow$async.slow"`) {
		t.Fatalf("mutatesBeforeSlow must NOT get a fast wrapper (mutates before fallback)")
	}
}

func TestCoroV2TailOnlyJumpToReturn(t *testing.T) {
	const src = `package main

func asyncVoid(ch chan int) {
	<-ch
}

func asyncInt(ch chan int) int {
	return <-ch
}

func asyncPair(ch chan int) (int, bool) {
	v := <-ch
	return v, v > 0
}

func asyncPtr(p *int, ch chan int) int {
	return *p + <-ch
}

// 1. Void caller jumping to shared Return block (sync.Once.Do pattern).
func tailJumpVoid(cond bool, ch chan int) {
	if cond {
		asyncVoid(ch)
	}
}

// 2. Void caller discarding non-void callee result via Jump->Return (FD.writeUnlock/readUnlock pattern).
func tailJumpDiscard(cond bool, ch chan int) {
	if cond {
		_ = asyncInt(ch)
	}
}

// 3. Single-result Phi forwarding via Jump->Return (1 tail pred + 1 non-tail pred).
func tailJumpPhiOne(cond bool, ch chan int) int {
	var res int
	if cond {
		res = asyncInt(ch)
	} else {
		res = 42
	}
	return res
}

// 4. Multi-result Phi forwarding via Jump->Return (both preds are tail calls -> dead Return block pruned).
func tailJumpPhiBoth(cond bool, ch1, ch2 chan int) (int, bool) {
	var a int
	var b bool
	if cond {
		a, b = asyncPair(ch1)
	} else {
		a, b = asyncPair(ch2)
	}
	return a, b
}

// 5. Negative: Return block transforms the Phi result (+1) -> MUST NOT be tailOnly.
func nonTailPhiTransform(cond bool, ch chan int) int {
	var res int
	if cond {
		res = asyncInt(ch)
	} else {
		res = 42
	}
	return res + 1
}

// 6. Negative: caller converts callee's return type in Return block -> MUST NOT be tailOnly.
func nonTailTypeConvert(cond bool, ch chan int) int64 {
	var res int
	if cond {
		res = asyncInt(ch)
	} else {
		res = 7
	}
	return int64(res)
}

// 7. Negative: caller returns a swapped/extra value alongside callee result -> MUST NOT be tailOnly.
func nonTailSwapPair(cond bool, ch chan int) (bool, int) {
	var a int
	var b bool
	if cond {
		a, b = asyncPair(ch)
	}
	return b, a
}

func main() {
	ch := make(chan int, 4)
	ch <- 1
	ch <- 2
	ch <- 3
	ch <- 4
	tailJumpVoid(false, ch)
	tailJumpDiscard(false, ch)
	_ = tailJumpPhiOne(false, ch)
	_, _ = tailJumpPhiBoth(true, ch, ch)
	_ = nonTailPhiTransform(false, ch)
	_ = nonTailTypeConvert(false, ch)
	_, _ = nonTailSwapPair(false, ch)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage("main", "main"), []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatal(err)
	}

	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	prog.TypeSizes(types.SizesFor("gc", runtime.GOARCH))
	prog.EnableCoroV2(true)
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	prog.SetRuntime(rtPkg)

	lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, ssaPkg, []*ast.File{file}, nil, false,
		cl.Options{CoroV2: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v\nIR:\n%s", err, lpkg.String())
	}
	ir := lpkg.String()
	// Positive cases: zero coroutine frame (no .resume, no .slow wrapper).
	for _, fn := range []string{"tailJumpVoid", "tailJumpDiscard", "tailJumpPhiOne", "tailJumpPhiBoth"} {
		if containsSubstr(ir, `"main.`+fn+`$async.resume"`) {
			t.Errorf("expected main.%s$async to be tailOnly (found .resume)", fn)
		}
		if containsSubstr(ir, `"main.`+fn+`$async.slow"`) {
			t.Errorf("expected main.%s$async to be tailOnly (found .slow)", fn)
		}
	}
	// Negative cases: MUST remain full coroutines (with .resume, possibly via .slow).
	for _, fn := range []string{"nonTailPhiTransform", "nonTailTypeConvert", "nonTailSwapPair"} {
		if !containsSubstr(ir, `"main.`+fn+`$async.resume"`) && !containsSubstr(ir, `"main.`+fn+`$async.slow.resume"`) {
			t.Errorf("expected main.%s$async to remain a coroutine (missing .resume)", fn)
		}
	}
}

func containsSubstr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
