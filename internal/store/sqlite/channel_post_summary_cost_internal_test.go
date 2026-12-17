package sqlite

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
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
	isChannelReadState := sqlText == channelReadStateForViewerSummarySQL
	isOwnerUnread := sqlText == unreadCountForOwnerSummarySQL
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
		var unreadCount int64
		for stmt.Step() {
			rowCount++
			if isChannelDialogs {
				unreadCount = stmt.ColumnInt64(15)
				topLocalID = stmt.ColumnInt64(25)
			}
			if isPeerChannelDialogs {
				unreadCount = stmt.ColumnInt64(18)
				peerTopLocalID = stmt.ColumnInt64(26)
			}
			if isChannelReadState {
				unreadCount = stmt.ColumnInt64(1)
			}
			if isOwnerUnread {
				unreadCount = stmt.ColumnInt64(0)
			}
		}
		if err := stmt.Err(); err != nil {
			return fmt.Errorf("step summary query: %w", err)
		}
		if rowCount == 0 {
			return errors.New("summary query returned no rows")
		}
		assertTop, ok := values["assert_top"].(bool)
		if !ok {
			assertTop = true
		}
		if isChannelDialogs && assertTop {
			wantTopLocalID, ok := values["top_local_id"].(int64)
			if !ok {
				return errors.New("channel dialog top local ID expectation is missing")
			}
			if topLocalID != wantTopLocalID {
				return fmt.Errorf("channel dialog top local ID = %d, want %d", topLocalID, wantTopLocalID)
			}
		}
		if isPeerChannelDialogs && assertTop {
			wantTopLocalID, ok := values["top_local_id"].(int64)
			if !ok {
				return errors.New("peer channel dialog top local ID expectation is missing")
			}
			if peerTopLocalID != wantTopLocalID {
				return fmt.Errorf("peer channel dialog top local ID = %d, want %d", peerTopLocalID, wantTopLocalID)
			}
		}
		if wantUnreadCount, ok := values["unread_count"].(int64); ok && unreadCount != wantUnreadCount {
			return fmt.Errorf("summary query unread count = %d, want %d", unreadCount, wantUnreadCount)
		}
		steps = stmt.Status(sqlite3.STMTSTATUS_VM_STEP, false)
		return nil
	})
	if err != nil {
		t.Fatalf("measure channel summary query: %v", err)
	}
	return steps
}

func channelSummaryQueryClockCalls(t *testing.T, store *DB, sqlText string, values map[string]any) int {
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
	clockCalls := 0
	err = conn.Raw(func(dc any) error {
		driverConn, ok := dc.(driver.Conn)
		if !ok {
			return fmt.Errorf("driver connection has type %T, want driver.Conn", dc)
		}
		raw := driverConn.Raw()
		if err := raw.CreateFunction("sqlite_now_unix_micros", 0, sqlite3.INNOCUOUS, func(ctx sqlite3.Context, _ ...sqlite3.Value) {
			clockCalls++
			ctx.ResultInt64(4102444799999999)
		}); err != nil {
			return fmt.Errorf("replace SQLite clock for test: %w", err)
		}
		stmt, _, err := raw.Prepare(sqlText)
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
		return nil
	})
	if err != nil {
		t.Fatalf("count statement clock calls: %v", err)
	}
	return clockCalls
}

func disableChannelMessageFixtureMaintenance(t *testing.T, store *DB) {
	t.Helper()
	// This fixture supplies explicit visibility and TTL values; unrelated maintenance only slows bulk setup.
	for _, statement := range []string{
		`DROP TRIGGER channel_messages_stamp_history_ttl`,
		`DROP TRIGGER channel_messages_search_fts_after_insert`,
		`DROP TRIGGER channel_messages_search_fts_after_delete`,
		`DROP TRIGGER channel_messages_search_fts_after_update`,
		`DROP TRIGGER channel_messages_search_postings_after_insert`,
		`DROP TRIGGER channel_messages_search_postings_after_delete`,
		`DROP TRIGGER channel_messages_search_postings_after_update`,
		`DROP INDEX channel_messages_expiring_post_idx`,
		`DROP INDEX channel_messages_file_idx`,
		`DROP INDEX channel_messages_history_date_idx`,
		`DROP INDEX channel_messages_history_service_count_idx`,
		`DROP INDEX channel_messages_history_ttl_expiry_idx`,
		`DROP INDEX channel_messages_history_ttl_local_idx`,
		`DROP INDEX channel_messages_history_ttl_service_date_idx`,
		`DROP INDEX channel_messages_history_ttl_service_local_idx`,
		`DROP INDEX channel_messages_random_uniq`,
		`DROP INDEX channel_messages_replies_idx`,
		`DROP INDEX channel_messages_sticker_document_channel_idx`,
	} {
		if _, err := store.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("disable channel message fixture maintenance: %v", err)
		}
	}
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
	disableChannelMessageFixtureMaintenance(t, store)
	if _, err := store.ExecContext(ctx, `DROP TRIGGER channel_post_summary_rebuild_after_ready`); err != nil {
		t.Fatalf("disable full summary rebuild in cost fixture: %v", err)
	}

	measure := func(size int64, invisibleKind int64) map[string]int {
		t.Helper()
		for _, statement := range []string{
			`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id = 1`,
			`DELETE FROM channel_messages WHERE channel_id = 1`,
			`DELETE FROM channel_post_summaries WHERE channel_id = 1`,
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
		if invisibleKind == 1 {
			insertSQL = `
				WITH RECURSIVE ids(local_id) AS (
					SELECT 1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1
				)
				INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, deleted, expires_at)
				SELECT 1, local_id, 1, 1700000000000000 + local_id, 'summary cost post',
				       0, 4102444800000000
				FROM ids
			`
		}
		if _, err := store.ExecContext(ctx, insertSQL, size); err != nil {
			t.Fatalf("seed %d channel posts: %v", size, err)
		}
		if invisibleKind == 1 {
			if _, err := store.ExecContext(ctx, `UPDATE channel_messages SET expires_at = -1 WHERE channel_id = 1 AND local_id > ?1`, size-32); err != nil {
				t.Fatalf("expire 32 trailing channel posts at history size %d: %v", size, err)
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
		if invisibleKind == 1 {
			wantHiddenRows = 32
		}
		if hiddenRows != wantHiddenRows {
			t.Fatalf("%d rows, kind %d: found %d invisible trailing rows, want %d", size, invisibleKind, hiddenRows, wantHiddenRows)
		}
		seedChannelSummarySuffixForCost(t, ctx, store, 1, 1, size/2)
		if _, err := store.ExecContext(ctx, `UPDATE channel_post_summary_state SET ready = 1 WHERE channel_id = 1`); err != nil {
			t.Fatalf("mark %d channel post summaries ready: %v", size, err)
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
		wantTop := int64(1)
		if invisibleKind == 1 {
			wantTop = size - 32
		}
		if directTop != wantTop {
			t.Fatalf("direct top local ID = %d, want %d", directTop, wantTop)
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
			"top_local_id":   wantTop,
		}
		steps := map[string]int{
			"ChannelDialogsForUser":      channelSummaryQuerySteps(t, store, channelDialogsForUserSummarySQL, values),
			"PeerChannelDialogsForOwner": channelSummaryQuerySteps(t, store, peerChannelDialogsForOwnerSummarySQL, values),
			"ChannelReadStateForViewer":  channelSummaryQuerySteps(t, store, channelReadStateForViewerSummarySQL, values),
			"UnreadCountForOwner":        channelSummaryQuerySteps(t, store, unreadCountForOwnerSummarySQL, values),
		}
		return steps
	}
	measureUnready := func(size int64) map[string]int {
		t.Helper()
		for _, statement := range []string{
			`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id = 1`,
			`DELETE FROM channel_messages WHERE channel_id = 1`,
			`DELETE FROM channel_post_summaries WHERE channel_id = 1`,
			`UPDATE channel_state SET next_local_id = 1 WHERE channel_id = 1`,
		} {
			if _, err := store.ExecContext(ctx, statement); err != nil {
				t.Fatalf("reset unready summary cost fixture: %v", err)
			}
		}
		if _, err := store.ExecContext(ctx, `
			WITH RECURSIVE ids(local_id) AS (
				SELECT 1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1
			)
			INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, deleted, expires_at)
			SELECT 1, local_id, 1, 1700000000000000 + local_id, 'unready summary cost post', 0, NULL
			FROM ids
		`, size); err != nil {
			t.Fatalf("seed %d visible unready channel posts: %v", size, err)
		}
		if _, err := store.ExecContext(ctx, `UPDATE channel_state SET next_local_id = ?1 WHERE channel_id = 1`, size+1); err != nil {
			t.Fatalf("advance unready channel allocator to %d: %v", size+1, err)
		}
		var visibleRows int64
		if err := store.reader.QueryRowContext(ctx, `
			SELECT count(*) FROM channel_messages
			WHERE channel_id = 1 AND deleted = 0 AND action_type = 0 AND expires_at IS NULL
		`).Scan(&visibleRows); err != nil {
			t.Fatalf("count visible unready rows: %v", err)
		}
		if visibleRows != size {
			t.Fatalf("visible unready rows = %d, want %d", visibleRows, size)
		}
		values := map[string]any{
			"channel_id":     int64(1),
			"channel_ids":    "[1]",
			"exclude_pinned": int64(0),
			"owner_id":       int64(1),
			"user_id":        int64(1),
			"top_local_id":   size,
		}
		return map[string]int{
			"ChannelDialogsForUser":      channelSummaryQuerySteps(t, store, channelDialogsForUserSummarySQL, values),
			"PeerChannelDialogsForOwner": channelSummaryQuerySteps(t, store, peerChannelDialogsForOwnerSummarySQL, values),
			"ChannelReadStateForViewer":  channelSummaryQuerySteps(t, store, channelReadStateForViewerSummarySQL, values),
			"UnreadCountForOwner":        channelSummaryQuerySteps(t, store, unreadCountForOwnerSummarySQL, values),
		}
	}

	smallDeleted := measure(100, 0)
	largeDeleted := measure(10_000, 0)
	smallExpired := measure(100, 1)
	largeExpired := measure(10_000, 1)
	smallUnready := measureUnready(100)
	largeUnready := measureUnready(10_000)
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
			{kind: "expired fixed suffix", small: smallExpired, large: largeExpired},
			{kind: "unready visible", small: smallUnready, large: largeUnready},
		} {
			smallSteps := pair.small[query]
			largeSteps := pair.large[query]
			t.Logf("%s with %s trailing rows: 100 used %d VM steps; 10,000 used %d", query, pair.kind, smallSteps, largeSteps)
			if largeSteps > smallSteps+500 {
				t.Errorf("%s cost grew with %s history: 100 rows used %d VM steps, 10,000 rows used %d", query, pair.kind, smallSteps, largeSteps)
			}
		}
	}

	t.Run("TTL dialog previews stay flat below expired suffixes", func(t *testing.T) {
		measureTTLDialogCosts(t)
	})
}

func TestChannelUnreadQueriesStayFlatWithCompleteSummaries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "channel-summary-complete-cost.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot'), (2, 'bot'), (3, 'bot'), (4, 'bot'), (5, 'bot'), (6, 'bot')`,
		`INSERT INTO channels (id, title, creator_id) VALUES (1, 'small complete summary', 2), (2, 'large complete summary', 5)`,
		`INSERT INTO channel_state (channel_id, next_local_id) VALUES (1, 11), (2, 1001)`,
		`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1), (2, 4)`,
		`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id IN (1, 2)`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed complete-summary cost fixture: %v", err)
		}
	}
	disableChannelMessageFixtureMaintenance(t, store)
	if _, err := store.ExecContext(ctx, `
		WITH RECURSIVE
		histories(channel_id, size, viewer_id, author_id) AS (
			VALUES (1, 10, 1, 2), (2, 1000, 4, 5)
		),
		ids(local_id) AS (
			SELECT 1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < 1000
		)
		INSERT INTO channel_messages(channel_id, local_id, from_id, date, message, deleted, expires_at)
		SELECT histories.channel_id, ids.local_id,
		       CASE WHEN ids.local_id % 2 = 0 THEN histories.viewer_id ELSE histories.author_id END,
		       1700000000000000 + ids.local_id, 'complete summary cost post', 0, NULL
		FROM histories JOIN ids ON ids.local_id <= histories.size
	`); err != nil {
		t.Fatalf("seed complete-summary source posts: %v", err)
	}
	if _, err := store.ExecContext(ctx, `
		INSERT INTO channel_read_state(channel_id, user_id, read_max_id)
		VALUES (1, 1, 8), (2, 4, 800)
		ON CONFLICT(channel_id, user_id) DO UPDATE SET read_max_id = excluded.read_max_id
	`); err != nil {
		t.Fatalf("seed complete-summary read markers: %v", err)
	}
	if _, err := store.ExecContext(ctx, `UPDATE channel_post_summary_state SET ready = 1 WHERE channel_id IN (1, 2)`); err != nil {
		t.Fatalf("rebuild complete channel summaries: %v", err)
	}

	type result struct {
		steps map[string]int
		nodes int64
	}
	measure := func(channelID, userID, size, wantUnread int64) result {
		t.Helper()
		var ready bool
		if err := store.reader.QueryRowContext(ctx, `
			SELECT ready FROM channel_post_summary_state WHERE channel_id = ?1
		`, channelID).Scan(&ready); err != nil || !ready {
			t.Fatalf("channel %d summary readiness = %v, err %v; want ready", channelID, ready, err)
		}
		var nodes int64
		if err := store.reader.QueryRowContext(ctx, `
			SELECT count(*) FROM channel_post_summaries WHERE channel_id = ?1
		`, channelID).Scan(&nodes); err != nil {
			t.Fatalf("count channel %d complete summary nodes: %v", channelID, err)
		}
		if nodes < size*2 {
			t.Fatalf("channel %d has %d summary nodes for %d posts, want at least two complete scope leaves per post", channelID, nodes, size)
		}
		values := map[string]any{
			"channel_id":     channelID,
			"channel_ids":    fmt.Sprintf("[%d]", channelID),
			"exclude_pinned": int64(0),
			"owner_id":       userID,
			"user_id":        userID,
			"top_local_id":   size,
			"unread_count":   wantUnread,
		}
		steps := map[string]int{
			"ChannelDialogsForUser":      channelSummaryQuerySteps(t, store, channelDialogsForUserSummarySQL, values),
			"PeerChannelDialogsForOwner": channelSummaryQuerySteps(t, store, peerChannelDialogsForOwnerSummarySQL, values),
			"ChannelReadStateForViewer":  channelSummaryQuerySteps(t, store, channelReadStateForViewerSummarySQL, values),
			"UnreadCountForOwner":        channelSummaryQuerySteps(t, store, unreadCountForOwnerSummarySQL, values),
		}
		return result{steps: steps, nodes: nodes}
	}

	small := measure(1, 1, 10, 1)
	large := measure(2, 4, 1000, 100)
	if large.nodes < small.nodes*5 {
		t.Fatalf("complete summary rows grew too little: 10 posts had %d nodes, 1,000 had %d", small.nodes, large.nodes)
	}
	for _, query := range []string{
		"ChannelDialogsForUser",
		"PeerChannelDialogsForOwner",
		"ChannelReadStateForViewer",
		"UnreadCountForOwner",
	} {
		smallSteps := small.steps[query]
		largeSteps := large.steps[query]
		t.Logf("%s with complete summaries: 10 posts used %d VM steps; 1,000 used %d; summary nodes %d vs %d", query, smallSteps, largeSteps, small.nodes, large.nodes)
		if largeSteps > smallSteps+500 {
			t.Errorf("%s cost grew with complete summary history: 10 posts used %d VM steps, 1,000 used %d", query, smallSteps, largeSteps)
		}
	}
}

type channelSummaryCostSuffix struct {
	depth  int64
	prefix int64
	total  int64
	author int64
}

func seedChannelSummarySuffixForCost(t *testing.T, ctx context.Context, store *DB, channelID, userID, marker int64) {
	t.Helper()
	// Seed only the unread suffix nodes these queries read; rebuilding the full
	// trie for 10,000 rows dominates the SQLite race suite without adding coverage.
	suffixes := make([]channelSummaryCostSuffix, 0, 62)
	for depth := int64(1); depth <= 62; depth++ {
		if (marker>>(63-depth))&1 != 0 {
			continue
		}
		suffixes = append(suffixes, channelSummaryCostSuffix{
			depth:  depth,
			prefix: ((marker >> (64 - depth)) << 1) | 1,
		})
	}

	rows, err := store.reader.QueryContext(ctx, `
		SELECT local_id, from_id
		FROM channel_messages
		WHERE channel_id = ?1 AND local_id > ?2 AND deleted = 0 AND action_type = 0
	`, channelID, marker)
	if err != nil {
		t.Fatalf("read source posts for cost summary: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close source posts for cost summary: %v", err)
		}
	}()
	var sourceCount, sourceAuthorCount, markerSuccessorCount, markerSuccessorAuthorCount int64
	for rows.Next() {
		var localID, fromID int64
		if err := rows.Scan(&localID, &fromID); err != nil {
			t.Fatalf("scan source post for cost summary: %v", err)
		}
		sourceCount++
		if fromID == userID {
			sourceAuthorCount++
		}
		if marker > 0 && marker%2 == 0 && localID == marker+1 {
			markerSuccessorCount++
			if fromID == userID {
				markerSuccessorAuthorCount++
			}
			continue
		}
		matched := false
		for i := range suffixes {
			suffix := &suffixes[i]
			if localID>>(63-suffix.depth) != suffix.prefix {
				continue
			}
			suffix.total++
			if fromID == userID {
				suffix.author++
			}
			matched = true
			break
		}
		if !matched {
			t.Fatalf("source post %d is not covered by the unread suffix keys", localID)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate source posts for cost summary: %v", err)
	}
	var suffixCount, suffixAuthorCount int64
	for _, suffix := range suffixes {
		suffixCount += suffix.total
		suffixAuthorCount += suffix.author
	}
	if suffixCount+markerSuccessorCount != sourceCount || suffixAuthorCount+markerSuccessorAuthorCount != sourceAuthorCount {
		t.Fatalf("suffix counts = (%d, %d), marker successor = (%d, %d), source rows = (%d, %d)", suffixCount, suffixAuthorCount, markerSuccessorCount, markerSuccessorAuthorCount, sourceCount, sourceAuthorCount)
	}

	var statement strings.Builder
	args := make([]any, 0, len(suffixes)*12)
	appendScope := func(scopeKind, authorID int64, authorScope bool) {
		for _, suffix := range suffixes {
			liveCount := suffix.total
			if authorScope {
				liveCount = suffix.author
			}
			if liveCount == 0 {
				continue
			}
			if statement.Len() > 0 {
				statement.WriteString(", ")
			}
			statement.WriteString("(?, ?, ?, ?, ?, ?)")
			args = append(args, channelID, scopeKind, authorID, suffix.depth, suffix.prefix, liveCount)
		}
	}
	appendScope(0, 0, false)
	appendScope(1, userID, true)
	if statement.Len() == 0 {
		return
	}
	_, err = store.ExecContext(ctx, `
		INSERT INTO channel_post_summaries(channel_id, scope_kind, author_id, depth, prefix, live_count)
		VALUES `+statement.String(), args...)
	if err != nil {
		t.Fatalf("seed unread suffix summaries from source posts: %v", err)
	}
}

func measureTTLDialogCosts(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "channel-summary-ttl-cost.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite TTL cost store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite TTL cost store: %v", err)
		}
	})
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot'), (2, 'bot'), (3, 'bot'), (4, 'bot'), (5, 'bot'), (6, 'bot'), (7, 'bot'), (8, 'bot'), (9, 'bot'), (10, 'bot'), (11, 'bot'), (12, 'bot'), (13, 'bot'), (14, 'bot'), (15, 'bot'), (16, 'bot'), (17, 'bot'), (18, 'bot')`,
		`INSERT INTO channels (id, title, creator_id, ttl_period) VALUES
			(1, 'small live TTL history', 1, 86400), (2, 'large live TTL history', 1, 86400),
			(3, 'small expired TTL suffix', 1, 86400), (4, 'large expired TTL suffix', 1, 86400),
			(5, 'small live TTL history behind expired suffix', 1, 86400),
			(6, 'large live TTL history behind expired suffix', 1, 86400),
			(7, 'small unready summary TTL history behind expired suffix', 1, 86400),
			(8, 'large unready summary TTL history behind expired suffix', 1, 86400),
			(9, 'small ready summary TTL history before TTL rebuild', 1, 86400),
			(10, 'large ready summary TTL history before TTL rebuild', 1, 86400),
			(11, 'small no-live TTL history before TTL rebuild', 1, 86400),
			(12, 'large no-live TTL history before TTL rebuild', 1, 86400),
			(13, 'small live TTL history below availability floor', 1, 86400),
			(14, 'large live TTL history below availability floor', 1, 86400),
			(15, 'small live TTL post below floor with expired suffix', 1, 86400),
			(16, 'large live TTL post below floor with expired suffix', 1, 86400),
			(17, 'small live TTL post above floor with expired suffix', 1, 86400),
			(18, 'large live TTL post above floor with expired suffix', 1, 86400)`,
		`INSERT INTO channel_state (channel_id) VALUES (1), (2), (3), (4), (5), (6), (7), (8), (9), (10), (11), (12), (13), (14), (15), (16), (17), (18)`,
		`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1), (2, 2), (3, 3), (4, 4), (5, 5), (6, 6), (7, 7), (8, 8), (9, 9), (10, 10), (11, 11), (12, 12), (13, 13), (14, 14), (15, 15), (16, 16), (17, 17), (18, 18)`,
		`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id BETWEEN 1 AND 18`,
		`UPDATE channel_post_dialog_ttl_state SET ready = 0 WHERE channel_id BETWEEN 1 AND 18`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed SQLite TTL cost fixture: %v", err)
		}
	}
	disableChannelMessageFixtureMaintenance(t, store)
	if _, err := store.ExecContext(ctx, `DROP INDEX channel_messages_visible_ttl_local_idx`); err != nil {
		t.Fatalf("defer TTL local index construction until after bulk seeding: %v", err)
	}

	type history struct {
		channelID      int64
		userID         int64
		liveStartID    int64
		liveRows       int64
		expiredStartID int64
		expiredRows    int64
		floor          int64
		wantTop        int64
	}
	histories := []history{
		// Keep the newest row expired, with live TTL rows below it.
		{channelID: 1, userID: 1, liveRows: 100, expiredRows: 1, wantTop: 100},
		{channelID: 2, userID: 2, liveRows: 10_000, expiredRows: 1, wantTop: 10_000},
		// Keep one live TTL candidate below a long suffix of expired posts.
		{channelID: 3, userID: 3, liveRows: 1, expiredRows: 100, wantTop: 1},
		{channelID: 4, userID: 4, liveRows: 1, expiredRows: 10_000, wantTop: 1},
		// Keep many live TTL candidates below an expired suffix longer than the
		// local-ID probe window while the TTL prefix summaries are ready.
		{channelID: 5, userID: 5, liveRows: 100, expiredRows: 100, wantTop: 100},
		{channelID: 6, userID: 6, liveRows: 10_000, expiredRows: 100, wantTop: 10_000},
		// When unread summaries are unavailable, dialog reads will be refused;
		// they must skip this history-sized TTL preview fallback altogether.
		{channelID: 7, userID: 7, liveRows: 100, expiredRows: 32},
		{channelID: 8, userID: 8, liveRows: 10_000, expiredRows: 32},
		// Ready unread summaries do not imply that the TTL prefix index has been
		// initialized for an existing channel; preview lookup must stop at the
		// first live TTL row after a fixed expired run.
		{channelID: 9, userID: 9, liveRows: 100, expiredRows: 32, wantTop: 100},
		{channelID: 10, userID: 10, liveRows: 10_000, expiredRows: 32, wantTop: 10_000},
		// With no live TTL row, the expiry index should prove the empty result
		// without walking a history-sized suffix through the local-ID index.
		{channelID: 11, userID: 11, expiredRows: 100},
		{channelID: 12, userID: 12, expiredRows: 10_000},
		// Live rows below the availability floor must not make the empty-result
		// check walk every expiry-index entry.
		{channelID: 13, userID: 13, liveRows: 100, floor: 100},
		{channelID: 14, userID: 14, liveRows: 10_000, floor: 10_000},
		// Ready dialog prefixes stay independent while expiring summaries remain pending.
		{channelID: 15, userID: 15, liveStartID: 2, liveRows: 1, expiredStartID: 4, expiredRows: 100, floor: 3},
		{channelID: 16, userID: 16, liveStartID: 2, liveRows: 1, expiredStartID: 4, expiredRows: 10_000, floor: 3},
		{channelID: 17, userID: 17, liveStartID: 4, liveRows: 1, expiredStartID: 5, expiredRows: 100, floor: 3, wantTop: 4},
		{channelID: 18, userID: 18, liveStartID: 4, liveRows: 1, expiredStartID: 5, expiredRows: 10_000, floor: 3, wantTop: 4},
	}
	for _, history := range histories {
		liveStartID := history.liveStartID
		if liveStartID == 0 {
			liveStartID = 1
		}
		lastLiveID := int64(0)
		if history.liveRows > 0 {
			lastLiveID = liveStartID + history.liveRows - 1
			// A shared live expiry keeps the synthetic prefix table compact; mutation tests cover multiple expiry values.
			_, err := store.ExecContext(ctx, `
				WITH RECURSIVE ids(local_id) AS (
					SELECT ?1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1 + ?2 - 1
				)
				INSERT INTO channel_messages(channel_id, local_id, from_id, date, ttl_period, message, deleted, expires_at)
			SELECT ?3, local_id, ?4, 4102444800000000 - 86400000000, 86400, 'summary cost post',
			       0, 4102444800000000
				FROM ids
			`, liveStartID, history.liveRows, history.channelID, history.userID)
			if err != nil {
				t.Fatalf("seed %d unexpired TTL posts in channel %d: %v", history.liveRows, history.channelID, err)
			}
		}
		expiredStartID := history.expiredStartID
		if expiredStartID == 0 {
			expiredStartID = lastLiveID + 1
		}
		if history.expiredRows > 0 {
			_, err := store.ExecContext(ctx, `
				WITH RECURSIVE ids(local_id) AS (
					SELECT ?1 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1 + ?2 - 1
				)
				INSERT INTO channel_messages(channel_id, local_id, from_id, date, ttl_period, message, deleted, expires_at)
				SELECT ?3, local_id, ?4, 4102444800000000 - 86400000000 - local_id, 86400, 'expired TTL post', 0, -1
				FROM ids
			`, expiredStartID, history.expiredRows, history.channelID, history.userID)
			if err != nil {
				t.Fatalf("seed %d expired TTL posts in channel %d: %v", history.expiredRows, history.channelID, err)
			}
		}
		if history.floor > 0 {
			if _, err := store.ExecContext(ctx, `UPDATE channel_participants SET available_min_id = ?1 WHERE channel_id = ?2 AND user_id = ?3`, history.floor, history.channelID, history.userID); err != nil {
				t.Fatalf("set availability floor %d for channel %d: %v", history.floor, history.channelID, err)
			}
		}
		lastLocalID := lastLiveID
		if history.expiredRows > 0 {
			lastLocalID = max(lastLocalID, expiredStartID+history.expiredRows-1)
		}
		if _, err := store.ExecContext(ctx, `UPDATE channel_state SET next_local_id = ?1 WHERE channel_id = ?2`, lastLocalID+1, history.channelID); err != nil {
			t.Fatalf("advance TTL channel %d allocator: %v", history.channelID, err)
		}
		var liveTTLRows, expiredTTLRows int64
		if err := store.reader.QueryRowContext(ctx, `
			SELECT count(*) FROM channel_messages
			WHERE channel_id = ?1 AND local_id >= ?2 AND local_id < ?3 AND deleted = 0
			  AND ttl_period = 86400 AND expires_at > sqlite_now_unix_micros()
		`, history.channelID, liveStartID, liveStartID+history.liveRows).Scan(&liveTTLRows); err != nil {
			t.Fatalf("check %d unexpired TTL posts in channel %d: %v", history.liveRows, history.channelID, err)
		}
		if liveTTLRows != history.liveRows {
			t.Fatalf("channel %d has %d live TTL posts, want %d", history.channelID, liveTTLRows, history.liveRows)
		}
		if err := store.reader.QueryRowContext(ctx, `
			SELECT count(*) FROM channel_messages
			WHERE channel_id = ?1 AND local_id >= ?2 AND local_id < ?3 AND deleted = 0
			  AND ttl_period = 86400 AND expires_at <= sqlite_now_unix_micros()
		`, history.channelID, expiredStartID, expiredStartID+history.expiredRows).Scan(&expiredTTLRows); err != nil {
			t.Fatalf("count expired TTL suffix in channel %d: %v", history.channelID, err)
		}
		if expiredTTLRows != history.expiredRows {
			t.Fatalf("channel %d has %d expired TTL suffix rows, want %d", history.channelID, expiredTTLRows, history.expiredRows)
		}
	}
	if _, err := store.ExecContext(ctx, `
		CREATE INDEX channel_messages_visible_ttl_local_idx
		ON channel_messages(channel_id, local_id DESC)
		WHERE deleted = 0 AND expires_at IS NOT NULL
	`); err != nil {
		t.Fatalf("create TTL local index for dialog cost queries: %v", err)
	}
	// This cost fixture needs exact live prefixes; the separate mutation test checks
	// full from-source rebuilds, including expired rows.
	if _, err := store.ExecContext(ctx, `
		INSERT INTO channel_post_dialog_ttl_expiries(channel_id, depth, prefix, expires_at, post_count)
		WITH RECURSIVE
		histories(channel_id, first_local_id, live_rows) AS (
			VALUES (1, 1, 100), (2, 1, 10000), (3, 1, 1), (4, 1, 1),
			       (5, 1, 100), (6, 1, 10000), (15, 2, 1), (16, 2, 1),
			       (17, 4, 1), (18, 4, 1)
		),
		depths(depth) AS (
			SELECT 0 UNION ALL SELECT depth + 1 FROM depths WHERE depth < 62
		),
		prefixes(channel_id, first_local_id, live_rows, depth, prefix, max_prefix) AS (
			SELECT histories.channel_id, histories.first_local_id, histories.live_rows, depths.depth,
			       histories.first_local_id >> (63 - depths.depth),
			       (histories.first_local_id + histories.live_rows - 1) >> (63 - depths.depth)
			FROM histories CROSS JOIN depths
			UNION ALL
			SELECT channel_id, first_local_id, live_rows, depth, prefix + 1, max_prefix
			FROM prefixes WHERE prefix < max_prefix
		)
		SELECT channel_id, depth, prefix, 4102444800000000,
		       CASE WHEN depth = 0 THEN live_rows
		            ELSE min(first_local_id + live_rows, (prefix + 1) << (63 - depth))
	                   - max(first_local_id, prefix << (63 - depth))
	       END
		FROM prefixes
		WHERE 1
		ON CONFLICT(channel_id, depth, prefix, expires_at)
		DO UPDATE SET post_count = excluded.post_count
	`); err != nil {
		t.Fatalf("seed live TTL dialog expiry prefixes for cost fixtures: %v", err)
	}
	if _, err := store.ExecContext(ctx, `DROP TRIGGER channel_post_dialog_ttl_expiries_after_ready`); err != nil {
		t.Fatalf("skip full TTL prefix rebuild in the cost fixture: %v", err)
	}
	if _, err := store.ExecContext(ctx, `DROP TRIGGER channel_post_summary_rebuild_after_ready`); err != nil {
		t.Fatalf("disable summary rebuild in TTL cost fixture: %v", err)
	}
	if _, err := store.ExecContext(ctx, `
		UPDATE channel_post_summary_state SET ready = 1
		WHERE channel_id BETWEEN 1 AND 6 OR channel_id BETWEEN 9 AND 18
	`); err != nil {
		t.Fatalf("mark ready TTL dialog summaries ready: %v", err)
	}
	if _, err := store.ExecContext(ctx, `UPDATE channel_post_dialog_ttl_state SET ready = 1 WHERE channel_id BETWEEN 1 AND 6 OR channel_id BETWEEN 15 AND 18`); err != nil {
		t.Fatalf("mark TTL dialog expiry prefixes ready: %v", err)
	}
	for _, history := range histories {
		liveStartID := history.liveStartID
		if liveStartID == 0 {
			liveStartID = 1
		}
		lastLocalID := int64(0)
		if history.liveRows > 0 {
			lastLocalID = liveStartID + history.liveRows - 1
		}
		expiredStartID := history.expiredStartID
		if expiredStartID == 0 {
			expiredStartID = lastLocalID + 1
		}
		if history.expiredRows > 0 {
			lastLocalID = max(lastLocalID, expiredStartID+history.expiredRows-1)
		}
		readMaxID := lastLocalID
		if _, err := store.ExecContext(ctx, `UPDATE channel_read_state SET read_max_id = ?1 WHERE channel_id = ?2 AND user_id = ?3`, readMaxID, history.channelID, history.userID); err != nil {
			t.Fatalf("mark TTL channel %d posts read: %v", history.channelID, err)
		}
	}

	measure := func(history history) map[string]int {
		t.Helper()
		values := map[string]any{
			"channel_id":     history.channelID,
			"channel_ids":    fmt.Sprintf("[%d]", history.channelID),
			"exclude_pinned": int64(0),
			"owner_id":       history.userID,
			"user_id":        history.userID,
			"top_local_id":   history.wantTop,
			"assert_top":     history.channelID < 7 || history.channelID > 8,
		}
		return map[string]int{
			"ChannelDialogsForUser":      channelSummaryQuerySteps(t, store, channelDialogsForUserSummarySQL, values),
			"PeerChannelDialogsForOwner": channelSummaryQuerySteps(t, store, peerChannelDialogsForOwnerSummarySQL, values),
		}
	}

	for _, scenario := range []struct {
		name         string
		small, large history
	}{
		{name: "live TTL rows below one expired newest row", small: histories[0], large: histories[1]},
		{name: "one live TTL row below an expired suffix", small: histories[2], large: histories[3]},
		{name: "many live TTL rows below an expired suffix", small: histories[4], large: histories[5]},
		{name: "ready summaries with an unready TTL prefix index", small: histories[8], large: histories[9]},
		{name: "no live TTL rows with an unready TTL prefix index", small: histories[10], large: histories[11]},
		{name: "live TTL rows below availability floor with an unready TTL prefix index", small: histories[12], large: histories[13]},
		{name: "one live TTL post below floor with an independent ready prefix", small: histories[14], large: histories[15]},
		{name: "one live TTL post above floor with an independent ready prefix", small: histories[16], large: histories[17]},
	} {
		smallSteps := measure(scenario.small)
		largeSteps := measure(scenario.large)
		for _, query := range []string{"ChannelDialogsForUser", "PeerChannelDialogsForOwner"} {
			t.Logf("%s with %s: 100 used %d VM steps; 10,000 used %d", query, scenario.name, smallSteps[query], largeSteps[query])
			if largeSteps[query] > smallSteps[query]+500 {
				t.Errorf("%s cost grew with %s: 100 rows used %d VM steps, 10,000 rows used %d", query, scenario.name, smallSteps[query], largeSteps[query])
			}
		}
	}
	for _, history := range histories[8:14] {
		var summaryReady, ttlReady bool
		if err := store.reader.QueryRowContext(ctx, `
			SELECT summary.ready, dialog_ttl.ready
			FROM channel_post_summary_state AS summary
			JOIN channel_post_dialog_ttl_state AS dialog_ttl USING (channel_id)
			WHERE channel_id = ?1
		`, history.channelID).Scan(&summaryReady, &ttlReady); err != nil {
			t.Fatalf("read readiness for channel %d: %v", history.channelID, err)
		}
		if !summaryReady || ttlReady {
			t.Fatalf("channel %d summary readiness = %v, TTL prefix readiness = %v; want ready summary and unready TTL prefixes", history.channelID, summaryReady, ttlReady)
		}
	}
	for _, history := range histories[14:] {
		var summaryReady, expiringReady, ttlReady bool
		if err := store.reader.QueryRowContext(ctx, `
			SELECT summary.ready, summary.expiring_ready, dialog_ttl.ready
			FROM channel_post_summary_state AS summary
			JOIN channel_post_dialog_ttl_state AS dialog_ttl USING (channel_id)
			WHERE channel_id = ?1
		`, history.channelID).Scan(&summaryReady, &expiringReady, &ttlReady); err != nil {
			t.Fatalf("read independent readiness for channel %d: %v", history.channelID, err)
		}
		if !summaryReady || expiringReady || !ttlReady {
			t.Fatalf("channel %d summary ready = %v, expiring ready = %v, dialog TTL ready = %v; want true, false, true", history.channelID, summaryReady, expiringReady, ttlReady)
		}
	}

	smallUnreadySteps := measure(histories[6])
	largeUnreadySteps := measure(histories[7])
	for _, query := range []string{"ChannelDialogsForUser", "PeerChannelDialogsForOwner"} {
		smallSteps := smallUnreadySteps[query]
		largeSteps := largeUnreadySteps[query]
		t.Logf("%s with unready summaries and 32 expired TTL rows: 100 used %d VM steps; 10,000 used %d", query, smallSteps, largeSteps)
		if largeSteps > smallSteps+500 {
			t.Errorf("%s unready preview cost grew with live TTL history: 100 rows used %d VM steps, 10,000 rows used %d", query, smallSteps, largeSteps)
		}
	}
	clockValues := map[string]any{
		"channel_id":     int64(1),
		"channel_ids":    "[1]",
		"exclude_pinned": int64(0),
		"owner_id":       int64(1),
		"user_id":        int64(1),
		"top_local_id":   int64(100),
	}
	for name, query := range map[string]string{
		"ChannelDialogsForUser":      channelDialogsForUserSummarySQL,
		"PeerChannelDialogsForOwner": peerChannelDialogsForOwnerSummarySQL,
	} {
		if calls := channelSummaryQueryClockCalls(t, store, query, clockValues); calls != 1 {
			t.Errorf("%s evaluated the SQLite statement clock %d times, want exactly once", name, calls)
		}
	}
}
