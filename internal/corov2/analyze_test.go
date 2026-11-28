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
