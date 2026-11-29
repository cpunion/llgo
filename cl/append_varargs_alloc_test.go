//go:build !llgo
// +build !llgo

package cl_test

import (
	"strings"
	"testing"
)

func TestAppendVarargsAllocStackifiedInEntryBlock(t *testing.T) {
	const src = `
package foo

func appendOneByte(b []byte, c byte) []byte {
	return append(b, c)
}

func appendLoopBytes(b []byte, n int) []byte {
	for i := 0; i < n; i++ {
		b = append(b, byte(i))
	}
	return b
}

func appendLoopUint64(s []uint64, n int) []uint64 {
	for i := 0; i < n; i++ {
		s = append(s, uint64(i), uint64(i+1))
	}
	return s
}

func appendPtrs(s []*int, p *int) []*int {
	return append(s, p)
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
			for _, sym := range []string{"AllocZ", "AllocAtomicZ", "AllocU"} {
				if strings.Contains(ir, sym) {
					t.Fatalf("%s: expected append varargs arrays to avoid heap %s, got:\n%s", mode.name, sym, ir)
				}
			}
			// Verify every alloca appears in the entry block (_llgo_0 / entry), never inside a loop block.
			var curFn, curBlk string
			for _, line := range strings.Split(ir, "\n") {
				if strings.HasPrefix(line, "define ") {
					curFn = line
					curBlk = ""
				} else if strings.HasSuffix(strings.TrimSpace(line), ":") && !strings.HasPrefix(line, " ") {
					curBlk = strings.TrimSuffix(strings.TrimSpace(line), ":")
				} else if strings.Contains(line, "= alloca ") {
					if curBlk != "_llgo_0" && curBlk != "entry" && !strings.HasPrefix(curBlk, "coro.") {
						t.Fatalf("%s: alloca placed in non-entry block %q of %s:\n%s", mode.name, curBlk, curFn, line)
					}
				}
			}
		})
	}
}

func TestAppendVarargsAllocKeepsHeapWhenDestOrEscaping(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "DestArrayBacking",
			src: `
package foo
func f(x byte) []byte {
	var a [4]byte
	return append(a[:0], x)
}
`,
		},
		{
			name: "SliceAlsoReturned",
			src: `
package foo
func f(dst []byte, x byte) ([]byte, []byte) {
	a := [1]byte{x}
	s := a[:]
	return append(dst, s...), s
}
`,
		},
		{
			name: "LoopVarAddrEscapesViaAppend",
			src: `
package foo
func f(n int) []*int {
	var out []*int
	for i := 0; i < n; i++ {
		x := i
		out = append(out, &x)
	}
	return out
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
					if !strings.Contains(ir, "AllocZ") && !strings.Contains(ir, "AllocAtomicZ") {
						t.Fatalf("%s/%s: expected escaping backing array / loop var to remain heap-allocated, got:\n%s", mode.name, tc.name, ir)
					}
				})
			}
		})
	}
}
