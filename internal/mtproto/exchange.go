package mtproto

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gotd/log/logslog"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/transport"
)

type authKeyExchangeResult struct {
	key       crypto.AuthKey
	temporary bool
	expiresIn int32
}

func (r authKeyExchangeResult) IsTemporary() bool { return r.temporary }

func (r authKeyExchangeResult) ExpiresIn() int32 { return r.expiresIn }

// exchange runs the server side of the MTProto key exchange over conn and
// returns the negotiated auth key and the kind and lifetime from its decrypted
// inner data.
func (s *Server) exchange(ctx context.Context, conn transport.Conn) (authKeyExchangeResult, error) {
	metadata := &exchangeInnerDataMetadata{}
	r, err := exchange.NewExchanger(exchangeInnerDataConn{
		Conn:     conn,
		key:      s.key,
		metadata: metadata,
	}, s.dcID).
		WithClock(s.clock).
		WithLogger(logslog.New(s.log.With("subsystem", "exchange"))).
		WithRand(s.cipher.Rand()).
		Server(s.key).
		Run(ctx)
	if err != nil {
		return authKeyExchangeResult{}, err
	}
	if !metadata.captured {
		return authKeyExchangeResult{}, errors.New("key exchange succeeded without decrypted p_q_inner_data")
	}
	return authKeyExchangeResult{
		key:       r.Key,
		temporary: metadata.temporary,
		expiresIn: metadata.expiresIn,
	}, nil
}

type exchangeInnerDataMetadata struct {
	temporary bool
	expiresIn int32
	captured  bool
}

// exchangeInnerDataConn observes req_DH_params and records metadata from the
// same RSA-encrypted inner data the exchange server accepts.
type exchangeInnerDataConn struct {
	transport.Conn

	key      exchange.PrivateKey
	metadata *exchangeInnerDataMetadata
}

func (c exchangeInnerDataConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if err := c.Conn.Recv(ctx, b); err != nil {
		return err
	}
	if c.metadata.captured {
		return nil
	}
	c.captureInnerData(b)
	return nil
}

// captureInnerData is an observer. The exchange flow owns malformed-frame
// errors; a successful flow without captured metadata is rejected by exchange.
func (c exchangeInnerDataConn) captureInnerData(b *bin.Buffer) {
	var frame bin.Buffer
	frame.ResetTo(b.Copy())
	var message proto.UnencryptedMessage
	if err := message.Decode(&frame); err != nil {
		return
	}
	frame.ResetTo(message.MessageData)
	var req mt.ReqDHParamsRequest
	id, err := frame.PeekID()
	if err != nil || id != req.TypeID() {
		return
	}
	if err := req.Decode(&frame); err != nil {
		return
	}

	decrypted, err := crypto.DecodeRSAPad(req.EncryptedData, c.key.RSA)
	if err != nil {
		return
	}
	frame.ResetTo(decrypted)
	innerData, err := mt.DecodePQInnerData(&frame)
	if err != nil {
		return
	}
	if temp, ok := innerData.(*mt.PQInnerDataTempDC); ok {
		if temp.ExpiresIn < -1<<31 || temp.ExpiresIn > 1<<31-1 {
			return
		}
		c.metadata.temporary = true
		c.metadata.expiresIn = int32(temp.ExpiresIn)
	}
	c.metadata.captured = true
}

// exchangeConn wraps a transport.Conn for the key-exchange flow, returning a
// known encrypted frame to serveConn and rejecting lookup misses with -404.
type exchangeConn struct {
	transport.Conn

	keys            AuthKeyStore
	pendingLifetime time.Duration
	onLookupMiss    func([8]byte)
}

// Recv reads the next handshake frame, replying with an AuthKeyNotFound proto
// error and retrying if the frame presents an unknown non-zero auth key ID. A
// known key ID returns the frame to serveConn so it can use the normal decrypt
// and dispatch path.
func (e exchangeConn) Recv(ctx context.Context, b *bin.Buffer) error {
	for {
		if err := e.Conn.Recv(ctx, b); err != nil {
			return err
		}

		var authKeyID [8]byte
		if err := b.PeekN(authKeyID[:], len(authKeyID)); err != nil {
			return fmt.Errorf("peek id: %w", err)
		}
		if authKeyID != [8]byte{} {
			_, _, _, _, ok, err := e.keys.Get(ctx, authKeyID, e.pendingLifetime)
			if err != nil {
				return errors.Join(errAuthKeyLookupFailure, fmt.Errorf("get exchange auth key: %w", err))
			}
			if ok {
				return &exchange.UnexpectedEncryptedError{
					AuthKeyID: authKeyID,
					Frame:     b.Copy(),
				}
			}

			var buf bin.Buffer
			buf.PutInt32(-codec.CodeAuthKeyNotFound)
			if err := e.Send(ctx, &buf); err != nil {
				return fmt.Errorf("send: %w", err)
			}
			if e.onLookupMiss != nil {
				e.onLookupMiss(authKeyID)
			}
			continue
		}
		return nil
	}
}

// bufferedConn wraps a transport.Conn so already-read frames can be replayed to
// the exchanger, which needs to re-read the first frame of the connection.
// Mirrors gotd tgtest/buffered.go.
type bufferedConn struct {
	conn transport.Conn

	mu   sync.Mutex
	recv []bin.Buffer
}

func newBufferedConn(conn transport.Conn) *bufferedConn {
	return &bufferedConn{conn: conn}
}

// Push queues a frame to be replayed on the next Recv.
func (c *bufferedConn) Push(b *bin.Buffer) {
	c.mu.Lock()
	c.recv = append(c.recv, bin.Buffer{Buf: b.Copy()})
	c.mu.Unlock()
}

func (c *bufferedConn) pop() (bin.Buffer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.recv) < 1 {
		return bin.Buffer{}, false
	}
	var r bin.Buffer
	r, c.recv = c.recv[len(c.recv)-1], c.recv[:len(c.recv)-1]
	return r, true
}

// Send writes to the underlying transport.
func (c *bufferedConn) Send(ctx context.Context, b *bin.Buffer) error {
	return c.conn.Send(ctx, b)
}

// Recv replays a queued frame if present, else reads from the transport.
func (c *bufferedConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if e, ok := c.pop(); ok {
		b.ResetTo(e.Copy())
		return nil
	}
	return c.conn.Recv(ctx, b)
}

// Close closes the underlying transport.
func (c *bufferedConn) Close() error {
	return c.conn.Close()
}
