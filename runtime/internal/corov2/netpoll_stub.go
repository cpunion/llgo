//go:build !llgo || (!darwin && !linux) || baremetal

package corov2

type osNetpoll struct{}

func (o *osNetpoll) init() int                         { return PollErrNotPollable }
func (o *osNetpoll) isInternalFD(fd uintptr) bool      { return false }
func (o *osNetpoll) open(fd uintptr, pd *PollDesc) int { return PollErrNotPollable }
func (o *osNetpoll) armWrite(fd uintptr, pd *PollDesc) {}
func (o *osNetpoll) close(fd uintptr, _ bool)          {}
func (o *osNetpoll) wake()                             {}
func (o *osNetpoll) poll(np *Netpoller, delayNs int64) *G {
	return nil
}
