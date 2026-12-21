package botapi

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestDeletedBotConversationPartner(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn := pgtest.DSN(t)
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	bot, token, err := s.CreateBot(ctx, "pending_bot", "Updates")
	if err != nil {
		t.Fatal(err)
	}
	user, err := s.CreateUsernameUser(ctx, "formeruser", "Alice", "Smith")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimUsername(ctx, user.ID, "formeruser"); err != nil {
		t.Fatal(err)
	}
	msg, _, pts, _, err := s.SendMessage(ctx, user.ID, bot.ID, "/start", 1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	if _, err := conn.Exec(ctx, "UPDATE users SET deleted_at = now() WHERE id = $1", user.ID); err != nil {
		t.Fatal(err)
	}

	handler := NewHandler(s, slog.New(slog.DiscardHandler), store.RateLimitConfig{})
	request := func(method string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/bot"+token+"/"+method, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	updates := request("getUpdates")
	var body getUpdatesResponse
	if err := json.Unmarshal(updates.Body.Bytes(), &body); err != nil || !body.OK || len(body.Result) != 1 {
		t.Fatalf("getUpdates: %s, %v", updates.Body, err)
	}
	update := body.Result[0]
	if update.UpdateID != int64(pts) || update.Message.MessageID != msg.PeerLocalID || update.Message.Text != "/start" {
		t.Errorf("pending update = %+v", update)
	}
	if update.Message.From != (botAPIUpdateUser{ID: user.ID}) || update.Message.Chat != (botAPIUpdateChat{ID: user.ID, Type: "private"}) {
		t.Errorf("deleted sender leaked into pending update: %+v", update.Message)
	}
	if offset, err := s.BotUpdateOffset(ctx, bot.ID, token); err != nil || offset != update.UpdateID {
		t.Errorf("bot offset = %d, %v, want %d", offset, err, update.UpdateID)
	}
	reply := request(fmt.Sprintf("sendMessage?chat_id=%d&text=reply", user.ID))
	if reply.Code != http.StatusForbidden || reply.Body.String() != forbiddenBody {
		t.Errorf("reply to deleted user = %d %s", reply.Code, reply.Body)
	}
	if _, err := conn.Exec(ctx, "UPDATE users SET deleted_at = now() WHERE id = $1", bot.ID); err != nil {
		t.Fatal(err)
	}
	if profile := request("getMe"); profile.Code != http.StatusUnauthorized {
		t.Errorf("deleted bot profile = %d %s", profile.Code, profile.Body)
	}
}
