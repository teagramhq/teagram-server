package mtproto

import (
	"errors"
	"io"
	"net"
	"os"
	"syscall"
)

// tcpSocket returns the TCP socket under conn. Only the preflight's replay,
// which hands writes straight through, is looked beneath.
func tcpSocket(conn net.Conn) (*net.TCPConn, bool) {
	if replay, ok := conn.(*replayConn); ok {
		conn = replay.Conn
	}
	socket, ok := conn.(*net.TCPConn)
	return socket, ok
}

// writeLastByte writes b, the last byte of a message, to conn, running hook
// before it. Write waits for room without saying so, so on a TCP socket the
// byte is offered directly and hook runs before every offer.
func writeLastByte(conn net.Conn, b []byte, hook func()) (int, error) {
	socket, ok := tcpSocket(conn)
	if !ok {
		hook()
		return conn.Write(b)
	}
	var n int
	raw, err := socket.SyscallConn()
	if err == nil {
		n, err = writeRawByte(raw, b, hook)
	}
	if err == nil {
		return n, nil
	}
	// Report it as socket.Write would: the raw calls name their own operation.
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		err = opErr.Err
	}
	return n, &net.OpError{Op: "write", Net: "tcp", Source: socket.LocalAddr(), Addr: socket.RemoteAddr(), Err: err}
}

// writeRawByte offers the single byte b to the non-blocking descriptor under
// raw until it is taken, waiting while there is no room.
func writeRawByte(raw syscall.RawConn, b []byte, hook func()) (int, error) {
	var n int
	var writeErr error
	err := raw.Write(func(fd uintptr) bool {
		for {
			hook()
			n, writeErr = syscall.Write(int(fd), b)
			if !errors.Is(writeErr, syscall.EINTR) {
				// Returning false waits until there is room.
				return !errors.Is(writeErr, syscall.EAGAIN)
			}
		}
	})
	switch {
	case err != nil:
		return 0, err
	case writeErr != nil:
		return 0, os.NewSyscallError("write", writeErr)
	case n != len(b):
		return max(n, 0), io.ErrShortWrite
	}
	return n, nil
}
