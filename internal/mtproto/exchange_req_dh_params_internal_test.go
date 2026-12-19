package mtproto

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/transport"

	"github.com/teagramhq/teagram-server/internal/store"
)

func TestExchangeRejectsOuterReqDHParamsBeforeRSAPad(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	tests := []struct {
		name    string
		wantErr string
	}{
		{name: "wrong product"},
		{name: "swapped p and q"},
		{name: "unit p", wantErr: "req_DH_params p must be greater than one"},
		{name: "wrong nonce"},
		{name: "wrong server nonce"},
		{name: "oversized p", wantErr: "req_DH_params p has more significant bytes than resPQ pq"},
		{name: "oversized q", wantErr: "req_DH_params q has more significant bytes than resPQ pq"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := New(privateKey, 2, NewMemoryAuthKeyStore(), nil, nil)
			conn := &exchangeTestClientConn{
				rsaKey:       rsaKey,
				rewriteReqDH: exchangeTestRewriteOuterReqDH(tt.name),
			}
			decryptCalls := 0
			_, _, clientErr, serverErr := exchangeTestRunHandshakeWithRSADecrypt(
				t, server, privateKey, conn,
				func(data []byte, key *rsa.PrivateKey) ([]byte, error) {
					decryptCalls++
					return crypto.DecodeRSAPad(data, key)
				},
			)
			if clientErr == nil {
				t.Fatal("client key exchange succeeded with invalid outer req_DH_params")
			}
			var exchangeErr *exchange.ServerExchangeError
			if !errors.As(serverErr, &exchangeErr) || exchangeErr.Code != codec.CodeAuthKeyNotFound {
				t.Fatalf("server exchange error = %v, want auth-key-not-found", serverErr)
			}
			if tt.wantErr != "" && exchangeErr.Err.Error() != tt.wantErr {
				t.Fatalf("server exchange reason = %q, want %q", exchangeErr.Err, tt.wantErr)
			}
			if decryptCalls != 0 {
				t.Fatalf("RSA decrypt calls = %d, want none", decryptCalls)
			}
		})
	}
}

func TestExchangeRejectsOuterReqDHParamsWithAuthKeyNotFound(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	for _, name := range []string{"wrong product", "swapped p and q", "unit p", "wrong nonce", "wrong server nonce", "oversized p", "oversized q"} {
		t.Run(name, func(t *testing.T) {
			keys, ok := NewMemoryAuthKeyStore().(*memoryAuthKeyStore)
			if !ok {
				t.Fatal("memory auth-key store has unexpected type")
			}
			server := New(privateKey, 2, keys, nil, nil)
			protocolErrors, err := exchangeTestRunPersistedHandshake(
				t, server, privateKey, exchangeTestRewriteOuterReqDH(name),
			)
			if err != nil {
				t.Fatalf("server key exchange: %v", err)
			}
			if len(protocolErrors) != 1 || protocolErrors[0] != -codec.CodeAuthKeyNotFound {
				t.Fatalf("server protocol errors = %v, want one -404", protocolErrors)
			}
			exchangeTestAssertNoStoredKeys(t, keys)
		})
	}
}

func TestExchangeListenerHandlesServerExchangeErrorDisposition(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	tests := []struct {
		name                string
		rewriteReqDH        func(*mt.ReqDHParamsRequest) error
		repeatReqPQ         bool
		echoFirstResPQNonce bool
		innerDC             int
		wantCode            int32
		wantClose           bool
	}{
		{
			name: "outer mismatch", rewriteReqDH: exchangeTestRewriteOuterReqDH("wrong product"),
			wantCode: codec.CodeAuthKeyNotFound, wantClose: true,
		},
		{
			name: "inner mismatch", rewriteReqDH: exchangeTestRewriteInnerData(rsaKey, "p_q_inner_data_dc", "p"),
			wantCode: codec.CodeAuthKeyNotFound, wantClose: true,
		},
		{
			name: "earlier resPQ nonce", repeatReqPQ: true, echoFirstResPQNonce: true,
			wantCode: codec.CodeAuthKeyNotFound, wantClose: true,
		},
		{name: "wrong DC", innerDC: 3, wantCode: codec.CodeWrongDC},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys, ok := NewMemoryAuthKeyStore().(*memoryAuthKeyStore)
			if !ok {
				t.Fatal("memory auth-key store has unexpected type")
			}
			server := New(privateKey, 2, keys, nil, nil)
			SetExchangePQForTest(server)

			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			serverCtx, stopServer := context.WithCancel(context.Background())
			serveDone := make(chan error, 1)
			go func() { serveDone <- server.Serve(serverCtx, listener) }()
			t.Cleanup(func() {
				stopServer()
				if closeErr := listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
					t.Errorf("listener close: %v", closeErr)
				}
				select {
				case serveErr := <-serveDone:
					if serveErr != nil {
						t.Errorf("serve: %v", serveErr)
					}
				case <-time.After(5 * time.Second):
					t.Error("server did not stop")
				}
			})

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			rawConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
			if err != nil {
				t.Fatalf("dial server: %v", err)
			}
			clientTransport, err := transport.Intermediate.Handshake(rawConn)
			if err != nil {
				t.Fatalf("transport handshake: %v", err)
			}
			defer func() {
				if closeErr := clientTransport.Close(); closeErr != nil && !isDisconnect(closeErr) {
					t.Errorf("client close: %v", closeErr)
				}
			}()

			send := func(request bin.Encoder) error {
				frame := exchangeTestPlainFrame(
					t, int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)), request,
				)
				return clientTransport.Send(ctx, &bin.Buffer{Buf: frame})
			}
			firstNonce := bin.Int128{1, 2, 3, 4}
			if err := send(&mt.ReqPqMultiRequest{Nonce: firstNonce}); err != nil {
				t.Fatalf("send req_pq_multi: %v", err)
			}
			var resPQFrame bin.Buffer
			if err := clientTransport.Recv(ctx, &resPQFrame); err != nil {
				t.Fatalf("receive resPQ: %v", err)
			}
			firstResPQ, ok := exchangeTestDecodeResPQ(resPQFrame.Copy())
			if !ok {
				t.Fatal("decode first resPQ")
			}
			resPQ := firstResPQ
			if tt.repeatReqPQ {
				latestNonce := bin.Int128{5, 6, 7, 8}
				if err := send(&mt.ReqPqMultiRequest{Nonce: latestNonce}); err != nil {
					t.Fatalf("send repeated req_pq_multi: %v", err)
				}
				var latestResPQFrame bin.Buffer
				if err := clientTransport.Recv(ctx, &latestResPQFrame); err != nil {
					t.Fatalf("receive repeated resPQ: %v", err)
				}
				resPQ, ok = exchangeTestDecodeResPQ(latestResPQFrame.Copy())
				if !ok {
					t.Fatal("decode repeated resPQ")
				}
				if resPQ.Nonce != latestNonce {
					t.Fatalf("repeated resPQ nonce = %v, want %v", resPQ.Nonce, latestNonce)
				}
				if resPQ.ServerNonce != firstResPQ.ServerNonce {
					t.Fatalf("server nonce changed across repeated req_pq_multi: %v then %v", firstResPQ.ServerNonce, resPQ.ServerNonce)
				}
			}
			nonce, serverNonce := resPQ.Nonce, resPQ.ServerNonce
			if tt.echoFirstResPQNonce {
				nonce, serverNonce = firstResPQ.Nonce, firstResPQ.ServerNonce
			}
			innerDC := tt.innerDC
			if innerDC == 0 {
				innerDC = 2
			}
			inner := &mt.PQInnerDataDC{
				Pq: resPQ.Pq, P: []byte{3}, Q: []byte{101},
				Nonce: nonce, ServerNonce: serverNonce,
				NewNonce: bin.Int256{1, 2, 3, 4, 5, 6, 7, 8}, DC: innerDC,
			}
			var innerData bin.Buffer
			if err := inner.Encode(&innerData); err != nil {
				t.Fatalf("encode inner data: %v", err)
			}
			encryptedData, err := crypto.RSAPad(innerData.Buf, &rsaKey.PublicKey, rand.Reader)
			if err != nil {
				t.Fatalf("encrypt inner data: %v", err)
			}
			request := &mt.ReqDHParamsRequest{
				Nonce: nonce, ServerNonce: serverNonce,
				P: []byte{3}, Q: []byte{101},
				PublicKeyFingerprint: (exchange.PublicKey{RSA: &rsaKey.PublicKey}).Fingerprint(),
				EncryptedData:        encryptedData,
			}
			if tt.rewriteReqDH != nil {
				if err := tt.rewriteReqDH(request); err != nil {
					t.Fatalf("rewrite req_DH_params: %v", err)
				}
			}
			if err := send(request); err != nil {
				t.Fatalf("send req_DH_params: %v", err)
			}
			var response bin.Buffer
			err = clientTransport.Recv(ctx, &response)
			var protocolErr *codec.ProtocolErr
			if !errors.As(err, &protocolErr) || protocolErr.Code != tt.wantCode {
				t.Fatalf("req_DH_params response = %v, want protocol code %d", err, tt.wantCode)
			}

			if tt.wantClose {
				if err := rawConn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatalf("set close deadline: %v", err)
				}
				var next [1]byte
				if _, err := rawConn.Read(next[:]); !errors.Is(err, io.EOF) {
					t.Fatalf("read after protocol error = %v, want server-initiated connection close", err)
				}
			} else {
				nextNonce := bin.Int128{9, 10, 11, 12}
				if err := send(&mt.ReqPqMultiRequest{Nonce: nextNonce}); err != nil {
					t.Fatalf("send req_pq_multi after wrong DC: %v", err)
				}
				var nextResPQFrame bin.Buffer
				if err := clientTransport.Recv(ctx, &nextResPQFrame); err != nil {
					t.Fatalf("receive resPQ after wrong DC: %v", err)
				}
				nextResPQ, ok := exchangeTestDecodeResPQ(nextResPQFrame.Copy())
				if !ok || nextResPQ.Nonce != nextNonce {
					t.Fatalf("resPQ after wrong DC = (%v, %t), want nonce %v", nextResPQ.Nonce, ok, nextNonce)
				}
			}
			exchangeTestAssertNoStoredKeys(t, keys)
		})
	}
}

func TestExchangeRejectionLogsReasonAndConnectionID(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	logSink := &exchangeLogCapture{}
	server := New(exchange.PrivateKey{RSA: rsaKey}, 2, NewMemoryAuthKeyStore(), nil, slog.New(logSink))
	SetExchangePQForTest(server)
	firstFrame := exchangeTestPlainFrame(
		t, int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)),
		&mt.ReqPqMultiRequest{Nonce: bin.Int128{1, 2, 3, 4}},
	)
	var first bin.Buffer
	first.ResetTo(firstFrame)
	conn := &exchangeTestReqDHConn{
		t: t, rsaKey: rsaKey,
		rewriteReqDH: exchangeTestRewriteOuterReqDH("wrong product"),
	}
	diagnostics := &transportCloseDiagnostics{connectionID: "exchange-test-connection"}
	var attempts int
	err = server.runExchangeWithCloseDiagnosticsForPath(
		t.Context(), conn, &first, netip.MustParseAddr("192.0.2.1"), diagnostics,
		&attempts, store.RateLimitListenerTailnet, ListenerPathLimited,
	)
	if !errors.Is(err, errKeyExchangeRejected) {
		t.Fatalf("run exchange = %v, want rejected", err)
	}
	if logSink.records == 0 {
		t.Fatal("rejected exchange was not logged")
	}
	if logSink.record.Level != slog.LevelDebug || logSink.record.Message != "key exchange rejected" {
		t.Fatalf("rejection log = (%s, %q), want DEBUG key exchange rejected", logSink.record.Level, logSink.record.Message)
	}
	attrs := make(map[string]slog.Value)
	logSink.record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value
		return true
	})
	if got, want := attrs["connection_id"].String(), "exchange-test-connection"; got != want {
		t.Fatalf("rejection log connection_id = %q, want %q", got, want)
	}
	reason, ok := attrs["err"].Any().(error)
	if !ok || reason.Error() != "req_DH_params p and q product does not match resPQ pq" {
		t.Fatalf("rejection log err = %v, want parameter rejection reason", attrs["err"].Any())
	}
}

func TestExchangeRejectsMismatchedInnerDataWithAuthKeyNotFound(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	for _, kind := range []string{"p_q_inner_data", "p_q_inner_data_dc", "p_q_inner_data_temp_dc"} {
		for _, field := range []string{"pq", "p", "q", "nonce", "server_nonce"} {
			t.Run(fmt.Sprintf("%s/%s", kind, field), func(t *testing.T) {
				keys, ok := NewMemoryAuthKeyStore().(*memoryAuthKeyStore)
				if !ok {
					t.Fatal("memory auth-key store has unexpected type")
				}
				server := New(privateKey, 2, keys, nil, nil)
				protocolErrors, err := exchangeTestRunPersistedHandshake(
					t, server, privateKey,
					exchangeTestRewriteInnerData(rsaKey, kind, field),
				)
				if err != nil {
					t.Fatalf("server key exchange: %v", err)
				}
				if len(protocolErrors) != 1 || protocolErrors[0] != -codec.CodeAuthKeyNotFound {
					t.Fatalf("server protocol errors = %v, want one -404", protocolErrors)
				}
				exchangeTestAssertNoStoredKeys(t, keys)
			})
		}
	}
}

func exchangeTestRewriteOuterReqDH(name string) func(*mt.ReqDHParamsRequest) error {
	return func(request *mt.ReqDHParamsRequest) error {
		switch name {
		case "wrong product":
			q := new(big.Int).SetBytes(request.Q)
			request.Q = q.Add(q, big.NewInt(1)).Bytes()
		case "unit p":
			pq := new(big.Int).Mul(new(big.Int).SetBytes(request.P), new(big.Int).SetBytes(request.Q))
			request.P = []byte{1}
			request.Q = pq.Bytes()
		case "swapped p and q":
			p, q := append([]byte(nil), request.P...), append([]byte(nil), request.Q...)
			if new(big.Int).SetBytes(p).Cmp(new(big.Int).SetBytes(q)) >= 0 {
				return errors.New("test client did not send ordered p and q")
			}
			request.P, request.Q = q, p
		case "wrong nonce":
			request.Nonce[0] ^= 1
		case "wrong server nonce":
			request.ServerNonce[0] ^= 1
		case "oversized p":
			p, q := make([]byte, 1<<16), make([]byte, 1<<16)
			p[0], q[0] = 1, 2
			request.P, request.Q = p, q
		case "oversized q":
			q := make([]byte, 1<<16)
			q[0] = 1
			request.Q = q
		default:
			return fmt.Errorf("unknown outer req_DH_params mutation %q", name)
		}
		return nil
	}
}

func exchangeTestRewriteInnerData(
	rsaKey *rsa.PrivateKey,
	kind string,
	field string,
) func(*mt.ReqDHParamsRequest) error {
	return func(request *mt.ReqDHParamsRequest) error {
		decrypted, err := crypto.DecodeRSAPad(request.EncryptedData, rsaKey)
		if err != nil {
			return fmt.Errorf("decrypt client inner data: %w", err)
		}
		var dataBuffer bin.Buffer
		dataBuffer.ResetTo(decrypted)
		inner, err := mt.DecodePQInnerData(&dataBuffer)
		if err != nil {
			return fmt.Errorf("decode client inner data: %w", err)
		}

		values := exchangeTestInnerValues{
			pq:          append([]byte(nil), inner.GetPq()...),
			p:           append([]byte(nil), inner.GetP()...),
			q:           append([]byte(nil), inner.GetQ()...),
			nonce:       inner.GetNonce(),
			serverNonce: inner.GetServerNonce(),
			newNonce:    inner.GetNewNonce(),
		}
		switch value := inner.(type) {
		case *mt.PQInnerData:
		case *mt.PQInnerDataDC:
			values.dc = value.DC
		case *mt.PQInnerDataTempDC:
			values.dc = value.DC
			values.expiresIn = value.ExpiresIn
		default:
			return fmt.Errorf("unsupported inner data kind %T", inner)
		}

		switch field {
		case "pq":
			values.pq = []byte{1}
		case "p":
			values.p = []byte{1}
		case "q":
			values.q = []byte{1}
		case "nonce":
			values.nonce[0] ^= 1
		case "server_nonce":
			values.serverNonce[0] ^= 1
		default:
			return fmt.Errorf("unknown inner data field %q", field)
		}

		var rewritten bin.Encoder
		switch kind {
		case "p_q_inner_data":
			rewritten = &mt.PQInnerData{
				Pq: values.pq, P: values.p, Q: values.q, Nonce: values.nonce,
				ServerNonce: values.serverNonce, NewNonce: values.newNonce,
			}
		case "p_q_inner_data_dc":
			rewritten = &mt.PQInnerDataDC{
				Pq: values.pq, P: values.p, Q: values.q, Nonce: values.nonce,
				ServerNonce: values.serverNonce, NewNonce: values.newNonce, DC: values.dc,
			}
		case "p_q_inner_data_temp_dc":
			expiresIn := values.expiresIn
			if expiresIn <= 0 {
				expiresIn = 86400
			}
			rewritten = &mt.PQInnerDataTempDC{
				Pq: values.pq, P: values.p, Q: values.q, Nonce: values.nonce,
				ServerNonce: values.serverNonce, NewNonce: values.newNonce,
				DC: values.dc, ExpiresIn: expiresIn,
			}
		default:
			return fmt.Errorf("unknown inner data kind %q", kind)
		}

		dataBuffer.Reset()
		if err := rewritten.Encode(&dataBuffer); err != nil {
			return fmt.Errorf("encode rewritten inner data: %w", err)
		}
		request.EncryptedData, err = crypto.RSAPad(dataBuffer.Buf, &rsaKey.PublicKey, rand.Reader)
		if err != nil {
			return fmt.Errorf("encrypt rewritten inner data: %w", err)
		}
		return nil
	}
}

type exchangeTestInnerValues struct {
	pq          []byte
	p           []byte
	q           []byte
	nonce       bin.Int128
	serverNonce bin.Int128
	newNonce    bin.Int256
	dc          int
	expiresIn   int
}

func exchangeTestRunPersistedHandshake(
	t *testing.T,
	server *Server,
	privateKey exchange.PrivateKey,
	rewriteReqDH func(*mt.ReqDHParamsRequest) error,
) ([]int32, error) {
	t.Helper()
	SetExchangePQForTest(server)
	nonce := bin.Int128{1, 2, 3, 4}
	firstFrame := exchangeTestPlainFrame(
		t, int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)),
		&mt.ReqPqMultiRequest{Nonce: nonce},
	)
	var first bin.Buffer
	first.ResetTo(firstFrame)
	conn := &exchangeTestReqDHConn{
		t:            t,
		rsaKey:       privateKey.RSA,
		rewriteReqDH: rewriteReqDH,
	}
	err := server.runExchange(
		t.Context(), conn, &first, netip.MustParseAddr("192.0.2.1"),
	)
	if closeErr := conn.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	return conn.protocolErrors, err
}

type exchangeTestReqDHConn struct {
	t              *testing.T
	rsaKey         *rsa.PrivateKey
	rewriteReqDH   func(*mt.ReqDHParamsRequest) error
	sent           [][]byte
	protocolErrors []int32
}

func (c *exchangeTestReqDHConn) Send(_ context.Context, b *bin.Buffer) error {
	c.sent = append(c.sent, b.Copy())
	if len(b.Buf) == 4 && b.Buf[0] == 0x6c && b.Buf[1] == 0xfe && b.Buf[2] == 0xff && b.Buf[3] == 0xff {
		c.protocolErrors = append(c.protocolErrors, -codec.CodeAuthKeyNotFound)
	}
	return nil
}

func (c *exchangeTestReqDHConn) Recv(_ context.Context, b *bin.Buffer) error {
	if len(c.sent) != 1 {
		return fmt.Errorf("expected one resPQ before req_DH_params, got %d sends", len(c.sent))
	}
	resPQ, ok := exchangeTestDecodeResPQ(c.sent[0])
	if !ok {
		return errors.New("decode resPQ response")
	}
	inner := &mt.PQInnerDataDC{
		Pq: resPQ.Pq, P: []byte{3}, Q: []byte{101},
		Nonce: resPQ.Nonce, ServerNonce: resPQ.ServerNonce,
		NewNonce: bin.Int256{1, 2, 3, 4, 5, 6, 7, 8}, DC: 2,
	}
	var innerBuffer bin.Buffer
	if err := inner.Encode(&innerBuffer); err != nil {
		return fmt.Errorf("encode inner data: %w", err)
	}
	encryptedData, err := crypto.RSAPad(innerBuffer.Buf, &c.rsaKey.PublicKey, rand.Reader)
	if err != nil {
		return fmt.Errorf("encrypt inner data: %w", err)
	}
	request := &mt.ReqDHParamsRequest{
		Nonce: resPQ.Nonce, ServerNonce: resPQ.ServerNonce,
		P: []byte{3}, Q: []byte{101},
		PublicKeyFingerprint: (exchange.PublicKey{RSA: &c.rsaKey.PublicKey}).Fingerprint(),
		EncryptedData:        encryptedData,
	}
	if c.rewriteReqDH != nil {
		if err := c.rewriteReqDH(request); err != nil {
			return err
		}
	}
	frame := exchangeTestPlainFrame(
		c.t, int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)), request,
	)
	b.ResetTo(frame)
	return nil
}

func (*exchangeTestReqDHConn) Close() error { return nil }

func exchangeTestAssertNoStoredKeys(t *testing.T, keys *memoryAuthKeyStore) {
	t.Helper()
	keys.mu.Lock()
	defer keys.mu.Unlock()
	if len(keys.keys) != 0 || len(keys.temporaryKeys) != 0 {
		t.Fatalf("rejected exchange persisted keys: permanent=%d temporary=%d", len(keys.keys), len(keys.temporaryKeys))
	}
}
