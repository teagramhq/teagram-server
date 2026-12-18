//nolint:testpackage // in-package test replays the embedded SQLite migration chain.
package sqlite

import (
	"context"
	_ "embed"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const channelDialogTTLIndexMigration = "20261217000001_channel_dialog_live_ttl_index.sql"

//go:embed queries/ChannelDialogsForUser.sql
var channelDialogsForUserMigrationSQL string

//go:embed queries/InitializeChannelPostExpiringSummaries.sql
var initializeChannelPostExpiringSummariesMigrationSQL string

func TestChannelDialogTTLIndexMigrationRebuildKeepsPreviewAndUnread(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "channel-dialog-ttl-rebuild.db")
	key := testKey()
	closeFixtureDB := func(db *DB) {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Errorf("close intermediate database: %v", err)
		}
	}

	beforeSummaryMigrations, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, "20261213000002"))
	if err != nil {
		t.Fatalf("open database at 20261213000001 schema: %v", err)
	}
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot'), (2, 'bot')`,
		`INSERT INTO channels (id, title, creator_id) VALUES (1, 'TTL migration', 2)`,
		`INSERT INTO channel_state (channel_id, next_local_id) VALUES (1, 4)`,
		`INSERT INTO channel_participants (channel_id, user_id) VALUES (1, 1), (1, 2)`,
	} {
		if _, err := beforeSummaryMigrations.ExecContext(ctx, statement); err != nil {
			closeFixtureDB(beforeSummaryMigrations)
			t.Fatalf("seed pre-summary channel fixture: %v", err)
		}
	}
	expiresAt := time.Now().Add(time.Hour).UTC()
	if _, err := beforeSummaryMigrations.ExecContext(ctx, `
		INSERT INTO channel_messages(channel_id, local_id, from_id, message, deleted, expires_at)
		VALUES (1, 1, 2, 'visible without TTL', 0, NULL),
		       (1, 2, 2, 'newest visible TTL post', 0, ?1),
		       (1, 3, 2, 'newer deleted post', 1, ?1)
	`, expiresAt.UnixMicro()); err != nil {
		closeFixtureDB(beforeSummaryMigrations)
		t.Fatalf("seed pre-summary visible and TTL posts: %v", err)
	}
	if _, err := beforeSummaryMigrations.ExecContext(ctx, `
		UPDATE channel_messages SET expires_at = ?1 WHERE channel_id = 1 AND local_id = 2
	`, expiresAt.UnixMicro()); err != nil {
		closeFixtureDB(beforeSummaryMigrations)
		t.Fatalf("set TTL expiry after insert trigger: %v", err)
	}
	var storedExpiry int64
	if err := beforeSummaryMigrations.QueryRowContext(ctx, `
		SELECT expires_at FROM channel_messages WHERE channel_id = 1 AND local_id = 2
	`).Scan(&storedExpiry); err != nil {
		closeFixtureDB(beforeSummaryMigrations)
		t.Fatalf("read seeded TTL expiry: %v", err)
	}
	if storedExpiry != expiresAt.UnixMicro() {
		closeFixtureDB(beforeSummaryMigrations)
		t.Fatalf("post 2 expiry = %d, want %d", storedExpiry, expiresAt.UnixMicro())
	}
	if err := beforeSummaryMigrations.Close(); err != nil {
		t.Fatalf("close pre-summary database: %v", err)
	}

	beforeDialogIndex, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, channelDialogTTLIndexMigration))
	if err != nil {
		t.Fatalf("apply channel-post summary migrations before dialog TTL index: %v", err)
	}
	if _, err := beforeDialogIndex.ExecContext(ctx, `INSERT INTO channel_post_summary_state(channel_id, version, ready, expiring_ready) VALUES (1, 1, 0, 0)`); err != nil {
		closeFixtureDB(beforeDialogIndex)
		t.Fatalf("seed summary state for the pre-index channel: %v", err)
	}
	if _, err := beforeDialogIndex.ExecContext(ctx, `UPDATE channel_post_summary_state SET ready = 1 WHERE channel_id = 1`); err != nil {
		closeFixtureDB(beforeDialogIndex)
		t.Fatalf("initialize main channel summaries: %v", err)
	}
	if _, err := beforeDialogIndex.ExecContext(ctx, `UPDATE channel_post_summary_state SET expiring_ready = 1 WHERE channel_id = 1`); err != nil {
		closeFixtureDB(beforeDialogIndex)
		t.Fatalf("initialize expiring channel summaries: %v", err)
	}
	if _, err := beforeDialogIndex.ExecContext(ctx, `
		INSERT INTO channel_read_state(channel_id, user_id, read_max_id) VALUES (1, 1, 0)
		ON CONFLICT(channel_id, user_id) DO UPDATE SET read_max_id = 0
	`); err != nil {
		closeFixtureDB(beforeDialogIndex)
		t.Fatalf("set migration fixture read marker: %v", err)
	}
	if err := beforeDialogIndex.Close(); err != nil {
		t.Fatalf("close pre-index database: %v", err)
	}

	db, err := Open(path, key, Options{})
	if err != nil {
		t.Fatalf("apply channel dialog TTL index migration: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close migrated database: %v", err)
		}
	})

	var dialogTTLReady, expiringSummaryReady bool
	if err := db.QueryRowContext(ctx, `
		SELECT dialog_state.ready, summary_state.expiring_ready
		FROM channel_post_dialog_ttl_state AS dialog_state
		JOIN channel_post_summary_state AS summary_state USING (channel_id)
		WHERE dialog_state.channel_id = 1
	`).Scan(&dialogTTLReady, &expiringSummaryReady); err != nil {
		t.Fatalf("read backfilled dialog TTL readiness: %v", err)
	}
	if !dialogTTLReady || expiringSummaryReady {
		t.Fatalf("readiness after migration and startup initialization = dialog TTL %v, expiring summary %v; want dialog TTL ready and expiring summary pending", dialogTTLReady, expiringSummaryReady)
	}
	var liveSummaryRoot int64
	if err := db.QueryRowContext(ctx, `
		SELECT live_count FROM channel_post_summaries
		WHERE channel_id = 1 AND scope_kind = 0 AND author_id = 0 AND depth = 0 AND prefix = 0
	`).Scan(&liveSummaryRoot); err != nil || liveSummaryRoot != 2 {
		t.Fatalf("live summary root after migration = %d, err %v; want 2", liveSummaryRoot, err)
	}
	var availableMinID, readMaxID int64
	if err := db.QueryRowContext(ctx, `
		SELECT participant.available_min_id, coalesce(read_state.read_max_id, 0)
		FROM channel_participants AS participant
		LEFT JOIN channel_read_state AS read_state USING (channel_id, user_id)
		WHERE participant.channel_id = 1 AND participant.user_id = 1
	`).Scan(&availableMinID, &readMaxID); err != nil {
		t.Fatalf("read migration fixture marker: %v", err)
	}

	readDialog := func() (int64, bool, int64, int64, int64, int64, string) {
		t.Helper()
		query := strings.ReplaceAll(channelDialogsForUserMigrationSQL, "sqlc.arg(user_id)", "?1")
		query = strings.ReplaceAll(query, "sqlc.arg(exclude_pinned)", "?2")
		query = strings.TrimSuffix(strings.TrimSpace(query), ";")
		rows, err := db.QueryContext(ctx, `
			SELECT channel_id, summary_ready, unread_count, summary_total_live, summary_author_live,
			       top_local_id, top_message
			FROM (`+query+`)
		`, 1, false)
		if err != nil {
			t.Fatalf("read channel dialog: %v", err)
		}
		defer func() {
			if err := rows.Close(); err != nil {
				t.Errorf("close channel dialog rows: %v", err)
			}
		}()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				t.Fatalf("iterate channel dialogs: %v", err)
			}
			t.Fatal("channel dialogs returned no rows")
		}
		var channelID, unreadCount, summaryTotalLive, summaryAuthorLive, topLocalID int64
		var summaryReady bool
		var topMessage string
		if err := rows.Scan(&channelID, &summaryReady, &unreadCount, &summaryTotalLive, &summaryAuthorLive, &topLocalID, &topMessage); err != nil {
			t.Fatalf("scan channel dialog: %v", err)
		}
		if rows.Next() {
			t.Fatal("channel dialogs returned more than one row")
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate channel dialogs: %v", err)
		}
		return channelID, summaryReady, unreadCount, summaryTotalLive, summaryAuthorLive, topLocalID, topMessage
	}
	assertDialog := func(channelID int64, summaryReady bool, unreadCount, summaryTotalLive, summaryAuthorLive, topLocalID int64, topMessage string) {
		t.Helper()
		if channelID != 1 || !summaryReady || unreadCount != 2 || summaryTotalLive != 2 || summaryAuthorLive != 0 || topLocalID != 2 || topMessage != "newest visible TTL post" {
			t.Fatalf("channel dialog = id %d, ready %v, unread %d, summary (%d,%d), top %d %q; fixture marker=(%d,%d), want ready summary, unread 2, and TTL post 2 at top", channelID, summaryReady, unreadCount, summaryTotalLive, summaryAuthorLive, topLocalID, topMessage, availableMinID, readMaxID)
		}
	}

	assertDialog(readDialog())
	initializeQuery := strings.ReplaceAll(initializeChannelPostExpiringSummariesMigrationSQL, "sqlc.arg(p_channel_id)", "?1")
	var initialized bool
	err = db.WriteQueryRowContext(ctx, initializeQuery, 1).Scan(&initialized)
	if err != nil || !initialized {
		t.Fatalf("initialize expiring summaries = %v, err %v; want initialized", initialized, err)
	}
	assertDialog(readDialog())
	if err := db.QueryRowContext(ctx, `SELECT ready FROM channel_post_dialog_ttl_state WHERE channel_id = 1`).Scan(&dialogTTLReady); err != nil {
		t.Fatalf("read dialog TTL readiness after initialization: %v", err)
	}
	if !dialogTTLReady {
		t.Fatal("dialog TTL prefixes became unready after expiring summary initialization")
	}
}

func TestChannelDialogTTLIndexMigrationBuildsPrefixesBeforeDialogs(t *testing.T) {
	ctx := context.Background()
	type result struct {
		name  string
		steps map[string]int
	}
	scenarios := []struct {
		name        string
		channelID   int64
		userID      int64
		expiredRows int64
	}{
		{name: "100 expired posts", channelID: 1, userID: 1, expiredRows: 100},
		{name: "10000 expired posts", channelID: 2, userID: 2, expiredRows: 10_000},
	}
	path := filepath.Join(t.TempDir(), "channel-dialog-ttl-prefixes.db")
	key := testKey()
	beforeDialogIndex, err := openWithMigrations(ctx, path, key, Options{}, registrationInviteMigrationsBefore(t, channelDialogTTLIndexMigration))
	if err != nil {
		t.Fatalf("open database before channel dialog TTL index migration: %v", err)
	}
	t.Cleanup(func() {
		if err := beforeDialogIndex.Close(); err != nil {
			t.Errorf("close pre-index database: %v", err)
		}
	})
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot'), (2, 'bot')`,
		`INSERT INTO channels (id, title, creator_id, ttl_period) VALUES (1, 'small TTL prefix migration', 1, 86400), (2, 'large TTL prefix migration', 2, 86400)`,
	} {
		if _, err := beforeDialogIndex.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed pre-index dialog fixture: %v", err)
		}
	}
	for _, scenario := range scenarios {
		for _, fixture := range []struct {
			query string
			args  []any
		}{
			{query: `INSERT INTO channel_state (channel_id, next_local_id) VALUES (?1, ?2)`, args: []any{scenario.channelID, scenario.expiredRows + 3}},
			{query: `INSERT INTO channel_participants (channel_id, user_id, available_min_id) VALUES (?1, ?2, 3)`, args: []any{scenario.channelID, scenario.userID}},
			{query: `INSERT INTO channel_read_state (channel_id, user_id, read_max_id) VALUES (?1, ?2, ?3) ON CONFLICT(channel_id, user_id) DO UPDATE SET read_max_id = excluded.read_max_id`, args: []any{scenario.channelID, scenario.userID, scenario.expiredRows + 2}},
		} {
			if _, err := beforeDialogIndex.ExecContext(ctx, fixture.query, fixture.args...); err != nil {
				t.Fatalf("seed %s channel state: %v", scenario.name, err)
			}
		}
	}
	disableChannelMessageFixtureMaintenance(t, beforeDialogIndex)
	for _, statement := range []string{
		`DROP TRIGGER channel_messages_post_summary_insert`,
		`DROP TRIGGER channel_messages_post_summary_update`,
		`DROP TRIGGER channel_messages_post_summary_delete`,
		`DROP INDEX channel_messages_visible_expiry_idx`,
	} {
		if _, err := beforeDialogIndex.ExecContext(ctx, statement); err != nil {
			t.Fatalf("disable channel summary fixture maintenance: %v", err)
		}
	}
	liveExpiry := time.Now().Add(time.Hour).UnixMicro()
	for _, scenario := range scenarios {
		if _, err := beforeDialogIndex.ExecContext(ctx, `
			INSERT INTO channel_messages(channel_id, local_id, from_id, message, deleted, ttl_period, expires_at)
			VALUES (?1, 2, ?2, 'live TTL post below floor', 0, 86400, ?3)
		`, scenario.channelID, scenario.userID, liveExpiry); err != nil {
			t.Fatalf("seed live TTL post below availability floor for %s: %v", scenario.name, err)
		}
		if _, err := beforeDialogIndex.ExecContext(ctx, `
			WITH RECURSIVE ids(local_id) AS (
				SELECT 3 UNION ALL SELECT local_id + 1 FROM ids WHERE local_id < ?1 + 2
			)
			INSERT INTO channel_messages(channel_id, local_id, from_id, message, deleted, ttl_period, expires_at)
			SELECT ?2, local_id, ?3, 'expired TTL post', 0, 86400, 1 FROM ids
		`, scenario.expiredRows, scenario.channelID, scenario.userID); err != nil {
			t.Fatalf("seed %d expired TTL posts for %s: %v", scenario.expiredRows, scenario.name, err)
		}
		if _, err := beforeDialogIndex.ExecContext(ctx, `
			INSERT INTO channel_post_summaries(channel_id, scope_kind, author_id, depth, prefix, live_count)
			VALUES (?1, 0, 0, 0, 0, ?2),
			       (?1, 1, ?3, 0, 0, ?2),
			       (?1, 2, 0, 0, 0, ?2),
			       (?1, 3, 0, 0, 0, ?2)
		`, scenario.channelID, scenario.expiredRows+1, scenario.userID); err != nil {
			t.Fatalf("seed summary roots for already-ready %s channel: %v", scenario.name, err)
		}
	}
	if _, err := beforeDialogIndex.ExecContext(ctx, `CREATE INDEX channel_messages_visible_expiry_idx ON channel_messages(channel_id, expires_at, local_id) WHERE deleted = 0 AND expires_at IS NOT NULL`); err != nil {
		t.Fatalf("restore visible TTL index before dialog TTL migration: %v", err)
	}
	if err := beforeDialogIndex.Close(); err != nil {
		t.Fatalf("close pre-index database: %v", err)
	}
	db, err := Open(path, key, Options{})
	if err != nil {
		t.Fatalf("migrate and open channel dialog TTL summaries: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close migrated database: %v", err)
		}
	})
	results := make([]result, 0, len(scenarios))
	for _, scenario := range scenarios {
		var summaryReady, dialogTTLReady bool
		if err := db.QueryRowContext(ctx, `
			SELECT summary.ready, dialog_ttl.ready
			FROM channel_post_summary_state AS summary
			JOIN channel_post_dialog_ttl_state AS dialog_ttl USING (channel_id)
			WHERE summary.channel_id = ?1
		`, scenario.channelID).Scan(&summaryReady, &dialogTTLReady); err != nil {
			t.Fatalf("read %s migration readiness: %v", scenario.name, err)
		}
		if !summaryReady || !dialogTTLReady {
			t.Fatalf("%s readiness immediately after migration = summary %v, dialog TTL %v; want both ready before dialog reads", scenario.name, summaryReady, dialogTTLReady)
		}
		var dialogTTLPrefixRows int64
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM channel_post_dialog_ttl_expiries WHERE channel_id = ?1`, scenario.channelID).Scan(&dialogTTLPrefixRows); err != nil {
			t.Fatalf("count initialized live TTL prefixes for %s: %v", scenario.name, err)
		}
		if dialogTTLPrefixRows != 63 {
			t.Fatalf("%s initialized dialog TTL prefix rows = %d, want 63 for the sole live post below the floor", scenario.name, dialogTTLPrefixRows)
		}
		values := map[string]any{
			"channel_id":     scenario.channelID,
			"channel_ids":    fmt.Sprintf("[%d]", scenario.channelID),
			"exclude_pinned": int64(0),
			"owner_id":       scenario.userID,
			"user_id":        scenario.userID,
			"top_local_id":   int64(0),
			"unread_count":   int64(0),
		}
		steps := map[string]int{
			"ChannelDialogsForUser":      channelSummaryQuerySteps(t, db, channelDialogsForUserSummarySQL, values),
			"PeerChannelDialogsForOwner": channelSummaryQuerySteps(t, db, peerChannelDialogsForOwnerSummarySQL, values),
		}
		results = append(results, result{name: scenario.name, steps: steps})
	}
	for _, query := range []string{"ChannelDialogsForUser", "PeerChannelDialogsForOwner"} {
		smallSteps, largeSteps := results[0].steps[query], results[1].steps[query]
		t.Logf("%s immediately after migration: 100 expired posts used %d VM steps; 10,000 used %d", query, smallSteps, largeSteps)
		if largeSteps > smallSteps+500 {
			t.Errorf("%s cost grew with expired TTL history after migration: 100 posts used %d VM steps, 10,000 used %d", query, smallSteps, largeSteps)
		}
	}
}
