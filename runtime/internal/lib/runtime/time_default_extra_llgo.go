//go:build !((darwin || linux) && !baremetal && llgo_coro_v2)

package runtime

type runtimeTimerCoroExtra struct{}
