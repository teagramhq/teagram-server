package mtproto

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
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
	for _, name := range []string{"wrong product", "swapped p and q", "wrong nonce", "wrong server nonce", "oversized p", "oversized q"} {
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
