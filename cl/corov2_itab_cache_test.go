//go:build !llgo

package cl_test

import (
	"strconv"
	"strings"
	"testing"
)

func TestCoroV2CachesConcreteInterfaceConversions(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("native 64-bit itab cache")
	}
	const src = `
package foo
type I interface { M() }
type T struct{}
func (*T) M() {}
func first(p *T) I { return p }
func second(p *T) I { return p }
func dynamic(x any) (I, bool) { r, ok := x.(I); return r, ok }
`
	ir := compileBytesStringViewIR(t, src, true)
	if globals := strings.Count(ir, "@llgo.itab.cache = private global ptr null"); globals != 1 {
		t.Fatalf("expected one shared itab cache, found %d:\n%s", globals, ir)
	}
	if strings.Count(ir, "load atomic ptr, ptr @llgo.itab.cache acquire") != 2 ||
		strings.Count(ir, "ptr @llgo.itab.cache release") != 2 {
		t.Fatalf("only concrete conversions should use acquire/release cache access:\n%s", ir)
	}
}
