//go:build llgo && llgo_coro_v2 && (nogc || baremetal || wasm)

package runtime

func coroV2InitAtomicZRoots() {}
