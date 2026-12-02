package corov2

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func buildTestSSAPkg(t *testing.T, src string) *ssa.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage("example.com/p", "p"), []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatalf("build SSA: %v", err)
	}
	return pkg
}

func TestAnalyzerMaySuspendClassification(t *testing.T) {
	const src = `package p

type Adder interface {
	Add(int) int
}

func pureLeaf(a, b int) int {
	return a + b
}

func sliceBoundsMayPanicButPlain(s []int, i int) int {
	return s[i] + pureLeaf(i, 1)
}

func spawnsGoroutineButPlain(ch chan int) {
	go sendToChan(ch, 42)
}

func sendToChan(ch chan int, v int) {
	ch <- v
}

func recvFromChan(ch chan int) int {
	return <-ch
}

func selectChan(a, b chan int) int {
	select {
	case v := <-a:
		return v
	case b <- 1:
		return 0
	default:
		return -1
	}
}

func hasLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

//llgo:nosuspend
func noSuspendLoop(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

func callsIndirect(fn func(int) int, x int) int {
	return fn(x)
}

func callsIface(a Adder, x int) int {
	return a.Add(x)
}

func hasDefer(x int) int {
	defer pureLeaf(x, 1)
	return x + 1
}

func transitiveCaller(ch chan int) int {
	return recvFromChan(ch) + pureLeaf(1, 2)
}

func selfRec(n int) int {
	if n <= 0 {
		return 0
	}
	return 1 + selfRec(n-1)
}

func mutualA(n int) int {
	if n <= 0 {
		return 0
	}
	return mutualB(n - 1)
}

func mutualB(n int) int {
	if n <= 0 {
		return 0
	}
	return mutualA(n - 1)
}
`
	pkg := buildTestSSAPkg(t, src)
	an := NewAnalyzer()

	cases := []struct {
		name string
		want bool
	}{
		{"pureLeaf", false},
		{"sliceBoundsMayPanicButPlain", false},
		{"spawnsGoroutineButPlain", false},
		{"sendToChan", true},
		{"recvFromChan", true},
		{"selectChan", true},
		{"hasLoop", true},
		{"noSuspendLoop", false},
		{"callsIndirect", true},
		{"callsIface", true},
		{"hasDefer", true},
		{"transitiveCaller", true},
		{"selfRec", true},
		{"mutualA", true},
		{"mutualB", true},
	}

	for _, tc := range cases {
		fn := pkg.Func(tc.name)
		if fn == nil {
			t.Fatalf("missing SSA func %q", tc.name)
		}
		got := an.MaySuspend(fn)
		if got != tc.want {
			t.Errorf("MaySuspend(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func buildNamedTestSSAPkg(t *testing.T, pkgPath, pkgName, src string) *ssa.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, pkgName+".go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage(pkgPath, pkgName), []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatalf("build SSA: %v", err)
	}
	return pkg
}

func TestAnalyzerMaySuspendWithStaticParams(t *testing.T) {
	const pollSrc = `package poll

func plainRead(fd int, p []byte) (int, int) {
	if len(p) == 0 {
		return 0, 0
	}
	return fd + len(p), 0
}

func plainReadDirent(fd int, p []byte) (int, int) {
	return fd + len(p) + 1, 0
}

func asyncTarget(fd int, p []byte) (int, int) {
	ch := make(chan int, 1)
	ch <- fd
	return <-ch, len(p)
}

func ignoringEINTRIO(fn func(fd int, p []byte) (int, int), fd int, p []byte) (int, int) {
	for {
		n, err := fn(fd, p)
		if err != 4 {
			return n, err
		}
	}
}

func withNilCheck(fn func(fd int, p []byte) (int, int), fd int, p []byte) (int, int) {
	if fn == nil {
		return 0, -1
	}
	return fn(fd, p)
}

func withDefer(fn func(fd int, p []byte) (int, int), fd int, p []byte) (int, int) {
	defer plainRead(fd, p)
	return fn(fd, p)
}
`
	pollPkg := buildNamedTestSSAPkg(t, "internal/poll", "poll", pollSrc)
	an := NewAnalyzer()

	helper := pollPkg.Func("ignoringEINTRIO")
	if !an.MaySuspend(helper) {
		t.Fatalf("expected unspecialized ignoringEINTRIO to be Async")
	}
	// Static Plain targets (including ReadDirent, as on Unix and js/wasm) specialize to Plain.
	for _, targetName := range []string{"plainRead", "plainReadDirent"} {
		target := pollPkg.Func(targetName)
		if an.MaySuspendWithStaticParams(helper, map[*ssa.Parameter]*ssa.Function{helper.Params[0]: target}) {
			t.Fatalf("expected ignoringEINTRIO specialized with %s to be Plain", targetName)
		}
	}
	// Async target MUST stay Async.
	if !an.MaySuspendWithStaticParams(helper, map[*ssa.Parameter]*ssa.Function{helper.Params[0]: pollPkg.Func("asyncTarget")}) {
		t.Fatalf("expected ignoringEINTRIO with asyncTarget to remain Async")
	}
	// Param used outside direct call (nil check) MUST be rejected.
	nilChk := pollPkg.Func("withNilCheck")
	if !an.MaySuspendWithStaticParams(nilChk, map[*ssa.Parameter]*ssa.Function{nilChk.Params[0]: pollPkg.Func("plainRead")}) {
		t.Fatalf("expected withNilCheck (non-call param use) to remain Async")
	}
	// Helper containing defer MUST remain Async.
	defFn := pollPkg.Func("withDefer")
	if !an.MaySuspendWithStaticParams(defFn, map[*ssa.Parameter]*ssa.Function{defFn.Params[0]: pollPkg.Func("plainRead")}) {
		t.Fatalf("expected withDefer to remain Async")
	}

	// Same looping helper in a non-leaf-loop user package MUST stay Async for cooperative preemption.
	userPkg := buildNamedTestSSAPkg(t, "example.com/user", "user", strings.Replace(pollSrc, "package poll", "package user", 1))
	userHelper := userPkg.Func("ignoringEINTRIO")
	if !an.MaySuspendWithStaticParams(userHelper, map[*ssa.Parameter]*ssa.Function{userHelper.Params[0]: userPkg.Func("plainRead")}) {
		t.Fatalf("expected looping helper in non-leaf-loop package to remain Async")
	}
}

func TestAnalyzerIsProvenAcyclicCall(t *testing.T) {
	const src = `package p

type Writer interface {
	Write([]byte) (int, error)
}

func plainAdd(a, b int) int { return a + b }

func asyncLeaf(ch chan int) int {
	return <-ch + plainAdd(1, 2)
}

func safeWrapper(ch chan int) int {
	return asyncLeaf(ch) + 1
}

func selfRec(n int) int {
	if n <= 0 {
		return 0
	}
	return selfRec(n-1) + 1
}

func mutualA(n int) int {
	if n <= 0 {
		return 0
	}
	return mutualB(n-1) + 1
}

func mutualB(n int) int {
	if n <= 0 {
		return 0
	}
	return mutualA(n-1) + 1
}

func callsCyclicHelper(n int) int {
	return selfRec(n) + 1
}

func ifaceHelper(w Writer, b []byte) (int, error) {
	return w.Write(b)
}

func wrapperCallsIfaceHelper(w Writer, b []byte) (int, error) {
	n, err := ifaceHelper(w, b)
	return n + 1, err
}

func closureHelper(fn func() int) int {
	return fn()
}

func wrapperCallsClosureHelper(fn func() int) int {
	return closureHelper(fn) + 1
}
`
	pkg := buildTestSSAPkg(t, src)
	an := NewAnalyzer()

	if !an.IsProvenAcyclicCall(pkg.Func("safeWrapper"), pkg.Func("asyncLeaf")) {
		t.Fatalf("expected safeWrapper -> asyncLeaf to be proven acyclic")
	}
	if !an.IsProvenAcyclicCall(pkg.Func("safeWrapper"), pkg.Func("plainAdd")) {
		t.Fatalf("expected safeWrapper -> plainAdd to be proven acyclic")
	}
	for _, tc := range []struct {
		name   string
		caller string
		callee string
	}{
		{"self recursion", "selfRec", "selfRec"},
		{"mutual recursion A->B", "mutualA", "mutualB"},
		{"mutual recursion B->A", "mutualB", "mutualA"},
		{"calls cyclic helper", "callsCyclicHelper", "selfRec"},
		{"transitive interface call", "wrapperCallsIfaceHelper", "ifaceHelper"},
		{"transitive closure call", "wrapperCallsClosureHelper", "closureHelper"},
	} {
		if an.IsProvenAcyclicCall(pkg.Func(tc.caller), pkg.Func(tc.callee)) {
			t.Fatalf("%s (%s -> %s) must NOT be proven acyclic", tc.name, tc.caller, tc.callee)
		}
	}
}

func TestIsBoundedStdlibLoopPkg(t *testing.T) {
	wantTrue := []string{
		"encoding/json",
		"encoding/json/v2",
		"encoding/json/jsontext",
		"encoding/json/internal/jsonwire",
		"encoding/binary",
		"encoding/base64",
		"encoding/hex",
		"strconv",
		"bytes",
		"strings",
		"unicode/utf8",
		"bufio",
		"net/textproto",
		"net/url",
		"net/netip",
		"mime",
		"path",
		"sort",
		"slices",
		"maps",
		"cmp",
		"hash/crc32",
		"math/bits",
	}
	for _, pkg := range wantTrue {
		if !IsBoundedStdlibLoopPkg(pkg) {
			t.Errorf("IsBoundedStdlibLoopPkg(%q) = false, want true", pkg)
		}
	}
	wantFalse := []string{
		"net/http",
		"sync",
		"net",
		"internal/poll",
		"context",
		"os",
		"time",
		"io",
		"main",
		"example.com/app",
	}
	for _, pkg := range wantFalse {
		if IsBoundedStdlibLoopPkg(pkg) {
			t.Errorf("IsBoundedStdlibLoopPkg(%q) = true, want false", pkg)
		}
	}
}

func TestIsKnownNonPanickingPollReadAndSeek(t *testing.T) {
	pollSrc := `package poll

func prepareRead(isFile bool) error { return nil }
func prepareWrite(isFile bool) error { return nil }
func ignoringEINTRIO(fn func(int, []byte) (int, error), fd int, p []byte) (int, error) {
	return fn(fd, p)
}
func caller(fd int, p []byte) (int, error) {
	if err := prepareRead(true); err != nil {
		return 0, err
	}
	return ignoringEINTRIO(func(int, []byte) (int, error) { return 0, nil }, fd, p)
}
`
	pollPkg := buildNamedTestSSAPkg(t, "internal/poll", "poll", pollSrc)
	callerFn := pollPkg.Func("caller")
	if callerFn == nil {
		t.Fatal("missing internal/poll.caller")
	}
	sawPrepareRead := false
	for _, blk := range callerFn.Blocks {
		for _, ins := range blk.Instrs {
			c, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}
			if fn, ok := c.Call.Value.(*ssa.Function); ok && fn.Name() == "prepareRead" {
				sawPrepareRead = true
				if !IsProvablyNonPanickingInstr(ins, nil, 0) {
					t.Fatal("internal/poll.prepareRead must be provably non-panicking")
				}
			}
		}
	}
	if !sawPrepareRead {
		t.Fatal("did not observe prepareRead call in SSA")
	}

	sysSrc := `package syscall

func Seek(fd int, offset int64, whence int) (int64, error) { return 0, nil }
func Read(fd int, p []byte) (int, error) { return 0, nil }
func caller(fd int, p []byte) (int64, error) {
	_, _ = Read(fd, p)
	return Seek(fd, 0, 0)
}
`
	sysPkg := buildNamedTestSSAPkg(t, "syscall", "syscall", sysSrc)
	sysCaller := sysPkg.Func("caller")
	if sysCaller == nil {
		t.Fatal("missing syscall.caller")
	}
	sawSeek := false
	for _, blk := range sysCaller.Blocks {
		for _, ins := range blk.Instrs {
			c, ok := ins.(*ssa.Call)
			if !ok {
				continue
			}
			if fn, ok := c.Call.Value.(*ssa.Function); ok && fn.Name() == "Seek" {
				sawSeek = true
				if !IsProvablyNonPanickingInstr(ins, nil, 0) {
					t.Fatal("syscall.Seek must be provably non-panicking")
				}
			}
		}
	}
	if !sawSeek {
		t.Fatal("did not observe syscall.Seek call in SSA")
	}
}
