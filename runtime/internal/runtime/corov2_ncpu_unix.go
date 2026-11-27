//go:build llgo && llgo_coro_v2 && !darwin

package runtime

func coroV2NumCPU() int {
	return int(c_sysconf(84)) // _SC_NPROCESSORS_ONLN on Linux
}
