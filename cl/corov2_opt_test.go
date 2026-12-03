//go:build !llgo

package cl_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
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

func compileCoroV2OptIR(t *testing.T, pkgPath, src string, coroV2 bool) string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	conf := types.Config{Importer: importer.Default()}
	mode := ssa.SanityCheckFunctions | ssa.InstantiateGenerics
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage(pkgPath, file.Name.Name), []*ast.File{file}, mode)
	if err != nil {
		t.Fatalf("build ssa failed: %v", err)
	}
	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	prog.TypeSizes(types.SizesFor("gc", runtime.GOARCH))
	prog.EnableCoroV2(coroV2)
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatalf("import runtime failed: %v", err)
	}
	prog.SetRuntime(rtPkg)

	lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, ssaPkg, []*ast.File{file}, nil, false,
		cl.Options{CoroV2: coroV2},
	)
	if err != nil {
		t.Fatalf("compile failed (coroV2=%v): %v", coroV2, err)
	}
	if coroV2 {
		if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
			t.Fatalf("LowerCoroV2Module failed: %v", err)
		}
	}
	if err := llvm.VerifyModule(lpkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatalf("VerifyModule failed (coroV2=%v): %v", coroV2, err)
	}
	return lpkg.String()
}

// extractIRDef finds the LLVM IR function definition whose `define ...` header contains needle.
func extractIRDef(t *testing.T, ir, needle string) string {
	t.Helper()
	offset := 0
	for {
		idx := strings.Index(ir[offset:], "\ndefine ")
		var lineStart int
		if idx < 0 {
			if offset == 0 && strings.HasPrefix(ir, "define ") {
				lineStart = 0
			} else {
				t.Fatalf("missing function definition containing %q in IR", needle)
			}
		} else {
			lineStart = offset + idx + 1
		}
		lineEnd := strings.IndexByte(ir[lineStart:], '\n')
		if lineEnd < 0 {
			lineEnd = len(ir) - lineStart
		}
		header := ir[lineStart : lineStart+lineEnd]
		if strings.Contains(header, needle) {
			rest := ir[lineStart:]
			end := strings.Index(rest, "\n}\n")
			if end < 0 {
				return rest
			}
			return rest[:end+3]
		}
		offset = lineStart + lineEnd
		if offset >= len(ir) {
			t.Fatalf("missing function definition containing %q in IR", needle)
		}
	}
}

func irFuncAttrGroup(t *testing.T, ir, def string) string {
	t.Helper()
	firstLine := def
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	m := regexp.MustCompile(`#(\d+)`).FindStringSubmatch(firstLine)
	if len(m) < 2 {
		return ""
	}
	prefix := "attributes #" + m[1] + " = "
	idx := strings.Index(ir, prefix)
	if idx < 0 {
		return ""
	}
	rest := ir[idx:]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		return rest[:nl]
	}
	return rest
}

func TestCoroV2LinkOnceODRLinkage(t *testing.T) {
	const src = `package foo

func Identity[T any](v T) T { return v }

func Use(x int) int { return Identity(x) }
`
	irCoro := compileCoroV2OptIR(t, "foo", src, true)
	fnCoro := extractIRDef(t, irCoro, `@"foo.Identity[int]"(`)
	if !strings.Contains(fnCoro, "define linkonce_odr ") {
		t.Fatalf("expected linkonce_odr linkage in CoroV2 mode, got:\n%s", fnCoro)
	}

	irPlain := compileCoroV2OptIR(t, "foo", src, false)
	fnPlain := extractIRDef(t, irPlain, `@"foo.Identity[int]"(`)
	if !strings.Contains(fnPlain, "define linkonce ") || strings.Contains(fnPlain, "define linkonce_odr ") {
		t.Fatalf("expected plain linkonce linkage in non-CoroV2 mode, got:\n%s", fnPlain)
	}
}

func TestCoroV2StaticConstVarargs(t *testing.T) {
	const src = `package foo

//go:noinline
func readOnly(xs ...int) int {
	if len(xs) == 0 {
		return 0
	}
	return xs[0] + xs[len(xs)-1]
}

//go:noinline
func mutates(xs ...int) int {
	if len(xs) > 0 {
		xs[0] = 99
	}
	return xs[0]
}

func CallConstRO() int {
	return readOnly(1, 2, 3)
}

func CallConstMutated() int {
	return mutates(1, 2, 3)
}

func CallDynamic(x int) int {
	return readOnly(x, 2, 3)
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)

	ro := extractIRDef(t, ir, `@foo.CallConstRO(`)
	if strings.Contains(ro, "AllocU") || strings.Contains(ro, "AllocZ") || strings.Contains(ro, "AllocAtomic") {
		t.Fatalf("expected constant read-only varargs to avoid heap allocation:\n%s", ro)
	}

	mut := extractIRDef(t, ir, `@foo.CallConstMutated(`)
	if !strings.Contains(mut, "Alloc") && !strings.Contains(mut, "alloca ") {
		t.Fatalf("expected mutated varargs slice to materialize a writable backing array:\n%s", mut)
	}
	if strings.Contains(mut, "corov2.constvararg") {
		t.Fatalf("mutated varargs must not reuse a read-only constant global:\n%s", mut)
	}

	dyn := extractIRDef(t, ir, `@foo.CallDynamic(`)
	if strings.Contains(dyn, "corov2.constvararg") {
		t.Fatalf("dynamic varargs must not be promoted to static constant global:\n%s", dyn)
	}
}

func TestCoroV2SingleAllocCtorInline(t *testing.T) {
	const src = `package foo

type Box struct {
	A int
	B int
	C string
}

func NewBox(a int, c string) *Box {
	return &Box{A: a, C: c}
}

func SumNoEscape(a int) int {
	b := NewBox(a, "ok")
	b.B += a
	return b.A + b.B + len(b.C)
}

func SumNoEscapeLoop(n int) int {
	total := 0
	for i := 0; i < n; i++ {
		b := NewBox(i, "ok")
		b.B += i
		total += b.A + b.B + len(b.C)
	}
	return total
}

func ReturnEscapes(a int) *Box {
	return NewBox(a, "esc")
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)

	noEsc := extractIRDef(t, ir, `@foo.SumNoEscape(`)
	if strings.Contains(noEsc, "@foo.NewBox(") {
		t.Fatalf("expected non-escaping single-alloc ctor to be inlined into stack slot:\n%s", noEsc)
	}
	if strings.Contains(noEsc, "AllocU") || strings.Contains(noEsc, "AllocZ") || strings.Contains(noEsc, "AllocAtomic") {
		t.Fatalf("expected non-escaping single-alloc ctor to avoid heap allocation:\n%s", noEsc)
	}

	loopFn := extractIRDef(t, ir, `@"foo.SumNoEscapeLoop$async"(`)
	if strings.Contains(loopFn, "@foo.NewBox(") {
		t.Fatalf("expected non-escaping single-alloc ctor in loop to be inlined into local slot:\n%s", loopFn)
	}

	esc := extractIRDef(t, ir, `@foo.ReturnEscapes(`)
	if !strings.Contains(esc, "@foo.NewBox(") && !strings.Contains(esc, "Alloc") {
		t.Fatalf("escaping ctor return must remain heap-allocated:\n%s", esc)
	}
}

func TestCoroV2DeferSkipRecoverArm(t *testing.T) {
	const src = `package foo

var sink int

//go:noinline
func plainCleanup(x int) { sink += x }

//go:noinline
func asyncCleanup(ch chan int) { ch <- 1 }

//go:noinline
func asyncRecover(ch chan int) {
	ch <- 1
	_ = recover()
}

func deferPlain(ch chan int) {
	defer plainCleanup(1)
	ch <- 2
}

func deferStaticAsyncNoRecover(ch chan int) {
	defer asyncCleanup(ch)
	ch <- 2
}

func deferStaticAsyncWithRecover(ch chan int) {
	defer asyncRecover(ch)
	ch <- 2
}

func deferDynamic(ch chan int, fn func()) {
	defer fn()
	ch <- 2
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)

	if body := extractIRDef(t, ir, `@"foo.deferPlain$async"(`); strings.Contains(body, "__llgo_coro_arm_recover") {
		t.Fatalf("plain defer must not arm recover:\n%s", body)
	}
	asyncBody := extractIRDef(t, ir, `@"foo.deferStaticAsyncNoRecover$async"(`)
	asyncRes := extractIRDef(t, ir, `@"foo.deferStaticAsyncNoRecover$async.resume"(`)
	if !strings.Contains(asyncBody, "arm_recover") && !strings.Contains(asyncRes, "arm_recover") &&
		!strings.Contains(asyncBody, "bind_recover") && !strings.Contains(asyncRes, "bind_recover") {
		t.Fatalf("async defer must keep recover arming to suspend g.Panicking during defer unwind:\n%s\n%s", asyncBody, asyncRes)
	}
	recBody := extractIRDef(t, ir, `@"foo.deferStaticAsyncWithRecover$async"(`)
	recRes := extractIRDef(t, ir, `@"foo.deferStaticAsyncWithRecover$async.resume"(`)
	if !strings.Contains(recBody, "arm_recover") && !strings.Contains(recRes, "arm_recover") &&
		!strings.Contains(recBody, "bind_recover") && !strings.Contains(recRes, "bind_recover") {
		t.Fatalf("recovering async defer must keep recover arming:\n%s\n%s", recBody, recRes)
	}
	dynBody := extractIRDef(t, ir, `@"foo.deferDynamic$async"(`)
	dynRes := extractIRDef(t, ir, `@"foo.deferDynamic$async.resume"(`)
	if !strings.Contains(dynBody, "arm_recover") && !strings.Contains(dynRes, "arm_recover") &&
		!strings.Contains(dynBody, "bind_recover") && !strings.Contains(dynRes, "bind_recover") {
		t.Fatalf("dynamic defer must keep recover arming:\n%s\n%s", dynBody, dynRes)
	}
}

func TestCoroV2HeaderPreemptMerge(t *testing.T) {
	const src = `package foo

func multiBackedge(ch chan int, xs []int) int {
	sum := 0
	for i := 0; i < len(xs); i++ {
		v := xs[i]
		if v == 0 {
			continue
		}
		if v < 0 {
			sum -= v
			continue
		}
		if v == 42 {
			ch <- sum
		}
		sum += v
	}
	return sum
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)
	entry := extractIRDef(t, ir, `@"foo.multiBackedge$async"(`)
	if polls := strings.Count(entry, "__llgo_coro_poll_fair_root"); polls > 1 {
		t.Fatalf("expected merged loop header preemption poll (<=1), got %d:\n%s", polls, entry)
	}
}

func TestCoroV2MutexLockUnlockGuardAndOnceDo(t *testing.T) {
	dir := t.TempDir()
	const modSrc = "module example.com/mutexopt\n\ngo 1.24\n"
	const goSrc = `package mutexopt

import "sync"

type State struct {
	mu   sync.Mutex
	rw   sync.RWMutex
	once sync.Once
	v    int
}

func (s *State) IncMutex() {
	s.mu.Lock()
	s.v++
	s.mu.Unlock()
}

func (s *State) IncRWMutex() {
	s.rw.Lock()
	s.v++
	s.rw.Unlock()
}

func (s *State) InitOnce(x int) int {
	s.once.Do(func() { s.v = x })
	return s.v
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(modSrc), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(goSrc), 0644); err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	cfg := &packages.Config{
		Mode: packages.LoadAllSyntax,
		Dir:  dir,
		Fset: fset,
		Env:  append(os.Environ(), "CGO_ENABLED=0"),
	}
	loaded, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	ssaProg, ssaPkgs := ssautil.AllPackages(loaded, ssa.SanityCheckFunctions|ssa.InstantiateGenerics)
	ssaProg.Build()
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatal(err)
	}
	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	prog.TypeSizes(types.SizesFor("gc", runtime.GOARCH))
	prog.EnableCoroV2(true)
	prog.SetRuntime(rtPkg)
	lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, ssaPkgs[0], loaded[0].Syntax, nil, false,
		cl.Options{CoroV2: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := llssa.LowerCoroV2Module(prog, lpkg.Module()); err != nil {
		t.Fatal(err)
	}
	if err := llvm.VerifyModule(lpkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	ir := lpkg.String()

	muFn := extractIRDef(t, ir, `(*State).IncMutex$async"(`)
	if !strings.Contains(muFn, "cmpxchg ") {
		t.Fatalf("expected inline cmpxchg fast-path for sync.Mutex.Lock/Unlock:\n%s", muFn)
	}

	rwFn := extractIRDef(t, ir, `(*State).IncRWMutex$async"(`)
	if strings.Contains(rwFn, "cmpxchg ") {
		t.Fatalf("sync.RWMutex must not be rewritten with sync.Mutex inline cmpxchg:\n%s", rwFn)
	}

	onceFn := extractIRDef(t, ir, `(*State).InitOnce$async"(`)
	if !strings.Contains(onceFn, "load atomic i32") {
		t.Fatalf("expected inline atomic load guard for sync.Once.Do:\n%s", onceFn)
	}
}

func TestCoroV2PlainInlineLevelsAndKeepAlive(t *testing.T) {
	const src = `package foo

import "runtime"

func TinyAdd(a, b int) int {
	return a + b + 1
}

func KeepPtr(p *int) int {
	v := *p
	runtime.KeepAlive(p)
	return v
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)

	tiny := extractIRDef(t, ir, `@foo.TinyAdd(`)
	attrs := irFuncAttrGroup(t, ir, tiny)
	if !strings.Contains(attrs, "alwaysinline") {
		t.Fatalf("expected tiny acyclic Plain function to get alwaysinline attribute, got %q:\n%s", attrs, tiny)
	}

	ka := extractIRDef(t, ir, `@foo.KeepPtr(`)
	if strings.Contains(ka, "@runtime.KeepAlive(") {
		t.Fatalf("expected runtime.KeepAlive to lower to inline asm sideeffect:\n%s", ka)
	}
	if !strings.Contains(ka, "asm sideeffect") {
		t.Fatalf("expected inline asm sideeffect in KeepPtr:\n%s", ka)
	}
}

func TestCoroV2ReadonlyCaptureLoopSafety(t *testing.T) {
	const src = `package foo

//go:noinline
func sink(f func() int) int { return f() }

func LoopLocalReadonly(n int) int {
	total := 0
	for i := 0; i < n; i++ {
		v := i * 3
		total += sink(func() int { return v })
	}
	return total
}

func OuterMutatedInLoop(n int) []func() int {
	out := make([]func() int, 0, n)
	x := 0
	for i := 0; i < n; i++ {
		x += i
		out = append(out, func() int { return x })
	}
	return out
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)

	local := extractIRDef(t, ir, `@"foo.LoopLocalReadonly$async"(`)
	if strings.Contains(local, "AllocZ") || strings.Contains(local, "AllocAtomicZ") {
		t.Fatalf("expected loop-local readonly capture to pack without separate var box:\n%s", local)
	}

	outer := extractIRDef(t, ir, `@"foo.OuterMutatedInLoop$async"(`)
	if !strings.Contains(outer, "AllocZ") && !strings.Contains(outer, "AllocAtomicZ") {
		t.Fatalf("outer variable mutated across loop iterations must keep a shared heap box:\n%s", outer)
	}
}

func TestCoroV2LazyAndOSRFuncValuePhiCoercion(t *testing.T) {
	// Mirrors go/build/constraint.minVersion: a Phi merging two bare *ssa.Function
	// values across fast->slow lazy/OSR boundaries must coerce each bare function
	// pointer into a Go closure pair {ptr, ptr} via CheckExpr.
	const src = `package foo

//go:noinline
func fnA(ch chan int, x int) int {
	ch <- x
	return x + 1
}

//go:noinline
func fnB(ch chan int, x int) int {
	ch <- x
	return x + 2
}

func PickAndCall(ch chan int, mode int, x int) int {
	if mode == 0 {
		return x
	}
	var f func(chan int, int) int
	if mode == 1 {
		f = fnA
	} else {
		f = fnB
	}
	return f(ch, x)
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)
	if !strings.Contains(ir, "foo.PickAndCall$async") {
		t.Fatalf("missing PickAndCall$async in IR")
	}
}

func TestCoroV2MultiCallAndClosureOSR(t *testing.T) {
	const src = `package v2

type buf struct {
	data []byte
	flag bool
}

var sinkCh chan int

//go:noinline
func getBuf(wait bool) *buf {
	if wait {
		<-sinkCh
	}
	return &buf{data: []byte("ok")}
}

//go:noinline
func putBuf(b *buf) {
	b.flag = false
}

//go:noinline
func encodeStep(b *buf, wait bool) error {
	if wait {
		<-sinkCh
	}
	return nil
}

//go:noinline
func lookupFn(wait bool) func(*buf, bool) error {
	if wait {
		<-sinkCh
	}
	return encodeStep
}

//go:noinline
func transformErr(e error) error {
	<-sinkCh
	return e
}

// MultiCallWithPlainDefer mirrors encoding/json/v2.Marshal: two sync calls in
// Blocks[0] straddling a Plain defer, named return slots, and a cold slowEntry.
func MultiCallWithPlainDefer(wait bool) (out []byte, err error) {
	b := getBuf(wait)
	defer putBuf(b)
	b.flag = true
	err = encodeStep(b, wait)
	if err != nil && b.flag {
		return nil, transformErr(err)
	}
	return append([]byte(nil), b.data...), err
}

// MultiCallWithClosure mirrors encoding/json/v2.marshalEncode: a direct lookup
// sync call followed by a closure sync call with a Phi merge.
func MultiCallWithClosure(b *buf, override func(*buf, bool) error, wait bool) error {
	if b == nil {
		return nil
	}
	fn := lookupFn(wait)
	if override != nil {
		fn = override
	}
	if err := fn(b, wait); err != nil {
		return transformErr(err)
	}
	return nil
}

// ClosureFreeVarDominance exercises a closure with FreeVars and an OSR syncCall
// to verify closure env loads are materialized in Blocks[0] before cold susp blocks.
func ClosureFreeVarDominance(a, b int) func(bool) int {
	return func(wait bool) int {
		x := getBuf(wait)
		if x == nil {
			<-sinkCh
			return a + b
		}
		return a + len(x.data) + b
	}
}
`
	ir := compileCoroV2OptIR(t, "encoding/json/v2", src, true)

	for _, name := range []string{
		"encoding/json/v2.MultiCallWithPlainDefer$async",
		"encoding/json/v2.MultiCallWithClosure$async",
	} {
		fast := extractIRDef(t, ir, `@"`+name+`"(`)
		if strings.Contains(fast, "@llvm.coro.begin") {
			t.Fatalf("%s fast wrapper should not eagerly allocate coroutine frame:\n%s", name, fast)
		}
		if !strings.Contains(ir, `@"`+name+`.osr"(`) {
			t.Fatalf("expected OSR companion %s.osr in IR", name)
		}
	}
	deferFast := extractIRDef(t, ir, `@"encoding/json/v2.MultiCallWithPlainDefer$async"(`)
	if !strings.Contains(deferFast, "corov2.osr.lpad.defer") || !strings.Contains(deferFast, "corov2.osr.dact") {
		t.Fatalf("MultiCallWithPlainDefer fast wrapper missing osrDeferActive landingpad cleanup:\n%s", deferFast)
	}
}

func TestCoroV2NonStdlibAcyclicMultiCallOSR(t *testing.T) {
	const src = `package userapp

var ch chan int

//go:noinline
func writePart(wait bool, v int) error {
	if wait {
		<-ch
	}
	if v < 0 {
		return nil
	}
	return nil
}

//go:noinline
func flushPart(wait bool) error {
	if wait {
		<-ch
	}
	return nil
}

// AcyclicMultiCall has 2 acyclic direct sync calls + tail call: must get .osr
// even in a non-stdlib user package.
func AcyclicMultiCall(wait bool, a, b int) error {
	if err := writePart(wait, a); err != nil {
		return err
	}
	if err := writePart(wait, b); err != nil {
		return err
	}
	return flushPart(wait)
}

// SingleCallOnly has only 1 sync call (+ tail call) and must NOT emit .osr in
// non-stdlib packages.
func SingleCallOnly(wait bool, a int) error {
	if err := writePart(wait, a); err != nil {
		return err
	}
	return flushPart(wait)
}

// LoopMultiCall has a loop and must NOT emit .osr in non-stdlib packages.
func LoopMultiCall(wait bool, n int) error {
	for i := 0; i < n; i++ {
		if err := writePart(wait, i); err != nil {
			return err
		}
	}
	return flushPart(wait)
}
`
	ir := compileCoroV2OptIR(t, "userapp", src, true)

	fast := extractIRDef(t, ir, `@"userapp.AcyclicMultiCall$async"(`)
	if strings.Contains(fast, "@llvm.coro.begin") {
		t.Fatalf("userapp.AcyclicMultiCall$async should use OSR fast wrapper, not eager coroutine:\n%s", fast)
	}
	if !strings.Contains(ir, `@"userapp.AcyclicMultiCall$async.osr"(`) {
		t.Fatalf("expected OSR companion userapp.AcyclicMultiCall$async.osr in IR; got fast:\n%s", fast)
	}
	if strings.Contains(ir, `@"userapp.SingleCallOnly$async.osr"(`) {
		t.Fatalf("unexpected OSR companion for single-call non-stdlib function SingleCallOnly")
	}
	if strings.Contains(ir, `@"userapp.LoopMultiCall$async.osr"(`) {
		t.Fatalf("unexpected OSR companion for loop non-stdlib function LoopMultiCall")
	}
}

func TestCoroV2FaceConcreteEqualAndNoPtrDataIR(t *testing.T) {
	const src = `package foo

type myErrno uintptr

func (e myErrno) Error() string { return "e" }

type myPtrErr struct{ code int }

func (e *myPtrErr) Error() string { return "p" }

var noPtrInitTable = [64]uint32{1, 2, 3, 4}
var ptrInitTable = [2]*int{nil, nil}

func ReadInitTables(i int) (uint32, *int) {
	return noPtrInitTable[i&63], ptrInitTable[i&1]
}

func IsEINTR(err error) bool {
	return err == myErrno(4)
}

func IsNotEAGAIN(err error) bool {
	return err != myErrno(35)
}

func IsPtrErr(err error, target *myPtrErr) bool {
	return err == target
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)

	for _, sym := range []string{`@foo.IsEINTR(`, `@foo.IsNotEAGAIN(`, `@foo.IsPtrErr(`} {
		fnIR := extractIRDef(t, ir, sym)
		if strings.Contains(fnIR, "NewItab") {
			t.Fatalf("%s should not materialize an itab for concrete scalar/pointer interface equality:\n%s", sym, fnIR)
		}
		if strings.Contains(fnIR, "EfaceEqual") {
			t.Fatalf("%s should not fall back to runtime.EfaceEqual:\n%s", sym, fnIR)
		}
	}

	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		wantSec := `section "` + llssa.CoroV2DarwinNoPtrDataSection + `"`
		for _, line := range strings.Split(ir, "\n") {
			if strings.HasPrefix(line, `@foo.noPtrInitTable =`) && !strings.Contains(line, wantSec) {
				t.Fatalf("expected @foo.noPtrInitTable in %s, got:\n%s", wantSec, line)
			}
			if strings.HasPrefix(line, `@foo.ptrInitTable =`) && strings.Contains(line, wantSec) {
				t.Fatalf("@foo.ptrInitTable contains pointers and must not land in %s:\n%s", wantSec, line)
			}
		}
	}
}

func TestCoroV2ColdSectionNoInvokeAndStringIterASCIIIR(t *testing.T) {
	const src = `package foo

type Box struct{ v int }

//go:noinline
func (b *Box) init(x int) int {
	b.v = x
	return b.v
}

var pkgInitCount int

func init() {
	pkgInitCount = 42
}

//go:noinline
func asyncHelper(ch chan int) int {
	return <-ch
}

func MultiStepWithDefer(ch chan int, m map[string]int, s string) (out int) {
	defer func() {
		if r := recover(); r != nil {
			out = -1
		}
	}()
	v := m[s]
	for k, mv := range m {
		if k == s {
			v += mv
		}
	}
	for i, r := range s {
		v += i + int(r)
	}
	a := asyncHelper(ch)
	b := asyncHelper(ch)
	var bx Box
	return v + a + b + bx.init(a)
}
`
	ir := compileCoroV2OptIR(t, "foo", src, true)

	// 1. Cold section placement on Darwin/Linux, with cold attr only on .destroy.
	var wantTextCold, wantConstCold string
	switch runtime.GOOS {
	case "darwin":
		wantTextCold = `section "__TEXT,__text_cold,regular,pure_instructions"`
		wantConstCold = `section "__TEXT,__const_cold"`
	case "linux":
		wantTextCold = `section ".text.cold"`
		wantConstCold = `section ".rodata.cold"`
	}
	if wantTextCold != "" {
		destroyDef := extractIRDef(t, ir, `@"foo.MultiStepWithDefer$async.destroy"(`)
		if !strings.Contains(strings.SplitN(destroyDef, "\n", 2)[0], wantTextCold) {
			t.Fatalf("expected .destroy in %s:\n%s", wantTextCold, destroyDef)
		}
		if !strings.Contains(irFuncAttrGroup(t, ir, destroyDef), "cold") {
			t.Fatalf("expected .destroy to carry LLVM cold attribute:\n%s", destroyDef)
		}
		pkgInitDef := extractIRDef(t, ir, `@foo.init(`)
		if !strings.Contains(strings.SplitN(pkgInitDef, "\n", 2)[0], wantTextCold) {
			t.Fatalf("expected package foo.init in %s:\n%s", wantTextCold, pkgInitDef)
		}
		methodInitDef := extractIRDef(t, ir, `@"foo.(*Box).init"(`)
		if strings.Contains(strings.SplitN(methodInitDef, "\n", 2)[0], wantTextCold) {
			t.Fatalf("struct method (*Box).init must NOT be placed in cold text section:\n%s", methodInitDef)
		}
		if !strings.Contains(ir, wantConstCold) {
			t.Fatalf("expected .corov2.str globals in %s", wantConstCold)
		}
		if strings.Contains(ir, `@"foo.MultiStepWithDefer$async.osr"(`) {
			osrDef := extractIRDef(t, ir, `@"foo.MultiStepWithDefer$async.osr"(`)
			if strings.Contains(strings.SplitN(osrDef, "\n", 2)[0], wantTextCold) {
				t.Fatalf(".osr must remain in hot text section alongside $async parent (not %s):\n%s", wantTextCold, osrDef)
			}
			if strings.Contains(irFuncAttrGroup(t, ir, osrDef), "cold") {
				t.Fatalf(".osr must NOT carry LLVM cold attribute:\n%s", osrDef)
			}
		}
	}

	// 2. Non-panicking runtime helpers must emit plain call, never invoke.
	asyncDef := extractIRDef(t, ir, `@"foo.MultiStepWithDefer$async"(`)
	for _, helper := range []string{"MapIterNext", "MapAccess1FastStr", "StringIterNext", "StringEqual", "InitStringIter", "InitMapIter"} {
		for _, line := range strings.Split(asyncDef, "\n") {
			if strings.Contains(line, helper) && strings.Contains(line, "invoke ") {
				t.Fatalf("non-panicking helper %s must not use invoke in $async:\n%s", helper, line)
			}
		}
	}

	// 3. CoroV2 range string must inline the ASCII (< 0x80) fast path.
	if !strings.Contains(asyncDef, "icmp ult i8 ") && !strings.Contains(asyncDef, "icmp sgt i8 ") {
		t.Fatalf("expected inline ASCII check in MultiStepWithDefer$async:\n%s", asyncDef)
	}
}

func TestCoroV2PollWaitStartStaysInOSRAndPollSuspendInlines(t *testing.T) {
	const src = `package poll

//go:noinline
func runtime_corov2_nonblockRead(fd int) (int, uintptr) {
	if fd < 0 {
		return 0, 35
	}
	return fd, 0
}

//go:noinline
func runtime_corov2_pollWaitStart(ctx uintptr, mode int) (int, bool) {
	return int(ctx) + mode, ctx != 0
}

//go:noinline
func runtime_corov2_pollWaitErr(ctx uintptr, mode int) int {
	return int(ctx) - mode
}

func runtime_corov2_pollSuspend() {}

func FastRead(fd int, ctx uintptr) (int, int) {
	for {
		n, errno := runtime_corov2_nonblockRead(fd)
		if errno == 0 {
			return n, 0
		}
		if errno == 35 {
			res, needPark := runtime_corov2_pollWaitStart(ctx, 'r')
			if needPark {
				runtime_corov2_pollSuspend()
				res = runtime_corov2_pollWaitErr(ctx, 'r')
			}
			if res == 0 {
				continue
			}
			return 0, res
		}
		return 0, int(errno)
	}
}
`
	ir := compileCoroV2OptIR(t, "internal/poll", src, true)
	fast := extractIRDef(t, ir, `@"internal/poll.FastRead$async"(`)
	osr := extractIRDef(t, ir, `@"internal/poll.FastRead$async.osr"(`)
	if strings.Contains(fast, "@llvm.coro.begin") {
		t.Fatalf("FastRead$async should remain an OSR fast wrapper:\n%s", fast)
	}
	if strings.Contains(fast, "runtime_corov2_pollWaitStart") {
		t.Fatalf("FastRead$async must NOT call runtime_corov2_pollWaitStart before entering .osr (would race with slowPreemptBlk):\n%s", fast)
	}
	if !strings.Contains(osr, "runtime_corov2_pollWaitStart") {
		t.Fatalf("FastRead$async.osr must call runtime_corov2_pollWaitStart inside coroutine body:\n%s", osr)
	}
	if strings.Contains(osr, "runtime_corov2_pollSuspend") {
		t.Fatalf("runtime_corov2_pollSuspend must be lowered inline to llvm.coro.suspend, not called:\n%s", osr)
	}
}

func TestCoroV2OSRReuseCallerSlotBoundedLoopAndMakeClosure(t *testing.T) {
	const jsonSrc = `package v2

var ch chan int

//go:noinline
func subErr(wait bool, x int) error {
	if wait {
		<-ch
	}
	if x < 0 {
		return nil
	}
	return nil
}

// SixSyncCalls models encoding/json/v2.marshalEncode with 6 acyclic sync calls
// returning error (same return size/align as caller): all 6 must fit in the
// OSR fast wrapper and reuse caller's $res slot without bumping SlabEnd.
func SixSyncCalls(wait bool, mode int) error {
	if mode == 1 {
		if err := subErr(wait, 1); err != nil {
			return err
		}
	}
	if mode == 2 {
		if err := subErr(wait, 2); err != nil {
			return err
		}
	}
	if mode == 3 {
		if err := subErr(wait, 3); err != nil {
			return err
		}
	}
	if mode == 4 {
		if err := subErr(wait, 4); err != nil {
			return err
		}
	}
	if mode == 5 {
		if err := subErr(wait, 5); err != nil {
			return err
		}
	}
	if err := subErr(wait, 6); err != nil {
		return err
	}
	return nil
}

// MultiContinueStructLoop models makeStructArshaler in a bounded stdlib package:
// multi-backedge loop header must NOT emit __llgo_coro_poll_fair_root.
func MultiContinueStructLoop(wait bool, xs []int) error {
	for _, x := range xs {
		if x == 0 {
			continue
		}
		if x == 1 {
			continue
		}
		if err := subErr(wait, x); err != nil {
			return err
		}
	}
	return nil
}
`
	jsonIR := compileCoroV2OptIR(t, "encoding/json/v2", jsonSrc, true)
	fast := extractIRDef(t, jsonIR, `@"encoding/json/v2.SixSyncCalls$async"(`)
	osrResume := extractIRDef(t, jsonIR, `@"encoding/json/v2.SixSyncCalls$async.osr.resume"(`)
	if strings.Contains(fast, "@llvm.coro.begin") {
		t.Fatalf("SixSyncCalls$async must use OSR fast wrapper:\n%s", fast)
	}
	if calls := strings.Count(fast, `@"encoding/json/v2.subErr$async"(`); calls < 6 {
		t.Fatalf("expected all 6 sync calls in SixSyncCalls$async fast wrapper, got %d:\n%s", calls, fast)
	}
	if strings.Contains(fast, "corov2.osrf.bump_fast") {
		t.Fatalf("SixSyncCalls$async should reuse caller $res slot instead of bumping SlabCur:\n%s", fast)
	}
	if !strings.Contains(osrResume, "corov2.osr.zero_slot.") {
		t.Fatalf("SixSyncCalls$async.osr.resume should guard slab temp zeroing on null $res:\n%s", osrResume)
	}

	loopIR := extractIRDef(t, jsonIR, `@"encoding/json/v2.MultiContinueStructLoop$async"(`)
	if strings.Contains(loopIR, "__llgo_coro_poll_fair_root") {
		t.Fatalf("bounded stdlib loop must not emit header __llgo_coro_poll_fair_root:\n%s", loopIR)
	}

	const ctxSrc = `package context

var ch chan int

type box struct{ x int }

//go:noinline
func (b *box) unlock() { b.x = 0 }

//go:noinline
func propagate(wait bool, b *box) {
	if wait {
		<-ch
	}
	b.x++
}

// WithClosureAndDefer models context.WithDeadlineCause: plain defer +
// MakeClosure + async call must use an OSR fast wrapper.
func WithClosureAndDefer(wait bool, b *box) func() {
	propagate(wait, b)
	b.x = 1
	defer b.unlock()
	return func() { b.x = 2 }
}
`
	ctxIR := compileCoroV2OptIR(t, "context", ctxSrc, true)
	ctxFast := extractIRDef(t, ctxIR, `@"context.WithClosureAndDefer$async"(`)
	if strings.Contains(ctxFast, "@llvm.coro.begin") {
		t.Fatalf("WithClosureAndDefer$async should use OSR fast wrapper:\n%s", ctxFast)
	}
	if !strings.Contains(ctxIR, `@"context.WithClosureAndDefer$async.osr"(`) {
		t.Fatalf("expected context.WithClosureAndDefer$async.osr in IR")
	}
	if strings.Contains(ctxFast, "runtime.AllocZ") {
		t.Fatalf("WithClosureAndDefer$async must pack readonly closure captures without heap AllocZ:\n%s", ctxFast)
	}
}

func TestCoroV2OSRReadonlyClosureCaptureNoAlloc(t *testing.T) {
	const src = `package context

var ch chan int

type timerCtx struct {
	x int
}

//go:noinline
func (c *timerCtx) cancel(err error) {
	if err != nil {
		c.x = -1
	} else {
		c.x = 1
	}
}

//go:noinline
func (c *timerCtx) unlock() { c.x++ }

//go:noinline
func propagateCancel(wait bool, c *timerCtx) {
	if wait {
		<-ch
	}
	c.x++
}

// WithDeadlineModel models context.WithDeadlineCause: two read-only captured
// locals (c and cause) live across an OSR exit and bound into a returned
// closure alongside a plain defer. Neither captured cell should trigger a heap
// AllocZ in the fast wrapper or the OSR slow path (only the packed closure env
// AllocU should remain).
func WithDeadlineModel(wait bool, c *timerCtx, cause error) func() {
	propagateCancel(wait, c)
	defer c.unlock()
	return func() {
		c.cancel(cause)
	}
}
`
	ir := compileCoroV2OptIR(t, "context", src, true)
	fast := extractIRDef(t, ir, `@"context.WithDeadlineModel$async"(`)
	slow := extractIRDef(t, ir, `@"context.WithDeadlineModel$async.osr"(`)
	if strings.Contains(fast, "@llvm.coro.begin") {
		t.Fatalf("WithDeadlineModel$async must use OSR fast wrapper:\n%s", fast)
	}
	if !strings.Contains(fast, "%corov2.osr.ca0 = alloca") || !strings.Contains(fast, "%corov2.osr.ca1 = alloca") {
		t.Fatalf("WithDeadlineModel$async should promote both readonly captured cells to OSR copy allocas:\n%s", fast)
	}
	if strings.Contains(fast, "runtime.AllocZ") {
		t.Fatalf("WithDeadlineModel$async must not heap-allocate readonly captured cells:\n%s", fast)
	}
	if strings.Contains(slow, "runtime.AllocZ") {
		t.Fatalf("WithDeadlineModel$async.osr must reuse copied readonly captured slots without heap AllocZ:\n%s", slow)
	}
}
