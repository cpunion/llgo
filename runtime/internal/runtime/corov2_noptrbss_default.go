//go:build !(llgo && llgo_coro_v2 && darwin && arm64 && !nogc && !baremetal && !wasm)

package runtime

const platformCoroV2NoPtrBSSLLGoFiles = ""

func coroV2ExcludeNoPtrBSS() {}
