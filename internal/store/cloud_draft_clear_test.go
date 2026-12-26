package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestClearCloudDraftVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t)
	owner := mustUser(t, s, "+1555"+pgtest.RandomHex())
	peer := mustUser(t, s, "+1555"+pgtest.RandomHex())
	send(t, s, owner, peer, "dialog", time.Now().UnixNano())
	send(t, s, owner, owner, "saved", time.Now().UnixNano())
	chat, err := s.CreateChat(ctx, owner.ID, "clear draft", []int64{peer.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	channel, err := s.CreateChannel(ctx, owner.ID, "clear draft", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}

	for name, key := range map[string]store.PeerDialogKey{
		"private": {PeerType: store.PeerTypeUser, PeerID: peer.ID},
		"saved":   {PeerType: store.PeerTypeUser, PeerID: owner.ID},
		"chat":    {PeerType: store.PeerTypeChat, PeerID: chat.ID},
		"channel": {PeerType: store.PeerTypeChannel, PeerID: channel.ID},
	} {
		save := func(message string) time.Time {
			if _, _, err := s.SaveCloudDraft(ctx, owner.ID, key.PeerType, key.PeerID, message, false, 0); err != nil {
				t.Fatalf("%s: save %q: %v", name, message, err)
			}
			state, found, err := s.CloudDraftStateForPeer(ctx, owner.ID, key)
			if err != nil || !found || !state.HasDraft {
				t.Fatalf("%s: read %q = (%+v, %v, %v)", name, message, state, found, err)
			}
			return state.Draft.UpdatedAt
		}
		stale := save("first")
		time.Sleep(time.Millisecond)
		current := save("second")

		for _, step := range []struct {
			version time.Time
			changed bool
			draft   string
		}{
			{version: stale, changed: false, draft: "second"},
			{version: current, changed: true},
			{version: current, changed: false},
		} {
			changed, err := s.ClearCloudDraftVersion(ctx, owner.ID, key.PeerType, key.PeerID, step.version)
			if err != nil || changed != step.changed {
				t.Fatalf("%s: clear = (%v, %v), want %v", name, changed, err, step.changed)
			}
			state, found, err := s.CloudDraftStateForPeer(ctx, owner.ID, key)
			if err != nil || !found || state.Draft.Message != step.draft || state.HasDraft != (step.draft != "") {
				t.Fatalf("%s: draft after clear = (%+v, %v, %v), want %q", name, state, found, err, step.draft)
			}
		}
	}
}
