package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"
)

// testSmokePFSSignInSendReceive proves a gotd client with perfect forward
// secrecy signs in, sends and receives. Its requests run over a temporary key
// bound to its permanent key, a message sent by a second session arrives by push
// on the PFS connection, and the same message comes from updates.getDifference.
func testSmokePFSSignInSendReceive(t *testing.T) {
	t.Helper()
	f := newSmokeFixture(t)
	const phone = "+15551046020"
	seedSmokeUsers(t, f, phone)
	ctx, cancel := context.WithTimeout(f.ctx, 120*time.Second)
	defer cancel()

	pushes := make(chan string, 16)
	pfs := f.pfsClient(&session.StorageMemory{}, telegram.UpdateHandlerFunc(func(_ context.Context, u tg.UpdatesClass) error {
		for _, text := range smokePushedTexts(u) {
			select {
			case pushes <- text:
			default:
			}
		}
		return nil
	}))
	pfsReady := make(chan struct{})
	pfsDone := make(chan error, 1)
	var pfsUserID int64
	go func() {
		pfsDone <- pfs.Run(ctx, func(ctx context.Context) error {
			if err := pfs.Auth().IfNecessary(ctx, f.smokeFlow(phone)); err != nil {
				return fmt.Errorf("pfs sign in: %w", err)
			}
			self, err := pfs.Self(ctx)
			if err != nil {
				return fmt.Errorf("pfs self: %w", err)
			}
			pfsUserID = self.ID
			if err := f.requireBoundTemporaryKey(ctx, pfsUserID); err != nil {
				return err
			}
			if _, err := pfs.API().MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
				Peer: &tg.InputPeerSelf{}, Message: "pfs-saved", RandomID: 1046020,
			}); err != nil {
				return fmt.Errorf("pfs send: %w", err)
			}
			state, err := pfs.API().UpdatesGetState(ctx)
			if err != nil {
				return fmt.Errorf("pfs get state: %w", err)
			}
			close(pfsReady)
			if err := waitForSmokePushedText(ctx, pushes, "pfs-from-b"); err != nil {
				return err
			}
			diff, err := pfs.API().UpdatesGetDifference(ctx, &tg.UpdatesGetDifferenceRequest{Pts: state.Pts, Date: state.Date, Qts: state.Qts})
			if err != nil {
				return fmt.Errorf("pfs get difference: %w", err)
			}
			if !smokeDifferenceHasText(diff, "pfs-from-b") {
				return fmt.Errorf("pfs getDifference = %T, want the message pushed to the PFS connection", diff)
			}
			auths, err := pfs.API().AccountGetAuthorizations(ctx)
			if err != nil {
				return fmt.Errorf("pfs get authorizations: %w", err)
			}
			if len(auths.Authorizations) != 2 {
				return fmt.Errorf("authorizations = %d, want one entry per permanent key (2)", len(auths.Authorizations))
			}
			return nil
		})
	}()

	select {
	case <-pfsReady:
	case err := <-pfsDone:
		t.Fatalf("pfs client ended before sending: %v", err)
	case <-ctx.Done():
		t.Fatalf("pfs client did not sign in: %v", ctx.Err())
	}

	other := f.savedSessionClient(&session.StorageMemory{})
	if err := other.Run(ctx, func(ctx context.Context) error {
		if err := other.Auth().IfNecessary(ctx, f.smokeFlow(phone)); err != nil {
			return fmt.Errorf("second session sign in: %w", err)
		}
		if _, err := other.API().MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
			Peer: &tg.InputPeerSelf{}, Message: "pfs-from-b", RandomID: 1046021,
		}); err != nil {
			return fmt.Errorf("second session send: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("second session: %v", err)
	}

	if err := <-pfsDone; err != nil {
		t.Fatalf("pfs client: %v", err)
	}
}

// smokeFlow returns the username sign-in flow used by the smoke clients.
func (f *smokeFixture) smokeFlow(phone string) auth.Flow {
	username := smokeAuthHandle(f, phone)
	return auth.NewFlow(
		auth.Constant(username, smokeUsernamePassword, auth.CodeAuthenticatorFunc(func(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
			return f.codes.wait(ctx, username)
		})),
		auth.SendCodeOptions{},
	)
}

// pfsClient is a gotd client that negotiates perfect forward secrecy.
func (f *smokeFixture) pfsClient(sess *session.StorageMemory, handler telegram.UpdateHandler) *telegram.Client {
	return telegram.NewClient(1, "hash", telegram.Options{
		DC:             f.dcID,
		DCList:         dcs.List{Options: []tg.DCOption{{ID: f.dcID, IPAddress: "127.0.0.1", Port: f.port}}},
		PublicKeys:     []telegram.PublicKey{{RSA: &f.key.PublicKey}},
		Resolver:       dcs.Plain(dcs.PlainOptions{}),
		SessionStorage: sess,
		EnablePFS:      true,
		UpdateHandler:  handler,
	})
}

// requireBoundTemporaryKey checks that the PFS connection signed in over a
// temporary key bound to one of userID's permanent keys.
func (f *smokeFixture) requireBoundTemporaryKey(ctx context.Context, userID int64) (err error) {
	conn, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		return fmt.Errorf("connect to store: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(ctx); closeErr != nil && err == nil {
			err = fmt.Errorf("close store connection: %w", closeErr)
		}
	}()
	var bound int
	if err := conn.QueryRow(ctx, `
		SELECT count(*)
		FROM temporary_auth_keys t
		JOIN auth_keys a ON a.id = t.permanent_auth_key_id
		WHERE a.user_id = $1`, userID).Scan(&bound); err != nil {
		return fmt.Errorf("count bound temporary keys: %w", err)
	}
	if bound < 1 {
		return errors.New("pfs sign in left no temporary key bound to the permanent key")
	}
	return nil
}

func waitForSmokePushedText(ctx context.Context, pushes <-chan string, want string) error {
	for {
		select {
		case text := <-pushes:
			if text == want {
				return nil
			}
		case <-ctx.Done():
			return fmt.Errorf("waiting for pushed %q: %w", want, ctx.Err())
		}
	}
}

// smokePushedTexts returns the message texts carried by an update push.
func smokePushedTexts(u tg.UpdatesClass) []string {
	var texts []string
	add := func(update tg.UpdateClass) {
		if msg, ok := update.(*tg.UpdateNewMessage); ok {
			if m, ok := msg.Message.(*tg.Message); ok {
				texts = append(texts, m.Message)
			}
		}
	}
	switch u := u.(type) {
	case *tg.Updates:
		for _, update := range u.Updates {
			add(update)
		}
	case *tg.UpdateShort:
		add(u.Update)
	case *tg.UpdateShortMessage:
		texts = append(texts, u.Message)
	}
	return texts
}

func smokeDifferenceHasText(diff tg.UpdatesDifferenceClass, want string) bool {
	difference, ok := diff.(*tg.UpdatesDifference)
	if !ok {
		return false
	}
	for _, msg := range difference.NewMessages {
		if m, ok := msg.(*tg.Message); ok && m.Message == want {
			return true
		}
	}
	return false
}
