package build

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/cl"
	llabi "github.com/xgo-dev/llgo/internal/abi"
	"github.com/xgo-dev/llgo/internal/cabi"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestCoroV2MultiTargetABILowering(t *testing.T) {
	llvm.InitializeAllTargets()
	llvm.InitializeAllTargetMCs()
	llvm.InitializeAllTargetInfos()
	llvm.InitializeAllAsmPrinters()

	const probeSrc = `package main

type Empty struct{}
type RGB struct{ R, G, B uint8 }
type Small8 struct{ A, B uint32 }
type Width12 struct{ A, B, C uint32 }
type Big32 struct{ A, B, C, D uint64 }
type Med256 struct{ Data [32]uint64 }
type Huge70K struct{ Data [65568]byte }

//go:noinline
func makeRGB(y, cb, cr uint8) RGB { return RGB{y, cb, cr} }

//go:noinline
func makeMed(x uint64) Med256 {
	var m Med256
	m.Data[0] = x
	m.Data[31] = x + 1
	return m
}

//go:noinline
func makeHuge(seed byte, fail bool) Huge70K {
	if fail {
		panic("boom")
	}
	var h Huge70K
	h.Data[0] = seed
	h.Data[65567] = seed ^ 0xff
	return h
}

//go:noinline
func makeSlice(n int) []byte { return make([]byte, n) }

//go:noinline
func useEmpty(k Empty, ch chan int) Empty {
	ch <- 1
	_ = <-ch
	return k
}

//go:noinline
func useHugeParam(h Huge70K, ch chan byte) byte {
	ch <- h.Data[0]
	return <-ch ^ h.Data[65567]
}

//go:noinline
func asyncDriver(cond bool, s Small8, w Width12, b Big32, sl []byte, k Empty, ch chan int, bch chan byte) (Med256, Big32, []byte) {
	if cond {
		_ = makeRGB(1, 2, 3)
	}
	var out []byte
	for i := 0; i < 3; i++ {
		if cond {
			out = makeSlice(i + 1)
		} else {
			out = sl
		}
	}
	h := makeHuge(byte(s.A+w.B), false)
	_ = useHugeParam(h, bch)
	_ = useEmpty(k, ch)
	fn := func(x Big32) Med256 {
		ch <- int(x.A)
		_ = <-ch
		return makeMed(x.B + uint64(len(out)))
	}
	return fn(b), b, out
}

func main() {
	ch := make(chan int, 2)
	bch := make(chan byte, 2)
	_, _, _ = asyncDriver(true, Small8{1, 2}, Width12{3, 4, 5}, Big32{6, 7, 8, 9}, nil, Empty{}, ch, bch)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", probeSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	conf := types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage("main", "main"), []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatalf("ssa: %v", err)
	}
	rtPkg, err := importer.For("source", nil).Import(llssa.PkgRuntime)
	if err != nil {
		t.Fatalf("rt: %v", err)
	}

	targets := []struct {
		goos, goarch string
	}{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
		{"windows", "arm64"},
		{"js", "wasm"},
		{"wasip1", "wasm"},
	}

	for _, tg := range targets {
		t.Run(tg.goos+"/"+tg.goarch, func(t *testing.T) {
			t0 := time.Now()
			prog := llssa.NewProgram(&llssa.Target{GOOS: tg.goos, GOARCH: tg.goarch})
			defer prog.Dispose()
			prog.TypeSizes(types.SizesFor("gc", tg.goarch))
			prog.EnableCoroV2(true)
			prog.SetRuntime(rtPkg)

			lpkg, _, err := cl.NewPackageExWithEmbedMetaOptions(
				prog, nil, nil, nil, ssaPkg, []*ast.File{file}, nil, false,
				cl.Options{CoroV2: true},
			)
			if err != nil {
				t.Fatalf("cl: %v", err)
			}
			mod := lpkg.Module()
			llabi.LowerLargeAggregates(prog.TargetData(), mod)
			if err := llssa.LowerCoroV2Module(prog, mod); err != nil {
				t.Fatalf("LowerCoroV2Module: %v", err)
			}
			tr := cabi.NewTransformer(prog, prog.Target().Spec().Triple, "", true)
			tr.TransformModule(lpkg.Path(), mod)
			llabi.LowerLargeAggregateCopies(prog.TargetData(), mod)
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatalf("verify post-cabi: %v", err)
			}
			pbo := llvm.NewPassBuilderOptions()
			defer pbo.Dispose()
			if err := mod.RunPasses("default<O2>", prog.TargetMachine(), pbo); err != nil {
				t.Fatalf("O2: %v", err)
			}
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatalf("verify post-O2: %v", err)
			}
			t.Logf("%s/%s verified in %s", tg.goos, tg.goarch, time.Since(t0).Round(time.Millisecond))
		})
	}
}
