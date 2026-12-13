package api

import (
	"context"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

// TestChatAboutPushSkipsRemovedViewer removes a viewer whose connection is still
// registered, then pushes a chat about-change. The member still gets the push,
// which shows the push path works, and the removed viewer gets nothing.
func TestChatAboutPushSkipsRemovedViewer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	creator, err := s.CreateUser(ctx, "+15559702101")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	viewer, err := s.CreateUser(ctx, "+15559702102")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	stable, err := s.CreateUser(ctx, "+15559702103")
	if err != nil {
		t.Fatalf("create stable member: %v", err)
	}
	chat, err := s.CreateChat(ctx, creator.ID, "about push", []int64{viewer.ID, stable.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}

	registry := mtproto.NewSessionRegistry()
	viewerTransport := &recordingNotifyTransport{}
	viewerConn := mtproto.NewTestConn(viewerTransport, retryTestKey(82))
	viewerConn.SetOwner(viewer.ID)
	if !registry.Add(viewer.ID, viewerConn) {
		t.Fatal("register viewer connection")
	}
	t.Cleanup(func() { registry.Remove(viewer.ID, viewerConn) })

	stableTransport := &recordingNotifyTransport{}
	stableConn := mtproto.NewTestConn(stableTransport, retryTestKey(83))
	stableConn.SetOwner(stable.ID)
	if !registry.Add(stable.ID, stableConn) {
		t.Fatal("register stable connection")
	}
	t.Cleanup(func() { registry.Remove(stable.ID, stableConn) })

	if _, _, _, err := s.RemoveChatUser(ctx, chat.ID, viewer.ID, creator.ID); err != nil {
		t.Fatalf("remove viewer: %v", err)
	}

	updater := NewUpdater(s, 2, registry, nil, pgtest.PeerDeriver())
	updater.DeliverChatAbout(ctx, viewer.ID, chat.ID)
	updater.DeliverChatAbout(ctx, stable.ID, chat.ID)

	waitTransportCount(t, stableTransport, 1)
	if got := viewerTransport.count(); got != 0 {
		t.Fatalf("removed viewer received %d frames for the chat about-change, want 0", got)
	}
}
