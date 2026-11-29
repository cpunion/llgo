//go:build !llgo
// +build !llgo

package cl_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cl"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func compileBytesStringViewIR(t *testing.T, src string, coroV2 bool) string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "foo.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	conf := types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage("foo", "foo"), []*ast.File{file}, ssa.SanityCheckFunctions)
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
		t.Fatalf("module verification failed (coroV2=%v): %v", coroV2, err)
	}
	return lpkg.String()
}

func TestBytesToStringViewElidesSafeNonEscapingCopies(t *testing.T) {
	const src = `
package foo

type Key string
type Buf []byte

func mapLookup1(m map[string]int, b []byte) int {
	return m[string(b)]
}

func mapLookup2(m map[string]int, b []byte) (int, bool) {
	v, ok := m[string(b)]
	return v, ok
}

func mapLookupNamed(m map[Key]int, b Buf) int {
	return m[Key(b)]
}

func mapDelete(m map[string]int, b []byte) {
	delete(m, string(b))
}

func cmpEqConst(b []byte) bool {
	return string(b) == "Content-Type"
}

func cmpNeqStr(b []byte, s string) bool {
	return string(b) != s
}

func cmpLess(b []byte, s string) bool {
	return string(b) < s
}

func cmpTwoSlices(a, b []byte) bool {
	return string(a) == string(b)
}
`
	for _, mode := range []struct {
		name   string
		coroV2 bool
	}{
		{name: "Normal", coroV2: false},
		{name: "CoroV2", coroV2: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ir := compileBytesStringViewIR(t, src, mode.coroV2)
			if strings.Contains(ir, "StringFromBytes") {
				t.Fatalf("%s: expected all safe read-only []byte->string uses to elide StringFromBytes, got:\n%s", mode.name, ir)
			}
		})
	}
}

func TestBytesToStringViewKeepsCopyWhenUnsafeOrEscaping(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "MapUpdate",
			src: `
package foo
func f(m map[string]int, b []byte) {
	m[string(b)] = 1
}
`,
		},
		{
			name: "MutatedBeforeLookup",
			src: `
package foo
func f(m map[string]int, b []byte) int {
	s := string(b)
	b[0] = 'X'
	return m[s]
}
`,
		},
		{
			name: "AliasedSliceWriteBeforeLookup",
			src: `
package foo
func f(m map[string]int, b []byte) int {
	alias := b
	s := string(b)
	alias[0] = 'X'
	return m[s]
}
`,
		},
		{
			name: "AliasedSubsliceWriteBeforeLookup",
			src: `
package foo
func f(m map[string]int, b []byte) int {
	sub := b[1:]
	s := string(b)
	sub[0] = 'X'
	return m[s]
}
`,
		},
		{
			name: "CallBeforeLookup",
			src: `
package foo
func touch(b []byte) { b[0] = 'Y' }
func f(m map[string]int, b []byte) int {
	s := string(b)
	touch(b)
	return m[s]
}
`,
		},
		{
			name: "EscapesReturn",
			src: `
package foo
func f(b []byte) string {
	return string(b)
}
`,
		},
		{
			name: "MultiUseLookupAndReturn",
			src: `
package foo
func f(m map[string]int, b []byte) (int, string) {
	s := string(b)
	return m[s], s
}
`,
		},
		{
			name: "CrossBlockLookup",
			src: `
package foo
func f(m map[string]int, b []byte, cond bool) int {
	s := string(b)
	if cond {
		return m[s]
	}
	return 0
}
`,
		},
	}
	for _, mode := range []struct {
		name   string
		coroV2 bool
	}{
		{name: "Normal", coroV2: false},
		{name: "CoroV2", coroV2: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ir := compileBytesStringViewIR(t, tc.src, mode.coroV2)
					if !strings.Contains(ir, "StringFromBytes") {
						t.Fatalf("%s/%s: expected StringFromBytes copy to be preserved, got:\n%s", mode.name, tc.name, ir)
					}
				})
			}
		})
	}
}
