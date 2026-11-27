//go:build llgo_coro_v2

package runtime

import internalruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"

//llgo:nosuspend
func entersyscall() {
	internalruntime.CoroV2EnterSyscall()
}

//llgo:nosuspend
func exitsyscall() {
	internalruntime.CoroV2ExitSyscall()
}
