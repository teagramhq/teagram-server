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
		name, query string
		offset      int64
		index, seek string
	}{
		{"positive", channelHistoryPageByDateSQL, 0, "channel_messages_history_ttl_local_idx", "local_id<?"},
		{"negative", channelHistoryPageByDateNegativeSQL, -2, "channel_messages_history_ttl_local_idx", "local_id>?"},
	}
	seedRange(1, smallHistory)
	for _, path := range paths {
		plan := runExplain(path.query, smallHistory, path.offset)
		if strings.Count(plan, "SEARCH cm USING INDEX "+path.index) < 4 ||
			!strings.Contains(plan, "SEARCH cm USING INDEX channel_messages_history_ttl_service_local_idx") ||
			!strings.Contains(plan, path.seek) {
			t.Fatalf("1x history %s plan has no bounded per-TTL index seek:\n%s", path.name, plan)
		}
	}
	seedRange(smallHistory+1, largeHistory)
	for _, path := range paths {
		plan := runExplain(path.query, largeHistory, path.offset)
		if strings.Count(plan, "SEARCH cm USING INDEX "+path.index) < 4 ||
			!strings.Contains(plan, "SEARCH cm USING INDEX channel_messages_history_ttl_service_local_idx") ||
			!strings.Contains(plan, path.seek) {
			t.Fatalf("100x history %s plan has no bounded per-TTL index seek:\n%s", path.name, plan)
		}
	}
}
