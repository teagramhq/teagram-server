package api

import (
	"context"
	"errors"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

type privacyKeyCase struct {
	name     string
	key      tg.InputPrivacyKeyClass
	wantRule string
}

func TestGetPrivacyReturnsRulesForReadOnlyKeys(t *testing.T) {
	t.Parallel()

	for _, tt := range readOnlyPrivacyKeyCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			response, err := getPrivacyForTest(t, &handlers{}, 1, tt.key)
			if err != nil {
				t.Fatalf("account.getPrivacy: %v", err)
			}
			if len(response.Rules) != 1 {
				t.Fatalf("rules = %d, want one fixed answer", len(response.Rules))
			}
			switch tt.wantRule {
			case "allow all":
				if _, ok := response.Rules[0].(*tg.PrivacyValueAllowAll); !ok {
					t.Fatalf("rule = %T, want PrivacyValueAllowAll", response.Rules[0])
				}
			case "disallow all":
				if _, ok := response.Rules[0].(*tg.PrivacyValueDisallowAll); !ok {
					t.Fatalf("rule = %T, want PrivacyValueDisallowAll", response.Rules[0])
				}
			default:
				t.Fatalf("test has unexpected rule %q", tt.wantRule)
			}
			if response.Users == nil || len(response.Users) != 0 {
				t.Fatalf("users = %#v, want an empty vector", response.Users)
			}
			if response.Chats == nil || len(response.Chats) != 0 {
				t.Fatalf("chats = %#v, want an empty vector", response.Chats)
			}
			var encoded bin.Buffer
			if err := response.Encode(&encoded); err != nil {
				t.Fatalf("encode account.getPrivacy response: %v", err)
			}
		})
	}
}

func TestSetPrivacyRejectsReadOnlyKeyBeforeParsingResolutionAndRateLimit(t *testing.T) {
	t.Parallel()

	for _, tt := range readOnlyPrivacyKeyCases() {
		t.Run(tt.name, func(t *testing.T) {
			request := &tg.AccountSetPrivacyRequest{
				Key:   tt.key,
				Rules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}},
			}
			body := encodePrivacyRequest(t, request)
			_, err := (&handlers{}).handleSetPrivacy(&mtproto.Request{
				Ctx:    context.Background(),
				UserID: 1,
				Buf:    body,
			})
			if !errors.Is(err, errPrivacyKeyInvalid) {
				t.Fatalf("account.setPrivacy error = %v, want %v", err, errPrivacyKeyInvalid)
			}
		})
	}

	tests := []struct {
		name  string
		rules []tg.InputPrivacyRuleClass
	}{
		{name: "before rule parsing"},
		{
			name: "before user resolution",
			rules: []tg.InputPrivacyRuleClass{
				&tg.InputPrivacyValueAllowAll{},
				&tg.InputPrivacyValueAllowUsers{Users: []tg.InputUserClass{&tg.InputUserSelf{}}},
			},
		},
		{name: "before rate limit and write", rules: []tg.InputPrivacyRuleClass{&tg.InputPrivacyValueAllowAll{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := &tg.AccountSetPrivacyRequest{Key: &tg.InputPrivacyKeyProfilePhoto{}, Rules: tt.rules}
			body := encodePrivacyRequest(t, request)
			_, err := (&handlers{}).handleSetPrivacy(&mtproto.Request{
				Ctx:    context.Background(),
				UserID: 1,
				Buf:    body,
			})
			if !errors.Is(err, errPrivacyKeyInvalid) {
				t.Fatalf("account.setPrivacy error = %v, want %v", err, errPrivacyKeyInvalid)
			}
		})
	}
}

func TestPrivacyMethodsRejectUnknownOrMissingKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		methodID uint32
		get      bool
		unknown  bool
		wantErr  error
	}{
		{name: "get unknown", methodID: tg.AccountGetPrivacyRequestTypeID, get: true, unknown: true, wantErr: errPrivacyKeyInvalid},
		{name: "set unknown", methodID: tg.AccountSetPrivacyRequestTypeID, unknown: true, wantErr: errPrivacyKeyInvalid},
		{name: "get missing", methodID: tg.AccountGetPrivacyRequestTypeID, get: true, wantErr: errPrivacyKeyInvalid},
		{name: "set missing", methodID: tg.AccountSetPrivacyRequestTypeID, wantErr: errPrivacyKeyInvalid},
	}
	h := testHandlers(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &bin.Buffer{}
			body.PutID(tt.methodID)
			if tt.unknown {
				body.PutID(0xdeadbeef)
			}
			request := &mtproto.Request{Ctx: context.Background(), UserID: 1, Buf: body}
			var err error
			if tt.get {
				_, err = h.handleGetPrivacy(request)
			} else {
				_, err = h.handleSetPrivacy(request)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("privacy error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestSetPrivacyUnknownRuleConstructorReturnsMethodNotImplemented(t *testing.T) {
	t.Parallel()
	body := &bin.Buffer{}
	body.PutID(tg.AccountSetPrivacyRequestTypeID)
	body.PutID(tg.InputPrivacyKeyStatusTimestampTypeID)
	body.PutVectorHeader(1)
	body.PutID(0xdeadbeef)

	_, err := testHandlers(nil).handleSetPrivacy(&mtproto.Request{
		Ctx:    context.Background(),
		UserID: 1,
		Buf:    body,
	})
	if errors.Is(err, errPrivacyKeyInvalid) {
		t.Fatalf("account.setPrivacy error = %v, want METHOD_NOT_IMPL for an unknown rule", err)
	}
	if !errors.Is(err, errMethodNotImpl) {
		t.Fatalf("account.setPrivacy error = %v, want %v", err, errMethodNotImpl)
	}
}

func TestSetPrivacyRejectsReadOnlyKeyBeforeDecodingRules(t *testing.T) {
	t.Parallel()
	body := &bin.Buffer{}
	body.PutID(tg.AccountSetPrivacyRequestTypeID)
	body.PutID(tg.InputPrivacyKeyProfilePhotoTypeID)
	body.PutVectorHeader(1)
	body.PutID(0xdeadbeef)

	_, err := testHandlers(nil).handleSetPrivacy(&mtproto.Request{
		Ctx:    context.Background(),
		UserID: 1,
		Buf:    body,
	})
	if !errors.Is(err, errPrivacyKeyInvalid) {
		t.Fatalf("account.setPrivacy with read-only key and unknown rule = %v, want %v", err, errPrivacyKeyInvalid)
	}
}

func TestPrivacyKeyDefinitionsHaveExactlyOneMode(t *testing.T) {
	t.Parallel()
	for key, definition := range privacyKeyDefinitions {
		if definition.settable == (definition.answer != 0) {
			t.Errorf("privacy key %#x has settable=%t and answer=%d; want exactly one mode", key, definition.settable, definition.answer)
		}
	}
}

func TestPrivacyKeyDefinitionRejectsNilKeys(t *testing.T) {
	t.Parallel()
	var typedNil *tg.InputPrivacyKeyPhoneNumber
	for _, key := range []tg.InputPrivacyKeyClass{nil, typedNil} {
		if _, ok := privacyKeyDefinitionFor(key); ok {
			t.Errorf("privacy key definition for %#v unexpectedly exists", key)
		}
	}
}

func readOnlyPrivacyKeyCases() []privacyKeyCase {
	return []privacyKeyCase{
		{name: "phone number", key: &tg.InputPrivacyKeyPhoneNumber{}, wantRule: "disallow all"},
		{name: "added by phone", key: &tg.InputPrivacyKeyAddedByPhone{}, wantRule: "allow all"},
		{name: "profile photo", key: &tg.InputPrivacyKeyProfilePhoto{}, wantRule: "allow all"},
		{name: "about", key: &tg.InputPrivacyKeyAbout{}, wantRule: "allow all"},
		{name: "forwards", key: &tg.InputPrivacyKeyForwards{}, wantRule: "allow all"},
		{name: "chat invite", key: &tg.InputPrivacyKeyChatInvite{}, wantRule: "allow all"},
		{name: "phone call", key: &tg.InputPrivacyKeyPhoneCall{}, wantRule: "allow all"},
		{name: "phone p2p", key: &tg.InputPrivacyKeyPhoneP2P{}, wantRule: "allow all"},
		{name: "voice messages", key: &tg.InputPrivacyKeyVoiceMessages{}, wantRule: "allow all"},
		{name: "birthday", key: &tg.InputPrivacyKeyBirthday{}, wantRule: "allow all"},
		{name: "star gifts auto save", key: &tg.InputPrivacyKeyStarGiftsAutoSave{}, wantRule: "allow all"},
		{name: "no paid messages", key: &tg.InputPrivacyKeyNoPaidMessages{}, wantRule: "allow all"},
		{name: "saved music", key: &tg.InputPrivacyKeySavedMusic{}, wantRule: "allow all"},
	}
}

func TestLastSeenPrivacyKeyRemainsSettable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openPrivacyStore(t)
	owner, err := s.CreateUser(ctx, "+15551740001")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	h := testHandlers(s)

	response, err := setPrivacyForTest(t, h, owner.ID, &tg.InputPrivacyKeyStatusTimestamp{}, []tg.InputPrivacyRuleClass{
		&tg.InputPrivacyValueDisallowAll{},
	})
	if err != nil {
		t.Fatalf("account.setPrivacy statusTimestamp: %v", err)
	}
	assertPrivacyRulesContain(t, response, "disallow all")

	response, err = getPrivacyForTest(t, h, owner.ID, &tg.InputPrivacyKeyStatusTimestamp{})
	if err != nil {
		t.Fatalf("account.getPrivacy statusTimestamp: %v", err)
	}
	assertPrivacyRulesContain(t, response, "disallow all")
}

func TestPhoneNumberPrivacyAnswerMatchesPeerSerialization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openPrivacyStore(t)
	target, err := s.CreateUser(ctx, "+15551740002")
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	viewer, err := s.CreateUser(ctx, "+15551740003")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	h := testHandlers(s)

	self := h.userToTL(target, target.ID, true, store.Contact{}, store.LastSeenVisibility{Level: store.LastSeenAccessExact})
	if self.Phone != "15551740002" {
		t.Fatalf("userToTL self phone = %q, want normalized target phone", self.Phone)
	}

	privacy, err := getPrivacyForTest(t, h, target.ID, &tg.InputPrivacyKeyPhoneNumber{})
	if err != nil {
		t.Fatalf("account.getPrivacy phoneNumber: %v", err)
	}
	assertPrivacyRulesContain(t, privacy, "disallow all")

	peer := h.userToTL(target, viewer.ID, false, store.Contact{}, store.LastSeenVisibility{Level: store.LastSeenAccessExact})
	if peer.Phone != "" {
		t.Errorf("userToTL peer phone = %q, want empty", peer.Phone)
	}

	response, err := getFullUserForPrivacyTest(t, h, viewer.ID, InputUser(viewer.ID, target.ID))
	if err != nil {
		t.Fatalf("users.getFullUser: %v", err)
	}
	if len(response.Users) != 1 {
		t.Fatalf("users.getFullUser users = %d, want target only", len(response.Users))
	}
	user, ok := response.Users[0].(*tg.User)
	if !ok || user.ID != target.ID {
		t.Fatalf("users.getFullUser target = %T/%v, want user %d", response.Users[0], response.Users[0], target.ID)
	}
	if user.Phone != "" {
		t.Errorf("users.getFullUser peer phone = %q, want empty", user.Phone)
	}
}

func getPrivacyForTest(t *testing.T, h *handlers, userID int64, key tg.InputPrivacyKeyClass) (*tg.AccountPrivacyRules, error) {
	t.Helper()
	body := encodePrivacyRequest(t, &tg.AccountGetPrivacyRequest{Key: key})
	result, err := h.handleGetPrivacy(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: body})
	if err != nil {
		return nil, err
	}
	response, ok := result.(*tg.AccountPrivacyRules)
	if !ok {
		t.Fatalf("account.getPrivacy result = %T, want *tg.AccountPrivacyRules", result)
	}
	return response, nil
}

func setPrivacyForTest(t *testing.T, h *handlers, userID int64, key tg.InputPrivacyKeyClass, rules []tg.InputPrivacyRuleClass) (*tg.AccountPrivacyRules, error) {
	t.Helper()
	body := encodePrivacyRequest(t, &tg.AccountSetPrivacyRequest{Key: key, Rules: rules})
	result, err := h.handleSetPrivacy(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: body})
	if err != nil {
		return nil, err
	}
	response, ok := result.(*tg.AccountPrivacyRules)
	if !ok {
		t.Fatalf("account.setPrivacy result = %T, want *tg.AccountPrivacyRules", result)
	}
	return response, nil
}

func getFullUserForPrivacyTest(t *testing.T, h *handlers, userID int64, target tg.InputUserClass) (*tg.UsersUserFull, error) {
	t.Helper()
	body := encodePrivacyRequest(t, &tg.UsersGetFullUserRequest{ID: target})
	result, err := h.handleGetFullUser(&mtproto.Request{Ctx: context.Background(), UserID: userID, Buf: body})
	if err != nil {
		return nil, err
	}
	response, ok := result.(*tg.UsersUserFull)
	if !ok {
		t.Fatalf("users.getFullUser result = %T, want *tg.UsersUserFull", result)
	}
	return response, nil
}

func encodePrivacyRequest(t *testing.T, request bin.Encoder) *bin.Buffer {
	t.Helper()
	body := &bin.Buffer{}
	if err := request.Encode(body); err != nil {
		t.Fatalf("encode request: %v", err)
	}
	return body
}

func assertPrivacyRulesContain(t *testing.T, response *tg.AccountPrivacyRules, want string) {
	t.Helper()
	if len(response.Rules) != 1 {
		t.Fatalf("privacy rules = %d, want one", len(response.Rules))
	}
	switch want {
	case "allow all":
		if _, ok := response.Rules[0].(*tg.PrivacyValueAllowAll); !ok {
			t.Fatalf("privacy rule = %T, want PrivacyValueAllowAll", response.Rules[0])
		}
	case "disallow all":
		if _, ok := response.Rules[0].(*tg.PrivacyValueDisallowAll); !ok {
			t.Fatalf("privacy rule = %T, want PrivacyValueDisallowAll", response.Rules[0])
		}
	default:
		t.Fatalf("test has unexpected rule %q", want)
	}
}

func openPrivacyStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open privacy store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close privacy store: %v", err)
		}
	})
	return s
}
