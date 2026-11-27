//go:build !llgo_coro_v2

package runtime

// entersyscall/exitsyscall are stubs for llgo to satisfy syscall hooks.
func entersyscall() {}

func exitsyscall() {}
