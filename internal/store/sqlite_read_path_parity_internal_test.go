package store

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

// readPathBase is a fixed instant just before a UTC midnight, far enough in the
// past that nothing seeded from it depends on the clock of either database.
var readPathBase = time.Date(2025, 3, 10, 23, 59, 0, 0, time.UTC)

// assertReadPathParity seeds the same fixture into both dialects, reads it back
// and requires identical results. It returns the Postgres result so a caller can
// also pin what the fixture is expected to produce.
func assertReadPathParity[T any](t *testing.T, read func(context.Context, *testing.T, *Store) T) T {
	t.Helper()
	pgtest.SkipSQLiteParity(t)
	ctx, postgres, sqliteStore, _, _ := openStage8ParityPair(t)
	want := read(ctx, t, postgres)
	got := read(ctx, t, sqliteStore)
	wantValue, gotValue := reflect.ValueOf(want), reflect.ValueOf(got)
	if wantValue.Kind() != reflect.Map {
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SQLite result differs from Postgres\nSQLite:   %+v\nPostgres: %+v", got, want)
		}
		return want
	}
	for _, key := range wantValue.MapKeys() {
		gotEntry := gotValue.MapIndex(key)
		if !gotEntry.IsValid() {
			t.Errorf("SQLite has no result %v", key)
			continue
		}
		if !reflect.DeepEqual(gotEntry.Interface(), wantValue.MapIndex(key).Interface()) {
			t.Errorf("%v differs\nSQLite:   %+v\nPostgres: %+v", key, gotEntry.Interface(), wantValue.MapIndex(key).Interface())
		}
	}
	if gotValue.Len() != wantValue.Len() {
		t.Errorf("SQLite has %d results, Postgres has %d", gotValue.Len(), wantValue.Len())
	}
	return want
}

func readPathExec(ctx context.Context, t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.pool.Exec(ctx, query, args...); err != nil {
		t.Fatalf("seed %q: %v", query, err)
	}
}

func readPathUsers(ctx context.Context, t *testing.T, s *Store, n int) []int64 {
	t.Helper()
	ids := make([]int64, n)
	for i := range ids {
		user, err := s.CreateUser(ctx, "+1555880"+strconv.Itoa(1000+i))
		if err != nil {
			t.Fatalf("create user %d: %v", i, err)
		}
		ids[i] = user.ID
		readPathExec(ctx, t, s, `UPDATE users SET created_at = $1 WHERE id = $2`, readPathBase, user.ID)
	}
	return ids
}

type readPathMessage struct {
	owner, localID int64
	peerType       PeerType
	peerID         int64
	date           time.Time
	fileID         int64
	actionType     int16
	deleted        bool
	expired        bool
}

func insertReadPathMessage(ctx context.Context, t *testing.T, s *Store, m readPathMessage) {
	t.Helper()
	if m.date.IsZero() {
		m.date = readPathBase.Add(time.Duration(m.localID) * time.Second)
	}
	if err := s.q.InsertMessage(ctx, db.InsertMessageParams{
		OwnerID: m.owner, LocalID: m.localID, PeerType: int16(m.peerType), PeerID: m.peerID,
		FromID: m.owner, Message: fmt.Sprintf("message %d", m.localID), Out: true,
	}); err != nil {
		t.Fatalf("insert message %d of %d: %v", m.localID, m.owner, err)
	}
	var expiresAt any
	if m.expired {
		expiresAt = readPathBase
	}
	readPathExec(ctx, t, s,
		`UPDATE messages SET date = $1, deleted = $2, expires_at = $3, file_id = $4, action_type = $5
		  WHERE owner_id = $6 AND local_id = $7`,
		m.date, m.deleted, expiresAt, m.fileID, m.actionType, m.owner, m.localID)
}

// readPathRows drops the driver-specific parts of a message row: the search
// vector, which each dialect stores its own way, and the time zone.
func readPathRows(rows []db.Message) []db.Message {
	out := make([]db.Message, 0, len(rows))
	for _, row := range rows {
		row.MessageTsv = nil
		row.Date = readPathTime(row.Date)
		row.EditDate = readPathTime(row.EditDate)
		row.FwdDate = readPathTime(row.FwdDate)
		row.ExpiresAt = readPathTime(row.ExpiresAt)
		out = append(out, row)
	}
	return out
}

func readPathTime(value pgtype.Timestamptz) pgtype.Timestamptz {
	if value.Valid {
		value.Time = value.Time.UTC()
	}
	return value
}

func readPathLocalIDs(rows []db.Message) []int64 {
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.LocalID)
	}
	return ids
}

func TestSQLiteHistoryPageAroundMatchesPostgres(t *testing.T) {
	t.Parallel()
	got := assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string][]db.Message {
		t.Helper()
		users := readPathUsers(ctx, t, s, 3)
		owner, peer, other := users[0], users[1], users[2]
		for localID := int64(1); localID <= 50; localID++ {
			insertReadPathMessage(ctx, t, s, readPathMessage{owner: owner, localID: localID, peerType: PeerTypeUser, peerID: peer})
		}
		// Rows the page must not reach: another owner's copy of the same ids and
		// the owner's messages with another peer.
		for localID := int64(20); localID <= 30; localID++ {
			insertReadPathMessage(ctx, t, s, readPathMessage{owner: other, localID: localID, peerType: PeerTypeUser, peerID: peer})
			insertReadPathMessage(ctx, t, s, readPathMessage{owner: owner, localID: localID + 100, peerType: PeerTypeUser, peerID: other})
		}
		out := map[string][]db.Message{}
		page := func(name string, offsetID, addOffset int64, limit int32) {
			rows, err := s.q.HistoryPageAround(ctx, db.HistoryPageAroundParams{
				OwnerID: owner, PeerType: int16(PeerTypeUser), PeerID: peer,
				OffsetID: offsetID, AddOffset: addOffset, Lim: limit,
			})
			if err != nil {
				t.Fatalf("history around %s: %v", name, err)
			}
			out[name] = readPathRows(rows)
		}
		pages := func(state string) {
			page(state+"around 25", 25, -5, 10)
			page(state+"window equals limit", 25, -10, 10)
			page(state+"window above limit", 25, -15, 10)
			page(state+"window reaches the newest", 45, -20, 10)
			page(state+"window ends on the newest", 46, -5, 10)
			page(state+"offset past the newest", 51, -5, 10)
			page(state+"offset at the oldest", 1, -5, 10)
			page(state+"no added offset", 25, 0, 10)
		}
		pages("")
		readPathExec(ctx, t, s, `UPDATE messages SET deleted = $1 WHERE owner_id = $2 AND local_id = $3`, true, owner, 25)
		readPathExec(ctx, t, s, `UPDATE messages SET expires_at = $1 WHERE owner_id = $2 AND local_id IN (23, 27)`, readPathBase, owner)
		readPathExec(ctx, t, s, `UPDATE messages SET expires_at = $1 WHERE owner_id = $2 AND local_id = $3`,
			time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC), owner, 26)
		pages("after delete and expiry: ")
		return out
	})
	for name, want := range map[string][]int64{
		"around 25":                          {29, 28, 27, 26, 25, 24, 23, 22, 21, 20},
		"after delete and expiry: around 25": {31, 30, 29, 28, 26, 24, 22, 21, 20, 19},
	} {
		if ids := readPathLocalIDs(got[name]); !reflect.DeepEqual(ids, want) {
			t.Errorf("%s = %v, want %v", name, ids, want)
		}
	}
}

func insertReadPathFile(ctx context.Context, t *testing.T, s *Store, ownerID int64, kind string, stored bool) int64 {
	t.Helper()
	file, err := s.q.InsertFile(ctx, db.InsertFileParams{
		UploaderID: ownerID, AccessHash: 7, Size: 10, MimeType: "application/octet-stream", FileName: kind,
	})
	if err != nil {
		t.Fatalf("insert %s file: %v", kind, err)
	}
	switch kind {
	case "photo":
		readPathExec(ctx, t, s,
			`UPDATE files SET stored = $1, media_kind = 'photo', width = 10, height = 10, subtype_rights = $2 WHERE id = $3`,
			true, []string{"send_photos"}, file.ID)
	case "video":
		readPathExec(ctx, t, s, `UPDATE files SET stored = $1, subtype_rights = $2 WHERE id = $3`,
			stored, []string{"send_videos"}, file.ID)
	case "audio":
		readPathExec(ctx, t, s, `UPDATE files SET stored = $1, subtype_rights = $2 WHERE id = $3`,
			stored, []string{"send_audios"}, file.ID)
	default:
		readPathExec(ctx, t, s, `UPDATE files SET stored = $1 WHERE id = $2`, stored, file.ID)
	}
	return file.ID
}

func TestSQLiteSearchResultsCalendarQueriesMatchPostgres(t *testing.T) {
	t.Parallel()
	type result struct {
		Count   int64
		Periods []db.SearchResultsCalendarPeriodsRow
		Page    []db.Message
	}
	got := assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string]result {
		t.Helper()
		users := readPathUsers(ctx, t, s, 3)
		owner, peer, other := users[0], users[1], users[2]
		member, err := s.CreateChat(ctx, owner, "member", []int64{peer})
		if err != nil {
			t.Fatalf("create member chat: %v", err)
		}
		left, err := s.CreateChat(ctx, other, "left", []int64{owner})
		if err != nil {
			t.Fatalf("create left chat: %v", err)
		}
		readPathExec(ctx, t, s, `DELETE FROM chat_participants WHERE chat_id = $1 AND user_id = $2`, left.ID, owner)

		photo := insertReadPathFile(ctx, t, s, owner, "photo", true)
		video := insertReadPathFile(ctx, t, s, owner, "video", true)
		unstored := insertReadPathFile(ctx, t, s, owner, "video", false)
		document := insertReadPathFile(ctx, t, s, owner, "document", true)
		audio := insertReadPathFile(ctx, t, s, owner, "audio", true)

		midnight := time.Date(2025, 3, 11, 0, 0, 0, 0, time.UTC)
		dm := func(localID int64, date time.Time, fileID int64) readPathMessage {
			return readPathMessage{owner: owner, localID: localID, peerType: PeerTypeUser, peerID: peer, date: date, fileID: fileID}
		}
		rows := []readPathMessage{
			// The lowest ID with a late date: an ID cursor must still page by date.
			dm(9, midnight.Add(2*time.Hour), photo),
			dm(10, midnight.Add(-48*time.Hour), photo),
			dm(11, midnight.Add(-time.Microsecond), video),
			dm(12, midnight, photo),
			dm(13, midnight, video),
			dm(14, midnight.Add(time.Hour), document),
			dm(15, midnight.Add(time.Hour), unstored),
			dm(16, midnight.Add(time.Hour), audio),
			dm(17, midnight.Add(time.Hour), 0),
			dm(18, midnight.Add(24*time.Hour), photo),
			dm(19, midnight.Add(24*time.Hour), photo),
			dm(20, midnight.Add(25*time.Hour), photo),
		}
		rows[9].deleted = true
		rows[10].expired = true
		rows = slices.Concat(rows, []readPathMessage{
			{owner: owner, localID: 30, peerType: PeerTypeChat, peerID: member.ID, date: midnight, fileID: photo},
			{owner: owner, localID: 31, peerType: PeerTypeChat, peerID: left.ID, date: midnight, fileID: photo},
			{owner: other, localID: 40, peerType: PeerTypeUser, peerID: peer, date: midnight, fileID: photo},
		})
		for _, row := range rows {
			insertReadPathMessage(ctx, t, s, row)
		}

		out := map[string]result{}
		for _, target := range []struct {
			name     string
			peerType PeerType
			peerID   int64
		}{
			{"direct", PeerTypeUser, peer},
			{"member chat", PeerTypeChat, member.ID},
			{"left chat", PeerTypeChat, left.ID},
		} {
			count, err := s.q.SearchResultsCalendarCount(ctx, db.SearchResultsCalendarCountParams{
				OwnerID: owner, PeerType: int16(target.peerType), PeerID: target.peerID,
			})
			if err != nil {
				t.Fatalf("count %s: %v", target.name, err)
			}
			for _, cursor := range []struct {
				name                 string
				offsetID, offsetDate int64
				limit                int32
			}{
				{"first page", 0, 0, 2},
				{"second page", 13, 0, 2},
				{"whole history", 0, 0, 100},
				{"date on midnight", 0, midnight.Unix(), 100},
				{"date before midnight", 0, midnight.Unix() - 1, 100},
				{"date and id", 13, midnight.Unix(), 100},
				// Few rows below the cursor, then few above it: each index is read.
				{"low id", 11, 0, 100},
				{"low id and later date", 12, midnight.Add(48 * time.Hour).Unix(), 100},
				{"high id", 20, 0, 2},
				{"high id and date", 20, midnight.Unix(), 100},
				{"before everything", 0, midnight.Add(-72 * time.Hour).Unix(), 100},
				{"empty page", 0, 0, 0},
			} {
				periods, err := s.q.SearchResultsCalendarPeriods(ctx, db.SearchResultsCalendarPeriodsParams{
					OwnerID: owner, PeerType: int16(target.peerType), PeerID: target.peerID,
					OffsetID: cursor.offsetID, OffsetDate: cursor.offsetDate,
				})
				if err != nil {
					t.Fatalf("periods %s %s: %v", target.name, cursor.name, err)
				}
				page, err := s.q.SearchResultsCalendarPage(ctx, db.SearchResultsCalendarPageParams{
					OwnerID: owner, PeerType: int16(target.peerType), PeerID: target.peerID,
					OffsetID: cursor.offsetID, OffsetDate: cursor.offsetDate, Lim: cursor.limit,
				})
				if err != nil {
					t.Fatalf("page %s %s: %v", target.name, cursor.name, err)
				}
				out[target.name+" "+cursor.name] = result{
					Count: count, Periods: append([]db.SearchResultsCalendarPeriodsRow{}, periods...), Page: readPathRows(page),
				}
			}
		}
		return out
	})
	whole := got["direct whole history"]
	if ids, want := readPathLocalIDs(whole.Page), []int64{20, 9, 13, 12, 11, 10}; whole.Count != 6 || !reflect.DeepEqual(ids, want) {
		t.Errorf("direct calendar = count %d ids %v, want count 6 ids %v", whole.Count, ids, want)
	}
	if len(whole.Periods) != 4 {
		t.Errorf("direct calendar periods = %+v, want four UTC days", whole.Periods)
	}
	if ids, want := readPathLocalIDs(got["direct low id and later date"].Page), []int64{9, 11, 10}; !reflect.DeepEqual(ids, want) {
		t.Errorf("direct calendar below an ID = %v, want %v", ids, want)
	}
	if count := got["left chat whole history"].Count; count != 0 {
		t.Errorf("left chat count = %d, want 0", count)
	}
}

func insertReadPathChannel(ctx context.Context, t *testing.T, s *Store, id, creator int64, megagroup bool, members ...int64) {
	t.Helper()
	if _, err := s.q.InsertChannel(ctx, db.InsertChannelParams{
		ID: id, Title: "read path", CreatorID: creator, Megagroup: megagroup,
	}); err != nil {
		t.Fatalf("insert channel %d: %v", id, err)
	}
	if err := s.q.InsertChannelState(ctx, id); err != nil {
		t.Fatalf("insert channel state %d: %v", id, err)
	}
	for _, member := range members {
		if err := s.q.InsertChannelParticipant(ctx, db.InsertChannelParticipantParams{ChannelID: id, UserID: member}); err != nil {
			t.Fatalf("insert participant %d of channel %d: %v", member, id, err)
		}
	}
}

func insertReadPathPost(ctx context.Context, t *testing.T, s *Store, channelID, localID, from int64, actionType int16, deleted, expired bool) {
	t.Helper()
	if err := s.q.InsertChannelMessage(ctx, db.InsertChannelMessageParams{
		ChannelID: channelID, LocalID: localID, FromID: from, Message: fmt.Sprintf("post %d", localID),
	}); err != nil {
		t.Fatalf("insert post %d of channel %d: %v", localID, channelID, err)
	}
	var expiresAt any
	if expired {
		expiresAt = readPathBase
	}
	readPathExec(ctx, t, s,
		`UPDATE channel_messages SET action_type = $1, deleted = $2, expires_at = $3 WHERE channel_id = $4 AND local_id = $5`,
		actionType, deleted, expiresAt, channelID, localID)
}

func banReadPathMember(ctx context.Context, t *testing.T, s *Store, channelID, userID int64, until time.Time) {
	t.Helper()
	readPathExec(ctx, t, s, `UPDATE channel_participants SET banned_until = $1 WHERE channel_id = $2 AND user_id = $3`,
		until, channelID, userID)
}

var readPathFarFuture = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)

func insertReadPathDialog(ctx context.Context, t *testing.T, s *Store, owner int64, peerType PeerType, peerID int64) {
	t.Helper()
	readPathExec(ctx, t, s, `INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message) VALUES ($1, $2, $3, $4)`,
		owner, int16(peerType), peerID, 1)
}

func TestSQLiteChannelHistoryUsersForViewerMatchesPostgres(t *testing.T) {
	t.Parallel()
	got := assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string][]db.ChannelHistoryUsersForViewerRow {
		t.Helper()
		users := readPathUsers(ctx, t, s, 14)
		viewer, outgoing, incoming, chatPeer, channelPeer := users[0], users[1], users[2], users[3], users[4]
		bannedPeer, unbannedPeer, stranger, erased := users[5], users[6], users[7], users[8]
		contact, hidden, allowed, disallowed, blocked := users[9], users[10], users[11], users[12], users[13]

		insertReadPathDialog(ctx, t, s, viewer, PeerTypeUser, outgoing)
		insertReadPathDialog(ctx, t, s, incoming, PeerTypeUser, viewer)
		if _, err := s.CreateChat(ctx, viewer, "shared", []int64{chatPeer}); err != nil {
			t.Fatalf("create shared chat: %v", err)
		}
		const channelID = int64(910001)
		insertReadPathChannel(ctx, t, s, channelID, viewer, true, viewer, channelPeer, bannedPeer, unbannedPeer, erased)
		banReadPathMember(ctx, t, s, channelID, bannedPeer, readPathFarFuture)
		banReadPathMember(ctx, t, s, channelID, unbannedPeer, readPathBase)

		readPathExec(ctx, t, s, `UPDATE users SET deleted_at = $1 WHERE id = $2`, readPathBase, erased)
		readPathExec(ctx, t, s, `UPDATE users SET first_name = $1, last_name = $2, last_seen_at = $3, emoji_status_document_id = $4 WHERE id = $5`,
			"First", "Last", readPathBase, 42, outgoing)
		readPathExec(ctx, t, s, `INSERT INTO usernames (handle, owner_type, owner_id) VALUES ($1, 'user', $2)`, "read_path_user", outgoing)
		// The deny-listed and blocked users are the viewer's contacts, so only the
		// deny list and the block can hide the viewer's status from them.
		for _, edge := range [][2]int64{
			{viewer, contact}, {contact, viewer}, {viewer, outgoing}, {incoming, viewer},
			{viewer, disallowed}, {viewer, blocked},
		} {
			readPathExec(ctx, t, s, `INSERT INTO user_contacts (owner_id, contact_id) VALUES ($1, $2)`, edge[0], edge[1])
		}
		for owner, rule := range map[int64]string{hidden: "nobody", contact: "contacts", viewer: "contacts"} {
			readPathExec(ctx, t, s, `INSERT INTO user_privacy_rules (owner_id, privacy_key, base_rule) VALUES ($1, 'status_timestamp', $2)`, owner, rule)
		}
		for _, exception := range []struct {
			owner, user int64
			entry       string
		}{
			{hidden, viewer, "allow"},
			{contact, viewer, "disallow"},
			{viewer, allowed, "allow"},
			{viewer, disallowed, "disallow"},
		} {
			readPathExec(ctx, t, s,
				`INSERT INTO user_privacy_rule_users (owner_id, privacy_key, user_id, entry_type) VALUES ($1, 'status_timestamp', $2, $3)`,
				exception.owner, exception.user, exception.entry)
		}
		for _, edge := range [][2]int64{{blocked, viewer}, {viewer, blocked}} {
			readPathExec(ctx, t, s, `INSERT INTO blocked_users (blocker_id, blocked_id) VALUES ($1, $2)`, edge[0], edge[1])
		}

		out := map[string][]db.ChannelHistoryUsersForViewerRow{}
		load := func(name string, ids []int64) {
			rows, err := s.q.ChannelHistoryUsersForViewer(ctx, db.ChannelHistoryUsersForViewerParams{ViewerID: viewer, Ids: ids})
			if err != nil {
				t.Fatalf("users %s: %v", name, err)
			}
			normalized := make([]db.ChannelHistoryUsersForViewerRow, 0, len(rows))
			for _, row := range rows {
				row.CreatedAt = readPathTime(row.CreatedAt)
				row.LastSeenAt = readPathTime(row.LastSeenAt)
				row.DeletedAt = readPathTime(row.DeletedAt)
				normalized = append(normalized, row)
			}
			out[name] = normalized
		}
		reversed := []int64{999999999}
		for _, id := range slices.Backward(users) {
			reversed = append(reversed, id)
		}
		load("request order", reversed)
		load("duplicates", []int64{outgoing, viewer, outgoing})
		load("without the viewer", []int64{stranger, channelPeer})
		load("empty", []int64{})
		readPathExec(ctx, t, s, `UPDATE user_privacy_rules SET base_rule = 'nobody' WHERE owner_id = $1`, viewer)
		load("viewer shows nobody", reversed)

		// Everyone but the viewer joins two more chats and channels, so authors in
		// more groups than the viewer are matched from the viewer's groups.
		for _, id := range []int64{920001, 920002} {
			readPathExec(ctx, t, s, `INSERT INTO chats (id, title, creator_id) VALUES ($1, 'unrelated', $2)`, id, stranger)
			for _, member := range users[1:] {
				readPathExec(ctx, t, s, `INSERT INTO chat_participants (chat_id, user_id, inviter_id) VALUES ($1, $2, $3)`,
					id, member, stranger)
			}
			insertReadPathChannel(ctx, t, s, id, stranger, true, users[1:]...)
		}
		load("busy authors", reversed)

		banReadPathMember(ctx, t, s, channelID, viewer, readPathFarFuture)
		load("banned viewer", reversed)
		return out
	})
	entitled := func(rows []db.ChannelHistoryUsersForViewerRow) (ids []int64) {
		for _, row := range rows {
			if row.Entitled {
				ids = append(ids, row.ID)
			}
		}
		return ids
	}
	if n := len(got["request order"]); n != 14 {
		t.Errorf("rows = %d, want every seeded user once", n)
	}
	if live, banned := len(entitled(got["request order"])), len(entitled(got["banned viewer"])); live <= banned || banned == 0 {
		t.Errorf("entitled rows = %d live, %d banned: the fixture does not tell them apart", live, banned)
	}
	if want, busy := entitled(got["viewer shows nobody"]), entitled(got["busy authors"]); !slices.Equal(busy, want) {
		t.Errorf("entitled with busy authors = %v, want %v: unrelated groups entitle nobody", busy, want)
	}
}

func TestSQLiteCloudDraftsAndUnreadMarksForPeersMatchPostgres(t *testing.T) {
	t.Parallel()
	type result struct {
		Drafts []db.CloudDraftsForPeersRow
		Marks  []db.DialogUnreadMarksForPeersRow
	}
	got := assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string]result {
		t.Helper()
		users := readPathUsers(ctx, t, s, 7)
		owner, direct, noDialog, other := users[0], users[1], users[2], users[3]
		deletedReply, expiredReply, serviceReply := users[4], users[5], users[6]
		for _, peer := range []int64{direct, deletedReply, expiredReply, serviceReply} {
			insertReadPathDialog(ctx, t, s, owner, PeerTypeUser, peer)
		}
		insertReadPathDialog(ctx, t, s, other, PeerTypeUser, noDialog)
		member, err := s.CreateChat(ctx, owner, "member", []int64{direct})
		if err != nil {
			t.Fatalf("create member chat: %v", err)
		}
		outsider, err := s.CreateChat(ctx, other, "outsider", []int64{direct})
		if err != nil {
			t.Fatalf("create outsider chat: %v", err)
		}
		const (
			joined   = int64(920001)
			banned   = int64(920002)
			unbanned = int64(920003)
			foreign  = int64(920004)
		)
		for _, channelID := range []int64{joined, banned, unbanned} {
			insertReadPathChannel(ctx, t, s, channelID, other, true, owner)
		}
		insertReadPathChannel(ctx, t, s, foreign, other, true, other)
		banReadPathMember(ctx, t, s, banned, owner, readPathFarFuture)
		banReadPathMember(ctx, t, s, unbanned, owner, readPathBase)
		insertReadPathPost(ctx, t, s, joined, 5, other, 0, false, false)
		insertReadPathPost(ctx, t, s, unbanned, 5, other, 0, true, false)

		for _, m := range []readPathMessage{
			{owner: owner, localID: 500, peerType: PeerTypeUser, peerID: direct},
			{owner: owner, localID: 501, peerType: PeerTypeUser, peerID: deletedReply, deleted: true},
			{owner: owner, localID: 502, peerType: PeerTypeUser, peerID: expiredReply, expired: true},
			{owner: owner, localID: 503, peerType: PeerTypeUser, peerID: serviceReply, actionType: 1},
			// The member chat's reply target exists only in another owner's copy.
			{owner: other, localID: 504, peerType: PeerTypeChat, peerID: member.ID},
		} {
			insertReadPathMessage(ctx, t, s, m)
		}

		peers := []PeerDialogKey{
			{PeerTypeUser, direct}, {PeerTypeUser, noDialog}, {PeerTypeUser, deletedReply},
			{PeerTypeUser, expiredReply}, {PeerTypeUser, serviceReply},
			{PeerTypeChat, member.ID}, {PeerTypeChat, outsider.ID},
			{PeerTypeChannel, joined}, {PeerTypeChannel, banned}, {PeerTypeChannel, unbanned}, {PeerTypeChannel, foreign},
		}
		replies := map[PeerDialogKey]int64{
			{PeerTypeUser, direct}: 500, {PeerTypeUser, deletedReply}: 501, {PeerTypeUser, expiredReply}: 502,
			{PeerTypeUser, serviceReply}: 503, {PeerTypeChat, member.ID}: 504,
			{PeerTypeChannel, joined}: 5, {PeerTypeChannel, unbanned}: 5,
		}
		for i, peer := range peers {
			var reply any
			if id, ok := replies[peer]; ok {
				reply = id
			}
			for _, draftOwner := range []int64{owner, other} {
				readPathExec(ctx, t, s,
					`INSERT INTO cloud_drafts (owner_id, peer_type, peer_id, message, no_webpage, reply_to_msg_id, updated_at)
					 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
					draftOwner, int16(peer.PeerType), peer.PeerID, fmt.Sprintf("draft %d %d", draftOwner, i), i%2 == 0, reply,
					readPathBase.Add(time.Duration(i)*time.Microsecond))
				readPathExec(ctx, t, s,
					`INSERT INTO user_dialog_unread_marks (owner_id, peer_type, peer_id, unread, changed_at) VALUES ($1, $2, $3, $4, $5)`,
					draftOwner, int16(peer.PeerType), peer.PeerID, peer.PeerID != direct || peer.PeerType != PeerTypeUser, readPathBase)
			}
		}

		out := map[string]result{}
		load := func(name string, peerTypes []int16, peerIDs []int64) {
			drafts, err := s.q.CloudDraftsForPeers(ctx, db.CloudDraftsForPeersParams{OwnerID: owner, PeerTypes: peerTypes, PeerIds: peerIDs})
			if err != nil {
				t.Fatalf("drafts %s: %v", name, err)
			}
			marks, err := s.q.DialogUnreadMarksForPeers(ctx, db.DialogUnreadMarksForPeersParams{OwnerID: owner, PeerTypes: peerTypes, PeerIds: peerIDs})
			if err != nil {
				t.Fatalf("marks %s: %v", name, err)
			}
			r := result{Drafts: []db.CloudDraftsForPeersRow{}, Marks: []db.DialogUnreadMarksForPeersRow{}}
			for _, draft := range drafts {
				draft.UpdatedAt = readPathTime(draft.UpdatedAt)
				r.Drafts = append(r.Drafts, draft)
			}
			r.Marks = append(r.Marks, marks...)
			out[name] = r
		}
		var types []int16
		var ids []int64
		for _, peer := range slices.Backward(peers) {
			types = append(types, int16(peer.PeerType))
			ids = append(ids, peer.PeerID)
		}
		load("every peer", types, ids)
		load("one peer", []int16{int16(PeerTypeChannel)}, []int64{joined})
		load("crossed pairs", []int16{int16(PeerTypeChat), int16(PeerTypeUser)}, []int64{direct, member.ID})
		load("uneven arrays", []int16{int16(PeerTypeChannel), int16(PeerTypeUser)}, []int64{joined})
		load("duplicates", []int16{int16(PeerTypeUser), int16(PeerTypeUser)}, []int64{direct, direct})
		load("empty", []int16{}, []int64{})
		readPathExec(ctx, t, s, `UPDATE users SET deleted_at = $1 WHERE id = $2`, readPathBase, owner)
		load("erased owner", types, ids)
		return out
	})
	if drafts, marks := len(got["every peer"].Drafts), len(got["every peer"].Marks); drafts != 7 || marks != 6 {
		t.Errorf("visible drafts = %d, marks = %d, want 7 and 6", drafts, marks)
	}
}

func insertReadPathPoll(ctx context.Context, t *testing.T, s *Store, id, creator int64, options ...[]byte) {
	t.Helper()
	readPathExec(ctx, t, s,
		`INSERT INTO polls (id, creator_id, random_id, source_local_id, question, public_voters, multiple_choice)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		id, creator, id, id, []byte("question"), true, true)
	for position, option := range options {
		readPathExec(ctx, t, s, `INSERT INTO poll_options (poll_id, option, text, position) VALUES ($1, $2, $3, $4)`,
			id, option, []byte("text"), position)
	}
}

func TestSQLitePollReadQueriesMatchPostgres(t *testing.T) {
	t.Parallel()
	type result struct {
		PollIDs []int64
		Voters  []string
	}
	got := assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string]result {
		t.Helper()
		users := readPathUsers(ctx, t, s, 6)
		owner, other := users[0], users[1]
		low, high, long := []byte{0x00, 0x01}, []byte{0xfb, 0xff, 0xfe}, []byte(strings.Repeat("o", 100))
		insertReadPathPoll(ctx, t, s, 31, owner, high, low, long)
		insertReadPathPoll(ctx, t, s, 32, owner, low)
		for _, copyRow := range [][3]int64{{owner, 1, 32}, {owner, 2, 31}, {owner, 3, 31}, {other, 1, 31}, {other, 2, 32}} {
			insertReadPathMessage(ctx, t, s, readPathMessage{owner: copyRow[0], localID: copyRow[1], peerType: PeerTypeUser, peerID: users[2]})
			readPathExec(ctx, t, s, `INSERT INTO poll_message_copies (owner_id, local_id, poll_id) VALUES ($1, $2, $3)`,
				copyRow[0], copyRow[1], copyRow[2])
		}
		vote := func(pollID, voter int64, at time.Time, options ...[]byte) {
			readPathExec(ctx, t, s, `INSERT INTO poll_votes (poll_id, voter_id, first_voted_at) VALUES ($1, $2, $3)`, pollID, voter, at)
			for _, option := range options {
				readPathExec(ctx, t, s, `INSERT INTO poll_vote_options (poll_id, voter_id, option) VALUES ($1, $2, $3)`, pollID, voter, option)
			}
		}
		tie := readPathBase.Add(time.Second)
		vote(31, users[1], readPathBase, high, low)
		vote(31, users[2], tie, low)
		vote(31, users[3], tie, long, high)
		vote(31, users[4], tie.Add(time.Microsecond), high)
		vote(31, users[5], tie.Add(time.Second))
		// 57 bytes encode to exactly one full base64 line.
		// 55 and 56 bytes reach 76 characters only through padding, which
		// PostgreSQL does not follow with a newline.
		short, padded := []byte(strings.Repeat("s", 55)), []byte(strings.Repeat("p", 56))
		full := []byte(strings.Repeat("l", 57))
		insertReadPathPoll(ctx, t, s, 33, owner, full, short, padded)
		vote(33, users[1], tie, full)
		vote(33, users[2], tie, short)
		vote(33, users[3], tie, padded)
		vote(32, users[0], tie, low)

		out := map[string]result{}
		ids := func(name string, owners, locals []int64) {
			polls, err := s.q.PollIDsForMessageCopies(ctx, db.PollIDsForMessageCopiesParams{OwnerIds: owners, LocalIds: locals})
			if err != nil {
				t.Fatalf("poll ids %s: %v", name, err)
			}
			out[name] = result{PollIDs: append([]int64{}, polls...)}
		}
		ids("copies of both polls", []int64{owner, owner, owner, other}, []int64{3, 2, 1, 1})
		ids("paired by position", []int64{owner, other}, []int64{2, 1})
		ids("uneven arrays", []int64{owner, other}, []int64{1})
		ids("unknown copy", []int64{owner}, []int64{99})
		ids("no copies", []int64{}, []int64{})

		voters := func(name string, pollID int64, option []byte, cursorAt time.Time, cursorUser int64, limit int32) {
			params := db.PollVotersPageParams{PollID: pollID, Option: option, CursorUserID: cursorUser, Lim: limit}
			if !cursorAt.IsZero() {
				params.HasCursor = true
				params.CursorAt = pgtype.Timestamptz{Time: cursorAt, Valid: true}
			}
			rows, err := s.q.PollVotersPage(ctx, params)
			if err != nil {
				t.Fatalf("voters %s: %v", name, err)
			}
			r := result{Voters: []string{}}
			for _, row := range rows {
				r.Voters = append(r.Voters, fmt.Sprintf("%d %d %v", row.VoterID, row.FirstVotedAt.Time.UnixMicro(), row.Options))
			}
			out[name] = r
		}
		voters("all voters", 31, []byte{}, time.Time{}, 0, 10)
		voters("first page", 31, []byte{}, time.Time{}, 0, 3)
		voters("cursor inside a tie", 31, []byte{}, tie, users[3], 3)
		voters("cursor at the oldest", 31, []byte{}, readPathBase, users[1], 3)
		voters("one option", 31, high, time.Time{}, 0, 10)
		voters("one option after cursor", 31, high, tie, users[3], 10)
		voters("unchosen option", 31, []byte{0x7f}, time.Time{}, 0, 10)
		voters("full base64 line", 33, []byte{}, time.Time{}, 0, 10)
		return out
	})
	if ids := got["copies of both polls"].PollIDs; !reflect.DeepEqual(ids, []int64{31, 32}) {
		t.Errorf("poll ids = %v, want [31 32]", ids)
	}
	if voters := got["all voters"].Voters; len(voters) != 5 {
		t.Errorf("voters = %v, want five", voters)
	}
}

type readPathReaction struct {
	Visible bool
	Count   int64
	Reactor int64
	Value   string
	Micros  int64
}

func readPathReactionRow(visible bool, count int64, reactor *int64, value *string, at pgtype.Timestamptz) readPathReaction {
	row := readPathReaction{Visible: visible, Count: count}
	if reactor != nil {
		row.Reactor = *reactor
	}
	if value != nil {
		row.Value = *value
	}
	if at.Valid {
		row.Micros = at.Time.UnixMicro()
	}
	return row
}

var readPathReactionPages = []struct {
	name     string
	reaction string
	offset   int
	size     int64
}{
	{"all", "", -1, 10},
	{"first page", "", -1, 2},
	{"next page", "", 1, 2},
	{"past the end", "", 3, 2},
	{"filtered", "👍", -1, 10},
	{"unused reaction", "🔥", -1, 10},
}

func TestSQLiteMessageReactionListForOwnerMatchesPostgres(t *testing.T) {
	t.Parallel()
	got := assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string][]readPathReaction {
		t.Helper()
		users := readPathUsers(ctx, t, s, 6)
		owner, outsider := users[0], users[1]
		chat, err := s.CreateChat(ctx, owner, "reactions", users[2:])
		if err != nil {
			t.Fatalf("create chat: %v", err)
		}
		message := func(localID int64) readPathMessage {
			return readPathMessage{owner: owner, localID: localID, peerType: PeerTypeChat, peerID: chat.ID}
		}
		visible, deleted, expired, service := message(200), message(201), message(202), message(203)
		deleted.deleted, expired.expired, service.actionType = true, true, 1
		direct := readPathMessage{owner: owner, localID: 204, peerType: PeerTypeUser, peerID: outsider}
		unreacted := message(205)
		copyOfOther := message(206)
		copyOfOther.owner = users[2]
		for _, m := range []readPathMessage{visible, deleted, expired, service, direct, unreacted, copyOfOther} {
			insertReadPathMessage(ctx, t, s, m)
		}
		for _, localID := range []int64{200, 201, 202, 203, 204, 206} {
			for i, reactor := range users[2:] {
				value := "👍"
				if i%2 == 1 {
					value = "❤"
				}
				messageOwner := owner
				if localID == 206 {
					messageOwner = users[2]
				}
				readPathExec(ctx, t, s,
					`INSERT INTO message_reactions (owner_id, local_id, reactor_id, reaction, created_at) VALUES ($1, $2, $3, $4, $5)`,
					messageOwner, localID, reactor, value, readPathBase.Add(time.Duration(i)*time.Microsecond))
			}
		}

		out := map[string][]readPathReaction{}
		load := func(name string, viewer, localID int64, reaction string, after, size int64) {
			rows, err := s.q.MessageReactionListForOwner(ctx, db.MessageReactionListForOwnerParams{
				OwnerID: viewer, LocalID: localID, ChatID: chat.ID, Reaction: reaction, OffsetReactorID: after, PageSize: size,
			})
			if err != nil {
				t.Fatalf("reactions %s: %v", name, err)
			}
			for _, row := range rows {
				out[name] = append(out[name], readPathReactionRow(row.MessageVisible, row.ReactionCount, row.ReactorID, row.Reaction, row.CreatedAt))
			}
		}
		for _, page := range readPathReactionPages {
			var after int64
			if page.offset >= 0 {
				after = users[2+page.offset]
			}
			load(page.name, owner, 200, page.reaction, after, page.size)
		}
		for name, localID := range map[string]int64{
			"deleted": 201, "expired": 202, "service": 203, "direct": 204, "unreacted": 205, "another owner's": 206, "missing": 999,
		} {
			load(name, owner, localID, "", 0, 10)
		}
		load("not a member", outsider, 200, "", 0, 10)
		readPathExec(ctx, t, s, `DELETE FROM chat_participants WHERE chat_id = $1 AND user_id = $2`, chat.ID, owner)
		load("left the chat", owner, 200, "", 0, 10)
		return out
	})
	if all := got["all"]; len(all) != 4 || !all[0].Visible || all[0].Count != 4 {
		t.Errorf("reaction list = %+v, want four visible rows", all)
	}
	if left := got["left the chat"]; len(left) != 1 || left[0].Visible {
		t.Errorf("reaction list after leaving = %+v, want one invisible row", left)
	}
}

func TestSQLiteChannelMessageReactionListForMemberMatchesPostgres(t *testing.T) {
	t.Parallel()
	got := assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string][]readPathReaction {
		t.Helper()
		users := readPathUsers(ctx, t, s, 6)
		viewer, outsider := users[0], users[1]
		const (
			group     = int64(930001)
			broadcast = int64(930002)
			removed   = int64(930003)
		)
		insertReadPathChannel(ctx, t, s, group, viewer, true, viewer)
		insertReadPathChannel(ctx, t, s, broadcast, viewer, false, viewer)
		insertReadPathChannel(ctx, t, s, removed, viewer, true, viewer)
		for _, channelID := range []int64{group, broadcast, removed} {
			insertReadPathPost(ctx, t, s, channelID, 10, viewer, 0, false, false)
		}
		insertReadPathPost(ctx, t, s, group, 1, viewer, 0, false, false)
		insertReadPathPost(ctx, t, s, group, 11, viewer, 0, true, false)
		insertReadPathPost(ctx, t, s, group, 12, viewer, 0, false, true)
		insertReadPathPost(ctx, t, s, group, 13, viewer, 1, false, false)
		insertReadPathPost(ctx, t, s, group, 14, viewer, 0, false, false)
		readPathExec(ctx, t, s, `UPDATE channel_participants SET available_min_id = $1 WHERE channel_id = $2`, 1, group)
		readPathExec(ctx, t, s, `UPDATE channels SET deleted_at = $1 WHERE id = $2`, readPathBase, removed)

		react := func(channelID, localID int64) {
			for i, reactor := range users[2:] {
				value := "👍"
				if i%2 == 1 {
					value = "❤"
				}
				readPathExec(ctx, t, s,
					`INSERT INTO channel_message_reactions (channel_id, local_id, reactor_id, reaction, created_at) VALUES ($1, $2, $3, $4, $5)`,
					channelID, localID, reactor, value, readPathBase.Add(time.Duration(i)*time.Microsecond))
			}
		}
		for _, localID := range []int64{1, 10, 11, 12, 13} {
			react(group, localID)
		}
		react(broadcast, 10)
		react(removed, 10)

		out := map[string][]readPathReaction{}
		load := func(name string, user, channelID, localID int64, reaction string, after, size int64) {
			rows, err := s.q.ChannelMessageReactionListForMember(ctx, db.ChannelMessageReactionListForMemberParams{
				UserID: user, ChannelID: channelID, LocalID: localID, Reaction: reaction, OffsetReactorID: after, PageSize: size,
			})
			if err != nil {
				t.Fatalf("channel reactions %s: %v", name, err)
			}
			for _, row := range rows {
				out[name] = append(out[name], readPathReactionRow(row.MessageVisible, row.ReactionCount, row.ReactorID, row.Reaction, row.CreatedAt))
			}
		}
		for _, page := range readPathReactionPages {
			var after int64
			if page.offset >= 0 {
				after = users[2+page.offset]
			}
			load(page.name, viewer, group, 10, page.reaction, after, page.size)
		}
		for name, localID := range map[string]int64{
			"below the floor": 1, "deleted": 11, "expired": 12, "service": 13, "unreacted": 14, "missing": 999,
		} {
			load(name, viewer, group, localID, "", 0, 10)
		}
		load("broadcast channel", viewer, broadcast, 10, "", 0, 10)
		load("deleted channel", viewer, removed, 10, "", 0, 10)
		load("not a member", outsider, group, 10, "", 0, 10)
		banReadPathMember(ctx, t, s, group, viewer, readPathBase)
		load("expired ban", viewer, group, 10, "", 0, 10)
		banReadPathMember(ctx, t, s, group, viewer, readPathFarFuture)
		load("banned", viewer, group, 10, "", 0, 10)
		banReadPathMember(ctx, t, s, group, viewer, readPathBase)
		readPathExec(ctx, t, s, `UPDATE users SET deleted_at = $1 WHERE id = $2`, readPathBase, viewer)
		load("erased viewer", viewer, group, 10, "", 0, 10)
		return out
	})
	if all := got["all"]; len(all) != 4 || !all[0].Visible || all[0].Count != 4 {
		t.Errorf("reaction list = %+v, want four visible rows", all)
	}
	for _, name := range []string{"below the floor", "banned", "erased viewer", "deleted channel"} {
		if rows := got[name]; len(rows) != 1 || rows[0].Visible {
			t.Errorf("%s = %+v, want one invisible row", name, rows)
		}
	}
}

func TestSQLiteSetAvailableReactionsMatchPostgres(t *testing.T) {
	t.Parallel()
	type result struct {
		Chat    []db.ChatAvailableReaction
		Channel []db.ChannelAvailableReaction
	}
	assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string]result {
		t.Helper()
		users := readPathUsers(ctx, t, s, 2)
		chat, err := s.CreateChat(ctx, users[0], "available", []int64{users[1]})
		if err != nil {
			t.Fatalf("create chat: %v", err)
		}
		const channelID = int64(940001)
		insertReadPathChannel(ctx, t, s, channelID, users[0], true, users[0])

		out := map[string]result{}
		for _, step := range []struct {
			name        string
			mode        string
			reactions   []string
			allowCustom bool
			custom      []int64
		}{
			{"a list", "some", []string{"👍", "❤", "a,b \"quoted\" {x}"}, false, []int64{9223372036854775807, 5}},
			{"replaced in order", "some", []string{"❤", "👍"}, false, []int64{}},
			{"empty list", "some", []string{}, false, []int64{}},
			{"everything", "all", []string{}, true, []int64{}},
			{"nothing", "none", []string{}, false, []int64{}},
		} {
			stage8WriteQuery(t, ctx, s, func(q Querier) error {
				if err := q.SetChatAvailableReactions(ctx, db.SetChatAvailableReactionsParams{
					ChatID: chat.ID, Mode: step.mode, Reactions: step.reactions,
					AllowCustom: step.allowCustom, CustomEmojiIds: step.custom,
				}); err != nil {
					return err
				}
				return q.SetChannelAvailableReactions(ctx, db.SetChannelAvailableReactionsParams{
					ChannelID: channelID, Mode: step.mode, Reactions: step.reactions,
					AllowCustom: step.allowCustom, CustomEmojiIds: step.custom,
				})
			})
			chatRows, err := s.q.ChatAvailableReactionsByIDs(ctx, []int64{chat.ID})
			if err != nil {
				t.Fatalf("read chat reactions after %s: %v", step.name, err)
			}
			channelRows, err := s.q.ChannelAvailableReactionsByIDs(ctx, []int64{channelID})
			if err != nil {
				t.Fatalf("read channel reactions after %s: %v", step.name, err)
			}
			out[step.name] = result{Chat: chatRows, Channel: channelRows}
		}
		return out
	})
}

// A ban that ends while a read transaction is open still applies inside it,
// because PostgreSQL now() is the transaction's start.
func TestSQLiteBanChecksUseTransactionTimeLikePostgres(t *testing.T) {
	t.Parallel()
	type result struct {
		Drafts, Marks int
		Entitled      bool
	}
	got := assertReadPathParity(t, func(ctx context.Context, t *testing.T, s *Store) map[string]result {
		t.Helper()
		users := readPathUsers(ctx, t, s, 2)
		viewer, member := users[0], users[1]
		const channelID = int64(950001)
		insertReadPathChannel(ctx, t, s, channelID, member, true, viewer, member)
		readPathExec(ctx, t, s,
			`INSERT INTO cloud_drafts (owner_id, peer_type, peer_id, message, updated_at) VALUES ($1, $2, $3, $4, $5)`,
			viewer, int16(PeerTypeChannel), channelID, "draft", readPathBase)
		readPathExec(ctx, t, s,
			`INSERT INTO user_dialog_unread_marks (owner_id, peer_type, peer_id, unread, changed_at) VALUES ($1, $2, $3, $4, $5)`,
			viewer, int16(PeerTypeChannel), channelID, true, readPathBase)
		cutoff := time.Now().Add(2 * time.Second)
		banReadPathMember(ctx, t, s, channelID, viewer, cutoff)

		read := func(q Querier) result {
			types, ids := []int16{int16(PeerTypeChannel)}, []int64{channelID}
			drafts, err := q.CloudDraftsForPeers(ctx, db.CloudDraftsForPeersParams{OwnerID: viewer, PeerTypes: types, PeerIds: ids})
			if err != nil {
				t.Fatalf("drafts: %v", err)
			}
			marks, err := q.DialogUnreadMarksForPeers(ctx, db.DialogUnreadMarksForPeersParams{OwnerID: viewer, PeerTypes: types, PeerIds: ids})
			if err != nil {
				t.Fatalf("marks: %v", err)
			}
			rows, err := q.ChannelHistoryUsersForViewer(ctx, db.ChannelHistoryUsersForViewerParams{ViewerID: viewer, Ids: []int64{member}})
			if err != nil || len(rows) != 1 {
				t.Fatalf("users = %d rows, %v", len(rows), err)
			}
			return result{Drafts: len(drafts), Marks: len(marks), Entitled: rows[0].Entitled}
		}
		tx, err := s.beginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatalf("begin read: %v", err)
		}
		defer func() {
			if err := tx.Rollback(ctx); err != nil {
				t.Errorf("rollback read: %v", err)
			}
		}()
		if !time.Now().Before(cutoff) {
			t.Fatal("the read transaction started after the ban ended")
		}
		time.Sleep(time.Until(cutoff) + 100*time.Millisecond)
		return map[string]result{
			"inside the transaction": read(s.queriesForTx(tx)),
			"after the ban":          read(s.q),
		}
	})
	want := map[string]result{"inside the transaction": {}, "after the ban": {Drafts: 1, Marks: 1, Entitled: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("visibility = %+v, want %+v", got, want)
	}
}
