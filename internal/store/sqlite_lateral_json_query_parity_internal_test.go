package store

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

type channelHistoryParityRow struct {
	LocalID   int64
	Date      time.Time
	TTLPeriod int32
	ExpiresAt *time.Time
	Deleted   bool
}

func setChannelHistoryParityRows(
	ctx context.Context, s *Store, channelID, ownerID, floor int64, rows []channelHistoryParityRow,
) error {
	switch pool := s.pool.(type) {
	case *sqlitePool:
		result, err := pool.db.ExecContext(ctx,
			`UPDATE channel_participants SET available_min_id = ?1 WHERE channel_id = ?2 AND user_id = ?3`,
			floor, channelID, ownerID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("set channel history floor: %d rows, want 1", n)
		}
		for _, row := range rows {
			var expiresAt any
			if row.ExpiresAt != nil {
				expiresAt = row.ExpiresAt.UTC().UnixMicro()
			}
			result, err := pool.db.ExecContext(ctx,
				`UPDATE channel_messages
				    SET date = ?1, ttl_period = ?2, expires_at = ?3, deleted = ?4
				  WHERE channel_id = ?5 AND local_id = ?6`,
				row.Date.UTC().UnixMicro(), row.TTLPeriod, expiresAt, row.Deleted, channelID, row.LocalID)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil {
				return err
			} else if n != 1 {
				return fmt.Errorf("set channel history row %d: %d rows, want 1", row.LocalID, n)
			}
		}
	case postgresPool:
		tag, err := pool.Exec(ctx,
			`UPDATE channel_participants SET available_min_id = $1 WHERE channel_id = $2 AND user_id = $3`,
			floor, channelID, ownerID)
		if err != nil {
			return err
		}
		if n := tag.RowsAffected(); n != 1 {
			return fmt.Errorf("set channel history floor: %d rows, want 1", n)
		}
		for _, row := range rows {
			tag, err := pool.Exec(ctx,
				`UPDATE channel_messages
				    SET date = $1, ttl_period = $2, expires_at = $3, deleted = $4
				  WHERE channel_id = $5 AND local_id = $6`,
				row.Date.UTC(), row.TTLPeriod, row.ExpiresAt, row.Deleted, channelID, row.LocalID)
			if err != nil {
				return err
			}
			if n := tag.RowsAffected(); n != 1 {
				return fmt.Errorf("set channel history row %d: %d rows, want 1", row.LocalID, n)
			}
		}
	default:
		return fmt.Errorf("unsupported channel history fixture pool %T", s.pool)
	}
	return nil
}

func TestLateralAndJSONQueriesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx := context.Background()

	postgres, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open Postgres store: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(); err != nil {
			t.Errorf("close Postgres store: %v", err)
		}
	})
	sqliteStore, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "lateral-json-parity.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	type result struct {
		Privacy                        []db.EvaluateLastSeenPrivacyForViewerRow
		Own                            []string
		Channel                        []string
		ChannelHistory                 []int64
		ChannelByDateInvertedTTL       []int64
		ChannelByDateAnchor            []int64
		ChannelByDateAddOffsetMinusOne []int64
		ChannelByDateAddOffsetPlusOne  []int64
		ChannelByDateNegativeOffset    []int64
		AgedServicePositiveOffset      []int64
		AgedServiceNegativeOffset      []int64
		ChannelUnexpired               []int64
		ChannelAround                  []int64
		Files                          []int64
		AdminPage                      []int64
	}
	seedAndRead := func(s *Store, phone string) result {
		t.Helper()
		owner, err := s.CreateUser(ctx, phone)
		if err != nil {
			t.Fatalf("create owner: %v", err)
		}
		viewer, err := s.CreateUser(ctx, phone+"1")
		if err != nil {
			t.Fatalf("create viewer: %v", err)
		}
		reporter, err := s.CreateUser(ctx, phone+"2")
		if err != nil {
			t.Fatalf("create reporter: %v", err)
		}
		peer, err := s.CreateUser(ctx, phone+"3")
		if err != nil {
			t.Fatalf("create peer: %v", err)
		}
		file, err := s.AllocateFile(ctx, owner.ID, 11, "image/webp", "sticker.webp", 1024)
		if err != nil {
			t.Fatalf("allocate sticker file: %v", err)
		}
		set, err := s.q.CreateUserCreatedStickerSet(ctx, db.CreateUserCreatedStickerSetParams{
			AccessHash: 901, CreatorID: owner.ID, Title: "custom emoji parity", ShortName: "custom_emoji_parity",
			Kind: "regular", ItemCount: 1,
		})
		if err != nil {
			t.Fatalf("create sticker set: %v", err)
		}
		if _, err := s.q.InsertUserCreatedStickerSetItem(ctx, db.InsertUserCreatedStickerSetItemParams{
			SetID: set.ID, FileID: file.ID, Emoji: "😀", Format: "WEBP", Width: 100, Height: 100,
			ContentSha256: make([]byte, 32),
		}); err != nil {
			t.Fatalf("insert sticker set item: %v", err)
		}
		entities := fmt.Sprintf(`{"entities":["plain string entry",{"type":18,"offset":0,"length":1,"argument":%d}]}`, file.ID)
		if err := s.q.InsertMessage(ctx, db.InsertMessageParams{
			OwnerID: owner.ID, LocalID: 1, PeerType: int16(PeerTypeUser), PeerID: peer.ID,
			FromID: owner.ID, Message: "emoji", Out: true, RandomID: 101, Entities: entities,
		}); err != nil {
			t.Fatalf("insert owner message: %v", err)
		}
		const channelID = int64(900101)
		if _, err := s.q.InsertChannel(ctx, db.InsertChannelParams{
			ID: channelID, Title: "emoji parity", CreatorID: owner.ID, Megagroup: true,
		}); err != nil {
			t.Fatalf("insert channel: %v", err)
		}
		if err := s.q.InsertChannelState(ctx, channelID); err != nil {
			t.Fatalf("insert channel state: %v", err)
		}
		if err := s.q.InsertChannelParticipant(ctx, db.InsertChannelParticipantParams{
			ChannelID: channelID, UserID: owner.ID, Role: 2, JoinPts: 0, AvailableMinID: 0,
		}); err != nil {
			t.Fatalf("insert channel participant: %v", err)
		}
		if err := s.q.InsertChannelParticipant(ctx, db.InsertChannelParticipantParams{
			ChannelID: channelID, UserID: reporter.ID, Role: 0, JoinPts: 0, AvailableMinID: 0,
		}); err != nil {
			t.Fatalf("insert report viewer channel participant: %v", err)
		}
		if err := s.q.InsertChannelMessage(ctx, db.InsertChannelMessageParams{
			ChannelID: channelID, LocalID: 1, FromID: owner.ID, Message: "channel emoji", Entities: entities,
		}); err != nil {
			t.Fatalf("insert channel message: %v", err)
		}
		for i, reporterID := range []int64{owner.ID, viewer.ID, reporter.ID} {
			if err := s.q.InsertUserStickerSetReport(ctx, db.InsertUserStickerSetReportParams{
				ReporterID: reporterID, SetID: set.ID, MessagePeerType: int16(PeerTypeUser),
				MessagePeerID: peer.ID, MessageID: int64(i + 1), Reason: "other", Comment: fmt.Sprintf("report-%d", i),
			}); err != nil {
				t.Fatalf("insert report %d: %v", i, err)
			}
		}

		privacy, err := s.q.EvaluateLastSeenPrivacyForViewer(ctx, db.EvaluateLastSeenPrivacyForViewerParams{
			ViewerID: viewer.ID, OwnerIds: []int64{reporter.ID, owner.ID},
		})
		if err != nil {
			t.Fatalf("evaluate privacy: %v", err)
		}
		sort.Slice(privacy, func(i, j int) bool { return privacy[i].OwnerID < privacy[j].OwnerID })
		own, err := s.q.UserStickerSetsInOwnMessagesForReport(ctx, db.UserStickerSetsInOwnMessagesForReportParams{
			ReporterID: owner.ID, MessageIds: []int64{1}, PeerType: int16(PeerTypeUser), PeerID: peer.ID,
		})
		if err != nil {
			t.Fatalf("find sticker sets in owner message: %v", err)
		}
		channel, err := s.q.UserStickerSetsInReadableChannelMessagesForReport(ctx, db.UserStickerSetsInReadableChannelMessagesForReportParams{
			ReporterID: owner.ID, PeerID: channelID, MessageIds: []int64{1},
		})
		if err != nil {
			t.Fatalf("find sticker sets in channel message: %v", err)
		}
		reporterChannel, err := s.q.UserStickerSetsInReadableChannelMessagesForReport(ctx, db.UserStickerSetsInReadableChannelMessagesForReportParams{
			ReporterID: reporter.ID, PeerID: channelID, MessageIds: []int64{1},
		})
		if err != nil || len(reporterChannel) != 1 || reporterChannel[0].SetID == nil || *reporterChannel[0].SetID != set.ID {
			t.Fatalf("live reporter channel visibility = %+v, err=%v; want sticker set %d", reporterChannel, err, set.ID)
		}
		deleteReporterSQL := "UPDATE users SET deleted_at = now() WHERE id = $1"
		if s.isSQLite() {
			deleteReporterSQL = "UPDATE users SET deleted_at = 1700000000000000 WHERE id = ?1"
		}
		if _, err := s.pool.Exec(ctx, deleteReporterSQL, reporter.ID); err != nil {
			t.Fatalf("delete report viewer: %v", err)
		}
		reporterChannel, err = s.q.UserStickerSetsInReadableChannelMessagesForReport(ctx, db.UserStickerSetsInReadableChannelMessagesForReportParams{
			ReporterID: reporter.ID, PeerID: channelID, MessageIds: []int64{1},
		})
		if err != nil || len(reporterChannel) != 0 {
			t.Fatalf("deleted reporter channel visibility = %+v, err=%v; want no sticker sets", reporterChannel, err)
		}
		for _, localID := range []int64{2, 4, 5, 6} {
			if err := s.q.InsertChannelMessage(ctx, db.InsertChannelMessageParams{
				ChannelID: channelID, LocalID: localID, FromID: owner.ID,
				Message: fmt.Sprintf("history row %d", localID),
			}); err != nil {
				t.Fatalf("insert channel history row %d: %v", localID, err)
			}
		}
		if err := s.q.InsertChannelHistoryTTLChangeMessage(ctx, db.InsertChannelHistoryTTLChangeMessageParams{
			ChannelID: channelID, LocalID: 3, FromID: owner.ID, TtlPeriod: 86400,
		}); err != nil {
			t.Fatalf("insert TTL service row: %v", err)
		}
		now := time.Now().UTC().Truncate(time.Second)
		if err := setChannelHistoryParityRows(ctx, s, channelID, owner.ID, 1, []channelHistoryParityRow{
			{LocalID: 2, Date: now.Add(-48 * time.Hour), TTLPeriod: 86400, ExpiresAt: new(now.Add(-24 * time.Hour))},
			{LocalID: 4, Date: now, TTLPeriod: 86400, ExpiresAt: new(now.Add(24 * time.Hour))},
			{LocalID: 3, Date: now.Add(time.Second), TTLPeriod: 86400},
			{LocalID: 5, Date: now, Deleted: true},
			{LocalID: 6, Date: now},
		}); err != nil {
			t.Fatalf("seed channel history branches: %v", err)
		}
		byDateRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: channelID, OwnerID: owner.ID, OffsetDate: now.Add(48 * time.Hour).Unix(), Lim: 10,
		})
		if err != nil {
			t.Fatalf("read channel history by date: %v", err)
		}
		const invertedTTLChannelID = int64(900104)
		if _, err := s.q.InsertChannel(ctx, db.InsertChannelParams{
			ID: invertedTTLChannelID, Title: "inverted TTL date order parity", CreatorID: owner.ID, Megagroup: true,
		}); err != nil {
			t.Fatalf("insert inverted-TTL channel: %v", err)
		}
		if err := s.q.InsertChannelState(ctx, invertedTTLChannelID); err != nil {
			t.Fatalf("insert inverted-TTL channel state: %v", err)
		}
		if err := s.q.InsertChannelParticipant(ctx, db.InsertChannelParticipantParams{
			ChannelID: invertedTTLChannelID, UserID: owner.ID, Role: 2, JoinPts: 0, AvailableMinID: 0,
		}); err != nil {
			t.Fatalf("insert inverted-TTL channel participant: %v", err)
		}
		for _, localID := range []int64{1, 2} {
			if err := s.q.InsertChannelMessage(ctx, db.InsertChannelMessageParams{
				ChannelID: invertedTTLChannelID, LocalID: localID, FromID: owner.ID,
				Message: fmt.Sprintf("inverted-TTL history row %d", localID),
			}); err != nil {
				t.Fatalf("insert inverted-TTL history row %d: %v", localID, err)
			}
		}
		if err := setChannelHistoryParityRows(ctx, s, invertedTTLChannelID, owner.ID, 0, []channelHistoryParityRow{
			{LocalID: 1, Date: now.Add(-30 * time.Minute), TTLPeriod: 86400, ExpiresAt: new(now.Add(23*time.Hour + 30*time.Minute))},
			{LocalID: 2, Date: now.Add(-time.Hour), TTLPeriod: 86400, ExpiresAt: new(now.Add(23 * time.Hour))},
		}); err != nil {
			t.Fatalf("seed inverted-TTL date order: %v", err)
		}
		invertedTTLRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: invertedTTLChannelID, OwnerID: owner.ID, OffsetDate: now.Add(48 * time.Hour).Unix(), Lim: 10,
		})
		if err != nil {
			t.Fatalf("read inverted-TTL channel history by date: %v", err)
		}
		dateOffset := now.Add(-36 * time.Hour).Unix()
		byDateAnchorRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: channelID, OwnerID: owner.ID, OffsetDate: dateOffset, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read channel history by date at anchor: %v", err)
		}
		byDateMinusOneRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: channelID, OwnerID: owner.ID, OffsetDate: dateOffset, AddOffset: -1, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read channel history by date with add_offset -1: %v", err)
		}
		byDatePlusOneRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: channelID, OwnerID: owner.ID, OffsetDate: dateOffset, AddOffset: 1, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read channel history by date with add_offset +1: %v", err)
		}
		const negativeOffsetChannelID = int64(900102)
		if _, err := s.q.InsertChannel(ctx, db.InsertChannelParams{
			ID: negativeOffsetChannelID, Title: "negative date offset parity", CreatorID: owner.ID, Megagroup: true,
		}); err != nil {
			t.Fatalf("insert negative-offset channel: %v", err)
		}
		if err := s.q.InsertChannelState(ctx, negativeOffsetChannelID); err != nil {
			t.Fatalf("insert negative-offset channel state: %v", err)
		}
		if err := s.q.InsertChannelParticipant(ctx, db.InsertChannelParticipantParams{
			ChannelID: negativeOffsetChannelID, UserID: owner.ID, Role: 2, JoinPts: 0, AvailableMinID: 0,
		}); err != nil {
			t.Fatalf("insert negative-offset channel participant: %v", err)
		}
		for _, localID := range []int64{1, 3, 4, 5} {
			if err := s.q.InsertChannelMessage(ctx, db.InsertChannelMessageParams{
				ChannelID: negativeOffsetChannelID, LocalID: localID, FromID: owner.ID,
				Message: fmt.Sprintf("negative-offset history row %d", localID),
			}); err != nil {
				t.Fatalf("insert negative-offset history row %d: %v", localID, err)
			}
		}
		if err := setChannelHistoryParityRows(ctx, s, negativeOffsetChannelID, owner.ID, 0, []channelHistoryParityRow{
			{LocalID: 1, Date: now.Add(-48 * time.Hour), TTLPeriod: 86400, ExpiresAt: new(now.Add(-24 * time.Hour))},
			{LocalID: 3, Date: now},
			{LocalID: 4, Date: now.Add(-20 * time.Hour), TTLPeriod: 86400, ExpiresAt: new(now.Add(4 * time.Hour))},
			{LocalID: 5, Date: now.Add(2 * time.Second), TTLPeriod: 86400, ExpiresAt: new(now.Add(24*time.Hour + 2*time.Second))},
		}); err != nil {
			t.Fatalf("seed negative-offset channel history: %v", err)
		}
		negativeOffsetRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: negativeOffsetChannelID, OwnerID: owner.ID, OffsetDate: now.Add(-6 * time.Hour).Unix(),
			AddOffset: -2, Lim: 2,
		})
		if err != nil {
			t.Fatalf("read channel history by date with add_offset -2: %v", err)
		}
		const agedServiceChannelID = int64(900103)
		if _, err := s.q.InsertChannel(ctx, db.InsertChannelParams{
			ID: agedServiceChannelID, Title: "aged service parity", CreatorID: owner.ID, Megagroup: true,
		}); err != nil {
			t.Fatalf("insert aged-service channel: %v", err)
		}
		if err := s.q.InsertChannelState(ctx, agedServiceChannelID); err != nil {
			t.Fatalf("insert aged-service channel state: %v", err)
		}
		if err := s.q.InsertChannelParticipant(ctx, db.InsertChannelParticipantParams{
			ChannelID: agedServiceChannelID, UserID: owner.ID, Role: 2, JoinPts: 0, AvailableMinID: 0,
		}); err != nil {
			t.Fatalf("insert aged-service channel participant: %v", err)
		}
		for _, localID := range []int64{1, 3, 5} {
			if err := s.q.InsertChannelMessage(ctx, db.InsertChannelMessageParams{
				ChannelID: agedServiceChannelID, LocalID: localID, FromID: owner.ID,
				Message: fmt.Sprintf("aged-service history row %d", localID),
			}); err != nil {
				t.Fatalf("insert aged-service history row %d: %v", localID, err)
			}
		}
		for _, service := range []struct {
			localID   int64
			ttlPeriod int32
		}{{2, 86400}, {4, 604800}} {
			if err := s.q.InsertChannelHistoryTTLChangeMessage(ctx, db.InsertChannelHistoryTTLChangeMessageParams{
				ChannelID: agedServiceChannelID, LocalID: service.localID, FromID: owner.ID, TtlPeriod: service.ttlPeriod,
			}); err != nil {
				t.Fatalf("insert aged TTL service row %d: %v", service.localID, err)
			}
		}
		if err := setChannelHistoryParityRows(ctx, s, agedServiceChannelID, owner.ID, 0, []channelHistoryParityRow{
			{LocalID: 1, Date: now.Add(-3 * 24 * time.Hour)},
			{LocalID: 2, Date: now.Add(-40 * 24 * time.Hour), TTLPeriod: 86400},
			{LocalID: 3, Date: now.Add(-time.Hour)},
			{LocalID: 4, Date: now.Add(-45 * 24 * time.Hour), TTLPeriod: 604800},
			{LocalID: 5, Date: now.Add(-30 * time.Minute)},
		}); err != nil {
			t.Fatalf("seed aged TTL service rows: %v", err)
		}
		agedServiceOffsetDate := now.Add(-2 * time.Hour).Unix()
		agedServicePositiveRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: agedServiceChannelID, OwnerID: owner.ID, OffsetDate: agedServiceOffsetDate, AddOffset: 1, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read aged service history with positive offset: %v", err)
		}
		agedServiceNegativeRows, err := s.q.ChannelHistoryPageByDate(ctx, db.ChannelHistoryPageByDateParams{
			ChannelID: agedServiceChannelID, OwnerID: owner.ID, OffsetDate: agedServiceOffsetDate, AddOffset: -2, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read aged service history with negative offset: %v", err)
		}
		unexpiredRows, err := s.q.ChannelHistoryPageUnexpired(ctx, db.ChannelHistoryPageUnexpiredParams{
			ChannelID: channelID, OwnerID: owner.ID, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read unexpired channel history: %v", err)
		}
		aroundRows, err := s.q.ChannelHistoryPageAroundUnexpired(ctx, db.ChannelHistoryPageAroundUnexpiredParams{
			ChannelID: channelID, OwnerID: owner.ID, OffsetID: 4, AddOffset: -1, Lim: 10,
		})
		if err != nil {
			t.Fatalf("read channel history around offset: %v", err)
		}
		files, err := s.q.UserStickerSetMessageReferencedFileIDs(ctx, db.UserStickerSetMessageReferencedFileIDsParams{
			FileIds: []string{strconv.FormatInt(file.ID, 10)}, OwnerID: owner.ID, EntityType: 18,
		})
		if err != nil {
			t.Fatalf("find referenced sticker files: %v", err)
		}
		admin, err := s.q.AdminOpenUserStickerSetReportsForSets(ctx, db.AdminOpenUserStickerSetReportsForSetsParams{
			SetIds: []int64{set.ID}, PageSetID: set.ID, OffsetCount: 1, LimitCount: 1,
		})
		if err != nil {
			t.Fatalf("read paged admin reports: %v", err)
		}
		result := result{Privacy: privacy, Files: files}
		for _, row := range own {
			result.Own = append(result.Own, fmt.Sprintf("%d:%d", row.LocalID, *row.SetID))
		}
		for _, row := range channel {
			result.Channel = append(result.Channel, fmt.Sprintf("%d:%d", row.LocalID, *row.SetID))
		}
		for _, row := range byDateRows {
			result.ChannelHistory = append(result.ChannelHistory, row.LocalID)
		}
		for _, row := range invertedTTLRows {
			result.ChannelByDateInvertedTTL = append(result.ChannelByDateInvertedTTL, row.LocalID)
		}
		for _, row := range byDateAnchorRows {
			result.ChannelByDateAnchor = append(result.ChannelByDateAnchor, row.LocalID)
		}
		for _, row := range byDateMinusOneRows {
			result.ChannelByDateAddOffsetMinusOne = append(result.ChannelByDateAddOffsetMinusOne, row.LocalID)
		}
		for _, row := range byDatePlusOneRows {
			result.ChannelByDateAddOffsetPlusOne = append(result.ChannelByDateAddOffsetPlusOne, row.LocalID)
		}
		for _, row := range negativeOffsetRows {
			result.ChannelByDateNegativeOffset = append(result.ChannelByDateNegativeOffset, row.LocalID)
		}
		for _, row := range agedServicePositiveRows {
			result.AgedServicePositiveOffset = append(result.AgedServicePositiveOffset, row.LocalID)
		}
		for _, row := range agedServiceNegativeRows {
			result.AgedServiceNegativeOffset = append(result.AgedServiceNegativeOffset, row.LocalID)
		}
		for _, row := range unexpiredRows {
			result.ChannelUnexpired = append(result.ChannelUnexpired, row.LocalID)
		}
		for _, row := range aroundRows {
			result.ChannelAround = append(result.ChannelAround, row.LocalID)
		}
		for _, row := range admin {
			result.AdminPage = append(result.AdminPage, row.ReportID)
		}
		return result
	}

	postgresResult := seedAndRead(postgres, "+15559993001")
	sqliteResult := seedAndRead(sqliteStore, "+15559993002")
	if !reflect.DeepEqual(sqliteResult, postgresResult) {
		t.Fatalf("SQLite LATERAL/JSON results = %+v, Postgres = %+v", sqliteResult, postgresResult)
	}
	want := result{
		Privacy: []db.EvaluateLastSeenPrivacyForViewerRow{
			{OwnerID: 1, OwnerBaseRule: "everybody"},
			{OwnerID: 3, OwnerBaseRule: "everybody"},
		},
		Own: []string{"1:1"}, Channel: []string{"1:1"},
		ChannelHistory:                 []int64{6, 4, 3},
		ChannelByDateInvertedTTL:       []int64{1},
		ChannelByDateAddOffsetMinusOne: []int64{4, 3},
		ChannelByDateNegativeOffset:    []int64{5, 4},
		AgedServicePositiveOffset:      []int64{1},
		AgedServiceNegativeOffset:      []int64{4, 3, 2, 1},
		ChannelUnexpired:               []int64{6, 4, 3}, ChannelAround: []int64{4, 3},
		Files: []int64{1}, AdminPage: []int64{2},
	}
	if !reflect.DeepEqual(postgresResult, want) {
		t.Fatalf("Postgres LATERAL/JSON results = %+v, want %+v", postgresResult, want)
	}
}
