//go:build !(llgo && llgo_coro_v2)

package corov2

import "unsafe"

func directBindG(g *G)                {}
func directCurrentGSlot() *uintptr    { return nil }
func directCurrentGP() *G             { return nil }
func directBindP(pid int32)           {}
func directResume(hdl unsafe.Pointer) {}
