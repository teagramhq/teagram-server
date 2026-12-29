package sqlite

import (
	_ "embed"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var (
	//go:embed queries/HistoryPageAround.sql
	historyPageAroundSQL string
	//go:embed queries/SearchResultsCalendarCount.sql
	calendarCountSQL string
	//go:embed queries/SearchResultsCalendarPage.sql
	calendarPageSQL string
	//go:embed queries/SearchResultsCalendarPeriods.sql
	calendarPeriodsSQL string
	//go:embed queries/ChannelReactionsByPosts.sql
	channelReactionsByPostsSQL string
	//go:embed queries/ChannelHistoryUsersForViewer.sql
	channelHistoryUsersSQL string
	//go:embed queries/CloudDraftsForPeers.sql
	cloudDraftsForPeersSQL string
	//go:embed queries/DialogUnreadMarksForPeers.sql
	unreadMarksForPeersSQL string
	//go:embed queries/PollIDsForMessageCopies.sql
	pollIDsForCopiesSQL string
	//go:embed queries/PollVotersPage.sql
	pollVotersPageSQL string
	//go:embed queries/MessageReactionListForOwner.sql
	messageReactionListSQL string
	//go:embed queries/ChannelMessageReactionListForMember.sql
	channelReactionListSQL string
	//go:embed queries/SetChannelAvailableReactions.sql
	setChannelReactionsSQL string
	//go:embed queries/SetChatAvailableReactions.sql
	setChatReactionsSQL string
)

// readPathCostStore gives user 1 own messages with user 2, all carrying a photo
// and a poll copy, own dialog peers with a draft and an unread mark, own voters
// on poll 1 and own reactions on one chat message and one group post. The other
// rows of each kind belong to other users, peers, polls and messages.
func readPathCostStore(t *testing.T, own, other int) *DB {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "read-path-cost.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	// Own rows use ids from 1 (users and peers from 1000), other rows from 100000.
	ownSeq := fmt.Sprintf(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d) `, own)
	otherSeq := fmt.Sprintf(`WITH RECURSIVE seq(n) AS (SELECT 100001 UNION ALL SELECT n + 1 FROM seq WHERE n < %d) `, 100000+other)
	peers := func(seq, ownerID, peerID string) []string {
		return []string{
			seq + `INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message) SELECT ` + ownerID + `, 1, ` + peerID + `, 1 FROM seq`,
			seq + `INSERT INTO cloud_drafts (owner_id, peer_type, peer_id, message, updated_at) SELECT ` + ownerID + `, 1, ` + peerID + `, 'd', 1 FROM seq`,
			seq + `INSERT INTO user_dialog_unread_marks (owner_id, peer_type, peer_id, unread, changed_at) SELECT ` + ownerID + `, 1, ` + peerID + `, 1, 1 FROM seq`,
		}
	}
	messages := func(seq, ownerID, peerID string) []string {
		return []string{
			seq + `INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, date, message, "out", file_id)
				SELECT ` + ownerID + `, n, 1, ` + peerID + `, ` + ownerID + `, n * 1000000, 'm', 1, 1 FROM seq`,
			seq + `INSERT INTO poll_message_copies (owner_id, local_id, poll_id) SELECT ` + ownerID + `, n, 2 FROM seq`,
		}
	}
	votes := func(seq, pollID, voterID string) []string {
		return []string{
			seq + `INSERT INTO poll_votes (poll_id, voter_id, first_voted_at) SELECT ` + pollID + `, ` + voterID + `, n FROM seq`,
			seq + `INSERT INTO poll_vote_options (poll_id, voter_id, option) SELECT ` + pollID + `, ` + voterID + `, x'01' FROM seq`,
		}
	}
	statements := slices.Concat(
		[]string{
			`INSERT INTO users (id, kind) VALUES (1, 'bot'), (2, 'bot'), (3, 'bot')`,
			ownSeq + `INSERT INTO users (id, kind) SELECT 1000 + n, 'bot' FROM seq`,
			otherSeq + `INSERT INTO users (id, kind) SELECT n, 'bot' FROM seq`,
			`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
				VALUES (1, 1, 1, 1, 'image/jpeg', 'photo', 1, 'photo', 10, 10, '["send_photos"]')`,
			`INSERT INTO polls (id, creator_id, random_id, source_local_id, question) VALUES (1, 1, 1, 1, 'q'), (2, 1, 2, 2, 'q'), (3, 1, 3, 3, 'q')`,
			`INSERT INTO poll_options (poll_id, option, text, position) VALUES (1, x'01', 'a', 0), (3, x'01', 'a', 0)`,
			`INSERT INTO chats (id, title, creator_id) VALUES (1, 'chat', 1)`,
			`INSERT INTO chat_participants (chat_id, user_id, inviter_id) VALUES (1, 1, 1)`,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (1, 'group', 1, 1)`,
			`INSERT INTO channel_state (channel_id) VALUES (1)`,
			`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1)`,
			`INSERT INTO channel_messages (channel_id, local_id, from_id, message) VALUES (1, 1, 1, 'post'), (1, 2, 1, 'post')`,
			`INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, "out")
				VALUES (1, 900001, 2, 1, 1, 'm', 1), (1, 900002, 2, 1, 1, 'm', 1)`,
		},
		// The viewer belongs to as many groups as there are authors, each shared
		// with one of them.
		[]string{
			ownSeq + `INSERT INTO chats (id, title, creator_id) SELECT 1000 + n, 'sparse', 1 FROM seq`,
			ownSeq + `INSERT INTO chat_participants (chat_id, user_id, inviter_id) SELECT 1000 + n, 1, 1 FROM seq`,
			ownSeq + `INSERT INTO chat_participants (chat_id, user_id, inviter_id) SELECT 1000 + n, 1000 + n, 1 FROM seq`,
			ownSeq + `INSERT INTO channels (id, title, creator_id, megagroup) SELECT 1000 + n, 'sparse', 1, 1 FROM seq`,
			ownSeq + `INSERT INTO channel_state (channel_id) SELECT 1000 + n FROM seq`,
			ownSeq + `INSERT INTO channel_participants (channel_id, user_id) SELECT 1000 + n, 1 FROM seq`,
			ownSeq + `INSERT INTO channel_participants (channel_id, user_id) SELECT 1000 + n, 1000 + n FROM seq`,
		},
		peers(ownSeq, "1", "1000 + n"),
		peers(otherSeq, "n", "2"),
		messages(ownSeq, "1", "2"),
		messages(otherSeq, "3", "n"),
		votes(ownSeq, "1", "1000 + n"),
		votes(otherSeq, "3", "n"),
		[]string{
			ownSeq + `INSERT INTO message_reactions (owner_id, local_id, reactor_id, reaction) SELECT 1, 900001, 1000 + n, 'x' FROM seq`,
			otherSeq + `INSERT INTO message_reactions (owner_id, local_id, reactor_id, reaction) SELECT 1, 900002, n, 'x' FROM seq`,
			ownSeq + `INSERT INTO channel_message_reactions (channel_id, local_id, reactor_id, reaction) SELECT 1, 1, 1000 + n, 'x' FROM seq`,
			otherSeq + `INSERT INTO channel_message_reactions (channel_id, local_id, reactor_id, reaction) SELECT 1, 2, n, 'x' FROM seq`,
		},
	)
	for _, statement := range statements {
		if _, err := store.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("seed read path fixture %q: %v", statement, err)
		}
	}
	return store
}

// TestReadPathQueryCostFollowsOwnRows bounds each override the way indexes bound
// its Postgres query: unrelated rows never show in the cost, a fixed page stays
// fixed, and the rest grows at most linearly with the caller's rows or input.
func TestReadPathQueryCostFollowsOwnRows(t *testing.T) {
	const own, other = 100, 100
	base := readPathCostStore(t, own, other)
	moreOwn := readPathCostStore(t, 4*own, other)
	moreOther := readPathCostStore(t, own, 16*other)

	calendar := func(int) map[string]any {
		return map[string]any{
			"owner_id": int64(1), "peer_type": int64(1), "peer_id": int64(2),
			"offset_date": int64(0), "offset_id": int64(0), "lim": int64(10),
		}
	}
	oldCursor := func(n int) map[string]any {
		args := calendar(n)
		args["offset_date"] = int64(10)
		return args
	}
	forPeers := func(n int) map[string]any {
		types := strings.TrimSuffix(strings.Repeat("1,", n), ",")
		return map[string]any{
			"owner_id": int64(1), "peer_types": "[" + types + "]", "peer_ids": pairingArray(1001, n),
			"test_transaction_at_unix_micros": int64(math.MaxInt64),
		}
	}
	reactionPage := func(extra map[string]any) func(int) map[string]any {
		return func(int) map[string]any {
			args := map[string]any{"reaction": "", "offset_reactor_id": int64(0), "page_size": int64(10), "local_id": int64(1)}
			maps.Copy(args, extra)
			return args
		}
	}
	setReactions := func(column string) func(int) map[string]any {
		return func(int) map[string]any {
			return map[string]any{
				column: int64(1), "mode": "some", "reactions": `["x"]`,
				"allow_custom": int64(0), "custom_emoji_ids": "[]",
			}
		}
	}
	idCursor := func(offsetID func(n int) int, offsetDate int64) func(int) map[string]any {
		return func(n int) map[string]any {
			args := calendar(n)
			args["offset_id"] = int64(offsetID(n))
			args["offset_date"] = offsetDate
			return args
		}
	}
	low := func(int) int { return 11 }
	high := func(n int) int { return n - 5 }
	// Later than every message, so only the ID cursor narrows the range.
	const laterDate = int64(1_000_000)
	one := func(int) int { return 1 }
	ten := func(int) int { return 10 }
	each := func(n int) int { return n }
	for _, query := range []struct {
		name  string
		sql   string
		args  func(n int) map[string]any
		rows  func(n int) int
		fixed bool // cost must not grow with the caller's rows either
	}{
		{"HistoryPageAround", historyPageAroundSQL, func(int) map[string]any {
			return map[string]any{
				"owner_id": int64(1), "peer_type": int64(1), "peer_id": int64(2),
				"offset_id": int64(50), "add_offset": int64(-5), "lim": int64(10),
			}
		}, ten, true},
		{"SearchResultsCalendarCount", calendarCountSQL, calendar, one, false},
		{"SearchResultsCalendarPage", calendarPageSQL, calendar, ten, true},
		{"SearchResultsCalendarPeriods", calendarPeriodsSQL, calendar, one, false},
		// An old cursor must not walk the history newer than it.
		{"SearchResultsCalendarPageOldCursor", calendarPageSQL, oldCursor, ten, true},
		{"SearchResultsCalendarPeriodsOldCursor", calendarPeriodsSQL, oldCursor, one, true},
		// An ID cursor must not walk the history newer than it, with or without
		// a date bound that admits everything.
		{"SearchResultsCalendarPageLowID", calendarPageSQL, idCursor(low, 0), ten, true},
		{"SearchResultsCalendarPeriodsLowID", calendarPeriodsSQL, idCursor(low, 0), one, true},
		{"SearchResultsCalendarPageLowIDLaterDate", calendarPageSQL, idCursor(low, laterDate), ten, true},
		{"SearchResultsCalendarPeriodsLowIDLaterDate", calendarPeriodsSQL, idCursor(low, laterDate), one, true},
		// A cursor near the top must not sort the history older than it.
		{"SearchResultsCalendarPageHighID", calendarPageSQL, idCursor(high, 0), ten, true},
		{"SearchResultsCalendarPageHighIDLaterDate", calendarPageSQL, idCursor(high, laterDate), ten, true},
		{"SearchResultsCalendarPeriodsHighIDOldDate", calendarPeriodsSQL, idCursor(high, 10), one, true},
		{"ChannelHistoryUsersForViewer", channelHistoryUsersSQL, func(n int) map[string]any {
			return map[string]any{
				"viewer_id": int64(1), "ids": pairingArray(1001, n),
				"test_transaction_at_unix_micros": int64(math.MaxInt64),
			}
		}, each, false},
		{"CloudDraftsForPeers", cloudDraftsForPeersSQL, forPeers, each, false},
		{"DialogUnreadMarksForPeers", unreadMarksForPeersSQL, forPeers, each, false},
		{"PollIDsForMessageCopies", pollIDsForCopiesSQL, func(n int) map[string]any {
			owners := strings.TrimSuffix(strings.Repeat("1,", n), ",")
			return map[string]any{"owner_ids": "[" + owners + "]", "local_ids": pairingArray(1, n)}
		}, one, false},
		{"PollVotersPage", pollVotersPageSQL, func(int) map[string]any {
			return map[string]any{
				"poll_id": int64(1), "option": []byte{}, "has_cursor": int64(0),
				"cursor_at": int64(math.MaxInt64), "cursor_user_id": int64(0), "lim": int64(10),
			}
		}, ten, false},
		{"MessageReactionListForOwner", messageReactionListSQL, reactionPage(map[string]any{
			"owner_id": int64(1), "chat_id": int64(1), "local_id": int64(900001),
		}), ten, false},
		{"ChannelMessageReactionListForMember", channelReactionListSQL, reactionPage(map[string]any{
			"user_id": int64(1), "channel_id": int64(1),
		}), ten, false},
		{"SetChannelAvailableReactions", setChannelReactionsSQL, setReactions("channel_id"), one, true},
		{"SetChatAvailableReactions", setChatReactionsSQL, setReactions("chat_id"), one, true},
	} {
		t.Run(query.name, func(t *testing.T) {
			measure := func(store *DB, n int) int {
				rows, steps := pairingSteps(t, store, query.sql, query.args(n))
				if rows != query.rows(n) {
					t.Fatalf("rows = %d, want %d", rows, query.rows(n))
				}
				return steps
			}
			small := measure(base, own)
			grown := measure(moreOwn, 4*own)
			crowded := measure(moreOther, own)
			slack := small/4 + 10
			if query.fixed && grown > small+slack {
				t.Errorf("VM steps grew from %d to %d for four times the own rows of a fixed page", small, grown)
			}
			// Four times the caller's rows: about four times the steps when
			// linear, about sixteen when quadratic.
			if grown >= 6*small {
				t.Errorf("VM steps grew from %d to %d for four times the own rows", small, grown)
			}
			// Sixteen times the unrelated rows must not show: a table scan would.
			if crowded > small+slack {
				t.Errorf("VM steps grew from %d to %d for sixteen times the unrelated rows", small, crowded)
			}
		})
	}
}

// Access is checked before reactions are read, so the reactions on a post the
// viewer cannot read cost nothing.
func TestChannelReactionsByPostsCostIgnoresHiddenPosts(t *testing.T) {
	for _, hidden := range []struct{ name, statement string }{
		{"BelowHistoryFloor", `UPDATE channel_participants SET available_min_id = 1`},
		{"Banned", `UPDATE channel_participants SET banned_until = 9000000000000000`},
		{"Expired", `UPDATE channel_messages SET expires_at = 1`},
		{"Deleted", `UPDATE channel_messages SET deleted = 1`},
		{"NotAMember", `DELETE FROM channel_participants`},
	} {
		t.Run(hidden.name, func(t *testing.T) {
			measure := func(reactions int) int {
				store, err := Open(filepath.Join(t.TempDir(), "hidden-reactions.db"), make([]byte, 32), Options{})
				if err != nil {
					t.Fatalf("open SQLite store: %v", err)
				}
				t.Cleanup(func() {
					if err := store.Close(); err != nil {
						t.Errorf("close SQLite store: %v", err)
					}
				})
				seq := fmt.Sprintf(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d) `, reactions)
				for _, statement := range []string{
					seq + `INSERT INTO users (id, kind) SELECT n, 'bot' FROM seq`,
					`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (1, 'group', 1, 1)`,
					`INSERT INTO channel_state (channel_id) VALUES (1)`,
					`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1)`,
					`INSERT INTO channel_messages (channel_id, local_id, from_id, message) VALUES (1, 1, 1, 'post')`,
					seq + `INSERT INTO channel_message_reactions (channel_id, local_id, reactor_id, reaction)
						SELECT 1, 1, n, 'x' FROM seq`,
					hidden.statement,
				} {
					if _, err := store.ExecContext(t.Context(), statement); err != nil {
						t.Fatalf("seed hidden post %q: %v", statement, err)
					}
				}
				rows, steps := pairingSteps(t, store, channelReactionsByPostsSQL, map[string]any{
					"viewer_id": int64(1), "channel_ids": "[1]", "local_ids": "[1]",
				})
				if rows != 0 {
					t.Fatalf("rows = %d for a hidden post, want 0", rows)
				}
				return steps
			}
			few, many := measure(10), measure(1000)
			if many > few+few/4+10 {
				t.Errorf("VM steps grew from %d to %d for a hundred times the reactions", few, many)
			}
			t.Logf("VM steps: %d with 10 reactions, %d with 1000", few, many)
		})
	}
}

// A page of authors is matched against the viewer's groups, so the other groups
// those authors join must not show in the cost.
func TestChannelHistoryUsersCostIgnoresAuthorGroups(t *testing.T) {
	const authors = 100
	measure := func(t *testing.T, groups int) int {
		t.Helper()
		store, err := Open(filepath.Join(t.TempDir(), "author-groups.db"), make([]byte, 32), Options{})
		if err != nil {
			t.Fatalf("open SQLite store: %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		})
		authorSeq := fmt.Sprintf(`WITH RECURSIVE a(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM a WHERE n < %d) `, authors)
		pairs := fmt.Sprintf(`WITH RECURSIVE a(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM a WHERE n < %d),
			g(n) AS (SELECT 1001 UNION ALL SELECT n + 1 FROM g WHERE n < %d) `, authors, 1000+groups)
		groupSeq := fmt.Sprintf(`WITH RECURSIVE g(n) AS (SELECT 1001 UNION ALL SELECT n + 1 FROM g WHERE n < %d) `, 1000+groups)
		for _, statement := range []string{
			`INSERT INTO users (id, kind) VALUES (1, 'bot')`,
			authorSeq + `INSERT INTO users (id, kind) SELECT 1000 + n, 'bot' FROM a`,
			`INSERT INTO chats (id, title, creator_id) VALUES (1, 'shared', 1)`,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (1, 'shared', 1, 1)`,
			groupSeq + `INSERT INTO chats (id, title, creator_id) SELECT n, 'unrelated', 1 FROM g`,
			groupSeq + `INSERT INTO channels (id, title, creator_id, megagroup) SELECT n, 'unrelated', 1, 1 FROM g`,
			`INSERT INTO channel_state (channel_id) VALUES (1)`,
			groupSeq + `INSERT INTO channel_state (channel_id) SELECT n FROM g`,
			`INSERT INTO chat_participants (chat_id, user_id, inviter_id) VALUES (1, 1, 1)`,
			`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1)`,
			// Half of the authors share a group with the viewer.
			authorSeq + `INSERT INTO chat_participants (chat_id, user_id, inviter_id) SELECT 1, 1000 + n, 1 FROM a WHERE n <= 25`,
			authorSeq + `INSERT INTO channel_participants (channel_id, user_id) SELECT 1, 1000 + n FROM a WHERE n BETWEEN 26 AND 50`,
			pairs + `INSERT INTO chat_participants (chat_id, user_id, inviter_id) SELECT g.n, 1000 + a.n, 1 FROM a, g`,
			pairs + `INSERT INTO channel_participants (channel_id, user_id) SELECT g.n, 1000 + a.n FROM a, g`,
		} {
			if _, err := store.ExecContext(t.Context(), statement); err != nil {
				t.Fatalf("seed author groups fixture %q: %v", statement, err)
			}
		}
		rows, steps := pairingSteps(t, store, channelHistoryUsersSQL, map[string]any{
			"viewer_id": int64(1), "ids": pairingArray(1001, authors),
			"test_transaction_at_unix_micros": int64(math.MaxInt64),
		})
		if rows != authors {
			t.Fatalf("rows = %d, want %d", rows, authors)
		}
		return steps
	}
	small := measure(t, 25)
	grown := measure(t, 400)
	if grown > small+small/4+10 {
		t.Errorf("VM steps grew from %d to %d for sixteen times the authors' unrelated groups", small, grown)
	}
}

// Messages of one batch share a date. Walking them by date must not reread the
// ones already passed.
func TestCalendarCursorCostWithSharedDates(t *testing.T) {
	measure := func(t *testing.T, own int) int {
		t.Helper()
		store := readPathCostStore(t, own, 1)
		if _, err := store.ExecContext(t.Context(), `UPDATE messages SET date = 1000000 WHERE owner_id = 1`); err != nil {
			t.Fatalf("share one date: %v", err)
		}
		// A cursor in the middle keeps both ranges long.
		rows, steps := pairingSteps(t, store, calendarPageSQL, map[string]any{
			"owner_id": int64(1), "peer_type": int64(1), "peer_id": int64(2),
			"offset_date": int64(0), "offset_id": int64(own / 2), "lim": int64(10),
		})
		if rows != 10 {
			t.Fatalf("rows = %d, want 10", rows)
		}
		return steps
	}
	small := measure(t, 200)
	grown := measure(t, 800)
	if grown >= 6*small {
		t.Errorf("VM steps grew from %d to %d for four times the messages of one date", small, grown)
	}
}

// calendarCostStore holds the messages between users 1 and 2 that the statements
// add, on top of one stored photo, file 1.
func calendarCostStore(t *testing.T, statements ...string) *DB {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "calendar-cost.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	for _, statement := range append([]string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot'), (2, 'bot')`,
		`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
			VALUES (1, 1, 1, 1, 'image/jpeg', 'photo', 1, 'photo', 10, 10, '["send_photos"]')`,
	}, statements...) {
		if _, err := store.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("seed calendar fixture %q: %v", statement, err)
		}
	}
	return store
}

// calendarMessages inserts the messages with local ids from first to last, each
// dated by the date expression of its id n.
func calendarMessages(first, last int, date string, fileID int) string {
	return fmt.Sprintf(`WITH RECURSIVE seq(n) AS (SELECT %d UNION ALL SELECT n + 1 FROM seq WHERE n < %d)
		INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, date, message, "out", file_id)
		SELECT 1, n, 1, 2, 1, (%s) * 1000000, 'm', 1, %d FROM seq`, first, last, date, fileID)
}

// The calendar reads media only, so the text around it must not cost anything.
func TestCalendarCostIgnoresTextHistory(t *testing.T) {
	history := func(text int) *DB {
		return calendarCostStore(t,
			calendarMessages(1, text, "n", 0),
			calendarMessages(10001, 10020, "n", 1),
			calendarMessages(20001, 20000+text, "n", 0),
		)
	}
	small, grown := history(100), history(1600)
	cursors := []struct {
		name                 string
		offsetID, offsetDate int64
	}{
		{"first request", 0, 0},
		{"date", 0, 10015},
		{"low id", 10005, 0},
		{"high id", 10019, 0},
		{"low id and later date", 10005, 1_000_000},
		{"high id and date", 10019, 10015},
	}
	for _, query := range []struct {
		name string
		sql  string
	}{
		{"SearchResultsCalendarCount", calendarCountSQL},
		{"SearchResultsCalendarPage", calendarPageSQL},
		{"SearchResultsCalendarPeriods", calendarPeriodsSQL},
	} {
		for _, cursor := range cursors {
			t.Run(query.name+" "+cursor.name, func(t *testing.T) {
				args := map[string]any{
					"owner_id": int64(1), "peer_type": int64(1), "peer_id": int64(2),
					"offset_date": cursor.offsetDate, "offset_id": cursor.offsetID, "lim": int64(10),
				}
				wantRows, before := pairingSteps(t, small, query.sql, args)
				rows, after := pairingSteps(t, grown, query.sql, args)
				if rows != wantRows || rows == 0 {
					t.Fatalf("rows = %d and %d, want the same media", wantRows, rows)
				}
				if after > before+before/4+10 {
					t.Errorf("VM steps grew from %d to %d for sixteen times the text", before, after)
				}
			})
		}
	}
}

// A page below an ID cursor must not stop choosing the ID index at the first
// match by date: the rest of the page can lie past every newer ID.
func TestCalendarPageCostWithLateDatesBelowCursor(t *testing.T) {
	for _, fixture := range []struct {
		name     string
		offsetID int64
		seed     func(newer int) []string
	}{
		{"one late photo", 11, func(newer int) []string {
			return []string{
				calendarMessages(1, 10+newer, "n", 1),
				`UPDATE messages SET date = 1000000000000 WHERE local_id = 10`,
			}
		}},
		// Late rows the page does not show must not count towards filling it.
		{"late deleted photos", 21, func(newer int) []string {
			return []string{
				calendarMessages(1, 20+newer, "n", 1),
				`UPDATE messages SET date = 1000000000000 + local_id, deleted = 1 WHERE local_id BETWEEN 11 AND 20`,
			}
		}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			measure := func(newer int) int {
				rows, steps := pairingSteps(t, calendarCostStore(t, fixture.seed(newer)...), calendarPageSQL, map[string]any{
					"owner_id": int64(1), "peer_type": int64(1), "peer_id": int64(2),
					"offset_date": int64(0), "offset_id": fixture.offsetID, "lim": int64(10),
				})
				if rows != 10 {
					t.Fatalf("rows = %d, want 10", rows)
				}
				return steps
			}
			small, grown := measure(100), measure(1600)
			if grown > small+small/4+10 {
				t.Errorf("VM steps grew from %d to %d for sixteen times the newer photos", small, grown)
			}
		})
	}
}
