//go:build llgo && wasm && !baremetal && !llgo.wasm.workers && !(wasip1 && llgo.wasi_threads) && !llgo.noheapprofile

package runtime

var wasmMemProfileState memProfileThreadState

func currentMemProfileState() *memProfileThreadState { return &wasmMemProfileState }
