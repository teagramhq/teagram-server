package mtproto

import (
	"context"
	"net/netip"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"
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

// The checks of one frame draw on one budget. Past it they inflate nothing more
// and keep the safe answer.
func TestBodyInspectionStopsInflatingAtItsBudget(t *testing.T) {
	t.Parallel()

	messages := make([]proto.Message, 0, 2)
	for i, method := range []bin.Encoder{&tg.HelpGetConfigRequest{}, &tg.HelpGetNearestDCRequest{}} {
		packed := encodeDispatchTestBody(t, &proto.GZIP{Data: encodeDispatchTestBody(t, method)})
		messages = append(messages, proto.Message{ID: int64(i+1) << 32, SeqNo: 1, Bytes: len(packed), Body: packed})
	}
	body := encodeDispatchTestBody(t, &proto.MessageContainer{Messages: messages})

	for _, test := range []struct {
		name     string
		limit    int
		want     bool
		inflated int
	}{
		{name: "within", limit: 1 << 10, inflated: 2},
		{name: "past", limit: 1, want: true, inflated: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			inspection := newFrameInspection()
			inspection.limit = test.limit
			if got := inspection.list(&bin.Buffer{Buf: body}, 3<<32, 0, true).unlisted; got != test.want {
				t.Errorf("authorization changes unlisted = %t, want %t", got, test.want)
			}
			if got := bodyHasDeclaredLayer(&bin.Buffer{Buf: body}, 0, inspection); got != test.want {
				t.Errorf("declared layer assumed = %t, want %t", got, test.want)
			}
			if got := len(inspection.gzips); got != test.inflated {
				t.Errorf("inflated %d gzips, want %d", got, test.inflated)
			}
		})
	}
}

// Whichever of the reader, the checks ahead of dispatch and dispatch reads a
// gzip entry first inflates it, and the others use what it got.
func TestContainerGZIPEntriesAreInflatedOnce(t *testing.T) {
	t.Parallel()

	const containerID = 4 << 32
	key := ackTestKey()
	c := NewTestConn(newRegistrationTestFrameConn(), key)
	c.setSession(42)
	c.onFrameAdmitted = func(*frameHold) {}
	server := New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, nil, nil)
	c.admitAckBinding(server)

	// The logOut holds the frame, so that every recheck classifies it again.
	methods := []bin.Encoder{&tg.HelpGetConfigRequest{}, &tg.HelpGetNearestDCRequest{}, &tg.AuthLogOutRequest{}}
	messages := make([]proto.Message, 0, len(methods))
	for i, method := range methods {
		packed := encodeDispatchTestBody(t, &proto.GZIP{Data: encodeDispatchTestBody(t, method)})
		messages = append(messages, proto.Message{ID: int64(i+1) << 32, SeqNo: 1, Bytes: len(packed), Body: packed})
	}
	frame := ackTestFrame(t, key, containerID, &proto.MessageContainer{Messages: messages})

	queue := []peerFrameResult{readAheadTestFrame(c, frame)}
	read := make(map[*byte]bool)
	for _, gzip := range queue[0].ackAdmission.inspection.gzips {
		read[&gzip.data[0]] = true
	}
	if len(read) != len(methods) {
		t.Fatalf("reader inflated %d entries, want %d", len(read), len(methods))
	}
	reader := peerFrameReader{conn: c}
	for range 3 {
		if !reader.resumeHeldAcks(queue) {
			t.Fatal("queued logOut did not hold")
		}
	}

	dispatched := 0
	handler := HandlerFunc(func(c *Conn, req *Request) error {
		dispatched++
		if !read[&req.BodyBuffer().Buf[0]] {
			t.Errorf("entry %d was inflated again", req.MsgID>>32)
		}
		return c.SendResult(req, &tg.BoolTrue{})
	})
	if err := server.rpcHandle(t.Context(), c, &bin.Buffer{Buf: frame}, 0, false, netip.Addr{}, nil,
		queue[0].ackAdmission, handler, nil); err != nil {
		t.Fatalf("handle container: %v", err)
	}
	if dispatched != len(methods) {
		t.Errorf("dispatched %d entries, want %d", dispatched, len(methods))
	}
}

// A queued request lasts as long as its handler, so it must not keep what was
// inflated out of the rest of its container.
func TestQueuedConcurrentRPCReleasesContainerFrame(t *testing.T) {
	t.Parallel()

	const counterID, gzipID = 1 << 32, 2 << 32
	key := ackTestKey()
	c := NewTestConn(newRegistrationTestFrameConn(), key)
	server := New(exchange.PrivateKey{}, 2, NewMemoryAuthKeyStore(), nil, nil)
	var inflated weak.Pointer[byte]
	started := make(chan *Request, 1)
	release := make(chan struct{})
	handler := ConcurrentRPCs(UnpackInvoke(HandlerFunc(func(_ *Conn, req *Request) error {
		if req.MsgID == counterID {
			started <- req
			<-release
			return nil
		}
		inflated = weak.Make(&req.BodyBuffer().Buf[0])
		return nil
	})), tg.MessagesGetSearchCountersRequestTypeID)

	// The layer declaration makes the container lend its barrier to the counter.
	counter := encodeDispatchTestBody(t, &tg.InvokeWithLayerRequest{
		Layer: 228,
		Query: &tg.MessagesGetSearchCountersRequest{Peer: &tg.InputPeerEmpty{}},
	})
	large := append(encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{}), make([]byte, peerQueueBytes)...)
	packed := encodeDispatchTestBody(t, &proto.GZIP{Data: large})
	frame := ackTestFrame(t, key, 3<<32, &proto.MessageContainer{Messages: []proto.Message{
		{ID: counterID, SeqNo: 1, Bytes: len(counter), Body: counter},
		{ID: gzipID, SeqNo: 3, Bytes: len(packed), Body: packed},
	}})
	err := server.rpcHandle(t.Context(), c, &bin.Buffer{Buf: frame}, 0, false, netip.Addr{}, nil, nil, handler, nil)
	defer func() {
		close(release)
		if err := c.concurrentRPCs.wait(); err != nil {
			t.Error(err)
		}
	}()
	if err != nil {
		t.Fatalf("handle container: %v", err)
	}

	var queued *Request
	select {
	case queued = <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("counter request did not start")
	}
	if queued.frame != nil {
		t.Error("queued request kept the frame inspection")
	}
	if queued.barrierLender != nil {
		t.Error("queued request kept the container request")
	}
	if inflated == (weak.Pointer[byte]{}) {
		t.Fatal("gzip entry did not run")
	}
	runtime.GC()
	if inflated.Value() != nil {
		t.Error("the inflated body is still reachable while the queued request runs")
	}
}

// A small gzip that inflates past what the reader keeps must not stop it reading:
// the requests behind it are still acknowledged while an earlier one runs.
func TestAckStaysTimelyBehindLargeInflation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const slowID, largeID, lastID = 1 << 32, 2 << 32, 3 << 32
		slow := make(chan struct{})
		var ran []int64 // the serve loop runs one request at a time
		store := &logoutReadAheadAckStore{key: ackTestKey()}
		store.user.Store(7)
		s := serveHoldRelease(t, store, HandlerFunc(func(c *Conn, req *Request) error {
			ran = append(ran, req.MsgID)
			if req.MsgID == slowID {
				<-slow
			}
			return c.SendResult(req, &tg.BoolTrue{})
		}))

		s.send(slowID, &tg.HelpGetConfigRequest{})
		large := append(encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{}), make([]byte, 2*peerQueueBytes)...)
		s.send(largeID, &proto.GZIP{Data: large})
		select {
		case s.wire.in <- ackTestFrame(t, s.key, lastID, &tg.HelpGetConfigRequest{}):
		case <-time.After(time.Minute):
			t.Error("reader stopped behind the large gzip")
		}
		synctest.Wait()
		for _, msgID := range []int64{largeID, lastID} {
			if !s.ackedAtDeadline(msgID) {
				t.Errorf("request %d was not acknowledged by ackDelay", msgID>>32)
			}
		}

		close(slow)
		s.close()
		if want := []int64{slowID, largeID, lastID}; !slices.Equal(ran, want) {
			t.Errorf("ran %v, want %v", ran, want)
		}
	})
}

// Queued frames keep a bounded amount of what was inflated out of them. One that
// does not fit gives it up, and keeps what was listed from it.
func TestPeerFrameReaderBoundsInflatedBodies(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	srv := New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, nil, nil)
	client, server := transport.Intermediate.Pipe()
	conn := newConn(server, srv.cipher, srv.msgID, srv.clock, srv.writeTimeout, srv.log)
	conn.setKey(key)
	conn.setSession(42)
	conn.admitAckBinding(srv)
	reader := &peerFrameReader{server: srv, transport: server, conn: conn}

	// Two of these do not fit together. The last frame is only read once the
	// three ahead of it are queued.
	logOut := append(encodeDispatchTestBody(t, &tg.AuthLogOutRequest{}), make([]byte, peerQueueBytes*6/10)...)
	frames := make([][]byte, 4)
	for i := range frames {
		frames[i] = ackTestFrame(t, key, int64(i+1)<<32, &proto.GZIP{Data: logOut})
	}
	sent := make(chan struct{}, len(frames))
	senderDone := make(chan struct{})
	go func() {
		defer close(senderDone)
		for _, frame := range frames {
			if err := client.Send(context.Background(), &bin.Buffer{Buf: frame}); err != nil {
				return
			}
			sent <- struct{}{}
		}
	}()
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
		if err := client.Close(); err != nil {
			t.Error(err)
		}
		reader.join()
		<-senderDone
	})

	reader.prefetch(nil)
	for i := range frames {
		select {
		case <-sent:
		case <-time.After(30 * time.Second):
			t.Fatalf("reader stopped before frame %d", i+1)
		}
	}
	for i, want := range []int{1, 0, 0} {
		_, _, admission, err := reader.next(context.Background(), time.Time{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(admission.inspection.gzips); got != want {
			t.Errorf("frame %d kept %d inflated bodies, want %d", i+1, got, want)
		}
		if got := len(admission.inspection.changes.requests); got != 1 {
			t.Errorf("frame %d listed %d changes, want 1", i+1, got)
		}
	}
}

// A session switch makes one recheck open every frame queued under the new
// session. The bound on inflated bodies holds through that pass too.
func TestQueuedRecheckBoundsInflatedBodies(t *testing.T) {
	t.Parallel()

	key := ackTestKey()
	c := NewTestConn(newRegistrationTestFrameConn(), key)
	c.setSession(41)
	c.admitAckBinding(New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, nil, nil))

	// Two of these do not fit together.
	large := append(encodeDispatchTestBody(t, &tg.HelpGetConfigRequest{}), make([]byte, peerQueueBytes*6/10)...)
	queue := make([]peerFrameResult, 4)
	for i := range queue {
		queue[i] = readAheadTestFrame(c, ackTestFrame(t, key, int64(i+1)<<32, &proto.GZIP{Data: large}))
		if queue[i].ackAdmission.inspection.changes.listed {
			t.Fatalf("frame %d was opened under another session", i+1)
		}
	}

	c.setSession(42)
	c.admitAckBinding(New(exchange.PrivateKey{}, 2, &logoutReadAheadAckStore{key: key}, nil, nil))
	reader := peerFrameReader{conn: c}
	if reader.resumeHeldAcks(queue) {
		t.Fatal("queued reads held")
	}

	retained := 0
	for i, frame := range queue {
		inspection := frame.ackAdmission.inspection
		if !inspection.changes.listed {
			t.Errorf("frame %d was not listed", i+1)
		}
		retained += inspection.retained
	}
	if retained > peerQueueBytes {
		t.Errorf("queued frames keep %d inflated bytes, want at most %d", retained, peerQueueBytes)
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
		return c.classifyReadAheadAcks(queued.frame.Buf, &binding, true, queued.ackAdmission.inspection).authBinding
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
	queued.ackAdmission.inspection.changes.requests = nil
	if held() {
		t.Error("the body was read again")
	}
}
