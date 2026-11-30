//go:build !llgo

package cl_test

import (
	"strings"
	"testing"
)

func TestCoroV2ShortStringLocalCopy(t *testing.T) {
	const src = `
package foo
func inspect(b []byte) int {
    if len(b) == 0 { return 0 }
    b[0]++
    return len(b) + int(b[0])
}
func local(s string, ready <-chan int) int {
    first := <-ready
    n := inspect([]byte(s))
    return n + first + <-ready
}
`
	ir := compileBytesStringViewIR(t, src, true)
	if !strings.Contains(ir, "[16 x i8]") || !strings.Contains(ir, ".StringToBytesWithLocal") {
		t.Fatalf("expected a bounded local buffer for the string copy:\n%s", ir)
	}
}
