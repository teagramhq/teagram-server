package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"
)

func testSmokeDeletedUser(t *testing.T) {
	t.Helper()
	f := newSmokeFixture(t)
	const viewer, peer = "+15551509301", "+15551509302"
	seedSmokeUsers(t, f, viewer, peer)
	a := newSmokeClient(t, f, "viewer", viewer)
	b, ok, err := usernameUserByIdentity(f.ctx, f.store, peer)
	if err != nil || !ok {
		t.Fatalf("peer: %v, %v", ok, err)
	}
	if _, _, _, _, err := f.store.SendMessage(f.ctx, b.ID, a.id, "before", 19, 0, 0); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(f.ctx, f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if _, err := conn.Exec(f.ctx, "UPDATE users SET deleted_at=now() WHERE id=$1", b.ID); err != nil {
		t.Fatal(err)
	}
	history, err := getSmokeHistory(a, f.ctx, peerUser(a.id, b.ID))
	if err != nil {
		t.Fatal(err)
	}
	if len(history.Messages) != 1 {
		t.Fatalf("history length = %d", len(history.Messages))
	}
	if msg, ok := history.Messages[0].(*tg.Message); !ok || msg.Message != "before" {
		t.Fatalf("history = %v", history.Messages)
	}
	check := func(users []tg.UserClass) error {
		for _, entry := range users {
			if u, ok := entry.(*tg.User); ok && u.ID == b.ID {
				if !u.Deleted || u.FirstName != "" || u.LastName != "" || u.Username != "" || u.Phone != "" || u.Status != nil || u.Photo != nil {
					return fmt.Errorf("unredacted user %+v", u)
				}
				return nil
			}
		}
		return fmt.Errorf("missing deleted user %d", b.ID)
	}
	if err := check(history.Users); err != nil {
		t.Fatal(err)
	}
	if err := a.call(f.ctx, func(ctx context.Context, api *tg.Client) error {
		users, err := api.UsersGetUsers(ctx, []tg.InputUserClass{inputUser(a.id, b.ID)})
		if err != nil {
			return err
		}
		if err := check(users); err != nil {
			return err
		}
		_, err = api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: peerUser(a.id, b.ID), Message: "after", RandomID: 20})
		if err == nil {
			return errors.New("message to deleted user succeeded")
		}
		if !isRPCMessage(err, "PEER_ID_INVALID") {
			return fmt.Errorf("send to deleted user: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	client := newUsernameClient(f.port, f.key, f.dcID, nil)
	if err := client.Run(f.ctx, func(ctx context.Context) error {
		for _, handle := range []string{"unknownmember", smokeUsernameForPhone(peer)} {
			hash, err := sendCodeUsername(ctx, client.API(), handle)
			if err != nil {
				return err
			}
			resp, err := signInUsername(ctx, client.API(), handle, hash, "")
			if err != nil {
				return fmt.Errorf("sign in %s: %w", handle, err)
			}
			if _, ok := resp.(*tg.AuthAuthorizationSignUpRequired); !ok {
				return fmt.Errorf("sign in %s: %T", handle, resp)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
