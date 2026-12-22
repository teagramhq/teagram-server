package api

import (
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
)

func TestAuthenticatedActivityHandlerForwardsReCaptchaPolicy(t *testing.T) {
	for _, test := range []struct {
		name string
		wrap func(mtproto.Handler) mtproto.Handler
		want bool
	}{
		{
			name: "disabled",
			wrap: func(next mtproto.Handler) mtproto.Handler {
				return mtproto.UnpackInvokeWithAfterMsg(next, nil)
			},
		},
		{
			name: "enabled",
			wrap: func(next mtproto.Handler) mtproto.Handler {
				return mtproto.UnpackInvokeWithAfterMsgAndReCaptcha(next, nil)
			},
			want: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			next := test.wrap(mtproto.HandlerFunc(func(*mtproto.Conn, *mtproto.Request) error { return nil }))
			next = mtproto.ConcurrentRPCs(next, tg.HelpGetConfigRequestTypeID)
			next = mtproto.ConcurrentRPCBarriers(next, tg.AuthLogOutRequestTypeID)
			handler := &authenticatedActivityHandler{next: next}
			if got := handler.AllowsInvokeWithReCaptcha(); got != test.want {
				t.Fatalf("AllowsInvokeWithReCaptcha() = %t, want %t", got, test.want)
			}
		})
	}
}
