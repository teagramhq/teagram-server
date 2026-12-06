package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"strings"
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

type exchangeLogCapture struct {
	record  slog.Record
	records int
}

func (*exchangeLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (s *exchangeLogCapture) Handle(_ context.Context, record slog.Record) error {
	s.record = record.Clone()
	s.records++
	return nil
}
func (s *exchangeLogCapture) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s *exchangeLogCapture) WithGroup(string) slog.Handler      { return s }

type exchangeScriptConn struct {
	recv      [][]byte
	sent      [][]byte
	sendErrAt int
	sendErr   error
}

type exchangeRSADecryptRunner interface {
	exchangeWithRSADecrypt(
		context.Context,
		transport.Conn,
		func([]byte, *rsa.PrivateKey) ([]byte, error),
	) (authKeyExchangeResult, error)
}

func (c *exchangeScriptConn) Recv(_ context.Context, b *bin.Buffer) error {
	if len(c.recv) == 0 {
		return io.EOF
	}
	b.ResetTo(c.recv[0])
	c.recv = c.recv[1:]
	return nil
}

func (c *exchangeScriptConn) Send(_ context.Context, b *bin.Buffer) error {
	c.sent = append(c.sent, b.Copy())
	if c.sendErrAt == len(c.sent) {
		return c.sendErr
	}
	return nil
}

func (c *exchangeScriptConn) Close() error { return nil }

func TestUnknownKeyExchangePathIsInternalError(t *testing.T) {
	logSink := &exchangeLogCapture{}
	server := New(exchange.PrivateKey{}, 2, NewMemoryAuthKeyStore(), nil, slog.New(logSink))
	conn := &exchangeScriptConn{}
	first := &bin.Buffer{}
	var attempts int
	err := server.runExchangeWithCloseDiagnosticsForPath(
		context.Background(), conn, first, netip.MustParseAddr("192.0.2.10"), nil,
		&attempts, store.RateLimitListenerPublic, ListenerPath(99),
	)
	if err == nil {
		t.Fatal("unknown listener path succeeded")
	}
	if len(conn.sent) != 0 {
		t.Fatalf("unknown path sent %d protocol replies, want none", len(conn.sent))
	}
	if logSink.records != 1 || logSink.record.Message != "invalid key exchange listener path" {
		t.Fatalf("log record = (%d, %q), want one internal path error", logSink.records, logSink.record.Message)
	}
}

func TestExchangeConnReturns404ForLookupMiss(t *testing.T) {
	keyID := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	frame := append([]byte(nil), keyID[:]...)
	handshake := make([]byte, 8)
	conn := &exchangeScriptConn{recv: [][]byte{frame, frame, frame, handshake}}
	var reported [][8]byte
	logSink := &exchangeLogCapture{}
	server := New(exchange.PrivateKey{}, 2, NewMemoryAuthKeyStore(), nil, slog.New(logSink))
	exchange := exchangeConn{
		Conn: conn,
		keys: NewMemoryAuthKeyStore(),
		onLookupMiss: func(id [8]byte) {
			if len(conn.sent) != len(reported)+1 {
				t.Errorf("lookup-miss callback ran after %d replies for %d misses", len(conn.sent), len(reported))
			}
			reported = append(reported, id)
			server.logAuthKeyNotFound(authKeyExchangeLookupMiss, id, netip.MustParseAddr("192.0.2.10"))
		},
	}

	var received bin.Buffer
	if err := exchange.Recv(context.Background(), &received); err != nil {
		t.Fatalf("receive handshake after rejection: %v", err)
	}
	var wantReply bin.Buffer
	wantReply.PutInt32(-404)
	if len(conn.sent) != 3 {
		t.Fatalf("sent replies = %d, want three -404 replies", len(conn.sent))
	}
	for i, sent := range conn.sent {
		if !bytes.Equal(sent, wantReply.Buf) {
			t.Fatalf("reply %d = %v, want -404", i, sent)
		}
	}
	if len(reported) != 3 || reported[0] != keyID || reported[1] != keyID || reported[2] != keyID {
		t.Fatalf("reported auth key IDs = %v, want %x", reported, keyID)
	}
	attrs := make(map[string]any)
	logSink.record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()
		return true
	})
	if logSink.records != 1 {
		t.Fatalf("exchange lookup miss log records = %d, want one sampled line", logSink.records)
	}
	if attrs["reason"] != "exchange_lookup_miss" || attrs["auth_key_id"] != "0102030405060708" || attrs["peer_addr"] != "192.0.2.10" {
		t.Fatalf("exchange diagnostic attrs = %v", attrs)
	}
	if _, ok := attrs["event_time"]; !ok {
		t.Fatal("exchange diagnostic has no event_time")
	}
	if _, ok := attrs["suppressed"]; !ok {
		t.Fatal("exchange diagnostic has no suppressed count")
	}
	server.exchangeLookupMissLog.last.Store(time.Now().Add(-preAuthLogInterval).UnixNano())
	server.logAuthKeyNotFound(authKeyExchangeLookupMiss, keyID, netip.MustParseAddr("192.0.2.10"))
	if logSink.records != 2 {
		t.Fatalf("exchange lookup miss log records after sample window = %d, want two", logSink.records)
	}
	var suppressed int64
	logSink.record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "suppressed" {
			suppressed = attr.Value.Int64()
		}
		return true
	})
	if suppressed != 2 {
		t.Fatalf("exchange lookup miss suppressed count = %d, want 2", suppressed)
	}
	if got := received.Copy(); string(got) != string(handshake) {
		t.Fatalf("received frame = %x, want following handshake %x", got, handshake)
	}
}

func TestExchangeReportsInnerDataKindAndLifetime(t *testing.T) {
	tests := []struct {
		name       string
		temporary  bool
		expiresIn  int32
		wantExpiry int32
	}{
		{name: "permanent"},
		{name: "temporary", temporary: true, expiresIn: 86400, wantExpiry: 86400},
		{name: "temporary max expiry", temporary: true, expiresIn: 1<<31 - 1, wantExpiry: 1<<31 - 1},
		{name: "temporary min expiry", temporary: true, expiresIn: -1 << 31, wantExpiry: -1 << 31},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
			if err != nil {
				t.Fatalf("generate RSA key: %v", err)
			}
			privateKey := exchange.PrivateKey{RSA: rsaKey}
			server := New(privateKey, 2, NewMemoryAuthKeyStore(), nil, nil)
			runner, ok := any(server).(exchangeRSADecryptRunner)
			if !ok {
				t.Fatal("server exchange does not expose its RSA decrypt operation")
			}
			client, serverConn := transport.Intermediate.Pipe()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Errorf("close client transport: %v", err)
				}
			})
			t.Cleanup(func() {
				if err := serverConn.Close(); err != nil {
					t.Errorf("close server transport: %v", err)
				}
			})

			type serverOutcome struct {
				result any
				err    error
			}
			serverDone := make(chan serverOutcome, 1)
			decryptCalls := 0
			go func() {
				result, err := runner.exchangeWithRSADecrypt(ctx, serverConn, func(data []byte, key *rsa.PrivateKey) ([]byte, error) {
					decryptCalls++
					return crypto.DecodeRSAPad(data, key)
				})
				serverDone <- serverOutcome{result: result, err: err}
			}()

			exchanger := exchange.NewExchanger(client, 2)
			if tt.temporary {
				exchanger = exchanger.WithTempMode(int(tt.expiresIn))
			}
			_, err = exchanger.Client([]exchange.PublicKey{privateKey.Public()}).Run(ctx)
			if err != nil {
				t.Fatalf("client key exchange: %v", err)
			}
			outcome := <-serverDone
			if outcome.err != nil {
				t.Fatalf("server key exchange: %v", outcome.err)
			}
			if decryptCalls != 1 {
				t.Fatalf("RSA decrypt calls = %d, want one", decryptCalls)
			}
			metadata, ok := outcome.result.(interface {
				IsTemporary() bool
				ExpiresIn() int32
			})
			if !ok {
				t.Fatal("server exchange result does not report key kind and expiry")
			}
			if got, want := metadata.IsTemporary(), tt.temporary; got != want {
				t.Fatalf("temporary = %t, want %t", got, want)
			}
			if got, want := metadata.ExpiresIn(), tt.wantExpiry; got != want {
				t.Fatalf("expires_in = %d, want %d", got, want)
			}
		})
	}
}

func TestExchangeValidatesStageAndMessageIDBeforeRSAPad(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	tests := []struct {
		name       string
		requests   []bin.Encoder
		directions []proto.MessageType
		wantError  string
	}{
		{
			name:       "wrong stage",
			requests:   []bin.Encoder{&mt.ReqDHParamsRequest{EncryptedData: []byte{1}}},
			directions: []proto.MessageType{proto.MessageFromClient},
			wantError:  "unexpected id",
		},
		{
			name: "wrong message ID",
			requests: []bin.Encoder{
				&mt.ReqPqMultiRequest{Nonce: bin.Int128{1}},
				&mt.ReqDHParamsRequest{EncryptedData: []byte{1}},
			},
			directions: []proto.MessageType{proto.MessageFromClient, proto.MessageServerResponse},
			wantError:  "bad msg type",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := New(exchange.PrivateKey{RSA: rsaKey}, 2, NewMemoryAuthKeyStore(), nil, nil)
			runner, ok := any(server).(exchangeRSADecryptRunner)
			if !ok {
				t.Fatal("server exchange does not expose its RSA decrypt operation")
			}
			frames := make([][]byte, len(tt.requests))
			for i, request := range tt.requests {
				messageID := int64(proto.NewMessageID(time.Now(), tt.directions[i]))
				frames[i] = exchangeTestPlainFrame(t, messageID, request)
			}
			conn := &exchangeScriptConn{recv: frames}
			decryptCalls := 0
			_, err := runner.exchangeWithRSADecrypt(context.Background(), conn, func([]byte, *rsa.PrivateKey) ([]byte, error) {
				decryptCalls++
				return nil, errors.New("RSA decrypt should not run")
			})
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("exchange error = %v, want %q", err, tt.wantError)
			}
			if decryptCalls != 0 {
				t.Fatalf("RSA decrypt calls = %d, want none", decryptCalls)
			}
		})
	}
}

func exchangeTestPlainFrame(t *testing.T, messageID int64, request bin.Encoder) []byte {
	t.Helper()
	var data bin.Buffer
	if err := request.Encode(&data); err != nil {
		t.Fatalf("encode exchange request: %v", err)
	}
	var frame bin.Buffer
	if err := (proto.UnencryptedMessage{MessageID: messageID, MessageData: data.Copy()}).Encode(&frame); err != nil {
		t.Fatalf("encode plaintext exchange frame: %v", err)
	}
	return frame.Copy()
}

func TestExchangeWrongDCUsesSameErrorForPermanentAndTemporaryInnerData(t *testing.T) {
	for _, tt := range []struct {
		name      string
		temporary bool
	}{
		{name: "permanent"},
		{name: "temporary", temporary: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
			if err != nil {
				t.Fatalf("generate RSA key: %v", err)
			}
			privateKey := exchange.PrivateKey{RSA: rsaKey}
			server := New(privateKey, 2, NewMemoryAuthKeyStore(), nil, nil)
			client, serverConn := transport.Intermediate.Pipe()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Errorf("close client transport: %v", err)
				}
			})
			t.Cleanup(func() {
				if err := serverConn.Close(); err != nil {
					t.Errorf("close server transport: %v", err)
				}
			})

			serverDone := make(chan error, 1)
			go func() {
				_, err := server.exchange(ctx, serverConn)
				if err != nil {
					if closeErr := serverConn.Close(); closeErr != nil {
						t.Errorf("close server transport: %v", closeErr)
					}
				}
				serverDone <- err
			}()

			exchanger := exchange.NewExchanger(client, 3)
			if tt.temporary {
				exchanger = exchanger.WithTempMode(86400)
			}
			if _, err := exchanger.Client([]exchange.PublicKey{privateKey.Public()}).Run(ctx); err == nil {
				t.Fatal("client key exchange succeeded with a wrong DC")
			}
			serverErr := <-serverDone
			var exchangeErr *exchange.ServerExchangeError
			if !errors.As(serverErr, &exchangeErr) {
				t.Fatalf("server error = %v, want ServerExchangeError", serverErr)
			}
			if exchangeErr.Code != codec.CodeWrongDC {
				t.Fatalf("server error code = %d, want %d", exchangeErr.Code, codec.CodeWrongDC)
			}
		})
	}
}
