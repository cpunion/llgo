//go:build llgo && linux && !baremetal && !amd64 && !386

package corov2

// epollEvent matches Linux's naturally aligned 16-byte struct epoll_event on arm64 and other non-x86 architectures.
type epollEvent struct {
	events uint32
	_      uint32
	data   uint64
}

func makeEpollEvent(events uint32, data uint64) epollEvent {
	return epollEvent{events: events, data: data}
}

func (ev *epollEvent) getData() uint64 {
	return ev.data
}
