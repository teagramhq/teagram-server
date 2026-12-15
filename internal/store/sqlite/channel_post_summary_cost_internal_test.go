package sqlite

import (
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

//go:embed queries/ChannelDialogsForUser.sql
var channelDialogsForUserSummarySQL string

//go:embed queries/PeerChannelDialogsForOwner.sql
var peerChannelDialogsForOwnerSummarySQL string

//go:embed queries/ChannelReadStateForViewer.sql
var channelReadStateForViewerSummarySQL string

//go:embed queries/UnreadCountForOwner.sql
var unreadCountForOwnerSummarySQL string

var channelSummaryCostArgPattern = regexp.MustCompile(`sqlc\.arg\(([a-z_]+)\)`)

func channelSummaryQuerySteps(t *testing.T, store *DB, sqlText string, values map[string]any) int {
	t.Helper()
	isChannelDialogs := sqlText == channelDialogsForUserSummarySQL
	isPeerChannelDialogs := sqlText == peerChannelDialogsForOwnerSummarySQL
	var args []any
	sqlText = channelSummaryCostArgPattern.ReplaceAllStringFunc(sqlText, func(arg string) string {
		name := channelSummaryCostArgPattern.FindStringSubmatch(arg)[1]
		args = append(args, values[name])
		return "?"
	})
	conn, err := store.reader.Conn(t.Context())
	if err != nil {
		t.Fatalf("open reader connection: %v", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close reader connection: %v", err)
		}
	}()
	steps := 0
	err = conn.Raw(func(dc any) error {
		driverConn, ok := dc.(driver.Conn)
		if !ok {
			return fmt.Errorf("driver connection has type %T, want driver.Conn", dc)
		}
		stmt, _, err := driverConn.Raw().Prepare(sqlText)
		if err != nil {
			return err
		}
		defer func() {
			if err := stmt.Close(); err != nil {
				t.Errorf("close statement: %v", err)
			}
		}()
		for i, arg := range args {
			var bindErr error
			switch value := arg.(type) {
			case int:
				bindErr = stmt.BindInt64(i+1, int64(value))
			case int64:
				bindErr = stmt.BindInt64(i+1, value)
			case string:
				bindErr = stmt.BindText(i+1, value)
			default:
				return fmt.Errorf("unsupported argument %T", arg)
			}
			if bindErr != nil {
				return bindErr
			}
		}
		rowCount := 0
		var topLocalID int64
		var peerTopLocalID int64
		for stmt.Step() {
			rowCount++
			if isChannelDialogs {
				topLocalID = stmt.ColumnInt64(25)
			}
			if isPeerChannelDialogs {
				peerTopLocalID = stmt.ColumnInt64(26)
			}
		}
		if err := stmt.Err(); err != nil {
			return fmt.Errorf("step summary query: %w", err)
		}
		if rowCount == 0 {
			return errors.New("summary query returned no rows")
		}
		if isChannelDialogs {
			wantTopLocalID, ok := values["top_local_id"].(int64)
			if !ok {
				return errors.New("channel dialog top local ID expectation is missing")
			}
			if topLocalID != wantTopLocalID {
				return fmt.Errorf("channel dialog top local ID = %d, want %d", topLocalID, wantTopLocalID)
			}
		}
		if isPeerChannelDialogs {
			wantTopLocalID, ok := values["top_local_id"].(int64)
			if !ok {
				return errors.New("peer channel dialog top local ID expectation is missing")
			}
			if peerTopLocalID != wantTopLocalID {
				return fmt.Errorf("peer channel dialog top local ID = %d, want %d", peerTopLocalID, wantTopLocalID)
			}
		}
		steps = stmt.Status(sqlite3.STMTSTATUS_VM_STEP, false)
		return nil
	})
	if err != nil {
		t.Fatalf("measure channel summary query: %v", err)
	}
	return steps
}

func TestChannelUnreadQueriesHaveFlatCostAcrossHistorySizes(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "channel-summary-cost.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot')`,
		`INSERT INTO channels (id, title, creator_id) VALUES (1, 'summary cost', 1)`,
		`INSERT INTO channel_state (channel_id) VALUES (1)`,
		`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1)`,
		`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id = 1`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed summary cost fixture: %v", err)
		}
	}

	measure := func(size int64, invisibleKind int64) map[string]int {
		t.Helper()
		for _, statement := range []string{
			`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id = 1`,
			`DELETE FROM channel_messages WHERE channel_id = 1`,
			`UPDATE channel_state SET next_local_id = 1 WHERE channel_id = 1`,
		} {
			if _, err := store.ExecContext(ctx, statement); err != nil {
				t.Fatalf("reset summary cost fixture: %v", err)
			}
		}
		insertSQL := `
			WITH RECURSIVE ids(local_id) AS (
				SELECT 1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1
			)
			INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, deleted, expires_at)
			SELECT 1, local_id, 1, 1700000000000000 + local_id, 'summary cost post',
			       CASE WHEN local_id > 1 THEN 1 ELSE 0 END, NULL
			FROM ids
		`
		switch invisibleKind {
		case 1:
			insertSQL = `
				WITH RECURSIVE ids(local_id) AS (
					SELECT 1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1
				)
				INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, deleted, expires_at)
				SELECT 1, local_id, 1, 1700000000000000 + local_id, 'summary cost post',
				       0, NULL
				FROM ids
			`
		case 2:
			// Make expiry order oppose local-ID order so a broad live-TTL scan shows up in VM steps.
			insertSQL = `
				WITH RECURSIVE ids(local_id) AS (
					SELECT 1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1
				)
				INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, deleted, expires_at)
				SELECT 1, local_id, 1, 1700000000000000 + local_id, 'summary cost post',
				       0, 4102444800000000 - local_id
				FROM ids
			`
		}
		if _, err := store.ExecContext(ctx, insertSQL, size); err != nil {
			t.Fatalf("seed %d channel posts: %v", size, err)
		}
		if invisibleKind == 1 {
			if _, err := store.ExecContext(ctx, `UPDATE channel_messages SET expires_at = -1 WHERE channel_id = 1 AND local_id > 1`); err != nil {
				t.Fatalf("expire %d trailing channel posts: %v", size-1, err)
			}
		}
		if _, err := store.ExecContext(ctx, `UPDATE channel_state SET next_local_id = ?1 WHERE channel_id = 1`, size+1); err != nil {
			t.Fatalf("advance channel allocator to %d: %v", size+1, err)
		}
		var hiddenRows int64
		if err := store.reader.QueryRowContext(ctx, `SELECT count(*) FROM channel_messages WHERE channel_id = 1 AND local_id > 1 AND (deleted = 1 OR expires_at <= sqlite_now_unix_micros())`).Scan(&hiddenRows); err != nil {
			t.Fatalf("count invisible trailing rows: %v", err)
		}
		wantHiddenRows := size - 1
		if invisibleKind == 2 {
			wantHiddenRows = 0
		}
		if hiddenRows != wantHiddenRows {
			t.Fatalf("%d rows, kind %d: found %d invisible trailing rows, want %d", size, invisibleKind, hiddenRows, wantHiddenRows)
		}
		if _, err := store.ExecContext(ctx, `UPDATE channel_post_summary_state SET ready = 1, expiring_ready = 1 WHERE channel_id = 1`); err != nil {
			t.Fatalf("initialize %d channel post summaries: %v", size, err)
		}
		var directTop int64
		if err := store.reader.QueryRowContext(ctx, `
			SELECT local_id FROM channel_messages
			WHERE channel_id = 1 AND deleted = 0 AND local_id > 0
			  AND (expires_at IS NULL OR expires_at > sqlite_now_unix_micros())
			ORDER BY local_id DESC LIMIT 1
		`).Scan(&directTop); err != nil {
			t.Fatalf("read direct top message: %v", err)
		}
		wantTopLocalID := int64(1)
		if invisibleKind == 2 {
			wantTopLocalID = size
		}
		if directTop != wantTopLocalID {
			t.Fatalf("direct top local ID = %d, want %d", directTop, wantTopLocalID)
		}
		if _, err := store.ExecContext(ctx, `UPDATE channel_read_state SET read_max_id = ?1 WHERE channel_id = 1 AND user_id = 1`, size/2); err != nil {
			t.Fatalf("advance read marker for %d posts: %v", size, err)
		}
		values := map[string]any{
			"channel_id":     int64(1),
			"channel_ids":    "[1]",
			"exclude_pinned": int64(0),
			"owner_id":       int64(1),
			"user_id":        int64(1),
			"top_local_id":   wantTopLocalID,
		}
		steps := map[string]int{
			"ChannelDialogsForUser":      channelSummaryQuerySteps(t, store, channelDialogsForUserSummarySQL, values),
			"PeerChannelDialogsForOwner": channelSummaryQuerySteps(t, store, peerChannelDialogsForOwnerSummarySQL, values),
			"ChannelReadStateForViewer":  channelSummaryQuerySteps(t, store, channelReadStateForViewerSummarySQL, values),
			"UnreadCountForOwner":        channelSummaryQuerySteps(t, store, unreadCountForOwnerSummarySQL, values),
		}
		return steps
	}

	smallDeleted := measure(100, 0)
	largeDeleted := measure(10_000, 0)
	smallExpired := measure(100, 1)
	largeExpired := measure(10_000, 1)
	smallUnexpiredTTL := measure(100, 2)
	largeUnexpiredTTL := measure(10_000, 2)
	for _, query := range []string{
		"ChannelDialogsForUser",
		"PeerChannelDialogsForOwner",
		"ChannelReadStateForViewer",
		"UnreadCountForOwner",
	} {
		for _, pair := range []struct {
			kind  string
			small map[string]int
			large map[string]int
		}{
			{kind: "deleted", small: smallDeleted, large: largeDeleted},
			{kind: "expired", small: smallExpired, large: largeExpired},
			{kind: "unexpired TTL", small: smallUnexpiredTTL, large: largeUnexpiredTTL},
		} {
			smallSteps := pair.small[query]
			largeSteps := pair.large[query]
			t.Logf("%s with %s trailing rows: 100 used %d VM steps; 10,000 used %d", query, pair.kind, smallSteps, largeSteps)
			if largeSteps > smallSteps+500 {
				t.Errorf("%s cost grew with %s history: 100 rows used %d VM steps, 10,000 rows used %d", query, pair.kind, smallSteps, largeSteps)
			}
		}
	}
}
