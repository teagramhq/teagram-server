package api

import (
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestRevokeExportedChatInviteDecodeBoundsHash(t *testing.T) {
	var b bin.Buffer
	b.PutID(revokeExportedChatInviteTypeID)
	if err := (&tg.InputPeerChannel{ChannelID: 1, AccessHash: 1}).Encode(&b); err != nil {
		t.Fatalf("encode peer: %v", err)
	}
	b.PutString(strings.Repeat("x", maxRevokeExportedChatInviteInputBytes+1))

	var req revokeExportedChatInviteRequest
	if err := req.Decode(&b); err != nil {
		t.Fatalf("decode oversized hash: %v", err)
	}
	if !req.HashTooLong {
		t.Fatal("oversized hash was not marked for no-op handling")
	}
	if len(req.Hash) != 0 {
		t.Fatalf("oversized hash retained %d bytes, want no copied hash", len(req.Hash))
	}
	if b.Len() != 0 {
		t.Fatalf("request left %d unread bytes", b.Len())
	}
}
