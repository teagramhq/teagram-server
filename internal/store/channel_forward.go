package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// ErrSlowModeMultiMessages rejects a plain member's forward of more than one
// message or one album while slow mode is on.
var ErrSlowModeMultiMessages = errors.New("store: slow mode allows one message or one album")

// ChannelForwardedPost is one post a forward into a channel stored, or had
// already stored under its random_id. Duplicate is set when the post was stored
// before this request, or by an earlier item of its batch with the same
// random_id.
type ChannelForwardedPost struct {
	Message   ChannelMessage
	Pts       int
	Duplicate bool
}

// ChannelForwardItem is the content of one post about to be forwarded, read
// from the source rows the forward holds.
type ChannelForwardItem struct {
	Text              string
	StickerDocumentID int64
	// FileID and FileKind are zero when the item carries no file.
	FileID        int64
	FileKind      FileKind
	ContentSHA256 []byte
}

// ChannelForwardOptions carries the policy of one destination channel.
type ChannelForwardOptions struct {
	// DemoGeneralAdmit is set if and only if the destination is the demo
	// General chat. A forward there refuses a file that is not a photo or a
	// sticker from a set with ErrNotMember, ahead of what the channel's
	// permissions say, and lets a sticker through a send_docs ban, as a sticker
	// send does. The function decides the whole batch before anything is
	// written and returns the rate limit charges to commit with it. It runs
	// inside the write transaction, so it must not query the store. Its error
	// is returned as is.
	DemoGeneralAdmit func([]ChannelForwardItem) ([]RateLimitCharge, error)
}

// ChannelForwardRetry answers a forward whose every random_id is already stored
// in the channel. The caller's right to post is checked first, so a random_id
// answers nothing to somebody who may not post. fresh indexes the items that are
// not stored yet; when there is any, no posts are returned.
func (s *Store) ChannelForwardRetry(
	ctx context.Context, channelID, userID int64, randomIDs []int64,
) (posts []ChannelForwardedPost, fresh []int, err error) {
	if channelID == 0 || userID == 0 || len(randomIDs) == 0 {
		return nil, nil, ErrMessageInvalid
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin channel forward retry: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	if _, err = lockChannelForForward(ctx, qtx, channelID, userID); err != nil {
		return nil, nil, err
	}
	if _, err = checkChannelMediaPostRights(ctx, qtx, channelID, userID); err != nil {
		return nil, nil, err
	}
	held, err := heldChannelForwards(ctx, qtx, channelID, userID, randomIDs)
	if err != nil {
		return nil, nil, err
	}
	if fresh = freshChannelForwards(randomIDs, held); len(fresh) > 0 {
		return nil, fresh, nil
	}
	for _, randomID := range randomIDs {
		posts = append(posts, held[randomID])
	}
	return posts, nil, nil
}

// freshChannelForwards indexes the items that become posts: those whose
// random_id is neither held nor taken by an earlier item of the batch.
func freshChannelForwards(randomIDs []int64, held map[int64]ChannelForwardedPost) []int {
	var fresh []int
	seen := make(map[int64]bool)
	for i, randomID := range randomIDs {
		if _, ok := held[randomID]; ok || seen[randomID] {
			continue
		}
		if randomID != 0 {
			seen[randomID] = true
		}
		fresh = append(fresh, i)
	}
	return fresh
}

// lockChannelForForward takes the destination's channel_state lock. Somebody
// who may not post is rejected before the state row is created or locked; the
// caller repeats the rights check under the lock, which is the one that decides.
func lockChannelForForward(ctx context.Context, qtx Querier, channelID, userID int64) (db.ChannelState, error) {
	if _, err := checkPostRights(ctx, qtx, channelID, userID); err != nil {
		return db.ChannelState{}, err
	}
	if err := qtx.EnsureChannelState(ctx, channelID); err != nil {
		return db.ChannelState{}, fmt.Errorf("ensure channel state for forward: %w", err)
	}
	state, err := qtx.LockChannelState(ctx, channelID)
	if err != nil {
		return db.ChannelState{}, fmt.Errorf("lock channel state for forward: %w", err)
	}
	return state, nil
}

// heldChannelForwards returns, by random_id, the forwarded posts userID already
// stored, in a fixed number of statements. A random_id naming anything else in
// the channel is refused, never answered with that post.
func heldChannelForwards(
	ctx context.Context, qtx Querier, channelID, userID int64, randomIDs []int64,
) (map[int64]ChannelForwardedPost, error) {
	rows, expired, err := albumDedupRows(ctx, len(randomIDs),
		func(ctx context.Context) ([]int64, error) {
			expired, err := qtx.ExpiredChannelMessageRandomIDs(ctx, db.ExpiredChannelMessageRandomIDsParams{
				ChannelID: channelID, RandomIds: randomIDs,
			})
			if err != nil {
				return nil, fmt.Errorf("channel forward expired random_id lookup: %w", err)
			}
			return expired, nil
		},
		func(ctx context.Context) ([]db.ChannelMessagesByRandomIDsRow, error) {
			rows, err := qtx.ChannelMessagesByRandomIDs(ctx, db.ChannelMessagesByRandomIDsParams{
				ChannelID: channelID, RandomIds: randomIDs,
			})
			if err != nil {
				return nil, fmt.Errorf("channel forward random_id lookup: %w", err)
			}
			return rows, nil
		},
	)
	if err != nil {
		return nil, err
	}
	if expired {
		return nil, ErrRandomIDDuplicate
	}
	held := make(map[int64]ChannelForwardedPost, len(rows))
	if len(rows) == 0 {
		return held, nil
	}
	localIDs := make([]int64, len(rows))
	for i, row := range rows {
		if row.Deleted || row.FromID != userID || !row.FwdDate.Valid {
			return nil, ErrRandomIDDuplicate
		}
		localIDs[i] = row.LocalID
	}
	events, err := qtx.ChannelNewMessagePtsByLocalIDs(ctx, db.ChannelNewMessagePtsByLocalIDsParams{
		ChannelID: channelID, LocalIds: localIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("channel forward post pts: %w", err)
	}
	pts := make(map[int64]int, len(events))
	for _, event := range events {
		pts[event.LocalID] = int(event.Pts)
	}
	for _, row := range rows {
		postPts, ok := pts[row.LocalID]
		if !ok {
			return nil, fmt.Errorf("%w: channel %d post %d", ErrPtsUnknown, channelID, row.LocalID)
		}
		held[row.RandomID] = ChannelForwardedPost{
			Message: channelMessageFromFields(channelMsgFields(row)), Pts: postPts, Duplicate: true,
		}
	}
	return held, nil
}

// ForwardChannelMessages posts sources into a channel or supergroup as userID,
// one post and one pts step each, all of them or none. Who may post, and what a
// supergroup member may post, is decided here under the locks the writes hold.
// A channel source is authorised and read as ForwardMessages reads it; a chat
// or 1:1 source is the caller's own copy, which the caller resolved.
//
// Lock order: destination channel_state, the two channels' participant rows by
// ascending channel id, source posts, sticker sets, files, rate limits. The
// account locks ForwardMessages takes are deliberately not taken: joining by
// username takes them after channel_state.
func (s *Store) ForwardChannelMessages(
	ctx context.Context, channelID, userID int64, sources []ForwardSource, randomIDs []int64, opts ChannelForwardOptions,
) ([]ChannelForwardedPost, error) {
	if channelID == 0 || userID == 0 || len(sources) == 0 || len(randomIDs) != len(sources) {
		return nil, ErrMessageInvalid
	}
	for _, src := range sources {
		if src.StickerDocumentID != 0 && src.FileID != 0 {
			return nil, ErrMessageInvalid
		}
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin channel forward: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	state, err := lockChannelForForward(ctx, qtx, channelID, userID)
	if err != nil {
		return nil, err
	}
	if sourceID := sources[0].ChannelID; sourceID != 0 && sourceID < channelID {
		// Only takes the lock in order; lockChannelForwardSources decides.
		_, err = qtx.ChannelParticipantForForward(ctx, db.ChannelParticipantForForwardParams{
			ChannelID: sourceID, UserID: userID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("lock channel forward source participant: %w", err)
		}
	}
	// The row lock, for text too: a demotion or ban committing now is seen.
	role, err := checkChannelMediaPostRights(ctx, qtx, channelID, userID)
	if err != nil {
		return nil, err
	}

	held, err := heldChannelForwards(ctx, qtx, channelID, userID, randomIDs)
	if err != nil {
		return nil, err
	}
	fresh := freshChannelForwards(randomIDs, held)
	if len(fresh) == 0 {
		posts := make([]ChannelForwardedPost, len(randomIDs))
		for i, randomID := range randomIDs {
			posts[i] = held[randomID]
		}
		return posts, nil
	}

	resolved, err := lockChannelForwardSources(ctx, qtx, userID, sources)
	if err != nil {
		return nil, err
	}
	// A poll is linked to its source post and would arrive as a bare caption.
	if sourceID := resolved[0].source.ChannelID; sourceID != 0 {
		postIDs := make([]int64, len(fresh))
		for j, i := range fresh {
			postIDs[j] = int64(resolved[i].source.ChannelPost)
		}
		polls, err := qtx.ChannelPollMessageLocalIDs(ctx, db.ChannelPollMessageLocalIDsParams{
			ChannelID: sourceID, LocalIds: postIDs,
		})
		if err != nil {
			return nil, fmt.Errorf("check forwarded channel polls: %w", err)
		}
		if len(polls) > 0 {
			return nil, ErrMessageInvalid
		}
	}
	albumIDs, err := forwardAlbumIDs(resolved, randomIDs, held)
	if err != nil {
		return nil, err
	}
	var stickerIDs, fileIDs []int64
	for _, i := range fresh {
		if id := resolved[i].source.StickerDocumentID; id > 0 {
			stickerIDs = append(stickerIDs, id)
		}
		if id := resolved[i].source.FileID; id != 0 {
			fileIDs = append(fileIDs, id)
		}
	}
	if err = lockLiveUserStickerDocuments(ctx, qtx, stickerIDs...); err != nil {
		return nil, err
	}
	if err = lockFileRefs(ctx, qtx, fileIDs...); err != nil {
		return nil, err
	}
	files := make(map[int64]db.File, len(fileIDs))
	if len(fileIDs) > 0 {
		rows, err := qtx.FilesByIDs(ctx, fileIDs)
		if err != nil {
			return nil, fmt.Errorf("load forwarded files: %w", err)
		}
		for _, file := range rows {
			files[file.ID] = file
		}
	}

	channel, err := qtx.ChannelPostDefaults(ctx, channelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	}
	if err != nil {
		return nil, fmt.Errorf("channel forward defaults: %w", err)
	}
	demoGeneral := opts.DemoGeneralAdmit != nil
	if demoGeneral {
		for _, file := range files {
			if FileKind(file.MediaKind) != FileKindPhoto {
				return nil, ErrNotMember
			}
		}
	}
	items := make([]ChannelForwardItem, 0, len(fresh))
	for _, i := range fresh {
		src := resolved[i].source
		item := ChannelForwardItem{Text: src.Text, StickerDocumentID: src.StickerDocumentID}
		var mediaRights []string
		if src.FileID != 0 {
			file, ok := files[src.FileID]
			if !ok {
				return nil, ErrFileMissing
			}
			item.FileID, item.FileKind, item.ContentSHA256 = file.ID, FileKind(file.MediaKind), file.ContentSha256
			mediaRights = file.SubtypeRights
		}
		if src.StickerDocumentID != 0 {
			mediaRights = []string{"send_stickers"}
		}
		if channel.Megagroup {
			if err = checkChannelForwardRestriction(channel.DefaultBannedRights,
				role >= channelRoleAdmin, src, mediaRights, demoGeneral); err != nil {
				return nil, err
			}
		}
		items = append(items, item)
	}
	if channel.Megagroup && role == channelRoleMember {
		if err = checkChannelForwardSlowMode(ctx, qtx, channelID, userID, resolved); err != nil {
			return nil, err
		}
	}
	var charges []RateLimitCharge
	if demoGeneral {
		if charges, err = opts.DemoGeneralAdmit(items); err != nil {
			return nil, err
		}
	}
	var postAuthor *string
	if !channel.Megagroup && channel.Signatures {
		name, err := channelPostAuthorName(ctx, qtx, userID)
		if err != nil {
			return nil, err
		}
		if name != "" {
			postAuthor = &name
		}
	}

	if err = requireChannelStateCapacity(channelID, state.Pts, state.NextLocalID, int64(len(fresh)), int64(len(fresh))); err != nil {
		return nil, err
	}
	inserted, err := insertChannelForwards(ctx, qtx, channelID, userID, randomIDs, resolved, fresh, albumIDs, postAuthor)
	if err != nil {
		return nil, err
	}
	posts := make([]ChannelForwardedPost, len(randomIDs))
	next := 0
	for i, randomID := range randomIDs {
		if next == len(fresh) || fresh[next] != i {
			posts[i] = held[randomID]
			continue
		}
		posts[i] = inserted[next]
		next++
		if randomID != 0 {
			// A repeat later in the batch answers with this post.
			repeat := posts[i]
			repeat.Duplicate = true
			held[randomID] = repeat
		}
	}
	n, err := qtx.UpdateChannelPostMarker(ctx, db.UpdateChannelPostMarkerParams{ChannelID: channelID, UserID: userID})
	if err != nil {
		return nil, fmt.Errorf("update channel post marker: %w", err)
	}
	if n != 1 {
		return nil, ErrNotMember
	}
	if err = s.consumeRateLimitChargesTx(ctx, qtx, userID, charges); err != nil {
		return nil, fmt.Errorf("charge channel forward rate limits: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit channel forward: %w", err)
	}
	return posts, nil
}

// checkChannelForwardRestriction applies a supergroup's default restrictions to
// one forwarded item as to a send of it.
func checkChannelForwardRestriction(
	banned []string, exempt bool, src ForwardSource, mediaRights []string, demoGeneral bool,
) error {
	restriction := checkDefaultMessageRestriction
	if demoGeneral && src.StickerDocumentID != 0 {
		restriction = checkDemoGeneralChatStickerRestriction
	}
	return restriction(banned, exempt, src.FileID != 0 || src.StickerDocumentID != 0, mediaRights)
}

// checkChannelForwardSlowMode holds a plain member to one message or one album
// per slow mode window.
func checkChannelForwardSlowMode(ctx context.Context, qtx Querier, channelID, userID int64, sources []resolvedForwardSource) error {
	state, err := channelSlowModeState(ctx, qtx, channelID, userID)
	if err != nil {
		return err
	}
	if state.SlowmodeSeconds <= 0 {
		return nil
	}
	if len(sources) > 1 && !oneAlbum(sources) {
		return ErrSlowModeMultiMessages
	}
	return slowModeWait(state)
}

// oneAlbum reports whether sources are distinct messages of one album. The size
// and distinctness bounds matter: a batch repeating its ids forwards as a
// single group larger than any album.
func oneAlbum(sources []resolvedForwardSource) bool {
	if len(sources) > MaxAlbumItems || sources[0].source.GroupedID == 0 {
		return false
	}
	seen := make(map[int64]bool, len(sources))
	for _, r := range sources {
		if r.source.GroupedID != sources[0].source.GroupedID || seen[r.source.SourceID] {
			return false
		}
		seen[r.source.SourceID] = true
	}
	return true
}

// insertChannelForwards stores the sources fresh indexes as consecutive posts,
// one pts step each, in a fixed number of statements.
func insertChannelForwards(
	ctx context.Context, qtx Querier, channelID, userID int64, randomIDs []int64, sources []resolvedForwardSource,
	fresh []int, albumIDs map[int64]int64, postAuthor *string,
) ([]ChannelForwardedPost, error) {
	n := len(fresh)
	bumped, err := qtx.BumpChannelStateBy(ctx, db.BumpChannelStateByParams{N: int64(n), ChannelID: channelID})
	if err != nil {
		return nil, fmt.Errorf("bump channel state: %w", err)
	}
	params := db.InsertChannelForwardMessagesParams{
		ChannelID: channelID, FromID: userID, PostAuthor: postAuthor,
		LocalIds: make([]int64, n), Texts: make([]string, n), RandomIds: make([]int64, n),
		FileIds: make([]int64, n), StickerDocumentIds: make([]int64, n), GroupedIds: make([]int64, n),
		FwdFromIds: make([]int64, n), FwdDates: make([]pgtype.Timestamptz, n), FwdChannelIds: make([]int64, n),
		FwdChannelPosts: make([]int32, n), FwdPostAuthors: make([]string, n),
	}
	pts := make([]int64, n)
	for j, i := range fresh {
		src := sources[i].source
		params.LocalIds[j] = bumped.LocalID - int64(n-1-j)
		pts[j] = bumped.Pts - int64(n-1-j)
		params.Texts[j], params.RandomIds[j] = src.Text, randomIDs[i]
		params.FileIds[j], params.StickerDocumentIds[j] = src.FileID, src.StickerDocumentID
		params.GroupedIds[j] = albumIDs[src.GroupedID]
		params.FwdFromIds[j] = src.FromID
		params.FwdDates[j] = pgtype.Timestamptz{Time: src.Date, Valid: true}
		if src.ChannelID == 0 {
			continue
		}
		params.FwdChannelIds[j], params.FwdChannelPosts[j] = src.ChannelID, src.ChannelPost
		if src.PostAuthor != nil {
			params.FwdPostAuthors[j] = *src.PostAuthor
		}
	}
	if err = qtx.InsertChannelForwardMessages(ctx, params); err != nil {
		return nil, fmt.Errorf("insert channel forwards: %w", err)
	}
	if err = qtx.InsertChannelNewMessageEvents(ctx, db.InsertChannelNewMessageEventsParams{
		ChannelID: channelID, Pts: pts, Type: int16(EventNewMessage), LocalIds: params.LocalIds,
	}); err != nil {
		return nil, fmt.Errorf("insert channel forward events: %w", err)
	}
	rows, err := qtx.ChannelMessagesByLocalIDs(ctx, db.ChannelMessagesByLocalIDsParams{
		ChannelID: channelID, LocalIds: params.LocalIds,
	})
	if err != nil {
		return nil, fmt.Errorf("reload channel forwards: %w", err)
	}
	stored := make(map[int64]ChannelMessage, len(rows))
	for _, row := range rows {
		stored[row.LocalID] = channelMessageFromFields(channelMsgFields(row))
	}
	posts := make([]ChannelForwardedPost, n)
	for j, localID := range params.LocalIds {
		message, ok := stored[localID]
		if !ok {
			return nil, fmt.Errorf("reload channel forwards: post %d is missing", localID)
		}
		posts[j] = ChannelForwardedPost{Message: message, Pts: int(pts[j])}
	}
	return posts, nil
}
