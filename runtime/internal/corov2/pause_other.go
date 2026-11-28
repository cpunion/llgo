//go:build !llgo || (!arm64 && !amd64)

package corov2

func cpuPause() {
	x := uint32(1)
	for i := 0; i < 8; i++ {
		x = x*1664525 + 1013904223
	}
	if x == 0xdeadbeef {
		spinSink = x
	}
}
