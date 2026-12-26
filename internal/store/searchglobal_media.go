package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// searchGlobalNoCursorDate is past every stored date: the upper bound of a page
// that has no cursor.
var searchGlobalNoCursorDate = time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)

// SearchGlobalMedia returns one page of the messages that filter matches in
// each of the caller's chats, newest first, narrowed to query when it is not
// empty. It pages like SearchGlobal.
//
// Unlike SearchGlobal it leaves out basic groups the caller is no longer in, as
// SearchFilteredMessages does. Channel posts are gated on a current unbanned
// membership, the history floor, and a live account and channel, in the page
// query and again before a body is read. Polls have no search tab and are not
// supported.
func (s *Store) SearchGlobalMedia(ctx context.Context, userID int64, filter MediaSearchFilter, query string, cursor *GlobalSearchCursor, limit int) ([]GlobalSearchHit, error) {
	switch filter {
	case MediaSearchFilterDocument, MediaSearchFilterPhoto, MediaSearchFilterURL,
		MediaSearchFilterVideo, MediaSearchFilterGif, MediaSearchFilterRoundVoice,
		MediaSearchFilterMusic, MediaSearchFilterPhotoVideo:
	default:
		return nil, fmt.Errorf("unsupported global media search filter %d", filter)
	}
	media := &mediaMatch{tags: mediaSearchTags(filter), query: query}
	return s.searchGlobalPages(ctx, userID, cursor, limit, media, func(bound *searchGlobalBound) ([]db.SearchGlobalPageRow, error) {
		return s.searchGlobalMediaKeys(ctx, userID, filter, query, bound, limit)
	})
}

// mediaSearchTags lists the filters whose rows a filter covers: itself, or
// photo and video for the two together.
func mediaSearchTags(filter MediaSearchFilter) []int32 {
	if filter == MediaSearchFilterPhotoVideo {
		return []int32{int32(MediaSearchFilterPhoto), int32(MediaSearchFilterVideo)}
	}
	return []int32{int32(filter)}
}

// mediaMatch is what a row of a media page must still be when its body is read.
type mediaMatch struct {
	tags  []int32
	query string
}

// searchPostBodies reads the posts of one channel behind a page of keys through
// the active-member and floor predicate, and for a media page only those that
// still match.
func (s *Store) searchPostBodies(ctx context.Context, channelID, userID int64, localIDs []int64, media *mediaMatch) (map[int64]ChannelMessage, error) {
	if media == nil {
		return s.ChannelMessagesForMember(ctx, channelID, userID, localIDs)
	}
	rows, err := s.q.SearchGlobalMediaPosts(ctx, db.SearchGlobalMediaPostsParams{
		ChannelID: channelID, UserID: userID, LocalIds: localIDs, Tags: media.tags, Query: media.query,
	})
	if err != nil {
		return nil, fmt.Errorf("search global media posts: %w", err)
	}
	out := make(map[int64]ChannelMessage, len(rows))
	for _, row := range rows {
		out[row.LocalID] = channelMessageFromFields(channelMsgFields(row))
	}
	return out, nil
}

// searchGlobalMediaKeys reads one ordered page of media keys. Without a text
// each filter has its own query so that it reads its own partial indexes, in
// date order; with one, a single query looks the words and the filter up
// together.
func (s *Store) searchGlobalMediaKeys(ctx context.Context, userID int64, filter MediaSearchFilter, query string, bound *searchGlobalBound, limit int) ([]db.SearchGlobalPageRow, error) {
	// The queries differ only in the filter, so their parameters are one shape.
	params := db.SearchGlobalDocumentsParams{
		OwnerID: userID,
		TieHi:   pgtype.Timestamptz{Time: searchGlobalNoCursorDate, Valid: true},
		TieLo:   pgtype.Timestamptz{Time: searchGlobalNoCursorDate, Valid: true},
		Lim:     int32(limit), //nolint:gosec // limit is a small validated page size
	}
	if bound != nil {
		params.HasCursor = true
		params.TieLo = bound.tieLo
		params.TieHi = bound.tieHi
		params.OffsetPeerType = bound.peerType
		params.OffsetPeerID = bound.peerID
		params.OffsetID = bound.msgID
	}

	var (
		keys []db.SearchGlobalPageRow
		err  error
	)
	switch {
	case query != "":
		rows, readErr := s.q.SearchGlobalMediaText(ctx, db.SearchGlobalMediaTextParams{
			OwnerID: params.OwnerID, Query: query, Tags: mediaSearchTags(filter), Lim: params.Lim,
			HasCursor: params.HasCursor, TieLo: params.TieLo, TieHi: params.TieHi,
			OffsetPeerType: params.OffsetPeerType, OffsetPeerID: params.OffsetPeerID, OffsetID: params.OffsetID,
		})
		keys, err = searchGlobalRows(rows), readErr
	case filter == MediaSearchFilterDocument:
		rows, readErr := s.q.SearchGlobalDocuments(ctx, params)
		keys, err = searchGlobalRows(rows), readErr
	case filter == MediaSearchFilterPhoto, filter == MediaSearchFilterVideo, filter == MediaSearchFilterPhotoVideo:
		rows, readErr := s.q.SearchGlobalPhotoVideos(ctx, db.SearchGlobalPhotoVideosParams{
			OwnerID: params.OwnerID, Lim: params.Lim,
			HasCursor: params.HasCursor, TieLo: params.TieLo, TieHi: params.TieHi,
			OffsetPeerType: params.OffsetPeerType, OffsetPeerID: params.OffsetPeerID, OffsetID: params.OffsetID,
			WantPhoto: filter != MediaSearchFilterVideo,
			WantVideo: filter != MediaSearchFilterPhoto,
		})
		keys, err = searchGlobalRows(rows), readErr
	case filter == MediaSearchFilterGif:
		rows, readErr := s.q.SearchGlobalGifs(ctx, db.SearchGlobalGifsParams(params))
		keys, err = searchGlobalRows(rows), readErr
	case filter == MediaSearchFilterRoundVoice:
		rows, readErr := s.q.SearchGlobalVoices(ctx, db.SearchGlobalVoicesParams(params))
		keys, err = searchGlobalRows(rows), readErr
	case filter == MediaSearchFilterMusic:
		rows, readErr := s.q.SearchGlobalMusic(ctx, db.SearchGlobalMusicParams(params))
		keys, err = searchGlobalRows(rows), readErr
	case filter == MediaSearchFilterURL:
		rows, readErr := s.q.SearchGlobalLinks(ctx, db.SearchGlobalLinksParams(params))
		keys, err = searchGlobalRows(rows), readErr
	default:
		return nil, fmt.Errorf("unsupported global media search filter %d", filter)
	}
	if err != nil {
		return nil, fmt.Errorf("search global media page: %w", err)
	}
	return keys, nil
}

// searchGlobalRows converts the rows of a media page query to page keys.
func searchGlobalRows[R ~struct {
	Date     pgtype.Timestamptz
	PeerType int16
	PeerID   int64
	MsgID    int64
}](rows []R) []db.SearchGlobalPageRow {
	keys := make([]db.SearchGlobalPageRow, len(rows))
	for i, row := range rows {
		keys[i] = db.SearchGlobalPageRow(row)
	}
	return keys
}
