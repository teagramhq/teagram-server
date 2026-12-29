package sqlite

import (
	_ "embed"
	"fmt"
	"math"
	"path/filepath"
	"testing"
)

var (
	//go:embed queries/SearchGlobalMediaText.sql
	searchGlobalMediaTextSQL string
	//go:embed queries/SearchGlobalDocuments.sql
	searchGlobalDocumentsSQL string
	//go:embed queries/SearchGlobalPhotoVideos.sql
	searchGlobalPhotoVideosSQL string
	//go:embed queries/SearchGlobalGifs.sql
	searchGlobalGifsSQL string
	//go:embed queries/SearchGlobalVoices.sql
	searchGlobalVoicesSQL string
	//go:embed queries/SearchGlobalMusic.sql
	searchGlobalMusicSQL string
	//go:embed queries/SearchGlobalLinks.sql
	searchGlobalLinksSQL string
)

// A tab with several words walks the postings of the rarest one in each chat and
// channel: a word the account does not have, or has far less often than another,
// costs the same however many messages hold the longer word, also when the rarer
// word is itself held by over a thousand messages.
func TestMediaTextSearchCostFollowsTheRarestWord(t *testing.T) {
	ctx := t.Context()
	steps := func(common int) (absent, rare int) {
		db, err := Open(filepath.Join(t.TempDir(), "media-text-cost.db"), testKey(), Options{})
		if err != nil {
			t.Fatalf("open database: %v", err)
		}
		t.Cleanup(func() { closeTestDB(t, db) })
		leanSeed(t, db)
		for _, seed := range []string{
			`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
			`INSERT INTO users (id, kind) VALUES (1, 'human'), (2, 'human')`,
			`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights)
			 VALUES (7, 2, 1, 1, 'text/plain', 'file.txt', true, '[]')`,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (9, 'Cost', 2, false)`,
			`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES (9, 1, 1)`,
			`INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id) VALUES (9, 1, 0, 1, 0)`,
		} {
			if _, err := db.ExecContext(ctx, seed); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
		// Every numbered message has the long word, and three of each kind of
		// chat the short one too. 1,100 more in each have the short word alone.
		numbers := fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)`, common)
		const shortAlone = `WITH RECURSIVE n(i) AS (SELECT 100001 UNION ALL SELECT i + 1 FROM n WHERE i < 101100)`
		for _, seed := range []string{
			numbers + ` INSERT INTO messages (owner_id, local_id, peer_id, peer_type, from_id, message, out, file_id)
			 SELECT 1, i, 2, 1, 2, CASE WHEN i <= 3 THEN 'quarterly fox' ELSE 'quarterly' END, false, 7 FROM n`,
			numbers + ` INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id)
			 SELECT 9, i, 2, CASE WHEN i <= 3 THEN 'quarterly fox' ELSE 'quarterly' END, 7 FROM n`,
			shortAlone + ` INSERT INTO messages (owner_id, local_id, peer_id, peer_type, from_id, message, out, file_id)
			 SELECT 1, i, 2, 1, 2, 'fox', false, 7 FROM n`,
			shortAlone + ` INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id)
			 SELECT 9, i, 2, 'fox', 7 FROM n`,
		} {
			if _, err := db.ExecContext(ctx, seed); err != nil {
				t.Fatalf("seed messages: %v", err)
			}
		}
		search := func(query string, want int) int {
			rows, used := pairingSteps(t, db, searchGlobalMediaTextSQL, map[string]any{
				"owner_id": int64(1), "query": query, "tags": "[1]", "has_cursor": int64(0),
				"tie_lo": int64(math.MaxInt64), "tie_hi": int64(math.MaxInt64),
				"offset_peer_type": int64(0), "offset_peer_id": int64(0), "offset_id": int64(0), "lim": int64(20),
			})
			if rows != want {
				t.Fatalf("%q returns %d rows, want %d", query, rows, want)
			}
			return used
		}
		return search("quarterly zz", 0), search("quarterly fox", 6)
	}

	// The long word is the more common one at both sizes.
	absentSmall, rareSmall := steps(1200)
	absentLarge, rareLarge := steps(2400)
	t.Logf("VM steps with 1,200 and 2,400 messages holding the long word: absent word %d and %d, rarer word %d and %d",
		absentSmall, absentLarge, rareSmall, rareLarge)
	const slack = 200
	if absentLarge > absentSmall+slack || rareLarge > rareSmall+slack {
		t.Errorf("cost grows with the messages that do not match: absent word %d to %d steps, rare word %d to %d",
			absentSmall, absentLarge, rareSmall, rareLarge)
	}
}

// The counts that pick the word to walk follow every way a posting changes.
func TestMediaSearchPostingCountsFollowTheMessages(t *testing.T) {
	ctx := t.Context()
	db, err := Open(filepath.Join(t.TempDir(), "media-counts.db"), testKey(), Options{})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { closeTestDB(t, db) })
	for _, step := range []string{
		`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
		`INSERT INTO users (id, kind) VALUES (1, 'human'), (2, 'human')`,
		`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights)
		 VALUES (7, 2, 1, 1, 'text/plain', 'file.txt', true, '[]')`,
		`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (9, 'Counts', 2, false)`,
		`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES (9, 1, 1)`,
		`INSERT INTO messages (owner_id, local_id, peer_id, peer_type, from_id, message, out, file_id)
		 VALUES (1, 1, 2, 1, 2, 'red fox', false, 7), (1, 2, 2, 1, 2, 'red fox www.example.org', false, 7),
		        (1, 3, 2, 1, 2, 'red hen', false, 7)`,
		`INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id)
		 VALUES (9, 1, 2, 'red fox', 7), (9, 2, 2, 'red hen', 7)`,
		`UPDATE messages SET message = 'grey owl' WHERE owner_id = 1 AND local_id = 1`,
		`UPDATE messages SET deleted = true WHERE owner_id = 1 AND local_id = 2`,
		`DELETE FROM messages WHERE owner_id = 1 AND local_id = 3`,
		`UPDATE channel_messages SET message = 'grey owl' WHERE channel_id = 9 AND local_id = 1`,
		`UPDATE channel_messages SET deleted = true WHERE channel_id = 9 AND local_id = 2`,
	} {
		if _, err := db.ExecContext(ctx, step); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		for name, query := range map[string]string{
			"owned": `WITH actual AS (
				SELECT owner_id, tag, lexeme, scope, count(*) AS postings
				FROM _sqlite_media_search_postings GROUP BY 1, 2, 3, 4)
			SELECT (SELECT count(*) FROM (SELECT * FROM actual EXCEPT SELECT * FROM _sqlite_media_search_counts))
			     + (SELECT count(*) FROM (SELECT * FROM _sqlite_media_search_counts EXCEPT SELECT * FROM actual))`,
			"channel": `WITH actual AS (
				SELECT channel_id, tag, lexeme, count(*) AS postings
				FROM _sqlite_channel_media_search_postings GROUP BY 1, 2, 3)
			SELECT (SELECT count(*) FROM (SELECT * FROM actual EXCEPT SELECT * FROM _sqlite_channel_media_search_counts))
			     + (SELECT count(*) FROM (SELECT * FROM _sqlite_channel_media_search_counts EXCEPT SELECT * FROM actual))`,
		} {
			var wrong int
			if err := db.QueryRowContext(ctx, query).Scan(&wrong); err != nil {
				t.Fatalf("compare %s counts: %v", name, err)
			}
			if wrong != 0 {
				t.Fatalf("after %s: %d %s counts are wrong", step, wrong, name)
			}
		}
	}
	// What is left is the two edited rows, a document each with two words.
	var owned, posts int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM _sqlite_media_search_counts),
		(SELECT count(*) FROM _sqlite_channel_media_search_counts)`).Scan(&owned, &posts); err != nil {
		t.Fatalf("read counts: %v", err)
	}
	if owned != 2 || posts != 2 {
		t.Fatalf("count rows = %d owned and %d channel, want 2 and 2", owned, posts)
	}
}

// A member who joins right after a channel filled with files pays nothing for
// them, also when a post above the floor is dated before all of them: no
// filter's steps grow with the hidden posts, and a text no post has looks up no
// message.
func TestMediaSearchCostDoesNotGrowWithHiddenHistory(t *testing.T) {
	ctx := t.Context()
	steps := func(hidden int) map[string]int {
		db, err := Open(filepath.Join(t.TempDir(), "media-hidden-cost.db"), testKey(), Options{})
		if err != nil {
			t.Fatalf("open database: %v", err)
		}
		t.Cleanup(func() { closeTestDB(t, db) })
		leanSeed(t, db)
		// Hidden posts match every filter; the visible ones match none, and the
		// last of them is dated before the hidden ones.
		for _, seed := range []string{
			`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
			`INSERT INTO users (id, kind) VALUES (1, 'human'), (2, 'human')`,
			`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights, media_kind, width, height)
			 VALUES (7, 2, 1, 1, 'video/mp4', 'all.mp4', true,
			         '["send_videos","send_gifs","send_voices","send_audios"]', 'document', NULL, NULL),
			        (8, 2, 2, 1, 'image/jpeg', 'photo.jpg', true, '["send_photos"]', 'photo', 16, 16)`,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (9, 'Hidden', 2, false)`,
			`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES (9, 1, 1)`,
			fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
			 INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date)
			 SELECT 9, i, 2, 'www.example.org', 7 + (i %% 2), sqlite_now_unix_micros() - 3600000000 + i FROM n`, hidden),
			fmt.Sprintf(`INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id)
			 VALUES (9, 1, 0, 1, %d)`, hidden),
			fmt.Sprintf(`INSERT INTO channel_messages (channel_id, local_id, from_id, message)
			 VALUES (9, %d, 2, 'hello'), (9, %d, 2, 'hello'), (9, %d, 2, 'hello')`, hidden+1, hidden+2, hidden+3),
			fmt.Sprintf(`INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			 VALUES (9, %d, 2, 'late', sqlite_now_unix_micros() - 7200000000)`, hidden+4),
		} {
			if _, err := db.ExecContext(ctx, seed); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
		values := map[string]any{
			"owner_id": int64(1), "query": "zzz", "tags": "[1,2,3,4,5,7,8]", "want_photo": int64(1), "want_video": int64(1),
			"has_cursor": int64(0), "tie_lo": int64(math.MaxInt64), "tie_hi": int64(math.MaxInt64),
			"offset_peer_type": int64(0), "offset_peer_id": int64(0), "offset_id": int64(0), "lim": int64(20),
		}
		out := map[string]int{}
		for name, query := range map[string]string{
			"document": searchGlobalDocumentsSQL, "photo_video": searchGlobalPhotoVideosSQL,
			"gif": searchGlobalGifsSQL, "voice": searchGlobalVoicesSQL, "music": searchGlobalMusicSQL,
			"link": searchGlobalLinksSQL, "absent word": searchGlobalMediaTextSQL,
		} {
			rows, used := pairingSteps(t, db, query, values)
			if rows != 0 {
				t.Fatalf("%s with %d hidden posts returns %d rows, want none", name, hidden, rows)
			}
			out[name] = used
		}
		return out
	}

	few, many := steps(100), steps(1000)
	t.Logf("VM steps with 100 and 1,000 hidden posts: %v and %v", few, many)
	for name, used := range many {
		if used > few[name]+200 {
			t.Errorf("%s takes %d VM steps past 100 hidden posts and %d past 1,000", name, few[name], used)
		}
	}
}

// A member who joined long ago pays nothing for expired files waiting for the
// sweeper, also when they are all within the skew of the oldest date still alive.
func TestMediaSearchCostDoesNotGrowWithExpiredHistory(t *testing.T) {
	ctx := t.Context()
	steps := func(expired int) map[string]int {
		db, err := Open(filepath.Join(t.TempDir(), "media-expired-cost.db"), testKey(), Options{})
		if err != nil {
			t.Fatalf("open database: %v", err)
		}
		t.Cleanup(func() { closeTestDB(t, db) })
		leanSeed(t, db)
		// The hidden history and the join are ten days old; one post is dated three
		// days behind the one before it; the rest expired an hour ago.
		for _, seed := range []string{
			`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
			`INSERT INTO users (id, kind) VALUES (1, 'human'), (2, 'human')`,
			`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights, media_kind, width, height)
			 VALUES (7, 2, 1, 1, 'video/mp4', 'all.mp4', true,
			         '["send_videos","send_gifs","send_voices","send_audios"]', 'document', NULL, NULL),
			        (8, 2, 2, 1, 'image/jpeg', 'photo.jpg', true, '["send_photos"]', 'photo', 16, 16)`,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (9, 'Expired', 2, false)`,
			`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES (9, 1, 1)`,
			`INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			 VALUES (9, 1, 2, 'old', sqlite_now_unix_micros() - 864000000000)`,
			`INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id) VALUES (9, 1, 0, 1, 1)`,
			`INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			 VALUES (9, 2, 2, 'new', sqlite_now_unix_micros() - 3600000000)`,
			`INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			 VALUES (9, 3, 2, 'late', sqlite_now_unix_micros() - 259200000000)`,
			fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d),
			 clock(now) AS MATERIALIZED (SELECT sqlite_now_unix_micros())
			 INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date, ttl_period, expires_at)
			 SELECT 9, 3 + i, 2, 'www.example.org', 7 + (i %% 2), now - 90000000000 + i, 86400, now - 3600000000 + i
			 FROM n, clock`, expired),
		} {
			if _, err := db.ExecContext(ctx, seed); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
		values := map[string]any{
			"owner_id": int64(1), "want_photo": int64(1), "want_video": int64(1),
			"has_cursor": int64(0), "tie_lo": int64(math.MaxInt64), "tie_hi": int64(math.MaxInt64),
			"offset_peer_type": int64(0), "offset_peer_id": int64(0), "offset_id": int64(0), "lim": int64(20),
		}
		used := map[string]int{}
		for name, query := range map[string]string{
			"documents": searchGlobalDocumentsSQL, "photos and videos": searchGlobalPhotoVideosSQL,
			"gifs": searchGlobalGifsSQL, "voices": searchGlobalVoicesSQL, "music": searchGlobalMusicSQL,
			"links": searchGlobalLinksSQL,
		} {
			rows, n := pairingSteps(t, db, query, values)
			if rows != 0 {
				t.Fatalf("%s returns %d rows of expired posts", name, rows)
			}
			used[name] = n
		}
		return used
	}

	few, many := steps(100), steps(1000)
	t.Logf("VM steps with 100 and 1,000 expired posts: %v and %v", few, many)
	for name, used := range many {
		if used > few[name]+200 {
			t.Errorf("%s: %d VM steps past 100 expired posts, %d past 1,000", name, few[name], used)
		}
	}
}

// A member who joined long ago pays nothing for the files already served: not
// when a post dated before all of them leaves no date to bound their ids by, and
// not for the posts that followed the join within the date skew.
func TestMediaSearchCostDoesNotGrowWithNewerPosts(t *testing.T) {
	ctx := t.Context()
	steps := func(files int) map[string]int {
		db, err := Open(filepath.Join(t.TempDir(), "media-newer-cost.db"), testKey(), Options{})
		if err != nil {
			t.Fatalf("open database: %v", err)
		}
		t.Cleanup(func() { closeTestDB(t, db) })
		leanSeed(t, db)
		for _, seed := range []string{
			`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
			`INSERT INTO users (id, kind) VALUES (1, 'human'), (2, 'human')`,
			`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights, media_kind, width, height)
			 VALUES (7, 2, 1, 1, 'video/mp4', 'all.mp4', true,
			         '["send_videos","send_gifs","send_voices","send_audios"]', 'document', NULL, NULL),
			        (8, 2, 2, 1, 'image/jpeg', 'photo.jpg', true, '["send_photos"]', 'photo', 16, 16)`,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (9, 'Newer', 2, false)`,
			fmt.Sprintf(`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES (9, 1, %d)`, files+105),
			// The hidden history and the join are ten days old.
			`INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			 VALUES (9, 3, 2, 'old', sqlite_now_unix_micros() - 864000000000)`,
			`INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id) VALUES (9, 1, 0, 1, 3)`,
			`WITH RECURSIVE n(i) AS (SELECT 4 UNION ALL SELECT i + 1 FROM n WHERE i < 103)
			 INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			 SELECT 9, i, 2, 'hello', (SELECT date FROM channel_messages WHERE channel_id = 9 AND local_id = 3) + i FROM n`,
			// A day old files that match every filter, a millisecond apart.
			fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d),
			 clock(now) AS MATERIALIZED (SELECT sqlite_now_unix_micros())
			 INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date)
			 SELECT 9, 103 + i, 2, 'www.example.org', 7 + (i %% 2), now - 86400000000 + i * 1000 FROM n, clock`, files),
			fmt.Sprintf(`INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			 SELECT 9, %d, 2, 'late', date - 1000000 FROM channel_messages WHERE channel_id = 9 AND local_id = 104`, files+104),
		} {
			if _, err := db.ExecContext(ctx, seed); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
		used := map[string]int{}
		for name, query := range map[string]string{
			"documents": searchGlobalDocumentsSQL, "photos and videos": searchGlobalPhotoVideosSQL,
			"gifs": searchGlobalGifsSQL, "voices": searchGlobalVoicesSQL, "music": searchGlobalMusicSQL,
			"links": searchGlobalLinksSQL,
		} {
			// Behind the oldest file the filter matches.
			kind := map[string]int{"documents": 2, "photos and videos": 5, "gifs": 8, "voices": 48, "music": 64, "links": 127}[name]
			var oldest, date int64
			if err := db.QueryRowContext(ctx,
				`SELECT local_id, date FROM channel_messages
				 WHERE channel_id = 9 AND (media_kinds & ?) <> 0 ORDER BY local_id LIMIT 1`, kind).Scan(&oldest, &date); err != nil {
				t.Fatalf("oldest %s: %v", name, err)
			}
			rows, n := pairingSteps(t, db, query, map[string]any{
				"owner_id": int64(1), "want_photo": int64(1), "want_video": int64(1),
				"has_cursor": int64(1), "tie_lo": date, "tie_hi": date,
				"offset_peer_type": int64(3), "offset_peer_id": int64(9), "offset_id": oldest, "lim": int64(20),
			})
			if rows != 0 {
				t.Fatalf("%s returns %d rows behind the oldest match", name, rows)
			}
			used[name] = n
		}
		return used
	}

	few, many := steps(100), steps(1000)
	t.Logf("VM steps with 100 and 1,000 newer files: %v and %v", few, many)
	for name, used := range many {
		if used > few[name]+200 {
			t.Errorf("%s: %d VM steps past 100 newer files, %d past 1,000", name, few[name], used)
		}
	}
}

// leanSeed removes the triggers a media search never reads behind, for a test
// that seeds in bulk and writes any lifetime itself. They multiply the cost of
// a seeded row: the lifetime stamp alone updates it and so runs every index
// trigger again. Under the race detector that is minutes per test.
func leanSeed(t *testing.T, db *DB) {
	t.Helper()
	for _, name := range []string{
		"messages_stamp_history_ttl", "channel_messages_stamp_history_ttl",
		"messages_search_postings_after_insert", "channel_messages_search_postings_after_insert",
		"messages_search_fts_after_insert", "channel_messages_search_fts_after_insert",
		"channel_messages_post_summary_insert", "channel_messages_dialog_ttl_expiry_after_insert",
		"channel_messages_custom_emoji_references_after_insert",
	} {
		if _, err := db.ExecContext(t.Context(), `DROP TRIGGER `+name); err != nil {
			t.Fatalf("drop %s: %v", name, err)
		}
	}
}
