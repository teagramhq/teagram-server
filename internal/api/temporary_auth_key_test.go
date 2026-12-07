package api_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func TestUnboundTemporaryAuthKeyAllowsPreAuthAndBlocksSignIn(t *testing.T) {
	ctx := context.Background()
	key := unhandledGatedServeTestKey()
	keys := mtproto.NewMemoryAuthKeyStore()
	temporaryKeys, ok := keys.(mtproto.TemporaryAuthKeyStore)
	if !ok {
		t.Fatal("memory auth-key store does not support temporary keys")
	}
	if err := temporaryKeys.SaveTemporary(ctx, key, 3600); err != nil {
		t.Fatalf("save temporary key: %v", err)
	}

	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	handler := api.New(nil, 2, api.DefaultConfig(2, "127.0.0.1", 0), slog.New(slog.DiscardHandler), false, 100<<20, blobs, 2<<30, pgtest.PeerDeriver(), pgtest.PhotoDeriver(), config.RateLimitsConfig{}, config.RegistrationClosed)
	server := mtproto.New(exchange.PrivateKey{}, 2, keys, handler, nil)
	base := int64(proto.NewMessageID(time.Now(), proto.MessageFromClient)) &^ 3
	calls := []bin.Encoder{
		&tg.HelpGetConfigRequest{},
		&tg.AuthSignInRequest{},
		&tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.InitConnectionRequest{
			APIID: 1, DeviceModel: "test", SystemVersion: "1.0", AppVersion: "1.0",
			SystemLangCode: "en", LangCode: "en", Query: &tg.AuthSignInRequest{},
		}},
		&tg.AuthSignUpRequest{},
		&tg.AuthCheckPasswordRequest{Password: &tg.InputCheckPasswordEmpty{}},
		&tg.AuthImportAuthorizationRequest{},
		&tg.AuthImportBotAuthorizationRequest{},
		&tg.AuthImportLoginTokenRequest{},
		&tg.AuthExportLoginTokenRequest{},
	}
	frames := make([][]byte, len(calls))
	for i, call := range calls {
		frames[i] = unhandledGatedServeClientFrame(t, key, base+int64(i)<<20, call)
	}
	conn := &unhandledGatedServeFrameConn{frames: frames}
	if err := server.ServeConn(ctx, conn); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("serve temporary-key frames: %v", err)
	}

	replies := unhandledGatedServeReplies(t, conn.sent, key)
	configResult := unhandledGatedServeResult(replies, base)
	if configResult == nil {
		t.Fatal("help.getConfig did not receive an RPC result")
	}
	var gotConfig tg.Config
	if err := gotConfig.Decode(&bin.Buffer{Buf: configResult.Result}); err != nil {
		t.Fatalf("decode help.getConfig result: %v", err)
	}

	for i, call := range calls[1:] {
		requestID := base + int64(i+1)<<20
		result := unhandledGatedServeResult(replies, requestID)
		if result == nil {
			t.Fatalf("blocked auth method %T did not receive an RPC result", call)
		}
		var rpcError mt.RPCError
		if err := rpcError.Decode(&bin.Buffer{Buf: result.Result}); err != nil {
			t.Fatalf("decode blocked auth method %T result: %v", call, err)
		}
		if rpcError.ErrorCode != 401 || rpcError.ErrorMessage != "AUTH_KEY_PERM_EMPTY" {
			t.Fatalf("%T error = %d %q, want 401 AUTH_KEY_PERM_EMPTY", call, rpcError.ErrorCode, rpcError.ErrorMessage)
		}
	}
	resolver, ok := keys.(mtproto.AuthKeyResolver)
	if !ok {
		t.Fatal("memory auth-key store does not support frame resolution")
	}
	resolved, ok, err := resolver.Resolve(ctx, key.ID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("resolve temporary key after blocked calls: ok=%v err=%v", ok, err)
	}
	if resolved.UserID() != 0 || !resolved.Temporary() || resolved.AuthorizationKeyID() != key.ID {
		t.Fatalf("blocked sign-in changed temporary authorization: %+v", resolved)
	}
}
