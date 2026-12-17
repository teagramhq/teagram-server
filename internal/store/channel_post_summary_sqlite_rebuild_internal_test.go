package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestSQLiteUnreadSurfacesRefuseDuringSummaryRebuild(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "summary-rebuild.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	creator, err := s.CreateUser(ctx, "+15551250501")
	if err != nil {
		t.Fatalf("create channel creator: %v", err)
	}
	reader, err := s.CreateUser(ctx, "+15551250502")
	if err != nil {
		t.Fatalf("create channel reader: %v", err)
	}
	channel, err := s.CreateChannel(ctx, creator.ID, "summary rebuild", "", true)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	invite, err := s.CreateChannelInvite(ctx, channel.ID, creator.ID)
	if err != nil {
		t.Fatalf("create channel invite: %v", err)
	}
	if _, _, err = s.JoinChannelByInvite(ctx, invite, reader.ID); err != nil {
		t.Fatalf("join reader: %v", err)
	}
	if _, _, _, err = s.PostChannelMessage(ctx, channel.ID, creator.ID, "before rebuild", 81001, nil, 0); err != nil {
		t.Fatalf("post before rebuild: %v", err)
	}

	if _, err = s.pool.Exec(ctx, `UPDATE channel_post_summary_state SET ready = 0 WHERE channel_id = $1`, channel.ID); err != nil {
		t.Fatalf("mark summaries unready: %v", err)
	}
	for _, post := range []struct {
		fromID   int64
		text     string
		randomID int64
	}{
		{creator.ID, "first during rebuild", 81002},
		{reader.ID, "reader post during rebuild", 81003},
		{creator.ID, "last during rebuild", 81004},
	} {
		if _, _, _, err = s.PostChannelMessage(ctx, channel.ID, post.fromID, post.text, post.randomID, nil, 0); err != nil {
			t.Fatalf("post during rebuild: %v", err)
		}
	}

	var dialogSourceCount, stateSourceCount int64
	if err = s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM channel_messages AS post
		JOIN channel_participants AS participant
		  ON participant.channel_id = post.channel_id AND participant.user_id = ?2
		LEFT JOIN channel_read_state AS read_state
		  ON read_state.channel_id = participant.channel_id AND read_state.user_id = participant.user_id
		WHERE post.channel_id = ?1
		  AND post.local_id > max(coalesce(read_state.read_max_id, 0), participant.available_min_id)
		  AND post.deleted = 0 AND post.action_type = 0
		  AND post.from_id <> participant.user_id
	`, channel.ID, reader.ID).Scan(&dialogSourceCount); err != nil {
		t.Fatalf("count viewer-scoped dialog source rows: %v", err)
	}
	if err = s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM channel_messages AS post
		JOIN channel_participants AS participant
		  ON participant.channel_id = post.channel_id AND participant.user_id = ?2
		LEFT JOIN channel_read_state AS read_state
		  ON read_state.channel_id = participant.channel_id AND read_state.user_id = participant.user_id
		WHERE post.channel_id = ?1
		  AND post.local_id > coalesce(read_state.read_max_id, 0)
		  AND post.deleted = 0 AND post.action_type = 0
		  AND post.from_id <> participant.user_id
	`, channel.ID, reader.ID).Scan(&stateSourceCount); err != nil {
		t.Fatalf("count viewer-scoped account-state source rows: %v", err)
	}
	if dialogSourceCount != 3 || stateSourceCount != dialogSourceCount {
		t.Fatalf("source unread counts = dialog %d, account state %d; want both 3", dialogSourceCount, stateSourceCount)
	}

	readerMarker, err := s.ChannelReadMarker(ctx, channel.ID, reader.ID)
	if err != nil {
		t.Fatalf("read reader marker: %v", err)
	}
	if _, err = s.ChannelPostUnreadCount(ctx, channel.ID, reader.ID, readerMarker); !errors.Is(err, ErrChannelPostSummaryNotReady) {
		t.Errorf("direct unread count during rebuild = %v, want not-ready refusal", err)
	}
	if _, err = s.ChannelDialogsForUser(ctx, reader.ID); !errors.Is(err, ErrChannelPostSummaryNotReady) {
		t.Errorf("channel dialogs during rebuild = %v, want not-ready refusal", err)
	}
	if _, _, err = s.ChannelFullInfoForViewer(ctx, channel.ID, reader.ID); !errors.Is(err, ErrChannelPostSummaryNotReady) {
		t.Errorf("channel full info during rebuild = %v, want not-ready refusal", err)
	}
	peerRows, err := s.q.PeerChannelDialogsForOwner(ctx, db.PeerChannelDialogsForOwnerParams{
		OwnerID: reader.ID, ChannelIds: []int64{channel.ID},
	})
	if err != nil || len(peerRows) != 1 {
		t.Fatalf("query peer channel dialogs during rebuild = %d rows, err %v; want one row", len(peerRows), err)
	}
	if _, err = channelPostUnreadSummaryCount(peerRows[0].SummaryEntitled, peerRows[0].SummaryStatusExists,
		peerRows[0].SummaryVersion, peerRows[0].SummaryReady, peerRows[0].SummaryTotalLive, peerRows[0].SummaryAuthorLive); !errors.Is(err, ErrChannelPostSummaryNotReady) {
		t.Errorf("peer channel unread during rebuild = %v, want not-ready refusal", err)
	}
	if _, err = s.State(ctx, reader.ID); !errors.Is(err, ErrChannelPostSummaryNotReady) {
		t.Errorf("account unread state during rebuild = %v, want not-ready refusal", err)
	}

	if err = s.InitializeChannelPostSummaries(ctx, channel.ID); err != nil {
		t.Fatalf("initialize channel post summaries: %v", err)
	}
	state, err := s.State(ctx, reader.ID)
	if err != nil || int64(state.UnreadCount) != stateSourceCount {
		t.Errorf("account unread count after rebuild = %d, err %v; want source count %d", state.UnreadCount, err, stateSourceCount)
	}
	dialogs, err := s.ChannelDialogsForUser(ctx, reader.ID)
	if err != nil || len(dialogs) != 1 || int64(dialogs[0].UnreadCount) != dialogSourceCount {
		t.Errorf("channel dialogs after rebuild = %+v, err %v; want one dialog with count %d", dialogs, err, dialogSourceCount)
	}
	fullInfo, exists, err := s.ChannelFullInfoForViewer(ctx, channel.ID, reader.ID)
	if err != nil || !exists || int64(fullInfo.UnreadCount) != dialogSourceCount {
		t.Errorf("channel full info after rebuild = %+v, exists %v, err %v; want count %d", fullInfo, exists, err, dialogSourceCount)
	}
	peerRows, err = s.q.PeerChannelDialogsForOwner(ctx, db.PeerChannelDialogsForOwnerParams{
		OwnerID: reader.ID, ChannelIds: []int64{channel.ID},
	})
	if err != nil || len(peerRows) != 1 || int64(peerRows[0].UnreadCount) != dialogSourceCount || !peerRows[0].SummaryReady {
		t.Errorf("peer channel dialogs after rebuild = %+v, err %v; want one ready channel with count %d", peerRows, err, dialogSourceCount)
	}
}

func TestSQLiteInitializeChannelPostExpiringSummariesDistinguishesMissingChannel(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "expiring-summary-missing-channel.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	creator, err := s.CreateUser(ctx, "+15551250511")
	if err != nil {
		t.Fatalf("create channel creator: %v", err)
	}
	channel, err := s.CreateChannel(ctx, creator.ID, "expiring summary state", "", true)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if err = s.InitializeChannelPostSummaries(ctx, channel.ID); err != nil {
		t.Fatalf("initialize channel post summaries: %v", err)
	}
	if _, err = s.pool.Exec(ctx, `UPDATE channel_post_summary_state SET expiring_ready = false WHERE channel_id = $1`, channel.ID); err != nil {
		t.Fatalf("mark expiring summaries unready: %v", err)
	}

	rebuilt, err := s.initializeChannelPostExpiringSummaries(ctx, channel.ID)
	if err != nil || !rebuilt {
		t.Fatalf("first expiring summary rebuild = %v, err %v; want rebuilt", rebuilt, err)
	}
	rebuilt, err = s.initializeChannelPostExpiringSummaries(ctx, channel.ID)
	if err != nil || rebuilt {
		t.Fatalf("already-initialized expiring summary rebuild = %v, err %v; want false without error", rebuilt, err)
	}
	if _, err = s.initializeChannelPostExpiringSummaries(ctx, channel.ID+1000); !errors.Is(err, ErrChannelPostSummaryChannelMissing) {
		t.Fatalf("missing channel expiring summary rebuild = %v, want missing-channel error", err)
	}
}

func TestSQLiteExpiringSummaryRebuildInitializesDialogTTLPrefixesIndependently(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, "sqlite:"+filepath.Join(t.TempDir(), "dialog-ttl-prefix-rebuild.db"), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	creator, err := s.CreateUser(ctx, "+15551250521")
	if err != nil {
		t.Fatalf("create channel creator: %v", err)
	}
	channel, err := s.CreateChannel(ctx, creator.ID, "dialog TTL prefix rebuild", "", true)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if _, err = s.pool.Exec(ctx, `UPDATE channels SET ttl_period = 86400 WHERE id = $1`, channel.ID); err != nil {
		t.Fatalf("enable channel TTL: %v", err)
	}
	message, _, _, err := s.PostChannelMessage(ctx, channel.ID, creator.ID, "live TTL post", 81021, nil, 0)
	if err != nil {
		t.Fatalf("post live TTL message: %v", err)
	}
	if _, err = s.pool.Exec(ctx, `UPDATE channel_post_summary_state SET expiring_ready = 0 WHERE channel_id = $1`, channel.ID); err != nil {
		t.Fatalf("mark expiring summaries pending: %v", err)
	}
	if _, err = s.pool.Exec(ctx, `UPDATE channel_post_dialog_ttl_state SET ready = 0 WHERE channel_id = $1`, channel.ID); err != nil {
		t.Fatalf("mark dialog TTL prefixes pending: %v", err)
	}
	if _, err = s.pool.Exec(ctx, `
		CREATE TRIGGER fail_expiring_summary_rebuild
		BEFORE UPDATE OF expiring_ready ON channel_post_summary_state
		WHEN NEW.expiring_ready = 1
		BEGIN
			SELECT RAISE(ABORT, 'injected expiring summary rebuild failure');
		END`); err != nil {
		t.Fatalf("install expiring summary failure trigger: %v", err)
	}

	if _, remaining, err := s.InitializeChannelPostExpiringSummaries(ctx, 1); err == nil || remaining != 1 {
		t.Fatalf("expiring summary rebuild = remaining %d, err %v; want one pending channel and injected error", remaining, err)
	}
	var expiringReady, dialogTTLReady bool
	var prefixCount int64
	if err = s.pool.QueryRow(ctx, `
		SELECT summary.expiring_ready, dialog_ttl.ready,
		       (SELECT count(*) FROM channel_post_dialog_ttl_expiries AS expiry
		        WHERE expiry.channel_id = summary.channel_id)
		FROM channel_post_summary_state AS summary
		JOIN channel_post_dialog_ttl_state AS dialog_ttl USING (channel_id)
		WHERE summary.channel_id = $1`, channel.ID).Scan(&expiringReady, &dialogTTLReady, &prefixCount); err != nil {
		t.Fatalf("read independent summary and dialog-prefix readiness: %v", err)
	}
	if expiringReady || !dialogTTLReady || prefixCount == 0 {
		t.Fatalf("after failed expiring rebuild: expiring ready %v, dialog TTL ready %v, prefixes %d; want false, true, nonzero", expiringReady, dialogTTLReady, prefixCount)
	}

	dialogs, err := s.ChannelDialogsForUser(ctx, creator.ID)
	if err != nil || len(dialogs) != 1 || dialogs[0].Top == nil || dialogs[0].Top.LocalID != message.LocalID {
		t.Fatalf("dialog after independent TTL-prefix rebuild = %+v, err %v; want live post %d", dialogs, err, message.LocalID)
	}

	if _, err = s.pool.Exec(ctx, `DROP TRIGGER fail_expiring_summary_rebuild`); err != nil {
		t.Fatalf("remove injected expiring summary failure trigger: %v", err)
	}
	initialized, remaining, err := s.InitializeChannelPostExpiringSummaries(ctx, 1)
	if err != nil || initialized != 1 || remaining != 0 {
		t.Fatalf("retry expiring summary rebuild = initialized %d, remaining %d, err %v; want 1, 0, nil", initialized, remaining, err)
	}
}
