package cl_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cl"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/packages"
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

func nestedLoops(ch chan int, n int) {
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			ch <- j
		}
	}
}

func numericLoop(ch chan int, n int) {
	value := 1
	for i := range n {
		value = plainAdd(value, i)
	}
	ch <- value
}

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
	nestedLoops(a, 0)
	numericLoop(a, 1)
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
	nested := lpkg.Module().NamedFunction("main.nestedLoops$async.slow")
	if nested.IsNil() {
		nested = lpkg.Module().NamedFunction("main.nestedLoops$async")
	}
	if nested.IsNil() {
		t.Fatal("missing nested loop coroutine")
	}
	ir := nested.String()
	loopPolls := 0
	for _, line := range strings.Split(ir, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "%corov2.need_yield") && strings.Contains(line, " = icmp ") {
			loopPolls++
		}
	}
	if fairPolls := strings.Count(ir, "@__llgo_coro_poll_fair_root("); loopPolls != 2 || fairPolls != 1 {
		t.Fatalf("got %d loop polls and %d fairness polls, want 2 and 1", loopPolls, fairPolls)
	}
	numeric := lpkg.Module().NamedFunction("main.numericLoop$async")
	if slow := lpkg.Module().NamedFunction("main.numericLoop$async.slow"); !slow.IsNil() {
		numeric = slow
	}
	if numeric.IsNil() {
		t.Fatal("missing numeric loop coroutine")
	}
	ir = numeric.String()
	for _, want := range []string{"corov2.yield.save", "load volatile", "store volatile", "corov2.yield.value"} {
		if !strings.Contains(ir, want) {
			t.Fatalf("missing cold latch save/restore %q:\n%s", want, ir)
		}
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

func TestCoroV2DarwinNoPtrBSS(t *testing.T) {
	const src = `package main

import "unsafe"

type scalarStruct struct {
	a uint64
	b [16]byte
	c bool
}

// Positive: unexported, zero-initialized, strictly pointer-free, safe uses only.
var okBytes [4096]byte
var okStruct scalarStruct
var okPassed [128]byte

// Negative: contains pointers or uintptr.
var badPtr *int
var badSlice []byte
var badString string
var badUintptr uintptr
var badStructPtr struct {
	x int
	p *byte
}

// Negative: exported (external packages could take unsafe.Pointer).
var BadExported [256]byte

// Negative: non-zero static initializer.
var badNonZero = [4]byte{1, 2, 3, 4}

// Negative: zero-sized global aliases the shared sentinel.
var badZeroSized [0]byte

// Negative: address converted to unsafe.Pointer directly or via helper.
var badUnsafeDirect [64]byte
var badUnsafeHelper [64]byte

// Negative: address escapes via interface, return, or store.
var badIface [64]byte
var badReturned [64]byte
var badStored [64]byte

// Negative: linkname target registered on Program.
var badLinknameTarget [64]byte

// Negative: referenced inside a generic function.
var badGenericRef [64]byte

var sinkAny any
var sinkPtr *[64]byte

func safeHelper(p *[128]byte) byte {
	p[0] = 1
	return p[0]
}

func unsafeHelper(p *[64]byte) unsafe.Pointer {
	return unsafe.Pointer(p)
}

func retAddr() *[64]byte {
	return &badReturned
}

func genericTouch[T ~byte](x T) byte {
	badGenericRef[0] = byte(x)
	return badGenericRef[0]
}

func main() {
	okBytes[0] = 1
	okStruct.a = 2
	_ = safeHelper(&okPassed)
	_ = badPtr
	_ = badSlice
	_ = badString
	_ = badUintptr
	_ = badStructPtr
	BadExported[0] = 1
	_ = badNonZero[0]
	_ = &badZeroSized
	_ = unsafe.Pointer(&badUnsafeDirect)
	_ = unsafeHelper(&badUnsafeHelper)
	sinkAny = &badIface
	_ = retAddr()
	sinkPtr = &badStored
	badLinknameTarget[0] = 1
	_ = genericTouch[byte](3)
}
`
	compileForTarget := func(target *llssa.Target, coroV2 bool) string {
		t.Helper()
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

		prog := llssa.NewProgram(target)
		defer prog.Dispose()
		prog.TypeSizes(types.SizesFor("gc", "arm64"))
		prog.EnableCoroV2(coroV2)
		prog.SetLinkname("other.alias", "main.badLinknameTarget")
		rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
		if err != nil {
			t.Fatal(err)
		}
		prog.SetRuntime(rtPkg)

		lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
			prog, nil, nil, nil, ssaPkg, []*ast.File{file}, nil, false,
			cl.Options{CoroV2: coroV2},
		)
		if err != nil {
			t.Fatal(err)
		}
		return lpkg.String()
	}

	lineOfGlobal := func(ir, name string) string {
		pQuoted := `@"` + name + `" = `
		pPlain := `@` + name + ` = `
		for _, line := range strings.Split(ir, "\n") {
			if strings.HasPrefix(line, pQuoted) || strings.HasPrefix(line, pPlain) {
				return line
			}
		}
		return ""
	}

	wantSection := `section "` + llssa.CoroV2DarwinNoPtrBSSSection + `"`

	// 1. Darwin arm64 native CoroV2: strictly eligible globals land in __llgo_noptrbss.
	irDarwin := compileForTarget(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"}, true)
	for _, name := range []string{"main.okBytes", "main.okStruct", "main.okPassed"} {
		line := lineOfGlobal(irDarwin, name)
		if line == "" {
			t.Fatalf("missing global %s in Darwin arm64 IR", name)
		}
		if !strings.Contains(line, wantSection) {
			t.Errorf("expected %s to have %s, got: %s", name, wantSection, line)
		}
		if !strings.Contains(line, "zeroinitializer") {
			t.Errorf("expected %s to be zero-initialized, got: %s", name, line)
		}
		if !strings.Contains(line, "align 16") {
			t.Errorf("expected %s (>=16B) to have align 16, got: %s", name, line)
		}
	}
	for _, name := range []string{
		"main.badPtr",
		"main.badSlice",
		"main.badString",
		"main.badUintptr",
		"main.badStructPtr",
		"main.BadExported",
		"main.badNonZero",
		"main.badZeroSized",
		"main.badUnsafeDirect",
		"main.badUnsafeHelper",
		"main.badIface",
		"main.badReturned",
		"main.badStored",
		"main.badLinknameTarget",
		"main.badGenericRef",
	} {
		line := lineOfGlobal(irDarwin, name)
		if strings.Contains(line, wantSection) {
			t.Errorf("expected %s NOT to be in noptrbss, got: %s", name, line)
		}
	}

	// 2. Non-Darwin or non-arm64 or non-CoroV2 MUST NOT emit the Darwin section.
	for _, tc := range []struct {
		name   string
		target *llssa.Target
		coroV2 bool
	}{
		{"linux-arm64", &llssa.Target{GOOS: "linux", GOARCH: "arm64"}, true},
		{"darwin-amd64", &llssa.Target{GOOS: "darwin", GOARCH: "amd64"}, true},
		{"darwin-arm64-nocoro", &llssa.Target{GOOS: "darwin", GOARCH: "arm64"}, false},
	} {
		ir := compileForTarget(tc.target, tc.coroV2)
		if strings.Contains(ir, wantSection) {
			t.Errorf("%s: unexpected %s in IR", tc.name, wantSection)
		}
	}
}

type mapImporter struct {
	pkgs map[string]*types.Package
	base types.Importer
}

func (m mapImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := m.pkgs[path]; ok {
		return pkg, nil
	}
	return m.base.Import(path)
}

func TestCoroV2DarwinNoPtrBSSCrossPackage(t *testing.T) {
	const helperSrc = `package helper

import (
	"sync/atomic"
	"unsafe"
)

type Scratch [1024]byte

// Positive: scoped scalar unsafe.Pointer -> *uint32 atomic access.
func TouchU32(buf *Scratch, idx uint32) uint32 {
	idx = idx / 4 * 4
	u32 := (*uint32)(unsafe.Pointer(&buf[idx]))
	last := atomic.LoadUint32(u32)
	return atomic.SwapUint32(u32, last+13)
}

type source struct {
	memory *Scratch
	state  uint32
}

func newSource(mem *Scratch) *source {
	return &source{memory: mem, state: 1}
}

func (s *source) sample() byte {
	mem := s.memory
	if mem == nil {
		return 0
	}
	s.state = TouchU32(mem, s.state&1020)
	return byte(s.state)
}

// Positive: mirrors crypto/internal/entropy/v1.0.0.Seed -> Samples -> newSource -> Sample -> touchMemory.
func SeedLike(mem *Scratch) byte {
	s := newSource(mem)
	return s.sample()
}

// Negative counterexample 1: writes a *int GC pointer through unsafe.Pointer.
func SneakyWritePtr(buf *Scratch, v *int) {
	*(**int)(unsafe.Pointer(&buf[0])) = v
}

// Negative counterexample 2: writes unsafe.Pointer through unsafe.Pointer.
func SneakyWriteUnsafePtr(buf *Scratch, v unsafe.Pointer) {
	*(*unsafe.Pointer)(unsafe.Pointer(&buf[0])) = v
}

// Negative counterexample 3: writes uintptr through unsafe.Pointer.
func SneakyWriteUintptr(buf *Scratch, v uintptr) {
	*(*uintptr)(unsafe.Pointer(&buf[0])) = v
}

var leakedUnsafe unsafe.Pointer
var leakedSource *source

// Negative counterexample 4: escapes unsafe.Pointer into a package global.
func SneakyEscapeUnsafe(buf *Scratch) {
	leakedUnsafe = unsafe.Pointer(&buf[0])
}

// Negative counterexample 5: escapes wrapper struct holding buf into a global.
func SneakyLeakWrapper(buf *Scratch) {
	leakedSource = newSource(buf)
}

// Negative counterexample 6: bodyless/opaque external function (no SSA blocks).
func OpaqueWrite(buf *Scratch)

// Negative counterexample 7: looks safe in SSA, but redirected by //go:linkname.
func LinknameRedirect(buf *Scratch) {
	buf[0] = 1
}
`
	const mainSrc = `package main

import (
	"example.com/helper"
	"unsafe"
)

var okCrossScalarAtomic helper.Scratch
var okCrossEntropyStyle helper.Scratch

var badCrossWritePtr helper.Scratch
var badCrossWriteUnsafePtr helper.Scratch
var badCrossWriteUintptr helper.Scratch
var badCrossEscapeUnsafe helper.Scratch
var badCrossLeakWrapper helper.Scratch
var badCrossOpaqueBody helper.Scratch
var badCrossLinknameCallee helper.Scratch

func main() {
	var x int = 7
	_ = helper.TouchU32(&okCrossScalarAtomic, 0)
	_ = helper.SeedLike(&okCrossEntropyStyle)
	helper.SneakyWritePtr(&badCrossWritePtr, &x)
	helper.SneakyWriteUnsafePtr(&badCrossWriteUnsafePtr, unsafe.Pointer(&x))
	helper.SneakyWriteUintptr(&badCrossWriteUintptr, uintptr(unsafe.Pointer(&x)))
	helper.SneakyEscapeUnsafe(&badCrossEscapeUnsafe)
	helper.SneakyLeakWrapper(&badCrossLeakWrapper)
	helper.OpaqueWrite(&badCrossOpaqueBody)
	helper.LinknameRedirect(&badCrossLinknameCallee)
}
`
	fset := token.NewFileSet()
	helperFile, err := parser.ParseFile(fset, "helper.go", helperSrc, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	mainFile, err := parser.ParseFile(fset, "main.go", mainSrc, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}

	baseImp := importer.Default()
	helperInfo := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
	}
	helperTypes, err := (&types.Config{Importer: baseImp}).Check("example.com/helper", fset, []*ast.File{helperFile}, helperInfo)
	if err != nil {
		t.Fatal(err)
	}

	mainInfo := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
	}
	mainTypes, err := (&types.Config{
		Importer: mapImporter{
			pkgs: map[string]*types.Package{"example.com/helper": helperTypes},
			base: baseImp,
		},
	}).Check("main", fset, []*ast.File{mainFile}, mainInfo)
	if err != nil {
		t.Fatal(err)
	}

	ssaProg := ssa.NewProgram(fset, ssa.SanityCheckFunctions)
	var addDeps func(p *types.Package)
	addDeps = func(p *types.Package) {
		for _, imp := range p.Imports() {
			if ssaProg.Package(imp) != nil || imp == helperTypes {
				continue
			}
			ssaProg.CreatePackage(imp, nil, nil, true)
			addDeps(imp)
		}
	}
	addDeps(helperTypes)
	helperSSA := ssaProg.CreatePackage(helperTypes, []*ast.File{helperFile}, helperInfo, true)
	addDeps(mainTypes)
	mainSSA := ssaProg.CreatePackage(mainTypes, []*ast.File{mainFile}, mainInfo, true)
	helperSSA.Build()
	mainSSA.Build()

	prog := llssa.NewProgram(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"})
	defer prog.Dispose()
	prog.TypeSizes(types.SizesFor("gc", "arm64"))
	prog.EnableCoroV2(true)
	prog.SetLinkname("example.com/helper.LinknameRedirect", "other.evilImpl")
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	prog.SetRuntime(rtPkg)

	lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, mainSSA, []*ast.File{mainFile}, nil, false,
		cl.Options{CoroV2: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	ir := lpkg.String()

	lineOfGlobal := func(name string) string {
		pQuoted := `@"` + name + `" = `
		pPlain := `@` + name + ` = `
		for _, line := range strings.Split(ir, "\n") {
			if strings.HasPrefix(line, pQuoted) || strings.HasPrefix(line, pPlain) {
				return line
			}
		}
		return ""
	}
	wantSection := `section "` + llssa.CoroV2DarwinNoPtrBSSSection + `"`

	// Positive cross-package cases: verified safe scalar atomic & entropy-style wrapper.
	for _, name := range []string{"main.okCrossScalarAtomic", "main.okCrossEntropyStyle"} {
		line := lineOfGlobal(name)
		if line == "" {
			t.Fatalf("missing global %s in IR", name)
		}
		if !strings.Contains(line, wantSection) {
			t.Errorf("expected %s in noptrbss (%s), got: %s", name, wantSection, line)
		}
		if !strings.Contains(line, "align 16") {
			t.Errorf("expected %s to have align 16, got: %s", name, line)
		}
	}

	// Negative cross-package counterexamples: MUST stay in scanned BSS.
	for _, name := range []string{
		"main.badCrossWritePtr",
		"main.badCrossWriteUnsafePtr",
		"main.badCrossWriteUintptr",
		"main.badCrossEscapeUnsafe",
		"main.badCrossLeakWrapper",
		"main.badCrossOpaqueBody",
		"main.badCrossLinknameCallee",
	} {
		line := lineOfGlobal(name)
		if line == "" {
			t.Fatalf("missing global %s in IR", name)
		}
		if strings.Contains(line, wantSection) {
			t.Errorf("expected cross-package counterexample %s NOT to be in noptrbss, got: %s", name, line)
		}
	}
}

func TestCoroV2DeferAndGoAtomicIntrinsics(t *testing.T) {
	const src = `package main

func llgoAtomicStore(addr *uint32, val uint32)
func llgoAtomicCmpXchg(addr *uint32, old, new uint32) bool
func llgoAtomicXchg(addr *uint32, val uint32) uint32
func llgoAtomicAddU32(addr *uint32, delta uint32) uint32
func llgoAtomicAddI64(addr *int64, delta int64) int64

func yieldOnce(yield func(int) bool) {
	yield(1)
}

func deferAtomics(p32 *uint32, p64 *int64) {
	defer llgoAtomicStore(p32, 1)
	defer llgoAtomicCmpXchg(p32, 1, 2)
	defer llgoAtomicXchg(p32, 3)
	defer llgoAtomicAddU32(p32, 4)
	for i := 0; i < 2; i++ {
		defer llgoAtomicAddI64(p64, 5)
	}
	for range yieldOnce {
		defer llgoAtomicStore(p32, 9)
	}
	go llgoAtomicAddI64(p64, 7)
}

func main() {
	var a uint32
	var b int64
	deferAtomics(&a, &b)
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
	prog.SetLinkname("main.llgoAtomicStore", "llgo.atomicStore")
	prog.SetLinkname("main.llgoAtomicCmpXchg", "llgo.atomicCmpXchgOK")
	prog.SetLinkname("main.llgoAtomicXchg", "llgo.atomicXchg")
	prog.SetLinkname("main.llgoAtomicAddU32", "llgo.atomicAddReturnNew")
	prog.SetLinkname("main.llgoAtomicAddI64", "llgo.atomicAddReturnNew")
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
	for _, want := range []string{"store atomic", "cmpxchg", "atomicrmw xchg", "atomicrmw add"} {
		if !strings.Contains(ir, want) {
			t.Fatalf("expected %q in lowered IR:\n%s", want, ir)
		}
	}
}

func TestCoroV2TailCallReceiverNilCheck(t *testing.T) {
	const src = `package main

type leaf struct{ value int }

//go:noinline
func (*leaf) Invoke(ch chan struct{}) {
	if ch != nil {
		ch <- struct{}{}
	}
}

type outer struct {
	pad int
	leaf
}

func callExplicitStar(p *leaf, ch chan struct{}) {
	(*p).Invoke(ch)
}

func callPromoted(u *outer, ch chan struct{}) {
	u.Invoke(ch)
}

func main() {
	var p *leaf
	var u *outer
	callExplicitStar(p, nil)
	callPromoted(u, nil)
	f := (*outer).Invoke
	f(u, nil)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
	}
	conf := types.Config{Importer: importer.Default()}
	pkgTypes, err := conf.Check("main", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	ssaProg := ssa.NewProgram(fset, ssa.SanityCheckFunctions)
	ssaPkg := ssaProg.CreatePackage(pkgTypes, []*ast.File{file}, info, true)
	ssaPkg.Build()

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
		cl.Options{
			CoroV2:            true,
			ReceiverNilChecks: cl.CollectReceiverNilChecks([]*ast.File{file}, info),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v\nIR:\n%s", err, lpkg.String())
	}
	ir := lpkg.String()
	for _, fnSym := range []string{`"main.callExplicitStar$async"`, `"main.callPromoted$async"`, `"main.(*outer).Invoke$async"`} {
		idx := strings.Index(ir, "define ptr @"+fnSym+"(")
		if idx < 0 {
			t.Fatalf("missing function %s in IR", fnSym)
		}
		end := strings.Index(ir[idx:], "\n}")
		body := ir[idx : idx+end]
		if !strings.Contains(body, "AssertNilDeref") {
			t.Fatalf("expected AssertNilDeref in tail-only function %s:\n%s", fnSym, body)
		}
	}
}

func TestCoroV2PresplitEmitsResumeFuncInfo(t *testing.T) {
	const src = `package main

type State struct {
	ready bool
	val   int
	hits  int
}

func susp(ch chan int) int {
	return <-ch
}

func tailOnly(ch chan int) int {
	return susp(ch)
}

func fastGuardMultiSlow(s *State, ch chan int) int {
	if s == nil {
		panic("nil")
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

func main() {
	ch := make(chan int, 2)
	go susp(ch)
	_ = tailOnly(ch)
	_ = fastGuardMultiSlow(&State{ready: true, val: 1}, ch)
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
	prog.EnableFuncInfoMetadata(true)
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
	// Check BEFORE LowerCoroV2Module (matching warm-cache snapshot timing).
	preSplitIR := lpkg.String()
	for _, want := range []string{
		`!"main.susp$async"`,
		`!"main.susp$async.resume"`,
		`!"main.fastGuardMultiSlow$async"`,
		`!"main.fastGuardMultiSlow$async.slow"`,
		`!"main.fastGuardMultiSlow$async.slow.resume"`,
		`!"main.tailOnly$async"`,
		`!"main._llgo_coro_go$1$async"`,
	} {
		if !strings.Contains(preSplitIR, want) {
			t.Fatalf("pre-split funcinfo missing %s", want)
		}
	}
	for _, unwanted := range []string{
		`!"main.tailOnly$async.resume"`,
		`!"main.fastGuardMultiSlow$async.resume"`,
	} {
		if strings.Contains(preSplitIR, unwanted) {
			t.Fatalf("pre-split funcinfo should not contain %s for non-presplit wrapper", unwanted)
		}
	}
	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v", err)
	}
}

func TestCoroV2DirectNilDerefAnchorsColdBlock(t *testing.T) {
	const src = `package main

import "runtime"

var sink int64

func checkstack() {
	_ = recover()
	var buf [1024]byte
	_ = runtime.Stack(buf[:], false)
}

func f(p *int32) {
	defer checkstack()
	v := *p
	sink = int64(v)
}

func main() {
	f(nil)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "issue27201.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage("main", "main"), []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatal(err)
	}

	prog := llssa.NewProgram(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"})
	defer prog.Dispose()
	prog.TypeSizes(types.SizesFor("gc", "arm64"))
	prog.EnableCoroV2(true)
	prog.EnableFuncInfoMetadata(true)
	prog.EnableFuncInfoSites(true)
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
	ir := lpkg.String()
	// Verify the cold block calling AssertNilDeref(true) inside main.f$async
	// has a PC-line anchor emitted immediately before AssertNilDeref at line 15 (`v := *p`),
	// immune to LLVM placing the cold block after the defer block (line 17).
	idx := strings.Index(ir, `define ptr @"main.f$async"(`)
	if idx < 0 {
		t.Fatalf("missing main.f$async in IR")
	}
	end := strings.Index(ir[idx:], "\n}")
	body := ir[idx : idx+end]
	assertIdx := strings.Index(body, `AssertNilDeref"(i1 true)`)
	if assertIdx < 0 {
		t.Fatalf("missing AssertNilDeref(i1 true) in main.f$async:\n%s", body)
	}
	blkStart := strings.LastIndex(body[:assertIdx], "\n_llgo_")
	if blkStart < 0 {
		t.Fatalf("could not locate cold nil-check block in main.f$async:\n%s", body)
	}
	coldBlk := body[blkStart:assertIdx]
	if !strings.Contains(coldBlk, "__llgo_pcsite_") {
		t.Fatalf("cold AssertNilDeref block in main.f$async is missing inline PC-line anchor:\n%s", coldBlk)
	}
	if !strings.Contains(ir, `!"issue27201.go", i32 15,`) {
		t.Fatalf("expected pcline metadata for line 15 (v := *p) in IR")
	}
	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v", err)
	}
}

func TestCoroV2StaticCalleePlainSpecialization(t *testing.T) {
	// Models internal/poll.ignoringEINTRIO across Unix (Read, Write, ReadDirent)
	// plus soundness counterexamples (dynamic closure and Async target).
	const pollSrc = `package poll

const eintr = 4

func plainRead(fd int, p []byte) (int, int) {
	if len(p) == 0 {
		return 0, 0
	}
	return fd + len(p), 0
}

func plainWrite(fd int, p []byte) (int, int) {
	return fd + len(p)*2, 0
}

func plainReadDirent(fd int, p []byte) (int, int) {
	return fd + len(p)*3, 0
}

func asyncOp(fd int, p []byte) (int, int) {
	ch := make(chan int, 1)
	ch <- fd
	return <-ch + len(p), 0
}

func ignoringEINTRIO(fn func(fd int, p []byte) (int, int), fd int, p []byte) (int, int) {
	for {
		n, err := fn(fd, p)
		if err != eintr {
			return n, err
		}
	}
}

func callStaticPlain(fd int, p []byte) int {
	ch := make(chan int, 1)
	ch <- 1
	a, _ := ignoringEINTRIO(plainRead, fd, p)
	b, _ := ignoringEINTRIO(plainWrite, fd, p)
	c, _ := ignoringEINTRIO(plainReadDirent, fd, p)
	// Second call with plainWrite must deduplicate to the same specialization.
	d, _ := ignoringEINTRIO(plainWrite, fd+1, p)
	return a + b + c + d + <-ch
}

func callDynamicAndAsync(fd int, p []byte, bias int) int {
	a, _ := ignoringEINTRIO(asyncOp, fd, p)
	clos := func(f int, buf []byte) (int, int) {
		return f + len(buf) + bias, 0
	}
	b, _ := ignoringEINTRIO(clos, fd, p)
	return a + b
}
`
	compilePkg := func(pkgPath, pkgName, src string) string {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, pkgName+".go", src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		conf := types.Config{Importer: importer.Default()}
		ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage(pkgPath, pkgName), []*ast.File{file}, ssa.SanityCheckFunctions)
		if err != nil {
			t.Fatal(err)
		}
		prog := llssa.NewProgram(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"})
		defer prog.Dispose()
		prog.TypeSizes(types.SizesFor("gc", "arm64"))
		prog.EnableCoroV2(true)
		prog.EnableFuncInfoMetadata(true)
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
		return lpkg.String()
	}

	ir := compilePkg("internal/poll", "poll", pollSrc)

	// All three static Plain targets (including ReadDirent) must emit internal Plain clones.
	for _, want := range []string{
		`define internal { i64, i64 } @"internal/poll.ignoringEINTRIO$corov2spec$p0=internal/poll.plainRead"(`,
		`define internal { i64, i64 } @"internal/poll.ignoringEINTRIO$corov2spec$p0=internal/poll.plainWrite"(`,
		`define internal { i64, i64 } @"internal/poll.ignoringEINTRIO$corov2spec$p0=internal/poll.plainReadDirent"(`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("missing expected Plain specialization %s in IR", want)
		}
	}
	// Static Plain callsites in callStaticPlain must NOT call ignoringEINTRIO$async.
	start := strings.Index(ir, `define ptr @"internal/poll.callStaticPlain$async"(`)
	if start < 0 {
		t.Fatalf("missing callStaticPlain$async in IR")
	}
	end := strings.Index(ir[start:], "\n}")
	callStaticBody := ir[start : start+end]
	if strings.Contains(callStaticBody, `ignoringEINTRIO$async`) {
		t.Fatalf("callStaticPlain$async should not call ignoringEINTRIO$async:\n%s", callStaticBody)
	}
	// Async target and dynamic closure MUST NOT specialize to Plain; they stay on ignoringEINTRIO$async.
	if strings.Contains(ir, `ignoringEINTRIO$corov2spec$p0=internal/poll.asyncOp`) {
		t.Fatalf("asyncOp must NOT be specialized to Plain")
	}
	dynStart := strings.Index(ir, `define ptr @"internal/poll.callDynamicAndAsync$async"(`)
	if dynStart < 0 {
		t.Fatalf("missing callDynamicAndAsync$async in IR")
	}
	dynEnd := strings.Index(ir[dynStart:], "\n}")
	if !strings.Contains(ir[dynStart:dynStart+dynEnd], `ignoringEINTRIO$async`) {
		t.Fatalf("callDynamicAndAsync$async must fall back to ignoringEINTRIO$async")
	}

	// Same looping helper in a non-leaf-loop user package MUST NOT specialize to Plain.
	userIR := compilePkg("example.com/user", "user", strings.Replace(pollSrc, "package poll", "package user", 1))
	if strings.Contains(userIR, `$corov2spec`) {
		t.Fatalf("looping helper in non-leaf-loop package must NOT specialize to Plain")
	}
}

// TestCoroV2IgnoringEINTRIOStdlibTargets loads the real Go standard library
// internal/poll package (with its real target-specific syscall imports) for
// js/wasm (fd_unix.go + fd_unixjs.go), wasip1/wasm (fd_unix.go), and
// darwin/arm64 (fd_unix.go + fd_unixjs.go), compiles it through cl + CoroV2
// lowering, and verifies target-aware specialization decisions:
//   - js/wasm: syscall.{Read,Write,ReadDirent} go through fsCall/fdToFile
//     (channels/mutex -> Async), so NO ignoringEINTRIO callsite may become Plain.
//   - wasip1/wasm: syscall.{Read,Write} wrap wasmimport fd_read/fd_write
//     (Plain), so Read and Write specialize cleanly to internal Plain clones.
//   - darwin/arm64: syscall.{Read,Write} specialize to Plain while
//     syscall.ReadDirent (Async on Darwin) stays on ignoringEINTRIO$async.
func TestCoroV2IgnoringEINTRIOStdlibTargets(t *testing.T) {
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}

	compileRealInternalPoll := func(t *testing.T, goos, goarch string) string {
		t.Helper()
		fset := token.NewFileSet()
		cfg := &packages.Config{
			Mode: packages.LoadAllSyntax,
			Fset: fset,
			Env:  append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0"),
		}
		loaded, err := packages.Load(cfg, "internal/poll")
		if err != nil {
			t.Fatalf("packages.Load(%s/%s internal/poll): %v", goos, goarch, err)
		}
		if len(loaded) != 1 || len(loaded[0].Errors) > 0 {
			t.Fatalf("packages.Load(%s/%s internal/poll) errors: %+v", goos, goarch, loaded)
		}
		ssaProg, ssaPkgs := ssautil.AllPackages(loaded, ssa.SanityCheckFunctions|ssa.InstantiateGenerics)
		ssaProg.Build()
		pollSSA := ssaPkgs[0]
		if pollSSA == nil {
			t.Fatalf("missing internal/poll SSA package for %s/%s", goos, goarch)
		}

		prog := llssa.NewProgram(&llssa.Target{GOOS: goos, GOARCH: goarch})
		defer prog.Dispose()
		prog.TypeSizes(types.SizesFor("gc", goarch))
		prog.EnableCoroV2(true)
		prog.EnableFuncInfoMetadata(true)
		prog.SetRuntime(rtPkg)

		lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
			prog, nil, nil, nil, pollSSA, loaded[0].Syntax, nil, false,
			cl.Options{CoroV2: true},
		)
		if err != nil {
			t.Fatalf("cl compile internal/poll (%s/%s): %v", goos, goarch, err)
		}
		if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
			t.Fatalf("LowerCoroV2Module (%s/%s) failed: %v", goos, goarch, err)
		}
		return lpkg.String()
	}

	funcBody := func(t *testing.T, ir, header string) string {
		t.Helper()
		idx := strings.Index(ir, header)
		if idx < 0 {
			t.Fatalf("missing %s in internal/poll IR", header)
		}
		end := strings.Index(ir[idx:], "\n}")
		if end < 0 {
			t.Fatalf("unterminated %s in internal/poll IR", header)
		}
		return ir[idx : idx+end]
	}

	t.Run("js_wasm", func(t *testing.T) {
		ir := compileRealInternalPoll(t, "js", "wasm")
		for _, forbidden := range []string{
			`ignoringEINTRIO$corov2spec$p0=syscall.Read"`,
			`ignoringEINTRIO$corov2spec$p0=syscall.Write"`,
			`ignoringEINTRIO$corov2spec$p0=syscall.ReadDirent"`,
		} {
			if strings.Contains(ir, forbidden) {
				t.Fatalf("js/wasm must NOT specialize Async syscall target %s", forbidden)
			}
		}
		for _, fn := range []string{
			`define ptr @"internal/poll.(*FD).Read$async"(`,
			`define ptr @"internal/poll.(*FD).Write$async"(`,
			`define ptr @"internal/poll.(*FD).WriteOnce$async"(`,
			`define ptr @"internal/poll.(*FD).ReadDirent$async"(`,
		} {
			body := funcBody(t, ir, fn)
			if !strings.Contains(body, `internal/poll.ignoringEINTRIO$async`) {
				t.Fatalf("js/wasm %s must remain on ignoringEINTRIO$async", fn)
			}
		}
	})

	t.Run("wasip1_wasm", func(t *testing.T) {
		ir := compileRealInternalPoll(t, "wasip1", "wasm")
		for _, want := range []string{
			`@"internal/poll.ignoringEINTRIO$corov2spec$p0=syscall.Read"(`,
			`@"internal/poll.ignoringEINTRIO$corov2spec$p0=syscall.Write"(`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("wasip1/wasm missing expected Plain specialization %s", want)
			}
		}
		for _, pair := range []struct {
			fn   string
			want string
		}{
			{`define ptr @"internal/poll.(*FD).Read$async"(`, `ignoringEINTRIO$corov2spec$p0=syscall.Read`},
			{`define ptr @"internal/poll.(*FD).Write$async"(`, `ignoringEINTRIO$corov2spec$p0=syscall.Write`},
			{`define ptr @"internal/poll.(*FD).WriteOnce$async"(`, `ignoringEINTRIO$corov2spec$p0=syscall.Write`},
		} {
			body := funcBody(t, ir, pair.fn)
			if !strings.Contains(body, pair.want) {
				t.Fatalf("wasip1/wasm %s missing call to %s", pair.fn, pair.want)
			}
			if strings.Contains(body, `ignoringEINTRIO$async`) {
				t.Fatalf("wasip1/wasm %s must not call ignoringEINTRIO$async", pair.fn)
			}
		}
	})

	t.Run("darwin_arm64", func(t *testing.T) {
		ir := compileRealInternalPoll(t, "darwin", "arm64")
		for _, want := range []string{
			`@"internal/poll.ignoringEINTRIO$corov2spec$p0=syscall.Read"(`,
			`@"internal/poll.ignoringEINTRIO$corov2spec$p0=syscall.Write"(`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("darwin/arm64 missing expected Plain specialization %s", want)
			}
		}
		if strings.Contains(ir, `ignoringEINTRIO$corov2spec$p0=syscall.ReadDirent`) {
			t.Fatalf("darwin/arm64 must NOT specialize Async syscall.ReadDirent")
		}
		rdBody := funcBody(t, ir, `define ptr @"internal/poll.(*FD).ReadDirent$async"(`)
		if !strings.Contains(rdBody, `internal/poll.ignoringEINTRIO$async`) {
			t.Fatalf("darwin/arm64 FD.ReadDirent must remain on ignoringEINTRIO$async")
		}
	})

	t.Run("linux_amd64", func(t *testing.T) {
		ir := compileRealInternalPoll(t, "linux", "amd64")
		for _, want := range []string{
			`@"internal/poll.ignoringEINTRIO$corov2spec$p0=syscall.Read"(`,
			`@"internal/poll.ignoringEINTRIO$corov2spec$p0=syscall.Write"(`,
			`@"internal/poll.ignoringEINTRIO$corov2spec$p0=syscall.ReadDirent"(`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("linux/amd64 missing expected Plain specialization %s", want)
			}
		}
		rdBody := funcBody(t, ir, `define ptr @"internal/poll.(*FD).ReadDirent$async"(`)
		if !strings.Contains(rdBody, `ignoringEINTRIO$corov2spec$p0=syscall.ReadDirent`) {
			t.Fatalf("linux/amd64 FD.ReadDirent missing Plain ReadDirent specialization call")
		}
	})
}

func TestCoroV2SyncFastCallWrappers(t *testing.T) {
	const src = `package main

type W interface {
	Write([]byte) (int, error)
}

type fd struct {
	ch chan int
}

func (f *fd) Write(p []byte) (int, error) {
	f.ch <- len(p)
	return len(p), nil
}

type conn struct {
	f      *fd
	rwc    W
	werr   error
	nwrite int64
}

func (c *conn) Write(p []byte) (int, error) {
	return c.f.Write(p)
}

func (c *conn) recordErr(err error) {
	c.f.ch <- 0
	c.werr = err
}

type persistConnWriter struct {
	pc *conn
}

// Proven-acyclic static callee: eligible for sync fast-path + lazy .susp.
func (w persistConnWriter) Write(p []byte) (n int, err error) {
	n, err = w.pc.Write(p)
	w.pc.nwrite += int64(n)
	return
}

type checkConnErrorWriter struct {
	c *conn
}

// Proven-acyclic static primary and cold secondary callees: eligible.
func (w checkConnErrorWriter) Write(p []byte) (n int, err error) {
	n, err = w.c.Write(p)
	if err != nil && w.c.werr == nil {
		w.c.recordErr(err)
	}
	return
}

type flushWriter struct {
	wr  *conn
	buf []byte
	n   int
	err error
}

// Proven-acyclic static callee: eligible.
func (b *flushWriter) Flush() error {
	if b.err != nil {
		return b.err
	}
	if b.n == 0 {
		return nil
	}
	n, err := b.wr.Write(b.buf[:b.n])
	if err != nil {
		b.n -= n
		b.err = err
		return err
	}
	b.n = 0
	return nil
}

// Unprovably non-cyclic interface dispatch: must retain coroutine path.
type ifaceWriter struct {
	w W
}

func (iw ifaceWriter) Write(p []byte) (int, error) {
	n, err := iw.w.Write(p)
	return n + 1, err
}

// Unprovably non-cyclic indirect closure call: must retain coroutine path.
func closureWrap(fn func() int) int {
	return fn() + 1
}

// Direct self-recursion (peano.count pattern): must retain coroutine path.
type Node struct {
	next *Node
}

func selfRecCount(x *Node) int {
	if x == nil {
		return 0
	}
	return selfRecCount(x.next) + 1
}

// Mutual recursion: must retain coroutine path.
func mutualEven(n int) int {
	if n <= 0 {
		return 1
	}
	return mutualOdd(n-1) + 1
}

func mutualOdd(n int) int {
	if n <= 0 {
		return 0
	}
	return mutualEven(n-1) + 1
}

// Static helper that calls an interface method: wrapper cannot prove acyclic.
func ifaceHelper(w W, p []byte) (int, error) {
	return w.Write(p)
}

func wrapperViaIfaceHelper(w W, p []byte) (int, error) {
	n, err := ifaceHelper(w, p)
	return n + 2, err
}

func main() {
	var a persistConnWriter
	var b checkConnErrorWriter
	var fw flushWriter
	var iw ifaceWriter
	_, _ = a.Write(nil)
	_, _ = b.Write(nil)
	_ = fw.Flush()
	_, _ = iw.Write(nil)
	_ = closureWrap(nil)
	_ = selfRecCount(nil)
	_ = mutualEven(4)
	_, _ = wrapperViaIfaceHelper(nil, nil)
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
		t.Fatalf("LowerCoroV2Module failed: %v", err)
	}
	ir := lpkg.String()
	extractBody := func(sig string) string {
		idx := strings.Index(ir, sig)
		if idx < 0 {
			t.Fatalf("missing function %s", sig)
		}
		rest := ir[idx:]
		end := strings.Index(rest, "\n}\n")
		if end < 0 {
			return rest
		}
		return rest[:end+3]
	}
	// Proven-acyclic static wrappers still get frameless sync fast-path + .susp.
	for _, tc := range []struct {
		fast string
		susp string
	}{
		{`define ptr @"main.persistConnWriter.Write$async"(`, `define internal ptr @"main.persistConnWriter.Write$async.susp"(`},
		{`define ptr @"main.checkConnErrorWriter.Write$async"(`, `define internal ptr @"main.checkConnErrorWriter.Write$async.susp"(`},
		{`define ptr @"main.(*flushWriter).Flush$async"(`, `define internal ptr @"main.(*flushWriter).Flush$async.susp"(`},
	} {
		body := extractBody(tc.fast)
		if !strings.Contains(ir, tc.susp) {
			t.Fatalf("missing cold continuation %s", tc.susp)
		}
		if strings.Contains(body, `corov2.hdl`) || strings.Contains(body, `__llgo_coro_push_frame`) {
			t.Fatalf("fast entry %s must not allocate a coroutine frame:\n%s", tc.fast, body)
		}
		if !strings.Contains(body, `$async.susp"(`) {
			t.Fatalf("fast entry %s must tail-call .susp on suspension", tc.fast)
		}
		suspBody := extractBody(tc.susp)
		if strings.Contains(suspBody, `__llgo_coro_yield`) {
			t.Fatalf("cold continuation %s must not emit slowYield", tc.susp)
		}
		if !strings.Contains(ir, `__llgo_coro_free_susp`) {
			t.Fatalf("missing __llgo_coro_free_susp in IR")
		}
	}
	// Self-recursive, mutually recursive, interface, closure, and
	// transitive-interface callers MUST stay on the bounded coroutine path.
	for _, rejected := range []string{
		`main.ifaceWriter.Write$async`,
		`main.closureWrap$async`,
		`main.selfRecCount$async`,
		`main.mutualEven$async`,
		`main.mutualOdd$async`,
		`main.wrapperViaIfaceHelper$async`,
	} {
		if strings.Contains(ir, `define internal ptr @"`+rejected+`.susp"(`) {
			t.Fatalf("non-acyclic/unprovable function %s must not use sync fast-path (.susp)", rejected)
		}
		hasResume := strings.Contains(ir, `define internal fastcc void @"`+rejected+`.resume"(`) ||
			strings.Contains(ir, `define internal fastcc void @"`+rejected+`.slow.resume"(`)
		if !hasResume {
			t.Fatalf("non-acyclic/unprovable function %s must retain coroutine lowering (.resume/.slow.resume)", rejected)
		}
	}
}

func TestCoroV2DeadBranchDeferInitDominance(t *testing.T) {
	const src = `package main

const deadBranch = false

func withDeadDefer(p *int, doPanic bool) int {
	if deadBranch {
		defer func() {
			*p = 99
		}()
	}
	sum := 0
	for i := 0; i < 4; i++ {
		sum += *p + i
	}
	if doPanic {
		panic("boom")
	}
	return sum
}

func main() {
	x := 1
	_ = withDeadDefer(&x, false)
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
	preIR := lpkg.String()
	fnIdx := strings.Index(preIR, `define ptr @"main.withDeadDefer$async"(`)
	if fnIdx < 0 {
		t.Fatalf("missing main.withDeadDefer$async in IR:\n%s", preIR)
	}
	fnEnd := strings.Index(preIR[fnIdx:], "\n}\n")
	fnIR := preIR[fnIdx : fnIdx+fnEnd+3]

	// Locate corov2.body and verify deferHead is initialized to null inside it,
	// dominating all reads even though the only defer sits behind `const false`.
	bodyIdx := strings.Index(fnIR, "corov2.body:")
	if bodyIdx < 0 {
		t.Fatalf("missing corov2.body in withDeadDefer:\n%s", fnIR)
	}
	bodyRest := fnIR[bodyIdx:]
	nextLbl := strings.Index(bodyRest[1:], "\n_llgo_")
	bodyBlk := bodyRest
	if nextLbl > 0 {
		bodyBlk = bodyRest[:nextLbl+1]
	}
	if !strings.Contains(bodyBlk, "store ptr null, ptr %corov2.defer.head") {
		t.Fatalf("deferHead null init store must live in corov2.body to dominate all reads:\n%s", fnIR)
	}

	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v", err)
	}
	pbo := llvm.NewPassBuilderOptions()
	defer pbo.Dispose()
	if err := lpkg.Module().RunPasses("default<O2>", prog.TargetMachine(), pbo); err != nil {
		t.Fatalf("O2 after corov2 split failed: %v", err)
	}
	postIR := lpkg.String()
	// Locate the optimized ramp function main.withDeadDefer$async (LLVM O2 may
	// attach attributes such as `noundef` before `ptr`). Because deferHead is
	// initialized to null in corov2.body and the dead defer branch is
	// unreachable, O2 must completely fold away corov2.defer.pop /
	// __llgo_coro_arm_recover on the ramp's live path.
	optNeedle := `@"main.withDeadDefer$async"(`
	optDefIdx := -1
	for off := 0; off < len(postIR); {
		i := strings.Index(postIR[off:], optNeedle)
		if i < 0 {
			break
		}
		lineStart := strings.LastIndexByte(postIR[:off+i], '\n') + 1
		if strings.HasPrefix(postIR[lineStart:], "define ") {
			optDefIdx = lineStart
			break
		}
		off += i + len(optNeedle)
	}
	if optDefIdx < 0 {
		t.Fatalf("missing optimized main.withDeadDefer$async definition:\n%s", postIR)
	}
	optEnd := strings.Index(postIR[optDefIdx:], "\n}\n")
	optFn := postIR[optDefIdx : optDefIdx+optEnd+3]
	if strings.Contains(optFn, "__llgo_coro_arm_recover") || strings.Contains(optFn, "corov2.defer.pop") {
		t.Fatalf("dead-branch defer leaked into live ramp path after SROA+O2:\n%s", optFn)
	}
}

func TestCoroV2DominatedNilDerefDedupAndLazyTailExit(t *testing.T) {
	const src = `package main

type State struct {
	A, B, C, D int
	Flag       bool
}

type Flusher interface {
	Flush() error
}

func readManyFields(s *State, cond bool) int {
	sum := s.A + s.B
	if cond {
		sum += s.C + s.D
	}
	return sum + s.A
}

func readWithRecover(s *State, crashFirst bool) (out int) {
	defer func() {
		if recover() != nil {
			out = s.B
		}
	}()
	if crashFirst {
		panic("boom")
	}
	return s.A
}

func lazyWithTailAndRarePanic(s *State, f Flusher, fast, doFlush, rare bool) error {
	s.A++
	if fast {
		if doFlush {
			return f.Flush()
		}
		return nil
	}
	if rare {
		err := f.Flush()
		if err != nil {
			panic("rare: " + err.Error())
		}
		return nil
	}
	return f.Flush()
}

func main() {
	st := &State{}
	_ = readManyFields(st, true)
	_ = readWithRecover(st, false)
	_ = lazyWithTailAndRarePanic(st, nil, true, false, false)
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
	preIR := lpkg.String()
	extractBody := func(ir, sig string) string {
		idx := strings.Index(ir, sig)
		if idx < 0 {
			t.Fatalf("missing function %s", sig)
		}
		rest := ir[idx:]
		end := strings.Index(rest, "\n}\n")
		if end < 0 {
			return rest
		}
		return rest[:end+3]
	}

	// readManyFields dereferences s 5 times across entry and dominated branch,
	// so dominated nil-check dedup must reduce AssertNilDeref to exactly 1.
	rmBody := extractBody(preIR, `define i64 @main.readManyFields(`)
	if got := strings.Count(rmBody, `AssertNilDeref`); got != 1 {
		t.Fatalf("readManyFields AssertNilDeref count = %d, want 1:\n%s", got, rmBody)
	}

	// lazyWithTailAndRarePanic must use lazy coroutine entry (corov2.enter) and
	// tail-call f.Flush() on the fast tail-exit path without entering coro.begin.
	lazyBody := extractBody(preIR, `define ptr @"main.lazyWithTailAndRarePanic$async"(`)
	if !strings.Contains(lazyBody, `corov2.enter:`) {
		t.Fatalf("expected lazy coroutine entry in lazyWithTailAndRarePanic:\n%s", lazyBody)
	}
	if !strings.Contains(lazyBody, `%corov2.tail =`) {
		t.Fatalf("expected tail-async call in fast prefix of lazyWithTailAndRarePanic:\n%s", lazyBody)
	}

	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatalf("LowerCoroV2Module failed: %v", err)
	}
}

func TestCoroV2SelectSendAndChainedDeferAllocaInFrame(t *testing.T) {
	const src = `package main

type Box struct{ p *int }

//go:noinline
func use(p *int) { *p++ }

//go:noinline
func selectSendSuspend(ch chan Box, stop chan struct{}, p *int) {
	select {
	case ch <- Box{p: p}:
	case <-stop:
	}
}

//go:noinline
func chainedDefersAcrossSuspend(ch chan int, a, b *int, fail bool) {
	if fail {
		return
	}
	defer use(a)
	defer use(b)
	_ = <-ch
}

func main() {
	x, y := 1, 2
	ch := make(chan Box, 1)
	stop := make(chan struct{})
	selectSendSuspend(ch, stop, &x)
	ich := make(chan int, 2)
	chainedDefersAcrossSuspend(ich, &x, &y, false)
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
		t.Fatalf("LowerCoroV2Module failed: %v", err)
	}
	ir := lpkg.String()

	frameLine := func(fn string) string {
		needle := `%"` + fn + `.Frame" = type`
		idx := strings.Index(ir, needle)
		if idx < 0 {
			t.Fatalf("missing %s in lowered IR:\n%s", needle, ir)
		}
		rest := ir[idx:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[:nl]
		}
		return rest
	}
	rampBody := func(fn string) string {
		needle := `define ptr @"` + fn + `"(`
		idx := strings.Index(ir, needle)
		if idx < 0 {
			t.Fatalf("missing %s in lowered IR", needle)
		}
		rest := ir[idx:]
		end := strings.Index(rest, "\n}\n")
		if end >= 0 {
			rest = rest[:end+3]
		}
		return rest
	}

	selFrame := frameLine("main.selectSendSuspend$async")
	if !strings.Contains(selFrame, "%main.Box") {
		t.Fatalf("corov2.sel.sval (%s) missing from selectSendSuspend$async.Frame: %s", "%main.Box", selFrame)
	}
	if strings.Contains(rampBody("main.selectSendSuspend$async"), "corov2.sel.sval = alloca") {
		t.Fatalf("corov2.sel.sval escaped to native stack in selectSendSuspend$async:\n%s", rampBody("main.selectSendSuspend$async"))
	}

	defFrame := frameLine("main.chainedDefersAcrossSuspend$async")
	if got := strings.Count(defFrame, "{ ptr, i32, ptr }"); got != 2 {
		t.Fatalf("expected both chained defer nodes in chainedDefersAcrossSuspend$async.Frame, got %d: %s", got, defFrame)
	}
	if strings.Contains(rampBody("main.chainedDefersAcrossSuspend$async"), "corov2.defer.node") && strings.Contains(rampBody("main.chainedDefersAcrossSuspend$async"), "= alloca { ptr, i32, ptr }") {
		t.Fatalf("corov2.defer.node escaped to native stack in chainedDefersAcrossSuspend$async:\n%s", rampBody("main.chainedDefersAcrossSuspend$async"))
	}
}

func TestCoroV2OnceDoGuardIndexByteAndMapKeyStack(t *testing.T) {
	// 1. Verify map[any]int lookup uses stack alloca (EntryAllocaT) rather than heap AllocU.
	{
		const src = `package main

//go:noinline
func LookupAny(m map[any]int, k any) int {
	return m[k]
}

func main() {
	_ = LookupAny(map[any]int{1: 2}, 1)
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
			t.Fatalf("LowerCoroV2Module failed: %v", err)
		}
		ir := lpkg.String()
		needle := `define i64 @main.LookupAny(`
		start := strings.Index(ir, needle)
		if start < 0 {
			t.Fatalf("missing %s in lowered IR", needle)
		}
		body := ir[start:]
		if end := strings.Index(body, "\n}\n"); end >= 0 {
			body = body[:end+3]
		}
		if strings.Contains(body, `runtime.AllocU`) {
			t.Fatalf("expected map[any]int key to use stack alloca rather than AllocU:\n%s", body)
		}
		if !strings.Contains(body, `alloca `) {
			t.Fatalf("expected entry-block stack alloca for map[any]int key:\n%s", body)
		}
	}

	// 2. Verify real stdlib bytes.IndexByte lowers internal/bytealg.IndexByte to C memchr,
	//    and net/textproto.canonicalMIMEHeaderKey emits inline acquire load for sync.Once.Do
	//    with SingleCallSyncFastPlan (.susp).
	fset := token.NewFileSet()
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Fset: fset,
		Env:  append(os.Environ(), "CGO_ENABLED=0"),
	}
	loaded, err := packages.Load(cfg, "bytes", "net/textproto")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	ssaProg, ssaPkgs := ssautil.AllPackages(loaded, ssa.SanityCheckFunctions|ssa.InstantiateGenerics)
	ssaProg.Build()
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	for i, pkg := range loaded {
		prog := llssa.NewProgram(nil)
		prog.TypeSizes(types.SizesFor("gc", runtime.GOARCH))
		prog.EnableCoroV2(true)
		prog.SetRuntime(rtPkg)
		lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
			prog, nil, nil, nil, ssaPkgs[i], pkg.Syntax, nil, false,
			cl.Options{CoroV2: true},
		)
		if err != nil {
			prog.Dispose()
			t.Fatal(err)
		}
		if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
			prog.Dispose()
			t.Fatalf("LowerCoroV2Module(%s) failed: %v", pkg.PkgPath, err)
		}
		ir := lpkg.String()
		prog.Dispose()
		switch pkg.PkgPath {
		case "bytes":
			needle := `define i64 @bytes.IndexByte(`
			start := strings.Index(ir, needle)
			if start < 0 {
				t.Fatalf("missing %s in bytes IR", needle)
			}
			body := ir[start:]
			if end := strings.Index(body, "\n}\n"); end >= 0 {
				body = body[:end+3]
			}
			if !strings.Contains(body, `call ptr @memchr(`) {
				t.Fatalf("expected bytes.IndexByte to lower to memchr:\n%s", body)
			}
		case "net/textproto":
			needle := `define ptr @"net/textproto.canonicalMIMEHeaderKey$async"(`
			start := strings.Index(ir, needle)
			if start < 0 {
				t.Fatalf("missing %s in net/textproto IR", needle)
			}
			body := ir[start:]
			if end := strings.Index(body, "\n}\n"); end >= 0 {
				body = body[:end+3]
			}
			if !strings.Contains(body, `load atomic i32, ptr @"net/textproto.commonHeaderOnce" acquire`) {
				t.Fatalf("expected inline acquire load of sync.Once.done in canonicalMIMEHeaderKey$async:\n%s", body)
			}
			if !strings.Contains(ir, `@"net/textproto.canonicalMIMEHeaderKey$async.susp"(`) {
				t.Fatalf("expected canonicalMIMEHeaderKey to use SingleCallSyncFastPlan (.susp)")
			}
		}
	}
}

func TestCoroV2DarwinAmd64DualModeIRAndMachOObject(t *testing.T) {
	const src = `package damd64

var bigNoPtrBuf [4096]byte

func worker(ch chan int, n int) {
	sum := 0
	for i := 0; i < n; i++ {
		sum += i + int(bigNoPtrBuf[i%len(bigNoPtrBuf)])
	}
	ch <- sum
}

func Run(n int) int {
	ch := make(chan int, 1)
	go worker(ch, n)
	return <-ch
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "damd64.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
		Instances:  make(map[*ast.Ident]types.Instance),
	}
	tconf := &types.Config{Importer: importer.Default()}
	tpkg, err := tconf.Check("damd64", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	ssaprog := ssa.NewProgram(fset, 0)
	spkg := ssaprog.CreatePackage(tpkg, []*ast.File{file}, info, true)
	spkg.Build()

	rtPkg, err := importer.Default().Import(llssa.PkgRuntime)
	if err != nil {
		// Fall back to loading runtime via packages loader when default importer lacks it.
		cfg := &packages.Config{
			Mode: packages.NeedName | packages.NeedFiles | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedSyntax | packages.NeedImports | packages.NeedDeps,
			Fset: fset,
		}
		loaded, lerr := packages.Load(cfg, llssa.PkgRuntime)
		if lerr != nil || len(loaded) == 0 || loaded[0].Types == nil {
			t.Fatalf("load runtime package: %v (fallback: %v)", err, lerr)
		}
		rtPkg = loaded[0].Types
	}

	const triple = "x86_64-apple-darwin"
	tgt, err := llvm.GetTargetFromTriple(triple)
	if err != nil {
		t.Skipf("LLVM target %s unavailable: %v", triple, err)
	}

	for _, coroV2 := range []bool{false, true} {
		name := "corov2_off"
		if coroV2 {
			name = "corov2_on"
		}
		t.Run(name, func(t *testing.T) {
			prog := llssa.NewProgram(&llssa.Target{
				GOOS:   "darwin",
				GOARCH: "amd64",
			})
			defer prog.Dispose()
			prog.TypeSizes(types.SizesFor("gc", "amd64"))
			prog.EnableCoroV2(coroV2)
			prog.SetRuntime(func() *types.Package { return rtPkg })

			if prog.CoroV2DarwinNoPtrBSS() {
				t.Fatalf("CoroV2DarwinNoPtrBSS() must be false for darwin/amd64")
			}

			lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(prog, nil, nil, nil, spkg, []*ast.File{file}, nil, false, cl.Options{CoroV2: coroV2})
			if err != nil {
				t.Fatalf("cl.NewPackageEx: %v", err)
			}
			mod := lpkg.Module()
			if coroV2 {
				if err := llssa.LowerCoroV2Module(prog, mod); err != nil {
					t.Fatalf("LowerCoroV2Module: %v", err)
				}
			}
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatalf("VerifyModule: %v", err)
			}
			ir := mod.String()
			if coroV2 {
				if !strings.Contains(ir, `$async.resume"(`) {
					t.Fatalf("expected split $async.resume coroutine function in darwin/amd64 CoroV2 IR:\n%s", ir)
				}
				if strings.Contains(ir, "__llgo_noptrbss") || strings.Contains(ir, "__llgo_noptrdata") {
					t.Fatalf("darwin/arm64-only noptrbss/noptrdata section leaked into darwin/amd64 IR")
				}
			} else if strings.Contains(ir, "$async") {
				t.Fatalf("unexpected $async symbol in CoroV2-off darwin/amd64 IR")
			}

			tm := tgt.CreateTargetMachine(triple, "", "", llvm.CodeGenLevelDefault, llvm.RelocPIC, llvm.CodeModelDefault)
			defer tm.Dispose()
			mod.SetTarget(triple)
			td := tm.CreateTargetData()
			defer td.Dispose()
			mod.SetDataLayout(td.String())
			buf, err := tm.EmitToMemoryBuffer(mod, llvm.ObjectFile)
			if err != nil {
				t.Fatalf("EmitToMemoryBuffer(%s): %v", triple, err)
			}
			defer buf.Dispose()
			obj := buf.Bytes()
			// Mach-O 64-bit magic (0xfeedfacf LE) + CPU_TYPE_X86_64 (0x01000007 LE).
			if len(obj) < 8 || obj[0] != 0xcf || obj[1] != 0xfa || obj[2] != 0xed || obj[3] != 0xfe {
				t.Fatalf("unexpected Mach-O header: %x", obj[:min(8, len(obj))])
			}
			cpuType := uint32(obj[4]) | uint32(obj[5])<<8 | uint32(obj[6])<<16 | uint32(obj[7])<<24
			if cpuType != 0x01000007 {
				t.Fatalf("Mach-O cputype = 0x%x, want 0x01000007 (X86_64)", cpuType)
			}
			t.Logf("darwin/amd64 %s: IR=%dB, Mach-O x86_64 .o=%dB", name, len(ir), len(obj))
		})
	}
}
