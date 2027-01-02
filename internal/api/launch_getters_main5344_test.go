package api_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
)

type main5344Method struct {
	name    string
	request func() bin.Encoder
	assert  func(t *testing.T, body []byte)
}

func main5344Methods() []main5344Method {
	emojiStatuses := func(hash int64) main5344Method {
		return main5344Method{
			name: "account.getRecentEmojiStatuses",
			request: func() bin.Encoder {
				return &tg.AccountGetRecentEmojiStatusesRequest{Hash: hash}
			},
			assert: func(t *testing.T, body []byte) {
				t.Helper()
				response := &tg.AccountEmojiStatusesBox{}
				if err := response.Decode(&bin.Buffer{Buf: body}); err != nil {
					t.Fatalf("decode emoji statuses: %v", err)
				}
				assertEmptyEmojiStatuses(t, response)
			},
		}
	}
	return []main5344Method{{
		name:    "messages.reportFeedEvents",
		request: func() bin.Encoder { return main5344FeedEvents() },
		assert: func(t *testing.T, body []byte) {
			t.Helper()
			response := &tg.BoolBox{}
			if err := response.Decode(&bin.Buffer{Buf: body}); err != nil {
				t.Fatalf("decode bool: %v", err)
			}
			if _, ok := response.Bool.(*tg.BoolTrue); !ok {
				t.Fatalf("messages.reportFeedEvents = %T, want boolTrue", response.Bool)
			}
		},
	}, {
		name:    "messages.getTranscriptionModels",
		request: func() bin.Encoder { return &tg.MessagesGetTranscriptionModelsRequest{Version: 1} },
		assert: func(t *testing.T, body []byte) {
			t.Helper()
			response := &tg.TranscriptionModelVector{}
			if err := response.Decode(&bin.Buffer{Buf: body}); err != nil {
				t.Fatalf("decode transcription models: %v", err)
			}
			if len(response.Elems) != 0 {
				t.Fatalf("transcription models = %v, want none", response.Elems)
			}
		},
	}, {
		name:    "messages.getVoipModels",
		request: func() bin.Encoder { return &tg.MessagesGetVoipModelsRequest{Version: 1} },
		assert: func(t *testing.T, body []byte) {
			t.Helper()
			response := &tg.VoipModelVector{}
			if err := response.Decode(&bin.Buffer{Buf: body}); err != nil {
				t.Fatalf("decode voip models: %v", err)
			}
			if len(response.Elems) != 0 {
				t.Fatalf("voip models = %v, want none", response.Elems)
			}
		},
	}, emojiStatuses(0), emojiStatuses(123456789)}
}

func main5344FeedEvents() *tg.MessagesReportFeedEventsRequest {
	event := tg.InputFeedEvent{
		Peer:    &tg.InputPeerChannel{ChannelID: 5344001, AccessHash: 5344002},
		MsgID:   5344003,
		Action:  "list_view",
		Surface: "chat_list",
	}
	event.SetDurationMs(1500)
	event.SetEventTime(1_800_000_000)
	event.SetRandomID(5344004)
	return &tg.MessagesReportFeedEventsRequest{Events: []tg.InputFeedEvent{event}}
}

// main5344Dispatcher has no store, so a stub that reads or writes one panics.
func main5344Dispatcher(log *slog.Logger) mtproto.Handler {
	return api.New(
		nil, 2, &tg.Config{}, log, false, 1, nil, 1,
		pgtest.PeerDeriver(), pgtest.PhotoDeriver(),
		config.RateLimitsConfig{},
		config.RegistrationInvite,
	)
}

func dispatchMAIN5344(t *testing.T, h mtproto.Handler, request bin.Encoder, userID int64, provisional bool, kind mtproto.AuthKeyKind) []byte {
	t.Helper()
	var body bin.Buffer
	if err := request.Encode(&body); err != nil {
		t.Fatalf("encode %T: %v", request, err)
	}
	key := testKey()
	transport := &settingsDispatcherTransport{}
	const msgID = int64(1 << 32)
	if err := h.OnMessage(mtproto.NewTestConn(transport, key), &mtproto.Request{
		KeyKind:     kind,
		AuthKeyID:   key.ID,
		UserID:      userID,
		Provisional: provisional,
		MsgID:       msgID,
		Buf:         &body,
		Ctx:         context.Background(),
	}); err != nil {
		t.Fatalf("dispatch %T: %v", request, err)
	}
	return transport.result(t, key, msgID)
}

func assertMAIN5344Error(t *testing.T, body []byte, code int, message string) {
	t.Helper()
	rpc := &mt.RPCError{}
	if err := rpc.Decode(&bin.Buffer{Buf: body}); err != nil {
		t.Fatalf("decode rpc error: %v", err)
	}
	if rpc.ErrorCode != code || rpc.ErrorMessage != message {
		t.Fatalf("reply = %d %q, want %d %s", rpc.ErrorCode, rpc.ErrorMessage, code, message)
	}
}

func TestMAIN5344StartupStubsAnswerSignedInSessions(t *testing.T) {
	t.Parallel()
	for _, method := range main5344Methods() {
		t.Run(method.name, func(t *testing.T) {
			t.Parallel()
			h := main5344Dispatcher(slog.New(slog.DiscardHandler))
			method.assert(t, dispatchMAIN5344(t, h, method.request(), 1, false, mtproto.AuthKeyPermanent))
		})
	}
}

func TestMAIN5344StartupStubsRefuseSessionsWithoutSignIn(t *testing.T) {
	t.Parallel()
	for _, method := range main5344Methods() {
		t.Run(method.name, func(t *testing.T) {
			t.Parallel()
			h := main5344Dispatcher(slog.New(slog.DiscardHandler))
			assertMAIN5344Error(t, dispatchMAIN5344(t, h, method.request(), 0, false, mtproto.AuthKeyPermanent),
				401, "AUTH_KEY_UNREGISTERED")
			assertMAIN5344Error(t, dispatchMAIN5344(t, h, method.request(), 1, true, mtproto.AuthKeyPermanent),
				401, "AUTH_KEY_UNREGISTERED")
			assertMAIN5344Error(t, dispatchMAIN5344(t, h, method.request(), 0, false, mtproto.AuthKeyTemporaryUnbound),
				401, "AUTH_KEY_PERM_EMPTY")
		})
	}
}

func TestMAIN5344ReportFeedEventsLogsNothing(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	h := main5344Dispatcher(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	body := dispatchMAIN5344(t, h, main5344FeedEvents(), 1, false, mtproto.AuthKeyPermanent)
	main5344Methods()[0].assert(t, body)
	if logs.Len() != 0 {
		t.Fatalf("messages.reportFeedEvents logged %q, want nothing", logs.String())
	}
}

func TestMAIN5344NewsMethodsStayUnimplemented(t *testing.T) {
	t.Parallel()
	for _, request := range []bin.Encoder{
		&tg.FeedGetSettingsRequest{},
		&tg.ChannelsEditChannelNewsRequest{Channel: &tg.InputChannel{ChannelID: 1}},
	} {
		var body bin.Buffer
		if err := request.Encode(&body); err != nil {
			t.Fatalf("encode %T: %v", request, err)
		}
		key := testKey()
		h := main5344Dispatcher(slog.New(slog.DiscardHandler))
		rpc := mustRPCError(t, h.OnMessage(mtproto.NewTestConn(&settingsDispatcherTransport{}, key), &mtproto.Request{
			KeyKind: mtproto.AuthKeyPermanent, AuthKeyID: key.ID, UserID: 1, MsgID: 1 << 32, Buf: &body, Ctx: context.Background(),
		}))
		if rpc.Code != 400 || rpc.Message != "INPUT_METHOD_INVALID" {
			t.Errorf("%T = %d %s, want 400 INPUT_METHOD_INVALID", request, rpc.Code, rpc.Message)
		}
	}
}
