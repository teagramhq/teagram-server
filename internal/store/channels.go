package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// JoinChannelByInvite first reads the invite without a lock to find its channel,
// then locks the channel row, invite row, channel_state row, and account in that
// order. DeleteChannel locks the channel row before invite rows and channel_state,
// so admission and deletion share a lock order. The invite lock serialises
// admission against revocation; the channel row serialises metadata changes; the
// state lock anchors pts and local-id snapshots; the account lock serialises
// quota checks across channels.
// CreateChannel takes the account lock before inserting its new channel, which
// has no existing channel_state row to lock.
//
// The rights mutations — SetChannelRole, SetChannelBan,
// SetChannelDefaultBannedRights, SetChannelSlowMode and LeaveChannel — take the channels row lock
// (LockChannel), first and held to commit. AddChannelMembers takes that row
// first to re-check the caller's role, then channel_state, then sorted account
// advisory locks to serialize quota checks across targets. Posts
// and joins can hold channel_state while their inserts request a KEY SHARE lock
// on channels for the foreign key; LockChannel's NO KEY UPDATE mode is compatible
// with that check, so the insert can finish and release channel_state. This
// preserves serialized role rechecks without a channel_state/channels lock
// cycle. Invite joins use an unlocked hash lookup, then take LockChannel before
// the invite row; deletion follows the same channel, invite, state order.
// Admission to an existing channel takes its channel-specific locks before
// account advisory locks. CreateChannel takes the creator account lock before
// inserting a new channel, then locks its new channel_state row before seating
// the creator or allocating the creation id.
// ReadChannelHistory takes LockChannel before channel_state, matching rights
// changes and serializing its membership decision with ban/removal.
//
// EditChannelUsername takes an advisory lock (pg_advisory_xact_lock on channelID)
// first, then the channels row lock (LockChannel). The advisory lock serialises
// concurrent edits to the same channel so the prune/count/insert rate-limit
// sequence cannot race with itself. It is keyed on channelID, not userID, so
// two different channels competing for the same username do not share an advisory
// lock — the usernames table PRIMARY KEY is what serialises cross-channel claims.
// The advisory lock is released at transaction end, so it cannot cycle with the
// per-owner advisory locks in fanout.go (which are keyed on userID).
//
// A post locks its channel's channel_post_date_skews row, through an insert
// trigger, after channel_state and holds both to commit. Any other writer of that
// row must take channel_state first, or it can deadlock against a post.

// defaultMaxChannelParticipants and defaultMaxChannelsPerUser are the bounds
// recorded in the M7 migration. They seed the per-Store fields of the same name
// in Open; nothing but a test overrides them, and a test overriding one Store
// leaves every other Store in a parallel run alone.
//
// Channel-state row locks make the per-channel participant cap exact. Sorted
// per-account advisory locks make the account channel cap exact across every
// admission path, including concurrent admissions to different channels.

func channelParticipantHistoryFloor(hidden bool, nextLocalID int64) int64 {
	if !hidden {
		return 0
	}
	return nextLocalID - 1
}

const (
	defaultMaxChannelParticipants = 10000 // per channel
	defaultMaxChannelsPerUser     = 500   // per account
)

// WithMaxChannelParticipants replaces the per-channel participant bound for
// one Store. The server never sets it; the performance fixture needs a channel
// larger than the shipped bound to measure fan-out at that size.
func WithMaxChannelParticipants(n int) Option {
	return func(s *Store) {
		if n > 0 {
			s.maxChannelParticipants = n
		}
	}
}

// inviteHashBytes is the entropy behind one invite. 128 bits is what makes the
// hash space unwalkable, which is the whole of the admission boundary.
const inviteHashBytes = 16

// The channel-id range. A new channel's id is a uniform draw from crypto/rand
// over [minChannelID, maxChannelID]; channels_id_seq keeps the rows it already
// issued and feeds nothing further. Dense ids disclose in aggregate: the public
// channels a discovery surface hands out fix where the gaps are, and every gap
// is a private channel plus its position in creation order.
//
// The bounds are constants, and documented here, because they are wire-visible
// for the life of every id drawn between them:
//
//   - the floor is 2^31, above anything channels_id_seq plausibly reaches, so a
//     drawn id can never collide with a legacy one — and, deliberately, so an id
//     below the floor is recognisable as pre-cutover;
//   - the ceiling is 10^12 - 2^31, the largest value a bot-API-style packed peer
//     id can carry, so a future real client is not foreclosed;
//   - the span is ~9.96e11 values, past the 2^39 minimum the design fixed. At a
//     million channels that puts a colliding draw near one creation in a
//     million, which is a retry rather than a design input.
//
// The floor also makes a zero id unreachable without a separate check for it.
//
// Sparseness is not an access control and licenses no relaxation of one: a
// channel id is still never an admission or authorization input. Admission is
// the invite hash, and naming a channel still requires the per-viewer access
// hash derived in internal/peerhash.
const (
	minChannelID  = 1 << 31      // 2147483648
	maxChannelID  = 997852516352 // 10^12 - 2^31
	channelIDSpan = maxChannelID - minChannelID + 1
)

// channelIDAttempts bounds the redraws behind one creation. At the collision
// rate above, a source that loses this many draws in a row is broken rather
// than unlucky, and a broken source must surface as an error — see insertChannel.
const channelIDAttempts = 8

// Channel is a broadcast peer.
type Channel struct {
	ID              int64
	Title           string
	About           string
	CreatorID       int64
	Megagroup       bool
	Signatures      bool
	Version         int
	TTLPeriod       int
	Date            time.Time
	DeletedAt       *time.Time
	PinnedMessageID *int32
	// Username is the normalized handle claimed in the usernames table.
	// Nil when the channel has no username.
	Username               *string
	DefaultBannedRights    []string
	SlowmodeSeconds        int16
	PreHistoryHidden       bool
	CurrentPhotoFileID     *int64
	CurrentPhotoUploaderID *int64
	CurrentPhoto           *File
}

// Participant roles, as recorded in the M7 migration.
const (
	channelRoleMember  = 0
	channelRoleAdmin   = 1
	channelRoleCreator = 2
)

// ChannelMember is one participant row of a channel.
type ChannelMember struct {
	UserID          int64
	Role            int // 0 member, 1 admin, 2 creator
	AdminChangeInfo bool
	AvailableMinID  int64
	BannedUntil     *time.Time
	JoinPts         int
	Date            time.Time
}

// bannedForever stands in for a banned_until of 'infinity'. pgx decodes that
// value as a zero time.Time carrying an infinity modifier, so dropping the
// modifier on the way into *time.Time would silently turn a permanent ban into
// one that expired in year 1.
var bannedForever = time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC)

// Banned reports whether the member is under a ban at now. It is the ONE place
// the ban predicate is written: NULL is not banned, and "may act" is
// banned_until IS NULL OR banned_until <= now(). Every read and write path that
// needs the answer calls this rather than re-deriving it, because the inversion
// is what gets written backwards.
func (m ChannelMember) Banned(now time.Time) bool {
	return m.BannedUntil != nil && m.BannedUntil.After(now)
}

// Forever reports whether the member's ban is permanent — banned_until =
// 'infinity'. It exists so bannedForever never has to be recognised outside this
// package: a caller serialising BannedUntil directly would put year 9999 on the
// wire where MTProto wants its own forever ban, and the year is this package's
// stand-in for a value Go's time has no representation for.
func (m ChannelMember) Forever() bool {
	return m.BannedUntil != nil && m.BannedUntil.Equal(bannedForever)
}

func channelFromRow(r db.Channel) Channel {
	channel := Channel{
		ID:                     r.ID,
		Title:                  r.Title,
		About:                  r.About,
		CreatorID:              r.CreatorID,
		Megagroup:              r.Megagroup,
		Signatures:             r.Signatures,
		Version:                int(r.Version),
		TTLPeriod:              int(r.TtlPeriod),
		Date:                   r.Date.Time,
		PinnedMessageID:        r.PinnedMessageID,
		Username:               r.Username,
		DefaultBannedRights:    r.DefaultBannedRights,
		SlowmodeSeconds:        r.SlowmodeSeconds,
		PreHistoryHidden:       r.PreHistoryHidden,
		CurrentPhotoFileID:     r.CurrentPhotoFileID,
		CurrentPhotoUploaderID: r.CurrentPhotoUploaderID,
	}
	if r.DeletedAt.Valid {
		deletedAt := r.DeletedAt.Time
		channel.DeletedAt = &deletedAt
	}
	return channel
}

func channelMemberFromRow(r db.ChannelParticipant) ChannelMember {
	m := ChannelMember{
		UserID:          r.UserID,
		Role:            int(r.Role),
		AdminChangeInfo: r.AdminChangeInfo,
		AvailableMinID:  r.AvailableMinID,
		JoinPts:         int(r.JoinPts),
		Date:            r.Date.Time,
	}
	if r.BannedUntil.Valid {
		t := r.BannedUntil.Time
		if r.BannedUntil.InfinityModifier == pgtype.Infinity {
			t = bannedForever
		}
		m.BannedUntil = &t
	}
	return m
}

// randomChannelID draws one id uniformly from [minChannelID, maxChannelID]. It
// fails closed: a crypto/rand error is returned, never swallowed and never
// replaced with a fallback draw from channels_id_seq or anything else derivable,
// because a guessable id is exactly what the range exists to prevent — and the
// moment entropy is broken is the moment a fallback would be guessable.
func randomChannelID() (int64, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(channelIDSpan))
	if err != nil {
		return 0, fmt.Errorf("channel id: %w", err)
	}
	return minChannelID + n.Int64(), nil
}

// insertChannel writes the channels row under a freshly drawn id, redrawing when
// the id is already taken.
//
// PostgreSQL attempts run in savepoints because a unique violation aborts the
// enclosing transaction. SQLite checks the primary key before inserting; its
// serialized writer makes that check and insert atomic with respect to other
// SQLite writers, and avoids poisoning the transaction with a failed insert.
// Exhausting channelIDAttempts is likewise an error: the sequence is never the
// answer to a draw that will not land.
func (s *Store) insertChannel(ctx context.Context, tx NotifyingTx, p db.InsertChannelParams) (db.Channel, error) {
	var last error
	for range channelIDAttempts {
		id, err := s.newChannelID()
		if err != nil {
			return db.Channel{}, err
		}
		p.ID = id
		if s.isSQLite() {
			_, lookupErr := s.queriesForTx(tx).ChannelByID(ctx, id)
			if lookupErr == nil {
				last = fmt.Errorf("channel ID %d is already occupied", id)
				continue
			}
			if !errors.Is(lookupErr, pgx.ErrNoRows) {
				return db.Channel{}, fmt.Errorf("check channel ID collision: %w", lookupErr)
			}
			row, insertErr := s.queriesForTx(tx).InsertChannel(ctx, p)
			if insertErr == nil {
				return row, nil
			}
			return db.Channel{}, fmt.Errorf("insert channel: %w", insertErr)
		}

		sp, err := beginPostgresSavepoint(ctx, tx)
		if err != nil {
			return db.Channel{}, fmt.Errorf("channel id savepoint: %w", err)
		}
		row, err := s.queriesForTx(sp).InsertChannel(ctx, p)
		if err == nil {
			if err = sp.Commit(ctx); err != nil {
				return db.Channel{}, fmt.Errorf("release channel id savepoint: %w", err)
			}
			return row, nil
		}
		// A failed ROLLBACK TO SAVEPOINT leaves the enclosing transaction in a
		// state this loop cannot reason about, so it is returned rather than
		// dropped: retrying on top of it would write the channel under a
		// connection that is already broken.
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return db.Channel{}, fmt.Errorf("insert channel: %w; discarding the id savepoint: %w", err, rbErr)
		}

		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "channels_pkey" {
			return db.Channel{}, fmt.Errorf("insert channel: %w", err)
		}
		last = err
	}
	return db.Channel{}, fmt.Errorf("insert channel: %d colliding ids: %w", channelIDAttempts, last)
}

// CreateChannel creates a channel and its channel-create service message.
func (s *Store) CreateChannel(ctx context.Context, creatorID int64, title, about string, megagroup bool) (Channel, error) {
	channel, _, _, err := s.CreateChannelWithServiceMessage(ctx, creatorID, title, about, megagroup)
	return channel, err
}

// CreateChannelWithServiceMessage creates the channel, its first service
// message, and its creator membership in one transaction. The creator starts
// at join_pts 0, so the creation event is also available from channel
// difference. ErrTooManyChannels once the creator already holds
// maxChannelsPerUser participant rows, and then nothing is written: creating is
// the other way an account acquires a row, so leaving the cap to the join path
// would let an account past it by creating instead of joining. The creator's
// account lock covers the count and inserts so they are atomic with other
// admission paths.
func (s *Store) CreateChannelWithServiceMessage(ctx context.Context, creatorID int64, title, about string, megagroup bool) (Channel, ChannelMessage, int, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	if err = lockOwners(ctx, tx, creatorID); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("lock channel cap owner: %w", err)
	}

	if err := requireLiveUsers(ctx, qtx, ErrNotMember, creatorID); err != nil {
		return Channel{}, ChannelMessage{}, 0, err
	}
	// Same count the join path decides its per-account cap on, and deliberately
	// the same query: two counts of "channels this account is in" would be two
	// definitions of the cap, and they would drift the first time one of them
	// learns to exclude something.
	joined, err := qtx.CountChannelsForUser(ctx, creatorID)
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("count channels for user: %w", err)
	}
	if joined >= int64(s.maxChannelsPerUser) {
		return Channel{}, ChannelMessage{}, 0, ErrTooManyChannels
	}

	row, err := s.insertChannel(ctx, tx, db.InsertChannelParams{
		Title: title, About: about, CreatorID: creatorID, Megagroup: megagroup,
	})
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, err
	}
	if err = qtx.InsertChannelState(ctx, row.ID); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("insert channel state: %w", err)
	}
	state, err := qtx.LockChannelState(ctx, row.ID)
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("lock channel state for creator admission: %w", err)
	}
	if err = qtx.InsertChannelParticipant(ctx, db.InsertChannelParticipantParams{
		ChannelID: row.ID, UserID: creatorID, Role: 2, JoinPts: 0,
		AvailableMinID: channelParticipantHistoryFloor(row.PreHistoryHidden, state.NextLocalID),
	}); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("insert creator participant: %w", err)
	}

	b, err := bumpChannelState(ctx, qtx, row.ID)
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("bump channel state for creation: %w", err)
	}
	if err = qtx.InsertChannelCreateMessage(ctx, db.InsertChannelCreateMessageParams{
		ChannelID: row.ID, LocalID: b.LocalID, FromID: creatorID, Message: title,
	}); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("insert channel-create message: %w", err)
	}
	if err = qtx.InsertChannelEvent(ctx, db.InsertChannelEventParams{
		ChannelID: row.ID, Pts: b.Pts, Type: int16(EventNewMessage), LocalID: b.LocalID,
	}); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("insert channel-create event: %w", err)
	}
	messageRow, err := qtx.ChannelMessageByLocal(ctx, db.ChannelMessageByLocalParams{
		ChannelID: row.ID, LocalID: b.LocalID,
	})
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("reload channel-create message: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("commit: %w", err)
	}
	return channelFromRow(row), channelMessageFromFields(channelMsgFields(messageRow)), int(b.Pts), nil
}

// ChannelByID returns one channel; ok=false when absent.
func (s *Store) ChannelByID(ctx context.Context, channelID int64) (Channel, bool, error) {
	r, err := s.q.ChannelByID(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, false, nil
	case err != nil:
		return Channel{}, false, fmt.Errorf("channel by id: %w", err)
	}
	return channelFromRow(r), true, nil
}

// ChannelViewerSnapshot carries the channel metadata, viewer membership and
// current avatar from one repeatable-read snapshot. Photo is populated only for
// a current unbanned member, so public and former members cannot receive its
// identity or stripped preview through channel metadata.
type ChannelViewerSnapshot struct {
	Channel   Channel
	Member    ChannelMember
	HasMember bool
}

// hydrateCurrentChannelPhotos attaches current avatars to channels already
// paired with their viewer membership inside q's transaction. Callers pass only
// membership rows from that same snapshot; banned members receive no photo.
func (s *Store) hydrateCurrentChannelPhotos(
	ctx context.Context,
	q Querier,
	channels []Channel,
	members map[int64]ChannelMember,
) error {
	now := s.now()
	photoIDs := make([]int64, 0, len(channels))
	for _, channel := range channels {
		member, ok := members[channel.ID]
		if ok && channel.DeletedAt == nil && !member.Banned(now) && channel.CurrentPhotoFileID != nil {
			photoIDs = append(photoIDs, *channel.CurrentPhotoFileID)
		}
	}
	photos, err := filesByIDs(ctx, q, photoIDs)
	if err != nil {
		return fmt.Errorf("load current channel photos: %w", err)
	}
	for i := range channels {
		channel := &channels[i]
		member, ok := members[channel.ID]
		if !ok || channel.DeletedAt != nil || member.Banned(now) || channel.CurrentPhotoFileID == nil {
			continue
		}
		file, ok := photos[*channel.CurrentPhotoFileID]
		if !ok || file.Kind != FileKindPhoto || channel.CurrentPhotoUploaderID == nil || file.UploaderID != *channel.CurrentPhotoUploaderID {
			return fmt.Errorf("channel %d current photo %d is unavailable", channel.ID, *channel.CurrentPhotoFileID)
		}
		channel.CurrentPhoto = &file
	}
	return nil
}

func (s *Store) ChannelsForViewer(ctx context.Context, channelIDs []int64, viewerID int64) ([]ChannelViewerSnapshot, error) {
	ids := uniqueInt64s(channelIDs)
	if len(ids) == 0 || viewerID <= 0 {
		return []ChannelViewerSnapshot{}, nil
	}
	tx, err := s.beginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin channel viewer snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	rows, err := qtx.ChannelsByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("select channels for viewer: %w", err)
	}
	memberRows, err := qtx.ChannelMembersByUserChannelIDs(ctx, db.ChannelMembersByUserChannelIDsParams{
		UserID: viewerID, ChannelIds: ids,
	})
	if err != nil {
		return nil, fmt.Errorf("select channel viewer memberships: %w", err)
	}
	members := make(map[int64]ChannelMember, len(memberRows))
	for _, row := range memberRows {
		members[row.ChannelID] = channelMemberFromRow(row)
	}
	result := make([]ChannelViewerSnapshot, 0, len(rows))
	channels := make([]Channel, len(rows))
	for _, row := range rows {
		channel := channelFromRow(row)
		member, hasMember := members[row.ID]
		result = append(result, ChannelViewerSnapshot{Channel: channel, Member: member, HasMember: hasMember})
		channels[len(result)-1] = channel
	}
	if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, members); err != nil {
		return nil, fmt.Errorf("load channel viewer photos: %w", err)
	}
	for i := range result {
		result[i].Channel = channels[i]
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit channel viewer snapshot: %w", err)
	}
	return result, nil
}

// ChannelMembers lists the channel's participants ordered by user_id ascending.
func (s *Store) ChannelMembers(ctx context.Context, channelID int64) ([]ChannelMember, error) {
	rows, err := s.q.ChannelParticipants(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("channel participants: %w", err)
	}
	out := make([]ChannelMember, len(rows))
	for i, r := range rows {
		out[i] = channelMemberFromRow(r)
	}
	return out, nil
}

// ChannelDeliverySnapshot reads channel membership and its current event
// ceiling from one statement snapshot. A delivery can therefore authorize only
// the channel events visible alongside those membership rows.
func (s *Store) ChannelDeliverySnapshot(ctx context.Context, channelID int64) ([]ChannelMember, int, error) {
	rows, err := s.q.ChannelDeliverySnapshot(ctx, channelID)
	if err != nil {
		return nil, 0, fmt.Errorf("channel delivery snapshot: %w", err)
	}
	if len(rows) == 0 {
		return nil, 0, nil
	}

	members := make([]ChannelMember, len(rows))
	for i, r := range rows {
		members[i] = channelMemberFromRow(db.ChannelParticipant{
			ChannelID:       r.ChannelID,
			UserID:          r.UserID,
			Role:            r.Role,
			AdminChangeInfo: r.AdminChangeInfo,
			BannedUntil:     r.BannedUntil,
			JoinPts:         r.JoinPts,
			Date:            r.Date,
			LastPostAt:      r.LastPostAt,
			AvailableMinID:  r.AvailableMinID,
		})
	}
	return members, int(rows[0].Pts), nil
}

// ChannelDeliverySnapshotForUsers reads membership and its event ceiling from
// one statement snapshot, limited to live accounts on this replica.
func (s *Store) ChannelDeliverySnapshotForUsers(ctx context.Context, channelID int64, userIDs []int64) ([]ChannelMember, int, error) {
	if len(userIDs) == 0 {
		return nil, 0, nil
	}
	return channelDeliveryMembers(ctx, s.q, channelID, userIDs)
}

func channelDeliveryMembers(ctx context.Context, q Querier, channelID int64, userIDs []int64) ([]ChannelMember, int, error) {
	rows, err := q.ChannelDeliverySnapshotForUsers(ctx, db.ChannelDeliverySnapshotForUsersParams{
		ChannelID: channelID,
		UserIds:   userIDs,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("channel delivery snapshot for live users: %w", err)
	}
	if len(rows) == 0 {
		return nil, 0, nil
	}

	members := make([]ChannelMember, len(rows))
	for i, r := range rows {
		members[i] = channelMemberFromRow(db.ChannelParticipant{
			ChannelID:       r.ChannelID,
			UserID:          r.UserID,
			Role:            r.Role,
			AdminChangeInfo: r.AdminChangeInfo,
			BannedUntil:     r.BannedUntil,
			JoinPts:         r.JoinPts,
			Date:            r.Date,
			LastPostAt:      r.LastPostAt,
			AvailableMinID:  r.AvailableMinID,
		})
	}
	return members, int(rows[0].Pts), nil
}

// ChannelMemberOf returns userID's participant row of channelID; ok=false when
// there is none. The row is returned as it stands: a ban is data here, not a
// verdict, and the caller decides what it means by calling ChannelMember.Banned.
func (s *Store) ChannelMemberOf(ctx context.Context, channelID, userID int64) (ChannelMember, bool, error) {
	r, err := s.q.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID, UserID: userID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ChannelMember{}, false, nil
	case err != nil:
		return ChannelMember{}, false, fmt.Errorf("channel participant: %w", err)
	}
	return channelMemberFromRow(r), true, nil
}

// ChannelByInvite resolves an invite hash to the channel it admits to, reading
// only — it is what a preview of an invite is served from, and previewing an
// invite must never seat anyone. The hash is the only input, for the reason
// JoinChannelByInvite states.
//
// Every rejection is ErrInviteInvalid: an unknown hash and an invite whose
// channel is gone are indistinguishable, or the invite space becomes probeable
// through the preview instead of through the join.
func (s *Store) ChannelByInvite(ctx context.Context, hash string) (Channel, error) {
	invite, err := s.q.ChannelInviteByHash(ctx, hash)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ErrInviteInvalid
	case err != nil:
		return Channel{}, fmt.Errorf("channel invite: %w", err)
	}
	channel, err := s.q.ChannelByID(ctx, invite.ChannelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ErrInviteInvalid
	case err != nil:
		return Channel{}, fmt.Errorf("channel by id: %w", err)
	}
	if channel.DeletedAt.Valid {
		return Channel{}, ErrInviteInvalid
	}
	return channelFromRow(channel), nil
}

// CreateChannelInvite issues a bearer invite for the channel: 128 bits from
// crypto/rand, base64url without padding, 22 characters. It fails closed — a
// crypto/rand error is returned, never swallowed and never replaced with a
// fallback draw, because a predictable hash is the admission boundary gone.
//
// The channel row lock serializes invite creation against channel deletion.
// Membership and admin role are rechecked under that lock, so an invite cannot
// be issued after a concurrent deletion or demotion commits.
func (s *Store) CreateChannelInvite(ctx context.Context, channelID, creatorID int64) (string, error) {
	var buf [inviteHashBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("invite hash: %w", err)
	}
	hash := base64.RawURLEncoding.EncodeToString(buf[:])
	tx, err := s.begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin channel invite: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	channel, err := qtx.LockChannel(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", ErrNotMember
	case err != nil:
		return "", fmt.Errorf("lock channel for invite: %w", err)
	}
	if channel.DeletedAt.Valid {
		return "", ErrNotMember
	}
	participant, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID,
		UserID:    creatorID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", ErrNotMember
	case err != nil:
		return "", fmt.Errorf("read invite creator membership: %w", err)
	}
	member := channelMemberFromRow(participant)
	if member.Role < channelRoleAdmin || member.Banned(time.Now()) {
		return "", ErrNotMember
	}
	if err = qtx.InsertChannelInvite(ctx, db.InsertChannelInviteParams{
		Hash: hash, ChannelID: channelID, CreatorID: creatorID,
	}); err != nil {
		return "", fmt.Errorf("insert channel invite: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit channel invite: %w", err)
	}
	return hash, nil
}

// RevokeChannelInvite marks an invite hash as revoked. The hash and channel id
// are both required: the hash alone could resolve to a different channel if the
// same hash happened to be minted (vanishingly unlikely, but the extra column
// costs nothing). Already-revoked invites are a no-op (COALESCE keeps the
// original timestamp), so a retry is safe.
//
// The query does not take a row lock: the update is a single-row write on a
// known primary key, and the only reader (ChannelInviteByHash) already filters
// on revoked_at IS NULL, so a concurrent join either sees the row as active
// (admitted) or revoked (refused). There is no interleaving in which a revoked
// hash admits, because both the check and the write are on the same row.
func (s *Store) RevokeChannelInvite(ctx context.Context, hash string, channelID int64) error {
	_, err := s.q.RevokeChannelInvite(ctx, db.RevokeChannelInviteParams{
		Hash: hash, ChannelID: channelID,
	})
	if err != nil {
		return fmt.Errorf("revoke channel invite: %w", err)
	}
	return nil
}

// JoinChannelByInvite admits userID to the channel the invite hash names. The
// hash is the ONLY input that selects a channel: there is deliberately no
// join-by-channel-id method, because an id-keyed join would let any account that
// comes by an id write its own participant row and read the channel behind it.
// The participant row is an authorization boundary only while the sole way to get
// one is a secret the server issued. Ids are drawn from a sparse range now (see
// minChannelID), which raises the cost of guessing one and decides nothing.
//
// Locking: an unlocked hash lookup resolves the channel id, then the transaction
// takes LockChannel, ChannelInviteByHashForUpdate, ChannelStateForUpdate, and
// the account advisory lock. All locks are held to commit. Locking the invite
// after the channel serialises admission with deletion without creating a
// channel/invite lock cycle; the invite row also serialises against revocation.
// The channel and state locks serialize the hidden-history flag with the local-id
// snapshot; the account lock serialises quota checks across channels.
//
// Re-joining is idempotent: an existing row is returned untouched, so join_pts
// never drops and a ban is never cleared by rejoining.
//
// Rejections are deliberately not distinguishable: an unknown hash and a hash
// whose channel is gone both return ErrInviteInvalid, or the invite space becomes
// probeable. ErrChannelFull and ErrTooManyChannels may be distinct because they
// are only reachable with a hash the caller already holds.
func (s *Store) JoinChannelByInvite(ctx context.Context, hash string, userID int64) (Channel, ChannelMember, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	invite, err := qtx.ChannelInviteByHash(ctx, hash)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ChannelMember{}, ErrInviteInvalid
	case err != nil:
		return Channel{}, ChannelMember{}, fmt.Errorf("channel invite: %w", err)
	}

	channel, err := qtx.LockChannel(ctx, invite.ChannelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// An invite outliving its channel is the same rejection as an unknown
		// hash: it says nothing about which ids exist.
		return Channel{}, ChannelMember{}, ErrInviteInvalid
	case err != nil:
		return Channel{}, ChannelMember{}, fmt.Errorf("lock channel: %w", err)
	}
	if channel.DeletedAt.Valid {
		return Channel{}, ChannelMember{}, ErrInviteInvalid
	}

	invite, err = qtx.ChannelInviteByHashForUpdate(ctx, hash)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ChannelMember{}, ErrInviteInvalid
	case err != nil:
		return Channel{}, ChannelMember{}, fmt.Errorf("lock channel invite: %w", err)
	}

	state, err := qtx.ChannelStateForUpdate(ctx, invite.ChannelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// An invite outliving its channel is the same rejection as an unknown
		// hash: it says nothing about which ids exist.
		return Channel{}, ChannelMember{}, ErrInviteInvalid
	case err != nil:
		return Channel{}, ChannelMember{}, fmt.Errorf("lock channel state: %w", err)
	}
	member, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: invite.ChannelID, UserID: userID,
	})
	switch {
	case err == nil:
		// Already a member. Nothing is written — not the caps' business either,
		// since the count does not move.
		resultChannel := channelFromRow(channel)
		resultMember := channelMemberFromRow(member)
		channels := []Channel{resultChannel}
		if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, map[int64]ChannelMember{
			invite.ChannelID: resultMember,
		}); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("load joined channel photo: %w", err)
		}
		if err = tx.Commit(ctx); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("commit: %w", err)
		}
		return channels[0], resultMember, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ChannelMember{}, fmt.Errorf("channel participant: %w", err)
	}

	// The channel_state row lock serializes seats in this channel.
	seats, err := qtx.CountChannelSeats(ctx, invite.ChannelID)
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("count participants: %w", err)
	}
	if seats >= int64(s.maxChannelParticipants) {
		return Channel{}, ChannelMember{}, ErrChannelFull
	}
	if err = lockOwners(ctx, tx, userID); err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("lock channel cap owner: %w", err)
	}
	if err := requireLiveUsers(ctx, qtx, ErrInviteInvalid, userID); err != nil {
		return Channel{}, ChannelMember{}, err
	}
	joined, err := qtx.CountChannelsForUser(ctx, userID)
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("count channels for user: %w", err)
	}
	if joined >= int64(s.maxChannelsPerUser) {
		return Channel{}, ChannelMember{}, ErrTooManyChannels
	}

	n, err := qtx.InsertChannelParticipantIfAbsent(ctx, db.InsertChannelParticipantIfAbsentParams{
		ChannelID: invite.ChannelID, UserID: userID, Role: 0, JoinPts: state.Pts,
		AvailableMinID: channelParticipantHistoryFloor(channel.PreHistoryHidden, state.NextLocalID),
	})
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("insert participant: %w", err)
	}
	if n == 0 {
		// Unreachable while every admission path holds this channel's state row
		// lock. Re-read rather than assume: returning the row that exists is what
		// keeps a re-join from reporting a join_pts that was never written.
		if member, err = qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
			ChannelID: invite.ChannelID, UserID: userID,
		}); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("channel participant: %w", err)
		}
	} else {
		member = db.ChannelParticipant{
			ChannelID: invite.ChannelID, UserID: userID, Role: 0, JoinPts: state.Pts,
			AvailableMinID: channelParticipantHistoryFloor(channel.PreHistoryHidden, state.NextLocalID),
		}
		if err := insertInitialChannelReadState(ctx, qtx, invite.ChannelID, userID, state.NextLocalID-1); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("insert initial channel read state: %w", err)
		}
	}
	resultChannel := channelFromRow(channel)
	resultMember := channelMemberFromRow(member)
	channels := []Channel{resultChannel}
	if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, map[int64]ChannelMember{
		invite.ChannelID: resultMember,
	}); err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("load joined channel photo: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("commit: %w", err)
	}
	return channels[0], resultMember, nil
}

// AddChannelMembers directly admits targets to channelID when callerID is a
// non-banned admin or creator. Existing rows are no-ops, including banned rows:
// the operation never changes a role, clears a ban, or resets join_pts. Targets
// that are already present or at either admission cap are silently skipped; the
// returned ids name only rows this call inserted. A missing or deleted account
// among the absent targets refuses the entire request.
//
// Lock order starts with the existing rights-mutation channel row. While holding
// it, the caller role and distinct absent targets are read, and the add_chat_user
// budget is checked before taking the channel_state row or sorted account
// advisory locks. The caller role is checked while holding LockChannel, so a
// demotion that commits first denies this operation. channel_state serializes this channel's
// participant count and supplies the same pts all new rows use; account locks
// serialize quota checks across channels. The final charge stays atomic with the
// mutation and follows the writes, so no channel lock is acquired while the
// counter is held.
func (s *Store) AddChannelMembers(ctx context.Context, channelID, callerID int64, targetIDs []int64) ([]int64, error) {
	return s.addChannelMembers(ctx, channelID, callerID, targetIDs, RateLimitConfig{})
}

// AddChannelMembersWithRateLimit admits targets and consumes the caller's
// add_chat_user budget for each distinct target not already in the channel,
// including targets skipped by an admission cap. Existing members are free.
// The budget and membership rows commit or roll back together.
func (s *Store) AddChannelMembersWithRateLimit(
	ctx context.Context, channelID, callerID int64, targetIDs []int64, budget RateLimitConfig,
) ([]int64, error) {
	return s.addChannelMembers(ctx, channelID, callerID, targetIDs, budget)
}

func (s *Store) addChannelMembers(
	ctx context.Context, channelID, callerID int64, targetIDs []int64, budget RateLimitConfig,
) ([]int64, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	member, err := qtx.IsChannelMember(ctx, db.IsChannelMemberParams{ChannelID: channelID, UserID: callerID})
	if err != nil {
		return nil, fmt.Errorf("is channel member: %w", err)
	}
	if !member {
		return nil, ErrNotMember
	}

	channel, err := qtx.LockChannel(ctx, channelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	}
	if err != nil {
		return nil, fmt.Errorf("lock channel: %w", err)
	}
	callerRow, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID, UserID: callerID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	}
	if err != nil {
		return nil, fmt.Errorf("caller participant: %w", err)
	}
	caller := channelMemberFromRow(callerRow)
	if caller.Role < channelRoleAdmin || caller.Banned(time.Now()) {
		return nil, ErrNotMember
	}

	for _, targetID := range targetIDs {
		if targetID <= 0 {
			return nil, ErrNotMember
		}
	}

	// Discover distinct absent targets and preflight before taking channel-state
	// or account-cap locks. LockChannel serializes membership changes in this
	// channel while these reads run.
	absentTargets := make([]int64, 0, len(targetIDs))
	seen := make(map[int64]bool, len(targetIDs))
	for _, targetID := range targetIDs {
		if seen[targetID] {
			continue
		}
		seen[targetID] = true

		_, err = qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
			ChannelID: channelID, UserID: targetID,
		})
		switch {
		case err == nil:
			continue
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, fmt.Errorf("target participant: %w", err)
		}
		absentTargets = append(absentTargets, targetID)
	}

	if len(absentTargets) > 0 {
		budgetResult, err := s.checkRateLimitBudgetCost(ctx, qtx, callerID, "add_chat_user", budget, len(absentTargets))
		if err != nil {
			return nil, fmt.Errorf("check add_chat_user budget: %w", err)
		}
		if budgetResult != nil {
			return nil, &RateLimitedError{Surface: "add_chat_user", Wait: budgetResult.Wait}
		}
	}

	if len(absentTargets) == 0 {
		if err = tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit: %w", err)
		}
		return []int64{}, nil
	}

	state, err := qtx.ChannelStateForUpdate(ctx, channelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotMember
	}
	if err != nil {
		return nil, fmt.Errorf("lock channel state: %w", err)
	}
	if err = lockOwners(ctx, tx, absentTargets...); err != nil {
		return nil, fmt.Errorf("lock channel cap owners: %w", err)
	}
	seats, err := qtx.CountChannelSeats(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("count participants: %w", err)
	}

	if err := requireLiveUsers(ctx, qtx, ErrNotMember, append([]int64{callerID}, absentTargets...)...); err != nil {
		return nil, err
	}
	eligible := make([]int64, 0, len(absentTargets))
	for _, targetID := range absentTargets {
		if seats >= int64(s.maxChannelParticipants) {
			continue
		}

		joined, err := qtx.CountChannelsForUser(ctx, targetID)
		if err != nil {
			return nil, fmt.Errorf("count channels for target: %w", err)
		}
		if joined >= int64(s.maxChannelsPerUser) {
			continue
		}
		eligible = append(eligible, targetID)
		seats++
	}

	added := make([]int64, 0, len(eligible))
	for _, targetID := range eligible {
		n, err := qtx.InsertChannelParticipantIfAbsent(ctx, db.InsertChannelParticipantIfAbsentParams{
			ChannelID: channelID, UserID: targetID, Role: channelRoleMember, JoinPts: state.Pts,
			AvailableMinID: channelParticipantHistoryFloor(channel.PreHistoryHidden, state.NextLocalID),
		})
		if err != nil {
			return nil, fmt.Errorf("insert participant: %w", err)
		}
		if n == 0 {
			continue
		}
		if err := insertInitialChannelReadState(ctx, qtx, channelID, targetID, state.NextLocalID-1); err != nil {
			return nil, fmt.Errorf("insert initial channel read state for target %d: %w", targetID, err)
		}
		added = append(added, targetID)
	}
	if err := s.consumeRateLimitTx(ctx, qtx, callerID, "add_chat_user", budget, len(absentTargets)); err != nil {
		return nil, err
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return added, nil
}

// beginChannelMutation opens the transaction SetChannelRole and SetChannelBan
// share: the channels row lock first, then the caller's and the target's
// participant rows read under it. Every rejection it can reach is ErrNotMember,
// and it returns the transaction still open, so the caller's rights check and its
// write land in the same transaction as these reads. The check has to be in that
// transaction or two concurrent calls interleave and an admin being demoted
// commits a promotion — the same obligation beginChatMutation discharges for
// chats and fanout.go:118 for the fan-out.
//
// On any error the transaction is already rolled back; on success the caller owns
// it and must roll back or commit.
func (s *Store) beginChannelMutation(
	ctx context.Context, channelID, callerID, targetID int64,
) (Tx, Querier, db.ChannelParticipant, db.ChannelParticipant, error) {
	var none db.ChannelParticipant

	// Self as target is rejected on both methods unconditionally: LeaveChannel is
	// the only self-directed membership change.
	if callerID == targetID {
		return nil, nil, none, none, ErrNotMember
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return nil, nil, none, none, fmt.Errorf("begin: %w", err)
	}
	qtx := s.queriesForTx(tx)
	fail := func(e error) (Tx, Querier, db.ChannelParticipant, db.ChannelParticipant, error) {
		_ = tx.Rollback(ctx) //nolint:errcheck // best effort on the error path
		return nil, nil, none, none, e
	}

	// Early reject, ahead of the channels row lock. A caller who takes that lock
	// holds it for the rest of the transaction, so letting a non-member reach it
	// hands an outsider two things: the members' own edits serialised behind them,
	// and a wait whose length answers whether the channel exists — the timing half
	// of the oracle the uniform ErrNotMember closes. This is a filter and not the
	// authorization decision: it reads outside the row lock, so a caller removed
	// after it passes still gets through, and the re-check below decides. Same
	// error either way, so an absent channel stays indistinguishable from one the
	// caller is not in.
	member, err := qtx.IsChannelMember(ctx, db.IsChannelMemberParams{ChannelID: channelID, UserID: callerID})
	if err != nil {
		return fail(fmt.Errorf("is channel member: %w", err))
	}
	if !member {
		return fail(ErrNotMember)
	}

	if _, err = qtx.LockChannel(ctx, channelID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fail(ErrNotMember)
		}
		return fail(fmt.Errorf("lock channel: %w", err))
	}

	caller, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID, UserID: callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fail(ErrNotMember)
	case err != nil:
		return fail(fmt.Errorf("caller participant: %w", err))
	}

	// A banned caller has no rights at all, whatever their role. G3 does not list
	// the case, so it fails closed: an admin banned by the creator would otherwise
	// keep banning members, and their row survives LeaveChannel. The creator cannot
	// be banned by anyone, so this cannot leave a channel with nobody able to grant
	// rights.
	if channelMemberFromRow(caller).Banned(time.Now()) {
		return fail(ErrNotMember)
	}

	// The target must already hold a row. Neither method may create one — that is
	// the push primitive re-entering through the side door.
	target, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID, UserID: targetID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fail(ErrNotMember)
	case err != nil:
		return fail(fmt.Errorf("target participant: %w", err))
	}
	return tx, qtx, caller, target, nil
}

// The G3 rule set, fixed by the M7 threat model (MAIN-82). SetChannelRole and
// SetChannelBan implement it and nothing else: anything not listed fails closed.
//
//   - Creator (role 2): may promote a member to admin; may demote an admin to
//     member; may ban or unban a member or an admin. Cannot be demoted or banned
//     by anyone, including themselves. Cannot demote themselves — M7 has no
//     ownership transfer, so it would leave the channel with nobody able to grant
//     rights.
//   - Admin (role 1): may ban and unban role-0 members only. May NOT promote
//     anyone, may not demote anyone, may not ban or unban another admin, may not
//     touch the creator.
//   - Member (role 0): no rights on either method.
//   - Self as target is rejected on both methods unconditionally. LeaveChannel is
//     the only self-directed membership change.
//   - The target must already have a channel_participants row. Neither method may
//     create one.
//   - role accepts only 0 and 1. Role 2 is never assignable, and a role the
//     target already holds is not a listed transition either.
//   - A currently-banned caller has no rights on either method, whatever their
//     role.
//
// Every rejection — no such channel, caller not a member, target not a member,
// insufficient rights — is the SAME error, ErrNotMember. A distinct not-found
// answers "does this channel exist" for every id a caller can name. See
// internal/api/chatusers.go:35 for the reasoning and the pattern.

// SetChannelRole sets targetID's role in the channel, under the G3 rule set
// above and in one transaction holding the channels row lock.
func (s *Store) SetChannelRole(ctx context.Context, channelID, callerID, targetID int64, role int) error {
	return s.SetChannelRoleWithRights(ctx, channelID, callerID, targetID, role, false)
}

// SetChannelRoleWithRights changes the target's role and the one admin right
// currently enforced by channel metadata edits. The channels row lock keeps
// the caller and target authority checks atomic with the write.
func (s *Store) SetChannelRoleWithRights(
	ctx context.Context, channelID, callerID, targetID int64, role int, adminChangeInfo bool,
) error {
	if role != channelRoleMember && role != channelRoleAdmin {
		return ErrNotMember
	}
	if role == channelRoleMember {
		adminChangeInfo = false
	}
	tx, qtx, caller, target, err := s.beginChannelMutation(ctx, channelID, callerID, targetID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	// Only the creator grants or revokes rights, and the creator is never a target.
	// G3 lists two transitions and no more, so a no-op — member to member, admin to
	// admin — is unlisted and fails closed like anything else.
	if caller.Role != channelRoleCreator || target.Role == channelRoleCreator {
		return ErrNotMember
	}
	if int(target.Role) == role && target.AdminChangeInfo == adminChangeInfo {
		return ErrNotMember
	}

	n, err := qtx.UpdateChannelParticipantRole(ctx, db.UpdateChannelParticipantRoleParams{
		ChannelID:       channelID,
		UserID:          targetID,
		Role:            int16(role), //nolint:gosec // role is 0 or 1 here
		AdminChangeInfo: adminChangeInfo,
	})
	if err != nil {
		return fmt.Errorf("update channel participant role: %w", err)
	}
	if n == 0 {
		return ErrNotMember
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// beginChannelInfoMutation validates current membership and change_info
// authority under the channels row lock. Channel rights changes and removals
// use this same lock, so a concurrent demotion, ban, leave, or default-rights
// edit cannot race a metadata write.
func (s *Store) beginChannelInfoMutation(
	ctx context.Context, channelID, callerID int64,
) (Tx, Querier, db.Channel, error) {
	if channelID <= 0 || callerID <= 0 {
		return nil, nil, db.Channel{}, ErrNotMember
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, nil, db.Channel{}, fmt.Errorf("begin channel info mutation: %w", err)
	}
	qtx := s.queriesForTx(tx)
	fail := func(e error) (Tx, Querier, db.Channel, error) {
		_ = tx.Rollback(ctx) //nolint:errcheck // best effort on the error path
		return nil, nil, db.Channel{}, e
	}

	member, err := qtx.IsChannelMember(ctx, db.IsChannelMemberParams{ChannelID: channelID, UserID: callerID})
	if err != nil {
		return fail(fmt.Errorf("is channel member: %w", err))
	}
	if !member {
		return fail(ErrNotMember)
	}

	channel, err := qtx.LockChannel(ctx, channelID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fail(ErrNotMember)
		}
		return fail(fmt.Errorf("lock channel: %w", err))
	}
	row, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID,
		UserID:    callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fail(ErrNotMember)
	case err != nil:
		return fail(fmt.Errorf("caller participant: %w", err))
	}
	caller := channelMemberFromRow(row)
	if caller.Banned(time.Now()) {
		return fail(ErrNotMember)
	}

	allowed := caller.Role == channelRoleCreator ||
		(caller.Role == channelRoleAdmin && caller.AdminChangeInfo) ||
		(caller.Role != channelRoleCreator && channel.Megagroup && !hasChatRight(channel.DefaultBannedRights, "change_info"))
	if !allowed {
		return fail(ErrChatAdminRequired)
	}
	return tx, qtx, channel, nil
}

// CheckChannelPhotoEditPermission is the early gate before photo assembly.
// SetChannelPhoto repeats the same authority check under the channel row lock
// at the mutation serialization point.
func (s *Store) CheckChannelPhotoEditPermission(ctx context.Context, channelID, callerID int64) error {
	tx, _, _, err := s.beginChannelInfoMutation(ctx, channelID, callerID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // read-only preflight
	return nil
}

// ErrChannelPhotoUnavailable is the uniform refusal for an unavailable or
// ineligible channel-photo upload.
var ErrChannelPhotoUnavailable = errors.New("channel photo upload unavailable")

// SetChannelPhoto is the final, serialized channel-photo mutation. Until a
// selection exists, an authorized clear is a no-op and consumes no channel
// state. Photo attachment is added with the persistence and history path below.
func (s *Store) SetChannelPhoto(
	ctx context.Context, channelID, callerID, fileID int64,
) (bool, Channel, ChannelMessage, int, error) {
	tx, qtx, locked, err := s.beginChannelInfoMutation(ctx, channelID, callerID)
	if err != nil {
		return false, Channel{}, ChannelMessage{}, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if fileID < 0 {
		return false, Channel{}, ChannelMessage{}, 0, ErrChannelPhotoUnavailable
	}
	if fileID == 0 && locked.CurrentPhotoFileID == nil {
		if err = tx.Commit(ctx); err != nil {
			return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("commit empty channel photo clear: %w", err)
		}
		return false, channelFromRow(locked), ChannelMessage{}, 0, nil
	}
	if _, err = qtx.LockChannelState(ctx, channelID); err != nil {
		return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("lock channel state for photo: %w", err)
	}
	var selectedFileID, uploaderID *int64
	action := ChannelMessageActionDeletePhoto
	if fileID > 0 {
		_, err = qtx.LockPhotoFileForAttach(ctx, db.LockPhotoFileForAttachParams{FileID: fileID, UploaderID: callerID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return false, Channel{}, ChannelMessage{}, 0, ErrChannelPhotoUnavailable
		case err != nil:
			return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("lock channel photo upload: %w", err)
		}
		_, err = qtx.FreshPhotoFileForAttach(ctx, db.FreshPhotoFileForAttachParams{FileID: fileID, UploaderID: callerID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return false, Channel{}, ChannelMessage{}, 0, ErrChannelPhotoUnavailable
		case err != nil:
			return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("check channel photo eligibility: %w", err)
		}
		selectedFileID = &fileID
		uploaderID = &callerID
		action = ChannelMessageActionEditPhoto
	}
	b, err := bumpChannelState(ctx, qtx, channelID)
	if err != nil {
		return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("bump channel state for photo: %w", err)
	}
	row, err := qtx.SetChannelCurrentPhoto(ctx, db.SetChannelCurrentPhotoParams{
		ID: channelID, CurrentPhotoFileID: selectedFileID, CurrentPhotoUploaderID: uploaderID,
	})
	if err != nil {
		return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("set channel current photo: %w", err)
	}
	if err = qtx.InsertChannelPhotoChangeMessage(ctx, db.InsertChannelPhotoChangeMessageParams{
		ChannelID: channelID, LocalID: b.LocalID, FromID: callerID, FileID: selectedFileID, ActionType: int16(action),
	}); err != nil {
		return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("insert channel photo service message: %w", err)
	}
	if err = qtx.InsertChannelEvent(ctx, db.InsertChannelEventParams{
		ChannelID: channelID, Pts: b.Pts, Type: int16(EventNewMessage), LocalID: b.LocalID,
	}); err != nil {
		return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("insert channel photo event: %w", err)
	}
	messageRow, err := qtx.ChannelMessageByLocal(ctx, db.ChannelMessageByLocalParams{ChannelID: channelID, LocalID: b.LocalID})
	if err != nil {
		return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("reload channel photo service message: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return false, Channel{}, ChannelMessage{}, 0, fmt.Errorf("commit channel photo: %w", err)
	}
	return true, channelFromRow(row), channelMessageFromFields(channelMsgFields(messageRow)), int(b.Pts), nil
}

// SetChannelSignatures replaces a broadcast channel's signature setting after
// the caller's current change_info authority has been checked under LockChannel.
func (s *Store) SetChannelSignatures(
	ctx context.Context, channelID, callerID int64, enabled bool,
) (Channel, ChannelMember, error) {
	tx, qtx, locked, err := s.beginChannelInfoMutation(ctx, channelID, callerID)
	if err != nil {
		return Channel{}, ChannelMember{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if locked.Megagroup {
		return Channel{}, ChannelMember{}, ErrNotMember
	}
	participant, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID,
		UserID:    callerID,
	})
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("caller participant for signatures: %w", err)
	}
	member := channelMemberFromRow(participant)
	if locked.Signatures == enabled {
		channels := []Channel{channelFromRow(locked)}
		if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, map[int64]ChannelMember{channelID: member}); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("load channel signatures photo: %w", err)
		}
		if err = tx.Commit(ctx); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("commit unchanged channel signatures: %w", err)
		}
		return channels[0], member, nil
	}
	row, err := qtx.SetChannelSignatures(ctx, db.SetChannelSignaturesParams{
		ID:         channelID,
		Signatures: enabled,
	})
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("set channel signatures: %w", err)
	}
	channels := []Channel{channelFromRow(row)}
	if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, map[int64]ChannelMember{channelID: member}); err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("load channel signatures photo: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("commit channel signatures: %w", err)
	}
	return channels[0], member, nil
}

// SetChannelPreHistoryHidden changes who can read channel history by locking
// the channel and channel_state rows in admission order. Both locks stay held
// until the flag and, when unhidden, every participant floor commit together.
func (s *Store) SetChannelPreHistoryHidden(
	ctx context.Context, channelID, callerID int64, enabled bool,
) (Channel, ChannelMember, bool, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Channel{}, ChannelMember{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	locked, err := qtx.LockChannel(ctx, channelID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Channel{}, ChannelMember{}, false, ErrNotMember
		}
		return Channel{}, ChannelMember{}, false, fmt.Errorf("lock channel: %w", err)
	}
	if locked.DeletedAt.Valid || !locked.Megagroup {
		return Channel{}, ChannelMember{}, false, ErrNotMember
	}

	participant, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID,
		UserID:    callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ChannelMember{}, false, ErrNotMember
	case err != nil:
		return Channel{}, ChannelMember{}, false, fmt.Errorf("caller participant: %w", err)
	}
	member := channelMemberFromRow(participant)
	if member.Banned(time.Now()) {
		return Channel{}, ChannelMember{}, false, ErrNotMember
	}
	if member.Role != channelRoleCreator && (member.Role != channelRoleAdmin || !member.AdminChangeInfo) {
		return Channel{}, ChannelMember{}, false, ErrChatAdminRequired
	}
	if enabled && locked.Username != nil {
		return Channel{}, ChannelMember{}, false, ErrChatLinkExists
	}

	if _, err = qtx.LockChannelState(ctx, channelID); err != nil {
		return Channel{}, ChannelMember{}, false, fmt.Errorf("lock channel state: %w", err)
	}
	if locked.PreHistoryHidden == enabled {
		channels := []Channel{channelFromRow(locked)}
		if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, map[int64]ChannelMember{channelID: member}); err != nil {
			return Channel{}, ChannelMember{}, false, fmt.Errorf("load channel prehistory photo: %w", err)
		}
		if err = tx.Commit(ctx); err != nil {
			return Channel{}, ChannelMember{}, false, fmt.Errorf("commit unchanged channel prehistory setting: %w", err)
		}
		return channels[0], member, false, nil
	}

	if !enabled {
		if _, err = qtx.ClearChannelParticipantHistoryFloors(ctx, channelID); err != nil {
			return Channel{}, ChannelMember{}, false, fmt.Errorf("clear channel participant history floors: %w", err)
		}
	}
	row, err := qtx.SetChannelPreHistoryHidden(ctx, db.SetChannelPreHistoryHiddenParams{
		ID:               channelID,
		PreHistoryHidden: enabled,
	})
	if err != nil {
		return Channel{}, ChannelMember{}, false, fmt.Errorf("set channel prehistory setting: %w", err)
	}
	channels := []Channel{channelFromRow(row)}
	if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, map[int64]ChannelMember{channelID: member}); err != nil {
		return Channel{}, ChannelMember{}, false, fmt.Errorf("load channel prehistory photo: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Channel{}, ChannelMember{}, false, fmt.Errorf("commit channel prehistory setting: %w", err)
	}
	return channels[0], member, true, nil
}

// SetChannelTitle stores the new title and its service-message event
// atomically. The channel row lock serializes permissions and title changes;
// channel_state then allocates the event's existing channel pts slot.
func (s *Store) SetChannelTitle(
	ctx context.Context, channelID, callerID int64, title string,
) (Channel, ChannelMessage, int, error) {
	tx, qtx, locked, err := s.beginChannelInfoMutation(ctx, channelID, callerID)
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if locked.Title == title {
		return Channel{}, ChannelMessage{}, 0, ErrChannelTitleNotModified
	}
	if _, err = qtx.LockChannelState(ctx, channelID); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("lock channel state for title: %w", err)
	}
	b, err := bumpChannelState(ctx, qtx, channelID)
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("bump channel state for title: %w", err)
	}
	row, err := qtx.SetChannelTitle(ctx, db.SetChannelTitleParams{ID: channelID, Title: title})
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("set channel title: %w", err)
	}
	if err = qtx.InsertChannelTitleChangeMessage(ctx, db.InsertChannelTitleChangeMessageParams{
		ChannelID: channelID, LocalID: b.LocalID, FromID: callerID, Message: title,
	}); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("insert channel title service message: %w", err)
	}
	if err = qtx.InsertChannelEvent(ctx, db.InsertChannelEventParams{
		ChannelID: channelID, Pts: b.Pts, Type: int16(EventNewMessage), LocalID: b.LocalID,
	}); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("insert channel title event: %w", err)
	}
	messageRow, err := qtx.ChannelMessageByLocal(ctx, db.ChannelMessageByLocalParams{
		ChannelID: channelID, LocalID: b.LocalID,
	})
	if err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("reload channel title message: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Channel{}, ChannelMessage{}, 0, fmt.Errorf("commit channel title: %w", err)
	}
	return channelFromRow(row), channelMessageFromFields(channelMsgFields(messageRow)), int(b.Pts), nil
}

// SetChannelAbout stores the new description and appends a durable channel
// refresh event after the same current-member and change_info check as a title
// edit. It returns the pts of that event.
func (s *Store) SetChannelAbout(ctx context.Context, channelID, callerID int64, about string) (Channel, int, error) {
	tx, qtx, locked, err := s.beginChannelInfoMutation(ctx, channelID, callerID)
	if err != nil {
		return Channel{}, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	if locked.About == about {
		return Channel{}, 0, ErrChannelAboutNotModified
	}
	if _, err = qtx.LockChannelState(ctx, channelID); err != nil {
		return Channel{}, 0, fmt.Errorf("lock channel state for about: %w", err)
	}
	pts, err := bumpChannelPtsOnly(ctx, qtx, channelID)
	if err != nil {
		return Channel{}, 0, fmt.Errorf("bump channel pts for about: %w", err)
	}
	row, err := qtx.SetChannelAbout(ctx, db.SetChannelAboutParams{ID: channelID, About: about})
	if err != nil {
		return Channel{}, 0, fmt.Errorf("set channel about: %w", err)
	}
	if err = qtx.InsertChannelEvent(ctx, db.InsertChannelEventParams{
		ChannelID: channelID, Pts: pts, Type: int16(ChannelEventMetadataRefresh), LocalID: 0,
	}); err != nil {
		return Channel{}, 0, fmt.Errorf("insert channel about event: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Channel{}, 0, fmt.Errorf("commit channel about: %w", err)
	}
	return channelFromRow(row), int(pts), nil
}

// SetChannelBan bans or unbans targetID, under the G3 rule set above and in one
// transaction holding the channels row lock. forever writes 'infinity'; until ==
// nil with forever false clears the ban; otherwise the timestamp is written.
//
// The target owner's advisory lock follows the channel row lock, matching
// LeaveChannel's order. Pin mutations hold that owner lock through commit, so
// their membership check cannot race a ban.
func (s *Store) SetChannelBan(
	ctx context.Context, channelID, callerID, targetID int64, until *time.Time, forever bool,
) error {
	tx, qtx, caller, target, err := s.beginChannelMutation(ctx, channelID, callerID, targetID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	switch {
	case target.Role == channelRoleCreator:
		// The creator is untouchable, whoever asks.
		return ErrNotMember
	case caller.Role == channelRoleCreator:
		// May ban or unban a member or an admin.
	case caller.Role == channelRoleAdmin && target.Role == channelRoleMember:
		// An admin reaches role-0 members and nothing else.
	default:
		return ErrNotMember
	}
	if err := lockOwners(ctx, tx, targetID); err != nil {
		return fmt.Errorf("lock channel ban target owner: %w", err)
	}
	if err := requireLiveUsers(ctx, qtx, ErrNotMember, callerID, targetID); err != nil {
		return err
	}

	var banned pgtype.Timestamptz
	switch {
	case forever:
		banned = pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}
	case until != nil:
		banned = pgtype.Timestamptz{Time: *until, Valid: true}
	}

	n, err := qtx.UpdateChannelParticipantBan(ctx, db.UpdateChannelParticipantBanParams{
		ChannelID: channelID, UserID: targetID, BannedUntil: banned,
	})
	if err != nil {
		return fmt.Errorf("update channel participant ban: %w", err)
	}
	if n == 0 {
		return ErrNotMember
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// SetChannelDefaultBannedRights replaces a megagroup's default restriction
// set. Current admin authority and equality are checked under LockChannel, the
// same row lock SetChannelRole uses for demotion, so a demoted admin cannot
// return an unchanged result based on stale authority.
func (s *Store) SetChannelDefaultBannedRights(
	ctx context.Context, channelID, callerID int64, rights []string,
) (channel Channel, changed bool, err error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Channel{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	// Filter outsiders before they take the row lock; the locked read below is
	// still the authorization decision because membership can change after this.
	member, err := qtx.IsChannelMember(ctx, db.IsChannelMemberParams{ChannelID: channelID, UserID: callerID})
	if err != nil {
		return Channel{}, false, fmt.Errorf("is channel member: %w", err)
	}
	if !member {
		return Channel{}, false, ErrNotMember
	}

	locked, err := qtx.LockChannel(ctx, channelID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Channel{}, false, ErrNotMember
		}
		return Channel{}, false, fmt.Errorf("lock channel: %w", err)
	}
	participant, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID,
		UserID:    callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, false, ErrNotMember
	case err != nil:
		return Channel{}, false, fmt.Errorf("caller participant: %w", err)
	}
	caller := channelMemberFromRow(participant)
	if !locked.Megagroup || caller.Role < channelRoleAdmin || caller.Banned(time.Now()) {
		return Channel{}, false, ErrNotMember
	}
	if sameDefaultBannedRights(locked.DefaultBannedRights, rights) {
		if err = tx.Commit(ctx); err != nil {
			return Channel{}, false, fmt.Errorf("commit unchanged default rights: %w", err)
		}
		return channelFromRow(locked), false, nil
	}

	row, err := qtx.SetChannelDefaultBannedRights(ctx, db.SetChannelDefaultBannedRightsParams{
		ID:                  channelID,
		DefaultBannedRights: rights,
	})
	if err != nil {
		return Channel{}, false, fmt.Errorf("set channel default banned rights: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Channel{}, false, fmt.Errorf("commit channel default rights: %w", err)
	}
	return channelFromRow(row), true, nil
}

// SetChannelSlowMode replaces a megagroup's slow-mode interval. The caller's
// membership, admin role, ban state, channel kind and unchanged-value decision
// are checked under the same channels row lock used by role demotions.
func (s *Store) SetChannelSlowMode(
	ctx context.Context,
	channelID, callerID int64,
	seconds int16,
) (channel Channel, changed bool, err error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Channel{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	// Filter outsiders before they take the row lock. The locked membership read
	// below remains authoritative because removal or demotion can race this check.
	member, err := qtx.IsChannelMember(ctx, db.IsChannelMemberParams{ChannelID: channelID, UserID: callerID})
	if err != nil {
		return Channel{}, false, fmt.Errorf("is channel member: %w", err)
	}
	if !member {
		return Channel{}, false, ErrNotMember
	}

	locked, err := qtx.LockChannel(ctx, channelID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Channel{}, false, ErrNotMember
		}
		return Channel{}, false, fmt.Errorf("lock channel: %w", err)
	}
	participant, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID,
		UserID:    callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, false, ErrNotMember
	case err != nil:
		return Channel{}, false, fmt.Errorf("caller participant: %w", err)
	}
	caller := channelMemberFromRow(participant)
	if !locked.Megagroup || caller.Role < channelRoleAdmin || caller.Banned(time.Now()) {
		return Channel{}, false, ErrNotMember
	}
	if locked.SlowmodeSeconds == seconds {
		if err = tx.Commit(ctx); err != nil {
			return Channel{}, false, fmt.Errorf("commit unchanged slow mode: %w", err)
		}
		return channelFromRow(locked), false, nil
	}

	row, err := qtx.SetChannelSlowMode(ctx, db.SetChannelSlowModeParams{
		ID:              channelID,
		SlowmodeSeconds: seconds,
	})
	if err != nil {
		return Channel{}, false, fmt.Errorf("set channel slow mode: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Channel{}, false, fmt.Errorf("commit channel slow mode: %w", err)
	}
	return channelFromRow(row), true, nil
}

// LeaveChannel deletes userID's participant row; left=false means there was
// none. The creator leaving is allowed here — whether the RPC permits it is the
// handler's call, not this layer's.
//
// A currently-banned row is NOT deleted: banned_until lives on the participant
// row, so deleting it would let a banned member leave, re-join on the same invite
// hash and come back unbanned with a fresh join_pts. The caller still sees a
// normal leave (left = true) and the row stays, so JoinChannelByInvite's
// "row already present" branch returns the banned row on re-join. A banned row
// still counts against the participant cap; that is deliberate and conservative.
//
// The channel row lock is taken before the member owner's advisory lock, then
// both are held to commit. Pin mutations take only the owner lock, so this
// serializes their current-membership check without introducing a reverse lock
// edge against channel mutations.
func (s *Store) LeaveChannel(ctx context.Context, channelID, userID int64) (bool, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	if _, err = qtx.LockChannel(ctx, channelID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock channel: %w", err)
	}
	if s.leaveChannelOwnerLockHook != nil {
		s.leaveChannelOwnerLockHook()
	}
	if err := lockOwners(ctx, tx, userID); err != nil {
		return false, fmt.Errorf("lock member owner: %w", err)
	}

	row, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID, UserID: userID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("channel participant: %w", err)
	}

	if !channelMemberFromRow(row).Banned(time.Now()) {
		if _, err = qtx.DeleteChannelParticipant(ctx, db.DeleteChannelParticipantParams{
			ChannelID: channelID, UserID: userID,
		}); err != nil {
			return false, fmt.Errorf("delete channel participant: %w", err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// DeleteChannel tombstones a channel in one commit. The channel row and its id
// remain reserved; membership, invite admission, public discovery, and dialog
// state all stop at the same commit. The returned member ids are the accounts
// that need a post-commit removal update.
//
// Lock order is the existing channel row, invite rows in hash order, then
// channel_state. The invite-before-state order matches JoinChannelByInvite;
// channel_state then serializes deletion against posts and joins by username.
func (s *Store) DeleteChannel(ctx context.Context, channelID, callerID int64) ([]int64, error) {
	if channelID <= 0 || callerID <= 0 {
		return nil, ErrNotMember
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin channel delete: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	channel, err := qtx.ChannelByID(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrNotMember
	case err != nil:
		return nil, fmt.Errorf("read channel for delete: %w", err)
	}
	if channel.DeletedAt.Valid {
		if err = tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit repeated channel delete: %w", err)
		}
		return nil, nil
	}

	member, err := qtx.IsChannelMember(ctx, db.IsChannelMemberParams{ChannelID: channelID, UserID: callerID})
	if err != nil {
		return nil, fmt.Errorf("check channel delete membership: %w", err)
	}
	if !member {
		// A concurrent delete may have committed after the first channel read.
		channel, err = qtx.ChannelByID(ctx, channelID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrNotMember
			}
			return nil, fmt.Errorf("recheck channel after delete membership miss: %w", err)
		}
		if channel.DeletedAt.Valid {
			if err = tx.Commit(ctx); err != nil {
				return nil, fmt.Errorf("commit repeated channel delete: %w", err)
			}
			return nil, nil
		}
		return nil, ErrNotMember
	}

	channel, err = qtx.LockChannel(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrNotMember
	case err != nil:
		return nil, fmt.Errorf("lock channel for delete: %w", err)
	}
	if channel.DeletedAt.Valid {
		if err = tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit repeated channel delete: %w", err)
		}
		return nil, nil
	}

	if _, err = qtx.LockChannelInvites(ctx, channelID); err != nil {
		return nil, fmt.Errorf("lock channel invites for delete: %w", err)
	}
	if _, err = qtx.ChannelStateForUpdate(ctx, channelID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotMember
		}
		return nil, fmt.Errorf("lock channel state for delete: %w", err)
	}

	participant, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID,
		UserID:    callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, ErrNotMember
	case err != nil:
		return nil, fmt.Errorf("read channel delete caller: %w", err)
	}
	caller := channelMemberFromRow(participant)
	if caller.Banned(time.Now()) {
		return nil, ErrNotMember
	}
	if caller.Role != channelRoleCreator || channel.CreatorID != callerID {
		return nil, ErrChannelCreatorRequired
	}

	participants, err := qtx.ChannelParticipants(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("list channel members for delete: %w", err)
	}
	memberIDs := make([]int64, len(participants))
	for i, row := range participants {
		memberIDs[i] = row.UserID
	}

	recipients, err := liveChatOwners(ctx, qtx, memberIDs, callerID)
	if err != nil {
		return nil, err
	}

	if _, err = qtx.HoldChannelUsername(ctx, db.HoldChannelUsernameParams{
		ChannelID: channelID,
		CreatorID: channel.CreatorID,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("hold channel username: %w", err)
	}
	if _, err = qtx.RevokeAllChannelInvites(ctx, channelID); err != nil {
		return nil, fmt.Errorf("revoke channel invites: %w", err)
	}
	if updated, updateErr := qtx.MarkChannelDeleted(ctx, channelID); updateErr != nil {
		return nil, fmt.Errorf("mark channel deleted: %w", updateErr)
	} else if updated != 1 {
		return nil, fmt.Errorf("mark channel deleted: updated %d rows, want 1", updated)
	}
	if err = qtx.InsertChannelDeletionJob(ctx, channelID); err != nil {
		return nil, fmt.Errorf("insert channel deletion job: %w", err)
	}
	removed, err := qtx.DeleteAllChannelParticipants(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("remove channel participants: %w", err)
	}
	if removed != int64(len(memberIDs)) {
		return nil, fmt.Errorf("remove channel participants: deleted %d rows, expected %d", removed, len(memberIDs))
	}
	if _, err = qtx.DeleteChannelDialogs(ctx, channelID); err != nil {
		return nil, fmt.Errorf("remove channel dialogs: %w", err)
	}
	if _, err = qtx.DeleteChannelPins(ctx, channelID); err != nil {
		return nil, fmt.Errorf("remove channel pins: %w", err)
	}
	if _, err = qtx.DeleteChannelUnreadMarks(ctx, channelID); err != nil {
		return nil, fmt.Errorf("remove channel unread marks: %w", err)
	}
	if _, err = qtx.DeleteChannelFilterPeers(ctx, channelID); err != nil {
		return nil, fmt.Errorf("remove channel dialog filter peers: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit channel delete: %w", err)
	}
	return recipients, nil
}

// ChannelsForUser returns every channel the user holds a participant row in.
func (s *Store) ChannelsForUser(ctx context.Context, userID int64) ([]Channel, error) {
	rows, err := s.q.ChannelsForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("channels for user: %w", err)
	}
	out := make([]Channel, len(rows))
	for i, r := range rows {
		out[i] = channelFromRow(r)
	}
	return out, nil
}

// AdminedPublicChannel is a public channel and the caller's current role and
// admin rights in it.
type AdminedPublicChannel struct {
	Channel         Channel
	Role            int
	AdminChangeInfo bool
}

// AdminedPublicChannels returns only public channels where userID is a
// non-banned admin or creator. Publicness and the reported handle come from the
// authoritative usernames row, and the participant predicate scopes the
// result to this account.
func (s *Store) AdminedPublicChannels(ctx context.Context, userID int64) ([]AdminedPublicChannel, error) {
	tx, err := s.beginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("begin admined public channels snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	rows, err := qtx.AdminedPublicChannels(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("admined public channels: %w", err)
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	channelRows, err := qtx.ChannelsByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("select admined public channel avatars: %w", err)
	}
	channelsByID := make(map[int64]Channel, len(channelRows))
	for _, row := range channelRows {
		channelsByID[row.ID] = channelFromRow(row)
	}
	channels := make([]Channel, len(rows))
	members := make(map[int64]ChannelMember, len(rows))
	out := make([]AdminedPublicChannel, len(rows))
	for i, r := range rows {
		channel, ok := channelsByID[r.ID]
		if !ok {
			return nil, fmt.Errorf("admined public channel %d disappeared in snapshot", r.ID)
		}
		handle := r.Handle
		channel.Username = &handle
		channels[i] = channel
		member := ChannelMember{UserID: userID, Role: int(r.Role), AdminChangeInfo: r.AdminChangeInfo}
		members[r.ID] = member
		out[i] = AdminedPublicChannel{
			Channel:         channels[i],
			Role:            member.Role,
			AdminChangeInfo: member.AdminChangeInfo,
		}
	}
	if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, members); err != nil {
		return nil, fmt.Errorf("hydrate admined public channel photos: %w", err)
	}
	for i := range out {
		out[i].Channel = channels[i]
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit admined public channels snapshot: %w", err)
	}
	return out, nil
}

// PublicChannelMatch is one channel matched by the public discovery arm, with
// the participant count its public rendering puts on the wire. It carries no
// membership: the arm is decided without reference to any caller, and nothing
// downstream may read one off the result.
type PublicChannelMatch struct {
	Channel           Channel
	ParticipantsCount int64
}

// MemberChannelMatch is one channel matched by the caller's own membership arm,
// with the participant row that admitted it. It carries no participant count:
// a member renders through channelToTL, which has no field for one, so the two
// match types hold exactly what their own renderer reads and a count cannot be
// added back for a caller that never asked for it.
type MemberChannelMatch struct {
	Channel Channel
	Member  ChannelMember
}

// ChannelMembershipsOf reports which of channelIDs viewerID is an unbanned
// member of, keyed by channel id. Channels the caller never joined, and ones
// they are banned from, are simply absent.
//
// It exists so a caller-facing page can decide membership for every channel it
// names in one query instead of one per row, and so the membership of a channel
// found by a caller-independent search is answered separately from that search
// rather than by adding a viewer to it.
func (s *Store) ChannelMembershipsOf(
	ctx context.Context, viewerID int64, channelIDs []int64,
) (map[int64]ChannelMember, error) {
	if len(channelIDs) == 0 {
		return map[int64]ChannelMember{}, nil
	}
	rows, err := s.q.ChannelParticipantsForViewer(ctx, db.ChannelParticipantsForViewerParams{
		ViewerID:   viewerID,
		ChannelIds: channelIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("channel participants for viewer: %w", err)
	}
	now := time.Now()
	out := make(map[int64]ChannelMember, len(rows))
	for _, r := range rows {
		m := channelMemberFromRow(r)
		if m.Banned(now) {
			continue
		}
		out[r.ChannelID] = m
	}
	return out, nil
}

// searchHandle reduces a search query to the handle it could be naming: the
// same normalisation contacts.resolveUsername applies to its argument, so a
// caller finds a channel by its @username on either RPC. A query that is not a
// handle at all (spaces, punctuation) simply matches no row, since handles are
// validated on claim.
func searchHandle(query string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "@"))
}

// SearchPublicChannels returns the channels discoverable by any account whose
// title or handle matches the query, capped at limit.
//
// It takes no viewer: publicness is the only predicate, it lives in the SQL
// WHERE, and it therefore applies before the LIMIT. A private channel matching
// the query never occupies a row, so a caller cannot read one back as evidence
// that it exists. See the query comment for why that position is the whole of
// the property.
func (s *Store) SearchPublicChannels(ctx context.Context, query string, limit int32) ([]PublicChannelMatch, error) {
	rows, err := s.q.SearchPublicChannels(ctx, db.SearchPublicChannelsParams{
		Query:  query,
		Handle: searchHandle(query),
		Lim:    limit,
	})
	if err != nil {
		return nil, fmt.Errorf("search public channels: %w", err)
	}
	out := make([]PublicChannelMatch, len(rows))
	for i, r := range rows {
		out[i] = PublicChannelMatch{
			Channel: Channel{
				ID:              r.ID,
				Title:           r.Title,
				About:           r.About,
				CreatorID:       r.CreatorID,
				Megagroup:       r.Megagroup,
				Signatures:      r.Signatures,
				Version:         int(r.Version),
				Date:            r.Date.Time,
				PinnedMessageID: r.PinnedMessageID,
				// The handle off the usernames row, not the denormalized copy:
				// the username reported is the one that made the channel
				// public in the first place.
				Username: &r.Handle,
			},
			ParticipantsCount: r.ParticipantsCount,
		}
	}
	return out, nil
}

// SearchMemberChannels returns the channels viewerID belongs to whose title or
// handle matches the query, public and private alike, capped at limit. A
// channel the caller never joined, or is banned from, is not returned.
//
// The caller's own channel ids are read first and handed to the query as the
// scope its title match runs inside, the same two-step SearchGlobal uses. It is
// a scope and not the authorization — the participant join inside the query
// still decides who sees what, and re-checks the ban — and it is what keeps the
// cost of this arm on the caller's own memberships rather than on every channel
// on the server whose title happens to match. See the query comment for why
// that bound has to be written down rather than left to the planner.
func (s *Store) SearchMemberChannels(
	ctx context.Context, viewerID int64, query string, limit int32,
) ([]MemberChannelMatch, error) {
	tx, err := s.beginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("begin member channel search snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	channelIDs, err := qtx.MemberChannelIDs(ctx, viewerID)
	if err != nil {
		return nil, fmt.Errorf("member channel ids: %w", err)
	}
	if channelIDs == nil {
		channelIDs = []int64{}
	}
	rows, err := qtx.SearchMemberChannels(ctx, db.SearchMemberChannelsParams{
		ViewerID:   viewerID,
		ChannelIds: channelIDs,
		Query:      query,
		Handle:     searchHandle(query),
		Lim:        limit,
	})
	if err != nil {
		return nil, fmt.Errorf("search member channels: %w", err)
	}
	matchedIDs := make([]int64, len(rows))
	for i, row := range rows {
		matchedIDs[i] = row.ID
	}
	channelRows, err := qtx.ChannelsByIDs(ctx, matchedIDs)
	if err != nil {
		return nil, fmt.Errorf("select matched member channels: %w", err)
	}
	channelsByID := make(map[int64]Channel, len(channelRows))
	for _, row := range channelRows {
		channelsByID[row.ID] = channelFromRow(row)
	}
	channels := make([]Channel, len(rows))
	members := make(map[int64]ChannelMember, len(rows))
	out := make([]MemberChannelMatch, len(rows))
	for i, r := range rows {
		channel, ok := channelsByID[r.ID]
		if !ok {
			return nil, fmt.Errorf("matched member channel %d disappeared in snapshot", r.ID)
		}
		channel.Username = r.Handle
		channels[i] = channel
		members[r.ID] = ChannelMember{UserID: viewerID, Role: int(r.Role), AdminChangeInfo: r.AdminChangeInfo}
		out[i] = MemberChannelMatch{
			Channel: channels[i],
			// The query already excluded banned rows, so BannedUntil is left
			// nil rather than re-read: nothing downstream may treat this value
			// as the ban record.
			Member: members[r.ID],
		}
	}
	if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, members); err != nil {
		return nil, fmt.Errorf("hydrate member channel search photos: %w", err)
	}
	for i := range out {
		out[i].Channel = channels[i]
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit member channel search snapshot: %w", err)
	}
	return out, nil
}

// ChannelDialogRow carries one active member channel's dialog data: the channel,
// viewer's membership, pts, and newest non-deleted post (top message). Top is
// nil when the channel has no posts or all posts are deleted.
type ChannelDialogRow struct {
	Channel        Channel
	Member         ChannelMember
	Pts            int
	ReadInboxMaxID int64
	UnreadCount    int
	Pinned         bool
	Top            *ChannelMessage
	// TopReactions are Top's reactions as the dialog owner sees them.
	TopReactions []ChannelReactionCount
}

func sortChannelDialogRowsByID(rows []db.ChannelDialogsForUserRow) {
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].ChannelID < rows[j].ChannelID
	})
}

// ChannelDialogsForUser returns every unbanned channel the user belongs to,
// including empty channels, alongside the viewer's membership, channel pts, and
// newest non-deleted post. Top is nil when a channel has no live post. One query
// replaces the previous per-channel ChannelHistory + ChannelState calls.
func (s *Store) ChannelDialogsForUser(ctx context.Context, userID int64) ([]ChannelDialogRow, error) {
	return s.ChannelDialogsForUserWithPins(ctx, userID, false)
}

// ChannelDialogsForUserWithPins optionally excludes active default-folder pins
// before the first-page channel block is assembled.
func (s *Store) ChannelDialogsForUserWithPins(ctx context.Context, userID int64, excludePinned bool) ([]ChannelDialogRow, error) {
	tx, err := s.beginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("begin channel dialogs snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	rows, err := qtx.ChannelDialogsForUser(ctx, db.ChannelDialogsForUserParams{UserID: userID, ExcludePinned: excludePinned})
	if err != nil {
		return nil, fmt.Errorf("channel dialogs for user: %w", err)
	}
	sortChannelDialogRowsByID(rows)
	out := make([]ChannelDialogRow, len(rows))
	for i, r := range rows {
		exactUnread, err := channelPostUnreadSummaryCount(
			r.SummaryEntitled,
			r.SummaryStatusExists,
			r.SummaryVersion,
			r.SummaryReady,
			r.SummaryTotalLive,
			r.SummaryAuthorLive,
		)
		if err != nil {
			return nil, fmt.Errorf("channel %d unread summary: %w", r.ChannelID, err)
		}
		if int64(r.UnreadCount) != int64(saturatedChannelPostUnreadCount(exactUnread)) {
			return nil, fmt.Errorf("%w: channel %d unread count disagrees with summary", ErrChannelPostSummaryCorrupt, r.ChannelID)
		}
		ch := Channel{
			ID:                  r.ChannelID,
			Title:               r.Title,
			About:               r.About,
			CreatorID:           r.CreatorID,
			Megagroup:           r.Megagroup,
			Signatures:          r.Signatures,
			Version:             int(r.Version),
			TTLPeriod:           int(r.ChannelTtlPeriod),
			Date:                r.ChannelDate.Time,
			Username:            r.Username,
			DefaultBannedRights: r.DefaultBannedRights,
		}
		member := channelMemberFromRow(db.ChannelParticipant{
			ChannelID:       r.ChannelID,
			UserID:          userID,
			Role:            r.MemberRole,
			AdminChangeInfo: r.MemberAdminChangeInfo,
			BannedUntil:     r.MemberBannedUntil,
			JoinPts:         r.MemberJoinPts,
		})
		row := ChannelDialogRow{
			Channel:        ch,
			Member:         member,
			Pts:            int(r.Pts),
			ReadInboxMaxID: r.ReadInboxMaxID,
			UnreadCount:    int(r.UnreadCount),
			Pinned:         r.Pinned,
		}
		if r.TopLocalID != 0 {
			top := channelMessageFromFields(channelMsgFields{
				r.ChannelID,
				r.TopLocalID,
				r.TopFromID,
				r.TopDate,
				r.TopMessage,
				r.TopEditDate,
				r.TopDeleted,
				r.TopRandomID,
				r.TopGroupedID,
				r.TopFileID,
				r.TopStickerDocumentID,
				r.TopReplyToMsgID,
				r.TopActionType,
				r.TopTtlPeriod,
				r.TopPostAuthor,
				r.TopEntities,
				r.TopQuoteText,
				r.TopQuoteEntities,
				r.TopQuoteOffset,
				r.TopFwdFromID,
				r.TopFwdDate,
				r.TopFwdChannelID,
				r.TopFwdChannelPost,
				r.TopFwdPostAuthor,
			})
			row.Top = &top
		}
		out[i] = row
	}
	channelIDs := make([]int64, len(out))
	topPosts := make([]ChannelPostRef, 0, len(out))
	for i := range out {
		channelIDs[i] = out[i].Channel.ID
		if top := out[i].Top; top != nil {
			topPosts = append(topPosts, ChannelPostRef{top.ChannelID, top.LocalID})
		}
	}
	topReactions, err := channelReactionsForPosts(ctx, qtx, userID, topPosts)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if top := out[i].Top; top != nil {
			out[i].TopReactions = topReactions[ChannelPostRef{top.ChannelID, top.LocalID}]
		}
	}
	channelRows, err := qtx.ChannelsByIDs(ctx, channelIDs)
	if err != nil {
		return nil, fmt.Errorf("select channel dialog avatars: %w", err)
	}
	channelByID := make(map[int64]Channel, len(channelRows))
	for _, row := range channelRows {
		channelByID[row.ID] = channelFromRow(row)
	}
	channels := make([]Channel, len(out))
	members := make(map[int64]ChannelMember, len(out))
	for i := range out {
		avatar, ok := channelByID[out[i].Channel.ID]
		if !ok {
			return nil, fmt.Errorf("channel dialog %d disappeared in snapshot", out[i].Channel.ID)
		}
		channels[i] = out[i].Channel
		channels[i].CurrentPhotoFileID = avatar.CurrentPhotoFileID
		channels[i].CurrentPhotoUploaderID = avatar.CurrentPhotoUploaderID
		members[out[i].Channel.ID] = out[i].Member
	}
	if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, members); err != nil {
		return nil, fmt.Errorf("hydrate channel dialog photos: %w", err)
	}
	for i := range out {
		out[i].Channel = channels[i]
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit channel dialogs snapshot: %w", err)
	}
	return out, nil
}

// ChannelPinnedMessage returns the current pinned message id for channelID.
// Returns nil when no message is pinned.
func (s *Store) ChannelPinnedMessage(ctx context.Context, channelID int64) (*int32, error) {
	id, err := s.q.GetChannelPinnedMessage(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("channel pinned message: %w", err)
	}
	return id, nil
}

// ChannelPinChange reports what a pin or unpin recorded. Changed is false
// when the channel already had the requested pin state; then nothing was
// written and Pts is zero. Otherwise MessageID is the affected post (the new
// pin, or the cleared one), AvailableMinID is the caller's history floor from
// the participant row re-read in the transaction, and Pts is the channel pts
// of the event.
type ChannelPinChange struct {
	Changed        bool
	MessageID      int32
	AvailableMinID int64
	Pts            int
}

// SetChannelPinnedMessage sets or clears the pinned message id on channelID.
// pinnedID is the local_id of the channel post to pin. Passing nil clears the
// pin. Returns the channel with updated pinned_message_id and version.
//
// Authorises inside the transaction: the early membership filter before the lock
// keeps away the clear outsiders; the re-read under the lock checks role and ban
// status, so a caller demoted or banned between the handler-level check and the
// write is still refused. Returns ErrNotMember on any rejection — the same error
// the handler produces for non-members, so the wire error stays indistinguishable
// from "no such channel".
//
// When pinnedID is non-nil the post is validated inside this transaction:
// it must exist in channelID and not be deleted. This prevents the TOCTOU
// window where a delete commits between an out-of-transaction check and the
// pin mutation.
//
// A change advances the channel pts by one and records an EventPin or
// EventUnpin naming the affected post (the new pin, or the cleared one), so
// getChannelDifference replays it. A request matching the current pin state
// records nothing and reports Changed false; the comparison runs under the
// channel row lock.
// ErrMessageInvalid when pinnedID names a post that does not exist or is deleted.
func (s *Store) SetChannelPinnedMessage(ctx context.Context, channelID, callerID int64, pinnedID *int32) (ch Channel, change ChannelPinChange, err error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Channel{}, ChannelPinChange{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	// Early reject, ahead of the channels row lock. Same filter pattern as
	// beginChannelMutation: turns away a caller who was never a member, and the
	// re-check under the lock decides.
	member, err := qtx.IsChannelMember(ctx, db.IsChannelMemberParams{ChannelID: channelID, UserID: callerID})
	if err != nil {
		return Channel{}, ChannelPinChange{}, fmt.Errorf("is channel member: %w", err)
	}
	if !member {
		return Channel{}, ChannelPinChange{}, ErrNotMember
	}

	if _, err = qtx.LockChannel(ctx, channelID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Channel{}, ChannelPinChange{}, ErrNotMember
		}
		return Channel{}, ChannelPinChange{}, fmt.Errorf("lock channel: %w", err)
	}

	// Re-read the caller's participant row under the channel lock to close the
	// TOCTOU window: the handler checked role >= 1 before this transaction, but
	// a demotion or ban committed in between would otherwise still let the pin
	// through. Same error either way, so an absent channel stays indistinguishable.
	participant, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID, UserID: callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ChannelPinChange{}, ErrNotMember
	case err != nil:
		return Channel{}, ChannelPinChange{}, fmt.Errorf("caller participant: %w", err)
	}
	caller := channelMemberFromRow(participant)
	if caller.Role < 1 || caller.Banned(time.Now()) {
		return Channel{}, ChannelPinChange{}, ErrNotMember
	}

	current, err := qtx.GetChannelPinnedMessage(ctx, channelID)
	if err != nil {
		return Channel{}, ChannelPinChange{}, fmt.Errorf("read channel pin: %w", err)
	}
	if pinStateEqual(current, pinnedID) {
		row, err := qtx.ChannelByID(ctx, channelID)
		if err != nil {
			return Channel{}, ChannelPinChange{}, fmt.Errorf("read channel: %w", err)
		}
		return channelFromRow(row), ChannelPinChange{}, nil
	}

	// Validate the pinned post under the channels row lock so a concurrent
	// delete cannot slip between the check and the mutation.
	if pinnedID != nil {
		post, err := qtx.ChannelMessageByLocal(ctx, db.ChannelMessageByLocalParams{
			ChannelID: channelID, LocalID: int64(*pinnedID),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return Channel{}, ChannelPinChange{}, ErrMessageInvalid
		}
		if err != nil {
			return Channel{}, ChannelPinChange{}, fmt.Errorf("validate channel pin: %w", err)
		}
		if post.Deleted || post.ActionType != 0 {
			return Channel{}, ChannelPinChange{}, ErrMessageInvalid
		}
	}

	row, err := qtx.SetChannelPinnedMessage(ctx, db.SetChannelPinnedMessageParams{
		ID: channelID, PinnedMessageID: pinnedID,
	})
	if err != nil {
		return Channel{}, ChannelPinChange{}, fmt.Errorf("set channel pinned message: %w", err)
	}

	eventType, target := EventPin, pinnedID
	if pinnedID == nil {
		eventType, target = EventUnpin, current
	}
	pts, err := bumpChannelPtsOnly(ctx, qtx, channelID)
	if err != nil {
		return Channel{}, ChannelPinChange{}, fmt.Errorf("bump channel pts: %w", err)
	}
	if err = qtx.InsertChannelEvent(ctx, db.InsertChannelEventParams{
		ChannelID: channelID, Pts: pts, Type: int16(eventType), LocalID: int64(*target),
	}); err != nil {
		return Channel{}, ChannelPinChange{}, fmt.Errorf("channel pin event: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return Channel{}, ChannelPinChange{}, fmt.Errorf("commit: %w", err)
	}
	return channelFromRow(row), ChannelPinChange{
		Changed:        true,
		MessageID:      *target,
		AvailableMinID: caller.AvailableMinID,
		Pts:            int(pts),
	}, nil
}

// CountChannelParticipants returns the number of participant rows for channelID.
func (s *Store) CountChannelParticipants(ctx context.Context, channelID int64) (int64, error) {
	count, err := s.q.CountChannelParticipants(ctx, channelID)
	if err != nil {
		return 0, fmt.Errorf("count channel participants: %w", err)
	}
	return count, nil
}

// ChannelUsernameChangeLimit is the maximum number of username changes a single
// channel may make within ChannelUsernameChangeWindow.
const ChannelUsernameChangeLimit = 2

// ChannelUsernameChangeWindow is the rolling window for the per-channel username
// change rate limit.
const ChannelUsernameChangeWindow = 24 * time.Hour

// JoinChannelByUsername admits userID to a public channel. The channel is
// selected by channelID (which the caller resolved via contacts.resolveUsername
// and then constructed an InputChannel for). The access_hash check happens at
// the API layer (inputChannelID) — this method receives a channelID that has
// already passed that gate.
//
// Locking: the channel row is taken first (LockChannel), then channel_state
// (ChannelStateForUpdate), then the account advisory lock. All are held to
// commit. The channel row serialises publicness and hidden-history flag reads
// with metadata changes; the state lock anchors both the pts and local-id
// snapshots.
//
// The admission decision is the re-read of channels.username inside this
// transaction. An out-of-transaction check races a concurrent
// EditChannelUsername("") (clear): a caller that wins the race lands a
// participant row in a now-private channel — permanent unauthorized access.
//
// Re-joining is idempotent: an existing row is returned untouched, so join_pts
// never drops and a ban is never cleared by rejoining. A banned caller receives
// the same error as a stranger (ErrNotMember), because the participant row
// already exists — the ON CONFLICT DO NOTHING path returns 0 rows, and the
// re-read returns the banned row.
//
// Every rejection — private channel, unknown channel id, banned caller —
// collapses to ErrNotMember. A distinguishable rejection turns the refusal into
// an existence oracle for every id an attacker can name.
func (s *Store) JoinChannelByUsername(ctx context.Context, channelID, userID int64) (Channel, ChannelMember, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	channel, err := qtx.LockChannel(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ChannelMember{}, ErrNotMember
	case err != nil:
		return Channel{}, ChannelMember{}, fmt.Errorf("lock channel: %w", err)
	}

	// Lock channel state after the channel row to serialize the local-id floor.
	state, err := qtx.ChannelStateForUpdate(ctx, channelID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ChannelMember{}, ErrNotMember
	case err != nil:
		return Channel{}, ChannelMember{}, fmt.Errorf("lock channel state: %w", err)
	}

	// The locked channel row also decides publicness: username IS NOT NULL
	// means the channel is currently public and admits by username.
	if channel.DeletedAt.Valid || channel.Username == nil || *channel.Username == "" {
		// Channel is private (no username) — same error as everything else.
		return Channel{}, ChannelMember{}, ErrNotMember
	}

	// Check if the caller already has a participant row.
	member, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID, UserID: userID,
	})
	switch {
	case err == nil:
		m := channelMemberFromRow(member)
		if m.Banned(time.Now()) {
			return Channel{}, ChannelMember{}, ErrNotMember
		}
		channels := []Channel{channelFromRow(channel)}
		if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, map[int64]ChannelMember{channelID: m}); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("load joined channel photo: %w", err)
		}
		if err = tx.Commit(ctx); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("commit: %w", err)
		}
		return channels[0], m, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return Channel{}, ChannelMember{}, fmt.Errorf("channel participant: %w", err)
	}

	// The channel_state row lock serializes seats in this channel.
	seats, err := qtx.CountChannelSeats(ctx, channelID)
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("count participants: %w", err)
	}
	if seats >= int64(s.maxChannelParticipants) {
		return Channel{}, ChannelMember{}, ErrChannelFull
	}
	if err = lockOwners(ctx, tx, userID); err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("lock channel cap owner: %w", err)
	}
	if err := requireLiveUsers(ctx, qtx, ErrNotMember, userID); err != nil {
		return Channel{}, ChannelMember{}, err
	}
	joined, err := qtx.CountChannelsForUser(ctx, userID)
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("count channels for user: %w", err)
	}
	if joined >= int64(s.maxChannelsPerUser) {
		return Channel{}, ChannelMember{}, ErrTooManyChannels
	}

	n, err := qtx.InsertChannelParticipantIfAbsent(ctx, db.InsertChannelParticipantIfAbsentParams{
		ChannelID: channelID, UserID: userID, Role: 0, JoinPts: state.Pts,
		AvailableMinID: channelParticipantHistoryFloor(channel.PreHistoryHidden, state.NextLocalID),
	})
	if err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("insert participant: %w", err)
	}
	if n == 0 {
		// Race: another admission path committed between our membership check
		// and the insert. Re-read the row that exists.
		if member, err = qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
			ChannelID: channelID, UserID: userID,
		}); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("channel participant: %w", err)
		}
	} else {
		member = db.ChannelParticipant{
			ChannelID: channelID, UserID: userID, Role: 0, JoinPts: state.Pts,
			AvailableMinID: channelParticipantHistoryFloor(channel.PreHistoryHidden, state.NextLocalID),
		}
		if err := insertInitialChannelReadState(ctx, qtx, channelID, userID, state.NextLocalID-1); err != nil {
			return Channel{}, ChannelMember{}, fmt.Errorf("insert initial channel read state: %w", err)
		}
	}
	resultMember := channelMemberFromRow(member)
	channels := []Channel{channelFromRow(channel)}
	if err := s.hydrateCurrentChannelPhotos(ctx, qtx, channels, map[int64]ChannelMember{channelID: resultMember}); err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("load joined channel photo: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return Channel{}, ChannelMember{}, fmt.Errorf("commit: %w", err)
	}
	return channels[0], resultMember, nil
}

// EditChannelUsername atomically sets or clears the username of a channel.
// When username is non-empty the handle is claimed: a row is inserted into the
// usernames table and the channels.username column is updated. The creator may
// reclaim a still-held handle from their deleted channel for a channel they
// created after deletion. When username is empty the handle is released: the
// usernames row is deleted and
// channels.username is cleared.
//
// The rate limit is per-channel: at most ChannelUsernameChangeLimit changes
// within ChannelUsernameChangeWindow. An advisory lock on the channel id
// serialises concurrent edits so the prune/count/insert sequence cannot race.
// Failed claims (USERNAME_OCCUPIED) do not consume a rate-limit token.
//
// Returns ErrNotMember when the caller is not an admin (role >= 1) or is banned.
// Returns ErrChatAdminRequired when making a hidden-history megagroup public
// unless the caller is its creator or an admin with change_info.
// Returns ErrUsernameOccupied when the handle is already taken.
// Returns ErrUsernameFloodWait when the per-channel rate limit is exceeded.
func (s *Store) EditChannelUsername(ctx context.Context, channelID, callerID int64, username string) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	// Serialize concurrent edits for the same channel so the prune/count/insert
	// sequence cannot race with itself.
	if err := s.lockerForUse().XactLock(ctx, tx, channelID); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}

	qtx := s.queriesForTx(tx)

	// Lock the channel row and check membership/role under it.
	lockedChannel, err := qtx.LockChannel(ctx, channelID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotMember
		}
		return fmt.Errorf("lock channel: %w", err)
	}
	if lockedChannel.DeletedAt.Valid {
		return ErrNotMember
	}

	participant, err := qtx.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: channelID, UserID: callerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotMember
	case err != nil:
		return fmt.Errorf("caller participant: %w", err)
	}
	caller := channelMemberFromRow(participant)
	if caller.Role < 1 || caller.Banned(time.Now()) {
		return ErrNotMember
	}
	clearHiddenHistory := username != "" && lockedChannel.Megagroup && lockedChannel.PreHistoryHidden
	if clearHiddenHistory && caller.Role != channelRoleCreator &&
		(caller.Role != channelRoleAdmin || !caller.AdminChangeInfo) {
		return ErrChatAdminRequired
	}

	// Prune expired rate-limit rows before counting.
	cutoff := pgtype.Timestamptz{Time: time.Now().Add(-ChannelUsernameChangeWindow), Valid: true}
	if err := qtx.DeleteExpiredChannelUsernameChanges(ctx, db.DeleteExpiredChannelUsernameChangesParams{
		ChannelID: channelID,
		ChangedAt: cutoff,
	}); err != nil {
		return fmt.Errorf("prune channel username changes: %w", err)
	}

	// Clear or claim the username first — only record the rate-limit token on
	// success, so a failed claim (USERNAME_OCCUPIED) does not consume quota.
	if username == "" {
		// Clear: release any existing handle for this channel.
		if _, err := qtx.ReleaseUsernameByOwner(ctx, db.ReleaseUsernameByOwnerParams{
			OwnerType: "channel",
			OwnerID:   channelID,
		}); err != nil {
			return fmt.Errorf("release channel username: %w", err)
		}
		// Also clear the denormalized column.
		var nullStr *string
		if _, err := qtx.SetChannelUsername(ctx, db.SetChannelUsernameParams{ID: channelID, Username: nullStr}); err != nil {
			return fmt.Errorf("clear channel username: %w", err)
		}
	} else {
		normalized := strings.ToLower(username)
		// Release the channel's existing handle before claiming the new one.
		// If the INSERT below fails (USERNAME_OCCUPIED), this release rolls
		// back with it, so the old handle is never orphaned.
		if _, err := qtx.ReleaseUsernameByOwner(ctx, db.ReleaseUsernameByOwnerParams{
			OwnerType: "channel",
			OwnerID:   channelID,
		}); err != nil {
			return fmt.Errorf("release old channel username: %w", err)
		}
		// The creator account that owns an active hold may claim it for a new
		// channel they can edit. Other channel admins fall through to the normal
		// namespace claim and cannot take someone else's hold.
		var claimed int64
		claimed, err = qtx.ClaimHeldChannelUsername(ctx, db.ClaimHeldChannelUsernameParams{
			Handle:    normalized,
			ChannelID: channelID,
			CreatorID: callerID,
		})
		if err != nil {
			return fmt.Errorf("claim held channel username: %w", err)
		}
		if claimed == 0 {
			_, err = qtx.ClaimUsername(ctx, db.ClaimUsernameParams{
				Handle:    normalized,
				OwnerType: "channel",
				OwnerID:   channelID,
			})
		}
		if err != nil {
			if isUsernameClaimConflict(err) {
				return ErrUsernameOccupied
			}
			return fmt.Errorf("claim channel username: %w", err)
		}
		// Update the denormalized column on the channels table.
		if _, err := qtx.SetChannelUsername(ctx, db.SetChannelUsernameParams{ID: channelID, Username: &normalized}); err != nil {
			return fmt.Errorf("set channel username: %w", err)
		}
	}
	if clearHiddenHistory {
		if _, err := qtx.LockChannelState(ctx, channelID); err != nil {
			return fmt.Errorf("lock channel state before making group public: %w", err)
		}
		if _, err := qtx.ClearChannelParticipantHistoryFloors(ctx, channelID); err != nil {
			return fmt.Errorf("clear participant history floors before making group public: %w", err)
		}
		if _, err := qtx.SetChannelPreHistoryHidden(ctx, db.SetChannelPreHistoryHiddenParams{
			ID: channelID, PreHistoryHidden: false,
		}); err != nil {
			return fmt.Errorf("clear hidden history before making group public: %w", err)
		}
	}

	// Record the successful change and verify the rate limit.
	if err := qtx.InsertChannelUsernameChange(ctx, channelID); err != nil {
		return fmt.Errorf("record channel username change: %w", err)
	}
	count, err := qtx.CountChannelUsernameChanges(ctx, db.CountChannelUsernameChangesParams{
		ChannelID: channelID,
		ChangedAt: cutoff,
	})
	if err != nil {
		return fmt.Errorf("count channel username changes: %w", err)
	}
	if count > ChannelUsernameChangeLimit {
		return ErrUsernameFloodWait
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
