package store

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// ChatInfoSnapshot is the complete read set for a member-only basic-chat info
// response. Each map is populated from one repeatable-read snapshot.
type ChatInfoSnapshot struct {
	Chats              map[int64]Chat
	Abouts             map[int64]string
	AvailableReactions map[int64]ChatAvailableReactions
	Participants       map[int64][]Participant
	Users              map[int64]User
	EntitledUsers      map[int64]bool
}

// ChatListInfoSnapshot is the bounded read set for messages.getChats and for
// any reply that renders a basic chat for a viewer. Membership, metadata, counts
// and the requested member lists all come from one repeatable-read snapshot.
// The fields are unexported so a caller cannot attach a count or roster to a
// chat the viewer is not a member of; read them through Member.
type ChatListInfoSnapshot struct {
	// requested holds every chat named in the read that built the snapshot. A
	// chat outside it was never read, so its absence does not mean non-membership.
	requested         map[int64]bool
	chats             map[int64]Chat
	participantCounts map[int64]int64
	// participants holds the member list of each requested chat the viewer is a
	// member of. A chat the viewer is not in has no entry.
	participants map[int64][]Participant
	// rosterLoaded marks the member chats whose member list was requested.
	rosterLoaded map[int64]bool
	// marked holds the member row of each mark whose chat the viewer is a member
	// of and whose user is a member of that chat.
	marked map[ChatUserRef]Participant
}

// ChatUserRef names one member row: a user in a chat.
type ChatUserRef struct {
	ChatID int64
	UserID int64
}

// ChatListMember is a viewer's membership of one chat in a ChatListInfoSnapshot,
// with the chat, its participant count and, when requested, its roster.
type ChatListMember struct {
	Chat             Chat
	ParticipantCount int64
	// participants is the member list. It is only meaningful when rosterLoaded is
	// true; otherwise the snapshot never read the roster. Roster is the only reader.
	participants []Participant
	rosterLoaded bool
}

// Roster returns the member list of the chat. ok is false unless the snapshot
// read the roster, so an unrequested roster is never mistaken for an empty room.
func (m ChatListMember) Roster() (participants []Participant, ok bool) {
	return m.participants, m.rosterLoaded
}

// Member returns the chat, its participant count and its roster from the
// snapshot. ok is false when the viewer is not a member of chatID in the
// snapshot, including a chat that does not exist.
func (s ChatListInfoSnapshot) Member(chatID int64) (ChatListMember, bool) {
	chat, ok := s.chats[chatID]
	if !ok {
		return ChatListMember{}, false
	}
	return ChatListMember{
		Chat:             chat,
		ParticipantCount: s.participantCounts[chatID],
		participants:     s.participants[chatID],
		rosterLoaded:     s.rosterLoaded[chatID],
	}, true
}

// Requested reports whether chatID was named in the read that built the
// snapshot. A requested chat the viewer is not in is absent from Member; a chat
// that was never requested is absent too, and is not known to be a non-member.
// A renderer must check Requested before it treats an absent chat as forbidden.
func (s ChatListInfoSnapshot) Requested(chatID int64) bool {
	return s.requested[chatID]
}

// MarkedParticipant returns the member row of userID in chatID from the marks
// the snapshot was asked to read. ok is false when the viewer is not a member of
// chatID in the snapshot, when the mark was not requested, or when userID is not
// a member of chatID. A caller gets one member's row here, never the roster.
func (s ChatListInfoSnapshot) MarkedParticipant(chatID, userID int64) (Participant, bool) {
	if _, ok := s.chats[chatID]; !ok {
		return Participant{}, false
	}
	p, ok := s.marked[ChatUserRef{ChatID: chatID, UserID: userID}]
	return p, ok
}

// SetChatInfoSnapshotHook installs the test-only pause between the membership
// selection and participant/profile reads. Production callers leave it nil.
func SetChatInfoSnapshotHook(s *Store, fn func()) { s.chatInfoSnapshotHook = fn }

// SetChatListInfoSnapshotHook installs the test-only pause before the bounded
// participant-count read. Production callers leave it nil.
func SetChatListInfoSnapshotHook(s *Store, fn func([]int64)) {
	s.chatListInfoSnapshotHook = fn
}

// SetChatListInfoBeforeSnapshotHook installs the test-only pause before the
// member-chat snapshot opens. Production callers leave it nil.
func SetChatListInfoBeforeSnapshotHook(s *Store, fn func()) {
	s.chatListInfoBeforeSnapshotHook = fn
}

// ChatListInfoForMemberSnapshot returns metadata and participant counts only
// for requested chats where viewerID has a participant row. Membership,
// metadata and counts share one read-only snapshot; the count query receives
// only chat IDs selected by that membership check.
func (s *Store) ChatListInfoForMemberSnapshot(ctx context.Context, viewerID int64, chatIDs []int64) (ChatListInfoSnapshot, error) {
	return s.ChatListInfoWithParticipantsForMemberSnapshot(ctx, viewerID, chatIDs, nil)
}

// ChatListInfoWithParticipantsForMemberSnapshot is ChatListInfoForMemberSnapshot
// that also loads the member list of each participantChatIDs entry the viewer is
// a member of. Membership, metadata, counts and member lists come from one
// repeatable-read snapshot, so a reply built from it never pairs a member list
// from one moment with a membership decision from another. participantChatIDs
// must be a subset of chatIDs; a caller that asks for a member list it did not
// request in chatIDs gets an error. A requested chat the viewer is a member of
// but whose list was not requested is a member whose Roster reports false. A
// requested chat the viewer is not a member of gets no member list, which is the
// intended result for a removed viewer. With none requested the member-list
// query does not run.
func (s *Store) ChatListInfoWithParticipantsForMemberSnapshot(ctx context.Context, viewerID int64, chatIDs, participantChatIDs []int64) (ChatListInfoSnapshot, error) {
	return s.ChatListInfoWithRostersAndMarksForMemberSnapshot(ctx, viewerID, chatIDs, participantChatIDs, nil)
}

// ChatListInfoWithRostersAndMarksForMemberSnapshot is
// ChatListInfoWithParticipantsForMemberSnapshot that also reads the member row of
// each mark whose chat the viewer is a member of. A mark names one user in one
// chat and costs one row, not a roster, so a caller that renders a single
// member's state (an admin change) reads it from the same snapshot as the chat.
// Every mark's chat must be listed in chatIDs; otherwise the call fails.
func (s *Store) ChatListInfoWithRostersAndMarksForMemberSnapshot(ctx context.Context, viewerID int64, chatIDs, participantChatIDs []int64, marks []ChatUserRef) (ChatListInfoSnapshot, error) {
	requested := make(map[int64]bool, len(chatIDs))
	for _, id := range chatIDs {
		requested[id] = true
	}
	for _, id := range participantChatIDs {
		if !requested[id] {
			return ChatListInfoSnapshot{}, fmt.Errorf("participant chat %d was not requested in the chat list snapshot", id)
		}
	}
	for _, mark := range marks {
		if !requested[mark.ChatID] {
			return ChatListInfoSnapshot{}, fmt.Errorf("marked chat %d was not requested in the chat list snapshot", mark.ChatID)
		}
	}
	snapshot := ChatListInfoSnapshot{
		requested:         requested,
		chats:             map[int64]Chat{},
		participantCounts: map[int64]int64{},
		participants:      map[int64][]Participant{},
		rosterLoaded:      map[int64]bool{},
		marked:            map[ChatUserRef]Participant{},
	}
	if len(chatIDs) == 0 {
		return snapshot, nil
	}
	if hook := s.chatListInfoBeforeSnapshotHook; hook != nil {
		hook()
	}

	tx, err := s.beginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return ChatListInfoSnapshot{}, fmt.Errorf("begin chat list info snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	chatRows, err := qtx.ChatsByIDsForMember(ctx, db.ChatsByIDsForMemberParams{
		UserID:  viewerID,
		ChatIds: chatIDs,
	})
	if err != nil {
		return ChatListInfoSnapshot{}, fmt.Errorf("select member chats: %w", err)
	}
	selectedIDs := make([]int64, 0, len(chatRows))
	for _, row := range chatRows {
		chat := chatFromRow(row)
		snapshot.chats[chat.ID] = chat
		selectedIDs = append(selectedIDs, chat.ID)
	}
	if len(selectedIDs) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return ChatListInfoSnapshot{}, fmt.Errorf("commit empty chat list info snapshot: %w", err)
		}
		return snapshot, nil
	}
	if hook := s.chatListInfoSnapshotHook; hook != nil {
		hook(append([]int64(nil), selectedIDs...))
	}

	countRows, err := qtx.ChatParticipantCountsByChatIDs(ctx, selectedIDs)
	if err != nil {
		return ChatListInfoSnapshot{}, fmt.Errorf("count member chat participants: %w", err)
	}
	for _, row := range countRows {
		snapshot.participantCounts[row.ChatID] = row.ParticipantCount
	}

	memberListIDs := make([]int64, 0, len(participantChatIDs))
	for _, id := range selectedIDs {
		if slices.Contains(participantChatIDs, id) {
			memberListIDs = append(memberListIDs, id)
		}
	}
	if len(memberListIDs) > 0 {
		participantRows, err := qtx.ChatParticipantsByChatIDs(ctx, memberListIDs)
		if err != nil {
			return ChatListInfoSnapshot{}, fmt.Errorf("select member chat participants: %w", err)
		}
		for _, row := range participantRows {
			snapshot.participants[row.ChatID] = append(snapshot.participants[row.ChatID], Participant{
				UserID: row.UserID, InviterID: row.InviterID, Date: row.Date.Time, Admin: row.IsAdmin,
			})
		}
		for _, id := range memberListIDs {
			snapshot.rosterLoaded[id] = true
		}
	}

	// Only marks of chats the viewer is a member of are read, each named pair once.
	// The query matches exactly the pairs passed in, so a removed viewer's marks
	// and unnamed members are never read.
	var pairs db.ChatMarkedParticipantsByChatUsersParams
	seenMarks := make(map[ChatUserRef]bool, len(marks))
	for _, mark := range marks {
		if _, member := snapshot.chats[mark.ChatID]; !member || seenMarks[mark] {
			continue
		}
		seenMarks[mark] = true
		pairs.ChatIds = append(pairs.ChatIds, mark.ChatID)
		pairs.UserIds = append(pairs.UserIds, mark.UserID)
	}
	if len(pairs.ChatIds) > 0 {
		markRows, err := qtx.ChatMarkedParticipantsByChatUsers(ctx, pairs)
		if err != nil {
			return ChatListInfoSnapshot{}, fmt.Errorf("select marked chat participants: %w", err)
		}
		for _, row := range markRows {
			snapshot.marked[ChatUserRef{ChatID: row.ChatID, UserID: row.UserID}] = Participant{
				UserID: row.UserID, InviterID: row.InviterID, Date: row.Date.Time, Admin: row.IsAdmin,
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return ChatListInfoSnapshot{}, fmt.Errorf("commit chat list info snapshot: %w", err)
	}
	return snapshot, nil
}

// ChatInfoForMemberSnapshot returns only requested chats where viewerID has a
// participant row, along with their participants and entitled profile source
// rows. The membership decision and all hydration share one read-only snapshot.
func (s *Store) ChatInfoForMemberSnapshot(ctx context.Context, viewerID int64, chatIDs []int64) (ChatInfoSnapshot, error) {
	if len(chatIDs) == 0 {
		return ChatInfoSnapshot{
			Chats:              map[int64]Chat{},
			Abouts:             map[int64]string{},
			AvailableReactions: map[int64]ChatAvailableReactions{},
			Participants:       map[int64][]Participant{},
			Users:              map[int64]User{},
			EntitledUsers:      map[int64]bool{},
		}, nil
	}

	var activeTx Tx
	defer func() {
		if activeTx != nil {
			_ = activeTx.Rollback(ctx) //nolint:errcheck // best-effort cleanup while returning the original error
		}
	}()
	restarts := 0
	for {
		generation := s.userStatusGeneration()
		snapshot := ChatInfoSnapshot{
			Chats:              map[int64]Chat{},
			Abouts:             map[int64]string{},
			AvailableReactions: map[int64]ChatAvailableReactions{},
			Participants:       map[int64][]Participant{},
			Users:              map[int64]User{},
			EntitledUsers:      map[int64]bool{},
		}
		tx, err := s.beginTx(ctx, pgx.TxOptions{
			IsoLevel:   pgx.RepeatableRead,
			AccessMode: pgx.ReadOnly,
		})
		if err != nil {
			return ChatInfoSnapshot{}, fmt.Errorf("begin chat info snapshot: %w", err)
		}
		activeTx = tx
		qtx := s.queriesForTx(tx)

		chatRows, err := qtx.ChatsByIDsForMember(ctx, db.ChatsByIDsForMemberParams{
			UserID:  viewerID,
			ChatIds: chatIDs,
		})
		if err != nil {
			return ChatInfoSnapshot{}, fmt.Errorf("select member chats: %w", err)
		}
		selectedIDs := make([]int64, 0, len(chatRows))
		for _, row := range chatRows {
			chat := chatFromRow(row)
			snapshot.Chats[chat.ID] = chat
			selectedIDs = append(selectedIDs, chat.ID)
		}
		if len(selectedIDs) == 0 {
			if err := tx.Commit(ctx); err != nil {
				return ChatInfoSnapshot{}, fmt.Errorf("commit empty chat info snapshot: %w", err)
			}
			activeTx = nil
			return snapshot, nil
		}
		if hook := s.chatInfoSnapshotHook; hook != nil {
			hook()
		}
		aboutRows, err := qtx.ChatAboutsByIDsForMember(ctx, db.ChatAboutsByIDsForMemberParams{
			UserID:  viewerID,
			ChatIds: selectedIDs,
		})
		if err != nil {
			return ChatInfoSnapshot{}, fmt.Errorf("select chat descriptions: %w", err)
		}
		for _, row := range aboutRows {
			snapshot.Abouts[row.ChatID] = row.About
		}
		reactionRows, err := qtx.ChatAvailableReactionsByIDs(ctx, selectedIDs)
		if err != nil {
			return ChatInfoSnapshot{}, fmt.Errorf("select chat available reactions: %w", err)
		}
		for _, row := range reactionRows {
			snapshot.AvailableReactions[row.ChatID] = ChatAvailableReactions{
				Mode: row.Mode, Emoticons: row.Reactions,
				AllowCustom: row.AllowCustom, CustomEmojiIDs: row.CustomEmojiIds,
			}
		}

		participantRows, err := qtx.ChatParticipantsByChatIDs(ctx, selectedIDs)
		if err != nil {
			return ChatInfoSnapshot{}, fmt.Errorf("select chat participants: %w", err)
		}
		userIDSet := make(map[int64]struct{}, len(participantRows)*2)
		for _, row := range participantRows {
			participant := Participant{UserID: row.UserID, InviterID: row.InviterID, Date: row.Date.Time, Admin: row.IsAdmin}
			snapshot.Participants[row.ChatID] = append(snapshot.Participants[row.ChatID], participant)
			userIDSet[participant.UserID] = struct{}{}
			userIDSet[participant.InviterID] = struct{}{}
		}
		userIDs := make([]int64, 0, len(userIDSet))
		for id := range userIDSet {
			userIDs = append(userIDs, id)
		}
		slices.Sort(userIDs)
		if len(userIDs) > 0 {
			userRows, err := qtx.UsersByID(ctx, userIDs)
			if err != nil {
				return ChatInfoSnapshot{}, fmt.Errorf("select chat info users: %w", err)
			}
			returnedUserIDs := make([]int64, len(userRows))
			for i, row := range userRows {
				returnedUserIDs[i] = row.ID
			}
			statusSnapshot, current := s.userStatusSnapshotForGenerationIfCurrent(returnedUserIDs, generation)
			if !current {
				if err := tx.Rollback(ctx); err != nil {
					activeTx = nil
					return ChatInfoSnapshot{}, fmt.Errorf("rollback stale chat info snapshot: %w", err)
				}
				activeTx = nil
				if err := restartUserStatusSnapshot(&restarts); err != nil {
					return ChatInfoSnapshot{}, err
				}
				continue
			}
			for _, row := range userRows {
				snapshot.Users[row.ID] = s.userFromDB(db.UserByIDRow(row), statusSnapshot)
			}
			entitledRows, err := qtx.EntitledUserIDs(ctx, db.EntitledUserIDsParams{
				ViewerID: viewerID,
				Ids:      userIDs,
			})
			if err != nil {
				return ChatInfoSnapshot{}, fmt.Errorf("select entitled chat info users: %w", err)
			}
			for i, row := range entitledRows {
				id, ok := row.(int64)
				if !ok {
					return ChatInfoSnapshot{}, fmt.Errorf("entitled chat info users: unexpected type %T at row %d", row, i)
				}
				snapshot.EntitledUsers[id] = true
			}
		}

		if err := tx.Commit(ctx); err != nil {
			return ChatInfoSnapshot{}, fmt.Errorf("commit chat info snapshot: %w", err)
		}
		activeTx = nil
		return snapshot, nil
	}
}
