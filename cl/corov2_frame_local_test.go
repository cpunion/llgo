//go:build !llgo

package cl_test

import (
	"strings"
	"testing"
)

func TestCoroV2FrameLocalAsyncCall(t *testing.T) {
	const src = `
package foo

var escaped *int

func awaitValue(p *int, ch <-chan int) {
	*p += <-ch
}

func awaitAndLeak(p *int, ch <-chan int) {
	*p += <-ch
	escaped = p
}

func frameLocal(ch <-chan int) int {
	x := 3
	<-ch
	awaitValue(&x, ch)
	return x
}

func frameEscape(ch <-chan int) int {
	x := 3
	<-ch
	awaitAndLeak(&x, ch)
	return x
}
`
	ir := compileBytesStringViewIR(t, src, true)
	for _, tc := range []struct {
		name     string
		wantHeap bool
	}{
		{name: "frameLocal"},
		{name: "frameEscape", wantHeap: true},
	} {
		var found, heap bool
		for _, line := range strings.Split(ir, "\n") {
			if strings.HasPrefix(line, "define ") {
				found = strings.Contains(line, "@\"foo."+tc.name+"$async")
			}
			if found && strings.Contains(line, "call ptr ") && strings.Contains(line, "AllocAtomicZ") {
				heap = true
			}
		}
		if heap != tc.wantHeap {
			t.Errorf("%s heap allocation = %t, want %t", tc.name, heap, tc.wantHeap)
		}
	}
}
