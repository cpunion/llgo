//go:build llgo && llgo_coro_v2 && !windows && !baremetal && !wasm

package runtime

import (
	_ "unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/runtime/math"
)

//go:linkname c_rand_corov2 C.rand
func c_rand_corov2() uint32

type coroRandSlot struct {
	state uint64
	_     [120]byte // isolate each P on its own 128B Apple Silicon cache line
}

var coroRandStates [64]coroRandSlot

// fastrand returns a fast per-P WyRand uint32 without calling libc C.rand()
// (which acquires a global mutex on macOS/Linux and serializes multi-P map and
// select workloads).
func fastrand() uint32 {
	pid := currentCoroPIDPlus1 - 1
	if uint32(pid) < uint32(len(coroRandStates)) {
		slot := &coroRandStates[pid]
		state := slot.state
		if state == 0 {
			seed := (uint64(c_rand_corov2()) << 32) ^ uint64(c_rand_corov2()) ^ (uint64(pid+1) * 0x9e3779b97f4a7c15)
			if seed == 0 {
				seed = 0xa0761d6478bd642f
			}
			state = seed
		}
		state += 0xa0761d6478bd642f
		if state == 0 {
			state = 0xa0761d6478bd642f
		}
		slot.state = state
		hi, lo := math.Mul64(state, state^0xe7037ed1a0b428db)
		return uint32(hi ^ lo)
	}
	return c_rand_corov2()
}

// Fastrand exposes the core random source to the public runtime compatibility
// package.
func Fastrand() uint32 {
	return fastrand()
}
