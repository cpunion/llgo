//go:build llgo && amd64

package corov2

import _ "unsafe"

//go:linkname llgoAsm llgo.asm
func llgoAsm(string)

func cpuPause() {
	llgoAsm("pause")
}
