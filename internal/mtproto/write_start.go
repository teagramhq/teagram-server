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
	// nil hook ends the watch. It reports whether it can. With beforeLastByte,
	// each write is split and hook runs between the parts: a peer that is not
	// reading stalls the first, and the message is not whole before the second.
	// On a TCP socket hook also runs again after each wait for room for that
	// last byte, so its last run is the one before the socket takes it.
	watchWrites(hook func(), beforeLastByte bool) bool
}

type writeWatch struct {
	hook           func()
	beforeLastByte bool
}

// writeHook holds the watch of the send in progress.
type writeHook struct {
	watch atomic.Pointer[writeWatch]
}

func (h *writeHook) watchWrites(hook func(), beforeLastByte bool) bool {
	if hook == nil {
		h.watch.Store(nil)
	} else {
		h.watch.Store(&writeWatch{hook: hook, beforeLastByte: beforeLastByte})
	}
	return true
}

// write passes p to conn under the watch. The caller holds the lock that keeps
// other messages out of conn, so none can land between the parts of a split p.
func (h *writeHook) write(conn net.Conn, p []byte) (int, error) {
	watch := h.watch.Load()
	if watch == nil {
		return conn.Write(p)
	}
	if !watch.beforeLastByte || len(p) == 0 {
		watch.hook()
		return conn.Write(p)
	}
	head := 0
	if len(p) > 1 {
		n, err := conn.Write(p[:len(p)-1])
		if err != nil {
			return n, err
		}
		head = n
	}
	n, err := writeLastByte(conn, p[head:], watch.hook)
	return head + n, err
}

// writeStartConn sits directly on a socket, beneath the codec.
type writeStartConn struct {
	net.Conn
	writeHook
}

func (c *writeStartConn) Write(p []byte) (int, error) {
	return c.write(c.Conn, p)
}

// writeStartTransport is the transport negotiated over a writeStartConn.
type writeStartTransport struct {
	transport.Conn
	writeStarter
}
