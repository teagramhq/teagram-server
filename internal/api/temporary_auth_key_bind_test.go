package api_test

import (
	"context"
	"crypto/aes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/gotd/ige"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

const bindTestSessionID int64 = 42

// bindFixture is a permanent key bound to a user, and two temporary keys that
// are not bound yet, in a Postgres store.
type bindFixture struct {
	store   *store.Store
	dsn     string
	userID  int64
	perm    crypto.AuthKey
	temp    crypto.AuthKey
	tempTwo crypto.AuthKey
}

func newBindFixture(t *testing.T) bindFixture {
	t.Helper()
	return newBindFixtureWithOptions(t)
}

func newBindFixtureWithOptions(t *testing.T, options ...store.Option) bindFixture {
	t.Helper()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	options = append([]store.Option{store.WithoutBlobStore()}, options...)
	st, err := store.Open(ctx, dsn, pgtest.EncKey(), options...)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	user, err := st.CreateUser(ctx, "+15557654321")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	f := bindFixture{
		store: st, dsn: dsn, userID: user.ID,
		perm: randomBindKey(t), temp: randomBindKey(t), tempTwo: randomBindKey(t),
	}
	if err := st.SaveAuthKey(ctx, f.perm.IntID(), f.perm.Value[:]); err != nil {
		t.Fatalf("save permanent key: %v", err)
	}
	if err := st.BindAuthKeyUser(ctx, f.perm.IntID(), user.ID); err != nil {
		t.Fatalf("bind permanent key: %v", err)
	}
	for _, key := range []crypto.AuthKey{f.temp, f.tempTwo} {
		if err := st.SaveTemporaryAuthKey(ctx, key.IntID(), key.Value[:], 3600); err != nil {
			t.Fatalf("save temporary key: %v", err)
		}
	}
	return f
}

func randomBindKey(t *testing.T) crypto.AuthKey {
	t.Helper()
	var value crypto.Key
	if _, err := rand.Read(value[:]); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return value.WithID()
}

func bindTestServer(t *testing.T, st *store.Store) *mtproto.Server {
	t.Helper()
	return bindTestServerWithRateLimits(t, st, config.RateLimitsConfig{})
}

func bindTestServerWithRateLimits(t *testing.T, st *store.Store, limits config.RateLimitsConfig) *mtproto.Server {
	t.Helper()
	return bindTestServerWithLogger(t, st, limits, slog.New(slog.DiscardHandler))
}

func bindTestServerWithLogger(t *testing.T, st *store.Store, limits config.RateLimitsConfig, logger *slog.Logger) *mtproto.Server {
	t.Helper()
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	handler := api.New(st, 2, api.DefaultConfig(2, "127.0.0.1", 0), logger, false, 100<<20, blobs, 2<<30, pgtest.PeerDeriver(), pgtest.PhotoDeriver(), limits, config.RegistrationClosed)
	return mtproto.New(exchange.PrivateKey{}, 2, mtproto.NewPgAuthKeyStore(st), handler, nil)
}

// bindParts is every value an auth.bindTempAuthKey request carries. The
// encrypted message is built from the inner fields and encryptMsgID, and the
// request repeats nonce and expiry in the clear.
type bindParts struct {
	encryptMsgID   int64
	inner          crypto.BindAuthKeyInner
	requestNonce   int64
	requestExpires int
}

func (p bindParts) request(t *testing.T, perm crypto.AuthKey) *tg.AuthBindTempAuthKeyRequest {
	t.Helper()
	encrypted, err := crypto.EncryptBindMessage(rand.Reader, perm, p.encryptMsgID, &p.inner)
	if err != nil {
		t.Fatalf("encrypt bind: %v", err)
	}
	return &tg.AuthBindTempAuthKeyRequest{
		PermAuthKeyID:    perm.IntID(),
		Nonce:            p.requestNonce,
		ExpiresAt:        p.requestExpires,
		EncryptedMessage: encrypted,
	}
}

func (f bindFixture) validParts(msgID int64) bindParts {
	expires := int(time.Now().Add(time.Hour).Unix())
	return bindParts{
		encryptMsgID: msgID,
		inner: crypto.BindAuthKeyInner{
			Nonce:         0x5a5a5a5a,
			TempAuthKeyID: f.temp.IntID(),
			PermAuthKeyID: f.perm.IntID(),
			TempSessionID: bindTestSessionID,
			ExpiresAt:     expires,
		},
		requestNonce:   0x5a5a5a5a,
		requestExpires: expires,
	}
}

func newMsgID() int64 {
	return int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)) &^ 3
}

// serveBindFrames runs frames over one connection and returns the decrypted
// replies, which are encrypted with key.
func serveBindFrames(t *testing.T, server *mtproto.Server, frames [][]byte, key crypto.AuthKey) [][]byte {
	t.Helper()
	conn := &unhandledGatedServeFrameConn{frames: frames}
	if err := server.ServeConn(context.Background(), conn); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serve bind frames: %v", err)
	}
	return unhandledGatedServeReplies(t, conn.sent, key)
}

func rpcErrorOf(t *testing.T, replies [][]byte, requestID int64) (code int, message string, ok bool) {
	t.Helper()
	result := unhandledGatedServeResult(replies, requestID)
	if result == nil {
		return 0, "", false
	}
	var rpcError mt.RPCError
	if err := rpcError.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
		t.Fatalf("decode rpc error: %v", err)
	}
	return rpcError.ErrorCode, rpcError.ErrorMessage, true
}

func requireBindAccepted(t *testing.T, replies [][]byte, requestID int64) {
	t.Helper()
	result := unhandledGatedServeResult(replies, requestID)
	if result == nil {
		t.Fatalf("auth.bindTempAuthKey %d did not receive an RPC result", requestID)
	}
	var box tg.BoolBox
	if err := box.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
		t.Fatalf("decode bind result: %v", err)
	}
	if _, ok := box.Bool.(*tg.BoolTrue); !ok {
		t.Fatalf("bind result = %T, want boolTrue", box.Bool)
	}
}

func requireBindRejected(t *testing.T, f bindFixture, key crypto.AuthKey, bind *tg.AuthBindTempAuthKeyRequest, msgID int64, want string) {
	t.Helper()
	replies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{
		unhandledGatedServeClientFrame(t, key, msgID, bind),
	}, key)
	code, message, ok := rpcErrorOf(t, replies, msgID)
	if !ok || code != 400 || message != want {
		t.Fatalf("bind = %d %q (received=%v), want 400 %s", code, message, ok, want)
	}
	if _, bound, err := f.store.TemporaryAuthKeyBound(context.Background(), key.IntID()); err != nil || bound {
		t.Fatalf("rejected bind left the key it arrived on bound=%v err=%v", bound, err)
	}
}

// bindRequestIDOnly encodes the auth.bindTempAuthKey constructor ID with no
// fields, so the handler cannot decode it.
type bindRequestIDOnly struct{}

func (bindRequestIDOnly) Encode(b *bin.Buffer) error {
	b.PutID(tg.AuthBindTempAuthKeyRequestTypeID)
	return nil
}

// TestBindTempAuthKeyLogsEveryRefusalWithoutKeyMaterial refuses a bind for each
// reason that binds nothing, and checks that each refusal logs its reason at
// Info without writing the permanent key's bytes to the log.
func TestBindTempAuthKeyLogsEveryRefusalWithoutKeyMaterial(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		frame  func(t *testing.T, f bindFixture, msgID int64) []byte
	}{
		{"malformed request", "malformed request", func(t *testing.T, f bindFixture, msgID int64) []byte {
			t.Helper()
			return unhandledGatedServeClientFrame(t, f.temp, msgID, bindRequestIDOnly{})
		}},
		{"permanent key missing", "permanent key missing", func(t *testing.T, f bindFixture, msgID int64) []byte {
			t.Helper()
			unknown := randomBindKey(t)
			return unhandledGatedServeClientFrame(t, f.temp, msgID, f.validParts(msgID).request(t, unknown))
		}},
		{"failed verification", "encrypted bind failed verification", func(t *testing.T, f bindFixture, msgID int64) []byte {
			t.Helper()
			bind := f.validParts(msgID).request(t, f.perm)
			bind.EncryptedMessage[8] ^= 0x01
			return unhandledGatedServeClientFrame(t, f.temp, msgID, bind)
		}},
		{"expires_at not in the future", "temporary key expired or expires_at not in the future", func(t *testing.T, f bindFixture, msgID int64) []byte {
			t.Helper()
			parts := f.validParts(msgID)
			past := int(time.Now().Add(-time.Minute).Unix())
			parts.inner.ExpiresAt, parts.requestExpires = past, past
			return unhandledGatedServeClientFrame(t, f.temp, msgID, parts.request(t, f.perm))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newBindFixture(t)
			msgID := newMsgID()
			var logs strings.Builder
			server := bindTestServerWithLogger(t, f.store, config.RateLimitsConfig{}, slog.New(slog.NewTextHandler(&logs, nil)))
			replies := serveBindFrames(t, server, [][]byte{tc.frame(t, f, msgID)}, f.temp)

			code, message, ok := rpcErrorOf(t, replies, msgID)
			if !ok || code != 400 || message != "ENCRYPTED_MESSAGE_INVALID" {
				t.Fatalf("bind = %d %q (received=%v), want 400 ENCRYPTED_MESSAGE_INVALID", code, message, ok)
			}
			var refusal string
			for line := range strings.SplitSeq(logs.String(), "\n") {
				if strings.Contains(line, "bind temporary auth key: refused") {
					refusal = line
				}
			}
			if refusal == "" {
				t.Fatalf("refused bind logged no refusal line; log:\n%s", logs.String())
			}
			if !strings.Contains(refusal, "level=INFO") || !strings.Contains(refusal, `reason="`+tc.reason+`"`) {
				t.Fatalf("refusal line = %q, want Info with reason %q", refusal, tc.reason)
			}
			if strings.Contains(logs.String(), hex.EncodeToString(f.perm.Value[:])) {
				t.Fatalf("refused bind wrote the permanent key's bytes to the log:\n%s", logs.String())
			}
		})
	}
}

func TestBindTempAuthKeyRunsSignedInRequestsAsPermanentUser(t *testing.T) {
	f := newBindFixture(t)
	bindID := newMsgID()
	usersID := bindID + 4<<20

	frames := [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, usersID, &tg.UsersGetUsersRequest{
			ID: []tg.InputUserClass{&tg.InputUserSelf{}},
		}),
	}
	replies := serveBindFrames(t, bindTestServer(t, f.store), frames, f.temp)

	requireBindAccepted(t, replies, bindID)

	usersResult := unhandledGatedServeResult(replies, usersID)
	if usersResult == nil {
		t.Fatal("users.getUsers over the bound key did not receive an RPC result")
	}
	var users tg.UserClassVector
	if err := users.Decode(&bin.Buffer{Buf: usersResult.Result}); err != nil {
		t.Fatalf("decode users result: %v", err)
	}
	if len(users.Elems) != 1 {
		t.Fatalf("users result has %d entries, want the bound user", len(users.Elems))
	}
	self, ok := users.Elems[0].(*tg.User)
	if !ok || self.ID != f.userID {
		t.Fatalf("users result = %#v, want user %d", users.Elems[0], f.userID)
	}

	resolver, ok := mtproto.NewPgAuthKeyStore(f.store).(mtproto.AuthKeyResolver)
	if !ok {
		t.Fatal("pg auth-key store does not resolve temporary keys")
	}
	resolved, ok, err := resolver.Resolve(context.Background(), f.temp.ID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve bound temporary key: ok=%v err=%v", ok, err)
	}
	if !resolved.Temporary() || resolved.AuthorizationKeyID() != f.perm.ID || resolved.UserID() != f.userID {
		t.Fatalf("bound temporary identity = %+v, want permanent authorization %x for user %d", resolved, f.perm.ID, f.userID)
	}
}

func TestBindTempAuthKeyRejectsEveryUnverifiedField(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(f bindFixture, p *bindParts)
	}{
		{"msg_id", func(_ bindFixture, p *bindParts) { p.encryptMsgID++ }},
		{"nonce", func(_ bindFixture, p *bindParts) { p.inner.Nonce++ }},
		{"temp_auth_key_id", func(f bindFixture, p *bindParts) { p.inner.TempAuthKeyID = f.tempTwo.IntID() }},
		{"perm_auth_key_id", func(f bindFixture, p *bindParts) { p.inner.PermAuthKeyID = f.tempTwo.IntID() }},
		{"temp_session_id", func(_ bindFixture, p *bindParts) { p.inner.TempSessionID++ }},
		{"expires_at", func(_ bindFixture, p *bindParts) { p.inner.ExpiresAt++ }},
		{"request_nonce", func(_ bindFixture, p *bindParts) { p.requestNonce++ }},
		{"request_expires_at", func(_ bindFixture, p *bindParts) { p.requestExpires-- }},
		{"expires_at_in_past", func(_ bindFixture, p *bindParts) {
			past := int(time.Now().Add(-time.Minute).Unix())
			p.inner.ExpiresAt, p.requestExpires = past, past
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f := newBindFixture(t)
			msgID := newMsgID()
			parts := f.validParts(msgID)
			tt.mutate(f, &parts)
			requireBindRejected(t, f, f.temp, parts.request(t, f.perm), msgID, "ENCRYPTED_MESSAGE_INVALID")
		})
	}
}

// encryptBindWithSeqNo builds the bind envelope with an explicit seq_no. gotd's
// helper always writes 0, so the non-zero case is encrypted here.
func encryptBindWithSeqNo(t *testing.T, perm crypto.AuthKey, msgID int64, seqNo int32, inner crypto.BindAuthKeyInner) []byte {
	t.Helper()
	return encryptBindEnvelope(t, perm, msgID, seqNo, inner, nil)
}

// encryptBindEnvelope builds the bind envelope. A non-nil headerMsgKey is written
// as the envelope's msg_key and keys its encryption in place of the digest of
// the plaintext, so the envelope decrypts cleanly and only the digest disagrees.
func encryptBindEnvelope(t *testing.T, perm crypto.AuthKey, msgID int64, seqNo int32, inner crypto.BindAuthKeyInner, headerMsgKey *bin.Int128) []byte {
	t.Helper()
	payload := &bin.Buffer{}
	if err := payload.Encode(&inner); err != nil {
		t.Fatalf("encode inner: %v", err)
	}
	plaintext := &bin.Buffer{}
	plaintext.Put(make([]byte, 16))
	plaintext.PutLong(msgID)
	plaintext.PutInt32(seqNo)
	plaintext.PutInt(len(payload.Buf))
	plaintext.Put(payload.Buf)
	msgKey := crypto.MessageKeyV1(plaintext.Buf)
	if headerMsgKey != nil {
		msgKey = *headerMsgKey
	}
	if rem := len(plaintext.Buf) % aes.BlockSize; rem != 0 {
		plaintext.Buf = append(plaintext.Buf, make([]byte, aes.BlockSize-rem)...)
	}
	key, iv := crypto.KeysV1(perm.Value, msgKey)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatalf("aes cipher: %v", err)
	}
	data := make([]byte, len(plaintext.Buf))
	ige.EncryptBlocks(block, iv[:], data, plaintext.Buf)
	out := append([]byte{}, perm.ID[:]...)
	out = append(out, msgKey[:]...)
	return append(out, data...)
}

func TestBindTempAuthKeyRejectsNonZeroSeqNoWithoutBinding(t *testing.T) {
	f := newBindFixture(t)
	msgID := newMsgID()
	parts := f.validParts(msgID)
	bind := parts.request(t, f.perm)
	bind.EncryptedMessage = encryptBindWithSeqNo(t, f.perm, msgID, 3, parts.inner)
	requireBindRejected(t, f, f.temp, bind, msgID, "ENCRYPTED_MESSAGE_INVALID")
}

// A flipped msg_key byte breaks decryption before the digest is compared, so it
// cannot show the digest check works. This envelope decrypts cleanly under its
// header msg_key, and only the digest of the decrypted plaintext disagrees.
func TestBindTempAuthKeyRejectsBadMsgKey(t *testing.T) {
	f := newBindFixture(t)
	msgID := newMsgID()
	parts := f.validParts(msgID)
	bind := parts.request(t, f.perm)
	var header bin.Int128
	for i := range header {
		header[i] = 0xa5
	}
	bind.EncryptedMessage = encryptBindEnvelope(t, f.perm, msgID, 0, parts.inner, &header)
	requireBindRejected(t, f, f.temp, bind, msgID, "ENCRYPTED_MESSAGE_INVALID")
}

func TestBindTempAuthKeyRejectsBindSentOverPermanentKey(t *testing.T) {
	f := newBindFixture(t)
	msgID := newMsgID()
	bind := f.validParts(msgID).request(t, f.perm)
	requireBindRejected(t, f, f.perm, bind, msgID, "ENCRYPTED_MESSAGE_INVALID")
}

func TestBindTempAuthKeyRejectsTemporaryKeyNamedAsPermanent(t *testing.T) {
	f := newBindFixture(t)
	msgID := newMsgID()
	parts := f.validParts(msgID)
	parts.inner.PermAuthKeyID = f.tempTwo.IntID()
	parts.requestNonce = parts.inner.Nonce
	bind := parts.request(t, f.tempTwo)
	requireBindRejected(t, f, f.temp, bind, msgID, "ENCRYPTED_MESSAGE_INVALID")
}

func TestBindTempAuthKeyRejectsReplayOnSecondTemporaryKey(t *testing.T) {
	f := newBindFixture(t)
	bindID := newMsgID()
	bind := f.validParts(bindID).request(t, f.perm)
	replies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, bind),
	}, f.temp)
	requireBindAccepted(t, replies, bindID)
	requireBindRejected(t, f, f.tempTwo, bind, bindID, "ENCRYPTED_MESSAGE_INVALID")
}

func TestBindTempAuthKeyRejectsSecondBindWithAlreadyBound(t *testing.T) {
	f := newBindFixture(t)
	server := bindTestServer(t, f.store)
	firstID := newMsgID()
	secondID := firstID + 4<<20

	replies := serveBindFrames(t, server, [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, firstID, f.validParts(firstID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, secondID, f.validParts(secondID).request(t, f.perm)),
	}, f.temp)
	requireBindAccepted(t, replies, firstID)
	code, message, ok := rpcErrorOf(t, replies, secondID)
	if !ok || code != 400 || message != "TEMP_AUTH_KEY_ALREADY_BOUND" {
		t.Fatalf("second bind = %d %q (received=%v), want 400 TEMP_AUTH_KEY_ALREADY_BOUND", code, message, ok)
	}
}

func TestBindTempAuthKeyRejectsSecondBindOnProvisionalSessionWithAlreadyBound(t *testing.T) {
	f := newBindFixture(t)
	ctx := context.Background()
	provisional, err := f.store.CreateUsernameUser(ctx, "bindprovisional", "Pat", "Doe")
	if err != nil {
		t.Fatalf("create username-mode user: %v", err)
	}
	if err := f.store.BindAuthKeyUser(ctx, f.perm.IntID(), provisional.ID); err != nil {
		t.Fatalf("rebind permanent key to provisional user: %v", err)
	}
	server := bindTestServer(t, f.store)
	firstID := newMsgID()
	secondID := firstID + 4<<20

	replies := serveBindFrames(t, server, [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, firstID, f.validParts(firstID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, secondID, f.validParts(secondID).request(t, f.perm)),
	}, f.temp)
	requireBindAccepted(t, replies, firstID)
	code, message, ok := rpcErrorOf(t, replies, secondID)
	if !ok || code != 400 || message != "TEMP_AUTH_KEY_ALREADY_BOUND" {
		t.Fatalf("second bind on a provisional session = %d %q (received=%v), want 400 TEMP_AUTH_KEY_ALREADY_BOUND", code, message, ok)
	}
}

// containerEntry is one message carried inside a msg_container frame.
type containerEntry struct {
	msgID int64
	body  bin.Encoder
}

// containerFrame encrypts a msg_container holding entries under key.
func containerFrame(t *testing.T, key crypto.AuthKey, containerID int64, entries ...containerEntry) []byte {
	t.Helper()
	container := &proto.MessageContainer{Messages: make([]proto.Message, 0, len(entries))}
	for i, entry := range entries {
		var body bin.Buffer
		if err := entry.body.Encode(&body); err != nil {
			t.Fatalf("encode container message %d: %v", i, err)
		}
		container.Messages = append(container.Messages, proto.Message{
			ID:    entry.msgID,
			SeqNo: 2*i + 1,
			Bytes: body.Len(),
			Body:  body.Copy(),
		})
	}
	return unhandledGatedServeClientFrame(t, key, containerID, container)
}

func TestBindTempAuthKeyInsideContainerVerifies(t *testing.T) {
	f := newBindFixture(t)
	bindID := newMsgID()
	frame := containerFrame(t, f.temp, bindID+4<<20, containerEntry{
		msgID: bindID,
		body:  f.validParts(bindID).request(t, f.perm),
	})
	replies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{frame}, f.temp)
	requireBindAccepted(t, replies, bindID)
}

func TestTemporaryKeyContainerSignInRefusedWhenUnbound(t *testing.T) {
	f := newBindFixture(t)
	signID := newMsgID()
	frame := containerFrame(t, f.temp, signID+4<<20, containerEntry{
		msgID: signID,
		body:  &tg.AuthSignInRequest{},
	})
	replies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{frame}, f.temp)
	code, message, ok := rpcErrorOf(t, replies, signID)
	if !ok || code != 401 || message != "AUTH_KEY_PERM_EMPTY" {
		t.Fatalf("sign-in inside a container on an unbound temporary key = %d %q (received=%v), want 401 AUTH_KEY_PERM_EMPTY", code, message, ok)
	}
	if _, bound, err := f.store.TemporaryAuthKeyBound(context.Background(), f.temp.IntID()); err != nil || bound {
		t.Fatalf("refused container left the temporary key bound=%v err=%v", bound, err)
	}
}

// requireSelfUserResult decodes the users.getUsers(self) result for msgID and
// asserts it names userID, the user the permanent key signs in.
func requireSelfUserResult(t *testing.T, replies [][]byte, msgID, userID int64) {
	t.Helper()
	result := unhandledGatedServeResult(replies, msgID)
	if result == nil {
		t.Fatal("users.getUsers over the bound key did not receive an RPC result")
	}
	var users tg.UserClassVector
	if err := users.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
		code, message, _ := rpcErrorOf(t, replies, msgID)
		t.Fatalf("users.getUsers over the bound key = %d %q, want the bound user", code, message)
	}
	if len(users.Elems) != 1 {
		t.Fatalf("users result has %d entries, want the bound user", len(users.Elems))
	}
	self, ok := users.Elems[0].(*tg.User)
	if !ok || self.ID != userID {
		t.Fatalf("users result = %#v, want user %d", users.Elems[0], userID)
	}
}

// A bind and an invokeAfterMsg child that depends on it, in one container: the
// dependent child must run as the permanent key's user, not as the unbound key
// the container arrived on.
func TestBindTempAuthKeyInContainerDependentChildRunsAsUser(t *testing.T) {
	f := newBindFixture(t)
	bindID := newMsgID()
	usersID := bindID + 4
	frame := containerFrame(t, f.temp, bindID+4<<20,
		containerEntry{msgID: bindID, body: f.validParts(bindID).request(t, f.perm)},
		containerEntry{msgID: usersID, body: &tg.InvokeAfterMsgRequest{
			MsgID: bindID,
			Query: &tg.UsersGetUsersRequest{ID: []tg.InputUserClass{&tg.InputUserSelf{}}},
		}},
	)
	replies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{frame}, f.temp)
	requireBindAccepted(t, replies, bindID)
	requireSelfUserResult(t, replies, usersID, f.userID)
}

// A bind followed by a later frame whose invokeAfterMsg depends on it: the
// bind's committed outcome must still answer the dependency after the socket
// adopts the permanent key's identity.
func TestBindTempAuthKeyLaterFrameDependencyOnBindAnswers(t *testing.T) {
	f := newBindFixture(t)
	bindID := newMsgID()
	usersID := bindID + 4<<20
	frames := [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, usersID, &tg.InvokeAfterMsgRequest{
			MsgID: bindID,
			Query: &tg.UsersGetUsersRequest{ID: []tg.InputUserClass{&tg.InputUserSelf{}}},
		}),
	}
	replies := serveBindFrames(t, bindTestServer(t, f.store), frames, f.temp)
	requireBindAccepted(t, replies, bindID)
	requireSelfUserResult(t, replies, usersID, f.userID)
}
