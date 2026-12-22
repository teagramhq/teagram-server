package api_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestMain(m *testing.M) {
	if err := pgtest.Prewarm(); err != nil {
		fmt.Fprintf(os.Stderr, "pgtest prewarm: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestBuildUpdatesNewMessage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithBlobStore(testBlobs(t)))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	a, err := s.CreateUser(ctx, "+15551290001")
	if err != nil {
		t.Fatalf("user a: %v", err)
	}
	b, err := s.CreateUser(ctx, "+15551290002")
	if err != nil {
		t.Fatalf("user b: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, a.ID, b.ID, "hi", 7, 0, 0); err != nil {
		t.Fatalf("send: %v", err)
	}

	ups, users, state, err := api.BuildUpdatesForTest(s, b.ID, 0)
	if err != nil {
		t.Fatalf("build updates: %v", err)
	}
	if state.Pts != 1 {
		t.Fatalf("state pts = %d, want 1", state.Pts)
	}
	if len(ups) != 1 {
		t.Fatalf("updates = %d, want 1", len(ups))
	}
	nm, ok := ups[0].(*tg.UpdateNewMessage)
	if !ok {
		t.Fatalf("update type = %T, want *tg.UpdateNewMessage", ups[0])
	}
	msg, ok := nm.Message.(*tg.Message)
	if !ok {
		t.Fatalf("message type = %T", nm.Message)
	}
	if msg.Message != "hi" || msg.Out {
		t.Fatalf("message = %q out=%v, want \"hi\" out=false", msg.Message, msg.Out)
	}
	peer, ok := msg.PeerID.(*tg.PeerUser)
	if !ok || peer.UserID != a.ID {
		t.Fatalf("peer = %+v, want PeerUser %d", msg.PeerID, a.ID)
	}
	if len(users) == 0 {
		t.Fatal("no users hydrated")
	}
	// The recipient's copy has from == peer == a, so only the sender is hydrated
	// here: a stranger's phone number must not come with them.
	for _, uc := range users {
		u, ok := uc.(*tg.User)
		if !ok {
			t.Fatalf("user type = %T, want *tg.User", uc)
		}
		if u.Self || u.ID != a.ID {
			t.Fatalf("hydrated user = id %d self=%v, want id %d self=false", u.ID, u.Self, a.ID)
		}
		if u.Phone != "" {
			t.Fatalf("peer phone = %q, want empty", u.Phone)
		}
		if u.AccessHash != api.DeriveUserHash(b.ID, u.ID) {
			t.Fatalf("access_hash = %d, want derived hash for viewer %d, peer %d", u.AccessHash, b.ID, u.ID)
		}
	}

	// The sender's own copy hydrates both sides: a keeps its own phone as self,
	// b is a peer there and must not disclose one.
	_, senderUsers, _, err := api.BuildUpdatesForTest(s, a.ID, 0)
	if err != nil {
		t.Fatalf("build updates sender: %v", err)
	}
	var sawSelf, sawPeer bool
	for _, uc := range senderUsers {
		u, ok := uc.(*tg.User)
		if !ok {
			t.Fatalf("sender user type = %T, want *tg.User", uc)
		}
		if u.Self {
			sawSelf = true
			if u.ID != a.ID || u.Phone != a.Phone {
				t.Fatalf("self user = id %d phone %q, want id %d phone %q", u.ID, u.Phone, a.ID, a.Phone)
			}
			if u.AccessHash != api.DeriveUserHash(a.ID, u.ID) {
				t.Fatalf("self access_hash = %d, want derived hash for viewer %d, peer %d", u.AccessHash, a.ID, u.ID)
			}
			continue
		}
		sawPeer = true
		if u.ID != b.ID || u.Phone != "" {
			t.Fatalf("peer user = id %d phone %q, want id %d phone \"\"", u.ID, u.Phone, b.ID)
		}
		if u.AccessHash != api.DeriveUserHash(a.ID, u.ID) {
			t.Fatalf("peer access_hash = %d, want derived hash for viewer %d, peer %d", u.AccessHash, a.ID, u.ID)
		}
	}
	if !sawSelf || !sawPeer {
		t.Fatalf("sender side hydrated self=%v peer=%v, want both", sawSelf, sawPeer)
	}

	enc, err := api.GetStateForTest(s, b.ID)
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	st, ok := enc.(*tg.UpdatesState)
	if !ok || st.Pts != 1 {
		t.Fatalf("getState = %#v, want pts 1", enc)
	}
}

func TestDeleteChatPushesRemovalForEveryCurrentMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	a, err := s.CreateUser(ctx, "+15551290081")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	b, err := s.CreateUser(ctx, "+15551290082")
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	chat, err := s.CreateChat(ctx, a.ID, "delete after clearing history", []int64{b.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if _, _, duplicate, err := s.SendChatMessage(ctx, store.FanOut{
		ChatID: chat.ID, FromID: a.ID, Text: "history to clear", RandomID: 90081,
	}); err != nil || duplicate {
		t.Fatalf("send before clearing member history: duplicate=%v err=%v", duplicate, err)
	}
	creatorHistory, err := s.History(ctx, a.ID, store.PeerTypeChat, chat.ID, 0, 100)
	if err != nil {
		t.Fatalf("read creator history before deletion: %v", err)
	}
	var hasActiveCopy bool
	for _, message := range creatorHistory {
		if !message.Deleted {
			hasActiveCopy = true
			break
		}
	}
	if !hasActiveCopy {
		t.Fatal("creator has no active message copies before deletion")
	}

	cleared, err := s.DeleteHistoryBatch(ctx, b.ID, store.PeerTypeChat, chat.ID, 0, false, false)
	if err != nil {
		t.Fatalf("clear member's active message copies: %v", err)
	}
	if cleared.PtsCount != 1 || cleared.Offset != 0 {
		t.Fatalf("clear history result = %+v, want one deletion and no remaining messages", cleared)
	}

	before := make(map[int64]store.State, 2)
	for _, ownerID := range []int64{a.ID, b.ID} {
		before[ownerID], err = s.StateWithoutUnread(ctx, ownerID)
		if err != nil {
			t.Fatalf("state before delete for owner %d: %v", ownerID, err)
		}
	}
	deleted, err := s.DeleteChat(ctx, chat.ID, a.ID)
	if err != nil {
		t.Fatalf("delete chat: %v", err)
	}
	if len(deleted.RemovalEvents) != 2 {
		t.Fatalf("deleteChat returned %d durable removal events, want one per current member", len(deleted.RemovalEvents))
	}
	for _, ownerID := range []int64{a.ID, b.ID} {
		differenceEnc, err := api.GetDifferenceForTest(s, ownerID, &tg.UpdatesGetDifferenceRequest{Pts: before[ownerID].Pts})
		if err != nil {
			t.Fatalf("get difference for owner %d: %v", ownerID, err)
		}
		difference, ok := differenceEnc.(*tg.UpdatesDifference)
		if !ok {
			t.Fatalf("owner %d difference = %T, want *tg.UpdatesDifference containing durable removal", ownerID, differenceEnc)
		}
		state, err := s.StateWithoutUnread(ctx, ownerID)
		if err != nil {
			t.Fatalf("state after delete for owner %d: %v", ownerID, err)
		}
		if difference.State.Pts != state.Pts {
			t.Errorf("owner %d difference pts = %d, stored state = %d", ownerID, difference.State.Pts, state.Pts)
		}
		var removal *tg.UpdateChatParticipantDelete
		var deletedCopy bool
		deleteCount := 0
		for _, update := range difference.OtherUpdates {
			switch got := update.(type) {
			case *tg.UpdateChatParticipantDelete:
				removal = got
			case *tg.UpdateDeleteMessages:
				deletedCopy = true
				deleteCount += got.PtsCount
			}
		}
		if removal == nil {
			t.Errorf("owner %d difference updates = %+v, want durable chat participant removal", ownerID, difference.OtherUpdates)
		} else {
			if removal.ChatID != chat.ID || removal.UserID != ownerID || removal.Version != chat.Version+1 {
				t.Errorf("owner %d removal update = %+v, want chat/user/version %d/%d/%d", ownerID, removal, chat.ID, ownerID, chat.Version+1)
			}
			assertEncodes(t, removal)
		}
		if state.Pts != before[ownerID].Pts+deleteCount {
			t.Errorf("owner %d pts advanced from %d to %d for %d represented message deletions", ownerID, before[ownerID].Pts, state.Pts, deleteCount)
		}
		if deletionPts, ok := deleted.OwnerPts[ownerID]; ok {
			if deletionPts != state.Pts || deleteCount == 0 {
				t.Errorf("owner %d delete pts result = %d, stored pts = %d, deletion count = %d", ownerID, deletionPts, state.Pts, deleteCount)
			}
		} else if deleteCount != 0 {
			t.Errorf("owner %d has %d represented delete updates but is absent from DeleteChat owner pts", ownerID, deleteCount)
		}
		if ownerID == a.ID && !deletedCopy {
			t.Errorf("creator difference updates = %+v, want message-copy deletion in addition to chat removal", difference.OtherUpdates)
		}
		forbidden := false
		for _, item := range difference.Chats {
			if got, ok := item.(*tg.ChatForbidden); ok && got.ID == chat.ID {
				forbidden = true
			}
		}
		if !forbidden {
			t.Errorf("owner %d chats = %+v, want deleted chat %d represented as forbidden", ownerID, difference.Chats, chat.ID)
		}
	}
}

func TestGetDifferenceDoesNotReplayDeletedChatMessageContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	creator, err := s.CreateUser(ctx, "+15551290091")
	if err != nil {
		t.Fatalf("create creator: %v", err)
	}
	member, err := s.CreateUser(ctx, "+15551290092")
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	chat, err := s.CreateChat(ctx, creator.ID, "delete before difference", []int64{member.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	before, err := s.StateWithoutUnread(ctx, member.ID)
	if err != nil {
		t.Fatalf("read member state before message: %v", err)
	}
	const secretText = "private message deleted with its group"
	if _, _, duplicate, err := s.SendChatMessage(ctx, store.FanOut{
		ChatID: chat.ID, FromID: creator.ID, Text: secretText, RandomID: 90091,
	}); err != nil || duplicate {
		t.Fatalf("send group message: duplicate=%v err=%v", duplicate, err)
	}
	if _, err := s.DeleteChat(ctx, chat.ID, creator.ID); err != nil {
		t.Fatalf("delete chat: %v", err)
	}

	result, err := api.GetDifferenceForTest(s, member.ID, &tg.UpdatesGetDifferenceRequest{Pts: before.Pts})
	if err != nil {
		t.Fatalf("get difference from before the message: %v", err)
	}
	difference, ok := result.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("difference = %T, want *tg.UpdatesDifference", result)
	}
	if len(difference.NewMessages) != 1 {
		t.Fatalf("new messages = %+v, want the deleted message's PTS-preserving tombstone", difference.NewMessages)
	}
	if _, ok := difference.NewMessages[0].(*tg.MessageEmpty); !ok {
		t.Fatalf("replayed message = %T, want sanitized *tg.MessageEmpty", difference.NewMessages[0])
	}
	for _, message := range difference.NewMessages {
		if got, ok := message.(*tg.Message); ok && got.Message == secretText {
			t.Fatalf("difference replayed deleted content %q", got.Message)
		}
	}
	deleteUpdateFound := false
	for _, update := range difference.OtherUpdates {
		if deleted, ok := update.(*tg.UpdateDeleteMessages); ok {
			deleteUpdateFound = true
			if deleted.Pts != before.Pts+2 || deleted.PtsCount != 1 {
				t.Errorf("delete update PTS = %d/%d, want %d/1", deleted.Pts, deleted.PtsCount, before.Pts+2)
			}
		}
	}
	if !deleteUpdateFound {
		t.Errorf("other updates = %+v, want the message deletion PTS update", difference.OtherUpdates)
	}
	if difference.State.Pts != before.Pts+2 {
		t.Errorf("difference state PTS = %d, want message and deletion PTS through %d", difference.State.Pts, before.Pts+2)
	}
}

func TestChatRemovalDifferenceAcknowledgesOnlyConfirmedDifferenceState(t *testing.T) {
	t.Parallel()
	const removalStateDateFloor = 2_000_000_000
	ctx := context.Background()
	s := openStore(t)
	owner, err := s.CreateUser(ctx, "+15551290101")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	chat, err := s.CreateChat(ctx, owner.ID, "recover deleted chat", nil)
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, owner.ID, owner.ID, "state cursor", 1, 0, 0); err != nil {
		t.Fatalf("seed owner pts: %v", err)
	}
	state, err := s.StateWithoutUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	if _, err := s.DeleteChat(ctx, chat.ID, owner.ID); err != nil {
		t.Fatalf("delete chat: %v", err)
	}

	keyA := [8]byte{1}
	keyB := [8]byte{2}
	request := &tg.UpdatesGetDifferenceRequest{Pts: state.Pts, Qts: state.Qts, Date: state.Date}
	if err := s.MarkChatRemovalEventsDeliveredForAuthKey(ctx, owner.ID, mtproto.AuthKeyIDInt64(keyA), []int64{chat.ID}); err != nil {
		t.Fatalf("record key A live removal delivery: %v", err)
	}
	getRemoval := func(label string, key [8]byte, request *tg.UpdatesGetDifferenceRequest) ([]int64, tg.UpdatesState) {
		t.Helper()
		result, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, request)
		if err != nil {
			t.Fatalf("%s getDifference: %v", label, err)
		}
		var updates []tg.UpdateClass
		var resultState tg.UpdatesState
		switch difference := result.(type) {
		case *tg.UpdatesDifference:
			updates = difference.OtherUpdates
			resultState = difference.State
		case *tg.UpdatesDifferenceSlice:
			updates = difference.OtherUpdates
			resultState = difference.IntermediateState
		case *tg.UpdatesDifferenceEmpty:
			resultState = tg.UpdatesState{Date: difference.Date, Seq: difference.Seq}
		default:
			t.Fatalf("%s getDifference = %T, want a difference result", label, result)
		}
		var chatIDs []int64
		for _, update := range updates {
			if removal, ok := update.(*tg.UpdateChatParticipantDelete); ok {
				chatIDs = append(chatIDs, removal.ChatID)
			}
		}
		return chatIDs, resultState
	}

	firstIDs, firstState := getRemoval("key A initial", keyA, request)
	if !slices.Equal(firstIDs, []int64{chat.ID}) {
		t.Fatalf("key A initial removal IDs = %v, want [%d]", firstIDs, chat.ID)
	}
	if firstState.Date < removalStateDateFloor {
		t.Fatalf("key A removal state date = %d, want a reserved confirmation token at or above %d", firstState.Date, removalStateDateFloor)
	}

	// getState contains no applied-state cursor, so it cannot acknowledge a
	// removal whose difference reply the client may not have processed.
	stateResult, err := api.GetStateForTestWithAuthKey(s, owner.ID, keyA)
	if err != nil {
		t.Fatalf("key A getState: %v", err)
	}
	getState, ok := stateResult.(*tg.UpdatesState)
	if !ok {
		t.Fatalf("key A getState result = %T, want *tg.UpdatesState", stateResult)
	}
	if getState.Date == firstState.Date {
		t.Fatalf("key A getState date = %d, unexpectedly matches the unconfirmed removal token", getState.Date)
	}
	getStateRequest := &tg.UpdatesGetDifferenceRequest{Pts: getState.Pts, Qts: getState.Qts, Date: getState.Date}
	retryIDs, getStateReplayState := getRemoval("key A difference from getState", keyA, getStateRequest)
	if !slices.Equal(retryIDs, firstIDs) {
		t.Fatalf("key A difference after getState removal IDs = %v, want replayed page %v", retryIDs, firstIDs)
	}

	// The Date token alone does not confirm a state whose PTS is behind the
	// response. The removal must replay until the client presents both progress
	// counters at least as far as the issued state.
	behindRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: getStateReplayState.Pts - 1, Qts: getStateReplayState.Qts, Date: getStateReplayState.Date,
	}
	behindIDs, behindState := getRemoval("key A state with stale pts", keyA, behindRequest)
	if !slices.Equal(behindIDs, firstIDs) {
		t.Fatalf("key A stale-pts removal IDs = %v, want replayed page %v", behindIDs, firstIDs)
	}

	confirmed := &tg.UpdatesGetDifferenceRequest{Pts: behindState.Pts, Qts: behindState.Qts, Date: behindState.Date}
	confirmedIDs, _ := getRemoval("key A confirmed state", keyA, confirmed)
	if len(confirmedIDs) != 0 {
		t.Fatalf("key A after confirming returned state replayed removals %v", confirmedIDs)
	}

	// A different, offline authorization has an independent acknowledgement.
	keyBIDs, keyBState := getRemoval("key B first recovery", keyB, request)
	if !slices.Equal(keyBIDs, []int64{chat.ID}) {
		t.Fatalf("key B removal IDs = %v, want [%d]", keyBIDs, chat.ID)
	}
	keyBConfirmedIDs, _ := getRemoval("key B confirmed state", keyB, &tg.UpdatesGetDifferenceRequest{
		Pts: keyBState.Pts, Qts: keyBState.Qts, Date: keyBState.Date,
	})
	if len(keyBConfirmedIDs) != 0 {
		t.Fatalf("key B after confirming returned state replayed removals %v", keyBConfirmedIDs)
	}
}

func TestChatRemovalConcurrentDifferencesReserveDistinctResumeTokens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	owner, err := s.CreateUser(ctx, "+15551290107")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551290108")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	chat, err := s.CreateChat(ctx, owner.ID, "concurrent removal difference", nil)
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if _, err := s.DeleteChat(ctx, chat.ID, owner.ID); err != nil {
		t.Fatalf("delete group: %v", err)
	}
	initialState, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	key := [8]byte{0x28, 0x10, 0x20, 0x26, 0x10, 0x20, 0x01, 0x03}
	fixedNow := time.Now().Add(5 * time.Minute)
	firstRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: initialState.Date,
	}
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRequests := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseRequests()
	beforeIssue := func() {
		ready <- struct{}{}
		<-release
	}
	type differenceReply struct {
		result     any
		afterReply func()
		err        error
	}
	firstDone := make(chan differenceReply, 1)
	go func() {
		result, afterReply, err := api.GetDifferenceBeforeReplyForTestWithAuthKeyAndNowAndHook(
			s, owner.ID, key, func() time.Time { return fixedNow }, firstRequest, beforeIssue,
		)
		firstDone <- differenceReply{result: result, afterReply: afterReply, err: err}
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("first getDifference did not reach the token reservation boundary")
	}

	secretChat, _, err := s.CreateSecretChatRequest(ctx, owner.ID, peer.ID, []byte("ga"), []byte("hash"), 991107, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create secret chat between replies: %v", err)
	}
	secondRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(secretChat.Date.Add(time.Minute).Unix()),
	}
	secondDone := make(chan differenceReply, 1)
	go func() {
		result, afterReply, err := api.GetDifferenceBeforeReplyForTestWithAuthKeyAndNowAndHook(
			s, owner.ID, key, func() time.Time { return fixedNow }, secondRequest, beforeIssue,
		)
		secondDone <- differenceReply{result: result, afterReply: afterReply, err: err}
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("second getDifference did not reach the token reservation boundary")
	}
	releaseRequests()

	firstReply := <-firstDone
	if firstReply.err != nil {
		t.Fatalf("get first difference before reply: %v", firstReply.err)
	}
	var firstState tg.UpdatesState
	var firstUpdates []tg.UpdateClass
	switch difference := firstReply.result.(type) {
	case *tg.UpdatesDifference:
		firstState, firstUpdates = difference.State, difference.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		firstState, firstUpdates = difference.IntermediateState, difference.OtherUpdates
	default:
		t.Fatalf("first difference = %T, want difference or slice", firstReply.result)
	}
	if !slices.ContainsFunc(firstUpdates, func(update tg.UpdateClass) bool {
		removal, ok := update.(*tg.UpdateChatParticipantDelete)
		return ok && removal.ChatID == chat.ID
	}) {
		t.Fatalf("first difference updates = %+v, want removal for group %d", firstUpdates, chat.ID)
	}

	secondReply := <-secondDone
	if secondReply.err != nil {
		t.Fatalf("get second difference before reply: %v", secondReply.err)
	}
	var secondState tg.UpdatesState
	var secondUpdates []tg.UpdateClass
	switch difference := secondReply.result.(type) {
	case *tg.UpdatesDifference:
		secondState, secondUpdates = difference.State, difference.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		secondState, secondUpdates = difference.IntermediateState, difference.OtherUpdates
	default:
		t.Fatalf("second difference = %T, want difference or slice", secondReply.result)
	}
	if !slices.ContainsFunc(secondUpdates, func(update tg.UpdateClass) bool {
		removal, ok := update.(*tg.UpdateChatParticipantDelete)
		return ok && removal.ChatID == chat.ID
	}) {
		t.Fatalf("second difference updates = %+v, want replayed removal for group %d", secondUpdates, chat.ID)
	}
	if firstState.Date == secondState.Date {
		t.Errorf("concurrent removal replies reused date token %d", firstState.Date)
	}

	// Both requests have built their replies before either successful-write
	// callback runs, matching the overlap where a later reply used to overwrite
	// the first reply's resume cursor.
	if firstReply.afterReply != nil {
		firstReply.afterReply()
	}
	if secondReply.afterReply != nil {
		secondReply.afterReply()
	}
	firstResumeDate, found, err := s.ChatRemovalResumeDateForState(ctx, owner.ID, mtproto.AuthKeyIDInt64(key), firstState.Date)
	if err != nil {
		t.Fatalf("read first reply's resume date: %v", err)
	}
	if !found {
		t.Fatalf("first reply token %d has no resume date", firstState.Date)
	}
	if !time.Unix(int64(firstResumeDate), 0).Before(secretChat.Date) {
		t.Errorf("first reply resume date %d is not before interleaved lifecycle row at %s", firstResumeDate, secretChat.Date)
	}

	confirmedFirst, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, &tg.UpdatesGetDifferenceRequest{
		Pts: firstState.Pts, Qts: firstState.Qts, Date: firstState.Date,
	})
	if err != nil {
		t.Fatalf("confirm first concurrent reply: %v", err)
	}
	var confirmedUpdates []tg.UpdateClass
	switch difference := confirmedFirst.(type) {
	case *tg.UpdatesDifference:
		confirmedUpdates = difference.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		confirmedUpdates = difference.OtherUpdates
	case *tg.UpdatesDifferenceEmpty:
	default:
		t.Fatalf("confirmation difference = %T, want a difference result", confirmedFirst)
	}
	if !hasEncryptionUpdateForChat(confirmedUpdates, secretChat.ID) {
		t.Fatalf("confirming first reply updates = %+v, want secret-chat lifecycle update for chat %d", confirmedUpdates, secretChat.ID)
	}
}

func TestChatRemovalStaleIssuePreservesAcknowledgementAndResumeHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	owner, err := s.CreateUser(ctx, "+15551290251")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551290252")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	chat, err := s.CreateChat(ctx, owner.ID, "acknowledged removal replay", nil)
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	initialState, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	if _, err := s.DeleteChat(ctx, chat.ID, owner.ID); err != nil {
		t.Fatalf("delete group: %v", err)
	}
	key := [8]byte{0x28, 0x10, 0x20, 0x26, 0x10, 0x20, 0x02, 0x51}
	keyID := mtproto.AuthKeyIDInt64(key)
	initialRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: initialState.Date,
	}
	getStateAndUpdates := func(label string, result any) (tg.UpdatesState, []tg.UpdateClass) {
		t.Helper()
		switch difference := result.(type) {
		case *tg.UpdatesDifference:
			return difference.State, difference.OtherUpdates
		case *tg.UpdatesDifferenceSlice:
			return difference.IntermediateState, difference.OtherUpdates
		case *tg.UpdatesDifferenceEmpty:
			return tg.UpdatesState{Date: difference.Date, Seq: difference.Seq}, nil
		default:
			t.Fatalf("%s getDifference = %T, want a difference result", label, result)
			return tg.UpdatesState{}, nil
		}
	}
	firstResult, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, initialRequest)
	if err != nil {
		t.Fatalf("get initial removal difference: %v", err)
	}
	firstState, firstUpdates := getStateAndUpdates("initial", firstResult)
	if !slices.ContainsFunc(firstUpdates, func(update tg.UpdateClass) bool {
		removal, ok := update.(*tg.UpdateChatParticipantDelete)
		return ok && removal.ChatID == chat.ID
	}) {
		t.Fatalf("initial difference updates = %+v, want removal for group %d", firstUpdates, chat.ID)
	}

	ready := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseIssue := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseIssue()
	type differenceReply struct {
		result any
		err    error
	}
	staleDone := make(chan differenceReply, 1)
	go func() {
		result, _, err := api.GetDifferenceBeforeReplyForTestWithAuthKeyAndNowAndHook(
			s, owner.ID, key, time.Now, initialRequest, func() {
				ready <- struct{}{}
				<-release
			},
		)
		staleDone <- differenceReply{result: result, err: err}
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("stale getDifference did not snapshot the removal before reaching issuance")
	}

	confirmedResult, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, &tg.UpdatesGetDifferenceRequest{
		Pts: firstState.Pts, Qts: firstState.Qts, Date: firstState.Date,
	})
	if err != nil {
		t.Fatalf("acknowledge initial removal difference: %v", err)
	}
	_, confirmedUpdates := getStateAndUpdates("acknowledgement", confirmedResult)
	if slices.ContainsFunc(confirmedUpdates, func(update tg.UpdateClass) bool {
		removal, ok := update.(*tg.UpdateChatParticipantDelete)
		return ok && removal.ChatID == chat.ID
	}) {
		t.Fatalf("acknowledgement difference replayed removal for group %d: %+v", chat.ID, confirmedUpdates)
	}

	secretChat, _, err := s.CreateSecretChatRequest(ctx, owner.ID, peer.ID, []byte("ga"), []byte("hash"), 992251, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create secret chat after acknowledgement: %v", err)
	}
	releaseIssue()
	staleReply := <-staleDone
	if staleReply.err != nil {
		t.Fatalf("complete stale removal difference: %v", staleReply.err)
	}
	staleState, staleUpdates := getStateAndUpdates("stale", staleReply.result)
	if !slices.ContainsFunc(staleUpdates, func(update tg.UpdateClass) bool {
		removal, ok := update.(*tg.UpdateChatParticipantDelete)
		return ok && removal.ChatID == chat.ID
	}) {
		t.Fatalf("stale difference updates = %+v, want its snapshotted removal for group %d", staleUpdates, chat.ID)
	}
	if staleState.Date == firstState.Date {
		t.Fatalf("stale removal response reused acknowledged token %d", firstState.Date)
	}

	pending, err := s.ChatRemovalSnapshotsForAuthKey(ctx, owner.ID, keyID, 10)
	if err != nil {
		t.Fatalf("read removal snapshots after stale issuance: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("stale issuance resurrected acknowledged removals: %+v", pending)
	}
	firstResumeDate, found, err := s.ChatRemovalResumeDateForState(ctx, owner.ID, keyID, firstState.Date)
	if err != nil {
		t.Fatalf("read acknowledged token resume date: %v", err)
	}
	if !found {
		t.Fatalf("acknowledged token %d lost its resume mapping after stale issuance", firstState.Date)
	}
	if !time.Unix(int64(firstResumeDate), 0).Before(secretChat.Date) {
		t.Fatalf("acknowledged token resume date %d is not before interleaved lifecycle row at %s", firstResumeDate, secretChat.Date)
	}
	if _, found, err := s.ChatRemovalResumeDateForState(ctx, owner.ID, keyID, staleState.Date); err != nil {
		t.Fatalf("read stale token resume date: %v", err)
	} else if !found {
		t.Fatalf("stale token %d has no resume mapping", staleState.Date)
	}

	retryResult, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, &tg.UpdatesGetDifferenceRequest{
		Pts: firstState.Pts, Qts: firstState.Qts, Date: firstState.Date,
	})
	if err != nil {
		t.Fatalf("retry acknowledged token after stale issuance: %v", err)
	}
	_, retryUpdates := getStateAndUpdates("old-token retry", retryResult)
	if !hasEncryptionUpdateForChat(retryUpdates, secretChat.ID) {
		t.Fatalf("retry using acknowledged token updates = %+v, want secret-chat lifecycle update for chat %d", retryUpdates, secretChat.ID)
	}
}

func TestChatRemovalStaleReplayRecoversSecretChatsWithoutSettingsCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	owner, err := s.CreateUser(ctx, "+15551290105")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, owner.ID, owner.ID, "seed pts", 991104, 0, 0); err != nil {
		t.Fatalf("seed owner pts: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551290106")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	chat, err := s.CreateChat(ctx, owner.ID, "recover secret chat after removal", nil)
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if _, err := s.DeleteChat(ctx, chat.ID, owner.ID); err != nil {
		t.Fatalf("delete group: %v", err)
	}
	initialState, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	authKeyID := [8]byte{0x15, 0x26, 0x10, 0x01, 0x0b, 0x0b, 0x0b, 0x0b}
	keyID := mtproto.AuthKeyIDInt64(authKeyID)
	if _, found, err := s.NotifySettingsDifferenceCursorByAuthKey(ctx, keyID); err != nil {
		t.Fatalf("read initial notification settings cursor: %v", err)
	} else if found {
		t.Fatal("notification settings cursor already exists before removal recovery")
	}

	request := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(time.Now().Add(-time.Hour).Unix()),
	}
	first, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, authKeyID, request)
	if err != nil {
		t.Fatalf("get initial difference: %v", err)
	}
	var firstUpdates []tg.UpdateClass
	var firstState tg.UpdatesState
	switch difference := first.(type) {
	case *tg.UpdatesDifference:
		firstUpdates, firstState = difference.OtherUpdates, difference.State
	case *tg.UpdatesDifferenceSlice:
		firstUpdates, firstState = difference.OtherUpdates, difference.IntermediateState
	default:
		t.Fatalf("initial difference = %T, want a difference result", first)
	}
	removalFound := false
	for _, update := range firstUpdates {
		if removal, ok := update.(*tg.UpdateChatParticipantDelete); ok && removal.ChatID == chat.ID {
			removalFound = true
		}
	}
	if !removalFound {
		t.Fatalf("initial updates = %+v, want removal for group %d", firstUpdates, chat.ID)
	}
	if firstState.Date < 2_000_000_000 {
		t.Fatalf("initial removal date = %d, want a reserved confirmation token", firstState.Date)
	}
	if _, found, err := s.NotifySettingsDifferenceCursorByAuthKey(ctx, keyID); err != nil {
		t.Fatalf("read notification settings cursor after removal: %v", err)
	} else if found {
		t.Fatal("removal-only response unexpectedly created a notification settings cursor")
	}

	secretChat, _, err := s.CreateSecretChatRequest(ctx, owner.ID, peer.ID, []byte("ga"), []byte("hash"), 991105, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create secret chat between removal reply and stale replay: %v", err)
	}
	staleReplay, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: firstState.Pts - 1, Qts: firstState.Qts, Date: firstState.Date,
	})
	if err != nil {
		t.Fatalf("get difference replaying removal with stale pts: %v", err)
	}
	var staleUpdates []tg.UpdateClass
	var staleState tg.UpdatesState
	switch difference := staleReplay.(type) {
	case *tg.UpdatesDifference:
		staleUpdates, staleState = difference.OtherUpdates, difference.State
	case *tg.UpdatesDifferenceSlice:
		staleUpdates, staleState = difference.OtherUpdates, difference.IntermediateState
	case *tg.UpdatesDifferenceEmpty:
	default:
		t.Fatalf("stale replay difference = %T, want a difference result", staleReplay)
	}
	if !slices.ContainsFunc(staleUpdates, func(update tg.UpdateClass) bool {
		removal, ok := update.(*tg.UpdateChatParticipantDelete)
		return ok && removal.ChatID == chat.ID
	}) {
		t.Fatalf("stale replay updates = %+v, want the unacknowledged removal for group %d", staleUpdates, chat.ID)
	}
	if !hasEncryptionUpdateForChat(staleUpdates, secretChat.ID) {
		t.Fatalf("stale replay updates = %+v, want secret-chat lifecycle update for chat %d", staleUpdates, secretChat.ID)
	}
	if staleState.Date <= firstState.Date {
		t.Fatalf("stale replay date = %d, want a new removal token after %d", staleState.Date, firstState.Date)
	}
	if _, found, err := s.NotifySettingsDifferenceCursorByAuthKey(ctx, keyID); err != nil {
		t.Fatalf("read notification settings cursor after stale replay: %v", err)
	} else if found {
		t.Fatal("stale removal replay unexpectedly created a notification settings cursor")
	}

	secretChatAfterLostReplay, _, err := s.CreateSecretChatRequest(ctx, owner.ID, peer.ID, []byte("ga2"), []byte("hash2"), 991106, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create secret chat after lost stale replay: %v", err)
	}
	// The stale replay's reply is lost, so the client retries the original token.
	lostReplayRetry, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: firstState.Pts - 1, Qts: firstState.Qts, Date: firstState.Date,
	})
	if err != nil {
		t.Fatalf("get difference retrying original token after lost stale replay: %v", err)
	}
	var lostReplayRetryUpdates []tg.UpdateClass
	var lostReplayRetryState tg.UpdatesState
	switch difference := lostReplayRetry.(type) {
	case *tg.UpdatesDifference:
		lostReplayRetryUpdates, lostReplayRetryState = difference.OtherUpdates, difference.State
	case *tg.UpdatesDifferenceSlice:
		lostReplayRetryUpdates, lostReplayRetryState = difference.OtherUpdates, difference.IntermediateState
	default:
		t.Fatalf("lost stale replay retry difference = %T, want a difference result", lostReplayRetry)
	}
	if !hasEncryptionUpdateForChat(lostReplayRetryUpdates, secretChatAfterLostReplay.ID) {
		t.Fatalf("lost stale replay retry updates = %+v, want lifecycle update for chat %d", lostReplayRetryUpdates, secretChatAfterLostReplay.ID)
	}

	confirmed, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: lostReplayRetryState.Pts, Qts: lostReplayRetryState.Qts, Date: lostReplayRetryState.Date,
	})
	if err != nil {
		t.Fatalf("get difference confirming stale replay: %v", err)
	}
	var confirmedUpdates []tg.UpdateClass
	switch difference := confirmed.(type) {
	case *tg.UpdatesDifference:
		confirmedUpdates = difference.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		confirmedUpdates = difference.OtherUpdates
	case *tg.UpdatesDifferenceEmpty:
	default:
		t.Fatalf("confirmation difference = %T, want a difference result", confirmed)
	}
	for _, update := range confirmedUpdates {
		if removal, ok := update.(*tg.UpdateChatParticipantDelete); ok {
			t.Fatalf("confirmed stale replay repeated chat removal %d", removal.ChatID)
		}
	}
}

func TestChatRemovalDifferenceAcknowledgesFinalNotifySettingsState(t *testing.T) {
	t.Parallel()
	const settingCount = maxDiffEventsCount + 1
	const peerIDBase = int64(1_400_000_000)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x0b, 0x0b, 0x0b, 0x0b}
	ctx := context.Background()
	s, _, ownerID, _ := seedNotifySettingsPagination(t, "+15551290104", authKeyID, peerIDBase, settingCount, settingCount, base)
	chat, err := s.CreateChat(ctx, ownerID, "notify settings with removal", nil)
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if _, err := s.DeleteChat(ctx, chat.ID, ownerID); err != nil {
		t.Fatalf("delete chat: %v", err)
	}
	state, err := s.StateWithoutChannelUnread(ctx, ownerID)
	if err != nil {
		t.Fatalf("read state after chat deletion: %v", err)
	}
	request := &tg.UpdatesGetDifferenceRequest{
		Pts: state.Pts, Qts: state.Qts, Date: int(base.Add(time.Minute).Unix()),
	}
	first, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, request)
	if err != nil {
		t.Fatalf("get difference with notification settings and removal: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice for pending notification settings", first)
	}
	if got := len(notifySettingsPeerIDs(firstSlice.OtherUpdates)); got != maxDiffEventsCount {
		t.Fatalf("first slice carried %d notification settings, want %d", got, maxDiffEventsCount)
	}
	var firstRemovalIDs []int64
	for _, update := range firstSlice.OtherUpdates {
		if removal, ok := update.(*tg.UpdateChatParticipantDelete); ok {
			firstRemovalIDs = append(firstRemovalIDs, removal.ChatID)
		}
	}
	if !slices.Equal(firstRemovalIDs, []int64{chat.ID}) {
		t.Fatalf("first slice removal IDs = %v, want [%d]", firstRemovalIDs, chat.ID)
	}
	cursor, found, err := s.NotifySettingsDifferenceCursorByAuthKey(ctx, mtproto.AuthKeyIDInt64(authKeyID))
	if err != nil {
		t.Fatalf("read notification settings cursor: %v", err)
	}
	if !found || cursor.State.Date != firstSlice.IntermediateState.Date {
		t.Fatalf("notification settings cursor state = %+v, found=%v; want returned date %d", cursor.State, found, firstSlice.IntermediateState.Date)
	}

	second, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts:  firstSlice.IntermediateState.Pts,
		Qts:  firstSlice.IntermediateState.Qts,
		Date: firstSlice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("get difference after confirming combined page: %v", err)
	}
	var secondUpdates []tg.UpdateClass
	switch difference := second.(type) {
	case *tg.UpdatesDifference:
		secondUpdates = difference.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		secondUpdates = difference.OtherUpdates
	default:
		t.Fatalf("second difference = %T, want difference or slice", second)
	}
	for _, update := range secondUpdates {
		if removal, ok := update.(*tg.UpdateChatParticipantDelete); ok {
			t.Fatalf("confirmed removal page replayed chat %d", removal.ChatID)
		}
	}
}

func TestChatRemovalDifferencePaginatesAfterConfirmedState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	owner, err := s.CreateUser(ctx, "+15551290103")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	const eventCount = maxDiffEventsCount + 1
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to seed removal events: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO chats (title, creator_id, version)
		SELECT 'removed group ' || generated.id::text, $1, 1
		FROM generate_series(1, $2::int) AS generated(id)`, owner.ID, eventCount); err != nil {
		t.Fatalf("seed deleted chats: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO chat_removal_events (owner_id, chat_id, version)
		SELECT $1, id, 1
		FROM chats
		WHERE creator_id = $1
		ORDER BY id`, owner.ID); err != nil {
		t.Fatalf("seed removal events: %v", err)
	}
	initialState, err := s.StateWithoutUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	key := [8]byte{3}
	request := &tg.UpdatesGetDifferenceRequest{Pts: initialState.Pts, Qts: initialState.Qts, Date: initialState.Date}
	first, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, request)
	if err != nil {
		t.Fatalf("get first removal page: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first removal response = %T, want *tg.UpdatesDifferenceSlice", first)
	}
	firstIDs := make([]int64, 0, maxDiffEventsCount)
	for _, update := range firstSlice.OtherUpdates {
		if removal, ok := update.(*tg.UpdateChatParticipantDelete); ok {
			firstIDs = append(firstIDs, removal.ChatID)
		}
	}
	if len(firstIDs) != maxDiffEventsCount {
		t.Fatalf("first page carried %d removals, want %d", len(firstIDs), maxDiffEventsCount)
	}
	if firstSlice.IntermediateState.Pts != initialState.Pts || firstSlice.IntermediateState.Qts != initialState.Qts {
		t.Fatalf("first page advanced pts/qts to %d/%d, want unchanged %d/%d", firstSlice.IntermediateState.Pts, firstSlice.IntermediateState.Qts, initialState.Pts, initialState.Qts)
	}

	secondRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: firstSlice.IntermediateState.Pts, Qts: firstSlice.IntermediateState.Qts, Date: firstSlice.IntermediateState.Date,
	}
	second, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, secondRequest)
	if err != nil {
		t.Fatalf("get confirmed removal continuation: %v", err)
	}
	secondDifference, ok := second.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("second removal response = %T, want *tg.UpdatesDifference", second)
	}
	secondIDs := make([]int64, 0, 1)
	for _, update := range secondDifference.OtherUpdates {
		if removal, ok := update.(*tg.UpdateChatParticipantDelete); ok {
			secondIDs = append(secondIDs, removal.ChatID)
		}
	}
	if len(secondIDs) != 1 || slices.Contains(firstIDs, secondIDs[0]) {
		t.Fatalf("second page removals = %v, want exactly the one event after page one", secondIDs)
	}

	// The second page reply is lost. Retrying the state that requested it must
	// replay that page without advancing to an empty response.
	retry, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, secondRequest)
	if err != nil {
		t.Fatalf("retry lost second removal page: %v", err)
	}
	retryDifference, ok := retry.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("retried second removal response = %T, want *tg.UpdatesDifference", retry)
	}
	var retryIDs []int64
	var retryState tg.UpdatesState
	for _, update := range retryDifference.OtherUpdates {
		if removal, ok := update.(*tg.UpdateChatParticipantDelete); ok {
			retryIDs = append(retryIDs, removal.ChatID)
		}
	}
	retryState = retryDifference.State
	if !slices.Equal(retryIDs, secondIDs) {
		t.Fatalf("retried second page removals = %v, want %v", retryIDs, secondIDs)
	}
	if retryState.Date <= secondDifference.State.Date {
		t.Fatalf("stale retry state date = %d, want a newer token than page two's %d", retryState.Date, secondDifference.State.Date)
	}
	finished, err := api.GetDifferenceForTestWithAuthKey(s, owner.ID, key, &tg.UpdatesGetDifferenceRequest{
		Pts: retryState.Pts, Qts: retryState.Qts, Date: retryState.Date,
	})
	if err != nil {
		t.Fatalf("confirm final removal page: %v", err)
	}
	if _, ok := finished.(*tg.UpdatesDifferenceEmpty); !ok {
		t.Fatalf("confirmed final removal response = %T, want *tg.UpdatesDifferenceEmpty", finished)
	}
}

func TestGetStateWithoutUpdateStatePreservesBaseline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	sender, err := s.CreateUser(ctx, "+15551290011")
	if err != nil {
		t.Fatalf("create sender: %v", err)
	}
	recipient, err := s.CreateUser(ctx, "+15551290012")
	if err != nil {
		t.Fatalf("create recipient: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, sender.ID, recipient.ID, "unread", 90011, 0, 0); err != nil {
		t.Fatalf("send message: %v", err)
	}

	differenceEnc, err := api.GetDifferenceForTest(s, recipient.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0})
	if err != nil {
		t.Fatalf("get difference with update state: %v", err)
	}
	difference, ok := differenceEnc.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("get difference with update state result = %T, want *tg.UpdatesDifference", differenceEnc)
	}
	if difference.State.Pts != 1 || difference.State.UnreadCount != 1 {
		t.Fatalf("getDifference state = %+v, want pts=1 unread=1", difference.State)
	}

	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to remove update state: %v", err)
	}
	t.Cleanup(func() { _ = dbConn.Close(context.Background()) }) //nolint:errcheck // teardown
	if _, err := dbConn.Exec(ctx, `DELETE FROM update_state WHERE user_id = $1`, recipient.ID); err != nil {
		t.Fatalf("remove update state: %v", err)
	}

	stateEnc, err := api.GetStateForTest(s, recipient.ID)
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	state, ok := stateEnc.(*tg.UpdatesState)
	if !ok {
		t.Fatalf("get state result = %T, want *tg.UpdatesState", stateEnc)
	}
	if state.Pts != 0 || state.UnreadCount != 1 {
		t.Fatalf("getState state = %+v, want pts=0 unread=1", state)
	}

	peerEnc, err := api.GetPeerDialogsForTest(s, recipient.ID, &tg.MessagesGetPeerDialogsRequest{
		Peers: []tg.InputDialogPeerClass{
			&tg.InputDialogPeer{Peer: api.InputPeerUser(recipient.ID, sender.ID)},
		},
	})
	if err != nil {
		t.Fatalf("get peer dialogs: %v", err)
	}
	peerDialogs, ok := peerEnc.(*tg.MessagesPeerDialogs)
	if !ok {
		t.Fatalf("get peer dialogs result = %T, want *tg.MessagesPeerDialogs", peerEnc)
	}
	if peerDialogs.State.Pts != 0 || peerDialogs.State.UnreadCount != 1 {
		t.Fatalf("getPeerDialogs state = %+v, want pts=0 unread=1", peerDialogs.State)
	}

	differenceEnc, err = api.GetDifferenceForTest(s, recipient.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0})
	if err != nil {
		t.Fatalf("get difference without update state: %v", err)
	}
	if _, ok := differenceEnc.(*tg.UpdatesDifferenceEmpty); !ok {
		t.Fatalf("get difference without update state result = %T, want *tg.UpdatesDifferenceEmpty", differenceEnc)
	}
}

func TestMessageUpdateProtocolConformance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	a, err := s.CreateUser(ctx, "+15551290101")
	if err != nil {
		t.Fatalf("user A: %v", err)
	}
	b, err := s.CreateUser(ctx, "+15551290102")
	if err != nil {
		t.Fatalf("user B: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, a.ID, a.ID, "id seed", 90100, 0, 0); err != nil {
		t.Fatalf("seed A local id: %v", err)
	}

	send := func(fromID, toID int64, message string, randomID int64) (*tg.Updates, error) {
		enc, err := api.SendMessageForTest(s, fromID, &tg.MessagesSendMessageRequest{
			Peer: api.InputPeerUser(fromID, toID), Message: message, RandomID: randomID,
		})
		if err != nil {
			return nil, err
		}
		updates, ok := enc.(*tg.Updates)
		if !ok {
			return nil, fmt.Errorf("send result = %T, want *tg.Updates", enc)
		}
		return updates, nil
	}
	rpcA, err := send(a.ID, b.ID, "A to B", 90101)
	if err != nil {
		t.Fatalf("send A to B: %v", err)
	}
	rpcB, err := send(b.ID, a.ID, "B to A", 90102)
	if err != nil {
		t.Fatalf("send B to A: %v", err)
	}

	type protocolCase struct {
		name       string
		ownerID    int64
		fromPts    int
		message    string
		wantID     int
		wantOut    bool
		wantPeerID int64
		wantPts    int
		result     *tg.Updates
		userIDs    []int64
	}
	cases := []protocolCase{
		{name: "A sender RPC and event", ownerID: a.ID, fromPts: 1, message: "A to B", wantID: 2, wantOut: true, wantPeerID: b.ID, wantPts: 2, result: rpcA, userIDs: []int64{a.ID, b.ID}},
		{name: "B pushed incoming from A", ownerID: b.ID, fromPts: 0, message: "A to B", wantID: 1, wantPeerID: a.ID, wantPts: 1, userIDs: []int64{a.ID}},
		{name: "B sender RPC and event", ownerID: b.ID, fromPts: 1, message: "B to A", wantID: 2, wantOut: true, wantPeerID: a.ID, wantPts: 2, result: rpcB, userIDs: []int64{a.ID, b.ID}},
		{name: "A pushed incoming from B", ownerID: a.ID, fromPts: 2, message: "B to A", wantID: 3, wantPeerID: b.ID, wantPts: 3, userIDs: []int64{b.ID}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ups, users, state, err := api.BuildUpdatesForTest(s, tc.ownerID, tc.fromPts)
			if err != nil {
				t.Fatalf("build updates: %v", err)
			}
			if state.Pts < tc.wantPts {
				t.Fatalf("owner %d state pts = %d, want at least %d", tc.ownerID, state.Pts, tc.wantPts)
			}
			var got *tg.UpdateNewMessage
			for _, update := range ups {
				newMessage, ok := update.(*tg.UpdateNewMessage)
				if !ok {
					continue
				}
				message, ok := newMessage.Message.(*tg.Message)
				if ok && message.Message == tc.message {
					if got != nil {
						t.Fatalf("message %q appeared more than once in owner %d updates", tc.message, tc.ownerID)
					}
					got = newMessage
				}
			}
			if got == nil {
				t.Fatalf("message %q missing for owner %d", tc.message, tc.ownerID)
			}
			message, ok := got.Message.(*tg.Message)
			if !ok {
				t.Fatalf("owner %d message type = %T, want *tg.Message", tc.ownerID, got.Message)
			}
			if message.ID != tc.wantID || message.Out != tc.wantOut || got.Pts != tc.wantPts || got.PtsCount != 1 {
				t.Fatalf("owner %d update = {id:%d out:%v pts:%d count:%d}, want {id:%d out:%v pts:%d count:1}", tc.ownerID, message.ID, message.Out, got.Pts, got.PtsCount, tc.wantID, tc.wantOut, tc.wantPts)
			}
			peer, ok := message.PeerID.(*tg.PeerUser)
			if !ok || peer.UserID != tc.wantPeerID {
				t.Fatalf("owner %d peer_id = %+v, want sender/peer %d", tc.ownerID, message.PeerID, tc.wantPeerID)
			}
			if tc.result != nil {
				count := 0
				for _, update := range tc.result.Updates {
					if newMessage, ok := update.(*tg.UpdateNewMessage); ok {
						if rpcMessage, ok := newMessage.Message.(*tg.Message); ok && rpcMessage.Message == tc.message && rpcMessage.Out {
							count++
							if rpcMessage.ID != message.ID || newMessage.Pts != got.Pts || newMessage.PtsCount != got.PtsCount {
								t.Fatalf("RPC result message differs from durable event: rpc=%+v/%d/%d event=%+v/%d/%d", rpcMessage, newMessage.Pts, newMessage.PtsCount, message, got.Pts, got.PtsCount)
							}
						}
					}
				}
				if count != 1 {
					t.Fatalf("RPC result contains %d copies of %q, want 1", count, tc.message)
				}
			}
			gotUsers := make(map[int64]*tg.User, len(users))
			for _, userClass := range users {
				user, ok := userClass.(*tg.User)
				if !ok {
					t.Fatalf("user type = %T", userClass)
				}
				gotUsers[user.ID] = user
			}
			for _, userID := range tc.userIDs {
				user, ok := gotUsers[userID]
				if !ok {
					t.Fatalf("owner %d updates omitted required user %d", tc.ownerID, userID)
				}
				if user.AccessHash != api.DeriveUserHash(tc.ownerID, userID) {
					t.Fatalf("owner %d user %d access hash = %d", tc.ownerID, userID, user.AccessHash)
				}
				if user.Self != (userID == tc.ownerID) {
					t.Fatalf("owner %d user %d self = %v", tc.ownerID, userID, user.Self)
				}
				if user.ID != tc.ownerID && user.Phone != "" {
					t.Fatalf("owner %d update leaked peer %d phone %q", tc.ownerID, userID, user.Phone)
				}
			}
		})
	}

	for _, owner := range []struct {
		id       int64
		wantHead int
	}{
		{id: a.ID, wantHead: 3},
		{id: b.ID, wantHead: 2},
	} {
		ups, _, state, err := api.BuildUpdatesForTest(s, owner.id, 0)
		if err != nil {
			t.Fatalf("owner %d contiguous updates: %v", owner.id, err)
		}
		pts := make([]int, 0, len(ups))
		for _, update := range ups {
			newMessage, ok := update.(*tg.UpdateNewMessage)
			if !ok {
				continue
			}
			if newMessage.PtsCount != 1 {
				t.Fatalf("owner %d pts_count = %d, want 1", owner.id, newMessage.PtsCount)
			}
			pts = append(pts, newMessage.Pts)
		}
		want := make([]int, owner.wantHead)
		for i := range want {
			want[i] = i + 1
		}
		if !slices.Equal(pts, want) || state.Pts != owner.wantHead {
			t.Fatalf("owner %d pts = %v with head %d, want %v", owner.id, pts, state.Pts, want)
		}
	}
}

func TestInputPeer(t *testing.T) {
	t.Parallel()
	pt, id, err := api.InputPeer(&tg.InputPeerChat{ChatID: 3}, 0)
	if err != nil || pt != store.PeerTypeChat || id != 3 {
		t.Fatalf("inputPeer(chat 3) = (%d, %d, %v), want (chat, 3, nil)", pt, id, err)
	}
	pt, id, err = api.InputPeer(&tg.InputPeerUser{UserID: 5, AccessHash: api.DeriveUserHash(5, 5)}, 5)
	if err != nil || pt != store.PeerTypeUser || id != 5 {
		t.Fatalf("inputPeer(user 5) = (%d, %d, %v), want (user, 5, nil)", pt, id, err)
	}
	pt, id, err = api.InputPeer(&tg.InputPeerSelf{}, 5)
	if err != nil || pt != store.PeerTypeUser || id != 5 {
		t.Fatalf("inputPeer(self) = (%d, %d, %v), want (user, 5, nil)", pt, id, err)
	}
	for _, p := range []tg.InputPeerClass{
		&tg.InputPeerUser{UserID: 5, AccessHash: 4},
		&tg.InputPeerChat{ChatID: 0},
		&tg.InputPeerEmpty{},
		&tg.InputPeerSelf{},
	} {
		if _, _, err := api.InputPeer(p, 0); err == nil {
			t.Fatalf("inputPeer(%T %+v) = nil error, want PEER_ID_INVALID", p, p)
		}
	}
}

func TestInputUserID(t *testing.T) {
	t.Parallel()
	if id, err := api.InputUserID(&tg.InputUserSelf{}, 5); err != nil || id != 5 {
		t.Fatalf("inputUserID(self, 5) = (%d, %v), want (5, nil)", id, err)
	}
	if id, err := api.InputUserID(api.InputUser(5, 9), 5); err != nil || id != 9 {
		t.Fatalf("inputUserID(user 9) = (%d, %v), want (9, nil)", id, err)
	}
	for _, u := range []tg.InputUserClass{
		&tg.InputUser{UserID: 9, AccessHash: 8},
		&tg.InputUserEmpty{},
	} {
		if _, err := api.InputUserID(u, 5); err == nil {
			t.Fatalf("inputUserID(%T %+v) = nil error, want PEER_ID_INVALID", u, u)
		}
	}
}

func TestMessageToTL(t *testing.T) {
	t.Parallel()

	chatMsg := api.MessageToTL(store.Message{
		LocalID: 4, PeerType: store.PeerTypeChat, PeerID: 3, FromID: 5, Text: "hi",
	}, nil)
	m, ok := chatMsg.(*tg.Message)
	if !ok {
		t.Fatalf("chat message type = %T, want *tg.Message", chatMsg)
	}
	peer, ok := m.PeerID.(*tg.PeerChat)
	if !ok || peer.ChatID != 3 {
		t.Fatalf("chat message peer = %+v, want PeerChat 3", m.PeerID)
	}
	if from, ok := m.FromID.(*tg.PeerUser); !ok || from.UserID != 5 {
		t.Fatalf("chat message from = %+v, want PeerUser 5", m.FromID)
	}

	svc := api.MessageToTL(store.Message{
		LocalID: 6, PeerType: store.PeerTypeChat, PeerID: 3, FromID: 5,
		Action: store.ChatActionDeleteUser, ActionUserID: 12,
	}, nil)
	ms, ok := svc.(*tg.MessageService)
	if !ok {
		t.Fatalf("service message type = %T, want *tg.MessageService", svc)
	}
	del, ok := ms.Action.(*tg.MessageActionChatDeleteUser)
	if !ok || del.UserID != 12 {
		t.Fatalf("action = %+v, want MessageActionChatDeleteUser 12", ms.Action)
	}

	add := api.MessageToTL(store.Message{
		PeerType: store.PeerTypeChat, PeerID: 3, Action: store.ChatActionAddUser, ActionUserID: 9,
	}, nil)
	ams, ok := add.(*tg.MessageService)
	if !ok {
		t.Fatalf("add message type = %T, want *tg.MessageService", add)
	}
	au, ok := ams.Action.(*tg.MessageActionChatAddUser)
	if !ok || len(au.Users) != 1 || au.Users[0] != 9 {
		t.Fatalf("action = %+v, want MessageActionChatAddUser [9]", ams.Action)
	}

	create := api.MessageToTL(store.Message{
		PeerType: store.PeerTypeChat, PeerID: 3, Text: "team", Action: store.ChatActionCreate,
	}, []int64{5, 9, 12})
	cms, ok := create.(*tg.MessageService)
	if !ok {
		t.Fatalf("create message type = %T, want *tg.MessageService", create)
	}
	cr, ok := cms.Action.(*tg.MessageActionChatCreate)
	if !ok || cr.Title != "team" || len(cr.Users) != 3 {
		t.Fatalf("action = %+v, want MessageActionChatCreate team [5 9 12]", cms.Action)
	}

	// A 1:1 row is unchanged from before chats existed.
	plain := api.MessageToTL(store.Message{
		LocalID: 1, PeerType: store.PeerTypeUser, PeerID: 5, FromID: 5, Text: "hi",
	}, nil)
	pm, ok := plain.(*tg.Message)
	if !ok {
		t.Fatalf("plain message type = %T, want *tg.Message", plain)
	}
	if pu, ok := pm.PeerID.(*tg.PeerUser); !ok || pu.UserID != 5 {
		t.Fatalf("plain peer = %+v, want PeerUser 5", pm.PeerID)
	}
}

func TestChatToTLCreator(t *testing.T) {
	t.Parallel()
	c := store.Chat{ID: 3, Title: "team", CreatorID: 5, Version: 2, Date: time.Unix(1000, 0)}
	if got := api.ChatToTL(c, 3, 5); !got.Creator || got.ParticipantsCount != 3 || got.Version != 2 || got.Title != "team" {
		t.Fatalf("chatToTL for creator = %+v", got)
	}
	if got := api.ChatToTL(c, 3, 9); got.Creator {
		t.Fatalf("chatToTL for non-creator has Creator set: %+v", got)
	}
}

func TestChannelToTL(t *testing.T) {
	t.Parallel()
	c := store.Channel{ID: 4, Title: "news", CreatorID: 5, Date: time.Unix(1000, 0)}
	viewerID := int64(7)

	forbidden, ok := api.ChannelToTL(c, store.ChannelMember{}, false, viewerID).(*tg.ChannelForbidden)
	if !ok {
		t.Fatalf("channelToTL for non-member = %T, want *tg.ChannelForbidden", forbidden)
	}
	if forbidden.Title != "" || forbidden.ID != 4 {
		t.Fatalf("channelToTL for non-member = %+v, want id 4, empty title", forbidden)
	}
	if forbidden.AccessHash != api.DeriveChannelHash(viewerID, 4) {
		t.Fatalf("channelToTL for non-member access_hash = %d, want derived hash for viewer %d, channel %d", forbidden.AccessHash, viewerID, 4)
	}

	got, ok := api.ChannelToTL(c, store.ChannelMember{UserID: 5, Role: 2}, true, viewerID).(*tg.Channel)
	if !ok {
		t.Fatalf("channelToTL for member = %T, want *tg.Channel", got)
	}
	if !got.Broadcast || got.Megagroup || !got.Creator || got.Left {
		t.Fatalf("channelToTL for creator of a broadcast = %+v", got)
	}
	if got.Title != "news" || got.Date != 1000 {
		t.Fatalf("channelToTL for member = %+v, want news/date 1000", got)
	}
	if got.AccessHash != api.DeriveChannelHash(viewerID, 4) {
		t.Fatalf("channelToTL for member access_hash = %d, want derived hash for viewer %d, channel %d", got.AccessHash, viewerID, 4)
	}

	// Cross-viewer: hash for viewer 7 must differ from hash for viewer 9.
	got2, ok := api.ChannelToTL(c, store.ChannelMember{UserID: 5, Role: 2}, true, 9).(*tg.Channel)
	if !ok {
		t.Fatalf("channelToTL for viewer 9 = %T, want *tg.Channel", got2)
	}
	if got.AccessHash == got2.AccessHash {
		t.Error("different viewers returned same channel access_hash")
	}

	c.Megagroup = true
	got, ok = api.ChannelToTL(c, store.ChannelMember{UserID: 9, Role: 0}, true, viewerID).(*tg.Channel)
	if !ok {
		t.Fatalf("channelToTL for megagroup member = %T, want *tg.Channel", got)
	}
	if got.Broadcast || !got.Megagroup || got.Creator {
		t.Fatalf("channelToTL for plain member of a megagroup = %+v", got)
	}
}

func TestLoadChannelsNonMemberForbidden(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	creator, err := s.CreateUser(ctx, "+15551950001")
	if err != nil {
		t.Fatalf("creator: %v", err)
	}
	outsider, err := s.CreateUser(ctx, "+15551950002")
	if err != nil {
		t.Fatalf("outsider: %v", err)
	}
	ch, err := s.CreateChannel(ctx, creator.ID, "news", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}

	// A missing id is skipped, exactly as loadChats skips a missing chat.
	got, err := api.LoadChannelsForTest(s, []int64{ch.ID, ch.ID + 100000}, creator.ID)
	if err != nil {
		t.Fatalf("load channels: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("load channels for creator = %d entries, want 1", len(got))
	}
	if c, ok := got[0].(*tg.Channel); !ok || c.Title != "news" {
		t.Fatalf("load channels for creator = %#v, want *tg.Channel news", got[0])
	}

	got, err = api.LoadChannelsForTest(s, []int64{ch.ID}, outsider.ID)
	if err != nil {
		t.Fatalf("load channels outsider: %v", err)
	}
	if c, ok := got[0].(*tg.ChannelForbidden); !ok || c.Title != "" {
		t.Fatalf("load channels for outsider = %#v, want *tg.ChannelForbidden with empty title", got[0])
	}
}

// chatFixture creates a chat with members participants, owned by the first of
// members+1 fresh users: the trailing user is a non-participant. It returns the
// store, the users and the chat.
func chatFixture(t *testing.T, phonePrefix string, members int) (*store.Store, []store.User, store.Chat) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, pgtest.DSN(t), pgtest.EncKey(), store.WithBlobStore(testBlobs(t)))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	users := make([]store.User, members+1)
	for i := range users {
		u, err := s.CreateUser(ctx, fmt.Sprintf("%s%03d", phonePrefix, i))
		if err != nil {
			t.Fatalf("user %d: %v", i, err)
		}
		users[i] = u
	}
	invited := make([]int64, members-1)
	for i := range invited {
		invited[i] = users[i+1].ID
	}
	chat, err := s.CreateChat(ctx, users[0].ID, "team", invited)
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	return s, users, chat
}

func TestBuildUpdatesChatMessage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, users, chat := chatFixture(t, "+1555131", 2)

	if _, _, _, err := s.SendChatMessage(ctx, store.FanOut{
		ChatID: chat.ID, FromID: users[0].ID, Text: "hi", RandomID: 11,
	}); err != nil {
		t.Fatalf("send chat message: %v", err)
	}

	ups, _, chats, err := api.BuildUpdatesChatsForTest(s, users[1].ID, 0)
	if err != nil {
		t.Fatalf("build updates: %v", err)
	}
	if len(ups) != 1 {
		t.Fatalf("updates = %d, want 1", len(ups))
	}
	nm, ok := ups[0].(*tg.UpdateNewMessage)
	if !ok {
		t.Fatalf("update type = %T, want *tg.UpdateNewMessage", ups[0])
	}
	msg, ok := nm.Message.(*tg.Message)
	if !ok {
		t.Fatalf("message type = %T, want *tg.Message", nm.Message)
	}
	peer, ok := msg.PeerID.(*tg.PeerChat)
	if !ok || peer.ChatID != chat.ID {
		t.Fatalf("peer = %+v, want PeerChat %d", msg.PeerID, chat.ID)
	}
	// The service message announcing a third member's arrival hydrates as a
	// MessageService, not a Message.
	if _, _, _, err := s.SendChatMessage(ctx, store.FanOut{
		ChatID: chat.ID, FromID: users[0].ID, Action: store.ChatActionAddUser,
		ActionUserID: users[2].ID, Extra: []int64{users[2].ID},
	}); err != nil {
		t.Fatalf("send add-user service message: %v", err)
	}
	svcUps, svcUsers, _, err := api.BuildUpdatesChatsForTest(s, users[1].ID, 1)
	if err != nil {
		t.Fatalf("build updates service: %v", err)
	}
	if len(svcUps) != 1 {
		t.Fatalf("service updates = %d, want 1", len(svcUps))
	}
	svcNM, ok := svcUps[0].(*tg.UpdateNewMessage)
	if !ok {
		t.Fatalf("service update type = %T, want *tg.UpdateNewMessage", svcUps[0])
	}
	ms, ok := svcNM.Message.(*tg.MessageService)
	if !ok {
		t.Fatalf("service message type = %T, want *tg.MessageService", svcNM.Message)
	}
	au, ok := ms.Action.(*tg.MessageActionChatAddUser)
	if !ok || len(au.Users) != 1 || au.Users[0] != users[2].ID {
		t.Fatalf("action = %+v, want MessageActionChatAddUser [%d]", ms.Action, users[2].ID)
	}
	// The added user is named by the action, so the batch must carry them: a
	// client with only the sender renders the add as an unknown user. The viewer
	// shares no live edge with the just-added user, so the gate degrades them to
	// userEmpty — the id is still present, which is what the client needs.
	if !hasUserOrEmpty(svcUsers, users[2].ID) {
		t.Fatalf("batch users = %v, want the added user %d", userIDs(svcUsers), users[2].ID)
	}

	if len(chats) != 1 {
		t.Fatalf("chats = %d, want 1", len(chats))
	}
	c, ok := chats[0].(*tg.Chat)
	if !ok || c.ID != chat.ID || c.Title != "team" || c.ParticipantsCount != 2 {
		t.Fatalf("chat = %+v, want id %d title team participants 2", chats[0], chat.ID)
	}
}

func TestGetDifferenceDegradesRemovedChatMate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	users := []store.User{
		mustUser(t, s, "+15551340001"),
		mustUser(t, s, "+15551340002"),
		mustUser(t, s, "+15551340003"),
	}
	chat, err := s.CreateChat(ctx, users[0].ID, "team", []int64{users[1].ID, users[2].ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	viewer, removed := users[1], users[2]
	before, err := s.State(ctx, viewer.ID)
	if err != nil {
		t.Fatalf("state before removal: %v", err)
	}
	if _, _, _, err := s.RemoveChatUser(ctx, chat.ID, removed.ID, users[0].ID); err != nil {
		t.Fatalf("remove chat user: %v", err)
	}
	channelExec(t, ctx, dsn, "UPDATE users SET deleted_at = now() WHERE id = $1", removed.ID)

	enc, err := api.GetDifferenceForTest(s, viewer.ID, &tg.UpdatesGetDifferenceRequest{Pts: before.Pts})
	if err != nil {
		t.Fatalf("get difference: %v", err)
	}
	diff, ok := enc.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("difference = %T, want *tg.UpdatesDifference", enc)
	}
	if len(diff.NewMessages) != 1 {
		t.Fatalf("difference messages = %d, want one removal message", len(diff.NewMessages))
	}
	var gotRemoved tg.UserClass
	for _, user := range diff.Users {
		switch got := user.(type) {
		case *tg.User:
			if got.ID == removed.ID {
				gotRemoved = got
			}
		case *tg.UserEmpty:
			if got.ID == removed.ID {
				gotRemoved = got
			}
		}
	}
	if _, ok := gotRemoved.(*tg.UserEmpty); !ok {
		t.Fatalf("removed chat mate = %T/%v, want userEmpty %d", gotRemoved, gotRemoved, removed.ID)
	}
	assertEncodes(t, enc)
}

// A chat the viewer is not a member of must come back as chatForbidden: their
// retained message copies outlive membership, so loadChats is the gate that
// stops title/version/participant count leaking after removal.
func TestLoadChatsNonMemberForbidden(t *testing.T) {
	t.Parallel()
	s, users, chat := chatFixture(t, "+1555132", 2)

	member, err := api.LoadChatsForTest(s, []int64{chat.ID}, users[1].ID)
	if err != nil {
		t.Fatalf("load chats member: %v", err)
	}
	if len(member) != 1 {
		t.Fatalf("member chats = %d, want 1", len(member))
	}
	if _, ok := member[0].(*tg.Chat); !ok {
		t.Fatalf("member chat type = %T, want *tg.Chat", member[0])
	}

	outsider, err := api.LoadChatsForTest(s, []int64{chat.ID}, users[2].ID)
	if err != nil {
		t.Fatalf("load chats outsider: %v", err)
	}
	if len(outsider) != 1 {
		t.Fatalf("outsider chats = %d, want 1", len(outsider))
	}
	f, ok := outsider[0].(*tg.ChatForbidden)
	if !ok {
		t.Fatalf("outsider chat type = %T, want *tg.ChatForbidden", outsider[0])
	}
	if f.ID != chat.ID || f.Title != "" {
		t.Fatalf("forbidden chat = %+v, want id %d empty title", f, chat.ID)
	}

	// A rename by the creator must not reach the outsider: the live title
	// is a writable channel into an account that is no longer in the chat.
	if _, _, _, err := s.SetChatTitle(context.Background(), chat.ID, users[0].ID, "renamed"); err != nil {
		t.Fatalf("set chat title: %v", err)
	}
	after, err := api.LoadChatsForTest(s, []int64{chat.ID}, users[2].ID)
	if err != nil {
		t.Fatalf("load chats outsider after rename: %v", err)
	}
	if len(after) != 1 {
		t.Fatalf("outsider chats after rename = %d, want 1", len(after))
	}
	f2, ok := after[0].(*tg.ChatForbidden)
	if !ok {
		t.Fatalf("outsider chat type after rename = %T, want *tg.ChatForbidden", after[0])
	}
	if f2.ID != chat.ID || f2.Title != "" {
		t.Fatalf("forbidden chat after rename = %+v, want id %d empty title", f2, chat.ID)
	}
}

// A create service message replayed by someone who is not in the chat must not
// name the chat's current members: MessageActionChatCreate.Users is the same
// disclosure loadChats gates, reached through the message instead of the chat.
func TestBuildUpdatesCreateActionHidesMembersFromNonMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, users, chat := chatFixture(t, "+1555133", 3)

	// Extra delivers a copy to a user who is not a participant, which is how a
	// removed member keeps their retained copy of an event.
	if _, _, _, err := s.SendChatMessage(ctx, store.FanOut{
		ChatID: chat.ID, FromID: users[0].ID, Text: "team",
		Action: store.ChatActionCreate, Extra: []int64{users[3].ID},
	}); err != nil {
		t.Fatalf("send create service message: %v", err)
	}

	createUsers := func(viewerID int64) (action []int64, batch []int64) {
		t.Helper()
		ups, batchUsers, _, err := api.BuildUpdatesChatsForTest(s, viewerID, 0)
		if err != nil {
			t.Fatalf("build updates for %d: %v", viewerID, err)
		}
		if len(ups) != 1 {
			t.Fatalf("updates for %d = %d, want 1", viewerID, len(ups))
		}
		nm, ok := ups[0].(*tg.UpdateNewMessage)
		if !ok {
			t.Fatalf("update type = %T, want *tg.UpdateNewMessage", ups[0])
		}
		ms, ok := nm.Message.(*tg.MessageService)
		if !ok {
			t.Fatalf("message type = %T, want *tg.MessageService", nm.Message)
		}
		cr, ok := ms.Action.(*tg.MessageActionChatCreate)
		if !ok {
			t.Fatalf("action = %T, want *tg.MessageActionChatCreate", ms.Action)
		}
		return cr.Users, userIDs(batchUsers)
	}

	got, batch := createUsers(users[1].ID)
	if len(got) != 3 {
		t.Fatalf("member sees users %v, want all three participants", got)
	}
	// The action names them, so the batch must resolve them. users[2] is neither
	// the sender nor the viewer, so it reaches the batch only through the action's
	// user list: it is what makes this assertion discriminate.
	for _, id := range got {
		if !slices.Contains(batch, id) {
			t.Fatalf("batch users %v miss participant %d named by the action", batch, id)
		}
	}
	got, batch = createUsers(users[3].ID)
	if len(got) != 0 {
		t.Fatalf("non-member sees users %v, want none", got)
	}
	// Nor may a participant reach them through the batch's user list. The sender
	// is named by from_id and is not what the gate withholds; the others are.
	for _, id := range []int64{users[1].ID, users[2].ID} {
		if slices.Contains(batch, id) {
			t.Fatalf("non-member batch users %v disclose participant %d", batch, id)
		}
	}
}

// userIDs lists the ids of a batch's hydrated users.
func userIDs(us []tg.UserClass) []int64 {
	out := make([]int64, 0, len(us))
	for _, uc := range us {
		if u, ok := uc.(*tg.User); ok {
			out = append(out, u.ID)
		}
	}
	return out
}

func hasUser(us []tg.UserClass, id int64) bool {
	return slices.Contains(userIDs(us), id)
}

// hasUserOrEmpty reports whether us carries id as either a full user or a
// degraded userEmpty, which the loadUsers gate emits for an id the viewer is
// not entitled to see live.
func hasUserOrEmpty(us []tg.UserClass, id int64) bool {
	for _, uc := range us {
		switch u := uc.(type) {
		case *tg.User:
			if u.ID == id {
				return true
			}
		case *tg.UserEmpty:
			if u.ID == id {
				return true
			}
		}
	}
	return false
}

func TestGetDifferenceRendersSameMediaAsHistory(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	u1, u2 := mediaUsers(t, s, "+15551295001", "+15551295002")
	mediaMessage(t, s, u1, u2, "here", true)

	enc, err := api.GetDifferenceForTest(s, u2.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0})
	if err != nil {
		t.Fatalf("get difference: %v", err)
	}
	diff, ok := enc.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("difference type = %T, want *tg.UpdatesDifference", enc)
	}
	if len(diff.NewMessages) != 1 {
		t.Fatalf("new messages = %d, want 1", len(diff.NewMessages))
	}
	pulled, ok := diff.NewMessages[0].(*tg.Message)
	if !ok {
		t.Fatalf("message type = %T, want *tg.Message", diff.NewMessages[0])
	}

	msgs := historyMessages(t, s, u2, u1)
	if len(msgs) != 1 {
		t.Fatalf("history = %d messages, want 1", len(msgs))
	}
	read, ok := msgs[0].(*tg.Message)
	if !ok {
		t.Fatalf("history message type = %T, want *tg.Message", msgs[0])
	}

	// The pull path and the read path must agree on the media they serve.
	if diffDoc, readDoc := mediaDocument(t, pulled), mediaDocument(t, read); !reflect.DeepEqual(diffDoc, readDoc) {
		t.Fatalf("getDifference document = %+v, getHistory document = %+v", diffDoc, readDoc)
	}
}

func TestUserStatusToTL(t *testing.T) {
	t.Parallel()
	now := time.Now()

	// Online user → UserStatusOnline.
	got := api.UserStatusToTL(store.User{IsOnline: true}, false)
	if _, ok := got.(*tg.UserStatusOnline); !ok {
		t.Fatalf("IsOnline=true → %T, want *tg.UserStatusOnline", got)
	}

	// Offline with last-seen → UserStatusOffline with correct timestamp.
	got = api.UserStatusToTL(store.User{IsOnline: false, LastSeenAt: &now}, false)
	off, ok := got.(*tg.UserStatusOffline)
	if !ok {
		t.Fatalf("IsOnline=false LastSeenAt=<time> → %T, want *tg.UserStatusOffline", got)
	}
	if off.WasOnline != int(now.Unix()) {
		t.Fatalf("WasOnline = %d, want %d", off.WasOnline, int(now.Unix()))
	}

	// Offline with nil last-seen → UserStatusEmpty.
	got = api.UserStatusToTL(store.User{IsOnline: false, LastSeenAt: nil}, false)
	if _, ok := got.(*tg.UserStatusEmpty); !ok {
		t.Fatalf("IsOnline=false LastSeenAt=nil → %T, want *tg.UserStatusEmpty", got)
	}

	// Self → UserStatusRecently regardless of online state.
	got = api.UserStatusToTL(store.User{IsOnline: true, LastSeenAt: &now}, true)
	if _, ok := got.(*tg.UserStatusRecently); !ok {
		t.Fatalf("self=true → %T, want *tg.UserStatusRecently", got)
	}
	got = api.UserStatusToTL(store.User{IsOnline: false, LastSeenAt: nil}, true)
	if _, ok := got.(*tg.UserStatusRecently); !ok {
		t.Fatalf("self=true IsOnline=false → %T, want *tg.UserStatusRecently", got)
	}
}

func TestUserToTLStatusField(t *testing.T) {
	t.Parallel()
	now := time.Now()

	online := api.UserToTL(store.User{ID: 1, IsOnline: true}, 2, false)
	if _, ok := online.Status.(*tg.UserStatusOnline); !ok {
		t.Fatalf("online user status = %T, want *tg.UserStatusOnline", online.Status)
	}

	offline := api.UserToTL(store.User{ID: 1, IsOnline: false, LastSeenAt: &now}, 2, false)
	if _, ok := offline.Status.(*tg.UserStatusOffline); !ok {
		t.Fatalf("offline user status = %T, want *tg.UserStatusOffline", offline.Status)
	}

	never := api.UserToTL(store.User{ID: 1, IsOnline: false, LastSeenAt: nil}, 2, false)
	if _, ok := never.Status.(*tg.UserStatusEmpty); !ok {
		t.Fatalf("never-seen user status = %T, want *tg.UserStatusEmpty", never.Status)
	}

	self := api.UserToTL(store.User{ID: 2, IsOnline: true, LastSeenAt: &now}, 2, true)
	if _, ok := self.Status.(*tg.UserStatusRecently); !ok {
		t.Fatalf("self user status = %T, want *tg.UserStatusRecently", self.Status)
	}
}

func TestDocumentToTLFileReferenceIsTheFileID(t *testing.T) {
	t.Parallel()

	d := api.DocumentToTL(2, store.File{ID: 0x0102030405060708, AccessHash: 7, MimeType: "text/plain", Size: 11})
	if len(d.FileReference) != 8 {
		t.Fatalf("file reference = %d bytes, want 8", len(d.FileReference))
	}
	if got := int64(binary.BigEndian.Uint64(d.FileReference)); got != d.ID { //nolint:gosec // G115: opaque 64-bit id, sign irrelevant
		t.Fatalf("file reference decodes to %d, want %d", got, d.ID)
	}
	if d.DCID != 2 {
		t.Fatalf("dc id = %d, want 2", d.DCID)
	}
	// A file with no name carries no attribute rather than an empty one.
	if len(d.Attributes) != 0 {
		t.Fatalf("attributes = %d, want 0 for an unnamed file", len(d.Attributes))
	}
}

// A send and an edit of the same row put two events in one batch naming one
// local id. batchMessages loads that row once and both updates must still carry
// the media, so the dedup cannot drop the second event's row.
func TestGetDifferenceRendersMediaOnEditOfTheSameRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	u1, u2 := mediaUsers(t, s, "+15551295003", "+15551295004")
	sent, f := mediaMessage(t, s, u1, u2, "here", true)

	if _, _, err := s.EditMessage(ctx, u1.ID, sent.LocalID, "there"); err != nil {
		t.Fatalf("edit: %v", err)
	}

	enc, err := api.GetDifferenceForTest(s, u1.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0})
	if err != nil {
		t.Fatalf("get difference: %v", err)
	}
	diff, ok := enc.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("difference type = %T, want *tg.UpdatesDifference", enc)
	}
	if len(diff.NewMessages) != 1 {
		t.Fatalf("new messages = %d, want 1", len(diff.NewMessages))
	}
	newMsg, ok := diff.NewMessages[0].(*tg.Message)
	if !ok {
		t.Fatalf("new message type = %T, want *tg.Message", diff.NewMessages[0])
	}
	if doc := mediaDocument(t, newMsg); doc.ID != f.ID {
		t.Fatalf("new message document = %d, want %d", doc.ID, f.ID)
	}

	var edits int
	for _, u := range diff.OtherUpdates {
		up, ok := u.(*tg.UpdateEditMessage)
		if !ok {
			continue
		}
		edits++
		edited, ok := up.Message.(*tg.Message)
		if !ok {
			t.Fatalf("edited message type = %T, want *tg.Message", up.Message)
		}
		if edited.Message != "there" {
			t.Fatalf("edited text = %q, want %q", edited.Message, "there")
		}
		if doc := mediaDocument(t, edited); doc.ID != f.ID {
			t.Fatalf("edited message document = %d, want %d", doc.ID, f.ID)
		}
	}
	if edits != 1 {
		t.Fatalf("edit updates = %d, want 1", edits)
	}
}

// TestGetDifferenceQtsGapFilling checks that missed encrypted messages are
// returned in NewEncryptedMessages when the client's qts lags behind.
func TestGetDifferenceQtsGapFilling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	alice, err := s.CreateUser(ctx, "+15551299001")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := s.CreateUser(ctx, "+15551299002")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, alice.ID); err != nil {
		t.Fatalf("ensure alice state: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, bob.ID); err != nil {
		t.Fatalf("ensure bob state: %v", err)
	}

	chat, _, err := s.CreateSecretChatRequest(ctx, alice.ID, bob.ID, []byte("ga"), []byte("hash"), 1, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if _, err := s.AcceptSecretChat(ctx, chat.ID, bob.ID, []byte("gb"), 0); err != nil {
		t.Fatalf("accept chat: %v", err)
	}

	// Pre-send qts for bob is 0; alice sends one message.
	preSendQts := 0
	_, _, err = s.SendEncryptedMessage(ctx, store.EncryptedSend{
		SenderID:    alice.ID,
		RecipientID: bob.ID,
		ChatID:      chat.ID,
		RandomID:    42,
		Data:        []byte("secret"),
	})
	if err != nil {
		t.Fatalf("send encrypted: %v", err)
	}

	// AC1: bob calls getDifference with pre-send qts; expects message in NewEncryptedMessages.
	enc, err := api.GetDifferenceForTest(s, bob.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0, Qts: preSendQts})
	if err != nil {
		t.Fatalf("get difference: %v", err)
	}
	diff, ok := enc.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("type = %T, want *tg.UpdatesDifference", enc)
	}
	if len(diff.NewEncryptedMessages) != 1 {
		t.Fatalf("new encrypted messages = %d, want 1", len(diff.NewEncryptedMessages))
	}
	msg, ok := diff.NewEncryptedMessages[0].(*tg.EncryptedMessage)
	if !ok {
		t.Fatalf("encrypted message type = %T, want *tg.EncryptedMessage", diff.NewEncryptedMessages[0])
	}
	if msg.RandomID != 42 {
		t.Fatalf("random_id = %d, want 42", msg.RandomID)
	}
	if diff.State.Qts != 1 {
		t.Fatalf("state.qts = %d, want 1", diff.State.Qts)
	}
	// AC5: no secret chat messages in new_messages.
	if len(diff.NewMessages) != 0 {
		t.Fatalf("new_messages = %d, want 0", len(diff.NewMessages))
	}

	// AC2: bob already caught up (req.Qts == state.Qts) — no encrypted messages.
	enc, err = api.GetDifferenceForTest(s, bob.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0, Qts: 1})
	if err != nil {
		t.Fatalf("get difference caught up: %v", err)
	}
	switch v := enc.(type) {
	case *tg.UpdatesDifferenceEmpty:
		// expected — no pts events either
	case *tg.UpdatesDifference:
		if len(v.NewEncryptedMessages) != 0 {
			t.Fatalf("caught-up: NewEncryptedMessages = %d, want 0", len(v.NewEncryptedMessages))
		}
	default:
		t.Fatalf("caught-up type = %T", enc)
	}

	// AC3: bob ahead (req.Qts > state.Qts) — no encrypted messages; use a
	// future date so secret_chats query returns nothing, giving differenceEmpty.
	futureDate := int(time.Now().Add(time.Hour).Unix())
	enc, err = api.GetDifferenceForTest(s, bob.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0, Qts: 999, Date: futureDate})
	if err != nil {
		t.Fatalf("get difference ahead: %v", err)
	}
	if _, ok := enc.(*tg.UpdatesDifferenceEmpty); !ok {
		t.Fatalf("ahead type = %T, want *tg.UpdatesDifferenceEmpty", enc)
	}

	// AC4: differenceSlice when the gap exceeds maxDiffEvents (500).
	// Use fresh users so their qts starts at 0.
	carol, err := s.CreateUser(ctx, "+15551299003")
	if err != nil {
		t.Fatalf("create carol: %v", err)
	}
	dave, err := s.CreateUser(ctx, "+15551299004")
	if err != nil {
		t.Fatalf("create dave: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, carol.ID); err != nil {
		t.Fatalf("ensure carol state: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, dave.ID); err != nil {
		t.Fatalf("ensure dave state: %v", err)
	}
	chat2, _, err := s.CreateSecretChatRequest(ctx, carol.ID, dave.ID, []byte("ga2"), []byte("hash2"), 2, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create chat2: %v", err)
	}
	if _, err := s.AcceptSecretChat(ctx, chat2.ID, dave.ID, []byte("gb2"), 0); err != nil {
		t.Fatalf("accept chat2: %v", err)
	}

	// Seed 501 events so the window is truncated at 500.
	const overCap = 501
	for i := range overCap {
		_, _, err = s.SendEncryptedMessage(ctx, store.EncryptedSend{
			SenderID:    carol.ID,
			RecipientID: dave.ID,
			ChatID:      chat2.ID,
			RandomID:    int64(1000 + i),
			Data:        []byte("x"),
		})
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	// dave's state.Qts is now 501; call with Qts=0 to span the full gap.
	enc, err = api.GetDifferenceForTest(s, dave.ID, &tg.UpdatesGetDifferenceRequest{Pts: 0, Qts: 0, Date: futureDate})
	if err != nil {
		t.Fatalf("get difference slice: %v", err)
	}
	slice, ok := enc.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("AC4 type = %T, want *tg.UpdatesDifferenceSlice", enc)
	}
	if len(slice.NewEncryptedMessages) != 500 {
		t.Fatalf("AC4 encrypted messages = %d, want 500", len(slice.NewEncryptedMessages))
	}
	// IntermediateState.Qts must be the 500th event's qts (500), not state.Qts (501).
	if slice.IntermediateState.Qts != 500 {
		t.Fatalf("AC4 IntermediateState.Qts = %d, want 500", slice.IntermediateState.Qts)
	}
}

func TestDialogPinRefreshSurvivesDifferenceUpdateCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	owner, err := s.CreateUser(ctx, "+15551299111")
	if err != nil {
		t.Fatalf("create pin owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299112")
	if err != nil {
		t.Fatalf("create pin peer: %v", err)
	}
	initiator, err := s.CreateUser(ctx, "+15551299113")
	if err != nil {
		t.Fatalf("create secret chat initiator: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, owner.ID, peer.ID, "existing pin dialog", 991111, 0, 0); err != nil {
		t.Fatalf("seed existing 1:1 dialog: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure owner update state: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, initiator.ID); err != nil {
		t.Fatalf("ensure initiator update state: %v", err)
	}
	secretChat, _, err := s.CreateSecretChatRequest(ctx, initiator.ID, owner.ID, []byte("g-a"), []byte("hash"), 991112, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create secret chat request: %v", err)
	}
	if _, err := s.AcceptSecretChat(ctx, secretChat.ID, owner.ID, []byte("g-b"), 0); err != nil {
		t.Fatalf("accept secret chat: %v", err)
	}
	initialState, err := s.State(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial difference state: %v", err)
	}
	for i := range 501 {
		if _, _, err := s.SendEncryptedMessage(ctx, store.EncryptedSend{
			SenderID:    initiator.ID,
			RecipientID: owner.ID,
			ChatID:      secretChat.ID,
			RandomID:    int64(991200 + i),
			Data:        []byte("secret"),
		}); err != nil {
			t.Fatalf("send encrypted event %d: %v", i, err)
		}
	}
	markerDate := int(time.Now().Add(time.Minute).Unix())
	if changed, err := s.ToggleDialogPin(ctx, owner.ID, store.DialogPinPeer{PeerType: store.PeerTypeUser, PeerID: peer.ID}, true, time.Now()); err != nil || !changed {
		t.Fatalf("create durable pin marker: changed=%v err=%v", changed, err)
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: markerDate,
	})
	if err != nil {
		t.Fatalf("get capped first difference: %v", err)
	}
	slice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice", first)
	}
	if got := differenceUpdateCount(slice.NewMessages, slice.NewEncryptedMessages, slice.OtherUpdates); got != maxDiffEventsCount+1 {
		t.Fatalf("first difference carried %d updates, want the independent %d-event qts cap plus pin refresh", got, maxDiffEventsCount)
	}
	if len(slice.NewEncryptedMessages) != maxDiffEventsCount || slice.IntermediateState.Qts != maxDiffEventsCount {
		t.Fatalf("first difference carried %d encrypted messages through qts %d, want %d through %d",
			len(slice.NewEncryptedMessages), slice.IntermediateState.Qts, maxDiffEventsCount, maxDiffEventsCount)
	}
	if !hasPinnedDialogsUpdateInDifference(slice.OtherUpdates) {
		t.Fatal("capped difference deferred the eligible pin refresh instead of carrying it")
	}
	last, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: slice.IntermediateState.Pts, Qts: slice.IntermediateState.Qts, Date: slice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("get uncapped final difference: %v", err)
	}
	difference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("final difference = %T, want updates.difference", last)
	}
	if len(difference.NewEncryptedMessages) != 1 {
		t.Fatalf("final difference carried %d encrypted messages, want the one remaining event", len(difference.NewEncryptedMessages))
	}
	if !hasPinnedDialogsUpdateInDifference(difference.OtherUpdates) {
		t.Fatal("guard-eligible follow-up omitted the pin refresh")
	}
}

func TestDialogPinRefreshSharesPtsUpdateBudget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	owner, err := s.CreateUser(ctx, "+15551299151")
	if err != nil {
		t.Fatalf("create pin owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299152")
	if err != nil {
		t.Fatalf("create pin peer: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, "existing pin dialog", 991551, 0, 0); err != nil {
		t.Fatalf("seed existing dialog: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}
	initial, err := s.State(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	for i := range maxDiffEventsCount {
		if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, fmt.Sprintf("pending %d", i), int64(991600+i), 0, 0); err != nil {
			t.Fatalf("send pts event %d: %v", i, err)
		}
	}
	if changed, err := s.ToggleDialogPin(ctx, owner.ID, store.DialogPinPeer{PeerType: store.PeerTypeUser, PeerID: peer.ID}, true, time.Now()); err != nil || !changed {
		t.Fatalf("create pin marker: changed=%v err=%v", changed, err)
	}

	date := int(time.Now().Add(time.Minute).Unix())
	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{Pts: initial.Pts, Qts: initial.Qts, Date: date})
	if err != nil {
		t.Fatalf("get capped first difference: %v", err)
	}
	slice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice", first)
	}
	if len(slice.NewMessages) != maxDiffEventsCount-1 || slice.IntermediateState.Pts != initial.Pts+maxDiffEventsCount-1 {
		t.Fatalf("first difference covered %d messages through pts %d, want 499 through %d",
			len(slice.NewMessages), slice.IntermediateState.Pts, initial.Pts+maxDiffEventsCount-1)
	}
	if got := differenceUpdateCount(slice.NewMessages, slice.NewEncryptedMessages, slice.OtherUpdates); got != maxDiffEventsCount {
		t.Fatalf("first difference carried %d pts-derived updates and controls, want %d", got, maxDiffEventsCount)
	}
	if !hasPinnedDialogsUpdateInDifference(slice.OtherUpdates) {
		t.Fatal("first capped reply omitted its guard-eligible pin refresh")
	}

	last, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: slice.IntermediateState.Pts, Qts: slice.IntermediateState.Qts, Date: slice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("get pts continuation: %v", err)
	}
	difference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("continuation = %T, want updates.difference", last)
	}
	if len(difference.NewMessages) != 1 || difference.State.Pts != initial.Pts+maxDiffEventsCount {
		t.Fatalf("continuation covered %d messages through pts %d, want final message through %d",
			len(difference.NewMessages), difference.State.Pts, initial.Pts+maxDiffEventsCount)
	}
	if !hasPinnedDialogsUpdateInDifference(difference.OtherUpdates) {
		t.Fatal("guard-eligible continuation omitted its pin refresh")
	}
}

// maxDiffEventsCount mirrors the per-stream update cap.
const maxDiffEventsCount = 500

// differenceUpdateCount counts entries across all difference streams.
func differenceUpdateCount(messages []tg.MessageClass, encrypted []tg.EncryptedMessageClass, other []tg.UpdateClass) int {
	return len(messages) + len(encrypted) + len(other)
}

func hasPinnedDialogsUpdateInDifference(updates []tg.UpdateClass) bool {
	for _, update := range updates {
		if _, ok := update.(*tg.UpdatePinnedDialogs); ok {
			return true
		}
	}
	return false
}

func TestDialogPinRefreshSurvivesStaleMarkerWithMorePendingUpdates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299131")
	if err != nil {
		t.Fatalf("create pin owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299132")
	if err != nil {
		t.Fatalf("create pin peer: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, "initial dialog", 991311, 0, 0); err != nil {
		t.Fatalf("seed pin dialog: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}
	initial, err := s.State(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	for i := range 501 {
		if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, fmt.Sprintf("pending %d", i), int64(991400+i), 0, 0); err != nil {
			t.Fatalf("send pending event %d: %v", i, err)
		}
	}
	if changed, err := s.ToggleDialogPin(ctx, owner.ID, store.DialogPinPeer{PeerType: store.PeerTypeUser, PeerID: peer.ID}, true, time.Now()); err != nil || !changed {
		t.Fatalf("create pin marker: changed=%v err=%v", changed, err)
	}
	markerAt := time.Now().Add(-2 * time.Minute)
	if _, err := dbConn.Exec(ctx, `
		UPDATE user_dialog_pins
		SET changed_at = $2
		WHERE owner_id = $1 AND peer_type = 0 AND peer_id = 0
	`, owner.ID, markerAt); err != nil {
		t.Fatalf("age pin marker: %v", err)
	}
	markerDate := int(markerAt.Add(-30 * time.Second).Unix())
	currentState, err := s.State(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read current state: %v", err)
	}
	if currentState.Date <= int(markerAt.Add(time.Minute).Unix()) {
		t.Fatalf("current state date %d did not advance past stale marker cutoff %d", currentState.Date, markerAt.Add(time.Minute).Unix())
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: initial.Pts, Qts: initial.Qts, Date: markerDate,
	})
	if err != nil {
		t.Fatalf("get difference with more than 500 pending updates: %v", err)
	}
	slice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("difference = %T, want updates.differenceSlice", first)
	}
	if got := differenceUpdateCount(slice.NewMessages, slice.NewEncryptedMessages, slice.OtherUpdates); got != maxDiffEventsCount {
		t.Fatalf("first difference carried %d updates, want the full %d-update budget", got, maxDiffEventsCount)
	}
	if len(slice.NewMessages) != maxDiffEventsCount-1 {
		t.Fatalf("first difference has %d new messages, want %d", len(slice.NewMessages), maxDiffEventsCount-1)
	}
	if !hasPinnedDialogsUpdateInDifference(slice.OtherUpdates) {
		t.Fatal("slice deferred the eligible pin refresh to a follow-up whose date can no longer see it")
	}
	if slice.IntermediateState.Date <= markerDate {
		t.Fatalf("intermediate date %d held the request date %d instead of advancing", slice.IntermediateState.Date, markerDate)
	}

	last, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: slice.IntermediateState.Pts, Qts: slice.IntermediateState.Qts, Date: slice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("get difference after catching up: %v", err)
	}
	final, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("final difference = %T, want updates.difference", last)
	}
	if len(final.NewMessages) != 2 {
		t.Fatalf("final difference has %d new messages, want the two remaining events", len(final.NewMessages))
	}
	if hasPinnedDialogsUpdateInDifference(final.OtherUpdates) {
		t.Fatal("final difference repeated a pin refresh the slice already delivered")
	}
}

func TestDialogPinRefreshNotDeferredAtDifferenceUpdateCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299121")
	if err != nil {
		t.Fatalf("create pin owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299122")
	if err != nil {
		t.Fatalf("create pin peer: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, "initial dialog", 991211, 0, 0); err != nil {
		t.Fatalf("seed pin dialog: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}
	initial, err := s.State(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	for i := range 499 {
		if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, fmt.Sprintf("pending %d", i), int64(991300+i), 0, 0); err != nil {
			t.Fatalf("send pts event %d: %v", i, err)
		}
	}
	if err := s.SaveDialogFilter(ctx, owner.ID, store.DialogFilter{ID: 2, Title: "Recovery marker"}); err != nil {
		t.Fatalf("create dialog filter marker: %v", err)
	}
	if changed, err := s.ToggleDialogPin(ctx, owner.ID, store.DialogPinPeer{PeerType: store.PeerTypeUser, PeerID: peer.ID}, true, time.Now()); err != nil || !changed {
		t.Fatalf("create pin marker: changed=%v err=%v", changed, err)
	}
	markerAt := time.Now().Add(-2 * time.Minute)
	if _, err := dbConn.Exec(ctx, `
		UPDATE user_dialog_pins
		SET changed_at = $2
		WHERE owner_id = $1 AND peer_type = 0 AND peer_id = 0
	`, owner.ID, markerAt); err != nil {
		t.Fatalf("age pin marker: %v", err)
	}
	markerDate := int(markerAt.Add(-30 * time.Second).Unix())
	currentState, err := s.State(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read current state: %v", err)
	}
	if currentState.Date <= int(markerAt.Add(time.Minute).Unix()) {
		t.Fatalf("current state date %d did not advance past stale marker cutoff %d", currentState.Date, markerAt.Add(time.Minute).Unix())
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: initial.Pts, Qts: initial.Qts, Date: markerDate,
	})
	if err != nil {
		t.Fatalf("get difference at update cap: %v", err)
	}
	slice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("difference = %T, want updates.differenceSlice while events remain", first)
	}
	if got := differenceUpdateCount(slice.NewMessages, slice.NewEncryptedMessages, slice.OtherUpdates); got != maxDiffEventsCount {
		t.Fatalf("first difference carried %d updates, want the full %d-update budget", got, maxDiffEventsCount)
	}
	if len(slice.NewMessages) != maxDiffEventsCount-2 {
		t.Fatalf("first difference has %d new messages, want %d after both refreshes reserved a slot",
			len(slice.NewMessages), maxDiffEventsCount-2)
	}
	if !hasDialogFiltersUpdateInDifference(slice.OtherUpdates) {
		t.Fatal("expected dialog-filter refresh alongside the pin refresh")
	}
	if !hasPinnedDialogsUpdateInDifference(slice.OtherUpdates) {
		t.Fatal("pin refresh was withheld at the update cap instead of delivered")
	}
	if slice.IntermediateState.Date <= markerDate {
		t.Fatalf("intermediate date %d did not advance from request date %d", slice.IntermediateState.Date, markerDate)
	}

	last, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: slice.IntermediateState.Pts, Qts: slice.IntermediateState.Qts, Date: slice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("get difference after catching up: %v", err)
	}
	final, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("follow-up = %T, want updates.difference for the remaining event", last)
	}
	if len(final.NewMessages) != 1 {
		t.Fatalf("follow-up has %d new messages, want the one remaining event", len(final.NewMessages))
	}
	if hasPinnedDialogsUpdateInDifference(final.OtherUpdates) {
		t.Fatal("follow-up repeated a pin refresh the caller already received")
	}
	if got := differenceUpdateCount(final.NewMessages, final.NewEncryptedMessages, final.OtherUpdates); got > maxDiffEventsCount {
		t.Fatalf("follow-up carried %d updates, want at most %d", got, maxDiffEventsCount)
	}
}

// TestDialogPinRefreshProgressesThroughSecretChatReplay keeps the PTS slice cap
// independent from main's unbounded secret-chat replay and wall-clock Date.
func TestDialogPinRefreshProgressesThroughSecretChatReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299141")
	if err != nil {
		t.Fatalf("create pin owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299142")
	if err != nil {
		t.Fatalf("create pin peer: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, "initial dialog", 991511, 0, 0); err != nil {
		t.Fatalf("seed pin dialog: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}
	initial, err := s.State(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read initial state: %v", err)
	}
	for i := range 501 {
		if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, fmt.Sprintf("pending %d", i), int64(991600+i), 0, 0); err != nil {
			t.Fatalf("send pending event %d: %v", i, err)
		}
	}
	// Accepting each chat as the participant keeps the account under the
	// outstanding-request cap.
	const secretTransitions = 501
	for i := range secretTransitions {
		chat, _, err := s.CreateSecretChatRequest(ctx, owner.ID, peer.ID, []byte("g-a"), []byte("hash"), int64(991700+i), store.RateLimitConfig{})
		if err != nil {
			t.Fatalf("create secret chat %d: %v", i, err)
		}
		if _, err := s.AcceptSecretChat(ctx, chat.ID, peer.ID, []byte("g-b"), 0); err != nil {
			t.Fatalf("accept secret chat %d: %v", i, err)
		}
	}
	transitionBase := time.Now().Add(time.Minute).Unix()
	if _, err := dbConn.Exec(ctx, `
		WITH numbered AS (
			SELECT id, (row_number() OVER (ORDER BY id)) - 1 AS n
			FROM secret_chats
			WHERE admin_id = $1
		)
		UPDATE secret_chats sc
		SET date = to_timestamp($2::double precision) + (numbered.n * interval '1 second')
		FROM numbered
		WHERE numbered.id = sc.id`, owner.ID, transitionBase,
	); err != nil {
		t.Fatalf("spread secret-chat transition dates: %v", err)
	}
	if changed, err := s.ToggleDialogPin(ctx, owner.ID, store.DialogPinPeer{PeerType: store.PeerTypeUser, PeerID: peer.ID}, true, time.Now()); err != nil || !changed {
		t.Fatalf("create pin marker: changed=%v err=%v", changed, err)
	}
	current, err := s.State(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read current state: %v", err)
	}
	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: initial.Pts, Qts: initial.Qts, Date: current.Date - 1,
	})
	if err != nil {
		t.Fatalf("get first difference: %v", err)
	}
	slice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice", first)
	}
	if len(slice.NewMessages) != maxDiffEventsCount-1 || slice.IntermediateState.Pts != initial.Pts+maxDiffEventsCount-1 {
		t.Fatalf("first slice carried %d messages through pts %d, want 499 through %d",
			len(slice.NewMessages), slice.IntermediateState.Pts, initial.Pts+maxDiffEventsCount-1)
	}
	if got := countEncryptionUpdatesInDifference(slice.OtherUpdates); got != secretTransitions {
		t.Fatalf("first slice carried %d secret-chat transitions, want all %d despite the pts cap", got, secretTransitions)
	}
	if !hasPinnedDialogsUpdateInDifference(slice.OtherUpdates) {
		t.Fatal("pts slice omitted its guard-eligible pin refresh")
	}
	if got := differenceUpdateCount(slice.NewMessages, slice.NewEncryptedMessages, slice.OtherUpdates); got <= maxDiffEventsCount {
		t.Fatalf("mixed-stream difference carried %d updates, want the independent secret-chat stream to exceed the pts cap", got)
	}
	if slice.IntermediateState.Date != current.Date {
		t.Fatalf("first slice date = %d, want unchanged wall-clock state date %d", slice.IntermediateState.Date, current.Date)
	}

	last, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: slice.IntermediateState.Pts, Qts: slice.IntermediateState.Qts, Date: slice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("get pts continuation: %v", err)
	}
	difference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("continuation = %T, want updates.difference", last)
	}
	if len(difference.NewMessages) != 2 || difference.State.Pts != initial.Pts+maxDiffEventsCount+1 {
		t.Fatalf("continuation carried %d messages through pts %d, want 2 through %d",
			len(difference.NewMessages), difference.State.Pts, initial.Pts+maxDiffEventsCount+1)
	}
	if got := countEncryptionUpdatesInDifference(difference.OtherUpdates); got != secretTransitions {
		t.Fatalf("continuation replayed %d secret-chat rows, want main's at-least-once date replay of all %d", got, secretTransitions)
	}
}

func TestGetDifferenceSeesSecretChatCommittedLaterInSameSecond(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299161")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299162")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}

	// Keep the response Date on an exact second, then commit another lifecycle row
	// after the response with a later fractional timestamp in that same second.
	base := time.Now().Add(-time.Minute).Truncate(time.Second)
	if _, err := dbConn.Exec(ctx, `UPDATE update_state SET date = $2 WHERE user_id = $1`, owner.ID, base); err != nil {
		t.Fatalf("set wall-clock state date: %v", err)
	}
	firstChat, _, err := s.CreateSecretChatRequest(ctx, owner.ID, peer.ID, []byte("first"), []byte("hash-1"), 991611, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create first secret chat: %v", err)
	}
	if _, err := s.AcceptSecretChat(ctx, firstChat.ID, peer.ID, []byte("accepted-1"), 0); err != nil {
		t.Fatalf("accept first secret chat: %v", err)
	}
	firstDate := base.Add(100 * time.Millisecond)
	if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, firstChat.ID, firstDate); err != nil {
		t.Fatalf("set first lifecycle date: %v", err)
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{Date: int(base.Unix())})
	if err != nil {
		t.Fatalf("get first difference: %v", err)
	}
	difference, ok := first.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("first difference = %T, want updates.difference", first)
	}
	if difference.State.Date != int(base.Unix()) {
		t.Fatalf("first response date = %d, want wall-clock state date %d", difference.State.Date, base.Unix())
	}
	if !hasEncryptionUpdateForChat(difference.OtherUpdates, firstChat.ID) {
		t.Fatalf("first response omitted secret chat %d", firstChat.ID)
	}

	secondChat, _, err := s.CreateSecretChatRequest(ctx, owner.ID, peer.ID, []byte("second"), []byte("hash-2"), 991612, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create later secret chat: %v", err)
	}
	if _, err := s.AcceptSecretChat(ctx, secondChat.ID, peer.ID, []byte("accepted-2"), 0); err != nil {
		t.Fatalf("accept later secret chat: %v", err)
	}
	secondDate := base.Add(900 * time.Millisecond)
	if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, secondChat.ID, secondDate); err != nil {
		t.Fatalf("set later lifecycle date: %v", err)
	}

	last, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{Date: difference.State.Date})
	if err != nil {
		t.Fatalf("get follow-up difference: %v", err)
	}
	final, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("follow-up difference = %T, want updates.difference", last)
	}
	if !hasEncryptionUpdateForChat(final.OtherUpdates, secondChat.ID) {
		t.Fatalf("follow-up skipped secret chat %d committed later in the same Date second", secondChat.ID)
	}
}

func TestGetDifferenceUnreadMarkRetainsSecretChatDateOverlap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299171")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299172")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, "seed unread-mark dialog", 991671, 0, 0); err != nil {
		t.Fatalf("seed owner dialog: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure owner update state: %v", err)
	}
	staleStateDate := time.Now().Add(-2 * time.Minute).Truncate(time.Second)
	if _, err := dbConn.Exec(ctx, `UPDATE update_state SET date = $2 WHERE user_id = $1`, owner.ID, staleStateDate); err != nil {
		t.Fatalf("set stale update-state date: %v", err)
	}
	state, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner update state: %v", err)
	}
	changed, err := s.MarkDialogUnread(ctx, owner.ID, store.PeerDialogKey{
		PeerType: store.PeerTypeUser,
		PeerID:   peer.ID,
	}, true)
	if err != nil || !changed {
		t.Fatalf("mark owner dialog unread: changed=%v err=%v", changed, err)
	}

	lateTx, err := dbConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin delayed secret-chat transaction: %v", err)
	}
	t.Cleanup(func() { _ = lateTx.Rollback(ctx) }) //nolint:errcheck // rollback is a no-op after commit
	var delayedChatID int32
	var delayedChatDate time.Time
	if err := lateTx.QueryRow(ctx, `
		INSERT INTO secret_chats (id, admin_id, participant_id, state, g_a_hash, g_a, random_id)
		VALUES (nextval('secret_chats_id_seq')::int, $1, $2, 'requested', $3, $4, $5)
		RETURNING id, date`, owner.ID, peer.ID, []byte("hash"), []byte("g-a"), int64(991672)).Scan(&delayedChatID, &delayedChatDate); err != nil {
		t.Fatalf("insert uncommitted secret-chat lifecycle row: %v", err)
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: state.Pts, Qts: state.Qts, Date: state.Date,
	})
	if err != nil {
		t.Fatalf("get difference before secret-chat commit: %v", err)
	}
	firstDifference, ok := first.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("first difference = %T, want updates.difference", first)
	}
	var sawUnreadMark bool
	for _, update := range firstDifference.OtherUpdates {
		if _, ok := update.(*tg.UpdateDialogUnreadMark); ok {
			sawUnreadMark = true
			break
		}
	}
	if !sawUnreadMark {
		t.Fatal("first difference omitted the unread-mark update that advances the shared Date cursor")
	}
	firstResponseDate := firstDifference.State.Date
	serverNow := time.Now()
	earliestOverlappedDate := int(serverNow.Add(-time.Minute).Unix()) - 2
	if firstResponseDate < earliestOverlappedDate || firstResponseDate > int(serverNow.Unix()) {
		t.Fatalf("first difference date = %d, want a cursor within the 60-second overlap [%d, %d]", firstResponseDate, earliestOverlappedDate, serverNow.Unix())
	}
	if _, err := dbConn.Exec(ctx, `
		UPDATE user_dialog_unread_marks
		SET changed_at = $4
		WHERE owner_id = $1 AND peer_type = $2 AND peer_id = $3`,
		owner.ID, store.PeerTypeUser, peer.ID, time.Now().Add(-3*time.Minute)); err != nil {
		t.Fatalf("age persistent unread mark outside recovery overlap: %v", err)
	}
	if err := lateTx.Commit(ctx); err != nil {
		t.Fatalf("commit delayed secret-chat transaction: %v", err)
	}

	last, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: firstDifference.State.Pts, Qts: firstDifference.State.Qts, Date: firstDifference.State.Date,
	})
	if err != nil {
		t.Fatalf("get difference after secret-chat commit: %v", err)
	}
	finalDifference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("follow-up difference = %T, want updates.difference", last)
	}
	if !hasEncryptionUpdateForChat(finalDifference.OtherUpdates, delayedChatID) {
		t.Fatalf("follow-up skipped secret chat %d committed after the first difference read: row date=%s first difference date=%d", delayedChatID, delayedChatDate, firstDifference.State.Date)
	}
	for _, update := range finalDifference.OtherUpdates {
		if _, ok := update.(*tg.UpdateDialogUnreadMark); ok {
			t.Fatal("follow-up re-emitted a persistent unread mark after the recovery overlap elapsed")
		}
	}
}

func TestGetDifferenceUnreadMarkRecoveryCursorPersistsAfterMarkDrains(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299173")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299174")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, peer.ID, owner.ID, "seed unread-mark dialog", 991673, 0, 0); err != nil {
		t.Fatalf("seed owner dialog: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure owner update state: %v", err)
	}
	staleStateDate := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	if _, err := dbConn.Exec(ctx, `UPDATE update_state SET date = $2 WHERE user_id = $1`, owner.ID, staleStateDate); err != nil {
		t.Fatalf("set stale update-state date: %v", err)
	}
	state, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner update state: %v", err)
	}
	changed, err := s.MarkDialogUnread(ctx, owner.ID, store.PeerDialogKey{
		PeerType: store.PeerTypeUser,
		PeerID:   peer.ID,
	}, true)
	if err != nil || !changed {
		t.Fatalf("mark owner dialog unread: changed=%v err=%v", changed, err)
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: state.Pts, Qts: state.Qts, Date: state.Date,
	})
	if err != nil {
		t.Fatalf("get first difference: %v", err)
	}
	firstDifference, ok := first.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("first difference = %T, want updates.difference", first)
	}
	sawUnreadMark := false
	for _, update := range firstDifference.OtherUpdates {
		if _, ok := update.(*tg.UpdateDialogUnreadMark); ok {
			sawUnreadMark = true
			break
		}
	}
	if !sawUnreadMark {
		t.Fatal("first difference omitted the unread-mark update")
	}
	firstDate := firstDifference.State.Date
	if firstDate <= int(staleStateDate.Unix()) {
		t.Fatalf("first difference date = %d, want it advanced beyond stale state date %d", firstDate, staleStateDate.Unix())
	}
	if _, err := dbConn.Exec(ctx, `
		UPDATE user_dialog_unread_marks
		SET changed_at = $4
		WHERE owner_id = $1 AND peer_type = $2 AND peer_id = $3`,
		owner.ID, store.PeerTypeUser, peer.ID, time.Now().Add(-3*time.Minute)); err != nil {
		t.Fatalf("age unread mark beyond the recovery overlap: %v", err)
	}

	second, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: firstDifference.State.Pts, Qts: firstDifference.State.Qts, Date: firstDate,
	})
	if err != nil {
		t.Fatalf("get second difference: %v", err)
	}
	secondEmpty, ok := second.(*tg.UpdatesDifferenceEmpty)
	if !ok {
		t.Fatalf("second difference = %T, want updates.differenceEmpty after the mark leaves the overlap", second)
	}
	if secondEmpty.Date < firstDate {
		t.Errorf("second response date = %d, regressed behind recovered cursor %d", secondEmpty.Date, firstDate)
	}

	third, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: firstDifference.State.Pts, Qts: firstDifference.State.Qts, Date: secondEmpty.Date,
	})
	if err != nil {
		t.Fatalf("get third difference using second response date: %v", err)
	}
	thirdEmpty, ok := third.(*tg.UpdatesDifferenceEmpty)
	if !ok {
		if difference, isDifference := third.(*tg.UpdatesDifference); isDifference {
			for _, update := range difference.OtherUpdates {
				if _, isUnreadMark := update.(*tg.UpdateDialogUnreadMark); isUnreadMark {
					t.Errorf("third difference re-emitted the persistent unread mark after the recovery overlap drained")
				}
			}
		}
		t.Errorf("third difference = %T, want updates.differenceEmpty", third)
		return
	}
	if thirdEmpty.Date < secondEmpty.Date {
		t.Errorf("third response date = %d, regressed behind preceding cursor %d", thirdEmpty.Date, secondEmpty.Date)
	}
}

func hasEncryptionUpdateForChat(updates []tg.UpdateClass, chatID int32) bool {
	for _, update := range updates {
		encryption, ok := update.(*tg.UpdateEncryption)
		if !ok {
			continue
		}
		if encryption.Chat != nil && encryption.Chat.GetID() == int(chatID) {
			return true
		}
	}
	return false
}

func countEncryptionUpdatesInDifference(updates []tg.UpdateClass) int {
	count := 0
	for _, update := range updates {
		if _, ok := update.(*tg.UpdateEncryption); ok {
			count++
		}
	}
	return count
}

func TestGetDifferencePaginatesCloudDraftsBeyondPerStreamCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299701")
	if err != nil {
		t.Fatalf("create cloud draft owner: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	const draftCount = 1_101
	const peerIDBase = int64(1_000_000_000)
	for _, query := range []struct {
		sql  string
		args []any
	}{
		{
			sql: `INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message)
			 SELECT $1, 1, $2 + n, 0 FROM generate_series(1, 1101) AS peers(n)`,
			args: []any{owner.ID, peerIDBase},
		},
		{
			sql: `INSERT INTO cloud_drafts (owner_id, peer_type, peer_id, message, no_webpage, reply_to_msg_id, updated_at)
			 SELECT $1, 1, $2 + n, 'draft-' || n::text, false, NULL, $3::timestamptz + n * interval '1 second'
			 FROM generate_series(1, 1101) AS peers(n)`,
			args: []any{owner.ID, peerIDBase, base},
		},
		{
			sql: `INSERT INTO cloud_draft_sync (owner_id, peer_type, peer_id, changed_at)
			 SELECT $1, 1, $2 + n, $3::timestamptz + n * interval '1 second'
			 FROM generate_series(1, 1101) AS peers(n)`,
			args: []any{owner.ID, peerIDBase, base},
		},
	} {
		if _, err := dbConn.Exec(ctx, query.sql, query.args...); err != nil {
			t.Fatalf("seed cloud draft recovery rows: %v", err)
		}
	}
	state, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner update state: %v", err)
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: state.Pts, Qts: state.Qts, Date: 0,
	})
	if err != nil {
		t.Fatalf("get first cloud draft difference: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice while cloud drafts remain", first)
	}
	if len(firstSlice.OtherUpdates) != maxDiffEventsCount {
		t.Fatalf("first slice carried %d other updates, want %d cloud drafts", len(firstSlice.OtherUpdates), maxDiffEventsCount)
	}
	const omittedPeerID = peerIDBase + 501
	if firstSlice.IntermediateState.Date != int(base.Add(501*time.Second).Unix()) {
		t.Fatalf("first slice date = %d, want the first omitted marker boundary %d", firstSlice.IntermediateState.Date, base.Add(501*time.Second).Unix())
	}
	seen := make(map[int64]bool, draftCount)
	collectDraftPeers := func(updates []tg.UpdateClass) {
		for _, raw := range updates {
			update, ok := raw.(*tg.UpdateDraftMessage)
			if !ok {
				continue
			}
			peer, ok := update.Peer.(*tg.PeerUser)
			if ok {
				seen[peer.UserID] = true
			}
		}
	}
	collectDraftPeers(firstSlice.OtherUpdates)
	continuationState := firstSlice.IntermediateState
	for page := range 10 {
		result, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
			Pts: continuationState.Pts, Qts: continuationState.Qts, Date: continuationState.Date,
		})
		if err != nil {
			t.Fatalf("get cloud draft continuation %d: %v", page+1, err)
		}
		switch next := result.(type) {
		case *tg.UpdatesDifferenceSlice:
			collectDraftPeers(next.OtherUpdates)
			if next.IntermediateState.Date <= continuationState.Date {
				t.Fatalf("continuation date stayed at %d after truncation", continuationState.Date)
			}
			continuationState = next.IntermediateState
		case *tg.UpdatesDifference:
			collectDraftPeers(next.OtherUpdates)
			for peerOffset := 1; peerOffset <= draftCount; peerOffset++ {
				peerID := peerIDBase + int64(peerOffset)
				if !seen[peerID] {
					t.Fatalf("difference pages omitted cloud draft peer %d", peerID)
				}
			}
			if !seen[omittedPeerID] {
				t.Fatalf("difference pages omitted first capped peer %d", omittedPeerID)
			}
			return
		default:
			t.Fatalf("cloud draft continuation = %T, want difference or slice", result)
		}
	}
	t.Fatalf("cloud draft recovery did not finish after 10 slices; last date %d", continuationState.Date)
}

func TestGetDifferencePaginatesNotifySettingsBeyondPerStreamCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299721")
	if err != nil {
		t.Fatalf("create notification settings owner: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	const settingCount = 1_101
	const peerIDBase = int64(1_000_000_000)
	for _, query := range []struct {
		sql  string
		args []any
	}{
		{
			sql: `INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message)
				SELECT $1, 1, $2 + n, 0 FROM generate_series(1, 1101) AS peers(n)`,
			args: []any{owner.ID, peerIDBase},
		},
		{
			sql: `INSERT INTO user_notify_settings (owner_id, scope, peer_type, peer_id, changed_at)
				SELECT $1, 1, 1, $2 + n, $3::timestamptz + n * interval '1 second'
				FROM generate_series(1, 1101) AS peers(n)`,
			args: []any{owner.ID, peerIDBase, base},
		},
	} {
		if _, err := dbConn.Exec(ctx, query.sql, query.args...); err != nil {
			t.Fatalf("seed notification settings recovery rows: %v", err)
		}
	}
	state, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner update state: %v", err)
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: state.Pts, Qts: state.Qts, Date: 0,
	})
	if err != nil {
		t.Fatalf("get first notification settings difference: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice while notification settings remain", first)
	}
	if len(firstSlice.OtherUpdates) != maxDiffEventsCount {
		t.Fatalf("first slice carried %d other updates, want %d notification settings", len(firstSlice.OtherUpdates), maxDiffEventsCount)
	}
	const omittedPeerID = peerIDBase + 501
	if firstSlice.IntermediateState.Date != int(base.Add(501*time.Second).Unix()) {
		t.Fatalf("first slice date = %d, want first omitted marker boundary %d", firstSlice.IntermediateState.Date, base.Add(501*time.Second).Unix())
	}
	seen := make(map[int64]bool, settingCount)
	collectNotifySettings := func(updates []tg.UpdateClass) {
		for _, raw := range updates {
			update, ok := raw.(*tg.UpdateNotifySettings)
			if !ok {
				continue
			}
			peer, ok := update.Peer.(*tg.NotifyPeer)
			if !ok {
				continue
			}
			user, ok := peer.Peer.(*tg.PeerUser)
			if ok {
				seen[user.UserID] = true
			}
		}
	}
	collectNotifySettings(firstSlice.OtherUpdates)
	continuationState := firstSlice.IntermediateState
	for page := range 10 {
		result, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
			Pts: continuationState.Pts, Qts: continuationState.Qts, Date: continuationState.Date,
		})
		if err != nil {
			t.Fatalf("get notification settings continuation %d: %v", page+1, err)
		}
		switch next := result.(type) {
		case *tg.UpdatesDifferenceSlice:
			collectNotifySettings(next.OtherUpdates)
			if next.IntermediateState.Date <= continuationState.Date {
				t.Fatalf("continuation date stayed at %d after truncation", continuationState.Date)
			}
			continuationState = next.IntermediateState
		case *tg.UpdatesDifference:
			collectNotifySettings(next.OtherUpdates)
			for peerOffset := 1; peerOffset <= settingCount; peerOffset++ {
				peerID := peerIDBase + int64(peerOffset)
				if !seen[peerID] {
					t.Fatalf("difference pages omitted notification settings peer %d", peerID)
				}
			}
			if !seen[omittedPeerID] {
				t.Fatalf("difference pages omitted first capped peer %d", omittedPeerID)
			}
			if next.State.Pts != state.Pts {
				t.Fatalf("notification settings advanced pts from %d to %d", state.Pts, next.State.Pts)
			}
			return
		default:
			t.Fatalf("notification settings continuation = %T, want difference or slice", result)
		}
	}
	t.Fatalf("notification settings recovery did not finish after 10 slices; last date %d", continuationState.Date)
}

func TestGetDifferencePaginatesClusteredNotifySettingsWithinOverlap(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const splitAt = 299
	const peerIDBase = int64(1_000_000_000)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x01, 0x01, 0x01, 0x01}
	s, _, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299801", authKeyID, peerIDBase, settingCount, splitAt, base)
	request := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Add(time.Minute).Unix()),
	}

	first, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, request)
	if err != nil {
		t.Fatalf("get first clustered notification settings difference: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice", first)
	}
	firstIDs := notifySettingsPeerIDs(firstSlice.OtherUpdates)
	if len(firstIDs) != maxDiffEventsCount {
		t.Fatalf("first slice carried %d notification settings, want %d", len(firstIDs), maxDiffEventsCount)
	}
	seen := make(map[int64]bool, settingCount)
	for _, peerID := range firstIDs {
		seen[peerID] = true
	}

	continuation := firstSlice.IntermediateState
	last, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: continuation.Pts, Qts: continuation.Qts, Date: continuation.Date,
	})
	if err != nil {
		t.Fatalf("get clustered notification settings continuation: %v", err)
	}
	difference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("continuation = %T, want updates.difference", last)
	}
	for _, peerID := range notifySettingsPeerIDs(difference.OtherUpdates) {
		if seen[peerID] {
			t.Fatalf("continuation replayed notification settings peer %d", peerID)
		}
		seen[peerID] = true
	}
	if len(seen) != settingCount {
		t.Fatalf("recovered %d distinct peers, want all %d clustered settings", len(seen), settingCount)
	}
	if difference.State.Pts != initialState.Pts {
		t.Fatalf("notification settings advanced pts from %d to %d", initialState.Pts, difference.State.Pts)
	}
}

func TestGetDifferenceMovedPtsRestartsNotifySettingsFromRequestDate(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const peerIDBase = int64(1_700_000_000)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x08, 0x08, 0x08, 0x08}
	s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299810", authKeyID, peerIDBase, settingCount, settingCount, base)
	ctx := context.Background()
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	markerPeerID := peerIDBase + 1
	markerDate := base.Add(30 * time.Second)
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO cloud_drafts (owner_id, peer_type, peer_id, message, no_webpage, reply_to_msg_id, updated_at)
		VALUES ($1, 1, $2, 'old draft', false, NULL, $3)`, ownerID, markerPeerID, markerDate); err != nil {
		t.Fatalf("seed old draft: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO cloud_draft_sync (owner_id, peer_type, peer_id, changed_at)
		VALUES ($1, 1, $2, $3)`, ownerID, markerPeerID, markerDate); err != nil {
		t.Fatalf("seed old draft marker: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO user_dialog_unread_marks (owner_id, peer_type, peer_id, unread, changed_at)
		VALUES ($1, 1, $2, true, $3)`, ownerID, markerPeerID, markerDate); err != nil {
		t.Fatalf("seed old unread marker: %v", err)
	}
	request := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Add(time.Minute).Unix()),
	}
	first, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, request)
	if err != nil {
		t.Fatalf("get first notification settings page: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first page = %T, want updates.differenceSlice", first)
	}
	if got := len(notifySettingsPeerIDs(firstSlice.OtherUpdates)); got != maxDiffEventsCount {
		t.Fatalf("first page carried %d notification settings, want %d", got, maxDiffEventsCount)
	}
	var sawDraft, sawUnreadMark bool
	for _, update := range firstSlice.OtherUpdates {
		switch update.(type) {
		case *tg.UpdateDraftMessage:
			sawDraft = true
		case *tg.UpdateDialogUnreadMark:
			sawUnreadMark = true
		}
	}
	if !sawDraft || !sawUnreadMark {
		t.Fatalf("first page included old draft/unread mark = %t/%t, want both", sawDraft, sawUnreadMark)
	}
	last, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: firstSlice.IntermediateState.Pts, Qts: firstSlice.IntermediateState.Qts, Date: firstSlice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("finish notification settings pagination: %v", err)
	}
	lastDifference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("last page = %T, want updates.difference", last)
	}
	if got := len(notifySettingsPeerIDs(lastDifference.OtherUpdates)); got != settingCount-maxDiffEventsCount {
		t.Fatalf("last page carried %d notification settings, want %d", got, settingCount-maxDiffEventsCount)
	}
	if lastDifference.State.Date <= int(markerDate.Unix()) {
		t.Fatalf("last page Date = %d, want it after old markers at %d", lastDifference.State.Date, markerDate.Unix())
	}

	staleRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: lastDifference.State.Pts + 1, Qts: lastDifference.State.Qts, Date: lastDifference.State.Date,
	}
	for range 2 {
		stale, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, staleRequest)
		if err != nil {
			t.Fatalf("restart after PTS moved: %v", err)
		}
		var staleUpdates []tg.UpdateClass
		switch result := stale.(type) {
		case *tg.UpdatesDifference:
			staleUpdates = result.OtherUpdates
		case *tg.UpdatesDifferenceSlice:
			staleUpdates = result.OtherUpdates
		case *tg.UpdatesDifferenceEmpty:
		default:
			t.Fatalf("stale restart = %T, want difference, slice, or empty", stale)
		}
		if got := len(notifySettingsPeerIDs(staleUpdates)); got != 0 {
			t.Fatalf("stale restart replayed %d old notification settings, want none", got)
		}
		for _, update := range staleUpdates {
			switch update.(type) {
			case *tg.UpdateDraftMessage, *tg.UpdateDialogUnreadMark:
				t.Fatalf("stale restart replayed an old date-stream update: %T", update)
			}
		}
	}
}

func TestGetDifferenceMovedCountersRetainsSecretChatResume(t *testing.T) {
	t.Parallel()
	for _, counter := range []struct {
		name     string
		ptsDelta int
		qtsDelta int
	}{
		{name: "pts", ptsDelta: 1},
		{name: "qts", qtsDelta: 1},
	} {
		t.Run(counter.name, func(t *testing.T) {
			t.Parallel()
			const settingCount = 599
			const peerIDBase = int64(1_800_000_000)
			base := time.Now().Truncate(time.Second).Add(-time.Minute)
			now := func() time.Time { return base.Add(time.Minute) }
			authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x09, 0x09, 0x09, 0x09}
			s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299811", authKeyID, peerIDBase, settingCount, settingCount, base)
			ctx := context.Background()
			dbConn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatalf("connect to test database: %v", err)
			}
			t.Cleanup(func() {
				if err := dbConn.Close(ctx); err != nil {
					t.Errorf("close test database connection: %v", err)
				}
			})
			if _, err := dbConn.Exec(ctx, `UPDATE update_state SET date = $2 WHERE user_id = $1`, ownerID, base); err != nil {
				t.Fatalf("set initial update-state date: %v", err)
			}
			getDifference := func(req *tg.UpdatesGetDifferenceRequest) (any, error) {
				return api.GetDifferenceForTestWithAuthKeyAndNow(s, ownerID, authKeyID, now, req)
			}
			first, err := getDifference(&tg.UpdatesGetDifferenceRequest{
				Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Unix()),
			})
			if err != nil {
				t.Fatalf("get first notification settings page: %v", err)
			}
			firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
			if !ok {
				t.Fatalf("first page = %T, want updates.differenceSlice", first)
			}
			last, err := getDifference(&tg.UpdatesGetDifferenceRequest{
				Pts: firstSlice.IntermediateState.Pts, Qts: firstSlice.IntermediateState.Qts, Date: firstSlice.IntermediateState.Date,
			})
			if err != nil {
				t.Fatalf("get final notification settings page: %v", err)
			}
			lastDifference, ok := last.(*tg.UpdatesDifference)
			if !ok {
				t.Fatalf("final settings page = %T, want updates.difference", last)
			}
			if lastDifference.State.Date != int(base.Unix())+2 {
				t.Fatalf("final settings Date = %d, want T+2 (%d)", lastDifference.State.Date, int(base.Unix())+2)
			}
			peer, err := s.CreateUser(ctx, "+15551299812")
			if err != nil {
				t.Fatalf("create secret-chat peer: %v", err)
			}
			chat, _, err := s.CreateSecretChatRequest(ctx, peer.ID, ownerID, []byte("g-a"), []byte("hash"), 991811, store.RateLimitConfig{})
			if err != nil {
				t.Fatalf("create inbound secret chat: %v", err)
			}
			if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, chat.ID, base.Add(500*time.Millisecond)); err != nil {
				t.Fatalf("set secret-chat date below the issued Date: %v", err)
			}
			if _, err := dbConn.Exec(ctx, `UPDATE update_state SET pts = pts + $2, qts = qts + $3, date = $4 WHERE user_id = $1`, ownerID, counter.ptsDelta, counter.qtsDelta, now()); err != nil {
				t.Fatalf("advance %s: %v", counter.name, err)
			}
			movedState := lastDifference.State
			movedState.Pts += counter.ptsDelta
			movedState.Qts += counter.qtsDelta
			request := &tg.UpdatesGetDifferenceRequest{Pts: movedState.Pts, Qts: movedState.Qts, Date: movedState.Date}
			readResponse := func(result any, requested tg.UpdatesState) ([]tg.UpdateClass, tg.UpdatesState) {
				t.Helper()
				switch response := result.(type) {
				case *tg.UpdatesDifference:
					return response.OtherUpdates, response.State
				case *tg.UpdatesDifferenceSlice:
					return response.OtherUpdates, response.IntermediateState
				case *tg.UpdatesDifferenceEmpty:
					requested.Date, requested.Seq = response.Date, response.Seq
					return nil, requested
				default:
					t.Fatalf("difference = %T, want difference, slice, or empty", result)
					return nil, tg.UpdatesState{}
				}
			}
			for attempt := range 2 {
				result, err := getDifference(request)
				if err != nil {
					t.Fatalf("get lifecycle reply after %s moved: %v", counter.name, err)
				}
				updates, state := readResponse(result, movedState)
				if !hasEncryptionUpdateForChat(updates, chat.ID) {
					t.Fatalf("%s-moved reply %d skipped secret chat %d below the issued Date", counter.name, attempt+1, chat.ID)
				}
				if state.Pts != movedState.Pts || state.Qts != movedState.Qts {
					t.Fatalf("lifecycle replay changed pts/qts to %d/%d, want %d/%d", state.Pts, state.Qts, movedState.Pts, movedState.Qts)
				}
				if attempt == 1 {
					movedState = state
				}
			}
			var empty *tg.UpdatesDifferenceEmpty
			for range 4 {
				result, err := getDifference(&tg.UpdatesGetDifferenceRequest{Pts: movedState.Pts, Qts: movedState.Qts, Date: movedState.Date})
				if err != nil {
					t.Fatalf("acknowledge lifecycle reply: %v", err)
				}
				updates, state := readResponse(result, movedState)
				if hasEncryptionUpdateForChat(updates, chat.ID) {
					t.Fatalf("acknowledged lifecycle reply repeated secret chat %d", chat.ID)
				}
				movedState = state
				if response, ok := result.(*tg.UpdatesDifferenceEmpty); ok {
					empty = response
					break
				}
			}
			if empty == nil {
				t.Fatal("acknowledged lifecycle stream did not drain within four pages")
			}
			lateChat, _, err := s.CreateSecretChatRequest(ctx, peer.ID, ownerID, []byte("late-g-a"), []byte("late-hash"), 991812, store.RateLimitConfig{})
			if err != nil {
				t.Fatalf("create secret chat after the empty poll: %v", err)
			}
			if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, lateChat.ID, base.Add(750*time.Millisecond)); err != nil {
				t.Fatalf("set late secret-chat date below the empty reply's Date: %v", err)
			}
			late, err := getDifference(&tg.UpdatesGetDifferenceRequest{Pts: movedState.Pts, Qts: movedState.Qts, Date: movedState.Date})
			if err != nil {
				t.Fatalf("poll after the late secret-chat commit: %v", err)
			}
			lateUpdates, _ := readResponse(late, movedState)
			if !hasEncryptionUpdateForChat(lateUpdates, lateChat.ID) || hasEncryptionUpdateForChat(lateUpdates, chat.ID) {
				t.Fatalf("late poll returned new/acknowledged chats = %t/%t, want true/false", hasEncryptionUpdateForChat(lateUpdates, lateChat.ID), hasEncryptionUpdateForChat(lateUpdates, chat.ID))
			}
		})
	}
}

func TestGetDifferenceMovedPtsRecoversPendingNotifySettings(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const peerIDBase = int64(1_900_000_000)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x0a, 0x0a, 0x0a, 0x0a}
	s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299813", authKeyID, peerIDBase, settingCount, settingCount, base)
	first, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Add(time.Minute).Unix()),
	})
	if err != nil {
		t.Fatalf("get first notification settings page: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first page = %T, want updates.differenceSlice", first)
	}
	ctx := context.Background()
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	if _, err := dbConn.Exec(ctx, `UPDATE update_state SET pts = pts + 1 WHERE user_id = $1`, ownerID); err != nil {
		t.Fatalf("advance PTS before the settings stream finishes: %v", err)
	}
	seen := make(map[int64]bool, settingCount)
	for _, peerID := range notifySettingsPeerIDs(firstSlice.OtherUpdates) {
		seen[peerID] = true
	}
	continuation := firstSlice.IntermediateState
	continuation.Pts++
	for range 3 {
		result, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
			Pts: continuation.Pts, Qts: continuation.Qts, Date: continuation.Date,
		})
		if err != nil {
			t.Fatalf("recover pending settings after PTS moved: %v", err)
		}
		var updates []tg.UpdateClass
		finished := false
		switch response := result.(type) {
		case *tg.UpdatesDifferenceSlice:
			updates, continuation = response.OtherUpdates, response.IntermediateState
		case *tg.UpdatesDifference:
			updates, continuation = response.OtherUpdates, response.State
			finished = true
		default:
			t.Fatalf("pending settings recovery = %T, want difference or slice", result)
		}
		if continuation.Pts != initialState.Pts+1 || continuation.Qts != initialState.Qts {
			t.Fatalf("settings recovery changed pts/qts to %d/%d, want %d/%d", continuation.Pts, continuation.Qts, initialState.Pts+1, initialState.Qts)
		}
		for _, peerID := range notifySettingsPeerIDs(updates) {
			seen[peerID] = true
		}
		if finished {
			if len(seen) != settingCount {
				t.Fatalf("PTS-moved recovery returned %d distinct peers, want all %d settings", len(seen), settingCount)
			}
			return
		}
	}
	t.Fatal("PTS-moved settings recovery did not finish within three pages")
}

func TestGetDifferencePaginatesNotifySettingsAcrossTimestampTies(t *testing.T) {
	t.Parallel()
	const settingCount = 1_101
	const peerIDBase = int64(1_100_000_000)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x02, 0x02, 0x02, 0x02}
	s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299802", authKeyID, peerIDBase, settingCount, settingCount, base)
	ctx := context.Background()
	assertUnchangedCounters := func(state tg.UpdatesState, page string) {
		if state.Pts != initialState.Pts || state.Qts != initialState.Qts {
			t.Fatalf("%s state advanced pts/qts to %d/%d, want %d/%d", page, state.Pts, state.Qts, initialState.Pts, initialState.Qts)
		}
	}
	firstRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Add(time.Minute).Unix()),
	}
	first, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, firstRequest)
	if err != nil {
		t.Fatalf("get first tied notification settings difference: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice", first)
	}
	firstIDs := notifySettingsPeerIDs(firstSlice.OtherUpdates)
	if len(firstIDs) != maxDiffEventsCount {
		t.Fatalf("first slice carried %d notification settings, want %d", len(firstIDs), maxDiffEventsCount)
	}
	assertUnchangedCounters(firstSlice.IntermediateState, "first tied page")
	seen := make(map[int64]bool, settingCount)
	for _, peerID := range firstIDs {
		seen[peerID] = true
	}
	firstState := firstSlice.IntermediateState
	secondRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: firstState.Pts, Qts: firstState.Qts, Date: firstState.Date,
	}
	second, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, secondRequest)
	if err != nil {
		t.Fatalf("get second tied notification settings page: %v", err)
	}
	secondSlice, ok := second.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("second tied page = %T, want updates.differenceSlice", second)
	}
	secondIDs := notifySettingsPeerIDs(secondSlice.OtherUpdates)
	if len(secondIDs) != maxDiffEventsCount {
		t.Fatalf("second tied page carried %d notification settings, want %d", len(secondIDs), maxDiffEventsCount)
	}
	for _, peerID := range secondIDs {
		if seen[peerID] {
			t.Fatalf("timestamp-tied continuation repeated peer %d", peerID)
		}
		seen[peerID] = true
	}
	secondState := secondSlice.IntermediateState
	assertUnchangedCounters(secondState, "second tied page")
	if secondState.Date == firstState.Date {
		t.Fatalf("timestamp-tied continuation reused page state date %d", secondState.Date)
	}

	// The second response is dropped. Retrying the state that requested it must
	// replay the first page instead of treating that stale state as its ack.
	retried, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, secondRequest)
	if err != nil {
		t.Fatalf("retry dropped tied notification page: %v", err)
	}
	retrySlice, ok := retried.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("stale tied retry = %T, want updates.differenceSlice", retried)
	}
	if retryIDs := notifySettingsPeerIDs(retrySlice.OtherUpdates); !slices.Equal(retryIDs, firstIDs) {
		t.Fatalf("stale tied retry peers = %v, want replayed page %v", retryIDs, firstIDs)
	}
	if retrySlice.IntermediateState.Date == secondState.Date {
		t.Fatalf("replayed tied page reused later page state date %d", secondState.Date)
	}
	assertUnchangedCounters(retrySlice.IntermediateState, "replayed tied page")
	seen = make(map[int64]bool, settingCount)
	for _, peerID := range firstIDs {
		seen[peerID] = true
	}

	third, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: retrySlice.IntermediateState.Pts, Qts: retrySlice.IntermediateState.Qts, Date: retrySlice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("continue tied notification replay: %v", err)
	}
	thirdSlice, ok := third.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("third tied page = %T, want updates.differenceSlice", third)
	}
	assertUnchangedCounters(thirdSlice.IntermediateState, "third tied page")
	if thirdSlice.IntermediateState.Date == retrySlice.IntermediateState.Date || thirdSlice.IntermediateState.Date == secondState.Date {
		t.Fatalf("third tied page reused an earlier page date %d", thirdSlice.IntermediateState.Date)
	}
	for _, peerID := range notifySettingsPeerIDs(thirdSlice.OtherUpdates) {
		if seen[peerID] {
			t.Fatalf("replayed timestamp-tied continuation repeated peer %d", peerID)
		}
		seen[peerID] = true
	}
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	const markerPeerID = peerIDBase + 1
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO cloud_drafts (owner_id, peer_type, peer_id, message, no_webpage, reply_to_msg_id, updated_at)
		VALUES ($1, 1, $2, 'final-page draft', false, NULL, $3)`, ownerID, markerPeerID, base); err != nil {
		t.Fatalf("seed final-page draft: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO cloud_draft_sync (owner_id, peer_type, peer_id, changed_at)
		VALUES ($1, 1, $2, $3)`, ownerID, markerPeerID, base); err != nil {
		t.Fatalf("seed final-page draft marker: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO user_dialog_unread_marks (owner_id, peer_type, peer_id, unread, changed_at)
		VALUES ($1, 1, $2, true, $3)`, ownerID, markerPeerID, base); err != nil {
		t.Fatalf("seed final-page unread marker: %v", err)
	}
	finalRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: thirdSlice.IntermediateState.Pts, Qts: thirdSlice.IntermediateState.Qts, Date: thirdSlice.IntermediateState.Date,
	}
	last, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, finalRequest)
	if err != nil {
		t.Fatalf("finish tied notification replay: %v", err)
	}
	difference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("final tied continuation = %T, want updates.difference", last)
	}
	assertUnchangedCounters(difference.State, "final tied page")
	finalIDs := notifySettingsPeerIDs(difference.OtherUpdates)
	if len(finalIDs) != settingCount-2*maxDiffEventsCount {
		t.Fatalf("final tied page carried %d notification settings, want %d", len(finalIDs), settingCount-2*maxDiffEventsCount)
	}
	for _, peerID := range finalIDs {
		if seen[peerID] {
			t.Fatalf("final timestamp-tied continuation repeated peer %d", peerID)
		}
		seen[peerID] = true
	}
	if len(seen) != settingCount {
		t.Fatalf("recovered %d distinct tied peers, want all %d", len(seen), settingCount)
	}

	// The final response is dropped. Retrying the last acknowledged state must
	// restart from the saved overlap and eventually deliver every tied setting.
	retry, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, finalRequest)
	if err != nil {
		t.Fatalf("retry dropped final tied page: %v", err)
	}
	var firstRetryUpdates []tg.UpdateClass
	switch first := retry.(type) {
	case *tg.UpdatesDifferenceSlice:
		firstRetryUpdates = first.OtherUpdates
	case *tg.UpdatesDifference:
		firstRetryUpdates = first.OtherUpdates
	default:
		t.Fatalf("first final-page retry = %T, want difference or slice", retry)
	}
	var firstRetryDraft bool
	var firstRetryUnreadMark bool
	for _, update := range firstRetryUpdates {
		switch update.(type) {
		case *tg.UpdateDraftMessage:
			firstRetryDraft = true
		case *tg.UpdateDialogUnreadMark:
			firstRetryUnreadMark = true
		}
	}
	if !firstRetryDraft || !firstRetryUnreadMark {
		t.Fatalf("first final-page retry carried draft=%v unread-mark=%v, want both", firstRetryDraft, firstRetryUnreadMark)
	}
	recovered := make(map[int64]bool, settingCount)
	var recoveredDraft bool
	var recoveredUnreadMark bool
	collectRetry := func(updates []tg.UpdateClass) {
		for _, raw := range updates {
			switch raw.(type) {
			case *tg.UpdateDraftMessage:
				recoveredDraft = true
			case *tg.UpdateDialogUnreadMark:
				recoveredUnreadMark = true
			}
		}
		for _, peerID := range notifySettingsPeerIDs(updates) {
			if recovered[peerID] {
				t.Fatalf("final-page retry repeated notification settings peer %d", peerID)
			}
			recovered[peerID] = true
		}
	}
	var finished bool
	var retryFinalState tg.UpdatesState
	for page := range 5 {
		switch next := retry.(type) {
		case *tg.UpdatesDifferenceSlice:
			collectRetry(next.OtherUpdates)
			retry, err = api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
				Pts: next.IntermediateState.Pts, Qts: next.IntermediateState.Qts, Date: next.IntermediateState.Date,
			})
			if err != nil {
				t.Fatalf("continue final-page retry at page %d: %v", page+1, err)
			}
		case *tg.UpdatesDifference:
			collectRetry(next.OtherUpdates)
			retryFinalState = next.State
			finished = true
		default:
			t.Fatalf("final-page retry = %T, want difference or slice", retry)
		}
		if finished {
			break
		}
	}
	if !finished {
		t.Fatal("final-page retry did not finish within five pages")
	}
	if len(recovered) != settingCount {
		t.Fatalf("final-page retry recovered %d distinct peers, want all %d", len(recovered), settingCount)
	}
	if !recoveredDraft || !recoveredUnreadMark {
		t.Fatalf("final-page retry recovered draft=%v unread-mark=%v, want both", recoveredDraft, recoveredUnreadMark)
	}
	ack, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: retryFinalState.Pts, Qts: retryFinalState.Qts, Date: retryFinalState.Date,
	})
	if err != nil {
		t.Fatalf("acknowledge final tied page: %v", err)
	}
	switch next := ack.(type) {
	case *tg.UpdatesDifferenceEmpty:
	case *tg.UpdatesDifference:
		if ids := notifySettingsPeerIDs(next.OtherUpdates); len(ids) > 0 {
			t.Fatalf("final-page acknowledgement replayed %d notification settings", len(ids))
		}
	default:
		t.Fatalf("final-page acknowledgement = %T, want empty or difference", ack)
	}
}

func TestGetDifferenceDroppedDateStreamSliceRetainsNotifySettingsResume(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const markerBurstCount = 501
	const groupAPeerIDBase = int64(1_900_000_000)
	const groupBPeerIDBase = int64(2_000_000_000)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	settingsAt := base.Add(time.Minute)
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x05, 0x05, 0x05, 0x05}
	s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299805", authKeyID, 1_500_000_000, settingCount, settingCount, settingsAt)
	ctx := context.Background()
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	for _, group := range []struct {
		peerIDBase int64
		changedAt  time.Time
		spaced     bool
	}{
		{peerIDBase: groupAPeerIDBase, changedAt: base},
		{peerIDBase: groupBPeerIDBase, changedAt: base.Add(-time.Minute), spaced: true},
	} {
		if _, err := dbConn.Exec(ctx, `
			INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message)
			SELECT $1, 1, $2 + n, 0 FROM generate_series(1, $3::integer) AS peers(n)`, ownerID, group.peerIDBase, markerBurstCount); err != nil {
			t.Fatalf("seed date-stream dialogs: %v", err)
		}
		markerTime := `$4::timestamptz`
		if group.spaced {
			markerTime += ` + n * interval '1 second'`
		}
		for _, query := range []string{
			`INSERT INTO cloud_drafts (owner_id, peer_type, peer_id, message, no_webpage, reply_to_msg_id, updated_at)
			 SELECT $1, 1, $2 + n, 'resume marker', false, NULL, ` + markerTime + `
			 FROM generate_series(1, $3::integer) AS peers(n)`,
			`INSERT INTO cloud_draft_sync (owner_id, peer_type, peer_id, changed_at)
			 SELECT $1, 1, $2 + n, ` + markerTime + `
			 FROM generate_series(1, $3::integer) AS peers(n)`,
			`INSERT INTO user_dialog_unread_marks (owner_id, peer_type, peer_id, unread, changed_at)
			 SELECT $1, 1, $2 + n, true, ` + markerTime + `
			 FROM generate_series(1, $3::integer) AS peers(n)`,
		} {
			if _, err := dbConn.Exec(ctx, query, ownerID, group.peerIDBase, markerBurstCount, group.changedAt); err != nil {
				t.Fatalf("seed date-stream markers: %v", err)
			}
		}
	}
	collectPeers := func(updates []tg.UpdateClass) (map[int64]bool, map[int64]bool) {
		draftPeers := make(map[int64]bool)
		unreadPeers := make(map[int64]bool)
		for _, raw := range updates {
			switch update := raw.(type) {
			case *tg.UpdateDraftMessage:
				peer, ok := update.Peer.(*tg.PeerUser)
				if !ok {
					t.Fatalf("draft peer = %T, want *tg.PeerUser", update.Peer)
				}
				draftPeers[peer.UserID] = true
			case *tg.UpdateDialogUnreadMark:
				peer, ok := update.Peer.(*tg.DialogPeer)
				if !ok {
					t.Fatalf("unread-mark peer = %T, want *tg.DialogPeer", update.Peer)
				}
				user, ok := peer.Peer.(*tg.PeerUser)
				if !ok {
					t.Fatalf("unread-mark peer user = %T, want *tg.PeerUser", peer.Peer)
				}
				unreadPeers[user.UserID] = true
			}
		}
		return draftPeers, unreadPeers
	}
	initialRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(settingsAt.Add(time.Minute).Unix()),
	}
	first, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, initialRequest)
	if err != nil {
		t.Fatalf("get first notification settings page: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice", first)
	}
	if got := len(notifySettingsPeerIDs(firstSlice.OtherUpdates)); got != maxDiffEventsCount {
		t.Fatalf("first page carried %d notification settings, want %d", got, maxDiffEventsCount)
	}
	firstDrafts, firstUnread := collectPeers(firstSlice.OtherUpdates)
	if firstDrafts[groupBPeerIDBase+1] || firstUnread[groupBPeerIDBase+1] {
		t.Fatal("first page unexpectedly included the oldest date markers")
	}

	secondRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: firstSlice.IntermediateState.Pts, Qts: firstSlice.IntermediateState.Qts, Date: firstSlice.IntermediateState.Date,
	}
	second, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, secondRequest)
	if err != nil {
		t.Fatalf("get final notification settings page: %v", err)
	}
	secondSlice, ok := second.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("second difference = %T, want updates.differenceSlice while date markers remain", second)
	}
	if got := len(notifySettingsPeerIDs(secondSlice.OtherUpdates)); got != settingCount-maxDiffEventsCount {
		t.Fatalf("second page carried %d notification settings, want %d", got, settingCount-maxDiffEventsCount)
	}
	secondDrafts, secondUnread := collectPeers(secondSlice.OtherUpdates)
	if len(secondDrafts) != maxDiffEventsCount || len(secondUnread) != maxDiffEventsCount {
		t.Fatalf("second page carried drafts=%d unread=%d, want %d each", len(secondDrafts), len(secondUnread), maxDiffEventsCount)
	}
	thirdRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: secondSlice.IntermediateState.Pts, Qts: secondSlice.IntermediateState.Qts, Date: secondSlice.IntermediateState.Date,
	}
	dropped, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, thirdRequest)
	if err != nil {
		t.Fatalf("get date-stream continuation whose reply is dropped: %v", err)
	}
	droppedSlice, ok := dropped.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("dropped date-stream response = %T, want updates.differenceSlice", dropped)
	}
	droppedDrafts, droppedUnread := collectPeers(droppedSlice.OtherUpdates)
	if !droppedDrafts[groupBPeerIDBase+1] || !droppedUnread[groupBPeerIDBase+1] {
		t.Fatalf("dropped slice omitted the newly visible date markers: draft=%v unread=%v", droppedDrafts[groupBPeerIDBase+1], droppedUnread[groupBPeerIDBase+1])
	}

	retried, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, thirdRequest)
	if err != nil {
		t.Fatalf("retry dropped date-stream continuation: %v", err)
	}
	var retryUpdates []tg.UpdateClass
	switch next := retried.(type) {
	case *tg.UpdatesDifferenceSlice:
		retryUpdates = next.OtherUpdates
	case *tg.UpdatesDifference:
		retryUpdates = next.OtherUpdates
	default:
		t.Fatalf("date-stream retry = %T, want difference or slice", retried)
	}
	retryDrafts, retryUnread := collectPeers(retryUpdates)
	if !retryDrafts[groupBPeerIDBase+1] || !retryUnread[groupBPeerIDBase+1] {
		t.Fatalf("retry skipped the dropped date markers: draft=%v unread=%v", retryDrafts[groupBPeerIDBase+1], retryUnread[groupBPeerIDBase+1])
	}
}

func TestGetDifferenceDroppedNotifySettingsPageRestartsFromStaleState(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const splitAt = 299
	const peerIDBase = int64(1_200_000_000)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x03, 0x03, 0x03, 0x03}
	s, _, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299803", authKeyID, peerIDBase, settingCount, splitAt, base)
	staleRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Add(59 * time.Second).Unix()),
	}
	first, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, staleRequest)
	if err != nil {
		t.Fatalf("get first notification settings difference: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice", first)
	}
	if firstSlice.IntermediateState.Date == staleRequest.Date {
		t.Fatalf("first page returned request date %d without an acknowledgement", staleRequest.Date)
	}
	if firstSlice.IntermediateState.Pts != initialState.Pts || firstSlice.IntermediateState.Qts != initialState.Qts {
		t.Fatalf("first page advanced pts/qts to %d/%d, want %d/%d", firstSlice.IntermediateState.Pts, firstSlice.IntermediateState.Qts, initialState.Pts, initialState.Qts)
	}
	firstIDs := notifySettingsPeerIDs(firstSlice.OtherUpdates)

	// The first reply is lost, so the client asks again from its old state.
	retried, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, staleRequest)
	if err != nil {
		t.Fatalf("retry lost notification settings page: %v", err)
	}
	retrySlice, ok := retried.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("stale retry = %T, want the original updates.differenceSlice", retried)
	}
	if retryIDs := notifySettingsPeerIDs(retrySlice.OtherUpdates); !slices.Equal(retryIDs, firstIDs) {
		t.Fatalf("stale retry peers = %v, want replayed page %v", retryIDs, firstIDs)
	}

	last, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: retrySlice.IntermediateState.Pts, Qts: retrySlice.IntermediateState.Qts, Date: retrySlice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("continue after replaying lost page: %v", err)
	}
	difference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("post-retry continuation = %T, want updates.difference", last)
	}
	seen := make(map[int64]bool, settingCount)
	for _, peerID := range append(firstIDs, notifySettingsPeerIDs(difference.OtherUpdates)...) {
		seen[peerID] = true
	}
	if len(seen) != settingCount {
		t.Fatalf("replayed stream recovered %d distinct peers, want all %d", len(seen), settingCount)
	}
}

func TestGetDifferenceDroppedSecretChatReplyRetainsNotifySettingsResume(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const peerIDBase = int64(1_400_000_000)
	base := time.Now().Truncate(time.Second).Add(-time.Minute)
	now := func() time.Time { return base.Add(time.Minute) }
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x05, 0x05, 0x05, 0x05}
	s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299805", authKeyID, peerIDBase, settingCount, settingCount, base)
	ctx := context.Background()
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	if _, err := dbConn.Exec(ctx, `UPDATE update_state SET date = $2 WHERE user_id = $1`, ownerID, base); err != nil {
		t.Fatalf("set initial update-state date: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299806")
	if err != nil {
		t.Fatalf("create secret-chat peer: %v", err)
	}
	getDifference := func(req *tg.UpdatesGetDifferenceRequest) (any, error) {
		return api.GetDifferenceForTestWithAuthKeyAndNow(s, ownerID, authKeyID, now, req)
	}

	first, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Unix()),
	})
	if err != nil {
		t.Fatalf("get first notification settings page: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first page = %T, want updates.differenceSlice", first)
	}
	if got := len(notifySettingsPeerIDs(firstSlice.OtherUpdates)); got != maxDiffEventsCount {
		t.Fatalf("first page carried %d notification settings, want %d", got, maxDiffEventsCount)
	}
	if firstSlice.IntermediateState.Date != int(base.Unix())+1 {
		t.Fatalf("first page Date = %d, want T+1 (%d)", firstSlice.IntermediateState.Date, int(base.Unix())+1)
	}

	last, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: firstSlice.IntermediateState.Pts, Qts: firstSlice.IntermediateState.Qts, Date: firstSlice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("get final notification settings page: %v", err)
	}
	lastDifference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("final settings page = %T, want updates.difference", last)
	}
	if got := len(notifySettingsPeerIDs(lastDifference.OtherUpdates)); got != settingCount-maxDiffEventsCount {
		t.Fatalf("final page carried %d notification settings, want %d", got, settingCount-maxDiffEventsCount)
	}
	if lastDifference.State.Date != int(base.Unix())+2 {
		t.Fatalf("final settings Date = %d, want T+2 (%d)", lastDifference.State.Date, int(base.Unix())+2)
	}

	chat, _, err := s.CreateSecretChatRequest(ctx, ownerID, peer.ID, []byte("g-a"), []byte("hash"), 991805, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create secret chat: %v", err)
	}
	chatDate := base.Add(500 * time.Millisecond)
	if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, chat.ID, chatDate); err != nil {
		t.Fatalf("set secret-chat date within the acknowledged second: %v", err)
	}
	secretChatRequest := &tg.UpdatesGetDifferenceRequest{
		Pts: lastDifference.State.Pts, Qts: lastDifference.State.Qts, Date: lastDifference.State.Date,
	}
	dropped, err := getDifference(secretChatRequest)
	if err != nil {
		t.Fatalf("get secret-chat lifecycle reply that is dropped: %v", err)
	}
	droppedDifference, ok := dropped.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("secret-chat response = %T, want updates.difference", dropped)
	}
	if !hasEncryptionUpdateForChat(droppedDifference.OtherUpdates, chat.ID) {
		t.Fatalf("secret-chat response omitted chat %d", chat.ID)
	}

	retry, err := getDifference(secretChatRequest)
	if err != nil {
		t.Fatalf("retry dropped secret-chat lifecycle reply: %v", err)
	}
	var retryUpdates []tg.UpdateClass
	switch result := retry.(type) {
	case *tg.UpdatesDifference:
		retryUpdates = result.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		retryUpdates = result.OtherUpdates
	default:
		t.Fatalf("secret-chat retry = %T, want difference or slice", retry)
	}
	if !hasEncryptionUpdateForChat(retryUpdates, chat.ID) {
		t.Fatalf("retry skipped secret chat %d after the first reply was dropped", chat.ID)
	}
	laterChat, _, err := s.CreateSecretChatRequest(ctx, ownerID, peer.ID, []byte("later-g-a"), []byte("later-hash"), 991806, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create later secret chat before acknowledging the first reply: %v", err)
	}
	laterChatDate := base.Add(750 * time.Millisecond)
	if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, laterChat.ID, laterChatDate); err != nil {
		t.Fatalf("set later secret-chat date within the same second: %v", err)
	}
	var acknowledgedState tg.UpdatesState
	switch result := retry.(type) {
	case *tg.UpdatesDifference:
		acknowledgedState = result.State
	case *tg.UpdatesDifferenceSlice:
		acknowledgedState = result.IntermediateState
	}
	acknowledged, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: acknowledgedState.Pts, Qts: acknowledgedState.Qts, Date: acknowledgedState.Date,
	})
	if err != nil {
		t.Fatalf("acknowledge secret-chat lifecycle reply: %v", err)
	}
	var acknowledgedUpdates []tg.UpdateClass
	acknowledgedDate := 0
	switch result := acknowledged.(type) {
	case *tg.UpdatesDifference:
		acknowledgedUpdates = result.OtherUpdates
		acknowledgedDate = result.State.Date
	case *tg.UpdatesDifferenceSlice:
		acknowledgedUpdates = result.OtherUpdates
		acknowledgedDate = result.IntermediateState.Date
	case *tg.UpdatesDifferenceEmpty:
		acknowledgedDate = result.Date
	default:
		t.Fatalf("secret-chat acknowledgement = %T, want difference, slice, or empty", acknowledged)
	}
	if acknowledgedDate < acknowledgedState.Date {
		t.Fatalf("acknowledgement Date = %d, regressed behind presented state %d", acknowledgedDate, acknowledgedState.Date)
	}
	if hasEncryptionUpdateForChat(acknowledgedUpdates, chat.ID) {
		t.Fatalf("acknowledged secret-chat response repeated chat %d", chat.ID)
	}
	if !hasEncryptionUpdateForChat(acknowledgedUpdates, laterChat.ID) {
		t.Fatalf("acknowledging the first secret-chat reply skipped later same-second chat %d at %s", laterChat.ID, laterChatDate)
	}

	tiedChat, _, err := s.CreateSecretChatRequest(ctx, ownerID, peer.ID, []byte("tied-g-a"), []byte("tied-hash"), 991807, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create timestamp-tied secret chat: %v", err)
	}
	if tiedChat.ID <= laterChat.ID {
		t.Fatalf("timestamp-tied secret chat ID = %d, want greater than prior ID %d", tiedChat.ID, laterChat.ID)
	}
	if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, tiedChat.ID, laterChatDate); err != nil {
		t.Fatalf("set timestamp-tied secret-chat date: %v", err)
	}
	var acknowledgedNextState tg.UpdatesState
	switch result := acknowledged.(type) {
	case *tg.UpdatesDifference:
		acknowledgedNextState = result.State
	case *tg.UpdatesDifferenceSlice:
		acknowledgedNextState = result.IntermediateState
	default:
		t.Fatalf("secret-chat acknowledgement state = %T, want difference or slice", acknowledged)
	}
	continued, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: acknowledgedNextState.Pts, Qts: acknowledgedNextState.Qts, Date: acknowledgedNextState.Date,
	})
	if err != nil {
		t.Fatalf("continue after acknowledging later same-second secret chat: %v", err)
	}
	var continuedUpdates []tg.UpdateClass
	var continuedState tg.UpdatesState
	switch result := continued.(type) {
	case *tg.UpdatesDifference:
		continuedUpdates = result.OtherUpdates
		continuedState = result.State
	case *tg.UpdatesDifferenceSlice:
		continuedUpdates = result.OtherUpdates
		continuedState = result.IntermediateState
	default:
		t.Fatalf("timestamp-tied secret-chat continuation = %T, want difference or slice", continued)
	}
	if hasEncryptionUpdateForChat(continuedUpdates, laterChat.ID) {
		t.Fatalf("timestamp-tied continuation repeated secret chat %d", laterChat.ID)
	}
	if !hasEncryptionUpdateForChat(continuedUpdates, tiedChat.ID) {
		t.Fatalf("timestamp-tied continuation skipped higher-ID secret chat %d", tiedChat.ID)
	}
	empty, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: continuedState.Pts, Qts: continuedState.Qts, Date: continuedState.Date,
	})
	if err != nil {
		t.Fatalf("poll after acknowledging timestamp-tied secret chat: %v", err)
	}
	emptyDifference, ok := empty.(*tg.UpdatesDifferenceEmpty)
	if !ok {
		t.Fatalf("empty secret-chat poll = %T, want updates.differenceEmpty", empty)
	}
	delayedChat, _, err := s.CreateSecretChatRequest(ctx, ownerID, peer.ID, []byte("delayed-g-a"), []byte("delayed-hash"), 991808, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create delayed-commit secret chat: %v", err)
	}
	delayedChatDate := base.Add(900 * time.Millisecond)
	if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, delayedChat.ID, delayedChatDate); err != nil {
		t.Fatalf("set delayed-commit secret-chat date below the returned Date: %v", err)
	}
	lateCommit, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: continuedState.Pts, Qts: continuedState.Qts, Date: emptyDifference.Date,
	})
	if err != nil {
		t.Fatalf("poll after delayed secret-chat commit: %v", err)
	}
	var lateCommitUpdates []tg.UpdateClass
	switch result := lateCommit.(type) {
	case *tg.UpdatesDifference:
		lateCommitUpdates = result.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		lateCommitUpdates = result.OtherUpdates
	default:
		t.Fatalf("delayed secret-chat poll = %T, want difference or slice", lateCommit)
	}
	if !hasEncryptionUpdateForChat(lateCommitUpdates, delayedChat.ID) {
		t.Fatalf("delayed secret chat %d at %s was skipped below returned Date %d", delayedChat.ID, delayedChatDate, emptyDifference.Date)
	}
}

func TestGetDifferenceFindsSecretChatCommittedBehindAcknowledgedWatermark(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const peerIDBase = int64(1_500_000_000)
	base := time.Now().Truncate(time.Second).Add(-time.Minute)
	now := func() time.Time { return base.Add(time.Minute) }
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x06, 0x06, 0x06, 0x06}
	s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299806", authKeyID, peerIDBase, settingCount, settingCount, base)
	ctx := context.Background()
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	if _, err := dbConn.Exec(ctx, `UPDATE update_state SET date = $2 WHERE user_id = $1`, ownerID, base); err != nil {
		t.Fatalf("set initial update-state date: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299807")
	if err != nil {
		t.Fatalf("create secret-chat peer: %v", err)
	}
	getDifference := func(req *tg.UpdatesGetDifferenceRequest) (any, error) {
		return api.GetDifferenceForTestWithAuthKeyAndNow(s, ownerID, authKeyID, now, req)
	}

	first, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Unix()),
	})
	if err != nil {
		t.Fatalf("get first notification settings page: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first page = %T, want updates.differenceSlice", first)
	}
	last, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: firstSlice.IntermediateState.Pts, Qts: firstSlice.IntermediateState.Qts, Date: firstSlice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("get final notification settings page: %v", err)
	}
	lastDifference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("final settings page = %T, want updates.difference", last)
	}

	// Reserve B's ID and write its older timestamp, but keep its transaction
	// open while C is committed and acknowledged by getDifference.
	lateTx, err := dbConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin delayed secret-chat transaction: %v", err)
	}
	var lateID int64
	if err := lateTx.QueryRow(ctx, `SELECT nextval('secret_chats_id_seq')`).Scan(&lateID); err != nil {
		t.Fatalf("reserve delayed secret-chat ID: %v", err)
	}
	lateChatID := int32(lateID) //nolint:gosec // test ID from the int32 sequence
	lateChatDate := base.Add(100 * time.Millisecond)
	if _, err := lateTx.Exec(ctx, `
		INSERT INTO secret_chats (id, admin_id, participant_id, state, g_a_hash, g_a, random_id, date)
		VALUES ($1, $2, $3, 'requested', $4, $5, 0, $6)`, lateChatID, peer.ID, ownerID, []byte("late-hash"), []byte("late-g-a"), lateChatDate); err != nil {
		t.Fatalf("insert delayed secret chat: %v", err)
	}

	newerChat, _, err := s.CreateSecretChatRequest(ctx, peer.ID, ownerID, []byte("newer-g-a"), []byte("newer-hash"), 991809, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create newer secret chat: %v", err)
	}
	newerChatDate := base.Add(900 * time.Millisecond)
	dateConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to set newer secret-chat date: %v", err)
	}
	t.Cleanup(func() {
		if err := dateConn.Close(ctx); err != nil {
			t.Errorf("close newer secret-chat date connection: %v", err)
		}
	})
	if _, err := dateConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, newerChat.ID, newerChatDate); err != nil {
		t.Fatalf("set newer secret-chat date: %v", err)
	}

	newer, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: lastDifference.State.Pts, Qts: lastDifference.State.Qts, Date: lastDifference.State.Date,
	})
	if err != nil {
		t.Fatalf("get newer secret-chat lifecycle reply: %v", err)
	}
	newerDifference, ok := newer.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("newer secret-chat response = %T, want updates.difference", newer)
	}
	if !hasEncryptionUpdateForChat(newerDifference.OtherUpdates, newerChat.ID) {
		t.Fatalf("newer secret-chat response omitted chat %d", newerChat.ID)
	}
	if hasEncryptionUpdateForChat(newerDifference.OtherUpdates, lateChatID) {
		t.Fatalf("newer secret-chat response exposed uncommitted chat %d", lateChatID)
	}

	acknowledged, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: newerDifference.State.Pts, Qts: newerDifference.State.Qts, Date: newerDifference.State.Date,
	})
	if err != nil {
		t.Fatalf("acknowledge newer secret-chat lifecycle reply: %v", err)
	}
	acknowledgedEmpty, ok := acknowledged.(*tg.UpdatesDifferenceEmpty)
	if !ok {
		t.Fatalf("newer secret-chat acknowledgement = %T, want updates.differenceEmpty", acknowledged)
	}
	if err := lateTx.Commit(ctx); err != nil {
		t.Fatalf("commit older secret-chat transaction after acknowledgement: %v", err)
	}

	lateCommit, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: newerDifference.State.Pts, Qts: newerDifference.State.Qts, Date: acknowledgedEmpty.Date,
	})
	if err != nil {
		t.Fatalf("poll after older secret-chat commit: %v", err)
	}
	var lateCommitUpdates []tg.UpdateClass
	switch result := lateCommit.(type) {
	case *tg.UpdatesDifference:
		lateCommitUpdates = result.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		lateCommitUpdates = result.OtherUpdates
	default:
		t.Fatalf("older secret-chat poll = %T, want difference or slice", lateCommit)
	}
	if !hasEncryptionUpdateForChat(lateCommitUpdates, lateChatID) {
		t.Fatalf("late-committed secret chat %d at %s was skipped behind acknowledged chat %d at %s", lateChatID, lateChatDate, newerChat.ID, newerChatDate)
	}
	if hasEncryptionUpdateForChat(lateCommitUpdates, newerChat.ID) {
		t.Fatalf("late-commit overlap repeated acknowledged secret chat %d", newerChat.ID)
	}

	var lateCommitState tg.UpdatesState
	switch result := lateCommit.(type) {
	case *tg.UpdatesDifference:
		lateCommitState = result.State
	case *tg.UpdatesDifferenceSlice:
		lateCommitState = result.IntermediateState
	}
	afterLateAck, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: lateCommitState.Pts, Qts: lateCommitState.Qts, Date: lateCommitState.Date,
	})
	if err != nil {
		t.Fatalf("acknowledge late-committed secret chat: %v", err)
	}
	var afterLateAckUpdates []tg.UpdateClass
	switch result := afterLateAck.(type) {
	case *tg.UpdatesDifference:
		afterLateAckUpdates = result.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		afterLateAckUpdates = result.OtherUpdates
	case *tg.UpdatesDifferenceEmpty:
	default:
		t.Fatalf("post-ack secret-chat poll = %T, want difference, slice, or empty", afterLateAck)
	}
	if countEncryptionUpdatesInDifference(afterLateAckUpdates) != 0 {
		t.Fatalf("acknowledged overlap repeated UpdateEncryption: %#v", afterLateAckUpdates)
	}
}

func TestGetDifferenceReplaysSecretChatAfterLongOfflineInterval(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const peerIDBase = int64(1_600_000_000)
	base := time.Now().Truncate(time.Second)
	currentTime := base
	now := func() time.Time { return currentTime }
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x07, 0x07, 0x07, 0x07}
	s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299808", authKeyID, peerIDBase, settingCount, settingCount, base)
	ctx := context.Background()
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	if _, err := dbConn.Exec(ctx, `UPDATE update_state SET date = $2 WHERE user_id = $1`, ownerID, base); err != nil {
		t.Fatalf("set initial update-state date: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551299809")
	if err != nil {
		t.Fatalf("create secret-chat peer: %v", err)
	}
	getDifference := func(req *tg.UpdatesGetDifferenceRequest) (any, error) {
		return api.GetDifferenceForTestWithAuthKeyAndNow(s, ownerID, authKeyID, now, req)
	}

	first, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Unix()),
	})
	if err != nil {
		t.Fatalf("get first notification settings page: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first page = %T, want updates.differenceSlice", first)
	}
	if got := len(notifySettingsPeerIDs(firstSlice.OtherUpdates)); got != maxDiffEventsCount {
		t.Fatalf("first page carried %d notification settings, want %d", got, maxDiffEventsCount)
	}
	last, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: firstSlice.IntermediateState.Pts, Qts: firstSlice.IntermediateState.Qts, Date: firstSlice.IntermediateState.Date,
	})
	if err != nil {
		t.Fatalf("finish notification settings pagination: %v", err)
	}
	lastDifference, ok := last.(*tg.UpdatesDifference)
	if !ok {
		t.Fatalf("last settings page = %T, want updates.difference", last)
	}
	if got := len(notifySettingsPeerIDs(lastDifference.OtherUpdates)); got != settingCount-maxDiffEventsCount {
		t.Fatalf("last page carried %d notification settings, want %d", got, settingCount-maxDiffEventsCount)
	}
	reconnectState := lastDifference.State
	if reconnectState.Date != int(base.Unix())+2 {
		t.Fatalf("last settings page Date = %d, want T+2 (%d)", reconnectState.Date, int(base.Unix())+2)
	}

	currentTime = base.Add(2 * time.Minute)
	chat, _, err := s.CreateSecretChatRequest(ctx, peer.ID, ownerID, []byte("offline-g-a"), []byte("offline-hash"), 991809, store.RateLimitConfig{})
	if err != nil {
		t.Fatalf("create inbound secret chat while offline: %v", err)
	}
	chatDate := base.Add(2 * time.Minute)
	if _, err := dbConn.Exec(ctx, `UPDATE secret_chats SET date = $2 WHERE id = $1`, chat.ID, chatDate); err != nil {
		t.Fatalf("set offline secret-chat date: %v", err)
	}

	currentTime = base.Add(10 * time.Minute)
	reconnected, err := getDifference(&tg.UpdatesGetDifferenceRequest{
		Pts: reconnectState.Pts, Qts: reconnectState.Qts, Date: reconnectState.Date,
	})
	if err != nil {
		t.Fatalf("reconnect after long offline interval: %v", err)
	}
	var updates []tg.UpdateClass
	switch result := reconnected.(type) {
	case *tg.UpdatesDifference:
		updates = result.OtherUpdates
	case *tg.UpdatesDifferenceSlice:
		updates = result.OtherUpdates
	case *tg.UpdatesDifferenceEmpty:
	default:
		t.Fatalf("reconnected difference = %T, want difference, slice, or empty", reconnected)
	}
	if !hasEncryptionUpdateForChat(updates, chat.ID) {
		t.Fatalf("reconnect omitted inbound secret chat %d at %s after reconnecting at %s", chat.ID, chatDate, currentTime)
	}
}

func TestGetDifferenceNotifySettingsRestartFromOlderDateExpandsCutoff(t *testing.T) {
	t.Parallel()
	const settingCount = 599
	const splitAt = 299
	const peerIDBase = int64(1_300_000_000)
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	authKeyID := [8]byte{0x17, 0x26, 0x10, 0x01, 0x04, 0x04, 0x04, 0x04}
	s, dsn, ownerID, initialState := seedNotifySettingsPagination(t, "+15551299804", authKeyID, peerIDBase, settingCount, splitAt, base)
	ctx := context.Background()
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	const earlierPeerID = peerIDBase + settingCount + 1
	earlierChange := base.Add(-time.Second)
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message)
		VALUES ($1, 1, $2, 0)`, ownerID, earlierPeerID); err != nil {
		t.Fatalf("seed earlier notification settings dialog: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO user_notify_settings (owner_id, scope, peer_type, peer_id, changed_at)
		VALUES ($1, 1, 1, $2, $3)`, ownerID, earlierPeerID, earlierChange); err != nil {
		t.Fatalf("seed earlier notification setting: %v", err)
	}

	first, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: int(base.Add(time.Minute).Unix()),
	})
	if err != nil {
		t.Fatalf("get initial notification settings page: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("initial difference = %T, want updates.differenceSlice", first)
	}
	if firstIDs := notifySettingsPeerIDs(firstSlice.OtherUpdates); len(firstIDs) != maxDiffEventsCount || slices.Contains(firstIDs, earlierPeerID) {
		t.Fatalf("initial page carried %d notification settings and earlier peer present=%v, want %d and absent", len(firstIDs), slices.Contains(firstIDs, earlierPeerID), maxDiffEventsCount)
	}

	// The client restarts from an older state while this auth key has a newer
	// continuation cursor. The saved cutoff must not hide settings requested by
	// that older state.
	restarted, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
		Pts: initialState.Pts, Qts: initialState.Qts, Date: 0,
	})
	if err != nil {
		t.Fatalf("restart notification settings from older state: %v", err)
	}
	page, ok := restarted.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("restarted difference = %T, want updates.differenceSlice", restarted)
	}
	seen := make(map[int64]bool, settingCount+1)
	collect := func(updates []tg.UpdateClass) {
		for _, peerID := range notifySettingsPeerIDs(updates) {
			if seen[peerID] {
				t.Fatalf("restarted stream repeated notification settings peer %d", peerID)
			}
			seen[peerID] = true
		}
	}
	collect(page.OtherUpdates)
	var final *tg.UpdatesDifference
	for continuation := range 3 {
		result, err := api.GetDifferenceForTestWithAuthKey(s, ownerID, authKeyID, &tg.UpdatesGetDifferenceRequest{
			Pts: page.IntermediateState.Pts, Qts: page.IntermediateState.Qts, Date: page.IntermediateState.Date,
		})
		if err != nil {
			t.Fatalf("continue restarted notification settings page %d: %v", continuation+1, err)
		}
		switch next := result.(type) {
		case *tg.UpdatesDifferenceSlice:
			collect(next.OtherUpdates)
			page = next
		case *tg.UpdatesDifference:
			collect(next.OtherUpdates)
			final = next
		default:
			t.Fatalf("restarted continuation = %T, want difference or slice", result)
		}
		if final != nil {
			break
		}
	}
	if final == nil {
		t.Fatal("restarted notification settings stream did not finish within three pages")
	}
	if !seen[earlierPeerID] {
		t.Fatalf("restarted stream omitted earlier notification setting peer %d", earlierPeerID)
	}
	if len(seen) != settingCount+1 {
		t.Fatalf("restarted stream recovered %d distinct peers, want all %d settings", len(seen), settingCount+1)
	}
	if final.State.Date <= int(earlierChange.Unix()) {
		t.Fatalf("final date %d did not advance past earlier setting at %d", final.State.Date, earlierChange.Unix())
	}
}

func seedNotifySettingsPagination(
	t *testing.T,
	phone string,
	authKeyID [8]byte,
	peerIDBase int64,
	settingCount int,
	splitAt int,
	base time.Time,
) (*store.Store, string, int64, store.State) {
	t.Helper()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, phone)
	if err != nil {
		t.Fatalf("create notification settings owner: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}
	if err := s.SaveAuthKey(ctx, mtproto.AuthKeyIDInt64(authKeyID), []byte("notify settings test auth key")); err != nil {
		t.Fatalf("save pagination auth key: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message)
		SELECT $1, 1, $2 + n, 0 FROM generate_series(1, $3::integer) AS peers(n)`, owner.ID, peerIDBase, settingCount); err != nil {
		t.Fatalf("seed notification settings dialogs: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO user_notify_settings (owner_id, scope, peer_type, peer_id, changed_at)
		SELECT $1, 1, 1, $2 + n,
		       CASE WHEN n <= $4::integer THEN $3::timestamptz
		            ELSE $3::timestamptz + interval '59 seconds' END
		FROM generate_series(1, $5::integer) AS peers(n)`, owner.ID, peerIDBase, base, splitAt, settingCount); err != nil {
		t.Fatalf("seed notification settings recovery rows: %v", err)
	}
	state, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner update state: %v", err)
	}
	return s, dsn, owner.ID, state
}

func notifySettingsPeerIDs(updates []tg.UpdateClass) []int64 {
	var peerIDs []int64
	for _, raw := range updates {
		update, ok := raw.(*tg.UpdateNotifySettings)
		if !ok {
			continue
		}
		peer, ok := update.Peer.(*tg.NotifyPeer)
		if !ok {
			continue
		}
		user, ok := peer.Peer.(*tg.PeerUser)
		if ok {
			peerIDs = append(peerIDs, user.UserID)
		}
	}
	return peerIDs
}

func TestGetDifferencePaginatesDialogUnreadMarksBeyondPerStreamCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dsn := openStoreDSN(t)
	dbConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		if err := dbConn.Close(ctx); err != nil {
			t.Errorf("close test database connection: %v", err)
		}
	})
	owner, err := s.CreateUser(ctx, "+15551299711")
	if err != nil {
		t.Fatalf("create unread mark owner: %v", err)
	}
	if err := s.EnsureUpdateState(ctx, owner.ID); err != nil {
		t.Fatalf("ensure update state: %v", err)
	}
	base := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	const markCount = 1_101
	const peerIDBase = int64(2_000_000_000)
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO dialogs (owner_id, peer_type, peer_id, top_message)
		SELECT $1, 1, $2 + n, 0 FROM generate_series(1, 1101) AS peers(n)`, owner.ID, peerIDBase); err != nil {
		t.Fatalf("seed unread mark dialogs: %v", err)
	}
	if _, err := dbConn.Exec(ctx, `
		INSERT INTO user_dialog_unread_marks (owner_id, peer_type, peer_id, unread, changed_at)
		SELECT $1, 1, $2 + n, true, $3::timestamptz + n * interval '1 second'
		FROM generate_series(1, 1101) AS peers(n)`, owner.ID, peerIDBase, base); err != nil {
		t.Fatalf("seed unread mark recovery rows: %v", err)
	}
	state, err := s.StateWithoutChannelUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner update state: %v", err)
	}

	first, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
		Pts: state.Pts, Qts: state.Qts, Date: 0,
	})
	if err != nil {
		t.Fatalf("get first unread mark difference: %v", err)
	}
	firstSlice, ok := first.(*tg.UpdatesDifferenceSlice)
	if !ok {
		t.Fatalf("first difference = %T, want updates.differenceSlice while unread marks remain", first)
	}
	if len(firstSlice.OtherUpdates) != maxDiffEventsCount {
		t.Fatalf("first slice carried %d updates, want %d unread marks", len(firstSlice.OtherUpdates), maxDiffEventsCount)
	}
	if firstSlice.IntermediateState.Date != int(base.Add(501*time.Second).Unix()) {
		t.Fatalf("first slice date = %d, want first omitted unread mark timestamp %d", firstSlice.IntermediateState.Date, base.Add(501*time.Second).Unix())
	}
	seen := make(map[int64]bool, markCount)
	collectUnreadMarkPeers := func(updates []tg.UpdateClass) {
		for _, raw := range updates {
			update, ok := raw.(*tg.UpdateDialogUnreadMark)
			if !ok {
				continue
			}
			peer, ok := update.Peer.(*tg.DialogPeer)
			if !ok || !update.GetUnread() {
				t.Fatalf("unread mark difference update = %#v, want marked dialog peer", update)
			}
			user, ok := peer.Peer.(*tg.PeerUser)
			if !ok {
				t.Fatalf("unread mark peer = %T, want *tg.PeerUser", peer.Peer)
			}
			seen[user.UserID] = true
		}
	}
	collectUnreadMarkPeers(firstSlice.OtherUpdates)
	continuationState := firstSlice.IntermediateState
	for page := range 10 {
		result, err := api.GetDifferenceForTest(s, owner.ID, &tg.UpdatesGetDifferenceRequest{
			Pts: continuationState.Pts, Qts: continuationState.Qts, Date: continuationState.Date,
		})
		if err != nil {
			t.Fatalf("get unread mark continuation %d: %v", page+1, err)
		}
		switch next := result.(type) {
		case *tg.UpdatesDifferenceSlice:
			collectUnreadMarkPeers(next.OtherUpdates)
			if next.IntermediateState.Date <= continuationState.Date {
				t.Fatalf("continuation date stayed at %d after truncation", continuationState.Date)
			}
			continuationState = next.IntermediateState
		case *tg.UpdatesDifference:
			collectUnreadMarkPeers(next.OtherUpdates)
			for peerOffset := 1; peerOffset <= markCount; peerOffset++ {
				peerID := peerIDBase + int64(peerOffset)
				if !seen[peerID] {
					t.Fatalf("difference pages omitted unread mark peer %d", peerID)
				}
			}
			return
		default:
			t.Fatalf("unread mark continuation = %T, want difference or slice", result)
		}
	}
	t.Fatalf("unread mark recovery did not finish after 10 slices; last date %d", continuationState.Date)
}

func hasDialogFiltersUpdateInDifference(updates []tg.UpdateClass) bool {
	for _, update := range updates {
		if _, ok := update.(*tg.UpdateDialogFilters); ok {
			return true
		}
	}
	return false
}

func TestChatToTLAlwaysSendsDefaultBannedRights(t *testing.T) {
	t.Parallel()
	c := store.Chat{ID: 3, Title: "team", CreatorID: 5, Version: 1, Date: time.Unix(1000, 0)}
	rights, ok := api.ChatToTL(c, 2, 9).GetDefaultBannedRights()
	if !ok || rights != (tg.ChatBannedRights{}) {
		t.Fatalf("chatToTL for unrestricted chat default rights = %+v/%v, want empty and present", rights, ok)
	}

	c.DefaultBannedRights = []string{"send_polls"}
	rights, ok = api.ChatToTL(c, 2, 9).GetDefaultBannedRights()
	if !ok || rights != (tg.ChatBannedRights{SendPolls: true}) {
		t.Fatalf("chatToTL for restricted chat default rights = %+v/%v, want SendPolls only", rights, ok)
	}
}

func TestChannelToTLDefaultBannedRights(t *testing.T) {
	t.Parallel()
	c := store.Channel{ID: 4, Title: "group", CreatorID: 5, Megagroup: true, Date: time.Unix(1000, 0)}
	member := store.ChannelMember{UserID: 9, Role: 0}

	got, ok := api.ChannelToTL(c, member, true, 9).(*tg.Channel)
	if !ok {
		t.Fatalf("channelToTL for megagroup member = %T, want *tg.Channel", got)
	}
	rights, ok := got.GetDefaultBannedRights()
	if !ok || rights != (tg.ChatBannedRights{}) {
		t.Fatalf("channelToTL for unrestricted megagroup default rights = %+v/%v, want empty and present", rights, ok)
	}

	c.DefaultBannedRights = []string{"send_media"}
	if got, ok = api.ChannelToTL(c, member, true, 9).(*tg.Channel); !ok {
		t.Fatalf("channelToTL for restricted megagroup member = %T, want *tg.Channel", got)
	}
	if rights, ok = got.GetDefaultBannedRights(); !ok || rights != (tg.ChatBannedRights{SendMedia: true}) {
		t.Fatalf("channelToTL for restricted megagroup default rights = %+v/%v, want SendMedia only", rights, ok)
	}

	c.Megagroup = false
	c.DefaultBannedRights = nil
	if got, ok = api.ChannelToTL(c, member, true, 9).(*tg.Channel); !ok {
		t.Fatalf("channelToTL for broadcast member = %T, want *tg.Channel", got)
	}
	if rights, ok = got.GetDefaultBannedRights(); ok {
		t.Fatalf("channelToTL for broadcast default rights = %+v, want absent", rights)
	}
}
