package api

import (
	"context"
	"fmt"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

// PublicChannelReadForTest runs one of the reads a public channel serves to a
// non-member, calling hook between its access check and its read.
func PublicChannelReadForTest(s *store.Store, userID int64, req bin.Encoder, hook func()) (bin.Encoder, error) {
	h := testHandlers(s)
	h.publicChannelReadHook = hook
	var buf bin.Buffer
	if err := req.Encode(&buf); err != nil {
		return nil, err
	}
	r := &mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: &buf}
	switch req.(type) {
	case *tg.MessagesGetHistoryRequest:
		return h.handleGetHistory(r)
	case *tg.ChannelsGetMessagesRequest:
		return h.handleGetChannelMessages(r)
	case *tg.UpdatesGetChannelDifferenceRequest:
		return h.handleGetChannelDifference(r)
	default:
		return nil, fmt.Errorf("no public channel read for %T", req)
	}
}
