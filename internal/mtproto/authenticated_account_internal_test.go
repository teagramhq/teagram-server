package mtproto

import "testing"

func TestAuthenticatedAccountIDRequiresServerBoundAuthorization(t *testing.T) {
	tests := []struct {
		name string
		req  *Request
		want int64
	}{
		{
			name: "nil connection",
			req:  &Request{UserID: 7, KeyKind: AuthKeyPermanent},
		},
		{
			name: "zero user ID",
			req:  &Request{conn: &Conn{}, KeyKind: AuthKeyPermanent},
		},
		{
			name: "temporary unbound key",
			req:  &Request{conn: &Conn{}, UserID: 7, KeyKind: AuthKeyTemporaryUnbound},
		},
		{
			name: "unknown key kind",
			req:  &Request{conn: &Conn{}, UserID: 7, KeyKind: AuthKeyUnknown},
		},
		{
			name: "permanent key",
			req:  &Request{conn: &Conn{}, UserID: 7, KeyKind: AuthKeyPermanent},
			want: 7,
		},
		{
			name: "bound temporary key",
			req:  &Request{conn: &Conn{}, UserID: 7, KeyKind: AuthKeyTemporaryBound},
			want: 7,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.req.AuthenticatedAccountID(); got != tc.want {
				t.Fatalf("AuthenticatedAccountID() = %d, want %d", got, tc.want)
			}
		})
	}
}
