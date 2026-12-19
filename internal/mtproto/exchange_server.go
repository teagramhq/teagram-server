package mtproto

/*
Portions of this file are adapted from github.com/gotd/td/exchange/server_flow.go
(v0.166.1).

MIT License
Copyright (c) 2020 Aleksandr Razumov

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"math/big"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/transport"
)

type serverReqPQ struct {
	typeID uint32
	nonce  bin.Int128
}

func (r *serverReqPQ) Decode(b *bin.Buffer) error {
	var (
		legacy mt.ReqPqRequest
		multi  mt.ReqPqMultiRequest
	)
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	r.typeID = id
	switch id {
	case legacy.TypeID():
		if err := legacy.Decode(b); err != nil {
			return err
		}
		r.nonce = legacy.Nonce
		return nil
	case multi.TypeID():
		if err := multi.Decode(b); err != nil {
			return err
		}
		r.nonce = multi.Nonce
		return nil
	default:
		return bin.NewUnexpectedID(id)
	}
}

type serverReqOrDH struct {
	typeID uint32
	dh     mt.ReqDHParamsRequest
	req    serverReqPQ
}

const serverExchangeDHPrimeHex = "" +
	"C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F" +
	"48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
	"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F64" +
	"2477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
	"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754" +
	"FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
	"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F" +
	"0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"

// serverExchangePQ draws two distinct 31-bit primes, keeping pq below 2^62 so
// it remains in the range accepted by MTProto clients.
func serverExchangePQ(reader io.Reader) (*big.Int, error) {
	p, err := rand.Prime(reader, 31)
	if err != nil {
		return nil, err
	}
	for {
		q, err := rand.Prime(reader, 31)
		if err != nil {
			return nil, err
		}
		if p.Cmp(q) != 0 {
			return new(big.Int).Mul(p, q), nil
		}
	}
}

// serverExchangeDHPrime returns Telegram's canonical safe prime. It is a
// protocol constant, not a random test parameter.
func serverExchangeDHPrime() (*big.Int, error) {
	prime, ok := new(big.Int).SetString(serverExchangeDHPrimeHex, 16)
	if !ok {
		return nil, errors.New("invalid canonical DH prime")
	}
	return prime, nil
}

func (r *serverReqOrDH) Decode(b *bin.Buffer) error {
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	r.typeID = id
	if id == r.dh.TypeID() {
		return r.dh.Decode(b)
	}
	return r.req.Decode(b)
}

// exchangeWithRSADecrypt owns the server flow so it can return metadata from
// the same decrypted inner data used to derive the auth key.
func (s *Server) exchangeWithRSADecrypt(
	ctx context.Context,
	conn transport.Conn,
	decryptRSA func([]byte, *rsa.PrivateKey) ([]byte, error),
) (authKeyExchangeResult, error) {
	logger := s.log.With("subsystem", "exchange")
	b := new(bin.Buffer)
	read := func(data bin.Decoder) error {
		return readServerExchangeMessage(ctx, conn, b, data)
	}
	write := func(data bin.Encoder) error {
		return writeServerExchangeMessage(ctx, conn, b, s.clock.Now(), data)
	}
	keyNotFound := func(err error) error {
		return &exchange.ServerExchangeError{Code: codec.CodeAuthKeyNotFound, Err: err}
	}

	var req serverReqPQ
	if err := read(&req); err != nil {
		return authKeyExchangeResult{}, err
	}
	logger.DebugContext(ctx, "Received client ReqPqMultiRequest")

	serverNonce, err := crypto.RandInt128(s.cipher.Rand())
	if err != nil {
		return authKeyExchangeResult{}, fmt.Errorf("generate server nonce: %w", err)
	}

	var pq *big.Int
	if source := s.exchangePQ; source != nil {
		pq, err = source()
	} else {
		pq, err = serverExchangePQ(s.cipher.Rand())
	}
	if err != nil {
		return authKeyExchangeResult{}, fmt.Errorf("generate pq: %w", err)
	}

	var lastResPQ mt.ResPQ
sendResPQ:
	logger.DebugContext(ctx, "Sending ResPQ", "pq", pq.String())
	lastResPQ = mt.ResPQ{
		Pq:                          pq.Bytes(),
		Nonce:                       req.nonce,
		ServerNonce:                 serverNonce,
		ServerPublicKeyFingerprints: []int64{s.key.Fingerprint()},
	}
	if err := write(&lastResPQ); err != nil {
		return authKeyExchangeResult{}, err
	}

	var dhParams serverReqOrDH
	if err := read(&dhParams); err != nil {
		return authKeyExchangeResult{}, err
	}
	switch dhParams.typeID {
	case mt.ReqPqRequestTypeID, mt.ReqPqMultiRequestTypeID:
		logger.DebugContext(ctx, "Received ReqPQ again")
		req = dhParams.req
		goto sendResPQ
	default:
		logger.DebugContext(ctx, "Received client ReqDHParamsRequest")
	}

	factors, err := validateServerExchangeReqDHParams(dhParams.dh, lastResPQ)
	if err != nil {
		return authKeyExchangeResult{}, keyNotFound(&serverExchangeParameterError{err: err})
	}

	decryptedInner, err := decryptRSA(dhParams.dh.EncryptedData, s.key.RSA)
	if err != nil {
		return authKeyExchangeResult{}, keyNotFound(err)
	}
	b.ResetTo(decryptedInner)
	d, err := mt.DecodePQInnerData(b)
	if err != nil {
		return authKeyExchangeResult{}, err
	}
	if err := validateServerExchangePQInnerData(d, dhParams.dh, lastResPQ, factors); err != nil {
		return authKeyExchangeResult{}, keyNotFound(&serverExchangeParameterError{err: err})
	}

	temporary := false
	var expiresIn int32
	switch inner := d.(type) {
	case *mt.PQInnerDataDC:
		if inner.DC != s.dcID {
			return authKeyExchangeResult{}, &exchange.ServerExchangeError{
				Code: codec.CodeWrongDC,
				Err:  fmt.Errorf("wrong DC ID, want %d, got %d", s.dcID, inner.DC),
			}
		}
	case *mt.PQInnerDataTempDC:
		if inner.DC != s.dcID {
			return authKeyExchangeResult{}, &exchange.ServerExchangeError{
				Code: codec.CodeWrongDC,
				Err:  fmt.Errorf("wrong DC ID, want %d, got %d", s.dcID, inner.DC),
			}
		}
		if inner.ExpiresIn < -1<<31 || inner.ExpiresIn > 1<<31-1 {
			return authKeyExchangeResult{}, fmt.Errorf("p_q_inner_data_temp_dc expires_in is outside int32 range: %d", inner.ExpiresIn)
		}
		if inner.ExpiresIn <= 0 {
			return authKeyExchangeResult{}, &exchange.ServerExchangeError{
				Code: codec.CodeAuthKeyNotFound,
				Err:  fmt.Errorf("p_q_inner_data_temp_dc expires_in must be positive, got %d", inner.ExpiresIn),
			}
		}
		temporary = true
		expiresIn = int32(inner.ExpiresIn)
	}

	innerData := mt.PQInnerData{
		Pq:          d.GetPq(),
		P:           d.GetP(),
		Q:           d.GetQ(),
		Nonce:       d.GetNonce(),
		ServerNonce: d.GetServerNonce(),
		NewNonce:    d.GetNewNonce(),
	}

	dhPrime, err := serverExchangeDHPrime()
	if err != nil {
		return authKeyExchangeResult{}, fmt.Errorf("generate dh_prime: %w", err)
	}
	g := 3
	a, ga, err := serverExchangeGA(s.cipher.Rand(), g, dhPrime)
	if err != nil {
		return authKeyExchangeResult{}, fmt.Errorf("generate g_a: %w", err)
	}

	data := mt.ServerDHInnerData{
		Nonce:       req.nonce,
		ServerNonce: serverNonce,
		G:           g,
		GA:          ga.Bytes(),
		DhPrime:     dhPrime.Bytes(),
		ServerTime:  int(s.clock.Now().Unix()),
	}
	b.Reset()
	if err := data.Encode(b); err != nil {
		return authKeyExchangeResult{}, err
	}

	key, iv := crypto.TempAESKeys(innerData.NewNonce.BigInt(), serverNonce.BigInt())
	answer, err := crypto.EncryptExchangeAnswer(s.cipher.Rand(), b.Raw(), key, iv)
	if err != nil {
		return authKeyExchangeResult{}, err
	}

	logger.DebugContext(ctx, "Sending ServerDHParamsOk", "g", g)
	if err := write(&mt.ServerDHParamsOk{
		Nonce:           req.nonce,
		ServerNonce:     serverNonce,
		EncryptedAnswer: answer,
	}); err != nil {
		return authKeyExchangeResult{}, err
	}

	var clientDHParams mt.SetClientDHParamsRequest
	if err := read(&clientDHParams); err != nil {
		return authKeyExchangeResult{}, err
	}
	logger.DebugContext(ctx, "Received client SetClientDHParamsRequest")

	decrypted, err := crypto.DecryptExchangeAnswer(clientDHParams.EncryptedData, key, iv)
	if err != nil {
		return authKeyExchangeResult{}, keyNotFound(fmt.Errorf("decrypt exchange answer: %w", err))
	}
	b.ResetTo(decrypted)
	var clientInnerData mt.ClientDHInnerData
	if err := clientInnerData.Decode(b); err != nil {
		return authKeyExchangeResult{}, keyNotFound(err)
	}

	gB := new(big.Int).SetBytes(clientInnerData.GB)
	authKey, err := serverExchangeAuthKey(gB, a, dhPrime)
	if err != nil {
		return authKeyExchangeResult{}, err
	}

	logger.DebugContext(ctx, "Sending DhGenOk")
	if err := write(&mt.DhGenOk{
		Nonce:         req.nonce,
		ServerNonce:   serverNonce,
		NewNonceHash1: crypto.NonceHash1(innerData.NewNonce, authKey),
	}); err != nil {
		return authKeyExchangeResult{}, err
	}

	return authKeyExchangeResult{
		key:       authKey.WithID(),
		temporary: temporary,
		expiresIn: expiresIn,
	}, nil
}

type serverExchangePQFactors struct {
	p []byte
	q []byte
}

type serverExchangeParameterError struct {
	err error
}

func (e *serverExchangeParameterError) Error() string { return e.err.Error() }

func (e *serverExchangeParameterError) Unwrap() error { return e.err }

func validateServerExchangeReqDHParams(req mt.ReqDHParamsRequest, resPQ mt.ResPQ) (serverExchangePQFactors, error) {
	if req.Nonce != resPQ.Nonce {
		return serverExchangePQFactors{}, errors.New("req_DH_params nonce does not match resPQ")
	}
	if req.ServerNonce != resPQ.ServerNonce {
		return serverExchangePQFactors{}, errors.New("req_DH_params server_nonce does not match resPQ")
	}
	pBytes := serverExchangeSignificantIntegerBytes(req.P)
	qBytes := serverExchangeSignificantIntegerBytes(req.Q)
	pqBytes := serverExchangeSignificantIntegerBytes(resPQ.Pq)
	if len(pBytes) > len(pqBytes) {
		return serverExchangePQFactors{}, errors.New("req_DH_params p has more significant bytes than resPQ pq")
	}
	if len(qBytes) > len(pqBytes) {
		return serverExchangePQFactors{}, errors.New("req_DH_params q has more significant bytes than resPQ pq")
	}
	p := new(big.Int).SetBytes(pBytes)
	q := new(big.Int).SetBytes(qBytes)
	if p.Cmp(big.NewInt(1)) <= 0 {
		return serverExchangePQFactors{}, errors.New("req_DH_params p must be greater than one")
	}
	if p.Cmp(q) >= 0 {
		return serverExchangePQFactors{}, errors.New("req_DH_params p must be less than q")
	}
	if new(big.Int).Mul(p, q).Cmp(new(big.Int).SetBytes(pqBytes)) != 0 {
		return serverExchangePQFactors{}, errors.New("req_DH_params p and q product does not match resPQ pq")
	}
	return serverExchangePQFactors{p: pBytes, q: qBytes}, nil
}

func serverExchangeSignificantIntegerBytes(value []byte) []byte {
	for len(value) > 0 && value[0] == 0 {
		value = value[1:]
	}
	return value
}

func validateServerExchangePQInnerData(
	inner mt.PQInnerDataClass,
	req mt.ReqDHParamsRequest,
	resPQ mt.ResPQ,
	factors serverExchangePQFactors,
) error {
	if !bytes.Equal(
		serverExchangeSignificantIntegerBytes(inner.GetPq()),
		serverExchangeSignificantIntegerBytes(resPQ.Pq),
	) {
		return errors.New("inner pq does not match resPQ pq")
	}
	if !bytes.Equal(serverExchangeSignificantIntegerBytes(inner.GetP()), factors.p) {
		return errors.New("inner p does not match req_DH_params p")
	}
	if !bytes.Equal(serverExchangeSignificantIntegerBytes(inner.GetQ()), factors.q) {
		return errors.New("inner q does not match req_DH_params q")
	}
	if inner.GetNonce() != req.Nonce {
		return errors.New("inner nonce does not match req_DH_params nonce")
	}
	if inner.GetServerNonce() != req.ServerNonce {
		return errors.New("inner server_nonce does not match req_DH_params server_nonce")
	}
	return nil
}

func serverExchangeAuthKey(gB, a, dhPrime *big.Int) (crypto.Key, error) {
	var authKey crypto.Key
	if !crypto.FillBytes(new(big.Int).Exp(gB, a, dhPrime), authKey[:]) {
		return crypto.Key{}, &exchange.ServerExchangeError{
			Code: codec.CodeAuthKeyNotFound,
			Err:  errors.New("auth_key is too big"),
		}
	}
	return authKey, nil
}

func readServerExchangeMessage(ctx context.Context, conn transport.Conn, b *bin.Buffer, data bin.Decoder) error {
	b.Reset()
	readCtx, cancel := context.WithTimeout(ctx, exchange.DefaultTimeout)
	defer cancel()
	if err := conn.Recv(readCtx, b); err != nil {
		return err
	}

	var keyID [8]byte
	if err := b.PeekN(keyID[:], len(keyID)); err == nil && keyID != [8]byte{} {
		return &exchange.UnexpectedEncryptedError{AuthKeyID: keyID, Frame: b.Copy()}
	}

	var message proto.UnencryptedMessage
	if err := message.Decode(b); err != nil {
		return err
	}
	if proto.MessageID(message.MessageID).Type() != proto.MessageFromClient {
		return errors.New("bad msg type")
	}
	b.ResetTo(message.MessageData)
	return data.Decode(b)
}

func writeServerExchangeMessage(ctx context.Context, conn transport.Conn, b *bin.Buffer, now time.Time, data bin.Encoder) error {
	b.Reset()
	if err := data.Encode(b); err != nil {
		return err
	}
	message := proto.UnencryptedMessage{
		MessageID:   int64(proto.NewMessageID(now, proto.MessageServerResponse)),
		MessageData: b.Copy(),
	}
	b.Reset()
	if err := message.Encode(b); err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, exchange.DefaultTimeout)
	defer cancel()
	return conn.Send(writeCtx, b)
}

func serverExchangeGA(reader io.Reader, g int, dhPrime *big.Int) (a, ga *big.Int, err error) {
	if err := crypto.CheckGP(g, dhPrime); err != nil {
		return nil, nil, err
	}

	gBig := big.NewInt(int64(g))
	one := big.NewInt(1)
	dhPrimeMinusOne := new(big.Int).Sub(dhPrime, one)
	safetyRangeMin := new(big.Int).Exp(big.NewInt(2), big.NewInt(crypto.RSAKeyBits-64), nil)
	safetyRangeMax := new(big.Int).Sub(dhPrime, safetyRangeMin)
	randMax := new(big.Int).SetBit(big.NewInt(0), crypto.RSAKeyBits, 1)
	for {
		a, err = rand.Int(reader, randMax)
		if err != nil {
			return nil, nil, err
		}
		ga = new(big.Int).Exp(gBig, a, dhPrime)
		if crypto.InRange(ga, one, dhPrimeMinusOne) && crypto.InRange(ga, safetyRangeMin, safetyRangeMax) {
			return a, ga, nil
		}
	}
}
