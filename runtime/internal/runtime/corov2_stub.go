//go:build !llgo || !llgo_coro_v2

package runtime

import "unsafe"

const platformCoroV2LLGoFiles = ""

func coroV2Active() bool         { return false }
func coroV2PlainPanic(v any)     {}
func coroV2PlainGoexit()         {}
func coroV2NumGoroutine() int    { return 0 }
func coroV2Gosched()             {}
func CoroV2EnterSyscall()        {}
func CoroV2ExitSyscall()         {}
func CoroV2CurrentPID() int32       { return -1 }
func CoroV2ConfiguredMaxProcs() int { return 0 }
func coroV2RunOrEnqueueCleanup(fn func()) {
	fn()
}
func CoroV2PopCleanup() (func(), bool)                 { return nil, false }
func CoroV2RegisterCleanupDrainer(entry unsafe.Pointer) {}
func coroV2SetPanicOnFault(in bool) bool               { return false }
func coroV2Goid() uint64                               { return 0 }
func coroV2PanicActive() bool                          { return false }

//llgo:type C
type CoroV2SnapshotFunc func()

//llgo:type C
type CoroV2TracebackFunc func(skip int) bool

func CoroV2SetPanicHooks(snapshot CoroV2SnapshotFunc, traceback CoroV2TracebackFunc) {}
