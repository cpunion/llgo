//go:build !baremetal && !wasm && !windows && llgo_coro_v2

package runtime

var sigNotifyList notifyList

func signalCondInit() {}

func signalCondWait() {
	t := sync_runtime_notifyListAdd(&sigNotifyList)
	sigMu.Unlock()
	sync_runtime_notifyListWait(&sigNotifyList, t)
	sigMu.Lock()
}

func signalCondBroadcast() {
	sync_runtime_notifyListNotifyAll(&sigNotifyList)
}
