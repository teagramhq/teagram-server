package api

import (
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

// temporaryPreAuthAllowList contains methods that do not establish or use an
// account authorization. Temporary keys can use configuration and language
// discovery, begin a sign-in code request, and check username availability.
var temporaryPreAuthAllowList = map[uint32]bool{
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

func temporaryAuthKeyBlocked(id uint32, req *mtproto.Request) bool {
	return req != nil && req.TemporaryAuthKey && req.UserID == 0 && !temporaryPreAuthAllowList[id]
}

// temporaryAuthKeyGate runs after invoke wrappers are peeled, so its decision
// is made on the actual RPC method even when a client wraps the call in
// invokeWithLayer or initConnection.
func temporaryAuthKeyGate(next mtproto.Handler) mtproto.Handler {
	return mtproto.HandlerFunc(func(c *mtproto.Conn, req *mtproto.Request) error {
		if req != nil && req.TemporaryAuthKey && req.UserID == 0 {
			body := req.BodyBuffer()
			if body == nil {
				if c == nil {
					return errAuthKeyPermEmpty
				}
				return c.SendErr(req, errAuthKeyPermEmpty)
			}
			id, err := body.PeekID()
			if err != nil || temporaryAuthKeyBlocked(id, req) {
				if c == nil {
					return errAuthKeyPermEmpty
				}
				return c.SendErr(req, errAuthKeyPermEmpty)
			}
		}
		return next.OnMessage(c, req)
	})
}
