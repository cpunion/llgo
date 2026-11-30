//go:build !llgo

package cl_test

import (
	"strconv"
	"strings"
	"testing"
)

func TestCoroV2FullSliceKeepsBoundsFailureOffHotPath(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("native 64-bit slice lowering")
	}
	const src = `
package foo
func full(s []int, low int, high, max uint64) []int {
    return s[low:high:max]
}
`
	ir := compileBytesStringViewIR(t, src, true)
	if strings.Count(ir, "icmp ule i64") < 3 {
		t.Fatalf("expected three bounds checks in the caller:\n%s", ir)
	}
	fail := strings.Index(ir, `.NewSlice3Bounds"(`)
	if fail < 0 {
		t.Fatalf("expected a bounds panic fallback:\n%s", ir)
	}
	body, _, _ := strings.Cut(ir[fail:], "\n}")
	if !strings.Contains(body, "unreachable") {
		t.Fatalf("expected NewSlice3Bounds followed by unreachable on bounds failure:\n%s", ir)
	}
}
