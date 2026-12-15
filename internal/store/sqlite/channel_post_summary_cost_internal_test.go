package sqlite

import (
	_ "embed"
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
		for stmt.Step() {
		}
		if err := stmt.Err(); err != nil {
			return fmt.Errorf("step summary query: %w", err)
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

	measure := func(size int64) map[string]int {
		t.Helper()
		if size > 100 {
			for _, statement := range []string{
				`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id = 1`,
				`DELETE FROM channel_messages WHERE channel_id = 1`,
				`UPDATE channel_state SET next_local_id = 1 WHERE channel_id = 1`,
			} {
				if _, err := store.ExecContext(ctx, statement); err != nil {
					t.Fatalf("reset summary cost fixture: %v", err)
				}
			}
		}
		if _, err := store.ExecContext(ctx, `
			WITH RECURSIVE ids(local_id) AS (
				SELECT 1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1
			)
			INSERT INTO channel_messages(channel_id, local_id, from_id, date, message)
			SELECT 1, local_id, 1, 1700000000000000 + local_id, 'summary cost post' FROM ids
		`, size); err != nil {
			t.Fatalf("seed %d channel posts: %v", size, err)
		}
		if _, err := store.ExecContext(ctx, `UPDATE channel_state SET next_local_id = ?1 WHERE channel_id = 1`, size+1); err != nil {
			t.Fatalf("advance channel allocator to %d: %v", size+1, err)
		}
		if _, err := store.ExecContext(ctx, `UPDATE channel_post_summary_state SET ready = 1, expiring_ready = 1 WHERE channel_id = 1`); err != nil {
			t.Fatalf("initialize %d channel post summaries: %v", size, err)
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
		}
		return map[string]int{
			"ChannelDialogsForUser":      channelSummaryQuerySteps(t, store, channelDialogsForUserSummarySQL, values),
			"PeerChannelDialogsForOwner": channelSummaryQuerySteps(t, store, peerChannelDialogsForOwnerSummarySQL, values),
			"ChannelReadStateForViewer":  channelSummaryQuerySteps(t, store, channelReadStateForViewerSummarySQL, values),
			"UnreadCountForOwner":        channelSummaryQuerySteps(t, store, unreadCountForOwnerSummarySQL, values),
		}
	}

	small := measure(100)
	large := measure(10_000)
	for _, query := range []string{
		"ChannelDialogsForUser",
		"PeerChannelDialogsForOwner",
		"ChannelReadStateForViewer",
		"UnreadCountForOwner",
	} {
		smallSteps := small[query]
		largeSteps := large[query]
		t.Logf("%s: 100 posts used %d VM steps; 10,000 posts used %d", query, smallSteps, largeSteps)
		if largeSteps > smallSteps+500 {
			t.Errorf("%s cost grew with history: 100 posts used %d VM steps, 10,000 posts used %d", query, smallSteps, largeSteps)
		}
	}
}
