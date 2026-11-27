//go:build llgo && linux && !baremetal && (amd64 || 386)

package corov2

// epollEvent matches Linux's packed 12-byte struct epoll_event on x86/x86_64.
type epollEvent struct {
	events uint32
	data   [8]byte
}

func makeEpollEvent(events uint32, data uint64) epollEvent {
	var ev epollEvent
	ev.events = events
	ev.data[0] = byte(data)
	ev.data[1] = byte(data >> 8)
	ev.data[2] = byte(data >> 16)
	ev.data[3] = byte(data >> 24)
	ev.data[4] = byte(data >> 32)
	ev.data[5] = byte(data >> 40)
	ev.data[6] = byte(data >> 48)
	ev.data[7] = byte(data >> 56)
	return ev
}

func (ev *epollEvent) getData() uint64 {
	return uint64(ev.data[0]) |
		uint64(ev.data[1])<<8 |
		uint64(ev.data[2])<<16 |
		uint64(ev.data[3])<<24 |
		uint64(ev.data[4])<<32 |
		uint64(ev.data[5])<<40 |
		uint64(ev.data[6])<<48 |
		uint64(ev.data[7])<<56
}
