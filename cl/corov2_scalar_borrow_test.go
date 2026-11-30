//go:build !llgo

package cl_test

import (
	"strings"
	"testing"
)

func TestCoroV2BorrowedScalarInLoop(t *testing.T) {
	const funcs = `
package foo
var escaped *uint64
func borrow(ch <-chan uint64, p *uint64, n int) {
    if n > 0 { borrow(ch, p, n-1); return }
    *p += <-ch
}
func loop(ch <-chan uint64, count int) (sum uint64) {
    for i := 0; i < count; i++ {
        var value uint64
        borrow(ch, &value, i)
        sum += value
        %s
    }
    return sum
}
`
	for _, tc := range []struct {
		name, escaping string
		wantHeap       bool
	}{
		{name: "recursive borrow"},
		{name: "global escape", escaping: "escaped = &value", wantHeap: true},
		{name: "identity", escaping: "if escaped == &value { sum++ }", wantHeap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ir := compileBytesStringViewIR(t, strings.Replace(funcs, "%s", tc.escaping, 1), true)
			if got := strings.Contains(ir, ".AllocAtomicZ"); got != tc.wantHeap {
				t.Fatalf("heap allocation present = %v, want %v:\n%s", got, tc.wantHeap, ir)
			}
		})
	}
}
