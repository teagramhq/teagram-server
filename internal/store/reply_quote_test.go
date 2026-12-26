package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store"
)

const quoteTargetText = "The quick brown fox"

// storedQuote is what quoting "brown fox" from quoteTargetText, with "quick
// brown" in bold, must leave on a reply.
func assertStoredQuote(t *testing.T, got store.Quote, where string) {
	t.Helper()
	if got.Text != "brown fox" || got.Offset != 10 {
		t.Errorf("%s: quote = %q at %d, want %q at 10", where, got.Text, got.Offset, "brown fox")
	}
	entities := store.DecodeMessageEntities([]byte(got.Entities))
	want := store.PollDescriptionEntity{Type: store.PollDescriptionEntityBold, Offset: 0, Length: 5}
	if len(entities) != 1 || entities[0] != want {
		t.Errorf("%s: quote entities = %+v, want %+v", where, entities, want)
	}
}

func quoteTargetEntities() []store.PollDescriptionEntity {
	return []store.PollDescriptionEntity{{Type: store.PollDescriptionEntityBold, Offset: 4, Length: 11}}
}

func TestStoredReplyQuoteInDialogs(t *testing.T) {
	t.Parallel()
	f := newAlbumFixture(t)
	ctx := context.Background()
	mustUser(t, f.s, "+15559186000") // the server administrator, who cannot be erased
	a, b := mustUser(t, f.s, "+15559186001"), mustUser(t, f.s, "+15559186002")
	quote := store.QuoteRequest{Text: "brown fox"}

	send := func(text string, randomID, replyTo int64, entities []store.PollDescriptionEntity, quoted store.QuoteRequest) (store.Message, error) {
		message, _, _, _, err := f.s.SendMessageWithEntities(ctx, a.ID, b.ID, text, randomID, 0, replyTo, entities, quoted)
		return message, err
	}
	original, err := send(quoteTargetText, 1, 0, quoteTargetEntities(), store.QuoteRequest{})
	if err != nil {
		t.Fatalf("send original: %v", err)
	}
	reply, err := send("private reply", 2, original.LocalID, nil, quote)
	if err != nil {
		t.Fatalf("send reply: %v", err)
	}
	assertStoredQuote(t, reply.Quote, "private reply")
	if _, err = send("refused", 3, original.LocalID, nil, store.QuoteRequest{Text: "brown dog"}); !errors.Is(err, store.ErrQuoteTextInvalid) {
		t.Fatalf("mismatched quote = %v, want ErrQuoteTextInvalid", err)
	}

	album := albumOf(a.ID, 61, 610, f.granted(t, a.ID, true), f.granted(t, a.ID, true))
	album.ReplyToMsgID, album.Quote = original.LocalID, quote
	sent, err := f.s.SendUserAlbum(ctx, b.ID, album)
	if err != nil {
		t.Fatalf("send album: %v", err)
	}
	for _, message := range sent.Messages {
		assertStoredQuote(t, message.Quote, "private album")
	}

	history, err := f.s.History(ctx, b.ID, store.PeerTypeUser, a.ID, 0, 10)
	if err != nil || len(history) != 4 {
		t.Fatalf("recipient history = %d, %v; want four messages", len(history), err)
	}
	for _, message := range history[:3] {
		assertStoredQuote(t, message.Quote, "recipient history")
	}
	if history[3].Quote != (store.Quote{}) {
		t.Errorf("original quotes %+v", history[3].Quote)
	}

	chat, err := f.s.CreateChat(ctx, a.ID, "Quotes", []int64{b.ID})
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}
	root, _, _, err := f.s.SendChatMessage(ctx, store.FanOut{ChatID: chat.ID, FromID: a.ID, Text: quoteTargetText, RandomID: 4, Entities: quoteTargetEntities()})
	if err != nil {
		t.Fatalf("send group original: %v", err)
	}
	groupReply, _, _, err := f.s.SendChatMessage(ctx, store.FanOut{ChatID: chat.ID, FromID: a.ID, Text: "group reply", RandomID: 5, ReplyToMsgID: root.LocalID, Quote: quote})
	if err != nil {
		t.Fatalf("send group reply: %v", err)
	}
	assertStoredQuote(t, groupReply.Quote, "group reply")
	album = albumOf(a.ID, 62, 620, f.granted(t, a.ID, true), f.granted(t, a.ID, true))
	album.ReplyToMsgID, album.Quote = root.LocalID, quote
	if sent, err = f.s.SendChatAlbum(ctx, chat.ID, album); err != nil {
		t.Fatalf("send group album: %v", err)
	}
	for _, message := range sent.Messages {
		assertStoredQuote(t, message.Quote, "group album")
	}
	found, err := f.s.SearchMessages(ctx, b.ID, store.PeerTypeChat, chat.ID, "reply", 0, 10)
	if err != nil || len(found) != 1 {
		t.Fatalf("search group = %d, %v; want the reply", len(found), err)
	}
	assertStoredQuote(t, found[0].Quote, "group search")

	// Erasing the replier empties their rows, quote included.
	if err = f.s.EraseAccount(ctx, a.ID, time.Now()); err != nil {
		t.Fatalf("erase account: %v", err)
	}
	var kept int
	if err = f.db.QueryRow(ctx, `SELECT count(*) FROM messages WHERE owner_id = $1
		AND (quote_text IS NOT NULL OR quote_entities IS NOT NULL OR quote_offset IS NOT NULL)`, a.ID).Scan(&kept); err != nil {
		t.Fatalf("count erased quotes: %v", err)
	}
	if kept != 0 {
		t.Errorf("erased account still holds %d quotes", kept)
	}
}

func TestStoredReplyQuoteOnEveryChannelRead(t *testing.T) {
	t.Parallel()
	f := newAlbumFixture(t)
	ctx := context.Background()
	owner := mustUser(t, f.s, "+15559186011")
	channel, err := f.s.CreateChannel(ctx, owner.ID, "Quotes", "", true)
	if err != nil {
		t.Fatalf("create megagroup: %v", err)
	}
	quote := store.QuoteRequest{Text: "brown fox"}
	root, _, _, err := f.s.PostChannelMessageAsWithEntities(ctx, channel.ID, owner.ID, quoteTargetText, 1, nil, 0, quoteTargetEntities(), store.QuoteRequest{})
	if err != nil {
		t.Fatalf("post original: %v", err)
	}

	album := albumOf(owner.ID, 63, 630, f.granted(t, owner.ID, true), f.granted(t, owner.ID, true))
	album.ReplyToMsgID, album.Quote = root.LocalID, quote
	posted, err := f.s.PostChannelAlbumAs(ctx, channel.ID, album)
	if err != nil {
		t.Fatalf("post album: %v", err)
	}
	for _, message := range posted.Messages {
		assertStoredQuote(t, message.Quote, "channel album")
	}
	// The newest post is the dialog's top message.
	reply, _, _, err := f.s.PostChannelMessageAsWithEntities(ctx, channel.ID, owner.ID, "channel reply", 2, nil, root.LocalID, nil, quote)
	if err != nil {
		t.Fatalf("post reply: %v", err)
	}
	assertStoredQuote(t, reply.Quote, "channel post")
	pinned := int32(reply.LocalID) //nolint:gosec // G115: test post id
	if _, _, err = f.s.SetChannelPinnedMessage(ctx, channel.ID, owner.ID, &pinned); err != nil {
		t.Fatalf("pin reply: %v", err)
	}

	check := func(where string, messages []store.ChannelMessage, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		seen := false
		for _, message := range messages {
			if message.LocalID != reply.LocalID {
				continue
			}
			seen = true
			assertStoredQuote(t, message.Quote, where)
		}
		if !seen {
			t.Errorf("%s: reply %d is missing from %d posts", where, reply.LocalID, len(messages))
		}
	}
	messages, err := f.s.ChannelHistory(ctx, channel.ID, 0, 10)
	check("history", messages, err)
	messages, _, err = f.s.ChannelHistoryWithOffset(ctx, channel.ID, owner.ID, 0, 0, 0, 0, 0, 10)
	check("history with offset", messages, err)
	messages, _, err = f.s.ChannelHistoryWithOffset(ctx, channel.ID, owner.ID, 0, time.Now().Add(time.Hour).Unix(), 0, 0, 0, 10)
	check("history by date", messages, err)
	replies, err := f.s.ChannelRepliesWithOffset(ctx, channel.ID, owner.ID, root.LocalID, 0, 0, 0, 0, 10)
	check("replies", replies.Messages, err)
	messages, err = f.s.SearchChannelPosts(ctx, owner.ID, channel.ID, "reply", 0, 10)
	check("search", messages, err)
	messages, _, err = f.s.SearchFilteredChannelPosts(ctx, owner.ID, channel.ID, "reply", store.MediaSearchFilterURL, 0, 10)
	if err != nil || len(messages) != 0 {
		t.Fatalf("filtered search without links = %d, %v", len(messages), err)
	}
	messages, err = f.s.SearchPinnedChannelPost(ctx, owner.ID, channel.ID, "", 0, 10)
	check("pinned search", messages, err)

	dialogs, err := f.s.ChannelDialogsForUser(ctx, owner.ID)
	if err != nil || len(dialogs) != 1 || dialogs[0].Top == nil {
		t.Fatalf("dialogs = %+v, %v", dialogs, err)
	}
	check("dialogs", []store.ChannelMessage{*dialogs[0].Top}, nil)
	// Peer dialogs are not ported to SQLite (CloudDraftsForPeers is pending).
	if os.Getenv("TG_DIALECT") != "sqlite" {
		snapshot, err := f.s.PeerDialogsSnapshot(ctx, owner.ID, []store.PeerDialogKey{{PeerType: store.PeerTypeChannel, PeerID: channel.ID}})
		if err != nil || len(snapshot.Dialogs) != 1 || snapshot.Dialogs[0].ChannelMessage == nil {
			t.Fatalf("peer dialogs = %+v, %v", snapshot.Dialogs, err)
		}
		check("peer dialogs", []store.ChannelMessage{*snapshot.Dialogs[0].ChannelMessage}, nil)
	}
}

// Poll replies keep their quote, and a quote of a poll's description takes the
// formatting the poll holds.
func TestStoredReplyQuoteOnPolls(t *testing.T) {
	t.Parallel()
	f := newAlbumFixture(t)
	ctx := context.Background()
	mustUser(t, f.s, "+15559186020") // the server administrator
	a, b := mustUser(t, f.s, "+15559186021"), mustUser(t, f.s, "+15559186022")
	quote := store.QuoteRequest{Text: "brown fox"}
	draft := ordinaryPollDraft()
	draft.DescriptionEntities = quoteTargetEntities()

	// Each helper sends one poll and returns the sender's stored message.
	private := func(randomID int64, text string, poll store.PollDraft, replyTo int64, quoted store.QuoteRequest) store.Message {
		t.Helper()
		message, perOwner, _, _, err := f.s.SendUserPollMessage(ctx, a.ID, b.ID, randomID, text, poll, replyTo, quoted)
		if err != nil || perOwner[b.ID] == 0 {
			t.Fatalf("send private poll %q: %v", text, err)
		}
		return message
	}
	saved := func(randomID int64, text string, poll store.PollDraft, replyTo int64, quoted store.QuoteRequest) store.Message {
		t.Helper()
		message, pts, _, _, err := f.s.SendSavedPollMessage(ctx, a.ID, randomID, text, poll, replyTo, quoted)
		if err != nil || pts == 0 {
			t.Fatalf("send saved poll %q: %v", text, err)
		}
		return message
	}

	target := private(1, quoteTargetText, draft, 0, store.QuoteRequest{})
	assertStoredQuote(t, private(2, "poll reply", ordinaryPollDraft(), target.LocalID, quote).Quote, "private poll")
	history, err := f.s.History(ctx, b.ID, store.PeerTypeUser, a.ID, 0, 1)
	if err != nil || len(history) != 1 {
		t.Fatalf("recipient history = %d, %v", len(history), err)
	}
	assertStoredQuote(t, history[0].Quote, "private poll recipient")

	target = saved(3, quoteTargetText, draft, 0, store.QuoteRequest{})
	assertStoredQuote(t, saved(4, "saved poll reply", ordinaryPollDraft(), target.LocalID, quote).Quote, "saved poll")

	channel, err := f.s.CreateChannel(ctx, a.ID, "Quotes", "", true)
	if err != nil {
		t.Fatalf("create megagroup: %v", err)
	}
	post := func(randomID int64, text string, poll store.PollDraft, replyTo int64, quoted store.QuoteRequest) store.ChannelMessage {
		t.Helper()
		message, _, pts, _, err := f.s.PostChannelPollAs(ctx, channel.ID, a.ID, randomID, text, poll, replyTo, quoted)
		if err != nil || pts == 0 {
			t.Fatalf("post poll %q: %v", text, err)
		}
		return message
	}
	root := post(5, quoteTargetText, draft, 0, store.QuoteRequest{})
	assertStoredQuote(t, post(6, "channel poll reply", ordinaryPollDraft(), root.LocalID, quote).Quote, "channel poll")
}

// A quote can take custom emoji from as many sets as an account can publish, and
// the send holds its conversation locks while it locks them.
func TestStickerDocumentLockQueriesDoNotGrowWithSets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newAlbumFixture(t)
	owner := mustUser(t, f.s, "+15559186030")
	documents := make([]int64, store.MaxUserStickerSetsPerAccount)
	for i := range documents {
		file := storedFileWithBytes(t, f.s, owner.ID)
		_, err := createStickerSetWithTestFingerprints(t, ctx, f.s, store.UserStickerSet{
			CreatorID: owner.ID, Title: "Emoji", ShortName: fmt.Sprintf("quote_lock_%d", i), Kind: "emojis",
		}, []store.UserStickerSetItem{{
			FileID: file.ID, AccessHash: file.AccessHash, Size: file.Size, Emoji: "⭐", Format: "TGS", Width: 100, Height: 100,
		}}, file)
		if err != nil {
			t.Fatalf("create set %d: %v", i, err)
		}
		documents[i] = file.ID
	}

	lock := func(ids []int64) int {
		t.Helper()
		live, queries, err := store.LockUserStickerDocumentsForTest(ctx, f.s, ids)
		if err != nil || live != len(ids) {
			t.Fatalf("lock %d documents: %d live, %v", len(ids), live, err)
		}
		return queries
	}
	if one, all := lock(documents[:1]), lock(documents); all != one {
		t.Fatalf("locking %d sets took %d queries, one set took %d", len(documents), all, one)
	}
}
