//go:build llgo && arm64

package corov2

import _ "unsafe"

//go:linkname llgoAsm llgo.asm
func llgoAsm(string)

func cpuPause() {
	llgoAsm("isb")
}
