package sqlite

import (
	_ "embed"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

//go:embed queries/ChannelHistoryPageByDate.sql
var channelHistoryPageByDateSQL string

//go:embed queries/ChannelHistoryPageByDateNegative.sql
var channelHistoryPageByDateNegativeSQL string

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
		`INSERT INTO channels (id, title, creator_id) VALUES (1, 'history cost', 1)`,
		`INSERT INTO channel_state (channel_id) VALUES (1)`,
		`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1)`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed channel history page fixture: %v", err)
		}
	}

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

	runExplain := func(querySQL string, historySize, addOffset int64) string {
		t.Helper()
		argsByName := map[string]any{
			"channel_id": int64(1), "owner_id": int64(1), "offset_date": baseDate + historySize/2,
			"add_offset": addOffset, "lim": int64(10), "max_id": int64(0), "min_id": int64(0),
		}
		var args []any
		query := sqlcArgPattern.ReplaceAllStringFunc(querySQL, func(arg string) string {
			name := sqlcArgPattern.FindStringSubmatch(arg)[1]
			args = append(args, argsByName[name])
			return "?"
		})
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
		streamRows                string
		skipDateSorts             int
	}{
		{"positive", channelHistoryPageByDateSQL, 0, "channel_messages_history_ttl_local_idx", "local_id<?", "channel_messages_history_ttl_service_date_idx", "(date,local_id)<", 3, "", 0},
		{"negative", channelHistoryPageByDateNegativeSQL, -2, "channel_messages_history_ttl_local_idx", "local_id>?", "channel_messages_history_ttl_service_local_idx", "date>?", 1, "SCAN 3 CONSTANT ROWS", 1},
	}
	assertBoundedPlan := func(historySize int64, path struct {
		name, query               string
		offset                    int64
		index, seek, serviceIndex string
		dateSeek                  string
		dateSeekMin               int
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
			strings.Count(plan, path.dateSeek) < path.dateSeekMin ||
			(path.streamRows != "" && !strings.Contains(plan, path.streamRows)) {
			t.Fatalf("%d-row %s plan has no bounded per-TTL index seek:\n%s", historySize, path.name, plan)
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
	seedRange(1, smallHistory)
	for _, path := range paths {
		plan := runExplain(path.query, smallHistory, path.offset)
		assertBoundedPlan(smallHistory, path, plan)
	}
	seedRange(smallHistory+1, largeHistory)
	for _, path := range paths {
		plan := runExplain(path.query, largeHistory, path.offset)
		assertBoundedPlan(largeHistory, path, plan)
	}
}
