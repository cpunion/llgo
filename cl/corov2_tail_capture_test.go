//go:build !llgo

package cl_test

import (
	"strings"
	"testing"
)

func TestCoroV2TailReadonlyCapture(t *testing.T) {
	const src = `package foo
func cold(f func() int, gate <-chan struct{}) int {
	<-gate
	return f()
}
func tail(x int, gate <-chan struct{}, capture bool) int {
	if capture {
		return cold(func() int { return x }, gate)
	}
	return x
}
func mutable(x int, gate <-chan struct{}, capture bool) int {
	if capture {
		return cold(func() int { x++; return x }, gate)
	}
	return x
}
`
	ir := compileBytesStringViewIR(t, src, true)
	body := func(name string) string {
		t.Helper()
		start := strings.Index(ir, "@\"foo."+name+"$async\"(")
		if start < 0 {
			t.Fatalf("missing %s$async: %s", name, ir)
		}
		end := strings.Index(ir[start:], "\n}")
		if end < 0 {
			t.Fatalf("missing end of %s$async", name)
		}
		return ir[start : start+end]
	}
	if got := body("tail"); strings.Contains(got, ".AllocZ") || !strings.Contains(got, ".AllocU") {
		t.Fatalf("expected lazy box for the immutable capture:\n%s", got)
	}
	if got := body("mutable"); !strings.Contains(got, ".AllocAtomicZ") && !strings.Contains(got, ".AllocZ") {
		t.Fatalf("expected mutable capture to keep its shared box:\n%s", got)
	}
}
