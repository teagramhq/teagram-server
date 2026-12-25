package mtproto

import (
	"net"
	"sync/atomic"

	"github.com/gotd/td/transport"
)

// writeStarter is a transport that can tell when a message starts to reach its
// socket. That is later than the call to Send, which may wait before writing.
type writeStarter interface {
	// watchWrites runs hook as each socket write of a message starts, until a
	// nil hook ends the watch. It reports whether it can.
	watchWrites(hook func()) bool
}

// writeHook holds the hook of the send in progress.
type writeHook struct {
	hook atomic.Pointer[func()]
}

func (h *writeHook) watchWrites(hook func()) bool {
	if hook == nil {
		h.hook.Store(nil)
	} else {
		h.hook.Store(&hook)
	}
	return true
}

func (h *writeHook) run() {
	if hook := h.hook.Load(); hook != nil {
		(*hook)()
	}
}

// writeStartConn sits directly on a socket, beneath the codec.
type writeStartConn struct {
	net.Conn
	writeHook
}

func (c *writeStartConn) Write(p []byte) (int, error) {
	c.run()
	return c.Conn.Write(p)
}

// writeStartTransport is the transport negotiated over a writeStartConn.
type writeStartTransport struct {
	transport.Conn
	writeStarter
}
