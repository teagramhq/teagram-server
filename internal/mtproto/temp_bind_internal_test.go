package mtproto

import (
	"crypto/aes"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/gotd/ige"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
)

func newTempBindTestKey(t *testing.T) crypto.AuthKey {
	t.Helper()
	var value crypto.Key
	if _, err := rand.Read(value[:]); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return value.WithID()
}

// encryptTempBindForTest builds the special binding envelope with an explicit
// seq_no. gotd's helper always writes 0, so the non-zero case needs its own.
func encryptTempBindForTest(t *testing.T, perm crypto.AuthKey, msgID int64, seqNo int32, inner crypto.BindAuthKeyInner) []byte {
	t.Helper()
	payload := &bin.Buffer{}
	if err := payload.Encode(&inner); err != nil {
		t.Fatalf("encode inner: %v", err)
	}
	return encryptTempBindMessageForTest(t, perm, msgID, seqNo, payload.Buf)
}

// encryptTempBindMessageForTest encrypts message as the bind envelope body, so
// tests can send inner data that is malformed on purpose.
func encryptTempBindMessageForTest(t *testing.T, perm crypto.AuthKey, msgID int64, seqNo int32, message []byte) []byte {
	t.Helper()
	plaintext := &bin.Buffer{}
	plaintext.Put(make([]byte, 16))
	plaintext.PutLong(msgID)
	plaintext.PutInt32(seqNo)
	plaintext.PutInt(len(message))
	plaintext.Put(message)
	msgKey := crypto.MessageKeyV1(plaintext.Buf)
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

func tempBindTestInner(perm crypto.AuthKey) (crypto.BindAuthKeyInner, TempAuthKeyBind) {
	inner := crypto.BindAuthKeyInner{
		Nonce:         0x0102030405060708,
		TempAuthKeyID: 0x1111,
		PermAuthKeyID: perm.IntID(),
		TempSessionID: 0x2222,
		ExpiresAt:     1767225600,
	}
	want := TempAuthKeyBind{
		MsgID:         0x3333,
		Nonce:         inner.Nonce,
		TempAuthKeyID: inner.TempAuthKeyID,
		PermAuthKeyID: inner.PermAuthKeyID,
		TempSessionID: inner.TempSessionID,
		ExpiresAt:     inner.ExpiresAt,
	}
	return inner, want
}

func TestVerifyTempAuthKeyBindAcceptsGotdEncryption(t *testing.T) {
	perm := newTempBindTestKey(t)
	inner, want := tempBindTestInner(perm)
	encrypted, err := crypto.EncryptBindMessage(rand.Reader, perm, want.MsgID, &inner)
	if err != nil {
		t.Fatalf("encrypt bind: %v", err)
	}
	if err := VerifyTempAuthKeyBind(perm, encrypted, want); err != nil {
		t.Fatalf("verify gotd bind: %v", err)
	}
}

func TestVerifyTempAuthKeyBindRejectsEveryMismatchedField(t *testing.T) {
	perm := newTempBindTestKey(t)
	inner, want := tempBindTestInner(perm)
	encrypted := encryptTempBindForTest(t, perm, want.MsgID, 0, inner)

	tests := []struct {
		name   string
		mutate func(*TempAuthKeyBind)
	}{
		{"msg_id", func(b *TempAuthKeyBind) { b.MsgID++ }},
		{"nonce", func(b *TempAuthKeyBind) { b.Nonce++ }},
		{"temp_auth_key_id", func(b *TempAuthKeyBind) { b.TempAuthKeyID++ }},
		{"perm_auth_key_id", func(b *TempAuthKeyBind) { b.PermAuthKeyID++ }},
		{"temp_session_id", func(b *TempAuthKeyBind) { b.TempSessionID++ }},
		{"expires_at", func(b *TempAuthKeyBind) { b.ExpiresAt++ }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := want
			tt.mutate(&got)
			if err := VerifyTempAuthKeyBind(perm, encrypted, got); !errors.Is(err, ErrTempAuthKeyBindInvalid) {
				t.Fatalf("verify with mismatched %s = %v, want ErrTempAuthKeyBindInvalid", tt.name, err)
			}
		})
	}
}

func TestVerifyTempAuthKeyBindRejectsNonZeroEnvelopeSeqNo(t *testing.T) {
	perm := newTempBindTestKey(t)
	inner, want := tempBindTestInner(perm)
	encrypted := encryptTempBindForTest(t, perm, want.MsgID, 3, inner)
	if err := VerifyTempAuthKeyBind(perm, encrypted, want); !errors.Is(err, ErrTempAuthKeyBindInvalid) {
		t.Fatalf("verify with seq_no 3 = %v, want ErrTempAuthKeyBindInvalid", err)
	}
}

func TestVerifyTempAuthKeyBindRejectsBadMsgKeyAndCiphertext(t *testing.T) {
	perm := newTempBindTestKey(t)
	inner, want := tempBindTestInner(perm)
	valid := encryptTempBindForTest(t, perm, want.MsgID, 0, inner)

	badMsgKey := append([]byte{}, valid...)
	badMsgKey[8] ^= 0x01
	badCiphertext := append([]byte{}, valid...)
	badCiphertext[len(badCiphertext)-1] ^= 0x80

	for name, encrypted := range map[string][]byte{
		"msg_key":    badMsgKey,
		"ciphertext": badCiphertext,
		"truncated":  valid[:len(valid)-aes.BlockSize],
		"empty":      nil,
	} {
		if err := VerifyTempAuthKeyBind(perm, encrypted, want); !errors.Is(err, ErrTempAuthKeyBindInvalid) {
			t.Fatalf("verify %s = %v, want ErrTempAuthKeyBindInvalid", name, err)
		}
	}
}

func TestVerifyTempAuthKeyBindRejectsOtherPermanentKey(t *testing.T) {
	perm := newTempBindTestKey(t)
	other := newTempBindTestKey(t)
	inner, want := tempBindTestInner(perm)
	encrypted := encryptTempBindForTest(t, perm, want.MsgID, 0, inner)
	if err := VerifyTempAuthKeyBind(other, encrypted, want); !errors.Is(err, ErrTempAuthKeyBindInvalid) {
		t.Fatalf("verify with other permanent key = %v, want ErrTempAuthKeyBindInvalid", err)
	}
}

func TestVerifyTempAuthKeyBindRejectsTrailingInnerBytes(t *testing.T) {
	perm := newTempBindTestKey(t)
	inner, want := tempBindTestInner(perm)
	payload := &bin.Buffer{}
	if err := payload.Encode(&inner); err != nil {
		t.Fatal(err)
	}
	payload.PutInt32(0)
	encrypted := encryptTempBindMessageForTest(t, perm, want.MsgID, 0, payload.Buf)
	if err := VerifyTempAuthKeyBind(perm, encrypted, want); !errors.Is(err, ErrTempAuthKeyBindInvalid) {
		t.Fatalf("verify with trailing inner bytes = %v, want ErrTempAuthKeyBindInvalid", err)
	}
}
