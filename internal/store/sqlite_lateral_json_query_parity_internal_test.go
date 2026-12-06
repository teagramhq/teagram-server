package store

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestLateralAndJSONQueriesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLite(t, "compares SQLite LATERAL and JSON queries against Postgres")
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
		Privacy   []db.EvaluateLastSeenPrivacyForViewerRow
		Own       []string
		Channel   []string
		Files     []int64
		AdminPage []int64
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
		entities := fmt.Sprintf(`{"entities":[{"type":18,"offset":0,"length":1,"argument":%d}]}`, file.ID)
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
		Own: []string{"1:1"}, Channel: []string{"1:1"}, Files: []int64{1}, AdminPage: []int64{2},
	}
	if !reflect.DeepEqual(postgresResult, want) {
		t.Fatalf("Postgres LATERAL/JSON results = %+v, want %+v", postgresResult, want)
	}
}
