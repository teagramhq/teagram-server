package store_test

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestSetCodeByHashAndPhoneGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	q := store.QueriesForTest(s)
	for i, tc := range []struct {
		name, current, next                      string
		wrongPhone, wrongHash, expired, consumed bool
		attempts                                 int
		want                                     int64
	}{
		{name: "replace", current: "12345", next: "abc", want: 1},
		{name: "non-digits", current: "abcde", next: "abc"},
		{name: "short", current: "1234", next: "abc"},
		{name: "long", current: "123456", next: "abc"},
		{name: "trailing newline", current: "12345\n", next: "abc"},
		{name: "non-ASCII", current: "１２３４５", next: "abc"},
		{name: "numeric replacement", current: "12345", next: "54321"},
		{name: "different phone case", current: "12345", next: "abc", wrongPhone: true},
		{name: "different hash case", current: "12345", next: "abc", wrongHash: true},
		{name: "expired", current: "12345", next: "abc", expired: true},
		{name: "consumed", current: "12345", next: "abc", consumed: true},
		{name: "attempt limit", current: "12345", next: "abc", attempts: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hash := fmt.Sprintf("Hash%d", i)
			expires := time.Now().Add(time.Hour)
			if tc.expired {
				expires = time.Now().Add(-time.Hour)
			}
			var consumed any
			if tc.consumed {
				consumed = time.Now()
			}
			if err := store.ExecStoreSQLForTest(ctx, s, `
    INSERT INTO phone_codes (id, phone, code_hash, code, expires_at, consumed_at, attempts)
    VALUES ($1, 'abc', $2, $3, $4, $5, $6)
   `, i+1, hash, tc.current, expires, consumed, tc.attempts); err != nil {
				t.Fatal(err)
			}
			arg := db.SetCodeByHashAndPhoneParams{CodeHash: hash, Phone: "abc", Code: tc.next}
			if tc.wrongPhone {
				arg.Phone = "Abc"
			}
			if tc.wrongHash {
				arg.CodeHash = fmt.Sprintf("hash%d", i)
			}
			if n, err := q.SetCodeByHashAndPhone(ctx, arg); err != nil || n != tc.want {
				t.Fatalf("updated %d rows, want %d: %v", n, tc.want, err)
			}
			want := tc.current
			if tc.want == 1 {
				want = tc.next
				arg.Code = "second"
				if n, err := q.SetCodeByHashAndPhone(ctx, arg); err != nil || n != 0 {
					t.Fatalf("second write updated %d rows: %v", n, err)
				}
			}
			row, err := q.GetCodeByHash(ctx, hash)
			if err != nil || row.Code != want {
				t.Fatalf("stored code = %q, want %q: %v", row.Code, want, err)
			}
		})
	}
}

func TestLastSeenPrivacyFlags(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	owner := mustUser(t, s, "+15551100100").ID
	allowed := mustUser(t, s, "+15551100101").ID
	blocked := mustUser(t, s, "+15551100102").ID
	denied := mustUser(t, s, "+15551100103").ID
	hidden := mustUser(t, s, "+15551100104").ID
	if _, err := s.AddContact(ctx, owner, allowed); err != nil {
		t.Fatal(err)
	}
	mustBlock(t, s, owner, blocked)
	mustBlock(t, s, hidden, owner)
	if err := s.SetLastSeenPrivacy(ctx, owner, store.LastSeenPrivacyRule{
		BaseRule:          "contacts",
		AllowedUserIDs:    []int64{allowed, blocked},
		DisallowedUserIDs: []int64{denied, hidden},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := store.QueriesForTest(s).EvaluateLastSeenPrivacy(ctx, db.EvaluateLastSeenPrivacyParams{
		OwnerID: owner, ViewerIds: []int64{allowed, blocked, denied, hidden, -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]db.EvaluateLastSeenPrivacyRow{
		allowed: {ViewerID: allowed, OwnerBaseRule: "contacts", OwnerAllowed: true, OwnerContact: true},
		blocked: {ViewerID: blocked, OwnerBaseRule: "contacts", OwnerAllowed: true, OwnerBlocked: true},
		denied:  {ViewerID: denied, OwnerBaseRule: "contacts", OwnerDisallowed: true},
		hidden:  {ViewerID: hidden, OwnerBaseRule: "contacts", OwnerDisallowed: true, ViewerHidesFromOwner: true},
	}
	for _, row := range rows {
		if expected, ok := want[row.ViewerID]; !ok || row != expected {
			t.Errorf("privacy flags = %+v, want %+v", row, expected)
		}
		delete(want, row.ViewerID)
	}
	if len(want) != 0 {
		t.Fatalf("missing viewers: %v", want)
	}
}

func TestEntitledUserIDsChannelBansAndOrder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	owner := mustUser(t, s, "+15551100201").ID
	viewer := mustUser(t, s, "+15551100202").ID
	stranger := mustUser(t, s, "+15551100203").ID
	ch, _, err := store.SeedChannelWithMember(ctx, s, owner, viewer)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want ...int64) {
		t.Helper()
		got, err := s.EntitledUserIDs(ctx, viewer, []int64{stranger, owner, viewer, owner})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("entitled = %v, want %v: %v", got, want, err)
		}
	}
	check(owner, viewer, owner)
	for _, id := range []int64{viewer, owner} {
		until := time.Now().Add(time.Hour)
		if err := store.SetChannelBan(ctx, s, ch.ID, id, &until); err != nil {
			t.Fatal(err)
		}
		check(viewer)
		until = time.Now().Add(-time.Hour)
		if err := store.SetChannelBan(ctx, s, ch.ID, id, &until); err != nil {
			t.Fatal(err)
		}
		check(owner, viewer, owner)
	}
}

func TestEntitledUserIDsDeletedChannelCreator(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	creator := mustUser(t, s, "+15551100211")
	member := mustUser(t, s, "+15551100212")
	if _, _, err := store.SeedChannelWithMember(ctx, s, creator.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	check := func(want ...int64) {
		t.Helper()
		got, err := s.EntitledUserIDs(ctx, creator.ID, []int64{member.ID})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("entitled = %v, want %v: %v", got, want, err)
		}
	}
	check(member.ID)
	tombstoneUser(t, s, creator.ID)
	check()
}

func TestLogoutReturnsPreviousOwnerOnlyOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	owner := mustUser(t, s, "+15551100301").ID
	saveBoundAuthKey(t, ctx, s, 71, owner)
	saveBoundAuthKey(t, ctx, s, 72, owner)
	for _, want := range []int64{owner, 0} {
		if got, found, err := s.LogOutAuthKey(ctx, 71); err != nil || !found || got != want {
			t.Fatalf("logout = %d, found %t, want %d: %v", got, found, want, err)
		}
		requireAuthKey(t, ctx, s, 71, true, 0, 0)
		requireAuthKey(t, ctx, s, 72, true, owner, 0)
	}
	if _, found, err := s.LogOutAuthKey(ctx, 73); err != nil || found {
		t.Fatalf("missing key found = %t: %v", found, err)
	}
}

func TestFileForDownloadRechecksCustomEmojiSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn := pgtest.DSN(t)
	s := openStore(t, dsn)
	owner := mustUser(t, s, "+15551100401").ID
	viewer := mustUser(t, s, "+15551100402").ID
	file := storedFile(t, s, owner)
	exec := func(query string, args ...any) {
		t.Helper()
		if err := store.ExecStoreSQLForTest(ctx, s, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count, is_live)
		VALUES (71, 72, $1, 'Emoji', 'test_emoji', 'emojis', 1, false)`, owner)
	exec(`INSERT INTO user_created_sticker_set_items (set_id, "position", file_id, emoji, format, width, height)
		VALUES (71, 0, $1, '😀', 'WEBP', 100, 100)`, file.ID)
	msg, _, _, _, err := s.SendMessage(ctx, owner, viewer, "x", 77, 0, 0) //nolint:dogsled // Only the message copy IDs are needed.
	if err != nil {
		t.Fatal(err)
	}
	entities, err := store.EncodeMessageEntities([]store.PollDescriptionEntity{{Type: store.PollDescriptionEntityCustomEmoji, Length: 1, Argument: file.ID}})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE messages SET entities = $1 WHERE owner_id = $2 AND local_id = $3`, entities, viewer, msg.PeerLocalID)
	check := func(user int64, want error) {
		t.Helper()
		_, err := store.QueriesForTest(s).FileForDownload(ctx, db.FileForDownloadParams{ID: file.ID, AccessHash: file.AccessHash, OwnerID: user})
		if !errors.Is(err, want) {
			t.Fatalf("download by %d: %v, want %v", user, err, want)
		}
	}
	check(owner, pgx.ErrNoRows)
	check(viewer, nil)
	for _, action := range []string{"takedown", "restore"} {
		exec(`INSERT INTO admin_sticker_set_events(action, set_id, set_title, set_short_name, reason, session_fingerprint) VALUES ($1, 71, 'Emoji', 'test_emoji', 'test', $2)`, action, make([]byte, 32))
		if action == "takedown" {
			check(viewer, pgx.ErrNoRows)
		} else {
			check(viewer, nil)
		}
	}
	if err := store.SetMessageDeleted(ctx, s, viewer, msg.PeerLocalID); err != nil {
		t.Fatal(err)
	}
	check(viewer, pgx.ErrNoRows)

	exec(`INSERT INTO channels (id, title, creator_id) VALUES (81, 'Emoji', $1)`, owner)
	exec(`INSERT INTO channel_state (channel_id) VALUES (81)`)
	exec(`INSERT INTO channel_participants (channel_id, user_id) VALUES (81, $1)`, viewer)
	exec(`INSERT INTO channel_messages (channel_id, local_id, from_id, message) VALUES (81, 1, $1, 'poll')`, owner)
	exec(`INSERT INTO polls (id, creator_id, source_local_id, question, description_entities) VALUES (91, $1, 1, $2, $3)`, owner, []byte("q"), entities)
	exec(`INSERT INTO poll_message_copies (owner_id, local_id, poll_id) VALUES ($1, $2, 91)`, owner, msg.LocalID)
	exec(`INSERT INTO channel_poll_messages (channel_id, local_id, poll_id) VALUES (81, 1, 91)`)
	check(owner, nil)
	check(viewer, nil)
	// The description still indexes the emoji, but each copy can lose access.
	exec(`UPDATE poll_message_copies SET custom_emoji_document_ids = $1 WHERE poll_id = 91`, []string{})
	exec(`UPDATE channel_poll_messages SET custom_emoji_document_ids = $1 WHERE poll_id = 91`, []string{})
	check(owner, pgx.ErrNoRows)
	check(viewer, pgx.ErrNoRows)
	if store.StoreIsSQLiteForTest(s) {
		// Replay the poll reference backfill on open, as on a legacy upgrade.
		// The description still contains the emoji after both copies cleared it.
		exec(`UPDATE _sqlite_custom_emoji_reference_backfill
			SET last_scope_id = NULL, last_local_id = NULL, high_scope_id = NULL, high_local_id = NULL, complete = 0
			WHERE source_kind IN (2, 3)`)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = openStore(t, dsn)
		check(owner, pgx.ErrNoRows)
		check(viewer, pgx.ErrNoRows)
	}
	formattedEntities := fmt.Sprintf(
		`{ "entities" : [ { "argument" : %d, "length" : 1, "offset" : 0, "type" : 18 } ], "version" : 1 }`,
		file.ID,
	)
	exec(`UPDATE polls SET description_entities = $1 WHERE id = 91`, formattedEntities)
	check(owner, pgx.ErrNoRows)
	check(viewer, pgx.ErrNoRows)

	exec(`UPDATE polls SET description_entities = $1 WHERE id = 91`, `{"version":1,"entities":[]}`)
	copyIDs := []string{strconv.FormatInt(file.ID, 10)}
	exec(`UPDATE poll_message_copies SET custom_emoji_document_ids = $1 WHERE poll_id = 91`, copyIDs)
	exec(`UPDATE channel_poll_messages SET custom_emoji_document_ids = $1 WHERE poll_id = 91`, copyIDs)
	check(owner, nil)
	check(viewer, nil)

	exec(`UPDATE polls SET description_entities = $1 WHERE id = 91`, entities)
	check(owner, nil)
	check(viewer, nil)
	// A populated copy must match the complete ID, even when the reference
	// index still points to this poll's original description.
	exec(`UPDATE channel_poll_messages SET custom_emoji_document_ids = $1 WHERE poll_id = 91`, []string{strconv.FormatInt(file.ID, 10) + "3"})
	check(viewer, pgx.ErrNoRows)
	exec(`UPDATE channel_poll_messages SET custom_emoji_document_ids = $1 WHERE poll_id = 91`, []string{strconv.FormatInt(file.ID, 10)})
	check(viewer, nil)
	exec(`UPDATE channel_participants SET available_min_id = 1 WHERE channel_id = 81`)
	check(viewer, pgx.ErrNoRows)
	exec(`UPDATE channel_participants SET available_min_id = 0, banned_until = $1 WHERE channel_id = 81`, time.Now().Add(time.Hour))
	check(viewer, pgx.ErrNoRows)
	exec(`UPDATE channel_participants SET banned_until = NULL WHERE channel_id = 81`)
	check(viewer, nil)
	exec(`UPDATE channels SET deleted_at = $1 WHERE id = 81`, time.Now())
	check(viewer, pgx.ErrNoRows)
}
