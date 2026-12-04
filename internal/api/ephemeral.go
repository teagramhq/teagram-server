package api

import (
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

func (h *handlers) handleGetWelcomeMessages(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.EphemeralGetWelcomeMessagesRequest
	if err := decodeLaunchGetterRequest(r, &req); err != nil {
		return nil, err
	}
	return &tg.EphemeralWelcomeMessages{
		Hash:     0,
		Messages: []tg.EphemeralMessage{},
	}, nil
}
