package mtproto

import (
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
)

func encodeDispatchTestBody(t *testing.T, message bin.Encoder) []byte {
	t.Helper()
	var body bin.Buffer
	if err := message.Encode(&body); err != nil {
		t.Fatalf("encode body: %v", err)
	}
	return body.Copy()
}

func dispatchTestContainer(t *testing.T, body []byte) *proto.MessageContainer {
	t.Helper()
	return &proto.MessageContainer{Messages: []proto.Message{{
		ID: 1 << 32, SeqNo: 1, Bytes: len(body), Body: body,
	}}}
}

// Dispatch inflates one gzip and hands the result to the handler, which opens no
// further envelope. Inspection must not look further than that.
func TestRequestBodyHasDeclaredLayerFollowsDispatchThroughGZIP(t *testing.T) {
	layer := encodeDispatchTestBody(t, &tg.InvokeWithLayerRequest{
		Layer: 228, Query: &tg.HelpGetConfigRequest{},
	})
	innerContainer := encodeDispatchTestBody(t, dispatchTestContainer(t, layer))
	packedLayer := encodeDispatchTestBody(t, &proto.GZIP{Data: layer})

	tests := []struct {
		name string
		body []byte
		want bool
	}{
		{
			name: "container gzip",
			body: encodeDispatchTestBody(t, dispatchTestContainer(t, packedLayer)),
			want: true,
		},
		{
			name: "gzip container",
			body: encodeDispatchTestBody(t, &proto.GZIP{Data: innerContainer}),
		},
		{
			name: "container gzip container",
			body: encodeDispatchTestBody(t, dispatchTestContainer(t,
				encodeDispatchTestBody(t, &proto.GZIP{Data: innerContainer}),
			)),
		},
		{
			name: "gzip gzip",
			body: encodeDispatchTestBody(t, &proto.GZIP{Data: packedLayer}),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := &Request{Buf: &bin.Buffer{Buf: test.body}}
			if got := requestBodyHasDeclaredLayer(req); got != test.want {
				t.Fatalf("nested invokeWithLayer reported = %t, want %t", got, test.want)
			}
		})
	}
}

func TestRequestBindsAuthorizationTransitions(t *testing.T) {
	const authorizationID = int64(1234)
	tests := []struct {
		name string
		body bin.Encoder
	}{
		{name: "auth.signIn", body: &tg.AuthSignInRequest{}},
		{name: "auth.logOut", body: &tg.AuthLogOutRequest{}},
		{name: "account.resetAuthorization", body: &tg.AccountResetAuthorizationRequest{Hash: authorizationID}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := encodeDispatchTestBody(t, test.body)
			if !requestBindsAuthorization(&bin.Buffer{Buf: body}, authorizationID, 0) {
				t.Fatal("authorization transition was not classified as binding")
			}
		})
	}

	otherReset := encodeDispatchTestBody(t, &tg.AccountResetAuthorizationRequest{Hash: authorizationID + 1})
	if requestBindsAuthorization(&bin.Buffer{Buf: otherReset}, authorizationID, 0) {
		t.Fatal("reset targeting another authorization was classified as binding")
	}
	for _, test := range []struct {
		name string
		hash int64
		want bool
	}{
		{name: "wrapped current authorization", hash: authorizationID, want: true},
		{name: "wrapped other authorization", hash: authorizationID + 1},
	} {
		wrappedReset := encodeDispatchTestBody(t, &tg.InvokeWithLayerRequest{
			Layer: 228, Query: &tg.AccountResetAuthorizationRequest{Hash: test.hash},
		})
		if got := requestBindsAuthorization(&bin.Buffer{Buf: wrappedReset}, authorizationID, 0); got != test.want {
			t.Errorf("%s classified as binding = %t, want %t", test.name, got, test.want)
		}
	}

	logout := encodeDispatchTestBody(t, &tg.InvokeWithLayerRequest{
		Layer: 228, Query: &tg.AuthLogOutRequest{},
	})
	container := encodeDispatchTestBody(t, dispatchTestContainer(t, logout))
	for _, test := range []struct {
		name string
		body []byte
		want bool
	}{
		{name: "GZIP-wrapped logout", body: encodeDispatchTestBody(t, &proto.GZIP{Data: logout}), want: true},
		{name: "GZIP-wrapped container logout", body: encodeDispatchTestBody(t, &proto.GZIP{Data: container})},
	} {
		if got := requestBindsAuthorization(&bin.Buffer{Buf: test.body}, authorizationID, 0); got != test.want {
			t.Errorf("%s classified as binding = %t, want %t", test.name, got, test.want)
		}
	}
	for _, wrapper := range []struct {
		name string
		body bin.Encoder
	}{
		{name: "invokeAfterMsgs", body: &tg.InvokeAfterMsgsRequest{Query: &tg.AuthLogOutRequest{}}},
		{name: "invokeWithTakeout", body: &tg.InvokeWithTakeoutRequest{Query: &tg.AuthLogOutRequest{}}},
		{name: "invokeWithGooglePlayIntegrity", body: &tg.InvokeWithGooglePlayIntegrityRequest{Query: &tg.AuthLogOutRequest{}}},
		{name: "invokeWithBusinessConnection", body: &tg.InvokeWithBusinessConnectionRequest{Query: &tg.AuthLogOutRequest{}}},
		{name: "invokeWithApnsSecret", body: &tg.InvokeWithApnsSecretRequest{Query: &tg.AuthLogOutRequest{}}},
		{name: "invokeWithMessagesRange", body: &tg.InvokeWithMessagesRangeRequest{Query: &tg.AuthLogOutRequest{}}},
	} {
		t.Run(wrapper.name, func(t *testing.T) {
			body := encodeDispatchTestBody(t, wrapper.body)
			if requestBindsAuthorization(&bin.Buffer{Buf: body}, authorizationID, 0) {
				t.Fatal("always-refused wrapper was classified as an authorization change")
			}
		})
	}
}

func TestRequestBindsAuthorizationAtInspectionDepthLimit(t *testing.T) {
	const authorizationID = int64(1234)
	body := encodeDispatchTestBody(t, &tg.AuthLogOutRequest{})
	for range 4 {
		body = encodeDispatchTestBody(t, dispatchTestContainer(t, body))
	}
	if !requestBindsAuthorization(&bin.Buffer{Buf: body}, authorizationID, 0) {
		t.Fatal("authorization transition at the inspection depth limit was not conservatively classified as binding")
	}
}

func TestRequestBindsAuthorizationSkipsInvalidInvokeAfterMsgDependencies(t *testing.T) {
	const messageID = int64(3 << 32)
	for _, test := range []struct {
		name         string
		dependencyID int64
		want         bool
	}{
		{name: "earlier ID", dependencyID: 1 << 32, want: true},
		{name: "zero ID", dependencyID: 0},
		{name: "same ID", dependencyID: messageID},
		{name: "future ID", dependencyID: 4 << 32},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := encodeDispatchTestBody(t, &tg.InvokeAfterMsgRequest{
				MsgID: test.dependencyID, Query: &tg.AuthLogOutRequest{},
			})
			got := requestBindsAuthorizationAtMessage(&bin.Buffer{Buf: body}, 1234, messageID, 0, true, false, AuthKeyPermanent, time.Time{}, nil)
			if got != test.want {
				t.Fatalf("binding classification = %t, want %t", got, test.want)
			}
		})
	}
}

func TestRequestBindsAuthorizationSkipsRefusedWrapperQueries(t *testing.T) {
	const authorizationID = int64(1234)
	for _, test := range []struct {
		name string
		body bin.Encoder
	}{
		{
			name: "invokeWithReCaptcha auth.signIn",
			body: &tg.InvokeWithReCaptchaRequest{Query: &tg.AuthSignInRequest{}},
		},
		{
			name: "invokeWithReCaptcha invokeWithLayer auth.signIn",
			body: &tg.InvokeWithReCaptchaRequest{Query: &tg.InvokeWithLayerRequest{
				Layer: 228, Query: &tg.AuthSignInRequest{},
			}},
		},
		{
			name: "invokeAfterMsg invokeWithLayer auth.logOut",
			body: &tg.InvokeAfterMsgRequest{MsgID: 1 << 32, Query: &tg.InvokeWithLayerRequest{
				Layer: 228, Query: &tg.AuthLogOutRequest{},
			}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := encodeDispatchTestBody(t, test.body)
			if requestBindsAuthorization(&bin.Buffer{Buf: body}, authorizationID, 0) {
				t.Fatal("always-refused wrapper query was classified as an authorization change")
			}
		})
	}

	body := encodeDispatchTestBody(t, &tg.InvokeAfterMsgRequest{
		MsgID: 1 << 32, Query: &tg.AuthLogOutRequest{},
	})
	if !requestBindsAuthorizationAtMessage(&bin.Buffer{Buf: body}, authorizationID, 2<<32, 0, true, false, AuthKeyPermanent, time.Time{}, nil) {
		t.Fatal("dispatchable invokeAfterMsg auth.logOut was not classified as binding")
	}
}

func TestRequestBindsAuthorizationUsesReCaptchaPolicy(t *testing.T) {
	const authorizationID = int64(1234)
	for _, test := range []struct {
		name string
		body bin.Encoder
	}{
		{
			name: "auth.checkPassword",
			body: &tg.InvokeWithReCaptchaRequest{Query: &tg.AuthCheckPasswordRequest{
				Password: &tg.InputCheckPasswordSRP{},
			}},
		},
		{
			name: "auth.signUp",
			body: &tg.InvokeWithReCaptchaRequest{Query: &tg.AuthSignUpRequest{}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := encodeDispatchTestBody(t, test.body)
			buffer := &bin.Buffer{Buf: body}
			if requestBindsAuthorizationWithPolicy(buffer, authorizationID, 0, false) {
				t.Fatal("disabled invokeWithReCaptcha wrapper was classified as an authorization change")
			}
			if !requestBindsAuthorizationWithPolicy(buffer, authorizationID, 0, true) {
				t.Fatal("enabled invokeWithReCaptcha wrapper was not classified as an authorization change")
			}
		})
	}
}

func TestReCaptchaPolicyThroughHandlerDecorators(t *testing.T) {
	for _, test := range []struct {
		name string
		wrap func(Handler) Handler
		want bool
	}{
		{
			name: "disabled",
			wrap: func(next Handler) Handler { return UnpackInvokeWithAfterMsg(next, nil) },
		},
		{
			name: "enabled",
			wrap: func(next Handler) Handler { return UnpackInvokeWithAfterMsgAndReCaptcha(next, nil) },
			want: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := test.wrap(HandlerFunc(func(*Conn, *Request) error { return nil }))
			handler = ConcurrentRPCs(handler, tg.HelpGetConfigRequestTypeID)
			handler = ConcurrentRPCBarriers(handler, tg.AuthLogOutRequestTypeID)
			if got := handlerAllowsInvokeWithReCaptcha(handler); got != test.want {
				t.Fatalf("allows invokeWithReCaptcha = %t, want %t", got, test.want)
			}
		})
	}
}

func TestRequestBindsAuthorizationFollowsKeyKind(t *testing.T) {
	bind := encodeDispatchTestBody(t, &tg.AuthBindTempAuthKeyRequest{})
	signIn := encodeDispatchTestBody(t, &tg.AuthSignInRequest{})
	for _, test := range []struct {
		kind       AuthKeyKind
		wantBind   bool
		wantSignIn bool
	}{
		{kind: AuthKeyPermanent, wantSignIn: true},
		{kind: AuthKeyTemporaryUnbound, wantBind: true},
		{kind: AuthKeyTemporaryBound, wantSignIn: true},
	} {
		for name, request := range map[string]struct {
			body []byte
			want bool
		}{
			"auth.bindTempAuthKey": {bind, test.wantBind},
			"auth.signIn":          {signIn, test.wantSignIn},
		} {
			got := requestBindsAuthorizationAtMessage(&bin.Buffer{Buf: request.body}, 1234, 1<<32, 0, true, false, test.kind, time.Time{}, nil)
			if got != request.want {
				t.Errorf("key kind %d: %s classified as binding = %t, want %t", test.kind, name, got, request.want)
			}
		}
	}
}

// A gzip inside a gzipped container is refused by dispatch unopened. Were it
// inflated, a truncated one would hold ACKs and a whole one would be judged.
func TestBodyInspectionDoesNotInflateGZIPInsideGZIP(t *testing.T) {
	t.Parallel()

	for name, inner := range map[string]bin.Encoder{
		"logout": &tg.AuthLogOutRequest{},
		"layer":  &tg.InvokeWithLayerRequest{Layer: 228, Query: &tg.HelpGetConfigRequest{}},
	} {
		packed := encodeDispatchTestBody(t, &proto.GZIP{Data: encodeDispatchTestBody(t, inner)})
		for state, entry := range map[string][]byte{"whole": packed, "truncated": packed[:len(packed)-12]} {
			body := encodeDispatchTestBody(t, &proto.GZIP{
				Data: encodeDispatchTestBody(t, dispatchTestContainer(t, entry)),
			})
			if requestBindsAuthorization(&bin.Buffer{Buf: body}, 0, 0) {
				t.Errorf("%s %s: gzip inside a gzipped container was inflated for authorization", state, name)
			}
			if requestBodyHasDeclaredLayer(&Request{Buf: &bin.Buffer{Buf: body}}) {
				t.Errorf("%s %s: gzip inside a gzipped container was inflated for its layer", state, name)
			}
		}
	}
}

// Past its budget a look at a body stops inflating and keeps the safe answer.
func TestBodyInspectionStopsInflatingAtItsBudget(t *testing.T) {
	t.Parallel()

	packed := encodeDispatchTestBody(t, &proto.GZIP{Data: encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{})})
	body := encodeDispatchTestBody(t, &proto.MessageContainer{Messages: []proto.Message{
		{ID: 1 << 32, SeqNo: 1, Bytes: len(packed), Body: packed},
		{ID: 2 << 32, SeqNo: 1, Bytes: len(packed), Body: packed},
	}})

	for _, test := range []struct {
		name   string
		budget int
		want   bool
	}{
		{name: "within", budget: 1 << 10},
		{name: "past", budget: 1, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var changes bodyChanges
			budget := test.budget
			changes.add(&bin.Buffer{Buf: body}, 3<<32, 0, true, &budget)
			if changes.unlisted != test.want {
				t.Errorf("authorization changes unlisted = %t, want %t", changes.unlisted, test.want)
			}
			budget = test.budget
			if got := bodyHasDeclaredLayer(&bin.Buffer{Buf: body}, 0, &budget); got != test.want {
				t.Errorf("declared layer assumed = %t, want %t", got, test.want)
			}
		})
	}
}

// A recheck judges what was listed from a queued frame the first time against
// the answered requests and msg_id window of now, without reading the body again.
func TestQueuedFrameIsListedOnce(t *testing.T) {
	t.Parallel()

	const msgID = 1 << 32
	key := ackTestKey()
	c := NewTestConn(newRegistrationTestFrameConn(), key)
	c.setSession(42)
	c.admitAckBinding(New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, nil, nil))
	binding := *c.ackBinding.Load()
	binding.oldestMsgTime = func() time.Time { return time.Time{} }
	queued := readAheadTestFrame(c, ackTestFrame(t, key, msgID, &proto.GZIP{
		Data: encodeDispatchTestBody(t, &tg.AuthLogOutRequest{}),
	}))
	held := func() bool {
		return c.classifyReadAheadAcks(queued.frame.Buf, &binding, true, &queued.changes).authBinding
	}

	if !held() {
		t.Fatal("queued logOut did not hold")
	}
	binding.answered = &answeredRequests{}
	binding.answered.all.add(msgID)
	if held() {
		t.Error("an answered logOut still held")
	}
	binding.answered = nil
	binding.oldestMsgTime = func() time.Time { return msgIDTime(msgID).Add(time.Second) }
	if held() {
		t.Error("a logOut too old to execute still held")
	}
	binding.oldestMsgTime = func() time.Time { return time.Time{} }
	queued.changes.requests = nil
	if held() {
		t.Error("the body was read again")
	}
}
