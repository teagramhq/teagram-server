package store_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestPollMessageCopiesByOwnerLocalIDs(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400991")
	member := mustUser(t, s, "+15551400992")
	outsider := mustUser(t, s, "+15551400993")
	chat := chatWith(t, s, creator, member)
	plainMessage, plainCopies := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "plain", RandomID: 1400991})
	pollMessage, pollCopies := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 1400992})
	plainLocalID, pollLocalID := int64(plainCopies[creator.ID]), int64(pollCopies[creator.ID])
	poll, duplicate, err := s.CreatePoll(ctx, creator.ID, store.PollMessageRef{
		PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: pollLocalID,
	}, ordinaryPollDraft())
	if err != nil || duplicate {
		t.Fatalf("create poll = duplicate %v, err %v", duplicate, err)
	}

	got, err := s.PollMessageCopiesByOwnerLocalIDs(ctx, creator.ID, []int64{
		plainLocalID, pollLocalID, pollLocalID + 1000,
	})
	if err != nil {
		t.Fatalf("find poll message copies: %v", err)
	}
	if !reflect.DeepEqual(got, []int64{pollLocalID}) {
		t.Fatalf("poll local ids = %v, want [%d]", got, pollLocalID)
	}
	got, err = s.PollMessageCopiesByOwnerLocalIDs(ctx, outsider.ID, []int64{pollLocalID})
	if err != nil || len(got) != 0 {
		t.Fatalf("outsider poll local ids = %v, err %v; want none", got, err)
	}
	got, err = s.PollMessageCopiesByOwnerLocalIDs(ctx, creator.ID, nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty poll lookup = %v, err %v; want none", got, err)
	}

	if plainMessage.LocalID != plainLocalID || pollMessage.LocalID != pollLocalID {
		t.Fatal("sender local ids do not match their message copies")
	}

	// Delete batches pair each owner with the local ID at the same index.
	q := store.QueriesForTest(s)
	ids, err := q.PollIDsForMessageCopies(ctx, db.PollIDsForMessageCopiesParams{
		OwnerIds: []int64{creator.ID, outsider.ID}, LocalIds: []int64{plainLocalID, pollLocalID},
	})
	if err != nil || len(ids) != 0 {
		t.Fatalf("mismatched copies selected polls %v, err %v", ids, err)
	}
	ids, err = q.PollIDsForMessageCopies(ctx, db.PollIDsForMessageCopiesParams{
		OwnerIds: []int64{creator.ID, member.ID}, LocalIds: []int64{pollLocalID, pollLocalID},
	})
	if err != nil || !reflect.DeepEqual(ids, []int64{poll.ID}) {
		t.Fatalf("poll ids = %v, err %v, want [%d]", ids, err, poll.ID)
	}
}

func TestCreatePollDeduplicatesAcrossMessageCopies(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400001")
	member := mustUser(t, s, "+15551400002")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 140001})
	ref := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	draft := store.PollDraft{
		Question:         []byte("Which option?"),
		Answers:          []store.PollAnswer{{Option: []byte("a"), Text: []byte("A"), Correct: true}, {Option: []byte("b"), Text: []byte("B")}},
		Quiz:             true,
		OpenAnswers:      true,
		ShuffleAnswers:   true,
		MultipleChoice:   true,
		RevotingDisabled: false,
		Solution:         []byte("A is correct"),
	}

	created, duplicate, err := s.CreatePoll(ctx, creator.ID, ref, draft)
	if err != nil {
		t.Fatalf("create poll: %v", err)
	}
	if duplicate {
		t.Fatal("first poll create reported a duplicate")
	}
	if created.ID <= 0 {
		t.Fatalf("poll id = %d, want a positive server id", created.ID)
	}
	if created.OpenAnswers || !created.RevotingDisabled || !created.ShuffleAnswers || !created.MultipleChoice {
		t.Fatalf("stored flags = open:%v revoting-disabled:%v shuffle:%v multiple:%v, want open stripped and quiz no-revote enforced", created.OpenAnswers, created.RevotingDisabled, created.ShuffleAnswers, created.MultipleChoice)
	}
	if created.Answers[0].Correct || len(created.Solution) != 0 {
		t.Fatalf("creator's initial quiz view disclosed the key: %+v", created)
	}

	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d messages, err=%v", len(memberHistory), err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberHistory[0].LocalID}
	memberView, err := s.PollForMessage(ctx, member.ID, memberRef)
	if err != nil {
		t.Fatalf("read member poll copy: %v", err)
	}
	if memberView.ID != created.ID || memberView.Answers[0].Correct || len(memberView.Solution) != 0 {
		t.Fatalf("member poll view = %+v, want shared id and withheld answer key", memberView)
	}
	voted, err := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")})
	if err != nil {
		t.Fatalf("member vote: %v", err)
	}
	if !voted.Answers[0].Correct || string(voted.Solution) != "A is correct" || voted.VoterCount != 1 {
		t.Fatalf("voter poll view = %+v, want the answer key and current total", voted)
	}
	creatorView, err := s.PollForMessage(ctx, creator.ID, ref)
	if err != nil {
		t.Fatalf("read creator poll after another viewer voted: %v", err)
	}
	if creatorView.Answers[0].Correct || len(creatorView.Solution) != 0 {
		t.Fatalf("creator poll view disclosed another viewer's answer key: %+v", creatorView)
	}

	draft.Question = []byte("changed retry payload")
	retried, duplicate, err := s.CreatePoll(ctx, creator.ID, ref, draft)
	if err != nil {
		t.Fatalf("retry poll create: %v", err)
	}
	if !duplicate || retried.ID != created.ID || string(retried.Question) != "Which option?" {
		t.Fatalf("retry = (%+v, duplicate=%v), want original canonical poll %d", retried, duplicate, created.ID)
	}
}

func TestPollDrawUsesControlledSource(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400031")
	member := mustUser(t, s, "+15551400032")
	chat := chatWith(t, s, creator, member)

	firstMessage, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "first poll", RandomID: 140031})
	store.SetPollIDSource(s, func() (int64, error) { return 73, nil })
	first, duplicate, err := s.CreatePoll(ctx, creator.ID, store.PollMessageRef{
		PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: firstMessage.LocalID,
	}, ordinaryPollDraft())
	if err != nil || duplicate || first.ID != 73 {
		t.Fatalf("first controlled poll = %+v duplicate=%v err=%v, want poll 73", first, duplicate, err)
	}

	secondMessage, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "second poll", RandomID: 140032})
	draws := []int64{73, 74}
	var drawCount int
	store.SetPollIDSource(s, func() (int64, error) {
		id := draws[drawCount]
		drawCount++
		return id, nil
	})
	second, duplicate, err := s.CreatePoll(ctx, creator.ID, store.PollMessageRef{
		PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: secondMessage.LocalID,
	}, ordinaryPollDraft())
	if err != nil || duplicate || second.ID != 74 || drawCount != 2 {
		t.Fatalf("poll after a controlled collision = %+v duplicate=%v draws=%d err=%v, want poll 74 after two draws",
			second, duplicate, drawCount, err)
	}

	thirdMessage, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "failed poll", RandomID: 140033})
	entropyErr := errors.New("poll draw interrupted")
	store.SetPollIDSource(s, func() (int64, error) { return 0, entropyErr })
	if _, _, err := s.CreatePoll(ctx, creator.ID, store.PollMessageRef{
		PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: thirdMessage.LocalID,
	}, ordinaryPollDraft()); !errors.Is(err, entropyErr) {
		t.Fatalf("poll create with failed draw = %v, want %v", err, entropyErr)
	}

	fourthMessage, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "collision limit", RandomID: 140034})
	drawCount = 0
	store.SetPollIDSource(s, func() (int64, error) {
		drawCount++
		return 73, nil
	})
	if _, _, err := s.CreatePoll(ctx, creator.ID, store.PollMessageRef{
		PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: fourthMessage.LocalID,
	}, ordinaryPollDraft()); err == nil {
		t.Fatal("poll create with repeated collisions succeeded, want bounded refusal")
	}
	if drawCount != store.PollIDAttempts {
		t.Errorf("repeated poll collisions took %d draws, want exactly %d", drawCount, store.PollIDAttempts)
	}

	channelID := time.Now().UnixNano()
	for _, fixture := range []struct {
		query string
		args  []any
	}{
		{
			query: `INSERT INTO channels (id, title, about, creator_id, megagroup) VALUES ($1, 'controlled poll channel', '', $2, false)`,
			args:  []any{channelID, creator.ID},
		},
		{query: `INSERT INTO channel_state (channel_id) VALUES ($1)`, args: []any{channelID}},
		{
			query: `INSERT INTO channel_participants (channel_id, user_id, role, join_pts) VALUES ($1, $2, 2, 0)`,
			args:  []any{channelID, creator.ID},
		},
	} {
		if err := store.ExecStoreSQLForTest(ctx, s, fixture.query, fixture.args...); err != nil {
			t.Fatalf("seed controlled poll channel: %v", err)
		}
	}
	channel := store.Channel{ID: channelID}
	draws = []int64{73, 75}
	drawCount = 0
	store.SetPollIDSource(s, func() (int64, error) {
		id := draws[drawCount]
		drawCount++
		return id, nil
	})
	_, channelPoll, _, duplicate, err := s.PostChannelPollAs(ctx, channel.ID, creator.ID, 140035, "channel poll", ordinaryPollDraft(), 0, store.QuoteRequest{})
	if err != nil || duplicate || channelPoll.ID != 75 || drawCount != 2 {
		t.Fatalf("channel poll after a controlled collision = %+v duplicate=%v draws=%d err=%v, want poll 75 after two draws",
			channelPoll, duplicate, drawCount, err)
	}
	if got := pollRowCount(t, s); got != 3 {
		t.Fatalf("poll rows after failed and channel draws = %d, want the three confirmed polls", got)
	}
}

func TestChannelPollAnswerMediaURLSurvivesCreationRetryAndReloadedHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s := openStore(t, dsn)
	creator := mustUser(t, s, "+15551400131")
	channel := mustChannel(t, s, creator.ID, "channel poll answer links")
	const randomID = 140131
	mediaURL := "https://poll-answer.invalid/channel?a=1"
	draft := ordinaryPollDraft()
	draft.Answers[0].MediaURL = &mediaURL

	createdMessage, created, _, duplicate, err := s.PostChannelPollAs(
		ctx, channel.ID, creator.ID, randomID, "linked answer", draft, 0, store.QuoteRequest{},
	)
	if err != nil || duplicate {
		t.Fatalf("create channel poll = duplicate %v, err %v", duplicate, err)
	}
	assertMediaURL := func(label string, poll store.Poll) {
		t.Helper()
		if len(poll.Answers) == 0 || poll.Answers[0].MediaURL == nil || *poll.Answers[0].MediaURL != mediaURL {
			t.Fatalf("%s first answer URL = %+v, want %q", label, poll.Answers, mediaURL)
		}
	}
	assertMediaURL("creation", created)
	if createdMessage.Poll == nil {
		t.Fatal("created channel message omitted its poll")
	}
	assertMediaURL("created message", *createdMessage.Poll)

	retriedMessage, retried, _, duplicate, err := s.ChannelPollRetryAs(ctx, channel.ID, creator.ID, randomID)
	if err != nil || !duplicate {
		t.Fatalf("retry channel poll = duplicate %v, err %v; want duplicate", duplicate, err)
	}
	if retriedMessage.LocalID != createdMessage.LocalID || retried.ID != created.ID {
		t.Fatalf(
			"retry message/poll = %d/%d, want original %d/%d",
			retriedMessage.LocalID, retried.ID, createdMessage.LocalID, created.ID,
		)
	}
	assertMediaURL("retry", retried)
	if retriedMessage.Poll == nil {
		t.Fatal("retried channel message omitted its poll")
	}
	assertMediaURL("retried message", *retriedMessage.Poll)

	if err := s.Close(); err != nil {
		t.Fatalf("close store before reload: %v", err)
	}
	reloaded := openStore(t, dsn)
	history, err := reloaded.ChannelHistory(ctx, channel.ID, 0, 10)
	if err != nil {
		t.Fatalf("reload channel history: %v", err)
	}
	var found bool
	for _, message := range history {
		if message.LocalID == createdMessage.LocalID {
			found = true
			persisted, pollErr := reloaded.PollForMessage(ctx, creator.ID, store.PollMessageRef{
				PeerType: store.PeerTypeChannel, PeerID: channel.ID, LocalID: message.LocalID,
			})
			if pollErr != nil {
				t.Fatalf("read poll from reloaded channel history: %v", pollErr)
			}
			assertMediaURL("reloaded history", persisted)
			break
		}
	}
	if !found {
		t.Fatalf("reloaded channel history omitted poll message %d: %+v", createdMessage.LocalID, history)
	}
}

func TestCreatePollValidatesFixedAnswersBeforeRandomIDDedup(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400121")
	member := mustUser(t, s, "+15551400122")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 140121})
	ref := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	if _, duplicate, err := s.CreatePoll(ctx, creator.ID, ref, ordinaryPollDraft()); err != nil || duplicate {
		t.Fatalf("create original poll = duplicate %v, err %v", duplicate, err)
	}
	invalid := ordinaryPollDraft()
	invalid.OpenAnswers = true
	invalid.Answers = invalid.Answers[:1]
	if _, duplicate, err := s.CreatePoll(ctx, creator.ID, ref, invalid); !errors.Is(err, store.ErrPollInvalid) || duplicate {
		t.Fatalf("invalid open_answers retry = duplicate %v, err %v; want ErrPollInvalid", duplicate, err)
	}
	if got := pollRowCount(t, s); got != 1 {
		t.Fatalf("invalid retry left %d poll rows, want the original one", got)
	}
}

func TestPollSendValidationFailureLeavesNoMessageOrPoll(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400123")
	member := mustUser(t, s, "+15551400124")
	chat := chatWith(t, s, creator, member)
	before := map[int64]pollUpdateState{
		creator.ID: capturePollUpdateState(t, s, creator.ID),
		member.ID:  capturePollUpdateState(t, s, member.ID),
	}
	creatorHistory, err := s.History(ctx, creator.ID, store.PeerTypeChat, chat.ID, 0, 20)
	if err != nil {
		t.Fatalf("creator history before rejected chat poll: %v", err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 20)
	if err != nil {
		t.Fatalf("member history before rejected chat poll: %v", err)
	}
	rowsBefore := pollRowCount(t, s)
	draft := ordinaryPollDraft()
	tooSoon := time.Now().UTC().Add(time.Second)
	draft.CloseDate = &tooSoon
	if _, _, _, _, err = s.SendChatPollMessage(ctx, store.FanOut{
		ChatID: chat.ID, FromID: creator.ID, RandomID: 140123, MediaRights: []string{"send_polls"},
	}, draft); !errors.Is(err, store.ErrPollInvalid) {
		t.Fatalf("chat poll with a close date outside the allowed window = %v, want ErrPollInvalid", err)
	}
	assertPollUpdateStateUnchanged(t, s, before)
	creatorAfter, err := s.History(ctx, creator.ID, store.PeerTypeChat, chat.ID, 0, 20)
	if err != nil || len(creatorAfter) != len(creatorHistory) {
		t.Fatalf("creator history after rejected chat poll = %d, err %v; want %d", len(creatorAfter), err, len(creatorHistory))
	}
	memberAfter, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 20)
	if err != nil || len(memberAfter) != len(memberHistory) {
		t.Fatalf("member history after rejected chat poll = %d, err %v; want %d", len(memberAfter), err, len(memberHistory))
	}

	savedBefore := capturePollUpdateState(t, s, creator.ID)
	savedHistory, err := s.History(ctx, creator.ID, store.PeerTypeUser, creator.ID, 0, 20)
	if err != nil {
		t.Fatalf("Saved Messages history before rejected poll: %v", err)
	}
	if _, _, _, _, err = s.SendSavedPollMessage(ctx, creator.ID, 140124, "", draft, 0, store.QuoteRequest{}); !errors.Is(err, store.ErrPollInvalid) {
		t.Fatalf("Saved Messages poll with a close date outside the allowed window = %v, want ErrPollInvalid", err)
	}
	assertPollUpdateStateUnchanged(t, s, map[int64]pollUpdateState{creator.ID: savedBefore})
	savedAfter, err := s.History(ctx, creator.ID, store.PeerTypeUser, creator.ID, 0, 20)
	if err != nil || len(savedAfter) != len(savedHistory) {
		t.Fatalf("Saved Messages history after rejected poll = %d, err %v; want %d", len(savedAfter), err, len(savedHistory))
	}
	if got := pollRowCount(t, s); got != rowsBefore {
		t.Fatalf("rejected poll writes left %d poll rows, want %d", got, rowsBefore)
	}
}

func TestClosePollEmitsDurableEditForEachChatMemberAndIsIdempotent(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400131")
	member := mustUser(t, s, "+15551400132")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 140131})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	draft := ordinaryPollDraft()
	draft.Quiz = true
	draft.Answers[0].Correct = true
	if _, duplicate, err := s.CreatePoll(ctx, creator.ID, creatorRef, draft); err != nil || duplicate {
		t.Fatalf("create quiz poll = duplicate %v, err %v", duplicate, err)
	}

	refs := map[int64]store.PollMessageRef{creator.ID: creatorRef}
	for _, user := range []store.User{creator, member} {
		if user.ID == creator.ID {
			continue
		}
		history, err := s.History(ctx, user.ID, store.PeerTypeChat, chat.ID, 0, 10)
		if err != nil || len(history) != 1 {
			t.Fatalf("history for %d = %d messages, err %v", user.ID, len(history), err)
		}
		refs[user.ID] = store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: history[0].LocalID}
	}

	beforePts := map[int64]int{creator.ID: ptsOf(t, s, creator.ID), member.ID: ptsOf(t, s, member.ID)}
	changed, err := s.ClosePoll(ctx, creator.ID, creatorRef)
	if err != nil || !changed {
		t.Fatalf("close poll = changed %v, err %v", changed, err)
	}
	for _, user := range []store.User{creator, member} {
		if got := ptsOf(t, s, user.ID); got != beforePts[user.ID]+1 {
			t.Errorf("owner %d pts after close = %d, want %d", user.ID, got, beforePts[user.ID]+1)
		}
		events := eventsOf(t, s, user.ID, beforePts[user.ID])
		if len(events) != 1 || events[0].Type != store.EventEdit || events[0].LocalID != refs[user.ID].LocalID {
			t.Errorf("owner %d close events = %+v, want one edit for message %d", user.ID, events, refs[user.ID].LocalID)
		}
		view, viewErr := s.PollForMessage(ctx, user.ID, refs[user.ID])
		if viewErr != nil || !view.Closed || !view.Answers[0].Correct {
			t.Errorf("owner %d closed poll view = %+v, err %v; want closed with answer key", user.ID, view, viewErr)
		}
		stored, ok, msgErr := s.MessageByOwnerLocal(ctx, user.ID, refs[user.ID].LocalID)
		if msgErr != nil || !ok || stored.EditDate == nil || stored.Text != "poll" {
			t.Errorf("owner %d message after close = %+v, ok %v, err %v; want edit date and unchanged text", user.ID, stored, ok, msgErr)
		}
	}

	changed, err = s.ClosePoll(ctx, creator.ID, creatorRef)
	if err != nil || changed {
		t.Fatalf("repeated close = changed %v, err %v; want no-op", changed, err)
	}
	for _, user := range []store.User{creator, member} {
		if got := ptsOf(t, s, user.ID); got != beforePts[user.ID]+1 {
			t.Errorf("owner %d pts after repeated close = %d, want %d", user.ID, got, beforePts[user.ID]+1)
		}
	}
}

func TestPollVotePersistsOneEventPerEntitledCopyOnlyForChanges(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551401921")
	voter := mustUser(t, s, "+15551401922")
	observer := mustUser(t, s, "+15551401923")
	outsider := mustUser(t, s, "+15551401924")
	chat := chatWith(t, s, creator, voter, observer)
	message, perOwner := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 1401921})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	if _, duplicate, err := s.CreatePoll(ctx, creator.ID, creatorRef, ordinaryPollDraft()); err != nil || duplicate {
		t.Fatalf("create poll = duplicate %v, err %v", duplicate, err)
	}
	refs := map[int64]store.PollMessageRef{
		creator.ID:  creatorRef,
		voter.ID:    {PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: int64(perOwner[voter.ID])},
		observer.ID: {PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: int64(perOwner[observer.ID])},
	}
	owners := []int64{creator.ID, voter.ID, observer.ID}
	before := make(map[int64]pollUpdateState, len(owners)+1)
	beforeEditDates := make(map[int64]*time.Time, len(owners))
	for _, ownerID := range append(append([]int64(nil), owners...), outsider.ID) {
		before[ownerID] = capturePollUpdateState(t, s, ownerID)
	}
	for ownerID, ref := range refs {
		message, ok, err := s.MessageByOwnerLocal(ctx, ownerID, ref.LocalID)
		if err != nil || !ok {
			t.Fatalf("owner %d poll message before vote = %+v, ok %v, err %v", ownerID, message, ok, err)
		}
		beforeEditDates[ownerID] = message.EditDate
	}
	assertChanges := func(changes int) {
		t.Helper()
		for _, ownerID := range owners {
			got := capturePollUpdateState(t, s, ownerID)
			if got.pts != before[ownerID].pts+changes || got.events != before[ownerID].events+changes {
				t.Errorf("owner %d update state after %d vote changes = %+v, want %+v", ownerID, changes, got, pollUpdateState{pts: before[ownerID].pts + changes, events: before[ownerID].events + changes})
			}
			message, ok, err := s.MessageByOwnerLocal(ctx, ownerID, refs[ownerID].LocalID)
			if err != nil || !ok {
				t.Errorf("owner %d poll message after %d vote changes = %+v, ok %v, err %v", ownerID, changes, message, ok, err)
			} else if want := beforeEditDates[ownerID]; (want == nil) != (message.EditDate == nil) || (want != nil && !message.EditDate.Equal(*want)) {
				t.Errorf("owner %d edit date after %d vote changes = %v, want unchanged %v", ownerID, changes, message.EditDate, want)
			}
			events, err := s.EventsSince(ctx, ownerID, before[ownerID].pts)
			if err != nil || len(events) != changes {
				t.Errorf("owner %d vote events after %d changes = %+v, err %v", ownerID, changes, events, err)
				continue
			}
			for _, event := range events {
				if event.Type != store.EventEdit || event.LocalID != refs[ownerID].LocalID {
					t.Errorf("owner %d vote event = %+v, want edit for local id %d", ownerID, event, refs[ownerID].LocalID)
				}
			}
		}
		if got := capturePollUpdateState(t, s, outsider.ID); got != before[outsider.ID] {
			t.Errorf("outsider update state after vote change %d = %+v, want unchanged %+v", changes, got, before[outsider.ID])
		}
		if events, err := s.EventsSince(ctx, outsider.ID, before[outsider.ID].pts); err != nil || len(events) != 0 {
			t.Errorf("outsider vote events = %+v, err %v; want none", events, err)
		}
	}

	if _, err := s.CastPollVote(ctx, voter.ID, refs[voter.ID], [][]byte{[]byte("a")}); err != nil {
		t.Fatalf("first vote: %v", err)
	}
	assertChanges(1)
	if _, err := s.CastPollVote(ctx, voter.ID, refs[voter.ID], [][]byte{[]byte("a")}); err != nil {
		t.Fatalf("identical vote retry: %v", err)
	}
	assertChanges(1)
	if _, err := s.CastPollVote(ctx, voter.ID, refs[voter.ID], nil); err != nil {
		t.Fatalf("retract vote: %v", err)
	}
	assertChanges(2)
	if _, err := s.CastPollVote(ctx, voter.ID, refs[voter.ID], [][]byte{[]byte("b")}); err != nil {
		t.Fatalf("re-vote: %v", err)
	}
	assertChanges(3)
}

func TestPollVoteEventFailureRollsBackVoteAndPts(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL trigger to inject a message-event failure")
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s := openStore(t, dsn)
	creator := mustUser(t, s, "+15551401931")
	voter := mustUser(t, s, "+15551401932")
	chat := chatWith(t, s, creator, voter)
	message, perOwner := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 1401931})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	if _, duplicate, err := s.CreatePoll(ctx, creator.ID, creatorRef, ordinaryPollDraft()); err != nil || duplicate {
		t.Fatalf("create poll = duplicate %v, err %v", duplicate, err)
	}
	voterRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: int64(perOwner[voter.ID])}
	before := map[int64]pollUpdateState{
		creator.ID: capturePollUpdateState(t, s, creator.ID),
		voter.ID:   capturePollUpdateState(t, s, voter.ID),
	}
	installPollEventFailure(t, dsn)
	if _, err := s.CastPollVote(ctx, voter.ID, voterRef, [][]byte{[]byte("a")}); err == nil {
		t.Fatal("vote succeeded while its durable event insert was forced to fail")
	}
	assertPollUpdateStateUnchanged(t, s, before)
	for _, check := range []struct {
		userID int64
		ref    store.PollMessageRef
	}{{creator.ID, creatorRef}, {voter.ID, voterRef}} {
		view, err := s.PollForMessage(ctx, check.userID, check.ref)
		if err != nil || view.HasVoted || view.VoterCount != 0 || view.Answers[0].VoterCount != 0 {
			t.Errorf("owner %d poll after failed vote = %+v, err %v; want no committed vote", check.userID, view, err)
		}
	}
}

func installPollEventFailure(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect for poll event failure trigger: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close poll event failure connection: %v", err)
		}
	}()
	_, err = conn.Exec(ctx, `
CREATE FUNCTION fail_poll_vote_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.type = 2 THEN
        RAISE EXCEPTION 'injected poll event insert failure';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER fail_poll_vote_event
BEFORE INSERT ON message_events
FOR EACH ROW EXECUTE FUNCTION fail_poll_vote_event();`)
	if err != nil {
		t.Fatalf("install poll event failure trigger: %v", err)
	}
}

func TestPollVoteEnforcesQuizNoRevoteButAllowsIdenticalRetry(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400141")
	member := mustUser(t, s, "+15551400142")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "quiz", RandomID: 140141})
	ref := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	draft := ordinaryPollDraft()
	draft.Quiz = true
	draft.Answers[0].Correct = true
	if _, _, err := s.CreatePoll(ctx, creator.ID, ref, draft); err != nil {
		t.Fatalf("create quiz: %v", err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d, err %v", len(memberHistory), err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberHistory[0].LocalID}
	if _, err = s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")}); err != nil {
		t.Fatalf("first quiz vote: %v", err)
	}
	if _, err = s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("b")}); !errors.Is(err, store.ErrPollVoteNotAllowed) {
		t.Fatalf("changed quiz vote = %v, want ErrPollVoteNotAllowed", err)
	}
	if _, err = s.CastPollVote(ctx, member.ID, memberRef, nil); !errors.Is(err, store.ErrPollVoteNotAllowed) {
		t.Fatalf("quiz vote retraction = %v, want ErrPollVoteNotAllowed", err)
	}
	identical, err := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")})
	if err != nil || !identical.HasVoted || !identical.Answers[0].Chosen {
		t.Fatalf("identical quiz retry = %+v, err %v", identical, err)
	}
}

func TestClosedPollRejectsAnIdenticalVoteRetry(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551401941")
	member := mustUser(t, s, "+15551401942")
	chat := chatWith(t, s, creator, member)
	message, perOwner := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 1401941})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	if _, duplicate, err := s.CreatePoll(ctx, creator.ID, creatorRef, ordinaryPollDraft()); err != nil || duplicate {
		t.Fatalf("create poll = duplicate %v, err %v", duplicate, err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: int64(perOwner[member.ID])}
	if _, err := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")}); err != nil {
		t.Fatalf("initial vote: %v", err)
	}
	if changed, err := s.ClosePoll(ctx, creator.ID, creatorRef); err != nil || !changed {
		t.Fatalf("close poll = changed %v, err %v", changed, err)
	}
	before := map[int64]pollUpdateState{
		creator.ID: capturePollUpdateState(t, s, creator.ID),
		member.ID:  capturePollUpdateState(t, s, member.ID),
	}
	if _, err := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")}); !errors.Is(err, store.ErrPollClosed) {
		t.Fatalf("identical vote after close = %v, want ErrPollClosed", err)
	}
	assertPollUpdateStateUnchanged(t, s, before)
}

func TestTimedPollRetrySurvivesNearAndPastDeadline(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400014")
	member := mustUser(t, s, "+15551400015")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "timed poll", RandomID: 140008})
	ref := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	now := time.Now().UTC()
	closeDate := now.Add(5 * time.Minute)
	draft := ordinaryPollDraft()
	draft.CloseDate = &closeDate
	store.SetNowFunc(s, func() time.Time { return now })
	original, duplicate, err := s.CreatePoll(ctx, creator.ID, ref, draft)
	if err != nil || duplicate {
		t.Fatalf("create timed poll = duplicate %v, err %v", duplicate, err)
	}

	store.SetNowFunc(s, func() time.Time { return closeDate.Add(-3 * time.Second) })
	nearDeadline, duplicate, err := s.CreatePoll(ctx, creator.ID, ref, draft)
	if err != nil || !duplicate || nearDeadline.ID != original.ID {
		t.Fatalf("near-deadline retry = poll %d duplicate %v err %v, want stored poll %d", nearDeadline.ID, duplicate, err, original.ID)
	}

	store.SetNowFunc(s, func() time.Time { return closeDate.Add(time.Second) })
	afterDeadline, duplicate, err := s.CreatePoll(ctx, creator.ID, ref, draft)
	if err != nil || !duplicate || afterDeadline.ID != original.ID {
		t.Fatalf("expired retry = poll %d duplicate %v err %v, want stored poll %d", afterDeadline.ID, duplicate, err, original.ID)
	}
}

func TestCreatePollSerializesWithConcurrentRestriction(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL lock inspection for chat-row contention")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	owner := mustUser(t, s, "+15551400016")
	sender := mustUser(t, s, "+15551400017")
	chat := chatWith(t, s, owner, sender)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: sender.ID, Text: "poll", RandomID: 140009})
	ref := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}

	release, err := store.HoldChatRowLock(ctx, s, chat.ID)
	if err != nil {
		t.Fatalf("hold chat row: %v", err)
	}
	lockReleased := false
	releaseLock := func() {
		if !lockReleased {
			release()
			lockReleased = true
		}
	}
	defer releaseLock()

	type restrictionResult struct {
		changed bool
		err     error
	}
	restrictionDone := make(chan struct{})
	var restriction restrictionResult
	go func() {
		_, restriction.changed, restriction.err = s.SetChatDefaultBannedRights(ctx, chat.ID, owner.ID, []string{"send_polls"})
		close(restrictionDone)
	}()
	if err = store.WaitForLockWaiters(ctx, s, 1); err != nil {
		releaseLock()
		<-restrictionDone
		t.Fatalf("wait for restriction to block on chat row: %v", err)
	}

	type createResult struct {
		poll      store.Poll
		duplicate bool
		err       error
	}
	createDone := make(chan struct{})
	var created createResult
	go func() {
		created.poll, created.duplicate, created.err = s.CreatePoll(ctx, sender.ID, ref, ordinaryPollDraft())
		close(createDone)
	}()
	blocked, waitErr := waitForLockWaiterOrDone(ctx, s, 2, createDone)
	if waitErr != nil {
		releaseLock()
		<-restrictionDone
		<-createDone
		t.Fatalf("wait for restriction and create to serialize: %v", waitErr)
	}
	if !blocked {
		releaseLock()
		<-restrictionDone
		if created.err == nil {
			t.Fatal("poll creation completed while the restriction held the chat row")
		}
		t.Fatalf("poll creation completed before the restriction: %v", created.err)
	}

	releaseLock()
	<-restrictionDone
	if restriction.err != nil || !restriction.changed {
		t.Fatalf("set send_polls restriction = changed %v err %v", restriction.changed, restriction.err)
	}
	<-createDone
	if !errors.Is(created.err, store.ErrChatWriteForbidden) {
		t.Fatalf("poll create after committed restriction = %v, want ErrChatWriteForbidden", created.err)
	}
	if got := pollRowCount(t, s); got != 0 {
		t.Fatalf("restricted create left %d polls, want none", got)
	}
}

func TestPollRejectsUnownedAndInvalidMessageCopiesWithoutWrites(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400003")
	member := mustUser(t, s, "+15551400004")
	outsider := mustUser(t, s, "+15551400005")
	chat := chatWith(t, s, creator, member)
	otherChat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "ordinary", RandomID: 140002})
	ref := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	draft := store.PollDraft{Question: []byte("Question"), Answers: []store.PollAnswer{{Option: []byte("a"), Text: []byte("A")}, {Option: []byte("b"), Text: []byte("B")}}}
	beforeInvalidCreates := map[int64]pollUpdateState{
		creator.ID: capturePollUpdateState(t, s, creator.ID),
		member.ID:  capturePollUpdateState(t, s, member.ID),
	}

	if _, _, err := s.CreatePoll(ctx, outsider.ID, ref, draft); !errors.Is(err, store.ErrNotMember) {
		t.Fatalf("nonmember create error = %v, want ErrNotMember", err)
	}
	wrongPeer := ref
	wrongPeer.PeerID = otherChat.ID
	if _, _, err := s.CreatePoll(ctx, creator.ID, wrongPeer, draft); !errors.Is(err, store.ErrMessageInvalid) {
		t.Fatalf("wrong-peer create error = %v, want ErrMessageInvalid", err)
	}
	badDraft := draft
	badDraft.Answers = badDraft.Answers[:1]
	if _, _, err := s.CreatePoll(ctx, creator.ID, ref, badDraft); !errors.Is(err, store.ErrPollInvalid) {
		t.Fatalf("one-option create error = %v, want ErrPollInvalid", err)
	}
	if got := pollRowCount(t, s); got != 0 {
		t.Fatalf("denied and invalid creates left %d poll rows, want none", got)
	}
	assertPollUpdateStateUnchanged(t, s, beforeInvalidCreates)

	if _, _, err := s.CreatePoll(ctx, creator.ID, ref, draft); err != nil {
		t.Fatalf("create valid poll for vote rejection checks: %v", err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d messages, err=%v", len(memberHistory), err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberHistory[0].LocalID}
	beforeDeniedVote := map[int64]pollUpdateState{
		creator.ID: capturePollUpdateState(t, s, creator.ID),
		member.ID:  capturePollUpdateState(t, s, member.ID),
	}
	if _, err := s.CastPollVote(ctx, outsider.ID, ref, [][]byte{[]byte("a")}); !errors.Is(err, store.ErrNotMember) {
		t.Fatalf("nonmember vote error = %v, want ErrNotMember", err)
	}
	if _, err := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("unknown")}); !errors.Is(err, store.ErrPollInvalid) {
		t.Fatalf("unknown option vote error = %v, want ErrPollInvalid", err)
	}
	assertPollUpdateStateUnchanged(t, s, beforeDeniedVote)
	if got := pollRowCount(t, s); got != 1 {
		t.Fatalf("denied and invalid votes changed poll row count to %d, want 1", got)
	}

	if _, _, err := s.SetChatDefaultBannedRights(ctx, chat.ID, creator.ID, []string{"send_polls"}); err != nil {
		t.Fatalf("restrict poll sends: %v", err)
	}
	memberMessage, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: member.ID, Text: "ordinary", RandomID: 140003})
	memberRef = store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberMessage.LocalID}
	beforeRightsDeniedCreate := map[int64]pollUpdateState{
		creator.ID: capturePollUpdateState(t, s, creator.ID),
		member.ID:  capturePollUpdateState(t, s, member.ID),
	}
	if _, _, err := s.CreatePoll(ctx, member.ID, memberRef, draft); !errors.Is(err, store.ErrChatWriteForbidden) {
		t.Fatalf("restricted poll create error = %v, want ErrChatWriteForbidden", err)
	}
	assertPollUpdateStateUnchanged(t, s, beforeRightsDeniedCreate)
	if got := pollRowCount(t, s); got != 1 {
		t.Fatalf("denied poll create changed poll row count to %d, want 1", got)
	}
}

func TestPollVoteReplacementCountsOneVoterAndSurvivesStoreReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.DSN(t)
	s := openStore(t, dsn)
	creator := mustUser(t, s, "+15551400006")
	member := mustUser(t, s, "+15551400007")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 140004})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	poll, duplicate, err := s.CreatePoll(ctx, creator.ID, creatorRef, ordinaryPollDraft())
	if err != nil || duplicate {
		t.Fatalf("create poll = duplicate %v, err %v", duplicate, err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d messages, err=%v", len(memberHistory), err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberHistory[0].LocalID}

	first, err := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")})
	if err != nil {
		t.Fatalf("first selection: %v", err)
	}
	if first.VoterCount != 1 || pollAnswer(t, first, "a").VoterCount != 1 || !pollAnswer(t, first, "a").Chosen {
		t.Fatalf("first result = %+v, want one voter selecting A", first)
	}
	second, err := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("b")})
	if err != nil {
		t.Fatalf("replacement selection: %v", err)
	}
	if second.VoterCount != 1 || pollAnswer(t, second, "a").VoterCount != 0 || pollAnswer(t, second, "a").Chosen || pollAnswer(t, second, "b").VoterCount != 1 || !pollAnswer(t, second, "b").Chosen {
		t.Fatalf("replacement result = %+v, want one voter selecting only B", second)
	}
	if second.ID != poll.ID {
		t.Fatalf("vote poll id = %d, created poll id = %d", second.ID, poll.ID)
	}
	beforeInvalidVote := map[int64]pollUpdateState{
		creator.ID: capturePollUpdateState(t, s, creator.ID),
		member.ID:  capturePollUpdateState(t, s, member.ID),
	}
	if _, err := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("unknown")}); !errors.Is(err, store.ErrPollInvalid) {
		t.Fatalf("invalid replacement vote error = %v, want ErrPollInvalid", err)
	}
	assertPollUpdateStateUnchanged(t, s, beforeInvalidVote)

	// A second Store has no in-memory poll state to inherit from the first.
	if err := s.Close(); err != nil {
		t.Fatalf("close Store before reopen: %v", err)
	}
	restarted := openStore(t, dsn)
	recovered, err := restarted.PollForMessage(ctx, member.ID, memberRef)
	if err != nil {
		t.Fatalf("read after Store reopen: %v", err)
	}
	if recovered.ID != poll.ID || recovered.VoterCount != 1 || pollAnswer(t, recovered, "a").VoterCount != 0 || pollAnswer(t, recovered, "b").VoterCount != 1 || !pollAnswer(t, recovered, "b").Chosen {
		t.Fatalf("recovered poll = %+v, want the committed replacement vote", recovered)
	}
}

func TestConcurrentFirstQuizVotesAllowOnlyOneSelection(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400008")
	member := mustUser(t, s, "+15551400009")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "quiz", RandomID: 140005})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	draft := store.PollDraft{
		Question:       []byte("Choose a correct answer"),
		Answers:        []store.PollAnswer{{Option: []byte("a"), Text: []byte("A"), Correct: true}, {Option: []byte("b"), Text: []byte("B"), Correct: true}},
		Quiz:           true,
		MultipleChoice: true,
	}
	if _, _, err := s.CreatePoll(ctx, creator.ID, creatorRef, draft); err != nil {
		t.Fatalf("create quiz: %v", err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d messages, err=%v", len(memberHistory), err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberHistory[0].LocalID}

	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, option := range []string{"a", "b"} {
		wg.Add(1)
		go func(selected string) {
			defer wg.Done()
			<-start
			_, voteErr := s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte(selected)})
			results <- voteErr
		}(option)
	}
	close(start)
	wg.Wait()
	close(results)
	wins, refused := 0, 0
	for voteErr := range results {
		switch {
		case voteErr == nil:
			wins++
		case errors.Is(voteErr, store.ErrPollVoteNotAllowed):
			refused++
		default:
			t.Fatalf("concurrent quiz vote error = %v", voteErr)
		}
	}
	if wins != 1 || refused != 1 {
		t.Fatalf("concurrent quiz votes: accepted %d, refused %d, want one each", wins, refused)
	}
	view, err := s.PollForMessage(ctx, member.ID, memberRef)
	if err != nil {
		t.Fatalf("read quiz after concurrent votes: %v", err)
	}
	chosen := 0
	for _, answer := range view.Answers {
		if answer.Chosen {
			chosen++
		}
	}
	if !view.HasVoted || view.VoterCount != 1 || chosen != 1 {
		t.Fatalf("committed quiz selection = %+v, want exactly one selected option and one voter", view)
	}
}

func TestVoteCloseRaceAndRepeatedClosePreservePollMetadata(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400010")
	member := mustUser(t, s, "+15551400011")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 140006})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	draft := ordinaryPollDraft()
	draft.PublicVoters = true
	draft.MultipleChoice = true
	draft.ShuffleAnswers = true
	date := time.Now().Add(5 * time.Minute)
	draft.CloseDate = &date
	created, _, err := s.CreatePoll(ctx, creator.ID, creatorRef, draft)
	if err != nil {
		t.Fatalf("create poll: %v", err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d messages, err=%v", len(memberHistory), err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberHistory[0].LocalID}
	creatorBefore := capturePollUpdateState(t, s, creator.ID)
	memberBefore := capturePollUpdateState(t, s, member.ID)
	if _, err = s.ClosePoll(ctx, member.ID, memberRef); !errors.Is(err, store.ErrPollDenied) {
		t.Fatalf("member close = %v, want ErrPollDenied", err)
	}
	assertPollUpdateStateUnchanged(t, s, map[int64]pollUpdateState{creator.ID: creatorBefore, member.ID: memberBefore})

	start := make(chan struct{})
	var wg sync.WaitGroup
	var voteErr error
	var closeChanged bool
	var closeErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, voteErr = s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")})
	}()
	go func() {
		defer wg.Done()
		<-start
		closeChanged, closeErr = s.ClosePoll(ctx, creator.ID, creatorRef)
	}()
	close(start)
	wg.Wait()
	if closeErr != nil || !closeChanged {
		t.Fatalf("close = changed %v err %v, want one closed transition", closeChanged, closeErr)
	}
	if voteErr != nil && !errors.Is(voteErr, store.ErrPollClosed) {
		t.Fatalf("racing vote error = %v, want success or ErrPollClosed", voteErr)
	}
	closed, err := s.PollForMessage(ctx, creator.ID, creatorRef)
	if err != nil {
		t.Fatalf("read closed poll: %v", err)
	}
	if !closed.Closed || closed.ID != created.ID || string(closed.Question) != string(created.Question) || !closed.PublicVoters || !closed.MultipleChoice || !closed.ShuffleAnswers || closed.CloseDate == nil || !closed.CloseDate.Equal(*created.CloseDate) {
		t.Fatalf("closed poll = %+v, want canonical metadata preserved", closed)
	}
	if changed, closeErr := s.ClosePoll(ctx, creator.ID, creatorRef); closeErr != nil || changed {
		t.Fatalf("repeat close = changed %v err %v, want no-op", changed, closeErr)
	}
	closedAgain, err := s.PollForMessage(ctx, creator.ID, creatorRef)
	if err != nil {
		t.Fatalf("read repeated close: %v", err)
	}
	if !reflect.DeepEqual(closed, closedAgain) {
		t.Fatalf("repeat close changed poll metadata/results: before %+v after %+v", closed, closedAgain)
	}
	memberAfter, err := s.PollForMessage(ctx, member.ID, memberRef)
	if err != nil {
		t.Fatalf("read member's result after close: %v", err)
	}
	if voteErr == nil && (!memberAfter.HasVoted || memberAfter.VoterCount != 1) {
		t.Fatalf("vote won close race but result is %+v", memberAfter)
	}
	if errors.Is(voteErr, store.ErrPollClosed) && (memberAfter.HasVoted || memberAfter.VoterCount != 0) {
		t.Fatalf("close won race but a vote was stored: %+v", memberAfter)
	}
	wantChanges := 1
	if voteErr == nil {
		wantChanges++
	}
	for userID, prior := range map[int64]pollUpdateState{creator.ID: creatorBefore, member.ID: memberBefore} {
		got := capturePollUpdateState(t, s, userID)
		if got != (pollUpdateState{pts: prior.pts + wantChanges, events: prior.events + wantChanges}) {
			t.Errorf("user %d state after close race = %+v, want %d durable edits after %+v", userID, got, wantChanges, prior)
		}
		events := eventsOf(t, s, userID, prior.pts)
		localID := creatorRef.LocalID
		if userID == member.ID {
			localID = memberRef.LocalID
		}
		if len(events) != wantChanges {
			t.Errorf("user %d close-race events = %+v, want %d edits for message %d", userID, events, wantChanges, localID)
			continue
		}
		for _, event := range events {
			if event.Type != store.EventEdit || event.LocalID != localID {
				t.Errorf("user %d close-race event = %+v, want edit for message %d", userID, event, localID)
			}
		}
	}
}

func TestPollCleanupKeepsAnotherPeersRetainedCopy(t *testing.T) {
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400012")
	member := mustUser(t, s, "+15551400013")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 140007})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	poll, _, err := s.CreatePoll(ctx, creator.ID, creatorRef, ordinaryPollDraft())
	if err != nil {
		t.Fatalf("create poll: %v", err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d messages, err=%v", len(memberHistory), err)
	}
	memberMessage := memberHistory[0]
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberMessage.LocalID}
	if removed, _, _, err := s.RemoveChatUser(ctx, chat.ID, member.ID, creator.ID); err != nil || !removed {
		t.Fatalf("remove member = %v err=%v", removed, err)
	}
	if _, err := s.DeleteMessages(ctx, creator.ID, []int64{message.LocalID}, true); err != nil {
		t.Fatalf("delete current member copies: %v", err)
	}
	if got := pollRowCount(t, s); got != 1 {
		t.Fatalf("poll rows after creator copy deletion = %d, want retained poll", got)
	}
	retained, ok, err := s.MessageByOwnerLocal(ctx, member.ID, memberMessage.LocalID)
	if err != nil || !ok || retained.Deleted {
		t.Fatalf("removed member's retained message = %+v ok=%v err=%v", retained, ok, err)
	}
	if added, _, _, addErr := s.AddChatUser(ctx, chat.ID, member.ID, creator.ID); addErr != nil || !added {
		t.Fatalf("re-add member = %v err=%v", added, addErr)
	}
	view, err := s.PollForMessage(ctx, member.ID, memberRef)
	if err != nil || view.ID != poll.ID {
		t.Fatalf("rejoined member poll = %+v err=%v, want retained poll %d", view, err, poll.ID)
	}
	if _, err = s.DeleteMessages(ctx, member.ID, []int64{memberMessage.LocalID}, false); err != nil {
		t.Fatalf("delete final retained copy: %v", err)
	}
	if got := pollRowCount(t, s); got != 0 {
		t.Fatalf("poll rows after last copy deletion = %d, want cleanup", got)
	}
	retained, ok, err = s.MessageByOwnerLocal(ctx, member.ID, memberMessage.LocalID)
	if err != nil || !ok || !retained.Deleted {
		t.Fatalf("ordinary message data after poll cleanup = %+v ok=%v err=%v", retained, ok, err)
	}
}

func TestConcurrentLastCopyDeletesSerializePollCleanup(t *testing.T) {
	pgtest.SkipSQLite(t, "uses StorePool raw SQL for concurrent poll cleanup assertions")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400018")
	member := mustUser(t, s, "+15551400019")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll", RandomID: 140010})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	poll, _, err := s.CreatePoll(ctx, creator.ID, creatorRef, ordinaryPollDraft())
	if err != nil {
		t.Fatalf("create poll: %v", err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d messages, err=%v", len(memberHistory), err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberHistory[0].LocalID}
	if _, err = s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")}); err != nil {
		t.Fatalf("record vote before deletes: %v", err)
	}

	first, err := store.StorePool(s).Begin(ctx)
	if err != nil {
		t.Fatalf("begin first delete: %v", err)
	}
	defer func() { _ = first.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	second, err := store.StorePool(s).Begin(ctx)
	if err != nil {
		t.Fatalf("begin second delete: %v", err)
	}
	defer func() { _ = second.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if _, err = first.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, creator.ID); err != nil {
		t.Fatalf("lock first owner: %v", err)
	}
	if _, err = second.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, member.ID); err != nil {
		t.Fatalf("lock second owner: %v", err)
	}
	if tag, e := first.Exec(ctx, `UPDATE messages SET deleted = true WHERE owner_id = $1 AND local_id = $2 AND NOT deleted`, creator.ID, message.LocalID); e != nil || tag.RowsAffected() != 1 {
		t.Fatalf("delete creator copy = rows %d err %v", tag.RowsAffected(), e)
	}

	deleteDone := make(chan struct{})
	var deleteErr error
	go func() {
		_, deleteErr = second.Exec(ctx, `UPDATE messages SET deleted = true WHERE owner_id = $1 AND local_id = $2 AND NOT deleted`, member.ID, memberHistory[0].LocalID)
		close(deleteDone)
	}()
	blocked, waitErr := waitForLockWaiterOrDone(ctx, s, 1, deleteDone)
	if waitErr != nil {
		_ = first.Rollback(ctx) //nolint:errcheck // unblock second delete before failing
		<-deleteDone
		t.Fatalf("wait for second cleanup to lock the canonical poll: %v", waitErr)
	}
	if err = first.Commit(ctx); err != nil {
		t.Fatalf("commit first copy delete: %v", err)
	}
	if blocked {
		<-deleteDone
	}
	if deleteErr != nil {
		t.Fatalf("delete member copy: %v", deleteErr)
	}
	if err = second.Commit(ctx); err != nil {
		t.Fatalf("commit second copy delete: %v", err)
	}
	if got := pollRowCount(t, s); got != 0 {
		t.Fatalf("concurrent last-copy deletes left %d poll rows, want cleanup", got)
	}
	var votes int64
	if err = store.StorePool(s).QueryRow(ctx, `SELECT count(*) FROM poll_votes WHERE poll_id = $1`, poll.ID).Scan(&votes); err != nil {
		t.Fatalf("count retained votes: %v", err)
	}
	if votes != 0 {
		t.Fatalf("concurrent last-copy deletes left %d votes, want cleanup", votes)
	}
}

func TestExpiredQuizReadRevealsKeyWithoutExplicitClose(t *testing.T) {
	pgtest.SkipSQLite(t, "uses StorePool raw SQL to expire poll deadlines")
	t.Parallel()
	s := open(t)
	ctx := context.Background()
	creator := mustUser(t, s, "+15551400020")
	member := mustUser(t, s, "+15551400021")
	chat := chatWith(t, s, creator, member)
	message, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "quiz", RandomID: 140011})
	creatorRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
	draft := store.PollDraft{
		Question:         []byte("Question"),
		Answers:          []store.PollAnswer{{Option: []byte("a"), Text: []byte("A"), Correct: true}, {Option: []byte("b"), Text: []byte("B")}},
		Quiz:             true,
		RevotingDisabled: true,
		CloseDate:        func() *time.Time { date := time.Now().Add(5 * time.Minute); return &date }(),
		Solution:         []byte("A is correct"),
	}
	if _, _, err := s.CreatePoll(ctx, creator.ID, creatorRef, draft); err != nil {
		t.Fatalf("create timed quiz: %v", err)
	}
	memberHistory, err := s.History(ctx, member.ID, store.PeerTypeChat, chat.ID, 0, 10)
	if err != nil || len(memberHistory) != 1 {
		t.Fatalf("member history = %d messages, err=%v", len(memberHistory), err)
	}
	memberRef := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: memberHistory[0].LocalID}
	if _, err = store.StorePool(s).Exec(ctx, `UPDATE polls SET close_date = clock_timestamp() - interval '1 second' WHERE creator_id = $1`, creator.ID); err != nil {
		t.Fatalf("expire quiz deadline: %v", err)
	}
	view, err := s.PollForMessage(ctx, member.ID, memberRef)
	if err != nil {
		t.Fatalf("read expired quiz: %v", err)
	}
	if !view.Closed || !pollAnswer(t, view, "a").Correct || string(view.Solution) != "A is correct" {
		t.Fatalf("expired quiz view = %+v, want effective closed state and revealed answer key", view)
	}
	if _, err = s.CastPollVote(ctx, member.ID, memberRef, [][]byte{[]byte("a")}); !errors.Is(err, store.ErrPollClosed) {
		t.Fatalf("vote after expiry = %v, want ErrPollClosed", err)
	}
}

type pollUpdateState struct {
	pts    int
	events int
}

func ordinaryPollDraft() store.PollDraft {
	return store.PollDraft{
		Question: []byte("Choose one"),
		Answers:  []store.PollAnswer{{Option: []byte("a"), Text: []byte("A")}, {Option: []byte("b"), Text: []byte("B")}},
	}
}

func pollAnswer(t *testing.T, poll store.Poll, option string) store.PollAnswer {
	t.Helper()
	for _, answer := range poll.Answers {
		if string(answer.Option) == option {
			return answer
		}
	}
	t.Fatalf("poll %d has no answer option %q: %+v", poll.ID, option, poll.Answers)
	return store.PollAnswer{}
}

func pollRowCount(t *testing.T, s *store.Store) int64 {
	t.Helper()
	rows, err := store.QueryStoreSQLForTest(context.Background(), s, "SELECT count(*) FROM polls")
	if err != nil {
		t.Fatalf("query poll row count: %v", err)
	}
	defer rows.Close()
	var count int64
	if !rows.Next() {
		t.Fatalf("read poll row count: %v", rows.Err())
	}
	if err := rows.Scan(&count); err != nil {
		t.Fatalf("count poll rows: %v", err)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate poll row count: %v", err)
	}
	return count
}

func capturePollUpdateState(t *testing.T, s *store.Store, userID int64) pollUpdateState {
	t.Helper()
	ctx := context.Background()
	state, err := s.State(ctx, userID)
	if err != nil {
		t.Fatalf("read state for %d: %v", userID, err)
	}
	events, err := s.EventsSince(ctx, userID, 0)
	if err != nil {
		t.Fatalf("read events for %d: %v", userID, err)
	}
	return pollUpdateState{pts: state.Pts, events: len(events)}
}

func assertPollUpdateStateUnchanged(t *testing.T, s *store.Store, before map[int64]pollUpdateState) {
	t.Helper()
	for userID, prior := range before {
		if got := capturePollUpdateState(t, s, userID); got != prior {
			t.Errorf("user %d update state changed: before %+v after %+v", userID, prior, got)
		}
	}
}

func waitForLockWaiterOrDone(ctx context.Context, s *store.Store, minWaiters int, done <-chan struct{}) (bool, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-done:
			return false, nil
		default:
		}
		var waiters int
		if err := store.StorePool(s).QueryRow(ctx,
			`SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'`,
		).Scan(&waiters); err != nil {
			return false, err
		}
		if waiters >= minWaiters {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("waited 10s for %d lock waiters", minWaiters)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestDeleteMessagesBatchLocksPollsInStableOrder(t *testing.T) {
	pgtest.SkipSQLite(t, "uses PostgreSQL lock inspection for poll-row contention")
	t.Parallel()
	s := open(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	creator := mustUser(t, s, "+15551400020")
	first := mustUser(t, s, "+15551400021")
	second := mustUser(t, s, "+15551400022")
	chat := chatWith(t, s, creator, first, second)

	firstMessage, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll P", RandomID: 140011})
	secondMessage, _ := sendChat(t, s, store.FanOut{ChatID: chat.ID, FromID: creator.ID, Text: "poll Q", RandomID: 140012})
	for _, message := range []store.Message{firstMessage, secondMessage} {
		ref := store.PollMessageRef{PeerType: store.PeerTypeChat, PeerID: chat.ID, LocalID: message.LocalID}
		if _, _, err := s.CreatePoll(ctx, creator.ID, ref, ordinaryPollDraft()); err != nil {
			t.Fatalf("create poll for %q: %v", message.Text, err)
		}
	}

	copyLocalID := func(ownerID int64, text string) int64 {
		t.Helper()
		history, err := s.History(ctx, ownerID, store.PeerTypeChat, chat.ID, 0, 20)
		if err != nil {
			t.Fatalf("history for owner %d: %v", ownerID, err)
		}
		for _, message := range history {
			if message.Text == text {
				return message.LocalID
			}
		}
		t.Fatalf("owner %d has no copy of %q", ownerID, text)
		return 0
	}
	firstP, firstQ := copyLocalID(first.ID, "poll P"), copyLocalID(first.ID, "poll Q")
	secondP, secondQ := copyLocalID(second.ID, "poll P"), copyLocalID(second.ID, "poll Q")

	entered := make(chan int64, 4)
	resume := make(chan struct{})
	var resumeOnce sync.Once
	unblock := func() { resumeOnce.Do(func() { close(resume) }) }
	store.SetDeleteCopyHook(s, func(ownerID, _ int64) {
		entered <- ownerID
		<-resume
	})
	type result struct {
		ownerID int64
		err     error
	}
	done := make(chan result, 2)
	started := 0
	doneCount := 0
	t.Cleanup(func() {
		unblock()
		for doneCount < started {
			select {
			case <-done:
				doneCount++
			case <-time.After(5 * time.Second):
				cancel()
				return
			}
		}
		store.SetDeleteCopyHook(s, nil)
	})
	go func() {
		_, err := s.DeleteMessages(ctx, first.ID, []int64{firstP, firstQ}, false)
		done <- result{ownerID: first.ID, err: err}
	}()
	started++
	select {
	case ownerID := <-entered:
		if ownerID != first.ID {
			t.Fatalf("first delete hook owner = %d, want %d", ownerID, first.ID)
		}
	case r := <-done:
		doneCount++
		t.Fatalf("first batch returned before its first deleted copy: %v", r.err)
	case <-ctx.Done():
		t.Fatalf("first batch did not reach its first delete: %v", ctx.Err())
	}

	go func() {
		_, err := s.DeleteMessages(ctx, second.ID, []int64{secondQ, secondP}, false)
		done <- result{ownerID: second.ID, err: err}
	}()
	started++

	// With stable poll-row locking the second transaction must wait for the
	// first transaction's lowest poll ID before it can delete its first copy.
	// The previous per-copy trigger order instead lets it delete Q and reach the
	// hook while the first transaction holds P, creating a P/Q lock cycle.
	waitCtx, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	lockWait := make(chan error, 1)
	go func() { lockWait <- store.WaitForLockWaiters(waitCtx, s, 1) }()
	secondReachedDelete := false
	blockedOnPoll := false
	select {
	case ownerID := <-entered:
		secondReachedDelete = ownerID == second.ID
	case err := <-lockWait:
		blockedOnPoll = err == nil
	case r := <-done:
		doneCount++
		t.Fatalf("batch for owner %d returned before serialized poll locking: %v", r.ownerID, r.err)
	case <-ctx.Done():
		t.Fatalf("second batch neither blocked nor reached a delete: %v", ctx.Err())
	}
	cancelWait()
	unblock()

	for doneCount < started {
		select {
		case r := <-done:
			doneCount++
			if r.err != nil {
				t.Errorf("delete batch for owner %d: %v", r.ownerID, r.err)
			}
		case <-ctx.Done():
			t.Fatalf("delete batches did not finish: %v", ctx.Err())
		}
	}
	if secondReachedDelete {
		t.Fatal("opposite-order batch deleted its first copy while another batch held a poll row")
	}
	if !blockedOnPoll {
		t.Fatal("second batch did not wait on the poll row before deleting a copy")
	}
}
