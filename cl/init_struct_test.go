//go:build !llgo

package cl_test

import (
	"strings"
	"testing"
)

func TestCoroV2InitStructValue(t *testing.T) {
	const src = `package foo

var seed float64
var marker int

type Row struct {
	A, B complex128
	Padding int
}
type PointerRow struct {
	A complex128
	Ptr *int
}
var Values = []Row{
	{A: complex(seed, 1), B: complex(2, seed)},
	{B: complex(seed, 3)},
}
var PointerValues = []PointerRow{
	{A: complex(seed, 4), Ptr: &marker},
}
`
	ir := compileBytesStringViewIR(t, src, true)
	if strings.Contains(ir, "alloca %foo.Row") || !strings.Contains(ir, "insertvalue %foo.Row") {
		t.Fatalf("pointer-free literal should be constructed as an SSA value:\n%s", ir)
	}
	if !strings.Contains(ir, "alloca %foo.PointerRow") {
		t.Fatalf("pointer-bearing literal should keep its existing lowering:\n%s", ir)
	}
}
