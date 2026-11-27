//go:build !llgo || !llgo_coro_v2

package runtime

const platformCoroV2LLGoFiles = ""

func coroV2Active() bool         { return false }
func coroV2PlainPanic(v any)     {}
func coroV2PlainGoexit()         {}
func coroV2NumGoroutine() int    { return 0 }
func coroV2Gosched()             {}
