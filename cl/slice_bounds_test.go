//go:build !llgo

package cl_test

import (
	"strings"
	"testing"
)

func TestCoroV2SliceBoundsOnGuardedIndex(t *testing.T) {
	tests := []struct {
		name, body string
		wantCheck  bool
	}{
		{"scan", `j := 0; for len(a) > j && a[j] == ' ' { j++ }; return j`, false},
		{"afterRejectingEmpty", `if len(a) <= 0 { return 0 }; return int(a[0])`, false},
		{"possiblyNegative", `if i < len(a) { return int(a[i]) }; return 0`, true},
		{"negativeStart", `for j := -1; j < len(a); j++ { if a[j] != 0 { return j } }; return 0`, true},
		{"differentSlice", `for j := 0; j < len(b); j++ { if a[j] != 0 { return j } }; return 0`, true},
		{"unprovedStride", `for j := 0; j < len(a); j += 2 { if a[j] != 0 { return j } }; return 0`, true},
		{"unguardedExit", `j := 0; for j < len(a) { j++ }; return int(a[j])`, true},
		{"rejoinedGuard", `if len(a) > 0 { i++ }; return int(a[0]) + i`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := "package foo\nfunc f(a, b []byte, i int) int { " + tc.body + " }"
			ir := compileBytesStringViewIR(t, body, true)
			if got := strings.Contains(ir, "runtime.PanicIndex"); got != tc.wantCheck {
				t.Fatalf("PanicIndex present = %v, want %v:\n%s", got, tc.wantCheck, ir)
			}
		})
	}
}
