package mtproto

import (
	"net"
	"sync/atomic"

	"github.com/gotd/td/transport"
)

// writeStarter is a transport that can tell when a message starts to reach its
// socket. That is later than the call to Send, which may wait before writing.
type writeStarter interface {
	// atNextWrite runs hook as the next socket write starts, and reports
	// whether it could arm it. A nil hook disarms.
	atNextWrite(hook func()) bool
}

// writeStartConn sits directly on a socket, beneath the codec.
type writeStartConn struct {
	net.Conn

	hook atomic.Pointer[func()]
}

func (c *writeStartConn) Write(p []byte) (int, error) {
	if hook := c.hook.Swap(nil); hook != nil {
		(*hook)()
	}
	return c.Conn.Write(p)
}

func (c *writeStartConn) atNextWrite(hook func()) bool {
	if hook == nil {
		c.hook.Store(nil)
	} else {
		c.hook.Store(&hook)
	}
	return true
}

// writeStartTransport is the transport negotiated over a writeStartConn.
type writeStartTransport struct {
	transport.Conn
	writeStarter
}
