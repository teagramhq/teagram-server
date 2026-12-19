package mtproto_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/mtproxy"
	"github.com/gotd/td/mtproxy/obfuscator"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"

	"github.com/teagramhq/teagram-server/internal/discovery"
	"github.com/teagramhq/teagram-server/internal/mtproto"
)

func TestServeWebSocketHandlesMessageBoundaries(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		packed bool
		want   int
	}{
		{name: "split packet", want: 1},
		{name: "two packets in one message", packed: true, want: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
			if err != nil {
				t.Fatalf("rsa key: %v", err)
			}
			seen := make(chan netip.Addr, tt.want)
			handler := mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
				seen <- req.ClientAddr
				return c.SendResult(req, &tg.BoolTrue{})
			})
			srv := mtproto.New(
				exchange.PrivateKey{RSA: rsaKey},
				2,
				mtproto.NewMemoryAuthKeyStore(),
				handler,
				nil,
			)
			mtproto.SetExchangePQForTest(srv)

			ln := mustListenTCP(t, ctx, "127.0.0.1:0")
			srvCtx, stopServer := context.WithCancel(ctx)
			served := make(chan error, 1)
			go func() { served <- srv.ServeWebSocket(srvCtx, ln) }()
			t.Cleanup(func() {
				stopServer()
				if err := <-served; err != nil {
					t.Errorf("serve websocket: %v", err)
				}
			})

			ws, err := dialWebSocket(ctx, ln.Addr().String())
			if err != nil {
				t.Fatalf("dial websocket: %v", err)
			}
			t.Cleanup(func() { closeWebSocket(t, ws) })

			stream := websocket.NetConn(ctx, ws, websocket.MessageBinary)
			boundary := &webSocketBoundaryConn{Conn: stream, splitHeader: true}
			obfs := obfuscator.Obfuscated2(rand.Reader, boundary)
			if err := obfs.Handshake(codec.Abridged{}.ObfuscatedTag(), 2, mtproxy.Secret{}); err != nil {
				t.Fatalf("obfuscation handshake: %v", err)
			}
			client, err := transport.NewProtocol(func() transport.Codec {
				return codec.NoHeader{Codec: codec.Abridged{}}
			}).Handshake(obfs)
			if err != nil {
				t.Fatalf("transport handshake: %v", err)
			}
			result, err := exchange.NewExchanger(client, 2).
				Client([]exchange.PublicKey{exchange.PrivateKey{RSA: rsaKey}.Public()}).
				Run(ctx)
			if err != nil {
				t.Fatalf("auth-key exchange: %v", err)
			}

			if tt.packed {
				boundary.bufferWrites = true
			} else {
				boundary.splitPacket = true
			}
			for i := range tt.want {
				frame := clientFrame(t, result.AuthKey, 42, int64(i+1)<<32, &tg.HelpGetConfigRequest{})
				if err := client.Send(ctx, &bin.Buffer{Buf: slices.Clone(frame)}); err != nil {
					t.Fatalf("send frame %d: %v", i, err)
				}
			}
			if tt.packed {
				if err := boundary.Flush(); err != nil {
					t.Fatalf("flush packed frames: %v", err)
				}
			} else if boundary.splitPacket {
				t.Fatal("abridged length prefix and body were not separate writes")
			}

			gotResults := 0
			clientCipher := crypto.NewClientCipher(crypto.DefaultRand())
			for gotResults < tt.want {
				var in bin.Buffer
				if err := client.Recv(ctx, &in); err != nil {
					t.Fatalf("recv response: %v", err)
				}
				message, err := clientCipher.DecryptFromBuffer(result.AuthKey, &in)
				if err != nil {
					t.Fatalf("decrypt response: %v", err)
				}
				body := &bin.Buffer{Buf: message.MessageDataWithPadding[:message.MessageDataLen]}
				id, err := body.PeekID()
				if err != nil {
					t.Fatalf("peek response id: %v", err)
				}
				if id == mt.NewSessionCreatedTypeID {
					continue
				}
				var result proto.Result
				if err := result.Decode(body); err != nil {
					t.Fatalf("decode rpc result: %v", err)
				}
				var value tg.BoolTrue
				if err := value.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
					t.Fatalf("decode rpc value: %v", err)
				}
				gotResults++
			}

			for range tt.want {
				select {
				case addr := <-seen:
					if !addr.IsValid() {
						t.Error("handler saw an invalid WebSocket peer address")
					}
				case <-ctx.Done():
					t.Fatal("request did not reach handler")
				}
			}
		})
	}
}

func TestServeWebSocketUsesProxyAddress(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	base := mustListenTCP(t, ctx, "127.0.0.1:0")
	ln := &webSocketPreludeListener{
		Listener: base,
		header:   proxyV2Header(proxyCmdProxy, netip.MustParseAddr("203.0.113.9")),
	}
	key := rebindTestKey()
	seen := make(chan netip.Addr, 1)
	keys := mtproto.NewMemoryAuthKeyStore()
	if err := keys.Save(ctx, key); err != nil {
		t.Fatalf("save auth key: %v", err)
	}
	srv := mtproto.New(
		exchange.PrivateKey{},
		2,
		keys,
		mtproto.HandlerFunc(func(_ *mtproto.Conn, req *mtproto.Request) error {
			seen <- req.ClientAddr
			return nil
		}),
		nil,
	)
	srv.TrustProxyV2Headers(loopback)
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	ws, err := dialWebSocket(ctx, base.Addr().String())
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	t.Cleanup(func() { closeWebSocket(t, ws) })
	client, err := transport.Intermediate.Handshake(websocket.NetConn(ctx, ws, websocket.MessageBinary))
	if err != nil {
		t.Fatalf("transport handshake: %v", err)
	}
	frame := clientFrame(t, key, 42, int64(1)<<32, &tg.HelpGetConfigRequest{})
	if err := client.Send(ctx, &bin.Buffer{Buf: slices.Clone(frame)}); err != nil {
		t.Fatalf("send frame: %v", err)
	}
	select {
	case got := <-seen:
		if got != netip.MustParseAddr("203.0.113.9") {
			t.Fatalf("handler saw %s, want PROXY address 203.0.113.9", got)
		}
	case <-ctx.Done():
		t.Fatal("request did not reach handler")
	}
}

func TestServeWebSocketProxyAddressDoesNotBlockNextAccept(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	base := mustListenTCP(t, ctx, "127.0.0.1:0")
	accepted := make(chan struct{}, 1)
	ln := &webSocketPreludeListener{
		Listener:        base,
		header:          proxyV2Header(proxyCmdProxy, netip.MustParseAddr("203.0.113.9")),
		accepted:        accepted,
		skipFirstHeader: true,
	}
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	srv.TrustProxyV2Headers(loopback)
	srv.SetHandshakeTimeout(time.Second)
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	silent, err := (&net.Dialer{}).DialContext(ctx, "tcp", base.Addr().String())
	if err != nil {
		t.Fatalf("dial silent peer: %v", err)
	}
	t.Cleanup(func() {
		if err := silent.Close(); err != nil {
			t.Logf("close silent peer: %v", err)
		}
	})
	select {
	case <-accepted:
	case <-ctx.Done():
		t.Fatal("server never accepted the silent peer")
	}

	healthyCtx, stopHealthy := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stopHealthy()
	healthy, err := dialWebSocket(healthyCtx, base.Addr().String())
	if err != nil {
		t.Fatalf("healthy peer handshake blocked behind silent peer: %v", err)
	}
	closeWebSocket(t, healthy)
}

func TestServeWebSocketNegotiationUsesOneBudget(t *testing.T) {
	t.Parallel()

	const (
		handshakeBudget          = time.Second
		slowHandshakeDelay       = 400 * time.Millisecond
		healthyPeerDeadlineAfter = 1200 * time.Millisecond
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	base := mustListenTCP(t, ctx, "127.0.0.1:0")
	accepted := make(chan time.Time, 1)
	ln := &timestampWebSocketListener{Listener: base, accepted: accepted}
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	srv.SetHandshakeTimeout(handshakeBudget)
	if err := srv.SetPreAuthLimits(mtproto.PreAuthLimits{MaxConns: 1}); err != nil {
		t.Fatalf("set pre-auth limits: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	first, err := (&net.Dialer{}).DialContext(ctx, "tcp", base.Addr().String())
	if err != nil {
		t.Fatalf("dial slow peer: %v", err)
	}
	t.Cleanup(func() {
		if err := first.Close(); err != nil {
			t.Logf("close slow peer: %v", err)
		}
	})
	var acceptedAt time.Time
	select {
	case acceptedAt = <-accepted:
	case <-ctx.Done():
		t.Fatal("server never accepted the slow peer")
	}
	request := rawWebSocketHandshake()
	if _, err := first.Write(request[:len(request)-2]); err != nil {
		t.Fatalf("write partial raw WebSocket handshake: %v", err)
	}
	time.Sleep(slowHandshakeDelay)
	if _, err := first.Write(request[len(request)-2:]); err != nil {
		t.Fatalf("finish raw WebSocket handshake: %v", err)
	}
	if err := readRawWebSocketHandshake(first); err != nil {
		t.Fatalf("read slow peer handshake: %v", err)
	}
	if _, err := first.Write([]byte{0x82, 0x81, 0, 0, 0, 0, 0}); err != nil {
		t.Fatalf("write partial transport frame: %v", err)
	}

	healthyPeerDeadline := acceptedAt.Add(healthyPeerDeadlineAfter)
	dialCtx, stopDial := context.WithDeadline(ctx, healthyPeerDeadline)
	defer stopDial()
	var healthy *websocket.Conn
	var healthyConnectedAt time.Time
	for {
		healthy, err = dialWebSocket(dialCtx, base.Addr().String())
		if err == nil {
			healthyConnectedAt = time.Now()
			break
		}
		select {
		case <-dialCtx.Done():
			t.Fatalf("slot was not released within one negotiation budget: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer closeWebSocket(t, healthy)
	if healthyConnectedAt.After(healthyPeerDeadline) {
		t.Fatalf("healthy peer completed HTTP upgrade at %s, want by %s after acceptance",
			healthyConnectedAt.Sub(acceptedAt), healthyPeerDeadlineAfter)
	}
}

func TestServeWebSocketOriginPolicy(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name           string
		origin         string
		originPatterns []string
		sameHost       bool
		wantError      bool
	}{
		{name: "absent", wantError: false},
		{name: "allowed", origin: "https://web.telegram.org", originPatterns: []string{"https://web.telegram.org"}, wantError: false},
		{name: "unlisted", origin: "https://evil.example", wantError: true},
		{name: "same-host-unset", sameHost: true, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ln := mustListenTCP(t, ctx, "127.0.0.1:0")
			srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
			srv.SetWebSocketOriginPatterns(tt.originPatterns)
			served := make(chan error, 1)
			go func() { served <- srv.ServeWebSocket(ctx, ln) }()
			t.Cleanup(func() {
				cancel()
				if err := <-served; err != nil {
					t.Errorf("serve websocket: %v", err)
				}
			})

			origin := tt.origin
			if tt.sameHost {
				origin = "http://" + ln.Addr().String()
			}
			ws, err := dialWebSocketOrigin(ctx, ln.Addr().String(), origin)
			if tt.wantError {
				if err == nil {
					closeWebSocket(t, ws)
					t.Fatal("unlisted WebSocket origin was accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("headerless WebSocket handshake: %v", err)
			}
			closeWebSocket(t, ws)
		})
	}
}

func TestServeWebSocketBrowserOnlyPolicy(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		browserOnly bool
		origin      string
		patterns    []string
		wantStatus  int
		wantPolicy  string
	}{
		{name: "disabled accepts native clients", patterns: []string{"https://web.teagram.io"}, wantStatus: http.StatusSwitchingProtocols},
		{name: "disabled keeps unlisted origin refusal unmarked", origin: "https://evil.example", patterns: []string{"https://web.teagram.io"}, wantStatus: http.StatusForbidden},
		{name: "enabled marks missing origin refusal", browserOnly: true, patterns: []string{"https://web.teagram.io"}, wantStatus: http.StatusForbidden, wantPolicy: "browser-only"},
		{name: "enabled marks unlisted origin refusal", browserOnly: true, origin: "https://evil.example", patterns: []string{"https://web.teagram.io"}, wantStatus: http.StatusForbidden, wantPolicy: "browser-only"},
		{name: "enabled accepts allow-listed origin", browserOnly: true, origin: "https://web.teagram.io", patterns: []string{"https://web.teagram.io"}, wantStatus: http.StatusSwitchingProtocols},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ln := mustListenTCP(t, ctx, "127.0.0.1:0")
			var handlerCalls atomic.Int32
			handler := mtproto.HandlerFunc(func(_ *mtproto.Conn, _ *mtproto.Request) error {
				handlerCalls.Add(1)
				return nil
			})
			server := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), handler, nil)
			server.SetWebSocketOriginPatterns(tt.patterns)
			if tt.browserOnly {
				setter, ok := any(server).(interface{ SetWebSocketBrowserOnly(bool) error })
				if !ok {
					t.Fatal("server does not support browser-only WebSocket policy")
				}
				if err := setter.SetWebSocketBrowserOnly(true); err != nil {
					t.Fatalf("set browser-only WebSocket policy: %v", err)
				}
			}
			served := make(chan error, 1)
			go func() { served <- server.ServeWebSocket(ctx, ln) }()
			t.Cleanup(func() {
				cancel()
				if err := <-served; err != nil {
					t.Errorf("serve websocket: %v", err)
				}
			})

			var headers http.Header
			if tt.origin != "" {
				headers = http.Header{"Origin": []string{tt.origin}}
			}
			ws, resp, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/apiws", &websocket.DialOptions{
				HTTPHeader:   headers,
				Subprotocols: []string{"binary"},
			})
			if tt.wantStatus == http.StatusSwitchingProtocols {
				if err != nil {
					t.Fatalf("WebSocket handshake: %v", err)
				}
				if ws == nil {
					t.Fatal("WebSocket handshake returned no session")
				}
				closeWebSocket(t, ws)
			} else {
				if err == nil {
					closeWebSocket(t, ws)
					t.Fatal("disallowed WebSocket origin was accepted")
				}
				if resp == nil {
					t.Fatalf("WebSocket refusal returned no HTTP response: %v", err)
				}
				if resp.StatusCode != tt.wantStatus {
					t.Errorf("WebSocket refusal status = %d, want %d", resp.StatusCode, tt.wantStatus)
				}
				if got := resp.Header.Get("Teagram-Client-Policy"); got != tt.wantPolicy {
					t.Errorf("Teagram-Client-Policy = %q, want %q", got, tt.wantPolicy)
				}
			}
			if resp != nil && resp.Body != nil {
				if err := resp.Body.Close(); err != nil {
					t.Errorf("close HTTP response body: %v", err)
				}
			}
			if got := handlerCalls.Load(); got != 0 {
				t.Errorf("MTProto handler calls = %d, want 0 before a client frame", got)
			}
		})
	}
}

func TestServePublicWebSocketBrowserOnlyPolicy(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ln := mustListenTCP(t, ctx, "127.0.0.1:0")
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate server RSA key: %v", err)
	}
	doc, err := discovery.NewDocument("configured.example.test:443", 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build discovery document: %v", err)
	}
	var handlerCalls atomic.Int32
	handler := mtproto.HandlerFunc(func(_ *mtproto.Conn, _ *mtproto.Request) error {
		handlerCalls.Add(1)
		return nil
	})
	server := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), handler, nil)
	served := make(chan error, 1)
	go func() {
		served <- server.ServePublicWebSocketWithCFConnectingIPAndBrowserOnly(
			ctx, ln, handler, []string{"https://web.teagram.io"}, doc, true,
		)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve public websocket: %v", err)
		}
	})

	discoveryRequest, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		"http://"+ln.Addr().String()+"/.well-known/teagramd/client",
		nil,
	)
	if err != nil {
		t.Fatalf("build public discovery request: %v", err)
	}
	discoveryRequest.Header.Set("Cf-Connecting-Ip", "203.0.113.7")
	discoveryResponse, err := http.DefaultClient.Do(discoveryRequest)
	if err != nil {
		t.Fatalf("get public discovery: %v", err)
	}
	var servedDocument discovery.Document
	decodeErr := json.NewDecoder(discoveryResponse.Body).Decode(&servedDocument)
	closeErr := discoveryResponse.Body.Close()
	if decodeErr != nil {
		t.Fatalf("decode public discovery: %v", decodeErr)
	}
	if closeErr != nil {
		t.Fatalf("close public discovery response: %v", closeErr)
	}
	if discoveryResponse.StatusCode != http.StatusOK {
		t.Fatalf("public discovery status = %d, want %d", discoveryResponse.StatusCode, http.StatusOK)
	}
	if !servedDocument.WebSocket.BrowserOnly || servedDocument.MTProto.Endpoint != "configured.example.test:443" {
		t.Fatalf("public discovery document = %+v, want browser-only with the MTProto binding", servedDocument)
	}

	ws, resp, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/apiws", &websocket.DialOptions{
		Subprotocols: []string{"binary"},
	})
	if err == nil {
		closeWebSocket(t, ws)
		t.Fatal("public listener accepted a request without Origin")
	}
	if resp == nil {
		t.Fatalf("public WebSocket refusal returned no HTTP response: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("public WebSocket refusal status = %d, want %d", resp.StatusCode, http.StatusForbidden)
	}
	if got := resp.Header.Get("Teagram-Client-Policy"); got != "browser-only" {
		t.Errorf("public Teagram-Client-Policy = %q, want browser-only", got)
	}
	if resp.Body != nil {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close refusal body: %v", err)
		}
	}

	ws, resp, err = websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/apiws", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Origin":           []string{"https://web.teagram.io"},
			"CF-Connecting-Ip": []string{"203.0.113.7"},
		},
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		t.Fatalf("allow-listed public WebSocket handshake: %v", err)
	}
	if ws == nil {
		t.Fatal("allow-listed public handshake returned no WebSocket session")
	}
	closeWebSocket(t, ws)
	if resp != nil && resp.Body != nil {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close successful response body: %v", err)
		}
	}
	if got := handlerCalls.Load(); got != 0 {
		t.Errorf("MTProto handler calls = %d, want 0 before a client frame", got)
	}
}

func TestServeWebSocketWithHandlerUsesListenerOriginPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	ln := mustListenTCP(t, ctx, "127.0.0.1:0")
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate server RSA key: %v", err)
	}
	tailnetHandler := mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
		return c.SendResult(req, &tg.NearestDC{Country: "tailnet"})
	})
	srv := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), tailnetHandler, nil)
	mtproto.SetExchangePQForTest(srv)
	srv.SetWebSocketOriginPatterns([]string{"https://tailnet.teagram.io"})
	publicHandler := mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
		return c.SendResult(req, &tg.NearestDC{Country: "public"})
	})

	server, ok := any(srv).(interface {
		ServeWebSocketWithHandler(context.Context, net.Listener, mtproto.Handler, []string) error
	})
	if !ok {
		t.Fatal("server does not support listener-scoped WebSocket handlers")
	}
	served := make(chan error, 1)
	go func() {
		served <- server.ServeWebSocketWithHandler(ctx, ln, publicHandler, []string{"https://web.teagram.io"})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve public websocket: %v", err)
		}
	})

	ws, err := dialWebSocketOrigin(ctx, ln.Addr().String(), "https://web.teagram.io")
	if err != nil {
		t.Fatalf("public origin handshake: %v", err)
	}
	client, err := transport.Intermediate.Handshake(websocket.NetConn(ctx, ws, websocket.MessageBinary))
	if err != nil {
		t.Fatalf("intermediate transport handshake: %v", err)
	}
	result, err := exchange.NewExchanger(client, 2).
		Client([]exchange.PublicKey{exchange.PrivateKey{RSA: rsaKey}.Public()}).
		Run(ctx)
	if err != nil {
		t.Fatalf("auth-key exchange: %v", err)
	}
	frame := clientFrame(t, result.AuthKey, 42, 1<<32, &tg.HelpGetNearestDCRequest{})
	if err := client.Send(ctx, &bin.Buffer{Buf: frame}); err != nil {
		t.Fatalf("send RPC: %v", err)
	}
	clientCipher := crypto.NewClientCipher(crypto.DefaultRand())
	for {
		var wire bin.Buffer
		if err := client.Recv(ctx, &wire); err != nil {
			t.Fatalf("receive RPC response: %v", err)
		}
		message, err := clientCipher.DecryptFromBuffer(result.AuthKey, &wire)
		if err != nil {
			t.Fatalf("decrypt RPC response: %v", err)
		}
		var rpcResult proto.Result
		if err := rpcResult.Decode(&bin.Buffer{Buf: message.Data()}); err != nil || rpcResult.RequestMessageID != 1<<32 {
			continue
		}
		var got tg.NearestDC
		if err := got.Decode(&bin.Buffer{Buf: rpcResult.Result}); err != nil {
			t.Fatalf("decode nearest DC response: %v", err)
		}
		if got.Country != "public" {
			t.Fatalf("public listener returned country %q, want public", got.Country)
		}
		break
	}
	closeWebSocket(t, ws)

	ws, err = dialWebSocketOrigin(ctx, ln.Addr().String(), "https://tailnet.teagram.io")
	if err == nil {
		closeWebSocket(t, ws)
		t.Fatal("public listener accepted the tailnet listener origin")
	}
}

func TestPublicWebSocketUsesCFConnectingIPForRequests(t *testing.T) {
	t.Parallel()

	rsaKey := cloudflareTestRSAKey(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	listener := mustListenTCP(t, ctx, "127.0.0.1:0")
	doc, err := discovery.NewDocument("public.example.test:443", 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build public discovery document: %v", err)
	}
	gotAddr := make(chan netip.Addr, 1)
	handler := mtproto.HandlerFunc(func(_ *mtproto.Conn, req *mtproto.Request) error {
		gotAddr <- req.ClientAddr
		return nil
	})
	server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	mtproto.SetExchangePQForTest(server)
	serveCloudflarePublicWebSocket(t, ctx, server, listener, handler, doc)

	for _, tt := range []struct {
		name string
		addr string
		want netip.Addr
	}{
		{name: "IPv4", addr: "198.51.100.31", want: netip.MustParseAddr("198.51.100.31")},
		{name: "IPv4-mapped IPv6", addr: "::ffff:198.51.100.31", want: netip.MustParseAddr("198.51.100.31")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			ws, status, err := dialWebSocketWithHeaders(requestCtx, listener.Addr().String(), http.Header{
				"CF-Connecting-IP": []string{tt.addr},
				"X-Forwarded-For":  []string{"203.0.113.99"},
			})
			if err != nil {
				if status != 0 {
					t.Fatalf("public WebSocket handshake: %v (HTTP %d)", err, status)
				}
				t.Fatalf("public WebSocket handshake: %v", err)
			}
			defer closeWebSocket(t, ws)

			sendAddressProbe(t, requestCtx, ws, rsaKey)
			select {
			case got := <-gotAddr:
				if got != tt.want {
					t.Errorf("public request address = %s, want %s after parsing %q", got, tt.want, tt.addr)
				}
			case <-requestCtx.Done():
				t.Fatal("public request did not reach the handler")
			}
		})
	}
}

func TestPublicWebSocketUsesCFConnectingIPWhenProxyCIDRsAreUnset(t *testing.T) {
	t.Parallel()

	rsaKey := cloudflareTestRSAKey(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	listener := mustListenTCP(t, ctx, "127.0.0.1:0")
	peer := netip.MustParseAddr("172.18.0.1")
	forwarded := netip.MustParseAddr("198.51.100.91")
	listener = &reportedPeerListener{Listener: listener, peer: &net.TCPAddr{IP: peer.AsSlice(), Port: 34567}}
	doc, err := discovery.NewDocument("public.example.test:443", 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build public discovery document: %v", err)
	}
	var logs bytes.Buffer
	server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), nil,
		slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := server.SetDiscoveryLimits(mtproto.DiscoveryLimits{MaxRequestsPerNet: 1, PerNetWindow: time.Minute}); err != nil {
		t.Fatalf("set discovery limits: %v", err)
	}
	request := func(clientIP string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/.well-known/teagramd/client", nil)
		if err != nil {
			t.Fatalf("build discovery request: %v", err)
		}
		req.Header.Set("Cf-Connecting-Ip", clientIP)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET discovery for %s: %v", clientIP, err)
		}
		defer func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close discovery response: %v", err)
			}
		}()
		return resp.StatusCode
	}
	serveCloudflarePublicWebSocket(t, ctx, server, listener, mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error { return nil }), doc)
	if got := request(forwarded.String()); got != http.StatusOK {
		t.Fatalf("first forwarded client discovery status = %d, want 200", got)
	}
	if got := request("198.51.100.92"); got != http.StatusOK {
		t.Fatalf("second forwarded client discovery status = %d, want 200 for a distinct client behind peer %s", got, peer)
	}
	if got := request(forwarded.String()); got != http.StatusTooManyRequests {
		t.Fatalf("repeated forwarded client discovery status = %d, want 429", got)
	}
	for _, want := range []string{"trusted forwarded client address", "peer_addr=172.18.0.1", "source=CF-Connecting-IP", "client_addr=198.51.100.91"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("trust decision log does not contain %q:\n%s", want, logs.String())
		}
	}
}

func TestPublicWebSocketRestrictsCFConnectingIPToConfiguredProxyCIDRs(t *testing.T) {
	t.Parallel()

	rsaKey := cloudflareTestRSAKey(t)
	forwarded := netip.MustParseAddr("198.51.100.91")
	for _, tt := range []struct {
		name         string
		peer         netip.Addr
		secondStatus int
	}{
		{name: "listed peer", peer: netip.MustParseAddr("203.0.113.9"), secondStatus: http.StatusOK},
		{name: "unlisted peer", peer: netip.MustParseAddr("192.0.2.77"), secondStatus: http.StatusTooManyRequests},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			listener := mustListenTCP(t, ctx, "127.0.0.1:0")
			listener = &reportedPeerListener{Listener: listener, peer: &net.TCPAddr{IP: tt.peer.AsSlice(), Port: 34567}}
			doc, err := discovery.NewDocument("public.example.test:443", 2, &rsaKey.PublicKey, false, "")
			if err != nil {
				t.Fatalf("build public discovery document: %v", err)
			}
			var logs bytes.Buffer
			server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), nil,
				slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			server.TrustCFConnectingIPProxies([]netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")})
			if err := server.SetDiscoveryLimits(mtproto.DiscoveryLimits{MaxRequestsPerNet: 1, PerNetWindow: time.Minute}); err != nil {
				t.Fatalf("set discovery limits: %v", err)
			}
			serveCloudflarePublicWebSocket(t, ctx, server, listener, mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error { return nil }), doc)
			request := func(clientIP string) int {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/.well-known/teagramd/client", nil)
				if err != nil {
					t.Fatalf("build discovery request: %v", err)
				}
				req.Header.Set("Cf-Connecting-Ip", clientIP)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("GET discovery for %s: %v\nserver logs:\n%s", clientIP, err, logs.String())
				}
				defer func() {
					if err := resp.Body.Close(); err != nil {
						t.Errorf("close discovery response: %v", err)
					}
				}()
				return resp.StatusCode
			}
			if got := request(forwarded.String()); got != http.StatusOK {
				t.Fatalf("first discovery status = %d, want 200", got)
			}
			if got := request("198.51.100.92"); got != tt.secondStatus {
				t.Errorf("second discovery status = %d, want %d for %s peer %s", got, tt.secondStatus, tt.name, tt.peer)
			}
			warnings := strings.Count(logs.String(), "level=WARN")
			if tt.name == "unlisted peer" {
				if warnings != 1 {
					t.Fatalf("emitted %d warnings for two untrusted forwarded addresses, want one per listener per minute:\n%s", warnings, logs.String())
				}
				for _, want := range []string{"public WebSocket", "peer_addr=192.0.2.77"} {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("untrusted forwarded-address warning does not name %q:\n%s", want, logs.String())
					}
				}
				if strings.Contains(logs.String(), forwarded.String()) {
					t.Errorf("untrusted forwarded-address warning exposed the header value:\n%s", logs.String())
				}
			} else if warnings != 0 {
				t.Errorf("trusted proxy emitted an untrusted-address warning:\n%s", logs.String())
			}
		})
	}
}

func TestPublicWebSocketDiscoveryUsesForwardedClientBudgets(t *testing.T) {
	t.Parallel()

	rsaKey := cloudflareTestRSAKey(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	listener := mustListenTCP(t, ctx, "127.0.0.1:0")
	doc, err := discovery.NewDocument("public.example.test:443", 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build public discovery document: %v", err)
	}
	var logs bytes.Buffer
	server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), nil,
		slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := server.SetDiscoveryLimits(mtproto.DiscoveryLimits{
		MaxRequests:       1,
		MaxRequestsPerNet: 1,
		Window:            time.Minute,
		PerNetWindow:      time.Minute,
	}); err != nil {
		t.Fatalf("set discovery limits: %v", err)
	}
	serveCloudflarePublicWebSocket(t, ctx, server, listener, mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error { return nil }), doc)

	request := func(clientIP string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/.well-known/teagramd/client", nil)
		if err != nil {
			t.Fatalf("build discovery request: %v", err)
		}
		req.Header.Set("Cf-Connecting-Ip", clientIP)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET discovery for %s: %v", clientIP, err)
		}
		defer func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close discovery response: %v", err)
			}
		}()
		return resp.StatusCode
	}

	if got := request("198.51.100.101"); got != http.StatusOK {
		t.Fatalf("first client's discovery status = %d, want 200", got)
	}
	if got := request("198.51.100.101"); got != http.StatusTooManyRequests {
		t.Fatalf("exhausted client's discovery status = %d, want 429", got)
	}
	if got := request("198.51.100.102"); got != http.StatusOK {
		t.Fatalf("second client's discovery status = %d, want 200 despite first client's exhausted budget", got)
	}
	if !strings.Contains(logs.String(), "public WebSocket discovery request refused at rate limit") {
		t.Errorf("discovery refusal was not logged:\n%s", logs.String())
	}
}

func TestDefaultWebSocketDiscoveryDoesNotUsePublicBudget(t *testing.T) {
	t.Parallel()

	rsaKey := cloudflareTestRSAKey(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	listener := mustListenTCP(t, ctx, "127.0.0.1:0")
	doc, err := discovery.NewDocument("websocket.example.test:443", 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build discovery document: %v", err)
	}
	server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	if err := server.SetDiscoveryLimits(mtproto.DiscoveryLimits{
		MaxRequests:       1,
		MaxRequestsPerNet: 1,
		Window:            time.Minute,
		PerNetWindow:      time.Minute,
	}); err != nil {
		t.Fatalf("set discovery limits: %v", err)
	}
	if err := server.SetClientDiscoveryDocument(doc); err != nil {
		t.Fatalf("set discovery document: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- server.ServeWebSocket(ctx, listener) }()
	t.Cleanup(func() {
		if err := <-served; err != nil {
			t.Errorf("serve WebSocket: %v", err)
		}
	})

	for i := range 50 {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/.well-known/teagramd/client", nil)
		if err != nil {
			t.Fatalf("build discovery request %d: %v", i+1, err)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatalf("GET discovery request %d: %v", i+1, err)
		}
		if err := response.Body.Close(); err != nil {
			t.Errorf("close discovery response %d: %v", i+1, err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("discovery request %d status = %d, want 200", i+1, response.StatusCode)
		}
	}
}

type reportedPeerListener struct {
	net.Listener

	peer net.Addr
}

func (l *reportedPeerListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return reportedPeerConn{Conn: conn, peer: l.peer}, nil
}

type reportedPeerConn struct {
	net.Conn

	peer net.Addr
}

func (c reportedPeerConn) RemoteAddr() net.Addr { return c.peer }

func TestTailnetWebSocketIgnoresCFConnectingIP(t *testing.T) {
	t.Parallel()

	rsaKey := cloudflareTestRSAKey(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	listener := mustListenTCP(t, ctx, "127.0.0.1:0")
	gotAddr := make(chan netip.Addr, 1)
	handler := mtproto.HandlerFunc(func(_ *mtproto.Conn, req *mtproto.Request) error {
		gotAddr <- req.ClientAddr
		return nil
	})
	server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), handler, nil)
	mtproto.SetExchangePQForTest(server)
	serveWebSocketWithHandler(t, ctx, server, listener, handler, nil)

	ws, _, err := dialWebSocketWithHeaders(ctx, listener.Addr().String(), http.Header{
		"CF-Connecting-IP": []string{"198.51.100.32"},
	})
	if err != nil {
		t.Fatalf("tailnet WebSocket handshake: %v", err)
	}
	defer closeWebSocket(t, ws)

	sendAddressProbe(t, ctx, ws, rsaKey)
	select {
	case got := <-gotAddr:
		if got != netip.MustParseAddr("127.0.0.1") {
			t.Errorf("tailnet request address = %s, want socket peer 127.0.0.1", got)
		}
	case <-ctx.Done():
		t.Fatal("tailnet request did not reach the handler")
	}
}

func TestWebSocketRequestTailnetPathComesFromListenerConfiguration(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		path        mtproto.ListenerPath
		publicAPI   bool
		wantTailnet bool
	}{
		{name: "configured limited listener", path: mtproto.ListenerPathLimited},
		{name: "configured tailnet listener", path: mtproto.ListenerPathTailnet, wantTailnet: true},
		{name: "public listener stays limited", path: mtproto.ListenerPathTailnet, publicAPI: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			listener := mustListenTCP(t, ctx, "127.0.0.1:0")
			key := rebindTestKey()
			keys := mtproto.NewMemoryAuthKeyStore()
			if err := keys.Save(ctx, key); err != nil {
				t.Fatalf("save auth key: %v", err)
			}
			seen := make(chan bool, 1)
			handler := mtproto.HandlerFunc(func(_ *mtproto.Conn, req *mtproto.Request) error {
				seen <- req.Tailnet()
				return nil
			})
			server := mtproto.New(exchange.PrivateKey{}, 2, keys, handler, nil)
			serverCtx, stopServer := context.WithCancel(ctx)
			served := make(chan error, 1)
			if tt.publicAPI {
				if err := server.SetWebSocketListenerPath(tt.path); err != nil {
					t.Fatalf("set default WebSocket listener path: %v", err)
				}
				rsaKey := cloudflareTestRSAKey(t)
				doc, err := discovery.NewDocument("public.example.test:443", 2, &rsaKey.PublicKey, false, "")
				if err != nil {
					t.Fatalf("build public discovery document: %v", err)
				}
				go func() {
					served <- server.ServePublicWebSocketWithCFConnectingIP(serverCtx, listener, handler, nil, doc)
				}()
			} else {
				if err := server.SetWebSocketListenerPath(tt.path); err != nil {
					t.Fatalf("set WebSocket listener path: %v", err)
				}
				go func() { served <- server.ServeWebSocket(serverCtx, listener) }()
			}
			t.Cleanup(func() {
				stopServer()
				if err := <-served; err != nil {
					t.Errorf("serve WebSocket: %v", err)
				}
			})

			ws, _, err := dialWebSocketWithHeaders(ctx, listener.Addr().String(), http.Header{
				"CF-Connecting-IP": []string{"198.51.100.41"},
			})
			if err != nil {
				t.Fatalf("dial WebSocket: %v", err)
			}
			t.Cleanup(func() { closeWebSocket(t, ws) })
			client, err := transport.Intermediate.Handshake(websocket.NetConn(ctx, ws, websocket.MessageBinary))
			if err != nil {
				t.Fatalf("transport handshake: %v", err)
			}
			frame := clientFrame(t, key, 42, int64(1)<<32, &tg.InvokeWithLayerRequest{
				Layer: 100,
				Query: &tg.InitConnectionRequest{
					APIID: 1, DeviceModel: "test", SystemVersion: "1.0", AppVersion: "1.0",
					SystemLangCode: "en", LangCode: "en", Query: &tg.HelpGetConfigRequest{},
				},
			})
			if err := client.Send(ctx, &bin.Buffer{Buf: slices.Clone(frame)}); err != nil {
				t.Fatalf("send frame: %v", err)
			}

			select {
			case got := <-seen:
				if got != tt.wantTailnet {
					t.Errorf("handler saw TailnetPath=%t, want %t from the listener configuration", got, tt.wantTailnet)
				}
			case <-ctx.Done():
				t.Fatal("request did not reach handler")
			}
		})
	}
}

func TestPublicWebSocketRejectsInvalidCFConnectingIP(t *testing.T) {
	t.Parallel()

	rsaKey := cloudflareTestRSAKey(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	listener := mustListenTCP(t, ctx, "127.0.0.1:0")
	doc, err := discovery.NewDocument("public.example.test:443", 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build public discovery document: %v", err)
	}
	server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	serveCloudflarePublicWebSocket(t, ctx, server, listener, mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error { return nil }), doc)

	tests := []struct {
		name    string
		headers http.Header
	}{
		{name: "missing"},
		{name: "spoofed forwarded-for only", headers: http.Header{"X-Forwarded-For": []string{"198.51.100.33"}}},
		{name: "malformed", headers: http.Header{"CF-Connecting-IP": []string{"not-an-ip"}}},
		{name: "zone-scoped IPv6", headers: http.Header{"CF-Connecting-IP": []string{"fe80::1%eth0"}}},
		{name: "multiple addresses", headers: http.Header{"CF-Connecting-IP": []string{"198.51.100.33, 203.0.113.2"}}},
		{name: "duplicate", headers: http.Header{"Cf-Connecting-Ip": []string{"198.51.100.33", "203.0.113.2"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws, status, err := dialWebSocketWithHeaders(ctx, listener.Addr().String(), tt.headers)
			if err == nil {
				closeWebSocket(t, ws)
				t.Fatal("public WebSocket accepted an invalid client address header")
			}
			if status != http.StatusBadRequest {
				t.Fatalf("handshake error = %v, response status = %d; want HTTP 400", err, status)
			}
		})
	}
}

func TestPublicWebSocketPreAuthCapUsesCFConnectingIP(t *testing.T) {
	t.Parallel()

	rsaKey := cloudflareTestRSAKey(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	listener := mustListenTCP(t, ctx, "127.0.0.1:0")
	doc, err := discovery.NewDocument("public.example.test:443", 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build public discovery document: %v", err)
	}
	server := mtproto.New(exchange.PrivateKey{RSA: rsaKey}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	if err := server.SetPreAuthLimits(mtproto.PreAuthLimits{MaxConnsPerNet: 1}); err != nil {
		t.Fatalf("set pre-auth limits: %v", err)
	}
	serveCloudflarePublicWebSocket(t, ctx, server, listener, mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error { return nil }), doc)

	first, _, err := dialWebSocketWithHeaders(ctx, listener.Addr().String(), http.Header{"CF-Connecting-IP": []string{"198.51.100.34"}})
	if err != nil {
		t.Fatalf("first public handshake: %v", err)
	}
	defer closeWebSocket(t, first)

	second, status, err := dialWebSocketWithHeaders(ctx, listener.Addr().String(), http.Header{"CF-Connecting-IP": []string{"198.51.100.34"}})
	if err == nil {
		closeWebSocket(t, second)
		t.Fatal("second connection from the same client network passed the pre-auth cap")
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("same-network handshake error = %v, response status = %d; want HTTP 429", err, status)
	}

	other, _, err := dialWebSocketWithHeaders(ctx, listener.Addr().String(), http.Header{"CF-Connecting-IP": []string{"198.51.100.35"}})
	if err != nil {
		t.Fatalf("different public client network was refused: %v", err)
	}
	defer closeWebSocket(t, other)

	ipv6First, _, err := dialWebSocketWithHeaders(ctx, listener.Addr().String(), http.Header{"CF-Connecting-IP": []string{"2001:db8:1::1"}})
	if err != nil {
		t.Fatalf("first public handshake from IPv6 /64: %v", err)
	}
	defer closeWebSocket(t, ipv6First)

	ipv6Second, status, err := dialWebSocketWithHeaders(ctx, listener.Addr().String(), http.Header{"CF-Connecting-IP": []string{"2001:db8:1::2"}})
	if err == nil {
		closeWebSocket(t, ipv6Second)
		t.Fatal("second connection from the same IPv6 /64 passed the pre-auth cap")
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("same-/64 handshake error = %v, response status = %d; want HTTP 429", err, status)
	}
}

func serveCloudflarePublicWebSocket(t *testing.T, ctx context.Context, server *mtproto.Server, listener net.Listener, handler mtproto.Handler, doc discovery.Document) {
	t.Helper()
	served := make(chan error, 1)
	go func() {
		served <- server.ServePublicWebSocketWithCFConnectingIP(ctx, listener, handler, nil, doc)
	}()
	t.Cleanup(func() {
		if err := <-served; err != nil {
			t.Errorf("serve public WebSocket: %v", err)
		}
	})
}

func serveWebSocketWithHandler(t *testing.T, ctx context.Context, server *mtproto.Server, listener net.Listener, handler mtproto.Handler, origins []string) {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- server.ServeWebSocketWithHandler(ctx, listener, handler, origins) }()
	t.Cleanup(func() {
		if err := <-served; err != nil {
			t.Errorf("serve WebSocket: %v", err)
		}
	})
}

func sendAddressProbe(t *testing.T, ctx context.Context, ws *websocket.Conn, rsaKey *rsa.PrivateKey) {
	t.Helper()
	client, err := transport.Intermediate.Handshake(websocket.NetConn(ctx, ws, websocket.MessageBinary))
	if err != nil {
		t.Fatalf("intermediate transport handshake: %v", err)
	}
	result, err := exchange.NewExchanger(client, 2).
		Client([]exchange.PublicKey{exchange.PrivateKey{RSA: rsaKey}.Public()}).Run(ctx)
	if err != nil {
		t.Fatalf("auth-key exchange: %v", err)
	}
	frame := clientFrame(t, result.AuthKey, 42, int64(1)<<32, &tg.HelpGetNearestDCRequest{})
	if err := client.Send(ctx, &bin.Buffer{Buf: frame}); err != nil {
		t.Fatalf("send address probe: %v", err)
	}
}

func dialWebSocketWithHeaders(ctx context.Context, addr string, headers http.Header) (*websocket.Conn, int, error) {
	ws, resp, err := websocket.Dial(ctx, "ws://"+addr+"/apiws", &websocket.DialOptions{
		HTTPHeader:   headers,
		Subprotocols: []string{"binary"},
	})
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	if resp != nil && resp.Body != nil {
		if closeErr := resp.Body.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}
	return ws, status, err
}

func TestServeWebSocketDiscoveryCORSIsPathScoped(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ln := mustListenTCP(t, ctx, "127.0.0.1:0")
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	doc, err := discovery.NewDocument("configured.example.test:443", 2, &rsaKey.PublicKey, true, strings.Repeat("d", 64))
	if err != nil {
		t.Fatalf("build discovery document: %v", err)
	}
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	if err := srv.SetClientDiscoveryDocument(doc); err != nil {
		t.Fatalf("set discovery document: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	request := func(method, requestPath string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, "http://"+ln.Addr().String()+requestPath, nil)
		if err != nil {
			t.Fatalf("new %s request: %v", method, err)
		}
		req.Header.Set("Origin", "https://attacker.example")
		req.Host = "forged.example"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("send %s request to %s: %v", method, requestPath, err)
		}
		return resp
	}
	discoveryPaths := []string{
		"/.well-known/teagramd/client",
	}
	wantBody, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal expected discovery document: %v", err)
	}
	for _, requestPath := range discoveryPaths {
		t.Run(requestPath, func(t *testing.T) {
			getResp := request(http.MethodGet, requestPath)
			if getResp.StatusCode != http.StatusOK {
				t.Errorf("GET discovery status = %d, want %d", getResp.StatusCode, http.StatusOK)
			}
			if got := getResp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
				t.Errorf("GET discovery ACAO = %q, want *", got)
			}
			if got := getResp.Header.Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("GET discovery Allow-Credentials = %q, want empty", got)
			}
			gotBody, err := io.ReadAll(getResp.Body)
			if err != nil {
				t.Errorf("read GET discovery body: %v", err)
			}
			if err := getResp.Body.Close(); err != nil {
				t.Errorf("close GET discovery body: %v", err)
			}
			if !bytes.Equal(gotBody, wantBody) {
				t.Errorf("GET discovery body under forged Host = %s, want %s", gotBody, wantBody)
			}

			optionsResp := request(http.MethodOptions, requestPath)
			if optionsResp.StatusCode != http.StatusNoContent {
				t.Errorf("OPTIONS discovery status = %d, want %d", optionsResp.StatusCode, http.StatusNoContent)
			}
			if got := optionsResp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
				t.Errorf("OPTIONS discovery ACAO = %q, want *", got)
			}
			if got := optionsResp.Header.Get("Access-Control-Allow-Methods"); got != "GET, OPTIONS" {
				t.Errorf("OPTIONS discovery methods = %q, want GET, OPTIONS", got)
			}
			if got := optionsResp.Header.Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("OPTIONS discovery Allow-Credentials = %q, want empty", got)
			}
			if err := optionsResp.Body.Close(); err != nil {
				t.Errorf("close OPTIONS response body: %v", err)
			}

			postResp := request(http.MethodPost, requestPath)
			if postResp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("POST discovery status = %d, want %d", postResp.StatusCode, http.StatusMethodNotAllowed)
			}
			if got := postResp.Header.Get("Allow"); got != "GET, OPTIONS" {
				t.Errorf("POST discovery Allow = %q, want GET, OPTIONS", got)
			}
			if err := postResp.Body.Close(); err != nil {
				t.Errorf("close POST response body: %v", err)
			}
		})
	}

	legacyResp := request(http.MethodGet, "/.well-known/telegramd/client")
	if legacyResp.StatusCode != http.StatusNotFound {
		t.Errorf("GET legacy discovery status = %d, want %d", legacyResp.StatusCode, http.StatusNotFound)
	}
	if got := legacyResp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("GET legacy discovery ACAO = %q, want empty", got)
	}
	if err := legacyResp.Body.Close(); err != nil {
		t.Errorf("close legacy discovery response body: %v", err)
	}

	for _, requestPath := range []string{
		"/.well-known/telegramd/client/extra",
		"/.well-known/telegramd%2Fclient",
		"/.well-known/teagramd%2Fclient",
		"/.well-known/TEAGRAMD/client",
		"/.well-known/teagramd/client/",
		"/.well-known/teagramd/../telegramd/client",
	} {
		resp := request(http.MethodGet, requestPath)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want %d", requestPath, resp.StatusCode, http.StatusNotFound)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s ACAO = %q, want empty", requestPath, got)
		}
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response body for %s: %v", requestPath, err)
		}
	}
	apiwsResp := request(http.MethodGet, "/apiws")
	if apiwsResp.StatusCode != http.StatusForbidden {
		t.Errorf("GET /apiws status = %d, want %d", apiwsResp.StatusCode, http.StatusForbidden)
	}
	if got := apiwsResp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("/apiws ACAO = %q, want empty", got)
	}
	if err := apiwsResp.Body.Close(); err != nil {
		t.Errorf("close /apiws response body: %v", err)
	}
}

func TestServeWebSocketDiscoveryPathsWithoutDocument(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ln := mustListenTCP(t, ctx, "127.0.0.1:0")
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	for _, requestPath := range []string{
		"/.well-known/teagramd/client",
	} {
		for _, tc := range []struct {
			method string
			status int
			allow  string
			acao   string
		}{
			{method: http.MethodGet, status: http.StatusNotFound, acao: "*"},
			{method: http.MethodOptions, status: http.StatusNoContent, acao: "*"},
			{method: http.MethodPost, status: http.StatusMethodNotAllowed, allow: "GET, OPTIONS"},
		} {
			req, err := http.NewRequestWithContext(ctx, tc.method, "http://"+ln.Addr().String()+requestPath, nil)
			if err != nil {
				t.Fatalf("new %s request: %v", tc.method, err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("send %s request to %s: %v", tc.method, requestPath, err)
			}
			if resp.StatusCode != tc.status {
				t.Errorf("%s %s status = %d, want %d", tc.method, requestPath, resp.StatusCode, tc.status)
			}
			if got := resp.Header.Get("Access-Control-Allow-Origin"); got != tc.acao {
				t.Errorf("%s %s ACAO = %q, want %q", tc.method, requestPath, got, tc.acao)
			}
			if got := resp.Header.Get("Allow"); got != tc.allow {
				t.Errorf("%s %s Allow = %q, want %q", tc.method, requestPath, got, tc.allow)
			}
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close %s %s response body: %v", tc.method, requestPath, err)
			}
		}
	}

	legacyReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+"/.well-known/telegramd/client", nil)
	if err != nil {
		t.Fatalf("new legacy discovery request: %v", err)
	}
	legacyResp, err := http.DefaultClient.Do(legacyReq)
	if err != nil {
		t.Fatalf("send legacy discovery request: %v", err)
	}
	if legacyResp.StatusCode != http.StatusNotFound {
		t.Errorf("GET legacy discovery status = %d, want %d", legacyResp.StatusCode, http.StatusNotFound)
	}
	if got := legacyResp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("GET legacy discovery ACAO = %q, want empty", got)
	}
	if err := legacyResp.Body.Close(); err != nil {
		t.Errorf("close legacy discovery response body: %v", err)
	}
}

func TestServeWebSocketUsesListenerScopedDiscovery(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	defaultListener := mustListenTCP(t, ctx, "127.0.0.1:0")
	publicListener := mustListenTCP(t, ctx, "127.0.0.1:0")
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	defaultDoc, err := discovery.NewDocument("tailnet.example.test:2443", 2, &rsaKey.PublicKey, false, "")
	if err != nil {
		t.Fatalf("build default discovery document: %v", err)
	}
	wantDefaultDoc := defaultDoc
	wantDefaultDoc.WebSocket.BrowserOnly = true
	publicDoc := defaultDoc
	publicDoc.WebSocket.Endpoint = "wss://server.teagram.io/apiws"
	wantPublicDoc := publicDoc
	wantPublicDoc.WebSocket.BrowserOnly = true
	publicDoc.Demo = &discovery.DemoCapabilities{GuestSignUp: true, WipeGeneration: strings.Repeat("e", 64)}
	wantPublicDoc.Demo = publicDoc.Demo
	publicDoc.Turnstile = &discovery.Turnstile{SiteKey: "public-site-key"}
	wantPublicDoc.Turnstile = publicDoc.Turnstile
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	if err := srv.SetClientDiscoveryDocument(defaultDoc); err != nil {
		t.Fatalf("set default discovery document: %v", err)
	}
	if err := srv.SetWebSocketBrowserOnly(true); err != nil {
		t.Fatalf("set default browser-only policy: %v", err)
	}
	publicHandler := mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error { return nil })
	served := make(chan error, 2)
	go func() { served <- srv.ServeWebSocket(ctx, defaultListener) }()
	go func() {
		served <- srv.ServeWebSocketWithHandlerAndDiscoveryAndBrowserOnly(ctx, publicListener, publicHandler, nil, publicDoc, true)
	}()
	t.Cleanup(func() {
		cancel()
		for range 2 {
			if err := <-served; err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) {
				t.Errorf("serve websocket: %v", err)
			}
		}
	})

	for _, tc := range []struct {
		name     string
		listener net.Listener
		wantDoc  discovery.Document
	}{
		{name: "tailnet", listener: defaultListener, wantDoc: wantDefaultDoc},
		{name: "public", listener: publicListener, wantDoc: wantPublicDoc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, requestPath := range []string{
				"/.well-known/teagramd/client",
			} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+tc.listener.Addr().String()+requestPath, nil)
				if err != nil {
					t.Fatalf("build discovery request: %v", err)
				}
				req.Host = "spoofed.example.test"
				req.Header.Set("Origin", "https://spoofed.example.test")
				req.Header.Set("X-Forwarded-Host", "spoofed.example.test")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("get discovery from %s: %v", requestPath, err)
				}
				got, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Errorf("read discovery from %s: %v", requestPath, err)
				}
				if err := resp.Body.Close(); err != nil {
					t.Errorf("close discovery response: %v", err)
				}
				want, err := discovery.MarshalDocument(tc.wantDoc)
				if err != nil {
					t.Fatalf("marshal expected discovery: %v", err)
				}
				if resp.StatusCode != http.StatusOK {
					t.Errorf("GET %s status = %d, want %d", requestPath, resp.StatusCode, http.StatusOK)
				}
				if !bytes.Equal(got, want) {
					t.Errorf("listener served discovery %s on %s, want %s", got, requestPath, want)
				}
			}
		})
	}
}

func TestServeWebSocketReportsPersistentAcceptFailures(t *testing.T) {
	t.Parallel()

	base := mustListenTCP(t, context.Background(), "127.0.0.1:0")
	fl := &faultyListener{Listener: base, err: syscall.EMFILE, faults: 12}
	sink := &webSocketAcceptLogSink{
		info: make(chan struct{}, 1),
		warn: make(chan struct{}, 1),
	}
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, slog.New(sink))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.ServeWebSocket(ctx, fl) }()
	t.Cleanup(func() {
		cancel()
		if err := fl.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("listener close: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	select {
	case <-sink.info:
	case <-time.After(5 * time.Second):
		t.Fatal("persistent WebSocket accept failure was not reported at Info")
	}
	select {
	case <-sink.warn:
	case <-time.After(30 * time.Second):
		t.Fatal("persistent WebSocket accept failure was not escalated at Warn")
	}
}

func TestServeWebSocketReportsDeadlineFailureAndReleasesSlot(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	base := mustListenTCP(t, ctx, "127.0.0.1:0")
	deadlineErr := errors.New("injected deadline failure")
	ln := &deadlineErrorListener{Listener: base, err: deadlineErr}
	sink := &webSocketNegotiationLogSink{messages: make(chan string, 1)}
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, slog.New(sink))
	if err := srv.SetPreAuthLimits(mtproto.PreAuthLimits{MaxConns: 1}); err != nil {
		t.Fatalf("set pre-auth limits: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	bad, err := (&net.Dialer{}).DialContext(ctx, "tcp", base.Addr().String())
	if err != nil {
		t.Fatalf("dial deadline-failing peer: %v", err)
	}
	t.Cleanup(func() {
		if err := bad.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Logf("close deadline-failing peer: %v", err)
		}
	})

	select {
	case message := <-sink.messages:
		for _, want := range []string{"set WebSocket negotiation deadline", deadlineErr.Error()} {
			if !strings.Contains(message, want) {
				t.Errorf("negotiation log = %q, want %q", message, want)
			}
		}
	case <-ctx.Done():
		t.Fatal("deadline failure was not reported")
	}
	if err := bad.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	var one [1]byte
	if _, err := bad.Read(one[:]); err == nil {
		t.Fatal("deadline-failing connection remained open")
	} else {
		var nerr net.Error
		if errors.As(err, &nerr) && nerr.Timeout() {
			t.Fatalf("deadline-failing connection was not closed: %v", err)
		}
	}

	dialCtx, stopDial := context.WithTimeout(ctx, time.Second)
	defer stopDial()
	var healthy *websocket.Conn
	for {
		healthy, err = dialWebSocket(dialCtx, base.Addr().String())
		if err == nil {
			break
		}
		select {
		case <-dialCtx.Done():
			t.Fatalf("healthy connection was not accepted after deadline failure: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	closeWebSocket(t, healthy)
}

func TestServeWebSocketWriteTimeoutDoesNotBlockOtherPeer(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ln := &webSocketBlockedWriteListener{
		Listener: mustListenTCP(t, ctx, "127.0.0.1:0"),
		first:    make(chan *webSocketBlockedWriteConn, 1),
		testDone: t.Context().Done(),
	}
	var stalled *webSocketBlockedWriteConn
	key := rebindTestKey()
	keys := &websocketAuthKeyStore{key: key}
	var blackhole atomic.Pointer[mtproto.Conn]
	blackholeSelected := make(chan struct{})
	writeFailed := make(chan error, 1)
	handler := mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
		if blackhole.CompareAndSwap(nil, c) {
			stalled = <-ln.first
			close(blackholeSelected)
		}
		if blackhole.Load() == c {
			stalled.block.Store(true)
			err := c.SendResult(req, &tg.BoolTrue{})
			if err != nil {
				select {
				case writeFailed <- err:
				default:
				}
			}
			return err
		}
		return c.SendResult(req, &tg.BoolTrue{})
	})
	srv := mtproto.New(exchange.PrivateKey{}, 2, keys, handler, nil)
	srv.SetWriteTimeout(2 * time.Second)
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	blackCtx, cancelBlack := context.WithCancel(ctx)
	defer cancelBlack()
	blackWS, err := dialWebSocket(blackCtx, ln.Addr().String())
	if err != nil {
		t.Fatalf("dial blackhole peer: %v", err)
	}
	t.Cleanup(func() { closeWebSocket(t, blackWS) })
	blackClient, err := transport.Intermediate.Handshake(websocket.NetConn(blackCtx, blackWS, websocket.MessageBinary))
	if err != nil {
		t.Fatalf("blackhole transport handshake: %v", err)
	}
	first := clientFrame(t, key, 42, int64(1)<<32, &tg.HelpGetConfigRequest{})
	if err := blackClient.Send(ctx, &bin.Buffer{Buf: slices.Clone(first)}); err != nil {
		t.Fatalf("send blackhole request: %v", err)
	}
	select {
	case <-blackholeSelected:
	case <-ctx.Done():
		t.Fatal("blackhole request did not authenticate")
	}

	select {
	case <-stalled.writing:
	case <-ctx.Done():
		t.Fatal("blackhole response did not enter socket write")
	}

	healthy, err := dialWebSocket(ctx, ln.Addr().String())
	if err != nil {
		t.Fatalf("dial healthy peer: %v", err)
	}
	t.Cleanup(func() { closeWebSocket(t, healthy) })
	healthyClient, err := transport.Intermediate.Handshake(websocket.NetConn(ctx, healthy, websocket.MessageBinary))
	if err != nil {
		t.Fatalf("healthy transport handshake: %v", err)
	}
	for i := range 4 {
		frame := clientFrame(t, key, 84, int64(i+1)<<32, &tg.HelpGetConfigRequest{})
		if err := healthyClient.Send(ctx, &bin.Buffer{Buf: slices.Clone(frame)}); err != nil {
			t.Fatalf("send healthy request %d: %v", i, err)
		}
		receiveBoolResult(t, ctx, healthyClient, key)
	}
	select {
	case err := <-writeFailed:
		t.Fatalf("blackhole write ended before healthy replies completed: %v", err)
	default:
	}

	select {
	case err := <-writeFailed:
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blackhole write failed without the write bound: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blackhole peer did not hit the write bound")
	}
}

func TestServeWebSocketShutdownClosesHijackedConnection(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln := mustListenTCP(t, ctx, "127.0.0.1:0")
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()

	ws, err := dialWebSocket(ctx, ln.Addr().String())
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	t.Cleanup(func() { closeWebSocket(t, ws) })

	stream := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	obfs := obfuscator.Obfuscated2(rand.Reader, stream)
	if err := obfs.Handshake(codec.Abridged{}.ObfuscatedTag(), 2, mtproxy.Secret{}); err != nil {
		t.Fatalf("obfuscation handshake: %v", err)
	}
	cancel()

	closeCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	if _, _, err := ws.Read(closeCtx); err == nil {
		t.Fatal("WebSocket stayed open after server shutdown")
	} else if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("WebSocket stayed open until the client-side deadline after server shutdown")
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve websocket: %v", err)
		}
	case <-closeCtx.Done():
		t.Fatal("ServeWebSocket did not stop after cancellation")
	}
}

func TestServeWebSocketHandshakeTimeout(t *testing.T) {
	t.Parallel()

	const (
		handshakeBudget     = time.Second
		observationBudget   = 8 * time.Second
		parentBudget        = 30 * time.Second
		cleanupBudget       = 2 * time.Second
		earlyCloseTolerance = 75 * time.Millisecond
	)

	t.Run("stalled HTTP upgrade", func(t *testing.T) {
		ln, ctx := startWebSocketHandshakeTimeoutServer(t, handshakeBudget, parentBudget, cleanupBudget)

		dialStartedAt := time.Now()
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial stalled peer after %s (server budget %s, earliest close %s): %v",
				time.Since(dialStartedAt), handshakeBudget, handshakeBudget-earlyCloseTolerance, err)
		}
		t.Cleanup(func() {
			if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Errorf("close stalled peer: %v", err)
			}
		})

		var acceptedAt time.Time
		select {
		case acceptedAt = <-ln.accepted:
		case <-ctx.Done():
			t.Fatalf("server did not accept stalled peer after %s (server budget %s): %v",
				time.Since(dialStartedAt), handshakeBudget, ctx.Err())
		}

		request := rawWebSocketHandshake()
		if _, err := conn.Write(request[:len(request)-2]); err != nil {
			t.Fatalf("write incomplete HTTP upgrade after %s (server budget %s, earliest close %s): %v",
				time.Since(acceptedAt), handshakeBudget, handshakeBudget-earlyCloseTolerance, err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(observationBudget)); err != nil {
			t.Fatalf("set independent observation deadline after %s (server budget %s): %v",
				time.Since(acceptedAt), handshakeBudget, err)
		}

		_, readErr := io.Copy(io.Discard, conn)
		elapsed := time.Since(acceptedAt)
		if isTimeout(readErr) || errors.Is(readErr, context.DeadlineExceeded) || errors.Is(readErr, context.Canceled) {
			t.Fatalf("stalled HTTP upgrade remained open for %s until the independent observation deadline; server budget %s, earliest close %s: %v",
				elapsed, handshakeBudget, handshakeBudget-earlyCloseTolerance, readErr)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, syscall.ECONNRESET) {
			t.Fatalf("stalled HTTP upgrade ended with unrelated read error after %s; server budget %s, earliest close %s: %v",
				elapsed, handshakeBudget, handshakeBudget-earlyCloseTolerance, readErr)
		}
		assertWebSocketHandshakeCloseWasNotEarly(t, elapsed, handshakeBudget, earlyCloseTolerance)
		var appliedDeadline time.Time
		select {
		case appliedDeadline = <-ln.deadlines:
		default:
			t.Fatalf("stalled HTTP peer closed after %s, but the server did not apply its deadline at accept; budget %s, earliest close %s",
				elapsed, handshakeBudget, handshakeBudget-earlyCloseTolerance)
		}
		remaining := appliedDeadline.Sub(acceptedAt)
		if remaining < handshakeBudget-earlyCloseTolerance || remaining > handshakeBudget+earlyCloseTolerance {
			t.Fatalf("accept-time deadline leaves %s from accept; want budget %s within %s, peer closed after %s",
				remaining, handshakeBudget, earlyCloseTolerance, elapsed)
		}
	})

	t.Run("post-upgrade codec detection", func(t *testing.T) {
		ln, ctx := startWebSocketHandshakeTimeoutServer(t, handshakeBudget, parentBudget, cleanupBudget)

		dialCtx, stopDial := context.WithTimeout(ctx, observationBudget)
		defer stopDial()
		dialStartedAt := time.Now()
		ws, dialErr := dialWebSocket(dialCtx, ln.Addr().String())
		var acceptedAt time.Time
		select {
		case acceptedAt = <-ln.accepted:
		case <-ctx.Done():
			t.Fatalf("WebSocket dial ended without a recorded accept after %s (server budget %s, earliest close %s): %v",
				time.Since(dialStartedAt), handshakeBudget, handshakeBudget-earlyCloseTolerance, ctx.Err())
		}
		if dialErr != nil {
			t.Fatalf("WebSocket upgrade failed after %s from accept (%s from dial); a failed upgrade is not timeout proof, server budget %s, earliest close %s: %v",
				time.Since(acceptedAt), time.Since(dialStartedAt), handshakeBudget, handshakeBudget-earlyCloseTolerance, dialErr)
		}
		t.Cleanup(func() { closeWebSocket(t, ws) })

		if err := ws.Write(ctx, websocket.MessageBinary, []byte{0}); err != nil {
			t.Fatalf("write incomplete binary transport framing after %s from accept; server budget %s, earliest close %s: %v",
				time.Since(acceptedAt), handshakeBudget, handshakeBudget-earlyCloseTolerance, err)
		}
		readCtx, stopRead := context.WithTimeout(context.Background(), observationBudget)
		defer stopRead()
		_, _, readErr := ws.Read(readCtx)
		elapsed := time.Since(acceptedAt)
		if readErr == nil {
			t.Fatalf("incomplete binary transport framing was not closed after %s; server budget %s, earliest close %s",
				elapsed, handshakeBudget, handshakeBudget-earlyCloseTolerance)
		}
		if errors.Is(readErr, context.DeadlineExceeded) || errors.Is(readErr, context.Canceled) {
			t.Fatalf("WebSocket read ended by client-side context after %s; client cancellation is not timeout proof, server budget %s, earliest close %s: %v",
				elapsed, handshakeBudget, handshakeBudget-earlyCloseTolerance, readErr)
		}
		if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, syscall.ECONNRESET) {
			t.Fatalf("WebSocket read ended with unrelated error after %s; server budget %s, earliest close %s: %v",
				elapsed, handshakeBudget, handshakeBudget-earlyCloseTolerance, readErr)
		}
		assertWebSocketHandshakeCloseWasNotEarly(t, elapsed, handshakeBudget, earlyCloseTolerance)
	})
}

func startWebSocketHandshakeTimeoutServer(
	t *testing.T,
	handshakeBudget, parentBudget, cleanupBudget time.Duration,
) (*webSocketHandshakeDeadlineListener, context.Context) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), parentBudget)
	base, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		t.Fatalf("listen for WebSocket handshake timeout: %v", err)
	}
	ln := &webSocketHandshakeDeadlineListener{
		Listener:  base,
		accepted:  make(chan time.Time, 1),
		deadlines: make(chan time.Time, 4),
	}
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	srv.SetHandshakeTimeout(handshakeBudget)
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-served:
			if err != nil {
				t.Errorf("serve WebSocket returned an error: %v", err)
			}
		case <-time.After(cleanupBudget):
			t.Errorf("ServeWebSocket did not stop within %s after cancellation", cleanupBudget)
		}
	})
	return ln, ctx
}

type webSocketHandshakeDeadlineListener struct {
	net.Listener

	accepted  chan time.Time
	deadlines chan time.Time
}

func (l *webSocketHandshakeDeadlineListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	select {
	case l.accepted <- time.Now():
	default:
	}
	return &webSocketHandshakeDeadlineConn{Conn: conn, deadlines: l.deadlines}, nil
}

type webSocketHandshakeDeadlineConn struct {
	net.Conn

	deadlines chan<- time.Time
}

func (c *webSocketHandshakeDeadlineConn) SetDeadline(deadline time.Time) error {
	if err := c.Conn.SetDeadline(deadline); err != nil {
		return err
	}
	select {
	case c.deadlines <- deadline:
	default:
	}
	return nil
}

func assertWebSocketHandshakeCloseWasNotEarly(t *testing.T, elapsed, handshakeBudget, tolerance time.Duration) {
	t.Helper()
	minimum := handshakeBudget - tolerance
	if elapsed < minimum {
		t.Fatalf("server closed after %s from accept, earlier than handshake budget %s minus %s (%s minimum)",
			elapsed, handshakeBudget, tolerance, minimum)
	}
}

func TestServeWebSocketRejectsOversizedMessage(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ln := mustListenTCP(t, ctx, "127.0.0.1:0")
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	ws, err := dialWebSocket(ctx, ln.Addr().String())
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	t.Cleanup(func() { closeWebSocket(t, ws) })

	const bodyLen = 16<<20 + 128
	frame := make([]byte, 1+4+bodyLen)
	frame[0] = 0xef
	frame[1] = 0x7f
	binary.LittleEndian.PutUint32(frame[2:6], bodyLen/4)
	if err := ws.Write(ctx, websocket.MessageBinary, frame); err != nil {
		t.Fatalf("write oversized message: %v", err)
	}

	if _, _, err := ws.Read(ctx); err == nil {
		t.Fatal("oversized WebSocket message was accepted")
	} else if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("oversized WebSocket message did not close the connection before the test deadline")
	} else if status := websocket.CloseStatus(err); status != websocket.StatusMessageTooBig {
		t.Fatalf("close status = %v, want %v: %v", status, websocket.StatusMessageTooBig, err)
	}
}

func TestServeWebSocketReleasesSlotAfterMalformedMessage(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ln := mustListenTCP(t, ctx, "127.0.0.1:0")
	srv := mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewMemoryAuthKeyStore(), nil, nil)
	if err := srv.SetPreAuthLimits(mtproto.PreAuthLimits{MaxConns: 1}); err != nil {
		t.Fatalf("set pre-auth limits: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeWebSocket(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve websocket: %v", err)
		}
	})

	bad, err := dialWebSocket(ctx, ln.Addr().String())
	if err != nil {
		t.Fatalf("dial malformed peer: %v", err)
	}
	if err := bad.Write(ctx, websocket.MessageBinary, []byte{0xef, 0}); err != nil {
		t.Fatalf("write malformed message: %v", err)
	}
	closeCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	if _, _, err := bad.Read(closeCtx); err == nil {
		t.Fatal("malformed WebSocket message was accepted")
	} else if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("malformed WebSocket message did not close the connection")
	}
	var good *websocket.Conn
	dialCtx, stopDial := context.WithTimeout(ctx, 2*time.Second)
	defer stopDial()
	for {
		good, err = dialWebSocket(dialCtx, ln.Addr().String())
		if err == nil {
			break
		}
		select {
		case <-dialCtx.Done():
			t.Fatalf("dial after malformed peer: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	closeWebSocket(t, good)
}

func closeWebSocket(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	if err := ws.CloseNow(); err != nil {
		t.Logf("close WebSocket: %v", err)
	}
}

func receiveBoolResult(t *testing.T, ctx context.Context, client transport.Conn, key crypto.AuthKey) {
	t.Helper()
	cipher := crypto.NewClientCipher(crypto.DefaultRand())
	for {
		var in bin.Buffer
		if err := client.Recv(ctx, &in); err != nil {
			t.Fatalf("recv response: %v", err)
		}
		message, err := cipher.DecryptFromBuffer(key, &in)
		if err != nil {
			t.Fatalf("decrypt response: %v", err)
		}
		body := &bin.Buffer{Buf: message.MessageDataWithPadding[:message.MessageDataLen]}
		id, err := body.PeekID()
		if err != nil {
			t.Fatalf("peek response id: %v", err)
		}
		if id == mt.NewSessionCreatedTypeID {
			continue
		}
		var result proto.Result
		if err := result.Decode(body); err != nil {
			t.Fatalf("decode rpc result: %v", err)
		}
		var value tg.BoolTrue
		if err := value.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
			t.Fatalf("decode rpc value: %v", err)
		}
		return
	}
}

func dialWebSocket(ctx context.Context, addr string) (*websocket.Conn, error) {
	return dialWebSocketOrigin(ctx, addr, "")
}

func dialWebSocketOrigin(ctx context.Context, addr, origin string) (*websocket.Conn, error) {
	var headers http.Header
	if origin != "" {
		headers = http.Header{"Origin": []string{origin}}
	}
	ws, resp, err := websocket.Dial(ctx, "ws://"+addr+"/apiws", &websocket.DialOptions{
		HTTPHeader:   headers,
		Subprotocols: []string{"binary"},
	})
	if resp != nil && resp.Body != nil {
		if closeErr := resp.Body.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}
	return ws, err
}

func rawWebSocketHandshake() []byte {
	return []byte("GET /apiws HTTP/1.1\r\n" +
		"Host: localhost\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n")
}

func readRawWebSocketHandshake(conn net.Conn) error {
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		if line == "\r\n" {
			return nil
		}
	}
}

type webSocketPreludeListener struct {
	net.Listener

	header          []byte
	accepted        chan struct{}
	skipFirstHeader bool
	acceptCount     int
}

type timestampWebSocketListener struct {
	net.Listener

	accepted chan time.Time
}

type webSocketAcceptLogSink struct {
	info     chan struct{}
	warn     chan struct{}
	infoOnce sync.Once
	warnOnce sync.Once
}

type webSocketNegotiationLogSink struct {
	messages chan string
}

func (s *webSocketAcceptLogSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *webSocketAcceptLogSink) WithAttrs([]slog.Attr) slog.Handler       { return s }
func (s *webSocketAcceptLogSink) WithGroup(string) slog.Handler            { return s }

func (s *webSocketAcceptLogSink) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		s.warnOnce.Do(func() { close(s.warn) })
	} else if r.Level >= slog.LevelInfo {
		s.infoOnce.Do(func() { close(s.info) })
	}
	return nil
}

func (s *webSocketNegotiationLogSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *webSocketNegotiationLogSink) WithAttrs([]slog.Attr) slog.Handler       { return s }
func (s *webSocketNegotiationLogSink) WithGroup(string) slog.Handler            { return s }

func (s *webSocketNegotiationLogSink) Handle(_ context.Context, r slog.Record) error {
	var detail any
	r.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "err" {
			detail = attr.Value.Any()
			return false
		}
		return true
	})
	select {
	case s.messages <- fmt.Sprintf("%s: %v", r.Message, detail):
	default:
	}
	return nil
}

func (l *timestampWebSocketListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	acceptedAt := time.Now()
	select {
	case l.accepted <- acceptedAt:
	default:
	}
	return conn, nil
}

type websocketAuthKeyStore struct {
	key crypto.AuthKey
}

type deadlineErrorListener struct {
	net.Listener

	err  error
	once sync.Once
}

func (l *deadlineErrorListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	failed := false
	l.once.Do(func() { failed = true })
	if failed {
		return &deadlineErrorConn{Conn: conn, err: l.err}, nil
	}
	return conn, nil
}

type deadlineErrorConn struct {
	net.Conn

	err error
}

func (c *deadlineErrorConn) SetDeadline(time.Time) error { return c.err }

func (s *websocketAuthKeyStore) Save(context.Context, crypto.AuthKey) error { return nil }
func (s *websocketAuthKeyStore) Touch(context.Context, [8]byte) error       { return nil }
func (s *websocketAuthKeyStore) Get(context.Context, [8]byte, time.Duration) (crypto.AuthKey, int64, bool, mtproto.PendingLogin, bool, error) {
	return s.key, 7, false, mtproto.PendingLogin{}, true, nil
}

// Only the first peer stalls, and only after authentication. Upgrade and
// session setup use the real socket; the blocked write is released by the
// WebSocket's actual deadline-driven Close. Test completion also releases it
// so a missing deadline cannot strand cleanup after the assertion fails.
type webSocketBlockedWriteListener struct {
	net.Listener

	first    chan *webSocketBlockedWriteConn
	testDone <-chan struct{}
	once     sync.Once
}

func (l *webSocketBlockedWriteListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.once.Do(func() {
		stalled := &webSocketBlockedWriteConn{
			Conn:     conn,
			writing:  make(chan struct{}),
			closed:   make(chan struct{}),
			testDone: l.testDone,
		}
		conn = stalled
		l.first <- stalled
	})
	return conn, nil
}

type webSocketBlockedWriteConn struct {
	net.Conn

	block     atomic.Bool
	writing   chan struct{}
	closed    chan struct{}
	testDone  <-chan struct{}
	writeOnce sync.Once
	closeOnce sync.Once
}

func (c *webSocketBlockedWriteConn) Write(p []byte) (int, error) {
	if !c.block.Load() {
		return c.Conn.Write(p)
	}
	c.writeOnce.Do(func() { close(c.writing) })
	select {
	case <-c.closed:
	case <-c.testDone:
	}
	return 0, net.ErrClosed
}

func (c *webSocketBlockedWriteConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (l *webSocketPreludeListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.accepted != nil {
		select {
		case l.accepted <- struct{}{}:
		default:
		}
	}
	l.acceptCount++
	header := l.header
	if l.skipFirstHeader && l.acceptCount == 1 {
		header = nil
	}
	return &webSocketPreludeConn{Conn: conn, header: slices.Clone(header)}, nil
}

type webSocketPreludeConn struct {
	net.Conn

	header []byte
}

func (c *webSocketPreludeConn) Read(p []byte) (int, error) {
	if len(c.header) == 0 {
		return c.Conn.Read(p)
	}
	n := copy(p, c.header)
	c.header = c.header[n:]
	return n, nil
}

// webSocketBoundaryConn makes the transport stream cross WebSocket message
// boundaries that do not match MTProto packets. The first write is split in
// half to model a browser delivering the obfuscation init in two messages. In
// packed mode later writes are held until Flush, putting two complete packets
// in one message.
type webSocketBoundaryConn struct {
	net.Conn

	splitHeader  bool
	splitPacket  bool
	packetPrefix int
	bufferWrites bool
	pending      []byte
}

func (c *webSocketBoundaryConn) Write(p []byte) (int, error) {
	if c.splitHeader {
		c.splitHeader = false
		if len(p) != 64 {
			return 0, errors.New("obfuscation header was not one write")
		}
		if _, err := c.Conn.Write(p[:32]); err != nil {
			return 0, err
		}
		if _, err := c.Conn.Write(p[32:]); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	if c.splitPacket {
		if c.packetPrefix == 0 {
			if len(p) != 1 && len(p) != 4 {
				return 0, errors.New("abridged length prefix was not one write")
			}
			c.packetPrefix = len(p)
		} else {
			if len(p) == 0 {
				return 0, errors.New("abridged packet body was empty")
			}
			c.splitPacket = false
			c.packetPrefix = 0
		}
	}
	if c.bufferWrites {
		c.pending = append(c.pending, p...)
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *webSocketBoundaryConn) Flush() error {
	if len(c.pending) == 0 {
		return nil
	}
	pending := c.pending
	c.pending = nil
	_, err := c.Conn.Write(pending)
	return err
}

var cloudflareTestKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

// cloudflareTestRSAKey returns one RSA key shared by the Cloudflare address
// tests, so key generation neither repeats per test nor counts against the
// per-test deadlines on a loaded runner.
func cloudflareTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := cloudflareTestKey()
	if err != nil {
		t.Fatalf("generate server RSA key: %v", err)
	}
	return key
}
