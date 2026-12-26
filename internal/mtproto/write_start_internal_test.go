package mtproto

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/tg"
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
// hook runs after that, before each write of the message.
func TestWriteStartHookRunsAtSocketWrite(t *testing.T) {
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
	starter, ok := conn.(writeStarter)
	if !ok {
		t.Fatalf("%T cannot tell when a write starts", conn)
	}
	watch := func(beforeLastByte bool) {
		t.Helper()
		if !starter.watchWrites(func() { sock.events = append(sock.events, "hook") }, beforeLastByte) {
			t.Fatal("writes are not watched")
		}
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

	watch(false)
	// The length and the payload are written apart.
	got := send()
	if want := []string{"hook", "write", "hook", "write"}; len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) || slices.Index(got, "hook") < 1 {
		t.Errorf("events = %v, want the deadline and then %v", got, want)
	}
	// Each write keeps its last byte until after the hook.
	watch(true)
	got = send()
	if want := []string{"write", "hook", "write", "write", "hook", "write"}; len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) {
		t.Errorf("events with the last byte held = %v, want %v", got, want)
	}
	starter.watchWrites(nil, false)
	if got := send(); slices.Contains(got, "hook") {
		t.Errorf("events after the watch ended = %v, want no hook", got)
	}

	if err := serverSide.Close(); err != nil {
		t.Errorf("close server: %v", err)
	}
	if err := <-drained; err != nil {
		t.Errorf("drain client: %v", err)
	}
}

// gatedWriteConn stalls its writes while gate is set.
type gatedWriteConn struct {
	net.Conn

	gate atomic.Pointer[chan struct{}]
}

func (c *gatedWriteConn) Write(p []byte) (int, error) {
	if gate := c.gate.Load(); gate != nil {
		<-*gate
	}
	return c.Conn.Write(p)
}

// oneConnListener hands out one connection and then waits to be closed.
type oneConnListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return &net.TCPAddr{} }

// A WebSocket message can wait behind a control frame for the library's frame
// lock. It has not started to reach the socket until it gets that lock, and a
// control frame is not part of it.
func TestWebSocketWriteStartHookWaitsForFrameLock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		clientPipe, serverPipe := net.Pipe()
		socket := &gatedWriteConn{Conn: serverPipe}
		accepted := &webSocketAcceptedConn{Conn: socket}
		listener := &oneConnListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
		listener.conns <- accepted
		upgraded, stop := make(chan *websocket.Conn, 1), make(chan struct{})
		httpServer := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("accept WebSocket: %v", err)
			}
			upgraded <- ws
			<-stop
		})}
		served := make(chan error, 1)
		go func() { served <- httpServer.Serve(listener) }()
		httpTransport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientPipe, nil
		}}
		client, response, err := websocket.Dial(ctx, "ws://server", &websocket.DialOptions{HTTPClient: &http.Client{Transport: httpTransport}})
		if err != nil {
			t.Fatalf("dial WebSocket: %v", err)
		}
		if response.Body != nil {
			t.Cleanup(func() {
				if err := response.Body.Close(); err != nil && !isDisconnect(err) {
					t.Logf("close upgrade response: %v", err)
				}
			})
		}
		ws := <-upgraded
		headerSent := make(chan error, 1)
		go func() { headerSent <- client.Write(ctx, websocket.MessageBinary, codec.IntermediateClientStart[:]) }()
		conn, err := New(exchange.PrivateKey{}, 2, nil, nil, nil).detectCodec(websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
		if err != nil {
			t.Fatalf("detect codec: %v", err)
		}
		if err := <-headerSent; err != nil {
			t.Fatalf("send codec header: %v", err)
		}
		transport := webSocketDrainConn{Conn: conn, socket: ws, writes: &accepted.writes}
		// Both ends read, so that pings are answered and messages delivered.
		clientDone, serverDone := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(clientDone)
			for {
				if _, _, err := client.Read(ctx); err != nil {
					return
				}
			}
		}()
		go func() {
			defer close(serverDone)
			var b bin.Buffer
			if err := transport.Recv(ctx, &b); err == nil {
				t.Error("received a message the client never sent")
			}
		}()
		ping := func() <-chan error {
			done := make(chan error, 1)
			go func() { done <- client.Ping(ctx) }()
			return done
		}
		var writes atomic.Int32
		watch := func(beforeLastByte bool) {
			if !transport.watchWrites(func() { writes.Add(1) }, beforeLastByte) {
				t.Fatal("writes are not watched")
			}
		}

		watch(false)
		if err := <-ping(); err != nil {
			t.Fatalf("ping: %v", err)
		}
		if got := writes.Load(); got != 0 {
			t.Errorf("a pong ran the hook %d times, want 0", got)
		}
		transport.watchWrites(nil, false)

		release := make(chan struct{})
		socket.gate.Store(&release)
		pinged := ping() // its pong holds the frame lock at the stalled socket
		synctest.Wait()
		watch(false)
		send := func() <-chan error {
			done := make(chan error, 1)
			go func() {
				var b bin.Buffer
				b.PutInt32(1)
				done <- transport.Send(ctx, &b)
			}()
			return done
		}
		sent := send()
		synctest.Wait()
		if got := writes.Load(); got != 0 {
			t.Errorf("hook ran %d times while the message waits for the frame lock, want 0", got)
		}
		socket.gate.Store(nil)
		close(release)
		if err := <-sent; err != nil {
			t.Fatalf("send: %v", err)
		}
		if got := writes.Load(); got != 2 {
			t.Errorf("hook ran %d times, want once for the length and once for the payload", got)
		}
		if err := <-pinged; err != nil {
			t.Errorf("ping behind the stalled socket: %v", err)
		}

		// With the last byte held, a stalled message has not run the hook.
		release = make(chan struct{})
		socket.gate.Store(&release)
		watch(true)
		writes.Store(0)
		sent = send()
		synctest.Wait()
		if got := writes.Load(); got != 0 {
			t.Errorf("hook ran %d times while the message is stalled, want 0", got)
		}
		socket.gate.Store(nil)
		close(release)
		if err := <-sent; err != nil {
			t.Fatalf("send with the last byte held: %v", err)
		}
		if got := writes.Load(); got != 2 {
			t.Errorf("hook ran %d times with the last byte held, want 2", got)
		}

		if err := client.CloseNow(); err != nil && !isDisconnect(err) {
			t.Logf("close client: %v", err)
		}
		<-clientDone
		<-serverDone
		if err := ws.CloseNow(); err != nil && !isDisconnect(err) {
			t.Logf("close server WebSocket: %v", err)
		}
		close(stop)
		if err := httpServer.Close(); err != nil {
			t.Errorf("close HTTP server: %v", err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve = %v, want the server closed", err)
		}
		httpTransport.CloseIdleConnections()
	})
}

// chunkGateConn pauses between the first chunk of a large message and the rest.
type chunkGateConn struct {
	net.Conn

	armed         atomic.Bool
	held, release chan struct{}
}

func (c *chunkGateConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	// The library's write buffer comes from net/http and holds 4 KiB, and a
	// reply's writes keep their last byte back.
	if len(p) == 4<<10-1 && p[0] == webSocketBinaryFrame && c.armed.CompareAndSwap(true, false) {
		close(c.held)
		<-c.release
	}
	return n, err
}

// A client cannot have a WebSocket reply until the last chunk of its frame is
// written. A frame received between chunks is queued behind the reply.
func TestFrameReadBetweenWebSocketReplyChunksIsQueued(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	clientPipe, serverPipe := net.Pipe()
	socket := &chunkGateConn{Conn: serverPipe, held: make(chan struct{}), release: make(chan struct{})}
	accepted := &webSocketAcceptedConn{Conn: socket}
	listener := &oneConnListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
	listener.conns <- accepted
	upgraded, stop := make(chan *websocket.Conn, 1), make(chan struct{})
	httpServer := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept WebSocket: %v", err)
		}
		upgraded <- ws
		<-stop
	})}
	httpServed := make(chan error, 1)
	go func() { httpServed <- httpServer.Serve(listener) }()
	httpTransport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return clientPipe, nil
	}}
	client, response, err := websocket.Dial(ctx, "ws://server", &websocket.DialOptions{HTTPClient: &http.Client{Transport: httpTransport}})
	if err != nil {
		t.Fatalf("dial WebSocket: %v", err)
	}
	if response.Body != nil {
		t.Cleanup(func() {
			if err := response.Body.Close(); err != nil && !isDisconnect(err) {
				t.Logf("close upgrade response: %v", err)
			}
		})
	}
	client.SetReadLimit(-1)
	ws := <-upgraded

	const firstID, nextID, ackID = 1 << 32, 2 << 32, 3 << 32
	key := ackTestKey()
	keys := &logoutReadAheadAckStore{key: key}
	keys.user.Store(7)
	ran := make(chan int64, 1) // the user the next frame ran as
	server := New(exchange.PrivateKey{}, 2, keys, HandlerFunc(func(c *Conn, req *Request) error {
		if req.MsgID == nextID {
			ran <- req.UserID
			return c.SendResult(req, &tg.BoolTrue{})
		}
		socket.armed.Store(true)
		return c.SendResult(req, &tg.DataJSON{Data: strings.Repeat("a", 8<<10)})
	}), nil)

	headerSent := make(chan error, 1)
	go func() { headerSent <- client.Write(ctx, websocket.MessageBinary, codec.IntermediateClientStart[:]) }()
	conn, err := server.detectCodec(websocket.NetConn(context.Background(), ws, websocket.MessageBinary))
	if err != nil {
		t.Fatalf("detect codec: %v", err)
	}
	if err := <-headerSent; err != nil {
		t.Fatalf("send codec header: %v", err)
	}
	wire := webSocketDrainConn{Conn: conn, socket: ws, shutdown: server.shutdown, writes: &accepted.writes}
	served := make(chan error, 1)
	go func() {
		served <- server.serveConnModeWithDiagnostics(ctx, ctx, wire, netip.Addr{}, nil, nil, true, server.handler, nil)
	}()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		for {
			if _, _, err := client.Read(ctx); err != nil {
				return
			}
		}
	}()
	send := func(msgID int64, body bin.Encoder) {
		t.Helper()
		frame := ackTestFrame(t, key, msgID, body)
		message := binary.LittleEndian.AppendUint32(nil, uint32(len(frame))) //nolint:gosec // small test frame
		if err := client.Write(ctx, websocket.MessageBinary, append(message, frame...)); err != nil {
			t.Fatalf("send frame: %v", err)
		}
	}

	send(firstID, &tg.HelpGetConfigRequest{})
	select {
	case <-socket.held:
	case <-ctx.Done():
		t.Fatal("the reply was not written in chunks")
	}
	// Another connection unbinds the key; no eviction reaches this one.
	keys.user.Store(0)
	send(nextID, &tg.HelpGetConfigRequest{})
	// The reader takes this only once it has stamped the frame above.
	send(ackID, &mt.MsgsAck{MsgIDs: []int64{1}})
	close(socket.release)

	select {
	case user := <-ran:
		t.Errorf("queued frame ran as user %d, want a silent close", user)
		if err := client.CloseNow(); err != nil && !isDisconnect(err) {
			t.Logf("close client: %v", err)
		}
		if err := <-served; err != nil {
			t.Logf("serve after the client left: %v", err)
		}
	case err := <-served:
		if err != nil {
			t.Errorf("serve = %v, want a silent close", err)
		}
		if len(ran) != 0 {
			t.Error("queued frame ran")
		}
	}

	<-clientDone
	if err := client.CloseNow(); err != nil && !isDisconnect(err) {
		t.Logf("close client: %v", err)
	}
	if err := ws.CloseNow(); err != nil && !isDisconnect(err) {
		t.Logf("close server WebSocket: %v", err)
	}
	close(stop)
	if err := httpServer.Close(); err != nil {
		t.Errorf("close HTTP server: %v", err)
	}
	if err := <-httpServed; !errors.Is(err, http.ErrServerClosed) {
		t.Errorf("serve = %v, want the server closed", err)
	}
	httpTransport.CloseIdleConnections()
}
