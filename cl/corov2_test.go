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
