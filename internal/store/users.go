package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// ErrUsernameOccupied is returned when a username is already claimed by another
// account. Distinct from ErrUsernameInvalid (validation failure) and
// ErrUsernameFloodWait (rate limit).
var ErrUsernameOccupied = errors.New("username occupied")

func isUsernameClaimConflict(err error) bool {
	if errors.Is(err, pgx.ErrNoRows) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// ErrUsernameFloodWait is returned when a user has exceeded the per-account
// username change rate limit.
var ErrUsernameFloodWait = errors.New("username change flood wait")

// ErrUsernameIsLoginCredential is returned when the caller's handle is their
// login credential (login_mode='username'), so it cannot be changed or released.
var ErrUsernameIsLoginCredential = errors.New("username is login credential")

// UsernameChangeWindow is the rolling window for the per-account username
// change rate limit.
const UsernameChangeWindow = 24 * time.Hour

// UsernameChangeLimit is the maximum number of username changes a single
// account may make within UsernameChangeWindow.
const UsernameChangeLimit = 2

// User is a persisted account.
type User struct {
	ID         int64
	deleted    bool
	Kind       string
	Phone      string
	FirstName  string
	LastName   string
	IsOnline   bool
	LastSeenAt *time.Time
	// Username is the normalized handle claimed in the usernames table.
	// Nil when the account has no username.
	Username              *string
	EmojiStatusDocumentID int64
}

// NewDeletedUser builds an ID-only reference for a retained account.
func NewDeletedUser(id int64) User {
	return User{ID: id, deleted: true}
}

// IsDeleted reports whether only the user's ID may be rendered.
func (u User) IsDeleted() bool { return u.deleted }

// LiveDeliveryRecipients checks the sender and recipients in one snapshot.
// A queued update from a deleted sender has no recipients.
func (s *Store) LiveDeliveryRecipients(ctx context.Context, senderID int64, candidates []int64) ([]int64, error) {
	live, err := s.q.LiveUserIDs(ctx, append([]int64{senderID}, candidates...))
	if err != nil {
		return nil, fmt.Errorf("load live delivery recipients: %w", err)
	}
	i := slices.Index(live, senderID)
	if i < 0 {
		return nil, nil
	}
	return slices.Delete(live, i, i+1), nil
}

// requireLiveUsers runs on the mutation transaction after any owner locks.
// Each operation uses its usual refusal for an unavailable account.
func requireLiveUsers(ctx context.Context, q Querier, refusal error, ids ...int64) error {
	ids = ascendingUnique(ids)
	live, err := q.LiveUserIDs(ctx, ids)
	if err != nil {
		return fmt.Errorf("check live users: %w", err)
	}
	if len(live) != len(ids) {
		return refusal
	}
	return nil
}

// NormalizePhone strips an optional leading '+' so that '+1555...' and
// '1555...' resolve to the same value. Used on both read and write paths.
func NormalizePhone(phone string) string {
	return strings.TrimPrefix(phone, "+")
}

// CreateUser inserts a user for phone, returns the existing live account, or
// refuses a phone retained by a deleted account with ErrUserDeleted. It also
// provisions the account's update_state row in the same transaction so the
// update APIs and the two-sided send lock ordering never race a missing row.
func (s *Store) CreateUser(ctx context.Context, phone string) (User, error) {
	statusSnapshot := s.userStatusSnapshot()
	tx, err := s.begin(ctx)
	if err != nil {
		return User{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	normalized := NormalizePhone(phone)
	id, err := qtx.InsertUser(ctx, &normalized)
	created := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return User{}, fmt.Errorf("create user: %w", err)
	}
	if !created {
		id, err = qtx.UserIDByPhoneIncludingDeleted(ctx, &normalized)
		if err != nil {
			return User{}, fmt.Errorf("load conflicting user: %w", err)
		}
	}
	row, err := qtx.UserByID(ctx, id)
	if err != nil {
		return User{}, fmt.Errorf("load created user: %w", err)
	}
	user := s.userFromDB(row, statusSnapshot)
	if user.IsDeleted() {
		return User{}, ErrUserDeleted
	}
	if err := qtx.EnsureUpdateState(ctx, user.ID); err != nil {
		return User{}, fmt.Errorf("ensure update state: %w", err)
	}
	if created {
		if err := s.electServerAdministrator(ctx, qtx, user.ID); err != nil {
			return User{}, fmt.Errorf("create user election: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("commit: %w", err)
	}
	return user, nil
}

// CreateUsernameUser inserts a username-mode user with no phone. It provisions
// update_state in the same transaction. Returns the new user. Does NOT claim
// the username in the usernames table — the calling handler does that atomically
// with the auth key binding. The handle parameter is accepted for validation
// but not stored; the usernames table claim is the handler's responsibility.
func (s *Store) CreateUsernameUser(ctx context.Context, handle, firstName, lastName string) (User, error) {
	// Validate the handle is present — the handler must not call this without
	// a normalized handle, and the store is the last line of defense before
	// creating an account with no way to be resolved.
	if handle == "" {
		return User{}, errors.New("CreateUsernameUser: handle required")
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return User{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	u, err := qtx.CreateUsernameUser(ctx, db.CreateUsernameUserParams{
		FirstName: firstName,
		LastName:  lastName,
	})
	if err != nil {
		return User{}, fmt.Errorf("create username user: %w", err)
	}
	if err := qtx.EnsureUpdateState(ctx, u.ID); err != nil {
		return User{}, fmt.Errorf("ensure update state: %w", err)
	}
	if err := s.electServerAdministrator(ctx, qtx, u.ID); err != nil {
		return User{}, fmt.Errorf("create username user election: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("commit: %w", err)
	}
	return UserFromCreateUsernameUser(u), nil
}

// CreateUsernameAccountWithPassword creates a durable username-mode account,
// its username claim, update state, and encrypted SRP verifier atomically. It
// deliberately does not participate in first-user administrator election.
func (s *Store) CreateUsernameAccountWithPassword(ctx context.Context, handle string, salt1, salt2, verifier []byte) (User, error) {
	handle = strings.ToLower(handle)
	if handle == "" {
		return User{}, errors.New("create username account: handle required")
	}
	sealedVerifier, err := s.cipher.Seal(verifier)
	if err != nil {
		return User{}, fmt.Errorf("create username account: encrypt password verifier: %w", err)
	}
	defer clear(sealedVerifier)

	tx, err := s.begin(ctx)
	if err != nil {
		return User{}, fmt.Errorf("create username account: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)

	u, err := qtx.CreateUsernameUser(ctx, db.CreateUsernameUserParams{})
	if err != nil {
		return User{}, fmt.Errorf("create username account: insert user: %w", err)
	}
	if err := qtx.EnsureUpdateState(ctx, u.ID); err != nil {
		return User{}, fmt.Errorf("create username account: ensure update state: %w", err)
	}
	_, err = qtx.ClaimUsername(ctx, db.ClaimUsernameParams{
		Handle:    handle,
		OwnerType: "user",
		OwnerID:   u.ID,
	})
	if err != nil {
		if isUsernameClaimConflict(err) {
			return User{}, ErrUsernameOccupied
		}
		return User{}, fmt.Errorf("create username account: claim username: %w", err)
	}
	if _, err := qtx.SetUsername(ctx, db.SetUsernameParams{ID: u.ID, Username: &handle}); err != nil {
		return User{}, fmt.Errorf("create username account: set username: %w", err)
	}
	if err := qtx.UpsertPassword(ctx, db.UpsertPasswordParams{
		UserID:   u.ID,
		Salt1:    salt1,
		Salt2:    salt2,
		Verifier: sealedVerifier,
	}); err != nil {
		return User{}, fmt.Errorf("create username account: write password verifier: %w", err)
	}
	if err := closeServerAdministratorElection(ctx, qtx); err != nil {
		return User{}, fmt.Errorf("create username account: close administrator election: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("create username account: commit: %w", err)
	}

	user := UserFromCreateUsernameUser(u)
	user.Username = &handle
	return user, nil
}

// UserByID returns the user for id, ok=false when absent.
func (s *Store) UserByID(ctx context.Context, id int64) (User, bool, error) {
	statusSnapshot := s.userStatusSnapshotFor([]int64{id})
	u, err := s.q.UserByID(ctx, id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return User{}, false, nil
	case err != nil:
		return User{}, false, fmt.Errorf("user by id: %w", err)
	}
	return s.userFromDB(u, statusSnapshot), true, nil
}

// TouchAccountActivity records authenticated account activity when the stored
// value is more than one hour old and returns when another check may be needed.
func (s *Store) TouchAccountActivity(ctx context.Context, userID int64) (time.Time, error) {
	checkedAt := time.Now()
	activity, err := s.q.AccountActivityClock(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, fmt.Errorf("account activity for user %d: %w", userID, err)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("read account activity clock: %w", err)
	}
	age := time.Duration(activity.DatabaseNow-activity.LastActivityAt) * time.Microsecond
	if age <= time.Hour {
		return checkedAt.Add(time.Hour - age), nil
	}
	rowsAffected, err := s.q.TouchAccountActivity(ctx, userID)
	if err != nil {
		return time.Time{}, fmt.Errorf("touch account activity: %w", err)
	}
	if rowsAffected == 0 {
		checkedAt = time.Now()
		activity, err = s.q.AccountActivityClock(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, fmt.Errorf("account activity for user %d: %w", userID, err)
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("read account activity clock after missed update: %w", err)
		}
		age = time.Duration(activity.DatabaseNow-activity.LastActivityAt) * time.Microsecond
		if age > time.Hour {
			return checkedAt, nil
		}
		return checkedAt.Add(time.Hour - age), nil
	}
	return checkedAt.Add(time.Hour), nil
}

// UsersByID returns every user in ids in one query, keyed by id. Absent ids
// are simply missing from the map. It is the batched counterpart of UserByID
// for callers that hydrate a whole id set at once.
func (s *Store) UsersByID(ctx context.Context, ids []int64) (map[int64]User, error) {
	if len(ids) == 0 {
		return map[int64]User{}, nil
	}
	statusSnapshot := s.userStatusSnapshotFor(ids)
	rows, err := s.q.UsersByID(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("users by id: %w", err)
	}
	out := make(map[int64]User, len(rows))
	for _, r := range rows {
		out[r.ID] = s.userFromDB(db.UserByIDRow(r), statusSnapshot)
	}
	return out, nil
}

// ViewerUser is a user as one viewer sees them: the account and the current
// profile photo that viewer may see.
type ViewerUser struct {
	User

	// ProfilePhotoID is 0 when there is no photo to show.
	ProfilePhotoID int64
}

// UsersByIDForViewer is UsersByID plus, in the same query, the current profile
// photo of each user as viewerID may see it.
func (s *Store) UsersByIDForViewer(ctx context.Context, ids []int64, viewerID int64) (map[int64]ViewerUser, error) {
	if len(ids) == 0 {
		return map[int64]ViewerUser{}, nil
	}
	statusSnapshot := s.userStatusSnapshotFor(ids)
	rows, err := s.q.UsersByIDForViewer(ctx, db.UsersByIDForViewerParams{Ids: ids, ViewerID: viewerID})
	if err != nil {
		return nil, fmt.Errorf("users by id for viewer: %w", err)
	}
	users := make(map[int64]ViewerUser, len(rows))
	for _, r := range rows {
		users[r.ID] = s.viewerUserFromDB(r, statusSnapshot)
	}
	return users, nil
}

func (s *Store) viewerUserFromDB(r db.UsersByIDForViewerRow, statusSnapshot map[int64]cachedUserStatus) ViewerUser {
	user := ViewerUser{User: s.userFromDB(userRowFromViewerRow(r), statusSnapshot)}
	if r.PhotoFileID != nil {
		user.ProfilePhotoID = *r.PhotoFileID
	}
	return user
}

// userRowFromViewerRow drops the photo from a row, leaving the user columns.
func userRowFromViewerRow(r db.UsersByIDForViewerRow) db.UserByIDRow {
	return db.UserByIDRow{
		ID: r.ID, Phone: r.Phone, FirstName: r.FirstName, LastName: r.LastName,
		CreatedAt: r.CreatedAt, IsOnline: r.IsOnline, LastSeenAt: r.LastSeenAt, DeletedAt: r.DeletedAt,
		Username: r.Username, Kind: r.Kind, EmojiStatusDocumentID: r.EmojiStatusDocumentID,
	}
}

// EntitledUserIDs returns the subset of ids the viewer is entitled to see
// live, in one query. An id is entitled iff any of the four live edges holds:
// the id is the viewer, the two share a 1:1 dialog row, both are current
// participants of some chat, or both are current unbanned members of some
// channel. The channel edge requires the viewer's own row to be unbanned as
// well: a banned viewer is not a current member, so the channel admits nothing
// for them. This is the single round-trip predicate loadUsers uses; it
// replaces the per-edge fan-out that would otherwise materialize the viewer's
// entire dialog, chat and channel neighbourhood on every call.
func (s *Store) EntitledUserIDs(ctx context.Context, viewerID int64, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.q.EntitledUserIDs(ctx, db.EntitledUserIDsParams{
		ViewerID: viewerID,
		Ids:      ids,
	})
	if err != nil {
		return nil, fmt.Errorf("entitled user ids: %w", err)
	}
	out := make([]int64, len(rows))
	for i, r := range rows {
		id, ok := r.(int64)
		if !ok {
			return nil, fmt.Errorf("entitled user ids: unexpected type %T for row %d", r, i)
		}
		out[i] = id
	}
	return out, nil
}

// UserByPhone returns the user for phone, ok=false when absent.
func (s *Store) UserByPhone(ctx context.Context, phone string) (User, bool, error) {
	normalized := NormalizePhone(phone)
	restarts := 0
	for {
		generation := s.userStatusGeneration()
		u, err := s.q.UserByPhone(ctx, &normalized)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return User{}, false, nil
		case err != nil:
			return User{}, false, fmt.Errorf("user by phone: %w", err)
		}
		statusSnapshot, snapshotGeneration := s.userStatusSnapshotForGeneration([]int64{u.ID})
		if generation != snapshotGeneration {
			if err := restartUserStatusSnapshot(&restarts); err != nil {
				return User{}, false, fmt.Errorf("user by phone: %w", err)
			}
			continue
		}
		return s.userFromDB(db.UserByIDRow(u), statusSnapshot), true, nil
	}
}

// UserLoginMode returns the login_mode of the user with id.
// Returns "phone" for phone-mode accounts and "username" for username-mode accounts.
// Returns an error when the user does not exist or the query fails.
func (s *Store) UserLoginMode(ctx context.Context, id int64) (string, error) {
	return s.q.GetUserLoginMode(ctx, id)
}

// UserFromDB converts a user row to the store's User type. Every query that
// loads a user selects the same columns, so sqlc emits one identically shaped
// struct per query and Go converts between them: one converter here is what
// keeps a new query from mapping a user through a second, divergent path.
//
// Username is the handle off the joined usernames row, which is what makes the
// value authoritative. Nil means the account holds no handle, whatever the
// denormalized users.username copy still says.
func UserFromDB(u db.UserByIDRow) User {
	if u.DeletedAt.Valid {
		return NewDeletedUser(u.ID)
	}
	var lastSeen *time.Time
	if u.LastSeenAt.Valid {
		t := u.LastSeenAt.Time
		lastSeen = &t
	}
	var phone string
	if u.Phone != nil {
		phone = *u.Phone
	}
	var emojiStatusDocumentID int64
	if u.EmojiStatusDocumentID != nil {
		emojiStatusDocumentID = *u.EmojiStatusDocumentID
	}
	return User{
		ID:                    u.ID,
		Kind:                  u.Kind,
		Phone:                 phone,
		FirstName:             u.FirstName,
		LastName:              u.LastName,
		IsOnline:              u.IsOnline,
		LastSeenAt:            lastSeen,
		Username:              u.Username,
		EmojiStatusDocumentID: emojiStatusDocumentID,
	}
}

// userStatusSnapshot copies the pending overlay. Callers capture it before
// querying so a flush cannot clear a status between the database read and
// userFromDB hydration.
func (s *Store) userStatusSnapshot() map[int64]cachedUserStatus {
	if s.highFrequencyState == nil {
		return nil
	}
	return s.highFrequencyState.snapshot.pendingStatuses()
}

func (s *Store) userStatusSnapshotFor(userIDs []int64) map[int64]cachedUserStatus {
	if s.highFrequencyState == nil {
		return nil
	}
	return s.highFrequencyState.userStatusSnapshotFor(userIDs)
}

func (s *Store) userStatusGeneration() uint64 {
	if s.highFrequencyState == nil {
		return 0
	}
	return s.highFrequencyState.snapshot.statusGeneration()
}

func (s *Store) userStatusSnapshotForGeneration(userIDs []int64) (map[int64]cachedUserStatus, uint64) {
	if s.highFrequencyState == nil {
		return nil, 0
	}
	return s.highFrequencyState.userStatusSnapshotForGeneration(userIDs)
}

func (s *Store) userStatusSnapshotForGenerationIfCurrent(
	userIDs []int64,
	generation uint64,
) (map[int64]cachedUserStatus, bool) {
	if len(userIDs) == 0 {
		return nil, true
	}
	snapshot, currentGeneration := s.userStatusSnapshotForGeneration(userIDs)
	return snapshot, currentGeneration == generation
}

const maxUserStatusSnapshotRestarts = 3

// ErrUserStatusSnapshotRetry reports sustained presence flush contention while
// hydrating users. The caller can safely retry the read after a short delay.
var ErrUserStatusSnapshotRetry = errors.New("user status snapshot changed during read")

func restartUserStatusSnapshot(restarts *int) error {
	if *restarts >= maxUserStatusSnapshotRestarts {
		return fmt.Errorf(
			"user status snapshot changed after %d restarts: %w",
			*restarts,
			ErrUserStatusSnapshotRetry,
		)
	}
	(*restarts)++
	return nil
}

func (s *Store) userFromDB(row db.UserByIDRow, snapshot map[int64]cachedUserStatus) User {
	if hook := s.userFromDBHook; hook != nil {
		hook()
	}
	user := UserFromDB(row)
	if status, ok := snapshot[user.ID]; ok && !user.IsDeleted() {
		lastSeen := status.lastSeen
		user.IsOnline = status.online
		user.LastSeenAt = &lastSeen
	}
	return user
}

// UserFromCreateUsernameUser converts the CreateUsernameUserRow (which does not
// join usernames) to the store's User type. Phone is empty, Username is nil.
func UserFromCreateUsernameUser(u db.CreateUsernameUserRow) User {
	return User{
		ID:         u.ID,
		Kind:       u.Kind,
		Phone:      "",
		FirstName:  u.FirstName,
		LastName:   u.LastName,
		IsOnline:   u.IsOnline,
		LastSeenAt: nil,
	}
}

// SetUserStatus updates a user's online status and last-seen timestamp.
// SQLite mode applies the change in memory and flushes it periodically;
// Postgres mode writes it immediately. Returns an error when the user does not
// exist.
func (s *Store) SetUserStatus(ctx context.Context, userID int64, online bool) error {
	if s.highFrequencyState != nil {
		_, err := s.q.UserByID(ctx, userID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("set user status: user %d not found", userID)
		case err != nil:
			return fmt.Errorf("set user status: %w", err)
		}
		if err := s.highFrequencyState.setUserStatus(ctx, userID, online); err != nil {
			return fmt.Errorf("set user status: %w", err)
		}
		return nil
	}
	n, err := s.q.SetUserStatus(ctx, db.SetUserStatusParams{ID: userID, IsOnline: online})
	if err != nil {
		return fmt.Errorf("set user status: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set user status: user %d not found", userID)
	}
	return nil
}

// SetUserEmojiStatus stores the caller's custom emoji status. Positive IDs
// refer to mutable user-created sets, so the user's row is locked before the
// set row, matching sticker-set writes' owner-then-set order. Both locks and
// the liveness check share the status transaction. Zero clears the status.
func (s *Store) SetUserEmojiStatus(ctx context.Context, userID, documentID int64) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin user emoji status: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	if documentID > 0 {
		if _, err := qtx.LockUserStickerSetOwner(ctx, userID); errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("set user emoji status: user %d not found", userID)
		} else if err != nil {
			return fmt.Errorf("lock emoji status owner: %w", err)
		}
		if err := lockLiveReactionCustomEmoji(ctx, qtx, documentID); err != nil {
			return err
		}
	}
	n, err := qtx.SetUserEmojiStatus(ctx, db.SetUserEmojiStatusParams{ID: userID, DocumentID: documentID})
	if err != nil {
		return fmt.Errorf("set user emoji status: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set user emoji status: user %d not found", userID)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit user emoji status: %w", err)
	}
	return nil
}

// UpdateProfile writes the caller's display name. A nil firstName or lastName
// leaves that field unchanged; an empty string clears it. Returns an error
// when the user does not exist.
func (s *Store) UpdateProfile(ctx context.Context, userID int64, firstName, lastName *string) error {
	n, err := s.q.UpdateUserProfile(ctx, db.UpdateUserProfileParams{
		ID:        userID,
		FirstName: firstName,
		LastName:  lastName,
	})
	if err != nil {
		return fmt.Errorf("update profile: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("update profile: user %d not found", userID)
	}
	return nil
}

// UpdateUserAbout writes the account's public profile biography. An empty
// string clears the biography; about is rendered only when it is non-empty.
func (s *Store) UpdateUserAbout(ctx context.Context, userID int64, about string) error {
	n, err := s.q.UpdateUserAbout(ctx, db.UpdateUserAboutParams{ID: userID, About: about})
	if err != nil {
		return fmt.Errorf("update user about: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("update user about: user %d not found", userID)
	}
	return nil
}

// UserAbout returns the public biography for one account.
func (s *Store) UserAbout(ctx context.Context, userID int64) (string, error) {
	about, err := s.q.UserAboutByID(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("load user about: %w", err)
	}
	return about, nil
}

// DialogPartners returns the distinct set of user IDs that share a 1:1 dialog
// row with userID. Used as the fan-out target set for status changes.
func (s *Store) DialogPartners(ctx context.Context, userID int64) ([]int64, error) {
	rows, err := s.rawDB().Query(ctx, `
		SELECT DISTINCT CASE d.owner_id WHEN $1 THEN d.peer_id ELSE d.owner_id END AS partner_id
		FROM dialogs d
		WHERE d.peer_type = 1
		  AND (d.owner_id = $1 OR d.peer_id = $1)
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("dialog partners: %w", err)
	}
	defer rows.Close()

	var partners []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("dialog partners scan: %w", err)
		}
		partners = append(partners, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dialog partners: %w", err)
	}
	return partners, nil
}

// UpdateUsername atomically claims or releases a username for userID. When
// username is non-empty the handle is claimed: a row is inserted into the
// usernames table and the users.username column is updated. When username is
// empty the handle is released: the usernames row is deleted and
// users.username is cleared.
//
// The rate limit is enforced with the same rolling-window pattern as
// CheckAndChargeLookup: an advisory lock serialises concurrent changes for the
// same user, expired rows are pruned, the count is checked, and a change is
// recorded only after a successful claim or release. A clear (empty string)
// counts as a change. Failed claims (USERNAME_OCCUPIED) do not consume a
// rate-limit token.
//
// Returns ErrUsernameOccupied when the handle is already taken by another
// account. Returns ErrUsernameFloodWait when the rate limit is exceeded.
func (s *Store) UpdateUsername(ctx context.Context, userID int64, username string) error {
	return s.updateUsername(ctx, userID, username, true)
}

// UpdateUsernameUnmetered performs the same account username mutation without
// the per-account request rate limit. Listener policy decides when this is allowed.
func (s *Store) UpdateUsernameUnmetered(ctx context.Context, userID int64, username string) error {
	return s.updateUsername(ctx, userID, username, false)
}

func (s *Store) updateUsername(ctx context.Context, userID int64, username string, rateLimited bool) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit

	// Serialize concurrent changes for the same user so the prune/count/insert
	// sequence cannot race with itself.
	if err := s.lockerForUse().XactLock(ctx, tx, userID); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}

	qtx := s.queriesForTx(tx)
	if err := requireLiveUsers(ctx, qtx, ErrUserDeleted, userID); err != nil {
		return err
	}

	// Block username changes for accounts whose handle is the login credential.
	// This guard lives in the store, not the handler, so M16 and any future
	// caller cannot bypass it.
	loginMode, err := qtx.GetUserLoginMode(ctx, userID)
	if err != nil {
		return fmt.Errorf("get login mode: %w", err)
	}
	if loginMode == "username" {
		return ErrUsernameIsLoginCredential
	}

	// Prune expired rows before counting.
	cutoff := pgtype.Timestamptz{Time: time.Now().Add(-UsernameChangeWindow), Valid: true}
	if rateLimited {
		if err := qtx.DeleteExpiredUsernameChanges(ctx, db.DeleteExpiredUsernameChangesParams{
			UserID:    userID,
			ChangedAt: cutoff,
		}); err != nil {
			return fmt.Errorf("prune username changes: %w", err)
		}
	}

	// Clear or claim the username first — only record the rate-limit token on
	// success, so a failed claim (USERNAME_OCCUPIED) does not consume quota.
	if username == "" {
		// Clear: release any existing handle for this user. Uses the
		// transaction-bound query set so the DELETE rolls back if a later
		// step fails.
		if _, err := qtx.ReleaseUsernameByOwner(ctx, db.ReleaseUsernameByOwnerParams{
			OwnerType: "user",
			OwnerID:   userID,
		}); err != nil {
			return fmt.Errorf("release username: %w", err)
		}
		// Also clear the denormalized column.
		var nullStr *string
		if _, err := qtx.SetUsername(ctx, db.SetUsernameParams{ID: userID, Username: nullStr}); err != nil {
			return fmt.Errorf("clear username: %w", err)
		}
	} else {
		normalized := strings.ToLower(username)
		// Release the caller's existing handle before claiming the new one.
		// If the INSERT below fails (USERNAME_OCCUPIED), this release rolls
		// back with it, so the old handle is never orphaned.
		if _, err := qtx.ReleaseUsernameByOwner(ctx, db.ReleaseUsernameByOwnerParams{
			OwnerType: "user",
			OwnerID:   userID,
		}); err != nil {
			return fmt.Errorf("release old username: %w", err)
		}
		// Claim: insert into usernames table. PK conflict means occupied.
		_, err := qtx.ClaimUsername(ctx, db.ClaimUsernameParams{
			Handle:    normalized,
			OwnerType: "user",
			OwnerID:   userID,
		})
		if err != nil {
			if isUsernameClaimConflict(err) {
				return ErrUsernameOccupied
			}
			return fmt.Errorf("claim username: %w", err)
		}
		// Update the denormalized column on the users table.
		if _, err := qtx.SetUsername(ctx, db.SetUsernameParams{ID: userID, Username: &normalized}); err != nil {
			return fmt.Errorf("set username: %w", err)
		}
	}

	// Record the successful change and verify the rate limit.
	if rateLimited {
		if err := qtx.InsertUsernameChange(ctx, userID); err != nil {
			return fmt.Errorf("record username change: %w", err)
		}
		count, countErr := qtx.CountUsernameChanges(ctx, db.CountUsernameChangesParams{
			UserID:    userID,
			ChangedAt: cutoff,
		})
		if countErr != nil {
			return fmt.Errorf("count username changes: %w", countErr)
		}
		if count > UsernameChangeLimit {
			return ErrUsernameFloodWait
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// SearchContacts searches the caller's dialog partners by name. Only users
// with whom the caller has an existing 1:1 dialog are returned. The query is
// matched against the stored name_tsv tsvector (first_name + last_name) using
// plainto_tsquery on the 'simple' dictionary.
func (s *Store) SearchContacts(ctx context.Context, ownerID int64, query string, limit int32) ([]User, error) {
	restarts := 0
	for {
		generation := s.userStatusGeneration()
		rows, err := s.q.SearchContactsByName(ctx, db.SearchContactsByNameParams{
			OwnerID: ownerID,
			Query:   query,
			Lim:     limit,
		})
		if err != nil {
			return nil, fmt.Errorf("search contacts: %w", err)
		}
		if len(rows) == 0 {
			return []User{}, nil
		}
		ids := make([]int64, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		statusSnapshot, snapshotGeneration := s.userStatusSnapshotForGeneration(ids)
		if generation != snapshotGeneration {
			if err := restartUserStatusSnapshot(&restarts); err != nil {
				return nil, fmt.Errorf("search contacts: %w", err)
			}
			continue
		}
		out := make([]User, len(rows))
		for i, row := range rows {
			out[i] = s.userFromDB(db.UserByIDRow(row), statusSnapshot)
		}
		return out, nil
	}
}

// ClaimUsername claims a username for a user: inserts into the usernames table
// and updates users.username in one transaction. It bypasses the login_mode guard
// that UpdateUsername enforces, so it is used only by tests; account admission
// uses the transaction-bound qtx method directly. PK conflict returns
// ErrUsernameOccupied.
func (s *Store) ClaimUsername(ctx context.Context, userID int64, handle string) error {
	xHandle := strings.ToLower(handle)
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	// Release the caller's existing handle first.
	if _, err := qtx.ReleaseUsernameByOwner(ctx, db.ReleaseUsernameByOwnerParams{
		OwnerType: "user",
		OwnerID:   userID,
	}); err != nil {
		return fmt.Errorf("release old username: %w", err)
	}
	_, err = qtx.ClaimUsername(ctx, db.ClaimUsernameParams{
		Handle:    xHandle,
		OwnerType: "user",
		OwnerID:   userID,
	})
	if err != nil {
		if isUsernameClaimConflict(err) {
			return ErrUsernameOccupied
		}
		return fmt.Errorf("claim username: %w", err)
	}
	if _, err := qtx.SetUsername(ctx, db.SetUsernameParams{ID: userID, Username: &xHandle}); err != nil {
		return fmt.Errorf("set username: %w", err)
	}
	return tx.Commit(ctx)
}

// ClaimChannelUsername claims a username for a channel atomically: inserts
// into the usernames table AND updates channels.username in one transaction.
// The shipped RPC that does this (channels.setUsername) is a later ticket;
// this method exists so tests can seed valid channel username state without
// violating the non-oracle invariant.
func (s *Store) ClaimChannelUsername(ctx context.Context, channelID int64, handle string) error {
	xHandle := strings.ToLower(handle)
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // no-op after commit
	qtx := s.queriesForTx(tx)
	if _, err := qtx.ClaimUsername(ctx, db.ClaimUsernameParams{
		Handle:    xHandle,
		OwnerType: "channel",
		OwnerID:   channelID,
	}); err != nil {
		if isUsernameClaimConflict(err) {
			return ErrUsernameOccupied
		}
		return fmt.Errorf("claim username: %w", err)
	}
	if _, err := qtx.SetChannelUsername(ctx, db.SetChannelUsernameParams{
		ID:       channelID,
		Username: &xHandle,
	}); err != nil {
		return fmt.Errorf("set channel username: %w", err)
	}
	return tx.Commit(ctx)
}
