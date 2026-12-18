package sqlite

import (
	_ "embed"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

//go:embed queries_only/ChannelHistoryPageByDatePositive.sql
var channelHistoryPageByDateSQL string

//go:embed queries_only/ChannelHistoryPageByDateNegative.sql
var channelHistoryPageByDateNegativeSQL string

//go:embed queries_only/ChannelHistoryPageByDateCursor.sql
var channelHistoryPageByDateCursorSQL string

var sqlcArgPattern = regexp.MustCompile(`sqlc\.arg\(([a-z_]+)\)`)

func TestChannelHistoryPageByDateUsesBoundedStreamSeeksAtHistorySizes(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "channel-history-page-cost.db"), make([]byte, 32), Options{})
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
		`INSERT INTO channels (id, title, creator_id, ttl_period) VALUES (1, 'history cost', 1, 86400)`,
		// This fixture measures history query plans; summary write maintenance
		// is covered by dedicated tests and would dominate its 100k-row load.
		`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id = 1`,
		`INSERT INTO channel_state (channel_id) VALUES (1)`,
		`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1)`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed channel history page fixture: %v", err)
		}
	}

	// This old date makes the growing history an expired TTL backlog. Cursor
	// plans must jump to each TTL's live date window instead of filtering it by ID.
	const baseDate = int64(1700000000)
	seedRange := func(firstID, lastID int64) {
		t.Helper()
		if _, err := store.ExecContext(ctx, `
			WITH RECURSIVE ids(local_id) AS (
				SELECT ?1
				UNION ALL
				SELECT local_id + 1 FROM ids WHERE local_id < ?2
			)
			INSERT INTO channel_messages (channel_id, local_id, from_id, date, message)
			SELECT 1, local_id, 1, (?3 + local_id) * 1000000, 'history page cost fixture'
			FROM ids
		`, firstID, lastID, baseDate); err != nil {
			t.Fatalf("seed channel history rows %d through %d: %v", firstID, lastID, err)
		}
		if _, err := store.ExecContext(ctx, `ANALYZE channel_messages`); err != nil {
			t.Fatalf("analyze channel history after %d rows: %v", lastID, err)
		}
	}
	seedLiveTTLWindow := func(firstID int64) {
		t.Helper()
		var now int64
		if err := store.QueryRowContext(ctx, `SELECT sqlite_now_unix_micros()`).Scan(&now); err != nil {
			t.Fatalf("read SQLite clock for live TTL fixture: %v", err)
		}
		localID := firstID
		for _, ttl := range []int64{86400, 604800, 2592000} {
			for _, ageFraction := range []int64{4, 2} {
				date := now - ttl*1000000/ageFraction
				if _, err := store.ExecContext(ctx, `
					INSERT INTO channel_messages (channel_id, local_id, from_id, date, message)
					VALUES (1, ?1, 1, ?2, 'live TTL page cost fixture')
				`, localID, date); err != nil {
					t.Fatalf("seed live TTL row %d: %v", localID, err)
				}
				if _, err := store.ExecContext(ctx, `
					UPDATE channel_messages
				SET ttl_period = ?1, expires_at = date + ?1 * 1000000
				WHERE channel_id = 1 AND local_id = ?2
				`, ttl, localID); err != nil {
					t.Fatalf("set live TTL window for row %d: %v", localID, err)
				}
				localID++
			}
		}
		if _, err := store.ExecContext(ctx, `ANALYZE channel_messages`); err != nil {
			t.Fatalf("analyze channel history after live TTL rows: %v", err)
		}
	}

	runExplain := func(querySQL string, historySize, addOffset int64) string {
		t.Helper()
		argsByName := map[string]any{
			"channel_id": int64(1), "owner_id": int64(1), "offset_date": baseDate + historySize/2,
			"add_offset": addOffset, "lim": int64(10), "max_id": int64(0), "min_id": int64(0),
			"cursor_local_id": historySize / 2, "cursor_date": (baseDate + historySize/2) * 1000000,
			"tail_local_id": historySize,
		}
		var args []any
		query := querySQL
		switch querySQL {
		case channelHistoryPageByDateCursorSQL:
			args = []any{int64(1), int64(1), baseDate + historySize/2}
		case channelHistoryPageByDateSQL:
			args = []any{
				int64(0), int64(0), int64(1), int64(1), baseDate + historySize/2,
				addOffset, int64(10), historySize / 2,
				(baseDate + historySize/2) * 1000000, int64(0),
			}
		case channelHistoryPageByDateNegativeSQL:
			var cursorNow int64
			if err := store.QueryRowContext(ctx, `SELECT sqlite_now_unix_micros()`).Scan(&cursorNow); err != nil {
				t.Fatalf("read SQLite clock for negative page plan: %v", err)
			}
			args = []any{
				int64(0), int64(0), historySize / 2,
				(baseDate + historySize/2) * 1000000, historySize, cursorNow,
				int64(1), int64(1), baseDate + historySize/2, addOffset, int64(10),
			}
		default:
			query = sqlcArgPattern.ReplaceAllStringFunc(querySQL, func(arg string) string {
				name := sqlcArgPattern.FindStringSubmatch(arg)[1]
				args = append(args, argsByName[name])
				return "?"
			})
		}
		rows, err := store.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("explain %d-row channel page with add_offset %d: %v", historySize, addOffset, err)
		}
		defer func() {
			if err := rows.Close(); err != nil {
				t.Errorf("close %d-row channel page plan: %v", historySize, err)
			}
		}()
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				t.Fatalf("scan %d-row channel page plan: %v", historySize, err)
			}
			plan.WriteString(detail)
			plan.WriteByte('\n')
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read %d-row channel page plan: %v", historySize, err)
		}
		return plan.String()
	}

	const smallHistory, largeHistory = int64(1000), int64(100000)
	paths := []struct {
		name, query               string
		offset                    int64
		index, seek, serviceIndex string
		dateSeek                  string
		dateSeekMin               int
		dateIndexSeekMin          int
		ttlLocalSeekMin           int
		streamRows                string
		skipDateSorts             int
	}{
		{"positive", channelHistoryPageByDateSQL, 0, "channel_messages_history_ttl_local_idx", "local_id<?", "channel_messages_history_ttl_service_date_idx", "(date,local_id)<", 3, 3, 4, "", 0},
		{"negative", channelHistoryPageByDateNegativeSQL, -2, "channel_messages_history_ttl_local_idx", "local_id>?", "channel_messages_history_ttl_service_local_idx", "date>?", 1, 1, 4, "SCAN 3 CONSTANT ROWS", 1},
	}
	assertBoundedPlan := func(historySize int64, path struct {
		name, query               string
		offset                    int64
		index, seek, serviceIndex string
		dateSeek                  string
		dateSeekMin               int
		dateIndexSeekMin          int
		ttlLocalSeekMin           int
		streamRows                string
		skipDateSorts             int
	}, plan string) {
		t.Helper()
		materializesVisible := false
		scansChannelMessages := false
		scansVisibleStreams := false
		for line := range strings.SplitSeq(plan, "\n") {
			line = strings.TrimSpace(line)
			materializesVisible = materializesVisible || line == "MATERIALIZE visible"
			scansChannelMessages = scansChannelMessages || strings.HasPrefix(line, "SCAN cm")
			scansVisibleStreams = scansVisibleStreams || strings.HasPrefix(line, "SCAN visible_streams")
		}
		if strings.Contains(strings.ToLower(path.query), "row_number") ||
			materializesVisible || scansChannelMessages || scansVisibleStreams {
			t.Fatalf("%d-row %s query ranks or scans visible history instead of seeking bounded streams:\n%s", historySize, path.name, plan)
		}
		if strings.Count(plan, "SEARCH cm USING INDEX "+path.index) < 4 ||
			!strings.Contains(plan, "SEARCH cm USING INDEX "+path.serviceIndex) ||
			!strings.Contains(plan, path.seek) ||
			strings.Count(plan, "SEARCH cm USING INDEX channel_messages_history_date_idx") < 1 ||
			strings.Count(plan, "SEARCH cm USING INDEX channel_messages_history_date_idx (channel_id=? AND ttl_period=? AND date>?") < path.dateIndexSeekMin ||
			strings.Count(plan, path.dateSeek) < path.dateSeekMin ||
			strings.Count(plan, "SEARCH cm USING INDEX channel_messages_history_ttl_local_idx (channel_id=? AND ttl_period=? AND local_id>?") < path.ttlLocalSeekMin ||
			(path.streamRows != "" && !strings.Contains(plan, path.streamRows)) {
			t.Fatalf("%d-row %s plan has no bounded date and per-TTL local index seeks:\n%s", historySize, path.name, plan)
		}
		planLines := strings.Split(plan, "\n")
		dateSeekCount := 0
		for i, line := range planLines {
			boundedDateSeek := strings.Contains(line, "SEARCH cm USING INDEX channel_messages_history_date_idx") && strings.Contains(line, path.dateSeek)
			boundedServiceSeek := strings.Contains(line, "SEARCH cm USING INDEX "+path.serviceIndex)
			if !boundedDateSeek && !boundedServiceSeek {
				continue
			}
			if boundedDateSeek {
				dateSeekCount++
				if dateSeekCount <= path.skipDateSorts {
					continue
				}
			}
			for j := i + 1; j < len(planLines) && !strings.Contains(planLines[j], "SEARCH cm USING INDEX "); j++ {
				if strings.Contains(planLines[j], "USE TEMP B-TREE FOR ORDER BY") {
					t.Fatalf("%d-row %s date-stream seek sorts its candidates after reading the range:\n%s", historySize, path.name, plan)
				}
			}
		}
	}
	assertBoundedCursorPlan := func(historySize int64, plan string) {
		t.Helper()
		if strings.Count(channelHistoryPageByDateCursorSQL, "ORDER BY cm.date DESC, cm.local_id DESC") != 3 ||
			strings.Contains(channelHistoryPageByDateCursorSQL, "max(candidate.local_id)") {
			t.Fatalf("date cursor must use one date-ordered LIMIT seek per expiring stream")
		}
		for line := range strings.SplitSeq(plan, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "SCAN cm") || strings.HasPrefix(line, "SCAN candidate") {
				t.Fatalf("%d-row date cursor scans channel history instead of bounded stream seeks:\n%s", historySize, plan)
			}
		}
		if strings.Count(plan, "SEARCH cm USING INDEX channel_messages_history_date_idx (channel_id=? AND ttl_period=? AND date>?") < 7 ||
			strings.Contains(plan, "SEARCH candidate USING INDEX channel_messages_history_date_idx") ||
			!strings.Contains(plan, "SEARCH cm USING INDEX channel_messages_history_ttl_service_date_idx") ||
			strings.Count(plan, "SEARCH cm USING INDEX channel_messages_history_ttl_local_idx (channel_id=? AND ttl_period=? AND local_id>?)") > 1 ||
			!strings.Contains(plan, "SEARCH cm USING INDEX channel_messages_history_ttl_service_local_idx") {
			t.Fatalf("%d-row date cursor plan does not bound TTL tail seeks by their visibility windows (date-index seeks=%d, candidate date seek=%t, local seeks=%d, service local=%t):\n%s", historySize, strings.Count(plan, "SEARCH cm USING INDEX channel_messages_history_date_idx (channel_id=? AND ttl_period=? AND date>"), strings.Contains(plan, "SEARCH candidate USING INDEX channel_messages_history_date_idx"), strings.Count(plan, "SEARCH cm USING INDEX channel_messages_history_ttl_local_idx (channel_id=? AND ttl_period=? AND local_id>?)"), strings.Contains(plan, "SEARCH cm USING INDEX channel_messages_history_ttl_service_local_idx"), plan)
		}
		primaryKeyTailRangeSeeks := 0
		planLines := strings.Split(plan, "\n")
		for i, line := range planLines {
			if strings.Contains(line, "SEARCH cm USING INDEX sqlite_autoindex_channel_messages_1 (channel_id=? AND local_id>?)") {
				primaryKeyTailRangeSeeks++
				if i+1 < len(planLines) && strings.Contains(planLines[i+1], "USE TEMP B-TREE FOR ORDER BY") {
					t.Fatalf("%d-row date cursor primary-key seek sorts its history range:\n%s", historySize, plan)
				}
			}
		}
		if primaryKeyTailRangeSeeks > 1 {
			t.Fatalf("%d-row date cursor plan keeps an unbounded primary-key tail seek:\n%s", historySize, plan)
		}
	}
	seedRange(1, smallHistory)
	seedLiveTTLWindow(smallHistory + 1)
	cursorPlan := runExplain(channelHistoryPageByDateCursorSQL, smallHistory, 0)
	assertBoundedCursorPlan(smallHistory, cursorPlan)
	for _, path := range paths {
		plan := runExplain(path.query, smallHistory, path.offset)
		assertBoundedPlan(smallHistory, path, plan)
	}
	seedRange(smallHistory+7, largeHistory)
	cursorPlan = runExplain(channelHistoryPageByDateCursorSQL, largeHistory, 0)
	assertBoundedCursorPlan(largeHistory, cursorPlan)
	for _, path := range paths {
		plan := runExplain(path.query, largeHistory, path.offset)
		assertBoundedPlan(largeHistory, path, plan)
	}
}
