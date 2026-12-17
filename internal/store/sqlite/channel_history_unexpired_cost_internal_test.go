package sqlite

import (
	_ "embed"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

//go:embed queries/ChannelHistoryPageUnexpired.sql
var channelHistoryPageUnexpiredSQL string

//go:embed queries/ChannelHistoryPageAroundUnexpired.sql
var channelHistoryPageAroundUnexpiredSQL string

// seedExpiredBacklogChannel stores an expired TTL backlog of the given size
// below three live posts, so a page over the live posts must not depend on the
// backlog size.
func seedExpiredBacklogChannel(t *testing.T, expiredRows int64) *DB {
	t.Helper()
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "unexpired-backlog.db"), make([]byte, 32), Options{})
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
		`INSERT INTO channels (id, title, creator_id, ttl_period) VALUES (1, 'unexpired backlog', 1, 86400)`,
		// This fixture measures history query plans; provide explicit TTL values and
		// disable unrelated insert maintenance and indexes for the bulk seed.
		`UPDATE channel_post_summary_state SET ready = 0, expiring_ready = 0 WHERE channel_id = 1`,
		`UPDATE channel_post_dialog_ttl_state SET ready = 0 WHERE channel_id = 1`,
		`DROP TRIGGER channel_messages_stamp_history_ttl`,
		`DROP TRIGGER channel_messages_search_fts_after_insert`,
		`DROP TRIGGER channel_messages_search_postings_after_insert`,
		`DROP TRIGGER channel_messages_custom_emoji_references_after_insert`,
		`DROP INDEX channel_messages_file_idx`,
		`DROP INDEX channel_messages_history_date_idx`,
		`DROP INDEX channel_messages_history_service_count_idx`,
		`DROP INDEX channel_messages_history_ttl_expiry_idx`,
		`DROP INDEX channel_messages_history_ttl_service_date_idx`,
		`DROP INDEX channel_messages_random_uniq`,
		`DROP INDEX channel_messages_replies_idx`,
		`DROP INDEX channel_messages_sticker_document_channel_idx`,
		`DROP INDEX channel_messages_expiring_post_idx`,
		`DROP INDEX channel_messages_history_ttl_local_idx`,
		`DROP INDEX channel_messages_history_ttl_service_local_idx`,
		`INSERT INTO channel_state (channel_id) VALUES (1)`,
		`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1)`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed unexpired backlog fixture: %v", err)
		}
	}
	const baseDate = int64(1700000000)
	if _, err := store.ExecContext(ctx, `
		WITH RECURSIVE ids(local_id) AS (
			SELECT 1
			UNION ALL
			SELECT local_id + 1 FROM ids WHERE local_id < ?1
		)
		INSERT INTO channel_messages (channel_id, local_id, from_id, date, message, ttl_period, expires_at)
		SELECT 1, local_id, 1, (?2 + local_id) * 1000000, 'expired backlog', 86400,
		       (?2 + local_id + 86400) * 1000000
		FROM ids
	`, expiredRows, baseDate); err != nil {
		t.Fatalf("seed expired backlog rows: %v", err)
	}
	var now int64
	if err := store.QueryRowContext(ctx, `SELECT sqlite_now_unix_micros()`).Scan(&now); err != nil {
		t.Fatalf("read SQLite clock: %v", err)
	}
	for i := int64(1); i <= 4; i++ {
		localID := expiredRows + i
		date := now - (5-i)*1000000
		expiresAt := date + 86400*1000000
		if i == 4 {
			// Stored expiry is still live, but the date is outside the TTL window.
			// It is unexpired and must be paged.
			date = now - 3*86400*1000000
			expiresAt = now + 3600*1000000
		}
		if _, err := store.ExecContext(ctx, `
			INSERT INTO channel_messages (channel_id, local_id, from_id, date, message, ttl_period, expires_at)
			VALUES (1, ?1, 1, ?2, 'live unexpired post', 86400, ?3)
		`, localID, date, expiresAt); err != nil {
			t.Fatalf("seed live post %d: %v", localID, err)
		}
	}
	for _, statement := range []string{
		`CREATE INDEX channel_messages_expiring_post_idx ON channel_messages (channel_id, expires_at) WHERE ((deleted = 0) AND (action_type = 0) AND (expires_at IS NOT NULL))`,
		`CREATE INDEX channel_messages_history_ttl_local_idx ON channel_messages (channel_id, ttl_period, local_id) WHERE (deleted = 0)`,
		`CREATE INDEX channel_messages_history_ttl_service_local_idx ON channel_messages (channel_id, local_id) WHERE ((deleted = 0) AND (ttl_period <> 0) AND (expires_at IS NULL))`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("create history query index for fixture: %v", err)
		}
	}
	if _, err := store.ExecContext(ctx, `ANALYZE channel_messages`); err != nil {
		t.Fatalf("analyze unexpired backlog: %v", err)
	}
	return store
}

func TestChannelHistoryUnexpiredPagesSkipExpiredBacklog(t *testing.T) {
	const smallBacklog, largeBacklog = int64(100), int64(10000)
	queries := []struct {
		name, sql string
		values    func(newest int64) map[string]any
	}{
		{"page", channelHistoryPageUnexpiredSQL, func(newest int64) map[string]any {
			return map[string]any{"channel_id": int64(1), "owner_id": int64(1), "offset_id": int64(0),
				"lim": int64(10), "add_offset": int64(0), "max_id": int64(0), "min_id": int64(0)}
		}},
		{"around", channelHistoryPageAroundUnexpiredSQL, func(newest int64) map[string]any {
			return map[string]any{"channel_id": int64(1), "owner_id": int64(1), "offset_id": newest + 1,
				"lim": int64(10), "add_offset": int64(0), "max_id": int64(0), "min_id": int64(0)}
		}},
	}
	plans := make([][]string, len(queries))
	for _, backlog := range []int64{smallBacklog, largeBacklog} {
		store := seedExpiredBacklogChannel(t, backlog)
		ctx := t.Context()
		newest := backlog + 4
		for queryIndex, query := range queries {
			values := query.values(newest)
			var args []any
			sqlText := sqlcArgPattern.ReplaceAllStringFunc(query.sql, func(arg string) string {
				name := sqlcArgPattern.FindStringSubmatch(arg)[1]
				args = append(args, values[name])
				return "?"
			})
			rows, err := store.QueryContext(ctx, "EXPLAIN QUERY PLAN "+sqlText, args...)
			if err != nil {
				t.Fatalf("explain %s with %d expired rows: %v", query.name, backlog, err)
			}
			var plan strings.Builder
			for rows.Next() {
				var id, parent, notUsed int
				var detail string
				if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
					t.Fatalf("scan %s plan: %v", query.name, err)
				}
				plan.WriteString(detail)
				plan.WriteByte('\n')
			}
			if err := rows.Close(); err != nil {
				t.Fatalf("close %s plan: %v", query.name, err)
			}
			planText := plan.String()
			for line := range strings.SplitSeq(planText, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "SCAN cm") ||
					strings.Contains(line, "sqlite_autoindex_channel_messages_1 (channel_id=? AND local_id>?") ||
					strings.Contains(line, "sqlite_autoindex_channel_messages_1 (channel_id=? AND local_id<?") {
					t.Fatalf("%s with %d expired rows walks the primary key across the expired backlog:\n%s", query.name, backlog, planText)
				}
			}
			if !strings.Contains(planText, "SEARCH cm USING INDEX channel_messages_expiring_post_idx (channel_id=? AND expires_at>?)") {
				t.Fatalf("%s with %d expired rows does not seek the expiring posts by stored expiry:\n%s", query.name, backlog, planText)
			}
			plans[queryIndex] = append(plans[queryIndex], planText)

			resultRows, err := store.QueryContext(ctx, sqlText, args...)
			if err != nil {
				t.Fatalf("run %s with %d expired rows: %v", query.name, backlog, err)
			}
			var got []int64
			for resultRows.Next() {
				cols := make([]any, 16)
				ptrs := make([]any, 16)
				for i := range cols {
					ptrs[i] = &cols[i]
				}
				if err := resultRows.Scan(ptrs...); err != nil {
					t.Fatalf("scan %s row: %v", query.name, err)
				}
				localID, ok := cols[1].(int64)
				if !ok {
					t.Fatalf("%s local ID has type %T, want int64", query.name, cols[1])
				}
				got = append(got, localID)
			}
			if err := resultRows.Close(); err != nil {
				t.Fatalf("close %s rows: %v", query.name, err)
			}
			want := []int64{newest, newest - 1, newest - 2, newest - 3}
			if !slices.Equal(got, want) {
				t.Fatalf("%s with %d expired rows returned %v, want %v", query.name, backlog, got, want)
			}
		}
	}
	for queryIndex, query := range queries {
		if plans[queryIndex][0] != plans[queryIndex][1] {
			t.Fatalf("%s plan changed with the expired backlog size:\nsmall:\n%s\nlarge:\n%s", query.name, plans[queryIndex][0], plans[queryIndex][1])
		}
	}
}
