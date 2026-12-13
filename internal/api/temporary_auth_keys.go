package api

import (
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// temporaryPreAuthAllowList contains methods that do not establish or use an
// account authorization. Temporary keys can use configuration and language
// discovery, begin a sign-in code request, and check username availability.
// auth.bindTempAuthKey is allowed on an unbound temporary key because binding
// is what gives that key an authorization; its handler verifies the bind.
var temporaryPreAuthAllowList = map[uint32]bool{
	tg.AuthBindTempAuthKeyRequestTypeID:      true,
	tg.HelpGetConfigRequestTypeID:            true,
	tg.HelpGetAppConfigRequestTypeID:         true,
	tg.HelpGetTimezonesListRequestTypeID:     true,
	tg.HelpGetPeerColorsRequestTypeID:        true,
	tg.HelpGetPeerProfileColorsRequestTypeID: true,
	tg.HelpGetNearestDCRequestTypeID:         true,
	tg.LangpackGetLanguagesRequestTypeID:     true,
	tg.LangpackGetLangPackRequestTypeID:      true,
	tg.LangpackGetStringsRequestTypeID:       true,
	tg.LangpackGetDifferenceRequestTypeID:    true,
	tg.AuthSendCodeRequestTypeID:             true,
	tg.AccountCheckUsernameRequestTypeID:     true,
}

// temporaryKeyUnbound reports a frame on a temporary key that no permanent key
// has bound yet. Such a key has no authorization, so only pre-auth methods run.
// A bound temporary key is its permanent key and follows that key's rules.
func temporaryKeyUnbound(req *mtproto.Request) bool {
	return req != nil && req.KeyKind == mtproto.AuthKeyTemporaryUnbound
}

// temporaryAuthKeyRefused reports whether the gate must answer req with
// AUTH_KEY_PERM_EMPTY. A request whose key kind was never classified is refused
// for every method. An unbound temporary key is refused for every method that
// is not on the pre-auth allow-list, or whose method ID cannot be read.
func temporaryAuthKeyRefused(req *mtproto.Request) bool {
	if req == nil {
		return false
	}
	if req.KeyKind == mtproto.AuthKeyUnknown {
		return true
	}
	if !temporaryKeyUnbound(req) {
		return false
	}
	body := req.BodyBuffer()
	if body == nil {
		return true
	}
	id, err := body.PeekID()
	return err != nil || !temporaryPreAuthAllowList[id]
}

// temporaryAuthKeyGate runs after invoke wrappers are peeled, so its decision
// is made on the actual RPC method even when a client wraps the call in
// invokeWithLayer or initConnection.
func temporaryAuthKeyGate(next mtproto.Handler) mtproto.Handler {
	return mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
		if temporaryAuthKeyRefused(req) {
			if c == nil {
				return errAuthKeyPermEmpty
			}
			return c.SendErr(req, errAuthKeyPermEmpty)
		}
		return next.OnMessage(c, req)
	})
}

// handleBindTempAuthKey binds the temporary key this frame arrived on to the
// permanent key named in the request. The encrypted message is verified with
// that permanent key, and the bind is one conditional write that succeeds only
// for an unbound, unexpired temporary key.
func (h *handlers) handleBindTempAuthKey(c *mtproto.Conn, r *mtproto.Request) (bin.Encoder, error) {
	if r.KeyKind != mtproto.AuthKeyTemporaryUnbound && r.KeyKind != mtproto.AuthKeyTemporaryBound {
		return nil, errEncryptedMessageInvalid
	}
	tempID := c.CipherAuthKeyID()
	var req tg.AuthBindTempAuthKeyRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		h.logBindRefused(tempID, "malformed request")
		return nil, errEncryptedMessageInvalid
	}
	permValue, found, err := h.store.PermanentAuthKey(r.Ctx, req.PermAuthKeyID)
	if err != nil {
		h.log.Error("bind temporary auth key: load permanent key", "err", err)
		return nil, errInternal
	}
	if !found {
		h.logBindRefused(tempID, "permanent key missing")
		return nil, errEncryptedMessageInvalid
	}
	var permKey crypto.Key
	copy(permKey[:], permValue)
	want := mtproto.TempAuthKeyBind{
		MsgID:         r.MsgID,
		Nonce:         req.Nonce,
		TempAuthKeyID: tempID,
		PermAuthKeyID: req.PermAuthKeyID,
		TempSessionID: r.SessionID,
		ExpiresAt:     req.ExpiresAt,
	}
	if err := mtproto.VerifyTempAuthKeyBind(permKey.WithID(), req.EncryptedMessage, want); err != nil {
		h.logBindRefused(tempID, "encrypted bind failed verification")
		return nil, errEncryptedMessageInvalid
	}
	bound, err := h.store.BindTemporaryAuthKey(r.Ctx, tempID, req.PermAuthKeyID, int64(req.ExpiresAt))
	if err != nil {
		h.log.Error("bind temporary auth key: write binding", "err", err)
		return nil, errInternal
	}
	if bound {
		// The write is committed. Record the flag so the frame's refresh re-reads
		// the committed binding and moves the socket under its owner.
		c.MarkAuthorizationBinding()
		return &tg.BoolTrue{}, nil
	}
	exists, alreadyBound, err := h.store.TemporaryAuthKeyBound(r.Ctx, tempID)
	if err != nil {
		h.log.Error("bind temporary auth key: read binding", "err", err)
		return nil, errInternal
	}
	if exists && alreadyBound {
		return nil, errTempAuthKeyAlreadyBound
	}
	reason := "temporary key missing"
	if exists {
		// The same write refuses an expires_at that is not in the future, so
		// name both causes rather than blame the stored key alone.
		reason = "temporary key expired or expires_at not in the future"
	}
	h.logBindRefused(tempID, reason)
	return nil, errEncryptedMessageInvalid
}

// logBindRefused records why a bind bound nothing. It carries the temporary
// key's ID and a fixed reason, never the decrypted inner or any key bytes.
func (h *handlers) logBindRefused(tempID int64, reason string) {
	h.log.Info("bind temporary auth key: refused, nothing bound", "temp_auth_key_id", tempID, "reason", reason)
}
