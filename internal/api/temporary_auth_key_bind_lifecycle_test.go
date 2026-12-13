package api_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/srp"
	"github.com/teagramhq/teagram-server/internal/store"
)

// bindHeldConn replays frames on one live connection. Before it reads frame 1
// it reports on registered and parks until release, so a test can act on the
// permanent key while the bound temporary socket is still connected.
type bindHeldConn struct {
	frames     [][]byte
	next       int
	sent       [][]byte
	registered chan struct{}
	release    chan struct{}
	closed     chan struct{}
	closeOnce  sync.Once
}

func (c *bindHeldConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if c.next == len(c.frames) {
		return io.EOF
	}
	if c.next == 1 {
		c.registered <- struct{}{}
		select {
		case <-c.release:
		case <-c.closed:
			return io.EOF
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b.ResetTo(slices.Clone(c.frames[c.next]))
	c.next++
	return nil
}

func (c *bindHeldConn) Send(_ context.Context, b *bin.Buffer) error {
	c.sent = append(c.sent, slices.Clone(b.Buf))
	return nil
}

// Close unblocks a pending Recv, as the real transport does, so a revocation
// that closes the socket while it is parked ends the connection there.
func (c *bindHeldConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

// heldBind is a connection served in the background by startHeldBind.
type heldBind struct {
	conn *bindHeldConn
	done chan error
}

func startHeldBind(server *mtproto.Server, frames [][]byte) heldBind {
	conn := &bindHeldConn{
		frames:     frames,
		registered: make(chan struct{}, 1),
		release:    make(chan struct{}),
		closed:     make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() { done <- server.ServeConn(context.Background(), conn) }()
	return heldBind{conn: conn, done: done}
}

// awaitNextFrame returns once the held connection has served its first frame
// and is waiting to read the second.
func (h heldBind) awaitNextFrame(t *testing.T) {
	t.Helper()
	select {
	case <-h.conn.registered:
	case err := <-h.done:
		t.Fatalf("connection ended before its next frame: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the held connection's next frame")
	}
}

// finish lets the held connection read its remaining frames, waits for it to
// end, and returns every frame the server sent on it.
func (h heldBind) finish(t *testing.T) [][]byte {
	t.Helper()
	close(h.conn.release)
	h.awaitDone(t)
	return h.conn.sent
}

func (h heldBind) awaitDone(t *testing.T) {
	t.Helper()
	select {
	case err := <-h.done:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("serve held connection: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out ending the held connection")
	}
}

// decryptedReplies decrypts every encrypted reply on sent. Transport-level
// errors are 4-byte frames and are not encrypted, so they are left out here.
func decryptedReplies(t *testing.T, sent [][]byte, key crypto.AuthKey) [][]byte {
	t.Helper()
	var encrypted [][]byte
	for _, frame := range sent {
		if len(frame) != 4 {
			encrypted = append(encrypted, frame)
		}
	}
	return unhandledGatedServeReplies(t, encrypted, key)
}

// protoErrorCodes returns the transport-level error codes the server sent.
func protoErrorCodes(t *testing.T, sent [][]byte) []int32 {
	t.Helper()
	var codes []int32
	for _, frame := range sent {
		if len(frame) == 4 {
			code, err := (&bin.Buffer{Buf: frame}).Int32()
			if err != nil {
				t.Fatalf("read transport error code: %v", err)
			}
			codes = append(codes, code)
		}
	}
	return codes
}

// requireFrameNotServed fails when the server sent any RPC reply to the frame
// answered by requestID. An expired bound key must drop that frame without
// answering it.
func requireFrameNotServed(t *testing.T, replies [][]byte, requestID int64) {
	t.Helper()
	if result := unhandledGatedServeResult(replies, requestID); result != nil {
		t.Fatalf("frame %d on the bound temporary key got an RPC reply, want it not served", requestID)
	}
}

// requireUnregisteredRefusal requires the frame answered by requestID to get
// exactly the 401 AUTH_KEY_UNREGISTERED that an unregistered key gets. Decoding
// it as an RPC error rules out a user vector, so the revoked bound key ran
// nothing as its user.
func requireUnregisteredRefusal(t *testing.T, replies [][]byte, requestID int64) {
	t.Helper()
	code, message, ok := rpcErrorOf(t, replies, requestID)
	if !ok {
		t.Fatalf("frame %d on the revoked bound temporary key got no reply, want 401 AUTH_KEY_UNREGISTERED", requestID)
	}
	if code != 401 || message != "AUTH_KEY_UNREGISTERED" {
		t.Fatalf("frame %d on the revoked bound temporary key got RPC error %d %q, want 401 AUTH_KEY_UNREGISTERED", requestID, code, message)
	}
}

// requireUnboundPermanentKey checks that the logout or reset ran: the permanent
// key that owned the bound temporary key no longer has a user.
func requireUnboundPermanentKey(t *testing.T, f bindFixture) {
	t.Helper()
	key, ok, err := f.store.AuthKeyByID(context.Background(), f.perm.IntID())
	if err != nil {
		t.Fatalf("read permanent key: %v", err)
	}
	if ok && key.UserID != 0 {
		t.Fatalf("permanent key still bound to user %d after the logout or reset", key.UserID)
	}
}

func usersSelfRequest() *tg.UsersGetUsersRequest {
	return &tg.UsersGetUsersRequest{ID: []tg.InputUserClass{&tg.InputUserSelf{}}}
}

// validPartsFor is validParts for an arbitrary temporary key.
func (f bindFixture) validPartsFor(temp crypto.AuthKey, msgID int64) bindParts {
	expires := int(time.Now().Add(time.Hour).Unix())
	return bindParts{
		encryptMsgID: msgID,
		inner: crypto.BindAuthKeyInner{
			Nonce:         0x5a5a5a5a,
			TempAuthKeyID: temp.IntID(),
			PermAuthKeyID: f.perm.IntID(),
			TempSessionID: bindTestSessionID,
			ExpiresAt:     expires,
		},
		requestNonce:   0x5a5a5a5a,
		requestExpires: expires,
	}
}

// TestBoundTempKeyRefusesNextFrameAfterPermanentLogOut binds a live temporary
// socket, logs its permanent key out on another connection, and expects the
// socket's next frame to be refused.
func TestBoundTempKeyRefusesNextFrameAfterPermanentLogOut(t *testing.T) {
	f := newBindFixture(t)
	server := bindTestServer(t, f.store)
	bindID := newMsgID()
	usersID := bindID + 4<<20

	held := startHeldBind(server, [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, usersID, usersSelfRequest()),
	})
	held.awaitNextFrame(t)

	logOutID := newMsgID()
	logOut := serveBindFrames(t, server, [][]byte{
		unhandledGatedServeClientFrame(t, f.perm, logOutID, &tg.AuthLogOutRequest{}),
	}, f.perm)
	if result := unhandledGatedServeResult(logOut, logOutID); result == nil {
		t.Fatal("auth.logOut on the permanent key did not receive an RPC result")
	}

	requireUnboundPermanentKey(t, f)
	replies := decryptedReplies(t, held.finish(t), f.temp)
	requireBindAccepted(t, replies, bindID)
	requireUnregisteredRefusal(t, replies, usersID)
}

// TestBoundTempKeyRefusesNextFrameAfterResetAuthorizations binds a live
// temporary socket, resets the authorizations of its user from a second
// permanent key, and expects the socket's next frame to be refused.
func TestBoundTempKeyRefusesNextFrameAfterResetAuthorizations(t *testing.T) {
	f := newBindFixture(t)
	server := bindTestServer(t, f.store)
	ctx := context.Background()
	other := randomBindKey(t)
	if err := f.store.SaveAuthKey(ctx, other.IntID(), other.Value[:]); err != nil {
		t.Fatalf("save second permanent key: %v", err)
	}
	if err := f.store.BindAuthKeyUser(ctx, other.IntID(), f.userID); err != nil {
		t.Fatalf("bind second permanent key: %v", err)
	}
	bindID := newMsgID()
	usersID := bindID + 4<<20

	held := startHeldBind(server, [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, usersID, usersSelfRequest()),
	})
	held.awaitNextFrame(t)

	resetID := newMsgID()
	reset := serveBindFrames(t, server, [][]byte{
		unhandledGatedServeClientFrame(t, other, resetID, &tg.AuthResetAuthorizationsRequest{}),
	}, other)
	result := unhandledGatedServeResult(reset, resetID)
	if result == nil {
		t.Fatal("auth.resetAuthorizations did not receive an RPC result")
	}
	var box tg.BoolBox
	if err := box.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
		t.Fatalf("decode reset result: %v", err)
	}
	if _, ok := box.Bool.(*tg.BoolTrue); !ok {
		t.Fatalf("reset result = %T, want boolTrue", box.Bool)
	}

	requireUnboundPermanentKey(t, f)
	replies := decryptedReplies(t, held.finish(t), f.temp)
	requireBindAccepted(t, replies, bindID)
	requireUnregisteredRefusal(t, replies, usersID)
}

// TestBoundTempKeyExpiryAnswersNotFoundThenFreshBindWorks moves a bound
// temporary key's expiry into the past. Its next frame gets -404, and a new
// temporary key that binds afterwards serves requests as the same user.
func TestBoundTempKeyExpiryAnswersNotFoundThenFreshBindWorks(t *testing.T) {
	f := newBindFixture(t)
	server := bindTestServer(t, f.store)
	bindID := newMsgID()
	usersID := bindID + 4<<20

	held := startHeldBind(server, [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, usersID, usersSelfRequest()),
	})
	held.awaitNextFrame(t)
	pool := lookupPool(t, f.dsn)
	if _, err := pool.Exec(context.Background(),
		`UPDATE temporary_auth_keys SET expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`,
		f.temp.IntID(),
	); err != nil {
		t.Fatalf("expire bound temporary key: %v", err)
	}

	sent := held.finish(t)
	replies := decryptedReplies(t, sent, f.temp)
	requireBindAccepted(t, replies, bindID)
	requireFrameNotServed(t, replies, usersID)
	if codes := protoErrorCodes(t, sent); !slices.Contains(codes, -404) {
		t.Fatalf("transport errors on the expired bound key = %v, want -404", codes)
	}

	fresh := randomBindKey(t)
	if err := f.store.SaveTemporaryAuthKey(context.Background(), fresh.IntID(), fresh.Value[:], 3600); err != nil {
		t.Fatalf("save fresh temporary key: %v", err)
	}
	freshBindID := newMsgID()
	freshUsersID := freshBindID + 4<<20
	freshReplies := serveBindFrames(t, server, [][]byte{
		unhandledGatedServeClientFrame(t, fresh, freshBindID, f.validPartsFor(fresh, freshBindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, fresh, freshUsersID, usersSelfRequest()),
	}, fresh)
	requireBindAccepted(t, freshReplies, freshBindID)
	result := unhandledGatedServeResult(freshReplies, freshUsersID)
	if result == nil {
		t.Fatal("users.getUsers over the fresh bound key did not receive an RPC result")
	}
	var users tg.UserClassVector
	if err := users.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
		t.Fatalf("decode users over the fresh bound key: %v", err)
	}
	if len(users.Elems) != 1 {
		t.Fatalf("fresh bound key users = %d, want the bound user", len(users.Elems))
	}
	if self, ok := users.Elems[0].(*tg.User); !ok || self.ID != f.userID {
		t.Fatalf("fresh bound key user = %#v, want user %d", users.Elems[0], f.userID)
	}
}

// TestBoundTempKeyRPCMovesPermanentKeyLastSeen checks that a frame served on a
// bound temporary key advances last-seen on its permanent key's row.
func TestBoundTempKeyRPCMovesPermanentKeyLastSeen(t *testing.T) {
	f := newBindFixture(t)
	ctx := context.Background()
	pool := lookupPool(t, f.dsn)
	if _, err := pool.Exec(ctx,
		`UPDATE auth_keys SET last_seen_at = now() - interval '2 hours' WHERE id = $1`, f.perm.IntID(),
	); err != nil {
		t.Fatalf("age permanent key last-seen: %v", err)
	}

	bindID := newMsgID()
	usersID := bindID + 4<<20
	replies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, usersID, usersSelfRequest()),
	}, f.temp)
	requireBindAccepted(t, replies, bindID)
	if unhandledGatedServeResult(replies, usersID) == nil {
		t.Fatal("users.getUsers over the bound key did not receive an RPC result")
	}

	var lastSeen time.Time
	if err := pool.QueryRow(ctx, `SELECT last_seen_at FROM auth_keys WHERE id = $1`, f.perm.IntID()).Scan(&lastSeen); err != nil {
		t.Fatalf("read permanent key last-seen: %v", err)
	}
	if time.Since(lastSeen) > time.Hour {
		t.Fatalf("permanent key last-seen = %s ago after an RPC on its bound temporary key, want it advanced", time.Since(lastSeen))
	}
}

// TestBoundTempKeyResolvesPendingLoginOfPermanentKey starts a pending login on
// the permanent key and checks that the bound temporary key resolves to the
// same pending login, keyed by the permanent key's ID.
func TestBoundTempKeyResolvesPendingLoginOfPermanentKey(t *testing.T) {
	f := newBindFixture(t)
	ctx := context.Background()
	bindID := newMsgID()
	replies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
	}, f.temp)
	requireBindAccepted(t, replies, bindID)

	if err := f.store.SetPendingUser(ctx, f.perm.IntID(), f.userID); err != nil {
		t.Fatalf("start pending login on permanent key: %v", err)
	}
	resolver, ok := mtproto.NewPgAuthKeyStore(f.store).(mtproto.AuthKeyResolver)
	if !ok {
		t.Fatal("pg auth-key store does not resolve temporary keys")
	}
	viaTemp, ok, err := resolver.Resolve(ctx, f.temp.ID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve bound temporary key: ok=%v err=%v", ok, err)
	}
	viaPerm, ok, err := resolver.Resolve(ctx, f.perm.ID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve permanent key: ok=%v err=%v", ok, err)
	}
	tempPending, permPending := viaTemp.Pending(), viaPerm.Pending()
	if permPending.UserID != f.userID {
		t.Fatalf("permanent key pending user = %d, want %d", permPending.UserID, f.userID)
	}
	if tempPending.UserID != permPending.UserID || !tempPending.StartedAt.Equal(permPending.StartedAt) {
		t.Fatalf("bound temporary key pending login = %+v, want the permanent key's %+v", tempPending, permPending)
	}
	if tempPending.Remaining <= 0 {
		t.Fatalf("bound temporary key pending login remaining = %s, want a live lease", tempPending.Remaining)
	}
}

// TestBoundTempKeyAuthorizationsAndMetadataUsePermanentKey binds a temporary
// key, then checks that account.getAuthorizations over it lists one entry, the
// permanent key's, and that initConnection over the bound key writes its device
// metadata to the permanent key's row and to no row of the temporary key.
func TestBoundTempKeyAuthorizationsAndMetadataUsePermanentKey(t *testing.T) {
	f := newBindFixtureWithOptions(t, store.WithSessionDeviceLabels(true))
	bindID := newMsgID()
	authsID := bindID + 4<<20
	replies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, authsID, &tg.AccountGetAuthorizationsRequest{}),
	}, f.temp)
	requireBindAccepted(t, replies, bindID)
	result := unhandledGatedServeResult(replies, authsID)
	if result == nil {
		t.Fatal("account.getAuthorizations over the bound key did not receive an RPC result")
	}
	var auths tg.AccountAuthorizations
	if err := auths.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
		t.Fatalf("decode authorizations: %v", err)
	}
	if len(auths.Authorizations) != 1 {
		t.Fatalf("authorizations over the bound key = %d entries, want one for the permanent key", len(auths.Authorizations))
	}
	if got := auths.Authorizations[0]; got.Hash != f.perm.IntID() || !got.Current {
		t.Fatalf("authorization over the bound key = hash %d current %v, want the permanent key %d as current", got.Hash, got.Current, f.perm.IntID())
	}

	initID := bindID + 8<<20
	initReplies := serveBindFrames(t, bindTestServer(t, f.store), [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, initID, &tg.InitConnectionRequest{
			APIID: 2, DeviceModel: "Bound device", SystemVersion: "bound OS", AppVersion: "2.0",
			SystemLangCode: "en", LangPack: "bound-platform",
			Query: &tg.HelpGetConfigRequest{},
		}),
	}, f.temp)
	if unhandledGatedServeResult(initReplies, initID) == nil {
		t.Fatal("initConnection over the bound key did not receive an RPC result")
	}

	ctx := context.Background()
	sessions, err := f.store.AuthKeysByUser(ctx, f.userID)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("load sessions after initConnection: sessions=%d err=%v", len(sessions), err)
	}
	perm := sessions[0]
	if perm.ID != f.perm.IntID() {
		t.Fatalf("session row id = %d, want the permanent key %d", perm.ID, f.perm.IntID())
	}
	if perm.DeviceModel != "Bound device" || perm.Platform != "bound-platform" || perm.APIID != 2 || perm.AppVersion != "2.0" {
		t.Fatalf("permanent key metadata = %q %q api %d %q, want the initConnection fields", perm.DeviceModel, perm.Platform, perm.APIID, perm.AppVersion)
	}
	var tempRows int
	if err := lookupPool(t, f.dsn).QueryRow(ctx, `SELECT count(*) FROM auth_keys WHERE id = $1`, f.temp.IntID()).Scan(&tempRows); err != nil {
		t.Fatalf("count temporary key rows: %v", err)
	}
	if tempRows != 0 {
		t.Fatalf("temporary key has %d auth_keys rows, want none: its metadata belongs to the permanent key", tempRows)
	}
}

// setPassword gives the fixture user a password, so account.getPassword issues
// an SRP challenge and auth.checkPassword reaches its proof budget.
func (f bindFixture) setPassword(t *testing.T) {
	t.Helper()
	algo := &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: make([]byte, 32),
		Salt2: make([]byte, 32),
		G:     srp.G,
		P:     srp.PBytes(),
	}
	verifier, err := auth.NewPasswordHash([]byte("bound key password"), algo)
	if err != nil {
		t.Fatalf("make verifier: %v", err)
	}
	if err := f.store.UpsertPassword(context.Background(), store.UserPassword{
		UserID: f.userID, Salt1: algo.Salt1, Salt2: algo.Salt2, Verifier: verifier,
	}); err != nil {
		t.Fatalf("store password: %v", err)
	}
}

// TestBoundTempKeySRPChallengeIsKeyedByPermanentKey runs account.getPassword
// over a bound temporary key. The challenge it issues must be keyed by the
// permanent key, so only that key can consume it.
func TestBoundTempKeySRPChallengeIsKeyedByPermanentKey(t *testing.T) {
	f := newBindFixture(t)
	f.setPassword(t)
	bindID := newMsgID()
	passwordID := bindID + 4<<20
	frames := [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, passwordID, &tg.AccountGetPasswordRequest{}),
	}
	replies := serveBindFrames(t, bindTestServer(t, f.store), frames, f.temp)
	requireBindAccepted(t, replies, bindID)

	result := unhandledGatedServeResult(replies, passwordID)
	if result == nil {
		t.Fatal("account.getPassword over the bound key did not receive an RPC result")
	}
	var password tg.AccountPassword
	if err := password.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
		t.Fatalf("decode password state: %v", err)
	}
	if !password.HasPassword || password.SRPID == 0 {
		t.Fatalf("password state has_password=%v srp_id=%d, want a challenge", password.HasPassword, password.SRPID)
	}

	ctx := context.Background()
	if _, ok, err := f.store.ConsumeSRPChallenge(ctx, password.SRPID, f.temp.IntID()); err != nil || ok {
		t.Fatalf("temporary key ID consumed the challenge ok=%v err=%v, want it keyed by the permanent key", ok, err)
	}
	if _, ok, err := f.store.ConsumeSRPChallenge(ctx, password.SRPID, f.perm.IntID()); err != nil || !ok {
		t.Fatalf("permanent key ID could not consume the challenge ok=%v err=%v", ok, err)
	}
}

// badPasswordCheckRequest is an auth.checkPassword whose proof cannot verify.
func badPasswordCheckRequest() *tg.AuthCheckPasswordRequest {
	return &tg.AuthCheckPasswordRequest{Password: &tg.InputCheckPasswordSRP{
		SRPID: 0,
		A:     make([]byte, 256),
		M1:    make([]byte, 256),
	}}
}

// TestBoundTempKeyCheckPasswordChargesPermanentKeysBudget spends the user's
// check_password budget with a failed proof over a bound temporary key. The
// permanent key of the same user must then be flood-waited, which shows the
// bound key was charged to the permanent key's user rather than to itself.
func TestBoundTempKeyCheckPasswordChargesPermanentKeysBudget(t *testing.T) {
	f := newBindFixture(t)
	f.setPassword(t)
	server := bindTestServerWithRateLimits(t, f.store, config.RateLimitsConfig{
		CheckPassword: store.RateLimitConfig{Limit: 1, Window: time.Hour},
	})
	bindID := newMsgID()
	tempCheckID := bindID + 4<<20
	replies := serveBindFrames(t, server, [][]byte{
		unhandledGatedServeClientFrame(t, f.temp, bindID, f.validParts(bindID).request(t, f.perm)),
		unhandledGatedServeClientFrame(t, f.temp, tempCheckID, badPasswordCheckRequest()),
	}, f.temp)
	requireBindAccepted(t, replies, bindID)
	if _, message, ok := rpcErrorOf(t, replies, tempCheckID); !ok || strings.HasPrefix(message, "FLOOD_WAIT") {
		t.Fatalf("first proof over the bound key = %q (received=%v), want it inside the budget", message, ok)
	}

	permCheckID := tempCheckID + 4<<20
	permReplies := serveBindFrames(t, server, [][]byte{
		unhandledGatedServeClientFrame(t, f.perm, permCheckID, badPasswordCheckRequest()),
	}, f.perm)
	if _, message, ok := rpcErrorOf(t, permReplies, permCheckID); !ok || !strings.HasPrefix(message, "FLOOD_WAIT") {
		t.Fatalf("permanent key after the bound key spent the budget = %q (received=%v), want FLOOD_WAIT", message, ok)
	}
}
