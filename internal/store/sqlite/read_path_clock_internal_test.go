package sqlite

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

// advancingClockRows runs a query on a connection whose clock moves one
// microsecond on every read, and returns one column of each row.
func advancingClockRows(t *testing.T, store *DB, start int64, column int, sqlText string, values map[string]any) []int64 {
	t.Helper()
	var args []any
	sqlText = pairingArgPattern.ReplaceAllStringFunc(sqlText, func(arg string) string {
		args = append(args, values[pairingArgPattern.FindStringSubmatch(arg)[1]])
		return "?"
	})
	conn, err := store.writer.Conn(t.Context())
	if err != nil {
		t.Fatalf("open writer connection: %v", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close writer connection: %v", err)
		}
	}()
	var result []int64
	err = conn.Raw(func(dc any) (err error) {
		driverConn, ok := dc.(driver.Conn)
		if !ok {
			return fmt.Errorf("driver connection has type %T, want driver.Conn", dc)
		}
		raw := driverConn.Raw()
		next := start
		if err := raw.CreateFunction("sqlite_now_unix_micros", 0, sqlite3.INNOCUOUS, func(ctx sqlite3.Context, _ ...sqlite3.Value) {
			ctx.ResultInt64(next)
			next++
		}); err != nil {
			return err
		}
		stmt, _, err := raw.Prepare(sqlText)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := stmt.Close(); err == nil {
				err = closeErr
			}
		}()
		for i, arg := range args {
			switch v := arg.(type) {
			case nil:
				err = stmt.BindNull(i + 1)
			case int64:
				err = stmt.BindInt64(i+1, v)
			case string:
				err = stmt.BindText(i+1, v)
			default:
				return fmt.Errorf("unsupported argument %T", arg)
			}
			if err != nil {
				return err
			}
		}
		for stmt.Step() {
			result = append(result, stmt.ColumnInt64(column))
		}
		return stmt.Err()
	})
	if err != nil {
		t.Fatalf("run query on the advancing clock: %v", err)
	}
	return result
}

// TestReadPathStatementsReadOneInstant pins what PostgreSQL statement_timestamp()
// gives: rows that expire together are all visible or all gone, and the checks of
// one statement agree on the time.
func TestReadPathStatementsReadOneInstant(t *testing.T) {
	const expiry = int64(2_000_000_000_000_000)
	store, err := Open(filepath.Join(t.TempDir(), "read-path-clock.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot'), (2, 'bot')`,
		`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
			VALUES (1, 1, 1, 1, 'image/jpeg', 'photo', 1, 'photo', 10, 10, '["send_photos"]')`,
		// An album: three copies with one expiry.
		`INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, date, message, "out", file_id)
			VALUES (1, 1, 1, 2, 1, 1, 'm', 1, 1), (1, 2, 1, 2, 1, 2, 'm', 1, 1), (1, 3, 1, 2, 1, 3, 'm', 1, 1)`,
		fmt.Sprintf(`UPDATE messages SET expires_at = %d`, expiry),
		`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (1, 'group', 1, 1)`,
		`INSERT INTO channel_state (channel_id) VALUES (1)`,
		// A ban that ends when the post expires: no single instant shows the post.
		fmt.Sprintf(`INSERT INTO channel_participants (channel_id, user_id, banned_until) VALUES (1, 1, %d)`, expiry),
		`INSERT INTO channel_messages (channel_id, local_id, from_id, message) VALUES (1, 1, 1, 'post')`,
		fmt.Sprintf(`UPDATE channel_messages SET expires_at = %d`, expiry),
		`INSERT INTO channel_message_reactions (channel_id, local_id, reactor_id, reaction) VALUES (1, 1, 1, 'x')`,
		`INSERT INTO cloud_drafts (owner_id, peer_type, peer_id, message, reply_to_msg_id, updated_at) VALUES (1, 3, 1, 'd', 1, 1)`,
	} {
		if _, err := store.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("seed clock fixture %q: %v", statement, err)
		}
	}
	calendar := map[string]any{
		"owner_id": int64(1), "peer_type": int64(1), "peer_id": int64(2),
		"offset_date": int64(0), "offset_id": int64(0), "lim": int64(10),
	}
	for _, query := range []struct {
		name   string
		sql    string
		args   map[string]any
		column int
		want   []int64
		gone   []int64 // what a statement that starts at the expiry returns
	}{
		{"SearchResultsCalendarCount", calendarCountSQL, calendar, 0, []int64{3}, []int64{0}},
		{"SearchResultsCalendarPage", calendarPageSQL, calendar, 0, []int64{1, 1, 1}, nil}, // owner_id of each copy
		{"SearchResultsCalendarPeriods", calendarPeriodsSQL, calendar, 3, []int64{3}, nil}, // count of the day
		{"ChannelMessageReactionListForMember", channelReactionListSQL, map[string]any{
			"user_id": int64(1), "channel_id": int64(1), "local_id": int64(1),
			"reaction": "", "offset_reactor_id": int64(0), "page_size": int64(10),
		}, 0, []int64{0}, []int64{0}}, // message_visible
		{"ChannelReactionsByPosts", channelReactionsByPostsSQL, map[string]any{
			"viewer_id": int64(1), "channel_ids": "[1]", "local_ids": "[1]",
		}, 3, nil, nil}, // reaction_count
		// The ban and the replied post end together: a draft that is listed has
		// no reply target.
		{"CloudDraftsForPeers", cloudDraftsForPeersSQL, map[string]any{
			"owner_id": int64(1), "peer_types": "[3]", "peer_ids": "[1]",
			"test_transaction_at_unix_micros": nil,
		}, 4, nil, []int64{0}}, // reply_to_msg_id
	} {
		t.Run(query.name, func(t *testing.T) {
			// The clock reaches the expiry on its second read.
			got := advancingClockRows(t, store, expiry-1, query.column, query.sql, query.args)
			if !slices.Equal(got, query.want) {
				t.Errorf("column = %v, want %v", got, query.want)
			}
			if got := advancingClockRows(t, store, expiry, query.column, query.sql, query.args); !slices.Equal(got, query.gone) {
				t.Errorf("column at the expiry = %v, want %v", got, query.gone)
			}
		})
	}
}
