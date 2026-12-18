package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/netip"
	"os"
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

type exchangeTestClientConn struct {
	transport.Conn

	rsaKey              *rsa.PrivateKey
	fault               string
	fakeReqPQ           *mt.ReqPqMultiRequest
	fakeReqPQSent       bool
	fakeResponseSkipped bool
	fakeSendDone        chan error
	pendingRealReqPQ    []byte
	initialNonce        bin.Int128
	resPQs              []mt.ResPQ
	aesKey              []byte
	aesIV               []byte
}

func (c *exchangeTestClientConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if err := c.Conn.Recv(ctx, b); err != nil {
		if c.fakeSendDone != nil && !c.fakeResponseSkipped {
			return errors.Join(err, <-c.fakeSendDone)
		}
		return err
	}
	if res, ok := exchangeTestDecodeResPQ(b.Copy()); ok {
		c.resPQs = append(c.resPQs, res)
	}
	if c.fakeReqPQ != nil && c.fakeReqPQSent && !c.fakeResponseSkipped {
		c.fakeResponseSkipped = true
		if err := <-c.fakeSendDone; err != nil {
			return err
		}
		var realRequest bin.Buffer
		realRequest.ResetTo(c.pendingRealReqPQ)
		if err := c.Conn.Send(ctx, &realRequest); err != nil {
			return err
		}
		var realResponse bin.Buffer
		if err := c.Conn.Recv(ctx, &realResponse); err != nil {
			return err
		}
		res, ok := exchangeTestDecodeResPQ(realResponse.Copy())
		if !ok {
			return errors.New("real req_pq did not receive ResPQ")
		}
		c.resPQs = append(c.resPQs, res)
		b.ResetTo(realResponse.Copy())
	}
	return nil
}

func (c *exchangeTestClientConn) Send(ctx context.Context, b *bin.Buffer) error {
	wire := b.Copy()
	var message proto.UnencryptedMessage
	var frame bin.Buffer
	frame.ResetTo(wire)
	if err := message.Decode(&frame); err != nil {
		return c.Conn.Send(ctx, b)
	}

	var payload bin.Buffer
	payload.ResetTo(message.MessageData)
	id, err := payload.PeekID()
	if err != nil {
		return c.Conn.Send(ctx, b)
	}
	modified := false
	switch id {
	case mt.ReqPqMultiRequestTypeID:
		var request mt.ReqPqMultiRequest
		if err := request.Decode(&payload); err != nil {
			return err
		}
		c.initialNonce = request.Nonce
		if c.fakeReqPQ != nil && !c.fakeReqPQSent {
			fakeRequest := *c.fakeReqPQ
			if fakeRequest.Nonce == c.initialNonce {
				return errors.New("fake req_pq nonce must differ from the real nonce")
			}
			fakeFrame, err := exchangeTestEncodePlainFrame(
				int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)), &fakeRequest,
			)
			if err != nil {
				return err
			}
			c.pendingRealReqPQ = wire
			c.fakeSendDone = make(chan error, 1)
			c.fakeReqPQSent = true
			go func() {
				var fakeBuffer bin.Buffer
				fakeBuffer.ResetTo(fakeFrame)
				c.fakeSendDone <- c.Conn.Send(ctx, &fakeBuffer)
			}()
			return nil
		}
		frame.ResetTo(wire)
		return c.Conn.Send(ctx, &frame)
	case mt.ReqDHParamsRequestTypeID:
		var request mt.ReqDHParamsRequest
		if err := request.Decode(&payload); err != nil {
			return err
		}
		switch c.fault {
		case "req-dh-decrypt":
			request.EncryptedData = []byte{1}
			modified = true
		case "set-client-decrypt", "set-client-decode":
			decrypted, err := crypto.DecodeRSAPad(request.EncryptedData, c.rsaKey)
			if err != nil {
				return err
			}
			var innerBuffer bin.Buffer
			innerBuffer.ResetTo(decrypted)
			inner, err := mt.DecodePQInnerData(&innerBuffer)
			if err != nil {
				return err
			}
			c.aesKey, c.aesIV = crypto.TempAESKeys(inner.GetNewNonce().BigInt(), inner.GetServerNonce().BigInt())
		}
		if modified {
			payload.Reset()
			if err := request.Encode(&payload); err != nil {
				return err
			}
		}
	case mt.SetClientDHParamsRequestTypeID:
		var request mt.SetClientDHParamsRequest
		if err := request.Decode(&payload); err != nil {
			return err
		}
		switch c.fault {
		case "set-client-decrypt":
			request.EncryptedData = []byte{1}
			modified = true
		case "set-client-decode":
			request.EncryptedData, err = crypto.EncryptExchangeAnswer(rand.Reader, []byte{0, 0, 0, 0}, c.aesKey, c.aesIV)
			if err != nil {
				return err
			}
			modified = true
		}
		if modified {
			payload.Reset()
			if err := request.Encode(&payload); err != nil {
				return err
			}
		}
	}
	if !modified {
		frame.ResetTo(wire)
		return c.Conn.Send(ctx, &frame)
	}

	message.MessageData = payload.Copy()
	frame.Reset()
	if err := message.Encode(&frame); err != nil {
		return err
	}
	return c.Conn.Send(ctx, &frame)
}

func exchangeTestDecodeResPQ(wire []byte) (mt.ResPQ, bool) {
	var message proto.UnencryptedMessage
	var frame bin.Buffer
	frame.ResetTo(wire)
	if err := message.Decode(&frame); err != nil {
		return mt.ResPQ{}, false
	}
	frame.ResetTo(message.MessageData)
	var res mt.ResPQ
	if err := res.Decode(&frame); err != nil {
		return mt.ResPQ{}, false
	}
	return res, true
}

func exchangeTestEncodePlainFrame(messageID int64, request bin.Encoder) ([]byte, error) {
	var data bin.Buffer
	if err := request.Encode(&data); err != nil {
		return nil, err
	}
	var frame bin.Buffer
	if err := (proto.UnencryptedMessage{MessageID: messageID, MessageData: data.Copy()}).Encode(&frame); err != nil {
		return nil, err
	}
	return frame.Copy(), nil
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
		wantError  bool
	}{
		{name: "permanent"},
		{name: "temporary", temporary: true, expiresIn: 86400, wantExpiry: 86400},
		{name: "temporary max expiry", temporary: true, expiresIn: 1<<31 - 1, wantExpiry: 1<<31 - 1},
		{name: "temporary zero expiry", temporary: true, wantError: true},
		{name: "temporary negative expiry", temporary: true, expiresIn: -5, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
			if err != nil {
				t.Fatalf("generate RSA key: %v", err)
			}
			privateKey := exchange.PrivateKey{RSA: rsaKey}
			server := New(privateKey, 2, NewMemoryAuthKeyStore(), nil, nil)
			SetExchangePQForTest(server)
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
				if err != nil {
					if closeErr := serverConn.Close(); closeErr != nil {
						t.Errorf("close server transport after rejected exchange: %v", closeErr)
					}
				}
				serverDone <- serverOutcome{result: result, err: err}
			}()

			exchanger := exchange.NewExchanger(client, 2)
			if tt.temporary {
				exchanger = exchanger.WithTempMode(int(tt.expiresIn))
			}
			clientResult, err := exchanger.Client([]exchange.PublicKey{privateKey.Public()}).Run(ctx)
			outcome := <-serverDone
			if tt.wantError {
				if err == nil {
					t.Fatal("client key exchange succeeded with a non-positive temporary lifetime")
				}
				var exchangeErr *exchange.ServerExchangeError
				if !errors.As(outcome.err, &exchangeErr) || exchangeErr.Code != codec.CodeAuthKeyNotFound {
					t.Fatalf("server key exchange error = %v, want auth-key-not-found ServerExchangeError", outcome.err)
				}
				if !tt.temporary || clientResult.AuthKey != (crypto.AuthKey{}) {
					t.Fatal("rejected temporary exchange produced a client auth key")
				}
				return
			}
			if err != nil {
				t.Fatalf("client key exchange: %v", err)
			}
			if outcome.err != nil {
				t.Fatalf("server key exchange: %v", outcome.err)
			}
			if decryptCalls != 1 {
				t.Fatalf("RSA decrypt calls = %d, want one", decryptCalls)
			}
			serverResult, ok := outcome.result.(authKeyExchangeResult)
			if !ok {
				t.Fatal("server exchange result does not report key kind and expiry")
			}
			if clientResult.AuthKey != serverResult.key {
				t.Fatal("client and server derived different auth keys")
			}
			if got, want := serverResult.IsTemporary(), tt.temporary; got != want {
				t.Fatalf("temporary = %t, want %t", got, want)
			}
			if got, want := serverResult.ExpiresIn(), tt.wantExpiry; got != want {
				t.Fatalf("expires_in = %d, want %d", got, want)
			}
		})
	}
}

func TestTemporaryExchangePersistsApartFromPermanentKeys(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	keys := NewMemoryAuthKeyStore()
	server := New(privateKey, 2, keys, nil, nil)
	SetExchangePQForTest(server)
	clientConn, serverConn := transport.Intermediate.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	t.Cleanup(func() {
		if err := clientConn.Close(); err != nil {
			t.Errorf("close client transport: %v", err)
		}
	})
	t.Cleanup(func() {
		if err := serverConn.Close(); err != nil {
			t.Errorf("close server transport: %v", err)
		}
	})
	type clientOutcome struct {
		result exchange.ClientExchangeResult
		err    error
	}
	clientDone := make(chan clientOutcome, 1)
	go func() {
		result, err := exchange.NewExchanger(clientConn, 2).
			WithTempMode(3600).
			Client([]exchange.PublicKey{privateKey.Public()}).Run(ctx)
		clientDone <- clientOutcome{result: result, err: err}
	}()

	var first bin.Buffer
	if err := serverConn.Recv(ctx, &first); err != nil {
		t.Fatalf("receive first exchange frame: %v", err)
	}
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- server.runExchange(ctx, serverConn, &first, netip.MustParseAddr("192.0.2.1"))
	}()
	clientResult := <-clientDone
	if clientResult.err != nil {
		t.Fatalf("client key exchange: %v", clientResult.err)
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("server key exchange: %v", err)
	}

	memory, ok := keys.(*memoryAuthKeyStore)
	if !ok {
		t.Fatal("memory auth-key store has unexpected type")
	}
	memory.mu.Lock()
	_, permanent := memory.keys[clientResult.result.AuthKey.ID]
	memory.mu.Unlock()
	if permanent {
		t.Fatal("temporary exchange key was stored as a permanent auth key")
	}
}

func TestTemporaryExchangeRejectsNonPositiveLifetimeWithoutPersistence(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	for _, expiresIn := range []int{0, -5} {
		t.Run(fmt.Sprintf("expires_in_%d", expiresIn), func(t *testing.T) {
			keys, ok := NewMemoryAuthKeyStore().(*memoryAuthKeyStore)
			if !ok {
				t.Fatal("memory auth-key store has unexpected type")
			}
			server := New(privateKey, 2, keys, nil, nil)
			SetExchangePQForTest(server)
			clientConn, serverConn := transport.Intermediate.Pipe()
			ctx, cancel := context.WithTimeout(t.Context(), exchange.DefaultTimeout)
			defer cancel()
			t.Cleanup(func() {
				if err := clientConn.Close(); err != nil {
					t.Errorf("close client transport: %v", err)
				}
			})
			t.Cleanup(func() {
				if err := serverConn.Close(); err != nil {
					t.Errorf("close server transport: %v", err)
				}
			})

			type clientOutcome struct {
				result exchange.ClientExchangeResult
				err    error
			}
			clientDone := make(chan clientOutcome, 1)
			go func() {
				result, err := exchange.NewExchanger(clientConn, 2).
					WithTempMode(expiresIn).
					Client([]exchange.PublicKey{privateKey.Public()}).Run(ctx)
				clientDone <- clientOutcome{result: result, err: err}
			}()

			var first bin.Buffer
			if err := serverConn.Recv(ctx, &first); err != nil {
				t.Fatalf("receive first exchange frame: %v", err)
			}
			serverDone := make(chan error, 1)
			go func() {
				serverDone <- server.runExchange(ctx, serverConn, &first, netip.MustParseAddr("192.0.2.1"))
			}()
			clientResult := <-clientDone
			if clientResult.err == nil {
				t.Fatal("temporary key exchange succeeded with a non-positive lifetime")
			}
			if err := <-serverDone; err != nil {
				t.Fatalf("server exchange: %v", err)
			}
			keys.mu.Lock()
			defer keys.mu.Unlock()
			if len(keys.keys) != 0 || len(keys.temporaryKeys) != 0 {
				t.Fatalf("rejected exchange persisted keys: permanent=%d temporary=%d", len(keys.keys), len(keys.temporaryKeys))
			}
		})
	}
}

func TestExchangeGeneratesRandomPQForEachHandshake(t *testing.T) {
	var godebug []string
	for setting := range strings.SplitSeq(os.Getenv("GODEBUG"), ",") {
		if setting != "" && !strings.HasPrefix(setting, "cryptocustomrand=") {
			godebug = append(godebug, setting)
		}
	}
	// crypto/rand.Prime uses the supplied reader only with this GODEBUG setting.
	t.Setenv("GODEBUG", strings.Join(append(godebug, "cryptocustomrand=1"), ","))

	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	serverRand := newExchangeTestPQRandomReader()
	factors := exchangeTestPQFactors(t, newExchangeTestPQRandomReader(), 2)
	server := New(privateKey, 2, NewMemoryAuthKeyStore(), nil, nil)
	server.cipher = crypto.NewServerCipher(serverRand)
	values := make([]*big.Int, 0, 2)
	for range 2 {
		resPQ := exchangeTestReadResPQ(t, server)
		values = append(values, new(big.Int).SetBytes(resPQ.Pq))
	}
	if values[0].Cmp(values[1]) == 0 {
		t.Fatalf("successive handshakes advertised the same pq: %x", values[0])
	}
	for i, pq := range values {
		p, q := factors[i].p, factors[i].q
		if p.BitLen() != 31 || q.BitLen() != 31 {
			t.Fatalf("pq %d factors have bit lengths %d and %d, want 31", i, p.BitLen(), q.BitLen())
		}
		if p.Cmp(q) == 0 {
			t.Fatalf("pq %d uses repeated prime factors: %s", i, p)
		}
		if !p.ProbablyPrime(20) || !q.ProbablyPrime(20) {
			t.Fatalf("pq %d factors are not both prime: %s, %s", i, p, q)
		}
		if got := new(big.Int).Mul(p, q); got.Cmp(pq) != 0 {
			t.Fatalf("pq %d = %s, want product %s from the server nonce, p, q draw order", i, pq, got)
		}
	}
}

type exchangePQFactorPair struct {
	p *big.Int
	q *big.Int
}

type exchangeTestPQRandomReader struct {
	counter uint64
	block   [sha256.Size]byte
	offset  int
}

func newExchangeTestPQRandomReader() *exchangeTestPQRandomReader {
	return &exchangeTestPQRandomReader{counter: 1, offset: sha256.Size}
}

// Read keeps crypto/rand.Prime's optional one-byte probe from shifting the stream.
func (r *exchangeTestPQRandomReader) Read(p []byte) (int, error) {
	if len(p) == 1 {
		p[0] = 0
		return 1, nil
	}
	total := len(p)
	for len(p) > 0 {
		if r.offset == len(r.block) {
			var counter [8]byte
			binary.LittleEndian.PutUint64(counter[:], r.counter)
			r.block = sha256.Sum256(counter[:])
			r.counter++
			r.offset = 0
		}
		n := copy(p, r.block[r.offset:])
		p = p[n:]
		r.offset += n
	}
	return total, nil
}

// exchangeTestPQFactors mirrors exchangeWithRSADecrypt's random draw order:
// server nonce, then serverExchangePQ's p and q. Keep it in sync if that order changes.
func exchangeTestPQFactors(t *testing.T, reader io.Reader, handshakes int) []exchangePQFactorPair {
	t.Helper()
	factors := make([]exchangePQFactorPair, 0, handshakes)
	for range handshakes {
		if _, err := crypto.RandInt128(reader); err != nil {
			t.Fatalf("generate expected server nonce: %v", err)
		}
		p, err := rand.Prime(reader, 31)
		if err != nil {
			t.Fatalf("generate expected p factor: %v", err)
		}
		var q *big.Int
		for {
			q, err = rand.Prime(reader, 31)
			if err != nil {
				t.Fatalf("generate expected q factor: %v", err)
			}
			if p.Cmp(q) != 0 {
				break
			}
		}
		factors = append(factors, exchangePQFactorPair{
			p: p,
			q: q,
		})
	}
	return factors
}

func exchangeTestReadResPQ(t *testing.T, server *Server) mt.ResPQ {
	t.Helper()
	client, serverConn := transport.Intermediate.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), exchange.DefaultTimeout)
	serverDone := make(chan struct{})
	var serverErr error
	go func() {
		_, serverErr = server.exchange(ctx, serverConn)
		close(serverDone)
	}()
	t.Cleanup(func() {
		cancel()
		if err := client.Close(); err != nil {
			t.Errorf("close client transport: %v", err)
		}
		if err := serverConn.Close(); err != nil {
			t.Errorf("close server transport: %v", err)
		}
		<-serverDone
	})

	nonce := bin.Int128{1}
	frame := exchangeTestPlainFrame(t, int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)), &mt.ReqPqMultiRequest{Nonce: nonce})
	request := &bin.Buffer{Buf: frame}
	if err := client.Send(ctx, request); err != nil {
		if closeErr := client.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close client transport: %w", closeErr))
		}
		<-serverDone
		t.Fatalf("send req_pq_multi: %v (server exchange: %v)", err, serverErr)
	}
	var response bin.Buffer
	if err := client.Recv(ctx, &response); err != nil {
		if closeErr := client.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close client transport: %w", closeErr))
		}
		<-serverDone
		t.Fatalf("receive resPQ: %v (server exchange: %v)", err, serverErr)
	}
	resPQ, ok := exchangeTestDecodeResPQ(response.Copy())
	if !ok {
		t.Fatal("decode resPQ response")
	}
	if resPQ.Nonce != nonce {
		t.Fatalf("resPQ nonce = %v, want %v", resPQ.Nonce, nonce)
	}
	if err := client.Close(); err != nil {
		<-serverDone
		t.Fatalf("close client transport before server exchange returns: %v (server exchange: %v)", err, serverErr)
	}
	<-serverDone
	if !isClientCloseError(serverErr) {
		t.Fatalf("server exchange after client close = %v, want EOF or closed pipe", serverErr)
	}
	return resPQ
}

func exchangePQForTest() (*big.Int, error) {
	return new(big.Int).Mul(big.NewInt(3), big.NewInt(101)), nil
}

func TestExchangeIgnoresLeadingFakeReqPQAndUsesRealNonce(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	server := New(privateKey, 2, NewMemoryAuthKeyStore(), nil, nil)
	fakeNonce := bin.Int128{1, 2, 3, 4}
	conn := &exchangeTestClientConn{
		rsaKey:    rsaKey,
		fakeReqPQ: &mt.ReqPqMultiRequest{Nonce: fakeNonce},
	}
	clientResult, serverResult, clientErr, serverErr := exchangeTestRunHandshake(t, server, privateKey, conn)
	if clientErr != nil {
		t.Fatalf("client key exchange: %v", clientErr)
	}
	if serverErr != nil {
		t.Fatalf("server key exchange: %v", serverErr)
	}
	if !conn.fakeReqPQSent {
		t.Fatal("fake req_pq_multi was not sent")
	}
	if len(conn.resPQs) != 2 {
		t.Fatalf("received %d ResPQ messages, want fake and real request responses", len(conn.resPQs))
	}
	if conn.resPQs[0].Nonce != fakeNonce {
		t.Fatalf("first ResPQ nonce = %v, want fake request nonce %v", conn.resPQs[0].Nonce, fakeNonce)
	}
	if conn.resPQs[0].Nonce == conn.initialNonce {
		t.Fatal("fake and real req_pq requests used the same nonce")
	}
	if conn.resPQs[1].Nonce != conn.initialNonce {
		t.Fatalf("second ResPQ nonce = %v, want real request nonce %v", conn.resPQs[1].Nonce, conn.initialNonce)
	}
	if conn.resPQs[0].ServerNonce != conn.resPQs[1].ServerNonce {
		t.Fatalf("server nonce changed across fake req_pq: %v then %v", conn.resPQs[0].ServerNonce, conn.resPQs[1].ServerNonce)
	}
	if clientResult.AuthKey != serverResult.key {
		t.Fatal("client and server derived different auth keys after fake req_pq")
	}
}

func TestExchangeMalformedEncryptedDataReturnsAuthKeyNotFound(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, crypto.RSAKeyBits)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privateKey := exchange.PrivateKey{RSA: rsaKey}
	for _, fault := range []struct {
		name string
		kind string
	}{
		{name: "req_DH_params RSA decrypt", kind: "req-dh-decrypt"},
		{name: "set_client_DH_params decrypt", kind: "set-client-decrypt"},
		{name: "set_client_DH_params decode", kind: "set-client-decode"},
	} {
		t.Run(fault.name, func(t *testing.T) {
			server := New(privateKey, 2, NewMemoryAuthKeyStore(), nil, nil)
			conn := &exchangeTestClientConn{rsaKey: rsaKey, fault: fault.kind}
			_, _, clientErr, serverErr := exchangeTestRunHandshake(t, server, privateKey, conn)
			if clientErr == nil {
				t.Fatal("client exchange succeeded after malformed encrypted data")
			}
			var exchangeErr *exchange.ServerExchangeError
			if !errors.As(serverErr, &exchangeErr) {
				t.Fatalf("server error = %v, want ServerExchangeError", serverErr)
			}
			if exchangeErr.Code != codec.CodeAuthKeyNotFound {
				t.Fatalf("server error code = %d, want %d", exchangeErr.Code, codec.CodeAuthKeyNotFound)
			}
		})
	}
}

func TestExchangeAuthKeyTooBigReturnsAuthKeyNotFound(t *testing.T) {
	var key crypto.Key
	keyBits := uint(len(key) * 8)
	gB := new(big.Int).Lsh(big.NewInt(1), keyBits)
	dhPrime := new(big.Int).Lsh(big.NewInt(1), keyBits+1)
	_, err := serverExchangeAuthKey(gB, big.NewInt(1), dhPrime)
	var exchangeErr *exchange.ServerExchangeError
	if !errors.As(err, &exchangeErr) {
		t.Fatalf("auth key derivation error = %v, want ServerExchangeError", err)
	}
	if exchangeErr.Code != codec.CodeAuthKeyNotFound {
		t.Fatalf("auth key derivation error code = %d, want %d", exchangeErr.Code, codec.CodeAuthKeyNotFound)
	}
}

func exchangeTestRunHandshake(
	t *testing.T,
	server *Server,
	privateKey exchange.PrivateKey,
	conn *exchangeTestClientConn,
) (exchange.ClientExchangeResult, authKeyExchangeResult, error, error) {
	t.Helper()
	SetExchangePQForTest(server)
	client, serverConn := transport.Intermediate.Pipe()
	conn.Conn = client
	ctx, cancel := context.WithTimeout(t.Context(), exchange.DefaultTimeout)
	t.Cleanup(cancel)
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
	type outcome struct {
		result authKeyExchangeResult
		err    error
	}
	serverDone := make(chan outcome, 1)
	go func() {
		result, err := server.exchange(ctx, serverConn)
		if closeErr := serverConn.Close(); closeErr != nil {
			t.Errorf("close server transport after exchange: %v", closeErr)
		}
		serverDone <- outcome{result: result, err: err}
	}()
	clientResult, clientErr := exchange.NewExchanger(conn, 2).Client([]exchange.PublicKey{privateKey.Public()}).Run(ctx)
	serverOutcome := <-serverDone
	return clientResult, serverOutcome.result, clientErr, serverOutcome.err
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
			SetExchangePQForTest(server)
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
