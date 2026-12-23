package api

import (
	"log/slog"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
)

func TestHandlerReportsListenerSignUpPolicy(t *testing.T) {
	t.Parallel()
	for mode, want := range map[config.RegistrationMode]bool{
		config.RegistrationClosed: false,
		config.RegistrationInvite: true,
		config.RegistrationOpen:   true,
	} {
		handler := New(nil, 2, DefaultConfig(2, "127.0.0.1", 0), slog.New(slog.DiscardHandler), false, 1<<20, nil, 1<<20, pgtest.PeerDeriver(), pgtest.PhotoDeriver(), config.RateLimitsConfig{}, mode)
		policy, ok := handler.(interface{ AllowsSignUp() bool })
		if !ok {
			t.Fatalf("registration %q: handler reports no sign-up policy", mode)
		}
		if got := policy.AllowsSignUp(); got != want {
			t.Errorf("registration %q: AllowsSignUp() = %t, want %t", mode, got, want)
		}
	}
}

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
