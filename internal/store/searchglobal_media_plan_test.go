package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

// statementCapture records the statement a generated query would send.
type statementCapture struct {
	sql  string
	args []any
}

var errStatementCaptured = errors.New("statement captured")

func (c *statementCapture) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errStatementCaptured
}

func (c *statementCapture) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.sql, c.args = sql, args
	return nil, errStatementCaptured
}

func (c *statementCapture) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

type mediaPlanNode struct {
	NodeType     string          `json:"Node Type"`
	RelationName string          `json:"Relation Name"`
	IndexName    string          `json:"Index Name"`
	Alias        string          `json:"Alias"`
	Rows         float64         `json:"Actual Rows"`
	Loops        float64         `json:"Actual Loops"`
	Filtered     float64         `json:"Rows Removed by Filter"`
	Rechecked    float64         `json:"Rows Removed by Index Recheck"`
	Hit          int             `json:"Shared Hit Blocks"`
	Read         int             `json:"Shared Read Blocks"`
	Plans        []mediaPlanNode `json:"Plans"`
}

// messageAccess sums what a plan read from the two message tables, and lists
// how it read them.
func (n mediaPlanNode) messageAccess(rows *float64, access *[]string) {
	// The lookups that turn a date into a post id (expired, newer, older) are
	// bounded on their own: each reads one post.
	if n.RelationName == "messages" || n.RelationName == "channel_messages" {
		if strings.HasPrefix(n.Alias, "expired") || strings.HasPrefix(n.Alias, "newer") || strings.HasPrefix(n.Alias, "older") {
			if read := n.Rows + n.Filtered + n.Rechecked; read > 1 {
				*rows += read * n.Loops
			}
		} else if !strings.HasSuffix(n.IndexName, "_pkey") {
			*rows += (n.Rows + n.Filtered + n.Rechecked) * n.Loops
		}
		if n.Loops > 0 {
			*access = append(*access, fmt.Sprintf("%s %s %s loops=%.0f", n.NodeType, n.RelationName, n.IndexName, n.Loops))
		}
	}
	for _, child := range n.Plans {
		child.messageAccess(rows, access)
	}
}

// messageScans lists the nodes of a plan that read the message tables.
func (n mediaPlanNode) messageScans() []mediaPlanNode {
	var out []mediaPlanNode
	if n.RelationName == "messages" || n.RelationName == "channel_messages" {
		out = append(out, n)
	}
	for _, child := range n.Plans {
		out = append(out, child.messageScans()...)
	}
	return out
}

// assertSQLiteSearchGlobalMediaPlans checks that SQLite reads each source of
// each filter through its partial index, seeking by lifetime and date so that
// expired rows are outside the range.
func assertSQLiteSearchGlobalMediaPlans(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	s := open(t)
	values := map[string]any{
		"owner_id": int64(1), "has_cursor": false, "want_photo": true, "want_video": true,
		"tie_lo": time.Unix(0, 0), "tie_hi": time.Now(),
		"offset_peer_type": int16(0), "offset_peer_id": int64(0), "offset_id": int64(0), "lim": int32(20),
	}
	assertSQLiteSearchGlobalMediaTextPlan(t, ctx, s)
	for file, kinds := range map[string][]string{
		"SearchGlobalDocuments": {"document"}, "SearchGlobalPhotoVideos": {"photo", "video"},
		"SearchGlobalGifs": {"gif"}, "SearchGlobalVoices": {"voice"},
		"SearchGlobalMusic": {"music"}, "SearchGlobalLinks": {"link"},
	} {
		details := explainSQLiteQuery(t, ctx, s, file, values)
		plan := strings.Join(details, "\n")
		for _, kind := range kinds {
			for _, access := range []string{
				"messages_private_" + kind + "_idx (owner_id=? AND ttl_period=? AND date>? AND date<?)",
				"messages_group_" + kind + "_idx (owner_id=? AND peer_id=? AND ttl_period=? AND date>? AND date<?)",
				"channel_messages_" + kind + "_idx (channel_id=? AND ttl_period=? AND date>? AND date<?)",
			} {
				if !strings.Contains(plan, access) {
					t.Errorf("%s does not read %q:\n%s", file, access, plan)
				}
			}
		}
		// The rows picked by the indexes are read back one by one, never by
		// walking the account's messages once per chat.
		for _, line := range details {
			if strings.HasPrefix(line, "SCAN m ") || strings.HasPrefix(line, "SCAN cm ") || line == "SCAN m" || line == "SCAN cm" ||
				strings.HasPrefix(line, "SCAN hit ") || line == "SCAN hit" ||
				strings.HasPrefix(line, "SEARCH hit ") && !strings.Contains(line, "USING INTEGER PRIMARY KEY (rowid=?)") {
				t.Errorf("%s reads a message table by %q:\n%s", file, line, plan)
			}
		}
	}
}

// assertSQLiteSearchGlobalMediaTextPlan checks that SQLite reaches the rows of
// a text page through the live ranges of one word's postings, never by walking a
// message table.
func assertSQLiteSearchGlobalMediaTextPlan(t *testing.T, ctx context.Context, s *store.Store) {
	t.Helper()
	details := explainSQLiteQuery(t, ctx, s, "SearchGlobalMediaText", map[string]any{
		"owner_id": int64(1), "query": "quokka", "tags": "[1]", "has_cursor": false,
		"tie_lo": time.Unix(0, 0), "tie_hi": time.Now(),
		"offset_peer_type": int16(0), "offset_peer_id": int64(0), "offset_id": int64(0), "lim": int32(20),
	})
	plan := strings.Join(details, "\n")
	for _, access := range []string{
		"SEARCH p USING PRIMARY KEY (owner_id=? AND tag=? AND lexeme=? AND scope=? AND ttl_period=? AND date>? AND date<?)",
		"SEARCH p USING PRIMARY KEY (channel_id=? AND tag=? AND lexeme=? AND ttl_period=? AND local_id>?)",
		"SEARCH m USING INDEX sqlite_autoindex_messages_1 (owner_id=? AND local_id=?)",
		"SEARCH cm USING INDEX sqlite_autoindex_channel_messages_1 (channel_id=? AND local_id=?)",
	} {
		if !strings.Contains(plan, access) {
			t.Errorf("the text query does not read %q:\n%s", access, plan)
		}
	}
}

// explainSQLiteQuery returns the query plan lines of a SQLite override.
func explainSQLiteQuery(t *testing.T, ctx context.Context, s *store.Store, name string, values map[string]any) []string {
	t.Helper()
	source, err := os.ReadFile("sqlite/queries/" + name + ".sql")
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	argument := regexp.MustCompile(`sqlc\.arg\(([a-z_]+)\)`)
	matches := argument.FindAllStringSubmatch(string(source), -1)
	args := make([]any, len(matches))
	for i, match := range matches {
		args[i] = values[match[1]]
	}
	rows, err := store.QueryStoreSQLForTest(ctx, s,
		"EXPLAIN QUERY PLAN "+argument.ReplaceAllString(string(source), "?"), args...)
	if err != nil {
		t.Fatalf("explain %s: %v", name, err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan %s plan: %v", name, err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read %s plan: %v", name, err)
	}
	return details
}

// A media tab reads the rows it serves, not the account: every filter reads its
// own partial indexes, whether the account has no match at all, has only
// expired matches, has its links among many messages, or follows very many
// channels, on the first page and on a page deep behind a cursor.
func TestSearchGlobalMediaPlansReadOnlyThePage(t *testing.T) {
	t.Parallel()
	if os.Getenv("TG_DIALECT") == "sqlite" {
		assertSQLiteSearchGlobalMediaPlans(t)
		return
	}
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s := openStore(t, dsn)
	caller := mustUser(t, s, "+15551348301")
	peer := mustUser(t, s, "+15551348302")
	chat, err := s.CreateChat(ctx, peer.ID, "Plans", []int64{caller.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) }) //nolint:errcheck // best-effort close

	// A large account whose every file is a photo, with 20 links among its
	// messages, and 500 channels of 40 photo posts each.
	const channels, postsPerChannel, links, liveVoices = 500, 40, 20, 5
	for _, seed := range []struct {
		sql  string
		args []any
	}{
		{sql: `ALTER TABLE messages DISABLE TRIGGER messages_search_postings_after_insert`},
		{sql: `ALTER TABLE channel_messages DISABLE TRIGGER channel_messages_summary_maintain`},
		{sql: `INSERT INTO files (uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
		       VALUES ($1, 1, 1, 'image/jpeg', 'photo.jpg', true, 'photo', 16, 16, ARRAY['send_photos'])`, args: []any{peer.ID}},
		{sql: `INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, file_id, date)
		       SELECT $1, 1000 + n, 1, $2, $2, 'plan photo', false, (SELECT max(id) FROM files),
		              now() - make_interval(secs => 100000 - n)
		       FROM generate_series(1, 40000) AS n`, args: []any{caller.ID, peer.ID}},
		{sql: `INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, file_id, date)
		       SELECT $1, 100000 + n, 2, $2, $3, 'plan photo', false, (SELECT max(id) FROM files),
		              now() - make_interval(secs => 100000 - n)
		       FROM generate_series(1, 20000) AS n`, args: []any{caller.ID, chat.ID, peer.ID}},
		{sql: `INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, date)
		       SELECT $1, 200000 + n, 1, $2, $2,
		              CASE WHEN n % 1000 = 0 THEN 'see https://example.org/x' ELSE 'plain words only' END,
		              false, now() - make_interval(secs => 100000 - n)
		       FROM generate_series(1, $3::int * 1000) AS n`, args: []any{caller.ID, peer.ID, links}},
		{sql: `INSERT INTO channels (id, title, creator_id)
		       SELECT 7000000 + n, 'Plan channel', $1 FROM generate_series(1, $2::int) AS n`, args: []any{peer.ID, channels}},
		// Above every id seeded below, as posting would have left it.
		{sql: `INSERT INTO channel_state (channel_id, next_local_id) SELECT 7000000 + n, 2000 FROM generate_series(1, $1::int) AS n`, args: []any{channels}},
		{sql: `INSERT INTO channel_participants (channel_id, user_id, available_min_id)
		       SELECT 7000000 + n, $1, CASE WHEN n % 2 = 0 THEN 110 ELSE 0 END
		       FROM generate_series(1, $2::int) AS n`, args: []any{caller.ID, channels}},
		// Disappearing media the sweeper has not reached yet: a large corpus of
		// expired documents of every lifetime in the private chat, the group and
		// every channel, and a few live voice messages.
		{sql: `ALTER TABLE messages DISABLE TRIGGER messages_stamp_history_ttl`},
		{sql: `ALTER TABLE channel_messages DISABLE TRIGGER channel_messages_stamp_history_ttl`},
		{sql: `INSERT INTO files (uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights)
		       VALUES ($1, 2, 1, 'text/plain', 'gone.txt', true, ARRAY[]::text[]),
		              ($1, 3, 1, 'audio/ogg', 'live.ogg', true, ARRAY['send_voices'])`, args: []any{peer.ID}},
		{sql: `INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, file_id, date, ttl_period, expires_at)
		       SELECT $1, 300000 + n, 1 + n % 2, CASE WHEN n % 2 = 0 THEN $2::bigint ELSE $3::bigint END, $2, 'gone', false,
		              (SELECT id FROM files WHERE file_name = 'gone.txt'),
		              now() - interval '2 days' - make_interval(secs => p.period + n), p.period, now() - interval '2 days' - make_interval(secs => n)
		       FROM generate_series(1, 30000) AS n
		       CROSS JOIN LATERAL (SELECT (ARRAY[86400, 604800, 2592000])[1 + n % 3] AS period) AS p`,
			args: []any{caller.ID, peer.ID, chat.ID}},
		// Posts are numbered as they are dated: the expired ones come first, then
		// the live photos from id 101.
		{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date, ttl_period, expires_at)
		       SELECT 7000000 + c, m, $1, 'gone', (SELECT id FROM files WHERE file_name = 'gone.txt'),
		              now() - interval '2 days' - make_interval(secs => p.period + 30 - m), p.period, now() - interval '2 days' - make_interval(secs => 30 - m)
		       FROM generate_series(1, $2::int) AS c CROSS JOIN generate_series(1, 30) AS m
		       CROSS JOIN LATERAL (SELECT (ARRAY[2592000, 604800, 86400])[1 + (m - 1) / 10] AS period) AS p
		       ORDER BY c, m`,
			args: []any{peer.ID, channels}},
		{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date)
		       SELECT 7000000 + c, 100 + p, $1, 'plan post', (SELECT id FROM files WHERE file_name = 'photo.jpg'),
		              now() - make_interval(secs => 200000 - p * 600)
		       FROM generate_series(1, $2::int) AS c CROSS JOIN generate_series(1, $3::int) AS p
		       ORDER BY c, p`,
			args: []any{peer.ID, channels, postsPerChannel}},
		{sql: `INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, file_id, date, ttl_period, expires_at)
		       SELECT $1, 400000 + n, 1, $2, $2, 'live', false, (SELECT id FROM files WHERE file_name = 'live.ogg'),
		              now() - make_interval(secs => n), 604800, now() - make_interval(secs => n - 604800)
		       FROM generate_series(1, $3::int) AS n`, args: []any{caller.ID, peer.ID, liveVoices}},
		{sql: `VACUUM ANALYZE`},
	} {
		if _, err := conn.Exec(ctx, seed.sql, seed.args...); err != nil {
			t.Fatalf("seed %q: %v", seed.sql, err)
		}
	}

	const limit = 20
	end := pgtype.Timestamptz{Time: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}
	// A cursor far behind the newest rows: the scan has to seek to it.
	deep := pgtype.Timestamptz{Time: time.Now().Add(-70000 * time.Second), Valid: true}
	base := db.SearchGlobalDocumentsParams{OwnerID: caller.ID, TieLo: end, TieHi: end, Lim: limit}
	paged := base
	paged.HasCursor, paged.TieLo, paged.TieHi, paged.OffsetPeerType = true, deep, deep, 1

	queries := mediaPageQueries(ctx)
	// Rows of the two message tables a page may read. A filter without a live
	// match reads none, however many expired rows of its kind are waiting for
	// the sweeper. Each source that has matches reads at most its limit, and the
	// channels one limit each; a channel joined late reads by date past the join
	// and by id up to it.
	maxRows := map[string]float64{
		// The live voice messages are documents too.
		"document": liveVoices, "gif": 0, "voice": liveVoices, "music": 0,
		"link":        links,
		"photo_video": 2*limit + channels/2*limit + channels/2*(2*limit+1),
	}
	names := make([]string, 0, len(queries))
	for name := range queries {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for page, params := range map[string]db.SearchGlobalDocumentsParams{"first": base, "deep": paged} {
			capture := &statementCapture{}
			if err := queries[name](db.New(capture), params); !errors.Is(err, errStatementCaptured) {
				t.Fatalf("capture %s: %v", name, err)
			}
			var raw []byte
			if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+capture.sql, capture.args...).Scan(&raw); err != nil {
				t.Fatalf("explain %s: %v", name, err)
			}
			var plans []struct {
				Plan mediaPlanNode `json:"Plan"`
			}
			if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("decode %s plan: %v", name, err)
			}
			// The plan a prepared statement settles on, whatever the parameters,
			// reads the same indexes.
			// PgConn sends the placeholders through unbound.
			results, err := conn.PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+capture.sql).ReadAll()
			if err != nil || len(results) != 1 || len(results[0].Rows) != 1 {
				t.Fatalf("explain generic %s: %v", name, err)
			}
			generic := results[0].Rows[0][0]
			if text := string(generic); !strings.Contains(text, "messages_private_") || !strings.Contains(text, "messages_group_") {
				t.Errorf("%s generic plan leaves the partial indexes: %s", name, text)
			}
			var genericPlans []struct {
				Plan mediaPlanNode `json:"Plan"`
			}
			if err := json.Unmarshal(generic, &genericPlans); err != nil || len(genericPlans) != 1 {
				t.Fatalf("decode %s generic plan: %v", name, err)
			}
			for _, node := range genericPlans[0].Plan.messageScans() {
				if node.NodeType != "Bitmap Heap Scan" && !strings.HasSuffix(node.IndexName, "_idx") && !strings.HasSuffix(node.IndexName, "_pkey") {
					t.Errorf("%s generic plan: %s of %s without an index", name, node.NodeType, node.RelationName)
				}
			}
			var rows float64
			var access []string
			plans[0].Plan.messageAccess(&rows, &access)
			t.Logf("%s %s page: %.0f message rows read, %d shared blocks\n  %s", name, page, rows,
				plans[0].Plan.Hit+plans[0].Plan.Read, strings.Join(access, "\n  "))
			if (name == "voice" || name == "document") && page == "first" && rows != liveVoices {
				t.Errorf("%s first page read %.0f message rows, want the %d live ones", name, rows, liveVoices)
			}
			if rows > maxRows[name] {
				t.Errorf("%s %s page read %.0f message rows, want at most %.0f", name, page, rows, maxRows[name])
			}
			for _, line := range access {
				if strings.HasPrefix(line, "Seq Scan") {
					t.Errorf("%s %s page: %s", name, page, line)
				}
			}
		}
	}

	// The words are found above the floor of the channels joined late, too.
	hits, err := s.SearchGlobalMedia(ctx, caller.ID, store.MediaSearchFilterPhoto, "post", nil, limit)
	if err != nil {
		t.Fatalf("search the channels: %v", err)
	}
	if !slices.ContainsFunc(hits, func(h store.GlobalSearchHit) bool {
		return h.PeerType == store.PeerTypeChannel && h.PeerID%2 == 0
	}) {
		t.Fatalf("no hit in a channel joined late: %v", keysOf(hits))
	}

	assertMediaTextPlans(t, ctx, conn, caller.ID, peer.ID, chat.ID, base, paged)
	assertMediaTextPlanOfALongChannel(t, ctx, conn, caller.ID, peer.ID, base)
}

// assertMediaTextPlanOfALongChannel joins the caller late to a channel of a
// billion posts and checks that a tab without a match costs a few hundred key
// lookups more, not one for every stretch of its history.
func assertMediaTextPlanOfALongChannel(t *testing.T, ctx context.Context, conn *pgx.Conn, callerID, peerID int64, first db.SearchGlobalDocumentsParams) {
	t.Helper()
	const longChannel, floor, newest = 7999998, 1<<29 + 5, 1 << 30
	// 8 levels of at most 15 keys, a few pages each.
	const extraBlocks = 8 * 15 * 4
	explain := func() (float64, int) {
		capture := &statementCapture{}
		_, err := db.New(capture).SearchGlobalMediaText(ctx, db.SearchGlobalMediaTextParams{
			OwnerID: callerID, Query: "nowhere", Tags: []int32{int32(store.MediaSearchFilterDocument)},
			Lim: first.Lim, TieLo: first.TieLo, TieHi: first.TieHi,
		})
		if !errors.Is(err, errStatementCaptured) {
			t.Fatalf("capture text query: %v", err)
		}
		var raw []byte
		if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+capture.sql, capture.args...).Scan(&raw); err != nil {
			t.Fatalf("explain text query: %v", err)
		}
		var plans []struct {
			Plan mediaPlanNode `json:"Plan"`
		}
		if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
			t.Fatalf("decode text plan: %v", err)
		}
		var rows float64
		var access []string
		plans[0].Plan.messageAccess(&rows, &access)
		return rows, plans[0].Plan.Hit + plans[0].Plan.Read
	}

	_, before := explain()
	for _, seed := range []struct {
		sql  string
		args []any
	}{
		{sql: `INSERT INTO channels (id, title, creator_id) VALUES ($1, 'Long', $2)`, args: []any{longChannel, peerID}},
		{sql: `INSERT INTO channel_state (channel_id, next_local_id) VALUES ($1, $2)`, args: []any{longChannel, newest}},
		{sql: `INSERT INTO channel_participants (channel_id, user_id, available_min_id) VALUES ($1, $2, $3)`,
			args: []any{longChannel, callerID, floor}},
		{sql: `VACUUM ANALYZE channel_participants, channel_state, channels`},
	} {
		if _, err := conn.Exec(ctx, seed.sql, seed.args...); err != nil {
			t.Fatalf("seed %q: %v", seed.sql, err)
		}
	}
	rows, after := explain()
	t.Logf("text no match, long channel joined late: %.0f message rows read, %d shared blocks, %d without it", rows, after, before)
	if rows != 0 || after > before+extraBlocks {
		t.Errorf("a long channel joined late: %.0f message rows and %d shared blocks, want 0 rows and at most %d blocks",
			rows, after, before+extraBlocks)
	}
}

// assertMediaTextPlans adds a rare word to the corpus and checks that a tab with
// a text reads only the rows that have the word and the kind.
func assertMediaTextPlans(t *testing.T, ctx context.Context, conn *pgx.Conn, callerID, peerID, chatID int64, first, deep db.SearchGlobalDocumentsParams) {
	t.Helper()
	// Three live documents with the word in each kind of chat, the word in 500
	// photos, and a channel joined at post 1500 whose hidden history is full of
	// it. No hidden post may be read.
	const hiddenChannel, floor = 7999999, 1500
	const matches = 9
	for _, seed := range []struct {
		sql  string
		args []any
	}{
		{sql: `INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, file_id)
		       SELECT $1, 500000 + n, 1 + n / 4, CASE WHEN n < 4 THEN $2::bigint ELSE $3::bigint END, $2, 'a quokka file', false,
		              (SELECT id FROM files WHERE file_name = 'gone.txt')
		       FROM generate_series(1, 6) AS n`, args: []any{callerID, peerID, chatID}},
		{sql: `INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, file_id)
		       SELECT $1, 600000 + n, 1, $2, $2, 'a quokka photo', false, (SELECT id FROM files WHERE file_name = 'photo.jpg')
		       FROM generate_series(1, 500) AS n`, args: []any{callerID, peerID}},
		{sql: `INSERT INTO channels (id, title, creator_id) VALUES ($1, 'Late join', $2)`, args: []any{hiddenChannel, peerID}},
		{sql: `INSERT INTO channel_state (channel_id, next_local_id) VALUES ($1, $2)`, args: []any{hiddenChannel, floor + 4}},
		{sql: `INSERT INTO channel_participants (channel_id, user_id, available_min_id) VALUES ($1, $2, $3)`,
			args: []any{hiddenChannel, callerID, floor}},
		{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date)
		       SELECT $1, n, $2, 'a quokka post', (SELECT id FROM files WHERE file_name = 'gone.txt'),
		              now() - make_interval(secs => 2000 - n)
		       FROM generate_series(1, $3::int) AS n`, args: []any{hiddenChannel, peerID, floor + 3}},
		{sql: `VACUUM ANALYZE`},
	} {
		if _, err := conn.Exec(ctx, seed.sql, seed.args...); err != nil {
			t.Fatalf("seed %q: %v", seed.sql, err)
		}
	}

	for _, test := range []struct {
		word string
		tag  store.MediaSearchFilter
		rows float64
		hits int
	}{
		{word: "quokka", tag: store.MediaSearchFilterDocument, rows: matches, hits: matches},
		// Every photo in the account and in 500 channels has this word.
		{word: "plan", tag: store.MediaSearchFilterDocument},
		// Only documents that expired days ago have this one.
		{word: "gone", tag: store.MediaSearchFilterDocument},
		{word: "nowhere", tag: store.MediaSearchFilterURL},
		// A common word next to an absent one.
		{word: "plan nowhere", tag: store.MediaSearchFilterPhoto},
	} {
		for page, p := range map[string]db.SearchGlobalDocumentsParams{"first": first, "deep": deep} {
			capture := &statementCapture{}
			_, err := db.New(capture).SearchGlobalMediaText(ctx, db.SearchGlobalMediaTextParams{
				OwnerID: callerID, Query: test.word, Tags: []int32{int32(test.tag)}, Lim: p.Lim,
				HasCursor: p.HasCursor, TieLo: p.TieLo, TieHi: p.TieHi, OffsetPeerType: p.OffsetPeerType,
			})
			if !errors.Is(err, errStatementCaptured) {
				t.Fatalf("capture text query: %v", err)
			}
			results, err := conn.PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN) "+capture.sql).ReadAll()
			if err != nil || len(results) != 1 {
				t.Fatalf("explain generic text query: %v", err)
			}
			var generic strings.Builder
			for _, row := range results[0].Rows {
				generic.Write(row[0])
				generic.WriteByte('\n')
			}
			var raw []byte
			if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+capture.sql, capture.args...).Scan(&raw); err != nil {
				t.Fatalf("explain text query: %v", err)
			}
			for _, index := range []string{"messages_media_text_idx", "channel_messages_media_text_idx"} {
				if !strings.Contains(string(raw), index) || !strings.Contains(generic.String(), index) {
					t.Errorf("%q %s page does not read %s:\n%s", test.word, page, index, generic.String())
				}
			}
			var plans []struct {
				Plan mediaPlanNode `json:"Plan"`
			}
			if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("decode text plan: %v", err)
			}
			var rows float64
			var access []string
			plans[0].Plan.messageAccess(&rows, &access)
			t.Logf("text %q %s page: %.0f message rows read, %.0f returned, %d shared blocks\n  %s", test.word, page, rows,
				plans[0].Plan.Rows, plans[0].Plan.Hit+plans[0].Plan.Read, strings.Join(access, "\n  "))
			if rows > test.rows {
				t.Errorf("text %q %s page read %.0f message rows, want at most %.0f", test.word, page, rows, test.rows)
			}
			if page == "first" && int(plans[0].Plan.Rows) != test.hits {
				t.Errorf("text %q returned %.0f hits, want %d", test.word, plans[0].Plan.Rows, test.hits)
			}
		}
	}
}

// mediaPageQueries is the page query of each filter without a text.
func mediaPageQueries(ctx context.Context) map[string]func(*db.Queries, db.SearchGlobalDocumentsParams) error {
	return map[string]func(*db.Queries, db.SearchGlobalDocumentsParams) error{
		"document": func(q *db.Queries, p db.SearchGlobalDocumentsParams) error {
			_, err := q.SearchGlobalDocuments(ctx, p)
			return err
		},
		"photo_video": func(q *db.Queries, p db.SearchGlobalDocumentsParams) error {
			_, err := q.SearchGlobalPhotoVideos(ctx, db.SearchGlobalPhotoVideosParams{
				OwnerID: p.OwnerID, TieLo: p.TieLo, TieHi: p.TieHi, Lim: p.Lim, HasCursor: p.HasCursor,
				OffsetPeerType: p.OffsetPeerType, WantPhoto: true, WantVideo: true,
			})
			return err
		},
		"gif": func(q *db.Queries, p db.SearchGlobalDocumentsParams) error {
			_, err := q.SearchGlobalGifs(ctx, db.SearchGlobalGifsParams(p))
			return err
		},
		"voice": func(q *db.Queries, p db.SearchGlobalDocumentsParams) error {
			_, err := q.SearchGlobalVoices(ctx, db.SearchGlobalVoicesParams(p))
			return err
		},
		"music": func(q *db.Queries, p db.SearchGlobalDocumentsParams) error {
			_, err := q.SearchGlobalMusic(ctx, db.SearchGlobalMusicParams(p))
			return err
		},
		"link": func(q *db.Queries, p db.SearchGlobalDocumentsParams) error {
			_, err := q.SearchGlobalLinks(ctx, db.SearchGlobalLinksParams(p))
			return err
		},
	}
}

// A member who joins right after a channel filled with files reads none of them,
// also when a post above the floor is dated before all of them: no filter's cost
// grows with the hidden posts. SQLite's VM steps are counted in the sqlite
// package; here it only has to seek the visible posts by id.
func TestSearchGlobalMediaCostDoesNotGrowWithHiddenHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if os.Getenv("TG_DIALECT") == "sqlite" {
		details := explainSQLiteQuery(t, ctx, open(t), "SearchGlobalDocuments", map[string]any{
			"owner_id": int64(1), "has_cursor": false, "tie_lo": time.Unix(0, 0), "tie_hi": time.Now(),
			"offset_peer_type": int16(0), "offset_peer_id": int64(0), "offset_id": int64(0), "lim": int32(20),
		})
		plan := strings.Join(details, "\n")
		if !strings.Contains(plan, "channel_messages_document_local_idx (channel_id=? AND ttl_period=? AND <expr>>? AND <expr><?)") {
			t.Errorf("the channels joined late are not read by post id:\n%s", plan)
		}
		return
	}

	// cost seeds a channel with hidden posts that match every filter, then three
	// visible posts that match none and one dated before the hidden ones, and
	// explains each filter's first page.
	cost := func(hidden int) map[string]int {
		dsn := pgtest.DSN(t)
		s := openStore(t, dsn)
		caller := mustUser(t, s, "+15551348401")
		peer := mustUser(t, s, "+15551348402")
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) }) //nolint:errcheck // best-effort close
		const channelID = 7999997
		for _, seed := range []struct {
			sql  string
			args []any
		}{
			{sql: `ALTER TABLE channel_messages DISABLE TRIGGER channel_messages_summary_maintain`},
			{sql: `INSERT INTO files (uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
			       VALUES ($1, 1, 1, 'image/jpeg', 'photo.jpg', true, 'photo', 16, 16, ARRAY['send_photos']),
			              ($1, 2, 1, 'video/mp4', 'all.mp4', true, 'document', NULL, NULL,
			               ARRAY['send_videos', 'send_gifs', 'send_voices', 'send_audios'])`, args: []any{peer.ID}},
			{sql: `INSERT INTO channels (id, title, creator_id) VALUES ($1, 'Hidden', $2)`, args: []any{channelID, peer.ID}},
			{sql: `INSERT INTO channel_state (channel_id, next_local_id) VALUES ($1, $2)`, args: []any{channelID, hidden + 5}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date)
			       SELECT $1, n, $2, 'see www.example.org',
			              (SELECT id FROM files WHERE file_name = CASE WHEN n % 2 = 0 THEN 'photo.jpg' ELSE 'all.mp4' END),
			              now() - interval '1 hour' + make_interval(secs => n * 0.001)
			       FROM generate_series(1, $3::int) AS n`, args: []any{channelID, peer.ID, hidden}},
			{sql: `INSERT INTO channel_participants (channel_id, user_id, available_min_id) VALUES ($1, $2, $3)`,
				args: []any{channelID, caller.ID, hidden}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message)
			       SELECT $1, $3::int + n, $2, 'hello' FROM generate_series(1, 3) AS n`, args: []any{channelID, peer.ID, hidden}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			       VALUES ($1, $3::int + 4, $2, 'late', now() - interval '2 hours')`, args: []any{channelID, peer.ID, hidden}},
			{sql: `VACUUM ANALYZE`},
		} {
			if _, err := conn.Exec(ctx, seed.sql, seed.args...); err != nil {
				t.Fatalf("seed %q: %v", seed.sql, err)
			}
		}
		end := pgtype.Timestamptz{Time: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}
		blocks := map[string]int{}
		for name, query := range mediaPageQueries(ctx) {
			capture := &statementCapture{}
			params := db.SearchGlobalDocumentsParams{OwnerID: caller.ID, TieLo: end, TieHi: end, Lim: 20}
			if err := query(db.New(capture), params); !errors.Is(err, errStatementCaptured) {
				t.Fatalf("capture %s: %v", name, err)
			}
			var raw []byte
			if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+capture.sql, capture.args...).Scan(&raw); err != nil {
				t.Fatalf("explain %s: %v", name, err)
			}
			var plans []struct {
				Plan mediaPlanNode `json:"Plan"`
			}
			if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("decode %s plan: %v", name, err)
			}
			// Posts the media ranges read, the floor lookup aside.
			var rows float64
			var access []string
			for _, node := range plans[0].Plan.messageScans() {
				if node.RelationName == "channel_messages" {
					node.messageAccess(&rows, &access)
				}
			}
			// At most the three visible posts for each lifetime range and kind: on a
			// channel this small the planner may walk them by date instead.
			if rows > 8 || plans[0].Plan.Rows != 0 {
				t.Errorf("%s with %d hidden posts: read %.0f posts, returned %.0f, want only the visible ones and none\n%s",
					name, hidden, rows, plans[0].Plan.Rows, strings.Join(access, "\n"))
			}
			blocks[name] = plans[0].Plan.Hit + plans[0].Plan.Read
		}
		return blocks
	}

	few, many := cost(500), cost(8000)
	t.Logf("shared blocks with 500 and 8,000 hidden posts: %v and %v", few, many)
	for name, blocks := range many {
		if blocks > few[name]+16 {
			t.Errorf("%s reads %d shared blocks past 500 hidden posts and %d past 8,000", name, few[name], blocks)
		}
	}
}

// A page of a channel joined late costs the page, not the history above the
// floor: the newest page and one deep behind a cursor read a page of 8,000
// files, and no more blocks than of 500. On a small channel the planner may
// read all its matches and sort them, as it does for a member who sees all.
func TestSearchGlobalMediaCostDoesNotGrowWithVisibleHistory(t *testing.T) {
	t.Parallel()
	if os.Getenv("TG_DIALECT") == "sqlite" {
		t.Skip("SQLite reads the same ranges; TestSearchGlobalMediaCostDoesNotGrowWithHiddenHistory checks its plan")
	}
	ctx := context.Background()
	const channelID, floor, limit = 7999996, 10, 20
	cost := func(files int) map[string]int {
		dsn := pgtest.DSN(t)
		s := openStore(t, dsn)
		caller := mustUser(t, s, "+15551348501")
		peer := mustUser(t, s, "+15551348502")
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) }) //nolint:errcheck // best-effort close
		// The posts are one second apart and end now.
		for _, seed := range []struct {
			sql  string
			args []any
		}{
			{sql: `ALTER TABLE channel_messages DISABLE TRIGGER channel_messages_summary_maintain`},
			{sql: `INSERT INTO files (uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights)
			       VALUES ($1, 1, 1, 'text/plain', 'doc.txt', true, ARRAY[]::text[])`, args: []any{peer.ID}},
			{sql: `INSERT INTO channels (id, title, creator_id) VALUES ($1, 'Visible', $2)`, args: []any{channelID, peer.ID}},
			{sql: `INSERT INTO channel_state (channel_id, next_local_id) VALUES ($1, $2)`, args: []any{channelID, floor + files + 1}},
			{sql: `INSERT INTO channel_participants (channel_id, user_id, available_min_id) VALUES ($1, $2, $3)`,
				args: []any{channelID, caller.ID, floor}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date)
			       SELECT $1, n, $2, 'post', (SELECT max(id) FROM files), now() - make_interval(secs => $3::int - n)
			       FROM generate_series(1, $3::int) AS n`, args: []any{channelID, peer.ID, floor + files}},
			{sql: `VACUUM ANALYZE`},
		} {
			if _, err := conn.Exec(ctx, seed.sql, seed.args...); err != nil {
				t.Fatalf("seed %q: %v", seed.sql, err)
			}
		}
		end := pgtype.Timestamptz{Time: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}
		// Half way down the history above the floor.
		deep := pgtype.Timestamptz{Time: time.Now().Add(-time.Duration(files/2) * time.Second), Valid: true}
		first := db.SearchGlobalDocumentsParams{OwnerID: caller.ID, TieLo: end, TieHi: end, Lim: limit}
		paged := first
		paged.HasCursor, paged.TieLo, paged.TieHi, paged.OffsetPeerType = true, deep, deep, 1
		blocks := map[string]int{}
		for page, params := range map[string]db.SearchGlobalDocumentsParams{"first": first, "deep": paged} {
			capture := &statementCapture{}
			if _, err := db.New(capture).SearchGlobalDocuments(ctx, params); !errors.Is(err, errStatementCaptured) {
				t.Fatalf("capture: %v", err)
			}
			var raw []byte
			if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+capture.sql, capture.args...).Scan(&raw); err != nil {
				t.Fatalf("explain: %v", err)
			}
			var plans []struct {
				Plan mediaPlanNode `json:"Plan"`
			}
			if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("decode plan: %v", err)
			}
			var rows float64
			var access []string
			plans[0].Plan.messageAccess(&rows, &access)
			// The page by date past the join, and a post or so up to it.
			if plans[0].Plan.Rows != limit || (files > 500 && rows > 3*limit) {
				t.Errorf("%s page of %d files: %.0f posts read for %.0f rows, want %d rows from at most %d posts\n%s",
					page, files, rows, plans[0].Plan.Rows, limit, 3*limit, strings.Join(access, "\n"))
			}
			blocks[page] = plans[0].Plan.Hit + plans[0].Plan.Read
		}
		return blocks
	}

	few, many := cost(500), cost(8000)
	t.Logf("shared blocks with 500 and 8,000 files: %v and %v", few, many)
	for page, blocks := range many {
		if blocks > few[page]+16 {
			t.Errorf("the %s page reads %d shared blocks of 500 files and %d of 8,000", page, few[page], blocks)
		}
	}
}

// A page behind the oldest match reads none of the files already served, also
// when a post dated before all of them leaves no date to bound their ids by, and
// posts followed the join within the date skew.
func TestSearchGlobalMediaCostDoesNotGrowWithNewerPosts(t *testing.T) {
	t.Parallel()
	if os.Getenv("TG_DIALECT") == "sqlite" {
		t.Skip("SQLite VM steps are counted in the sqlite package")
	}
	ctx := context.Background()
	cost := func(files int) map[string]int {
		dsn := pgtest.DSN(t)
		s := openStore(t, dsn)
		caller := mustUser(t, s, "+15551348701")
		peer := mustUser(t, s, "+15551348702")
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) }) //nolint:errcheck // best-effort close
		const channelID, floor, window = 7999994, 3, 100
		// The files are a day old, a millisecond apart.
		start := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
		joined := start.Add(-9 * 24 * time.Hour)
		for _, seed := range []struct {
			sql  string
			args []any
		}{
			{sql: `ALTER TABLE channel_messages DISABLE TRIGGER channel_messages_summary_maintain`},
			{sql: `INSERT INTO files (uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
			       VALUES ($1, 1, 1, 'image/jpeg', 'photo.jpg', true, 'photo', 16, 16, ARRAY['send_photos']),
			              ($1, 2, 1, 'video/mp4', 'all.mp4', true, 'document', NULL, NULL,
			               ARRAY['send_videos', 'send_gifs', 'send_voices', 'send_audios'])`, args: []any{peer.ID}},
			{sql: `INSERT INTO channels (id, title, creator_id) VALUES ($1, 'Newer', $2)`, args: []any{channelID, peer.ID}},
			{sql: `INSERT INTO channel_state (channel_id, next_local_id) VALUES ($1, $2)`,
				args: []any{channelID, floor + window + files + 2}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			       VALUES ($1, $3, $2, 'old', $4)`, args: []any{channelID, peer.ID, floor, joined}},
			{sql: `INSERT INTO channel_participants (channel_id, user_id, available_min_id) VALUES ($1, $2, $3)`,
				args: []any{channelID, caller.ID, floor}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			       SELECT $1, $3::int + n, $2, 'hello', $4::timestamptz + make_interval(secs => n * 0.000001)
			       FROM generate_series(1, $5::int) AS n`, args: []any{channelID, peer.ID, floor, joined, window}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date)
			       SELECT $1, $3::int + n, $2, 'see www.example.org',
			              (SELECT id FROM files WHERE file_name = CASE WHEN n % 2 = 0 THEN 'photo.jpg' ELSE 'all.mp4' END),
			              $4::timestamptz + make_interval(secs => n * 0.001)
			       FROM generate_series(1, $5::int) AS n`, args: []any{channelID, peer.ID, floor + window, start, files}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			       VALUES ($1, $3, $2, 'late', $4)`,
				args: []any{channelID, peer.ID, floor + window + files + 1, start.Add(-time.Second)}},
			{sql: `VACUUM ANALYZE`},
		} {
			if _, err := conn.Exec(ctx, seed.sql, seed.args...); err != nil {
				t.Fatalf("seed %q: %v", seed.sql, err)
			}
		}
		blocks := map[string]int{}
		for name, query := range mediaPageQueries(ctx) {
			// Behind the oldest file; an odd one is the video, an even one the photo,
			// so the second file is behind the oldest of every filter.
			oldest := pgtype.Timestamptz{Time: start.Add(time.Millisecond), Valid: true}
			capture := &statementCapture{}
			params := db.SearchGlobalDocumentsParams{
				OwnerID: caller.ID, HasCursor: true, TieLo: oldest, TieHi: oldest,
				OffsetPeerType: 3, OffsetPeerID: channelID, OffsetID: floor + window + 1, Lim: 20,
			}
			if err := query(db.New(capture), params); !errors.Is(err, errStatementCaptured) {
				t.Fatalf("capture %s: %v", name, err)
			}
			var raw []byte
			if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+capture.sql, capture.args...).Scan(&raw); err != nil {
				t.Fatalf("explain %s: %v", name, err)
			}
			var plans []struct {
				Plan mediaPlanNode `json:"Plan"`
			}
			if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
				t.Fatalf("decode %s plan: %v", name, err)
			}
			if plans[0].Plan.Rows != 0 {
				t.Errorf("%s returns %.0f rows behind the oldest match", name, plans[0].Plan.Rows)
			}
			blocks[name] = plans[0].Plan.Hit + plans[0].Plan.Read
		}
		return blocks
	}

	few, many := cost(500), cost(8000)
	t.Logf("shared blocks with 500 and 8,000 newer files: %v and %v", few, many)
	for name, blocks := range many {
		if blocks > few[name]+16 {
			t.Errorf("%s reads %d shared blocks past 500 newer files and %d past 8,000", name, few[name], blocks)
		}
	}
}

// A page of a channel joined long ago reads none of the expired files waiting
// for the sweeper, also when its dates run so far out of id order that they are
// all within the skew of the oldest date still alive.
func TestSearchGlobalMediaCostDoesNotGrowWithExpiredHistory(t *testing.T) {
	t.Parallel()
	if os.Getenv("TG_DIALECT") == "sqlite" {
		t.Skip("SQLite VM steps are counted in the sqlite package")
	}
	ctx := context.Background()
	cost := func(expired int) map[string]int {
		dsn := pgtest.DSN(t)
		s := openStore(t, dsn)
		caller := mustUser(t, s, "+15551348601")
		peer := mustUser(t, s, "+15551348602")
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) }) //nolint:errcheck // best-effort close
		const channelID, floor = 7999995, 3
		for _, seed := range []struct {
			sql  string
			args []any
		}{
			{sql: `ALTER TABLE channel_messages DISABLE TRIGGER channel_messages_summary_maintain`},
			{sql: `ALTER TABLE channel_messages DISABLE TRIGGER channel_messages_stamp_history_ttl`},
			{sql: `INSERT INTO files (uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
			       VALUES ($1, 1, 1, 'image/jpeg', 'photo.jpg', true, 'photo', 16, 16, ARRAY['send_photos']),
			              ($1, 2, 1, 'video/mp4', 'all.mp4', true, 'document', NULL, NULL,
			               ARRAY['send_videos', 'send_gifs', 'send_voices', 'send_audios'])`, args: []any{peer.ID}},
			{sql: `INSERT INTO channels (id, title, creator_id) VALUES ($1, 'Expired', $2)`, args: []any{channelID, peer.ID}},
			{sql: `INSERT INTO channel_state (channel_id, next_local_id) VALUES ($1, $2)`, args: []any{channelID, expired + 10}},
			// The hidden history and the join are ten days old.
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			       SELECT $1, n, $2, 'old', now() - interval '10 days' FROM generate_series(1, $3::int) AS n`,
				args: []any{channelID, peer.ID, floor}},
			{sql: `INSERT INTO channel_participants (channel_id, user_id, available_min_id) VALUES ($1, $2, $3)`,
				args: []any{channelID, caller.ID, floor}},
			// One post dated three days behind the one before it.
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			       VALUES ($1, $3::int + 1, $2, 'new', now() - interval '1 hour')`, args: []any{channelID, peer.ID, floor}},
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, date)
			       VALUES ($1, $3::int + 2, $2, 'late', now() - interval '3 days')`, args: []any{channelID, peer.ID, floor}},
			// Disappearing media that expired an hour ago, matching every filter.
			{sql: `INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id, date, ttl_period, expires_at)
			       SELECT $1, $3::int + 2 + n, $2, 'see www.example.org',
			              (SELECT id FROM files WHERE file_name = CASE WHEN n % 2 = 0 THEN 'photo.jpg' ELSE 'all.mp4' END),
			              now() - interval '25 hours' + make_interval(secs => n * 0.001), 86400,
			              now() - interval '1 hour' + make_interval(secs => n * 0.001)
			       FROM generate_series(1, $4::int) AS n`, args: []any{channelID, peer.ID, floor, expired}},
			{sql: `VACUUM ANALYZE`},
		} {
			if _, err := conn.Exec(ctx, seed.sql, seed.args...); err != nil {
				t.Fatalf("seed %q: %v", seed.sql, err)
			}
		}
		end := pgtype.Timestamptz{Time: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}
		// Behind every live post, among the expired ones.
		deep := pgtype.Timestamptz{Time: time.Now().Add(-2 * time.Hour), Valid: true}
		first := db.SearchGlobalDocumentsParams{OwnerID: caller.ID, TieLo: end, TieHi: end, Lim: 20}
		paged := first
		paged.HasCursor, paged.TieLo, paged.TieHi, paged.OffsetPeerType = true, deep, deep, 1
		blocks := map[string]int{}
		for name, query := range mediaPageQueries(ctx) {
			for page, params := range map[string]db.SearchGlobalDocumentsParams{"first": first, "deep": paged} {
				capture := &statementCapture{}
				if err := query(db.New(capture), params); !errors.Is(err, errStatementCaptured) {
					t.Fatalf("capture %s: %v", name, err)
				}
				var raw []byte
				if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+capture.sql, capture.args...).Scan(&raw); err != nil {
					t.Fatalf("explain %s: %v", name, err)
				}
				var plans []struct {
					Plan mediaPlanNode `json:"Plan"`
				}
				if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
					t.Fatalf("decode %s plan: %v", name, err)
				}
				var rows float64
				var access []string
				plans[0].Plan.messageAccess(&rows, &access)
				if rows != 0 || plans[0].Plan.Rows != 0 {
					t.Errorf("%s %s page with %d expired posts: read %.0f message rows, returned %.0f, want none\n%s",
						name, page, expired, rows, plans[0].Plan.Rows, strings.Join(access, "\n"))
				}
				blocks[name+" "+page] = plans[0].Plan.Hit + plans[0].Plan.Read
			}
		}
		return blocks
	}

	few, many := cost(500), cost(8000)
	t.Logf("shared blocks with 500 and 8,000 expired posts: %v and %v", few, many)
	for name, blocks := range many {
		if blocks > few[name]+16 {
			t.Errorf("%s reads %d shared blocks past 500 expired posts and %d past 8,000", name, few[name], blocks)
		}
	}
}
