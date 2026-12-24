package mtproto

import (
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto/codec"
)

// eventConn records the writes and write deadlines a Send makes.
type eventConn struct {
	net.Conn

	events []string // used by the sending goroutine only
}

func (c *eventConn) SetWriteDeadline(deadline time.Time) error {
	c.events = append(c.events, "deadline")
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *eventConn) Write(p []byte) (int, error) {
	c.events = append(c.events, "write")
	return c.Conn.Write(p)
}

// Send waits for its lock and sets the write deadline before it writes. The
// hook runs after that and before any byte reaches the socket.
func TestWriteStartHookRunsAtSocketWrite(t *testing.T) {
	t.Parallel()
	for _, webSocket := range []bool{false, true} {
		name := "TCP"
		if webSocket {
			name = "WebSocket"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, serverSide := net.Pipe()
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Errorf("close client: %v", err)
				}
				if err := serverSide.Close(); err != nil {
					t.Errorf("close server: %v", err)
				}
			})
			drained := make(chan error, 1)
			go func() {
				if _, err := client.Write(codec.IntermediateClientStart[:]); err != nil {
					drained <- err
					return
				}
				_, err := io.Copy(io.Discard, client)
				drained <- err
			}()
			sock := &eventConn{Conn: serverSide}
			conn, err := New(exchange.PrivateKey{}, 2, nil, nil, nil).detectCodec(sock)
			if err != nil {
				t.Fatalf("detect codec: %v", err)
			}
			if webSocket {
				conn = webSocketDrainConn{Conn: conn}
			}
			starter, ok := conn.(writeStarter)
			if !ok {
				t.Fatalf("%T cannot tell when a write starts", conn)
			}
			send := func() []string {
				t.Helper()
				sock.events = nil
				var b bin.Buffer
				b.PutInt32(1)
				if err := conn.Send(t.Context(), &b); err != nil {
					t.Fatalf("send: %v", err)
				}
				return sock.events
			}
			hook := func() { sock.events = append(sock.events, "hook") }

			if !starter.atNextWrite(hook) {
				t.Fatal("hook was not armed")
			}
			got := send()
			if at := slices.Index(got, "hook"); at < 1 || got[at-1] != "deadline" || at+1 >= len(got) || got[at+1] != "write" {
				t.Errorf("events = %v, want the hook between the deadline and the first write", got)
			}
			if got := send(); slices.Contains(got, "hook") {
				t.Errorf("events of the next send = %v, want the hook run once", got)
			}
			starter.atNextWrite(hook)
			starter.atNextWrite(nil)
			if got := send(); slices.Contains(got, "hook") {
				t.Errorf("events after disarming = %v, want no hook", got)
			}

			if err := serverSide.Close(); err != nil {
				t.Errorf("close server: %v", err)
			}
			if err := <-drained; err != nil {
				t.Errorf("drain client: %v", err)
			}
		})
	}
}
