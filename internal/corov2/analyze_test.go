package corov2

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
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
