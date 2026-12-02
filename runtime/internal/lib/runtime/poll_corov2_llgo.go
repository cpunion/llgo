//go:build (darwin || linux) && !baremetal && llgo_coro_v2

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	cliteos "github.com/xgo-dev/llgo/runtime/internal/clite/os"
	csyscall "github.com/xgo-dev/llgo/runtime/internal/clite/syscall"
	internalruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

//go:linkname poll_runtime_pollServerInit internal/poll.runtime_pollServerInit
func poll_runtime_pollServerInit() {}

//go:linkname poll_runtime_pollOpen internal/poll.runtime_pollOpen
func poll_runtime_pollOpen(fd uintptr) (uintptr, int) {
	if pollDescriptorUnsupported(c.Int(fd)) {
		return 0, int(csyscall.EPERM)
	}
	return internalruntime.CoroV2PollOpen(fd)
}

//go:linkname poll_runtime_pollClose internal/poll.runtime_pollClose
func poll_runtime_pollClose(ctx uintptr) {
	internalruntime.CoroV2PollClose(ctx)
}

//go:linkname poll_runtime_pollWait internal/poll.runtime_pollWait
func poll_runtime_pollWait(ctx uintptr, mode int) int {
	err, needPark := internalruntime.CoroV2PollWaitStart(ctx, mode)
	if !needPark {
		return err
	}
	coroV2Suspend()
	return internalruntime.CoroV2PollWaitErr(ctx, mode)
}

//go:linkname poll_runtime_pollWaitCanceled internal/poll.runtime_pollWaitCanceled
func poll_runtime_pollWaitCanceled(ctx uintptr, mode int) {
	if !internalruntime.CoroV2PollWaitCanceledStart(ctx, mode) {
		coroV2Suspend()
	}
}

//go:linkname poll_runtime_pollReset internal/poll.runtime_pollReset
func poll_runtime_pollReset(ctx uintptr, mode int) int {
	return internalruntime.CoroV2PollReset(ctx, mode)
}

//go:linkname poll_runtime_pollSetDeadline internal/poll.runtime_pollSetDeadline
func poll_runtime_pollSetDeadline(ctx uintptr, d int64, mode int) {
	internalruntime.CoroV2PollSetDeadline(ctx, d, mode)
}

//go:linkname poll_runtime_pollUnblock internal/poll.runtime_pollUnblock
func poll_runtime_pollUnblock(ctx uintptr) {
	internalruntime.CoroV2PollUnblock(ctx)
}

//go:linkname poll_runtime_isPollServerDescriptor internal/poll.runtime_isPollServerDescriptor
func poll_runtime_isPollServerDescriptor(fd uintptr) bool {
	return internalruntime.CoroV2IsPollServerDescriptor(fd)
}

var coroV2NonblockZeroByte byte

//go:linkname poll_runtime_nonblockRead internal/poll.runtime_corov2_nonblockRead
func poll_runtime_nonblockRead(fd int, p []byte) (int, uintptr) {
	ptr := unsafe.Pointer(&coroV2NonblockZeroByte)
	if len(p) > 0 {
		ptr = unsafe.Pointer(&p[0])
	}
	n := cliteos.Read(c.Int(fd), c.Pointer(ptr), uintptr(len(p)))
	if n < 0 {
		return 0, uintptr(cliteos.Errno())
	}
	return n, 0
}

//go:linkname poll_runtime_nonblockWrite internal/poll.runtime_corov2_nonblockWrite
func poll_runtime_nonblockWrite(fd int, p []byte) (int, uintptr) {
	ptr := unsafe.Pointer(&coroV2NonblockZeroByte)
	if len(p) > 0 {
		ptr = unsafe.Pointer(&p[0])
	}
	n := cliteos.Write(c.Int(fd), c.Pointer(ptr), uintptr(len(p)))
	if n < 0 {
		return 0, uintptr(cliteos.Errno())
	}
	return n, 0
}

func nanotime() int64 { return runtimeNano() }
