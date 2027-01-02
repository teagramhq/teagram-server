package mtproto

import (
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A socket with no room for the last byte has not been given it, so the hook
// runs again once there is room. The boundary then follows everything received
// during the wait.
func TestWriteLastByteRunsHookAgainAfterWaitingForRoom(t *testing.T) {
	t.Parallel()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		if err := errors.Join(reader.Close(), writer.Close()); err != nil {
			t.Errorf("close pipe: %v", err)
		}
	})
	raw, err := writer.SyscallConn()
	if err != nil {
		t.Fatalf("raw pipe: %v", err)
	}
	filled := 0
	if err := raw.Write(func(fd uintptr) bool {
		for {
			n, err := syscall.Write(int(fd), []byte{0})
			if err != nil {
				if !errors.Is(err, syscall.EAGAIN) {
					t.Errorf("fill pipe: %v", err)
				}
				return true
			}
			filled += n
		}
	}); err != nil {
		t.Fatalf("fill pipe: %v", err)
	}

	var drained, lastRunAfterDrain atomic.Bool
	ran := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := writeRawByte(raw, []byte{1}, func() {
			lastRunAfterDrain.Store(drained.Load())
			select {
			case ran <- struct{}{}:
			default:
			}
		})
		done <- err
	}()
	<-ran
	select {
	case err := <-done:
		t.Fatalf("wrote into a full pipe: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	drained.Store(true)
	if _, err := io.ReadFull(reader, make([]byte, filled+1)); err != nil {
		t.Fatalf("drain pipe: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("write last byte: %v", err)
	}
	if !lastRunAfterDrain.Load() {
		t.Error("hook last ran before the byte had room")
	}
}

// The listeners hand over a TCP socket, at most behind the preflight's replay.
// Its last byte is written beneath them, with the errors a Write would give.
func TestWriteLastByteOnTCPSocket(t *testing.T) {
	t.Parallel()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	client, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	server, err := listener.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(func() {
		if err := errors.Join(client.Close(), listener.Close()); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	conn := &replayConn{Conn: server, r: server}
	if _, ok := tcpSocket(conn); !ok {
		t.Fatal("no TCP socket under the replay")
	}

	runs := 0
	hook := func() { runs++ }
	if n, err := writeLastByte(conn, []byte{7}, hook); n != 1 || err != nil {
		t.Fatalf("write = %d, %v, want 1 byte", n, err)
	}
	got := []byte{0}
	if _, err := io.ReadFull(client, got); err != nil || got[0] != 7 || runs != 1 {
		t.Errorf("read %v, %v after %d hook runs, want 7 after one", got, err, runs)
	}

	wantWriteError := func(cause error) {
		t.Helper()
		n, err := writeLastByte(conn, []byte{7}, hook)
		var opErr *net.OpError
		if n != 0 || !errors.As(err, &opErr) || opErr.Op != "write" || !errors.Is(err, cause) {
			t.Errorf("write = %d, %v, want a write error for %v", n, err, cause)
		}
	}
	if err := server.SetWriteDeadline(time.Unix(1, 0)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	wantWriteError(os.ErrDeadlineExceeded)
	if err := server.Close(); err != nil {
		t.Fatalf("close server: %v", err)
	}
	wantWriteError(net.ErrClosed)
}
