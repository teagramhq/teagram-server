package mtproto

import (
	"crypto/aes"
	"crypto/subtle"
	"errors"

	"github.com/gotd/ige"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
)

// ErrTempAuthKeyBindInvalid reports that an auth.bindTempAuthKey encrypted
// message does not prove possession of the permanent key for this request.
// Every verification failure returns this one sentinel and nothing else, so a
// caller cannot learn which field was wrong.
var ErrTempAuthKeyBindInvalid = errors.New("temporary auth key bind is invalid")

// TempAuthKeyBind holds the request fields an encrypted bind must repeat.
type TempAuthKeyBind struct {
	MsgID         int64
	Nonce         int64
	TempAuthKeyID int64
	PermAuthKeyID int64
	TempSessionID int64
	ExpiresAt     int
}

const (
	// tempAuthKeyBindAuthKeyIDLen and tempAuthKeyBindMsgKeyLen frame the
	// encrypted_message: perm_auth_key_id(8) + msg_key(16) + encrypted_data.
	tempAuthKeyBindAuthKeyIDLen = 8
	tempAuthKeyBindMsgKeyLen    = 16
	// tempAuthKeyBindEnvelopeHeaderLen is random(16) + msg_id(8) + seq_no(4)
	// + msg_len(4), the plaintext that precedes bind_auth_key_inner.
	tempAuthKeyBindEnvelopeHeaderLen = 16 + 8 + 4 + 4
)

// VerifyTempAuthKeyBind decrypts a special binding message with the permanent
// key perm and checks it against the request. The envelope's seq_no is fixed at
// 0 by the binding format. msg_key is recomputed over the envelope without its
// padding. The decrypted inner data is never returned or logged.
func VerifyTempAuthKeyBind(perm crypto.AuthKey, encrypted []byte, want TempAuthKeyBind) error {
	if perm.Zero() || want.PermAuthKeyID != perm.IntID() {
		return ErrTempAuthKeyBindInvalid
	}
	const prefixLen = tempAuthKeyBindAuthKeyIDLen + tempAuthKeyBindMsgKeyLen
	if len(encrypted) <= prefixLen {
		return ErrTempAuthKeyBindInvalid
	}
	var keyID [tempAuthKeyBindAuthKeyIDLen]byte
	copy(keyID[:], encrypted[:tempAuthKeyBindAuthKeyIDLen])
	if keyID != perm.ID {
		return ErrTempAuthKeyBindInvalid
	}
	var msgKey bin.Int128
	copy(msgKey[:], encrypted[tempAuthKeyBindAuthKeyIDLen:prefixLen])
	data := encrypted[prefixLen:]
	if len(data)%aes.BlockSize != 0 {
		return ErrTempAuthKeyBindInvalid
	}

	key, iv := crypto.KeysV1(perm.Value, msgKey)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return ErrTempAuthKeyBindInvalid
	}
	plaintext := make([]byte, len(data))
	ige.DecryptBlocks(block, iv[:], plaintext, data)

	if len(plaintext) < tempAuthKeyBindEnvelopeHeaderLen {
		return ErrTempAuthKeyBindInvalid
	}
	buf := &bin.Buffer{Buf: plaintext}
	var random [16]byte
	if err := buf.ConsumeN(random[:], len(random)); err != nil {
		return ErrTempAuthKeyBindInvalid
	}
	msgID, err := buf.Long()
	if err != nil {
		return ErrTempAuthKeyBindInvalid
	}
	seqNo, err := buf.Int32()
	if err != nil {
		return ErrTempAuthKeyBindInvalid
	}
	msgLen, err := buf.Int32()
	if err != nil || msgLen < 0 || int(msgLen) > buf.Len() {
		return ErrTempAuthKeyBindInvalid
	}
	envelope := plaintext[:tempAuthKeyBindEnvelopeHeaderLen+int(msgLen)]
	computed := crypto.MessageKeyV1(envelope)
	if subtle.ConstantTimeCompare(computed[:], msgKey[:]) != 1 {
		return ErrTempAuthKeyBindInvalid
	}

	var inner crypto.BindAuthKeyInner
	body := &bin.Buffer{Buf: envelope[tempAuthKeyBindEnvelopeHeaderLen:]}
	if err := inner.Decode(body); err != nil || body.Len() != 0 {
		return ErrTempAuthKeyBindInvalid
	}

	if msgID != want.MsgID || seqNo != 0 ||
		inner.Nonce != want.Nonce ||
		inner.TempAuthKeyID != want.TempAuthKeyID ||
		inner.PermAuthKeyID != want.PermAuthKeyID ||
		inner.TempSessionID != want.TempSessionID ||
		inner.ExpiresAt != want.ExpiresAt {
		return ErrTempAuthKeyBindInvalid
	}
	return nil
}
