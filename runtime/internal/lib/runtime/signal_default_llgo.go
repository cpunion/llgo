//go:build !baremetal && !wasm && !windows && !llgo_coro_v2

package runtime

func signalCondInit() {
	sigCond.Init(nil)
}

func signalCondWait() {
	sigCond.Wait(&sigMu)
}

func signalCondBroadcast() {
	sigCond.Broadcast()
}
